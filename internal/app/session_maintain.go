package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

// sessionMaintainInterval is how often `serve` runs session maintenance. It is
// a constant, not config. The first pass also waits one full interval: a
// restart never prunes at boot.
const sessionMaintainInterval = time.Hour

// ErrSessionRetentionUnavailable is returned when the storage backend has no
// session retention (a store plugin has no session support).
var ErrSessionRetentionUnavailable = errors.New("sessions retention is not available on this storage backend")

// SessionMaintainOptions tunes one maintenance pass.
type SessionMaintainOptions struct {
	// Days overrides CONSOLE_SESSION_RETENTION_DAYS for this pass (whole
	// days, at least 1). Zero means the configured window.
	Days int
	// DryRun counts what a pass would do and writes and deletes nothing, not
	// even rollups.
	DryRun bool
}

// SessionMaintainResult holds counts only, never a session value.
type SessionMaintainResult struct {
	// DaysRolled is how many local days with sessions were rolled up (or, in
	// a dry run, would be: days not already finalized).
	DaysRolled int
	// RowsDeleted is how many agent_sessions rows were deleted (would be).
	RowsDeleted int64
	// Batches is how many DELETE batches ran (0 in a dry run).
	Batches int
	// RollupRowsDeleted is how many rollup rows older than the rollup window
	// were deleted (would be).
	RollupRowsDeleted int64
}

// MaintainSessionsError reports which step failed. It carries no store error
// text: a store error can echo the failing row, and no session value may reach
// a log line or an error.
type MaintainSessionsError struct{ Step string }

func (e *MaintainSessionsError) Error() string {
	return "sessions maintenance failed at step: " + e.Step
}

// MaintainSessions is the only way session rollups and pruning run: `serve`
// calls it hourly and `console sessions prune` calls it once. It rolls up
// every local day that is about to leave, or is still inside, the retention
// window, and only then deletes the sessions older than the window. It uses
// the process time zone (time.Local).
func (a *App) MaintainSessions(ctx context.Context, opts SessionMaintainOptions) (SessionMaintainResult, error) {
	return a.MaintainSessionsAt(ctx, time.Now(), time.Local, opts)
}

// sessionPlan is what one pass needs to know before it writes anything.
type sessionPlan struct {
	cutoff    time.Time
	cutoffDay string
	today     string
	floorDay  string
	// order lists, ascending, every local day to visit: days with sessions and
	// days that already have rollup rows.
	order     []string
	populated map[string]bool // days with at least one session
	finalized map[string]bool // days with finalized rollup rows
}

// planSessions reads the days a pass has to visit. The walk touches only days
// that have sessions or rollup rows, never every calendar day of the window.
func (a *App) planSessions(ctx context.Context, now time.Time, loc *time.Location, days int) (*sessionPlan, error) {
	sr := a.SessionRetention
	rollupDays := a.Config.EffectiveSessionRollupRetentionDays()
	if rollupDays < days {
		rollupDays = days
	}
	p := &sessionPlan{populated: map[string]bool{}, finalized: map[string]bool{}}
	p.cutoff, p.cutoffDay = core.SessionCutoff(now, days, loc)
	p.today = core.LocalDay(now, loc)
	var err error
	if p.floorDay, err = core.AddDays(p.today, -rollupDays); err != nil {
		return nil, err
	}
	floorFrom, _, err := core.DayBounds(p.floorDay, loc)
	if err != nil {
		return nil, err
	}
	_, endOfToday, err := core.DayBounds(p.today, loc)
	if err != nil {
		return nil, err
	}
	// Finalized rollup days are frozen; unfinalized ones may be stale because a
	// session moved to a later day, so they are visited too.
	existing, err := sr.ListSessionRollups(ctx, p.floorDay, p.today)
	if err != nil {
		return nil, err
	}
	visit := map[string]bool{}
	for _, r := range existing {
		visit[r.Day] = true
		if r.Finalized {
			p.finalized[r.Day] = true
		}
	}
	for from := floorFrom; ; {
		t, ok, err := sr.NextSessionTime(ctx, from)
		if err != nil {
			return nil, err
		}
		if !ok || !t.Before(endOfToday) {
			break
		}
		day := core.LocalDay(t, loc)
		p.populated[day], visit[day] = true, true
		if _, from, err = core.DayBounds(day, loc); err != nil {
			return nil, err
		}
	}
	for d := range visit {
		p.order = append(p.order, d)
	}
	sort.Strings(p.order)
	return p, nil
}

// MaintainSessionsAt is MaintainSessions with an explicit clock and zone, so
// tests and the CLI can pin both.
//
// A session counts toward exactly one day: the local day in loc of its
// last_event_at, with its cumulative cost and tokens. Open days (cutoff
// through today) are replaced on every pass, so a rerun never double counts.
// A day that crosses the cutoff is stored once with finalized set and is never
// recomputed, so a replayed old record cannot shrink it.
func (a *App) MaintainSessionsAt(ctx context.Context, now time.Time, loc *time.Location, opts SessionMaintainOptions) (SessionMaintainResult, error) {
	var res SessionMaintainResult
	sr := a.SessionRetention
	if sr == nil {
		return res, ErrSessionRetentionUnavailable
	}
	days := opts.Days
	if days <= 0 {
		days = a.Config.EffectiveSessionRetentionDays()
	}
	fail := func(step string) (SessionMaintainResult, error) {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, &MaintainSessionsError{Step: step}
	}
	p, err := a.planSessions(ctx, now, loc, days)
	if err != nil {
		return fail("plan")
	}

	// Rollup first. Any failure stops here: nothing is deleted unless every
	// day that is leaving the window has been summarized.
	for _, day := range p.order {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if p.finalized[day] {
			continue
		}
		if opts.DryRun {
			if p.populated[day] {
				res.DaysRolled++
			}
			continue
		}
		from, to, err := core.DayBounds(day, loc)
		if err != nil {
			return fail("rollup")
		}
		n, err := sr.RollupSessionDay(ctx, day, from, to, day < p.cutoffDay)
		if err != nil {
			return fail("rollup")
		}
		if n > 0 {
			res.DaysRolled++
		}
	}

	pr, err := sr.PruneSessions(ctx, store.PruneOptions{Before: p.cutoff, DryRun: opts.DryRun})
	res.RowsDeleted, res.Batches = pr.Rows, pr.Batches
	if err != nil {
		return fail("prune")
	}
	if res.RollupRowsDeleted, err = sr.PruneSessionRollups(ctx, p.floorDay, opts.DryRun); err != nil {
		return fail("prune rollups")
	}
	return res, nil
}

// RollupSessions recomputes open rollup days without deleting anything (CLI
// `sessions rollup`): every open day, or only day when it is not empty. An
// open day is one from the retention cutoff through today. It refuses a
// finalized day and a day outside the window; when no day is named, finalized
// days are skipped. It returns the days recomputed and the rollup rows written.
func (a *App) RollupSessions(ctx context.Context, now time.Time, loc *time.Location, day string) (days, rows int, err error) {
	sr := a.SessionRetention
	if sr == nil {
		return 0, 0, ErrSessionRetentionUnavailable
	}
	fail := func(step string) (int, int, error) {
		if ctx.Err() != nil {
			return days, rows, ctx.Err()
		}
		return days, rows, &MaintainSessionsError{Step: step}
	}
	p, perr := a.planSessions(ctx, now, loc, a.Config.EffectiveSessionRetentionDays())
	if perr != nil {
		return fail("plan")
	}
	todo := make([]string, 0, len(p.order))
	if day != "" {
		if _, _, err := core.DayBounds(day, loc); err != nil {
			return 0, 0, err
		}
		if day < p.cutoffDay || day > p.today {
			return 0, 0, fmt.Errorf("day %s is outside the open window %s to %s; `console sessions prune` finalizes older days", day, p.cutoffDay, p.today)
		}
		if p.finalized[day] {
			return 0, 0, fmt.Errorf("day %s is finalized and is never recomputed", day)
		}
		todo = append(todo, day)
	} else {
		for _, d := range p.order {
			if d >= p.cutoffDay && !p.finalized[d] {
				todo = append(todo, d)
			}
		}
	}
	for _, d := range todo {
		if err := ctx.Err(); err != nil {
			return days, rows, err
		}
		from, to, derr := core.DayBounds(d, loc)
		if derr != nil {
			return fail("rollup")
		}
		n, rerr := sr.RollupSessionDay(ctx, d, from, to, false)
		if rerr != nil {
			return fail("rollup")
		}
		days++
		rows += n
	}
	return days, rows, nil
}

// RunSessionMaintainer runs MaintainSessions once per hour until ctx is
// cancelled. The first pass runs one full interval after start, never at boot.
// It blocks, so run it in a goroutine, and only from `serve`; run it on one
// replica. It returns at once, silently, when the backend has no session
// retention (a store plugin): there is nothing to run and nothing to report.
// Every pass logs counts only; failures are logged and retried on the next
// tick.
func (a *App) RunSessionMaintainer(ctx context.Context) {
	if a.SessionRetention == nil {
		return
	}
	slog.Info("session retention",
		"retention_days", a.Config.EffectiveSessionRetentionDays(),
		"rollup_retention_days", a.Config.EffectiveSessionRollupRetentionDays(),
		"first_pass_in", sessionMaintainInterval.String())
	t := time.NewTicker(sessionMaintainInterval)
	defer t.Stop()
	a.runSessionMaintainLoop(ctx, t.C, time.Now)
}

// runSessionMaintainLoop maintains on every tick until ctx is done.
func (a *App) runSessionMaintainLoop(ctx context.Context, tick <-chan time.Time, now func() time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			a.maintainSessionsOnce(ctx, now)
		}
	}
}

// maintainSessionsOnce runs one pass and logs the counts. A store error is
// never logged: only the failed step and the counts.
func (a *App) maintainSessionsOnce(ctx context.Context, now func() time.Time) {
	res, err := a.MaintainSessionsAt(ctx, now(), time.Local, SessionMaintainOptions{})
	if err != nil {
		if ctx.Err() == nil {
			step := "unknown"
			var me *MaintainSessionsError
			if errors.As(err, &me) {
				step = me.Step
			}
			slog.Error("session maintenance failed", "step", step, "rows_deleted", res.RowsDeleted, "batches", res.Batches)
		}
		return
	}
	slog.Info("sessions maintained", "days_rolled", res.DaysRolled, "rows_deleted", res.RowsDeleted,
		"batches", res.Batches, "rollup_rows_deleted", res.RollupRowsDeleted)
}
