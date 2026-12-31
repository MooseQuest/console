package app

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store"
)

// Sentinels that must never appear in a log line or an error.
const (
	secretMachine = "machine-sentinel"
	secretName    = "NAME-SENTINEL"
	secretSession = "SESSION-SENTINEL"
)

// fakeRetention records calls and can fail one step. Its errors carry a
// session value, as a careless driver error could.
type fakeRetention struct {
	mu                   sync.Mutex
	calls                []string
	failRollup, failPrun bool
	failList             bool
}

func (f *fakeRetention) rec(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
func (f *fakeRetention) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRetention) RollupSessionDay(_ context.Context, day string, _, _ time.Time, fin bool) (int, error) {
	f.rec("rollup")
	if f.failRollup {
		return 0, errors.New("boom for " + secretSession)
	}
	return 1, nil
}
func (f *fakeRetention) NextSessionTime(_ context.Context, from time.Time) (time.Time, bool, error) {
	f.rec("next")
	if f.failList {
		return time.Time{}, false, errors.New("boom for " + secretSession)
	}
	return time.Time{}, false, nil
}
func (f *fakeRetention) PruneSessions(context.Context, store.PruneOptions) (store.PruneResult, error) {
	f.rec("prune")
	if f.failPrun {
		return store.PruneResult{Rows: 3, Batches: 1}, errors.New("boom for " + secretSession)
	}
	return store.PruneResult{}, nil
}
func (f *fakeRetention) PruneSessionRollups(context.Context, string, bool) (int64, error) {
	f.rec("prune-rollups")
	return 0, nil
}
func (f *fakeRetention) ListSessionRollups(_ context.Context, from, to string) ([]core.SessionDay, error) {
	f.rec("list")
	// One unfinalized day inside the window so the rollup step has work.
	return []core.SessionDay{{Machine: secretMachine, Day: to}}, nil
}

func fixedNow() time.Time { return time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC) }

func TestMaintainRollupFailureSkipsPrune(t *testing.T) {
	f := &fakeRetention{failRollup: true}
	a := &App{Config: config.Default(), SessionRetention: f}
	_, err := a.MaintainSessionsAt(context.Background(), fixedNow(), time.UTC, SessionMaintainOptions{})
	var me *MaintainSessionsError
	if !errors.As(err, &me) || me.Step != "rollup" {
		t.Fatalf("err = %v, want a rollup MaintainSessionsError", err)
	}
	for _, c := range f.got() {
		if c == "prune" || c == "prune-rollups" {
			t.Fatalf("prune ran after a failed rollup: %v", f.got())
		}
	}
	if strings.Contains(err.Error(), secretSession) {
		t.Fatalf("error leaks a session value: %v", err)
	}
}

func TestMaintainPlanFailureWritesNothing(t *testing.T) {
	f := &fakeRetention{failList: true}
	a := &App{Config: config.Default(), SessionRetention: f}
	_, err := a.MaintainSessionsAt(context.Background(), fixedNow(), time.UTC, SessionMaintainOptions{})
	var me *MaintainSessionsError
	if !errors.As(err, &me) || me.Step != "plan" || strings.Contains(err.Error(), secretSession) {
		t.Fatalf("err = %v", err)
	}
	for _, c := range f.got() {
		if c == "rollup" || c == "prune" {
			t.Fatalf("wrote after a failed plan: %v", f.got())
		}
	}
}

func TestMaintainOrderRollupThenPrune(t *testing.T) {
	f := &fakeRetention{}
	a := &App{Config: config.Default(), SessionRetention: f}
	if _, err := a.MaintainSessionsAt(context.Background(), fixedNow(), time.UTC, SessionMaintainOptions{}); err != nil {
		t.Fatal(err)
	}
	calls := f.got()
	last := map[string]int{}
	for i, c := range calls {
		last[c] = i
	}
	if last["rollup"] > last["prune"] || last["prune"] > last["prune-rollups"] {
		t.Fatalf("order = %v", calls)
	}
}

func TestMaintainDryRunWritesNothing(t *testing.T) {
	f := &fakeRetention{}
	a := &App{Config: config.Default(), SessionRetention: f}
	if _, err := a.MaintainSessionsAt(context.Background(), fixedNow(), time.UTC, SessionMaintainOptions{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.got() {
		if c == "rollup" {
			t.Fatalf("dry run rolled a day up: %v", f.got())
		}
	}
}

func TestMaintainUnavailableOnNilStore(t *testing.T) {
	a := &App{Config: config.Default()}
	if _, err := a.MaintainSessionsAt(context.Background(), fixedNow(), time.UTC, SessionMaintainOptions{}); !errors.Is(err, ErrSessionRetentionUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := a.RollupSessions(context.Background(), fixedNow(), time.UTC, ""); !errors.Is(err, ErrSessionRetentionUnavailable) {
		t.Fatalf("rollup err = %v", err)
	}
}

// TestRunSessionMaintainerSilentOnPlugin: a store without session support
// (App.SessionRetention nil) means no work, no log line and no error.
func TestRunSessionMaintainerSilentOnPlugin(t *testing.T) {
	logs := captureLogs(t)
	a := &App{Config: config.Default()}
	done := make(chan struct{})
	go func() { a.RunSessionMaintainer(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunSessionMaintainer did not return for a nil store")
	}
	if s := logs.String(); s != "" {
		t.Fatalf("logged for a store without session support: %q", s)
	}
}

func TestSessionMaintainLoopRunsOnTick(t *testing.T) {
	f := &fakeRetention{}
	a := &App{Config: config.Default(), SessionRetention: f}
	ctx, cancel := context.WithCancel(context.Background())
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() { a.runSessionMaintainLoop(ctx, tick, fixedNow); close(done) }()
	if len(f.got()) != 0 {
		t.Fatalf("ran before the first tick: %v", f.got())
	}
	tick <- time.Time{}
	tick <- time.Time{} // returns only once the first pass has finished
	cancel()
	<-done
	n := 0
	for _, c := range f.got() {
		if c == "prune" {
			n++
		}
	}
	if n < 1 || n > 2 {
		t.Fatalf("prune calls = %d (%v)", n, f.got())
	}
}

func TestMaintainLogsCountsOnly(t *testing.T) {
	logs := captureLogs(t)
	for _, f := range []*fakeRetention{{}, {failRollup: true}, {failPrun: true}} {
		a := &App{Config: config.Default(), SessionRetention: f}
		a.maintainSessionsOnce(context.Background(), fixedNow)
	}
	out := logs.String()
	for _, want := range []string{"sessions maintained", "days_rolled=", "rows_deleted=", "batches=", "rollup_rows_deleted=", "session maintenance failed", "step=rollup", "step=prune"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{secretSession, secretMachine, secretName, "boom"} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %q:\n%s", secret, out)
		}
	}
}

// ---- end to end on SQLite, fixed zone ----

type e2e struct {
	a    *App
	raw  *sql.DB
	loc  *time.Location
	now  time.Time
	boot func()
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	cfg := config.Default()
	cfg.DB = filepath.Join(t.TempDir(), "console.db")
	cfg.SessionRetentionDays = 30
	a, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	raw, err := sql.Open("sqlite", cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.Exec(`PRAGMA busy_timeout = 5000`); err != nil {
		t.Fatal(err)
	}
	// "now" is in the zone, a few hours after midnight, across the spring change.
	return &e2e{a: a, raw: raw, loc: loc, now: time.Date(2026, 3, 20, 3, 0, 0, 0, loc)}
}

func (e *e2e) put(t *testing.T, machine, id, state string, last time.Time, source string, cost float64, tokens int64) {
	t.Helper()
	s := core.AgentSession{Machine: machine, SessionID: id, State: state, LastEventAt: last, Name: secretName, CostSource: source}
	s.Usage = core.SessionUsage{CostUSDEst: &cost, TokensIn: &tokens}
	if _, err := e.a.Sessions.UpsertSession(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

// age sets updated_at as the server clock would have at that time.
func (e *e2e) age(t *testing.T, machine, id string, at time.Time) {
	t.Helper()
	if _, err := e.raw.Exec(`UPDATE agent_sessions SET updated_at = ? WHERE machine = ? AND session_id = ?`,
		at.UTC().Format("2006-01-02T15:04:05.000000000Z"), machine, id); err != nil {
		t.Fatal(err)
	}
}

func (e *e2e) days(t *testing.T) []core.SessionDay {
	t.Helper()
	rows, err := e.a.SessionRetention.ListSessionRollups(context.Background(), "2000-01-01", "2100-01-01")
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		rows[i].ComputedAt = time.Time{}
	}
	return rows
}

func TestMaintainEndToEnd(t *testing.T) {
	e := newE2E(t)
	ctx := context.Background()
	at := func(day, hm string) time.Time {
		tm, err := time.ParseInLocation("2006-01-02 15:04", day+" "+hm, e.loc)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	// Cutoff is 2026-02-18 local midnight (30 days before 03-20).
	// Leaving the window: Feb 10 (two sessions, two sources) and a session
	// that began Feb 10 but last spoke on Feb 11 (counts on Feb 11 only).
	e.put(t, secretMachine, "old1", core.SessionStopped, at("2026-02-10", "09:00"), "subscription", 1.5, 100)
	e.put(t, secretMachine, "old2", core.SessionGone, at("2026-02-10", "23:59"), "api", 2.25, 200)
	e.put(t, secretMachine, "span", core.SessionStopped, at("2026-02-11", "00:00"), "subscription", 4, 400)
	// Inside the window, across the spring change (03-08 is a 23-hour day).
	e.put(t, "machine-b", "a", core.SessionWorking, at("2026-03-07", "23:59"), "api", 1, 10)
	e.put(t, "machine-b", "b", core.SessionWorking, at("2026-03-08", "00:00"), "api", 2, 20)
	e.put(t, "machine-b", "c", core.SessionWorking, at("2026-03-08", "23:59"), "api", 3, 30)
	e.put(t, "machine-b", "d", core.SessionWorking, at("2026-03-09", "00:00"), "api", 4, 40)
	// Old event, but a collector still reports it (updated_at is recent): kept.
	e.put(t, secretMachine, "idle", core.SessionYourTurn, at("2026-02-12", "08:00"), "", 0.5, 5)
	for _, id := range []string{"old1", "old2", "span"} {
		e.age(t, secretMachine, id, e.now.AddDate(0, 0, -40))
	}

	// A dry run reports and writes nothing.
	dry, err := e.a.MaintainSessionsAt(ctx, e.now, e.loc, SessionMaintainOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.RowsDeleted != 3 || dry.DaysRolled == 0 || len(e.days(t)) != 0 {
		t.Fatalf("dry run = %+v, rollups %v", dry, e.days(t))
	}

	first, err := e.a.MaintainSessionsAt(ctx, e.now, e.loc, SessionMaintainOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first.RowsDeleted != 3 {
		t.Fatalf("first pass = %+v, want 3 rows deleted", first)
	}
	rows := e.days(t)
	byKey := map[string]core.SessionDay{}
	for _, r := range rows {
		byKey[r.Machine+"|"+r.Day+"|"+r.CostSource] = r
	}
	// Feb 10: old1 (subscription) and old2 (api) land on Feb 10; the spanning
	// session lands on Feb 11 only. All three are finalized (before the cutoff).
	check := func(key string, sessions int64, cost float64, tokens int64, fin bool) {
		t.Helper()
		r, ok := byKey[key]
		if !ok || r.Sessions != sessions || r.CostUSDEst != cost || r.TokensIn != tokens || r.Finalized != fin {
			t.Errorf("%s = %+v (present %v), want sessions=%d cost=%v tokens=%d finalized=%v", key, r, ok, sessions, cost, tokens, fin)
		}
	}
	check(secretMachine+"|2026-02-10|subscription", 1, 1.5, 100, true)
	check(secretMachine+"|2026-02-10|api", 1, 2.25, 200, true)
	check(secretMachine+"|2026-02-11|subscription", 1, 4, 400, true)
	// The idle live session's day is finalized too (before the cutoff), but
	// its row survives because it is still being reported.
	check(secretMachine+"|2026-02-12|", 1, 0.5, 5, true)
	// DST: 03-07 holds one session, 03-08 (23 hours) two, 03-09 one.
	check("machine-b|2026-03-07|api", 1, 1, 10, false)
	check("machine-b|2026-03-08|api", 2, 5, 50, false)
	check("machine-b|2026-03-09|api", 1, 4, 40, false)

	// The pruned sessions are gone from the API's source; the live one stays.
	left, err := e.a.Sessions.ListSessions(ctx, core.SessionFilter{})
	if err != nil || len(left) != 5 {
		t.Fatalf("sessions left = %d (err %v), want 5", len(left), err)
	}

	// Second run: nothing to delete, rollups unchanged.
	second, err := e.a.MaintainSessionsAt(ctx, e.now, e.loc, SessionMaintainOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if second.RowsDeleted != 0 {
		t.Fatalf("second pass deleted %d rows", second.RowsDeleted)
	}
	if again := e.days(t); !reflect.DeepEqual(again, rows) {
		t.Fatalf("second pass changed rollups:\n%+v\nwas\n%+v", again, rows)
	}

	// A replayed old record (zombie) cannot change a finalized day.
	e.put(t, secretMachine, "zombie", core.SessionWorking, at("2026-02-10", "10:00"), "api", 99, 9999)
	e.age(t, secretMachine, "zombie", e.now.AddDate(0, 0, -41))
	third, err := e.a.MaintainSessionsAt(ctx, e.now, e.loc, SessionMaintainOptions{})
	if err != nil || third.RowsDeleted != 1 {
		t.Fatalf("third pass = %+v, %v; the zombie row is pruned", third, err)
	}
	if again := e.days(t); !reflect.DeepEqual(again, rows) {
		t.Fatalf("zombie changed a finalized day:\n%+v\nwas\n%+v", again, rows)
	}
}

func TestMaintainRollupWindowDeletesOldRollups(t *testing.T) {
	e := newE2E(t)
	e.a.Config.SessionRetentionDays = 5
	e.a.Config.SessionRollupRetentionDays = 10
	ctx := context.Background()
	for _, off := range []int{-3, -8, -12} {
		day := e.now.AddDate(0, 0, off)
		id := day.Format("0102")
		e.put(t, "machine-b", id, core.SessionStopped, day, "api", 1, 1)
		e.age(t, "machine-b", id, day)
	}
	// Seed the -12 day's rollup directly as if an earlier run made it.
	old := e.now.AddDate(0, 0, -12)
	from, to, _ := core.DayBounds(core.LocalDay(old, e.loc), e.loc)
	if _, err := e.a.SessionRetention.RollupSessionDay(ctx, core.LocalDay(old, e.loc), from, to, true); err != nil {
		t.Fatal(err)
	}
	res, err := e.a.MaintainSessionsAt(ctx, e.now, e.loc, SessionMaintainOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.RollupRowsDeleted != 1 {
		t.Fatalf("res = %+v, want the 12-day-old rollup deleted", res)
	}
	got := e.days(t)
	if len(got) != 2 {
		t.Fatalf("rollups = %+v, want the -3 and -8 days", got)
	}
}

func TestRollupSessionsCommandSemantics(t *testing.T) {
	e := newE2E(t)
	ctx := context.Background()
	last := time.Date(2026, 3, 19, 12, 0, 0, 0, e.loc)
	e.put(t, "machine-b", "a", core.SessionWorking, last, "api", 2, 20)
	days, rows, err := e.a.RollupSessions(ctx, e.now, e.loc, "")
	if err != nil || days != 1 || rows != 1 {
		t.Fatalf("rollup = %d days %d rows, %v", days, rows, err)
	}
	// Idempotent.
	if _, _, err := e.a.RollupSessions(ctx, e.now, e.loc, "2026-03-19"); err != nil {
		t.Fatal(err)
	}
	if got := e.days(t); len(got) != 1 || got[0].Sessions != 1 || got[0].Finalized {
		t.Fatalf("rollups = %+v", got)
	}
	// Outside the open window, and not a date.
	if _, _, err := e.a.RollupSessions(ctx, e.now, e.loc, "2026-01-01"); err == nil {
		t.Error("a day before the cutoff must be refused")
	}
	if _, _, err := e.a.RollupSessions(ctx, e.now, e.loc, "tomorrow"); err == nil {
		t.Error("a bad day must be refused")
	}
	// Finalize it through a prune pass far in the future; then it is refused.
	later := e.now.AddDate(0, 0, 60)
	if _, err := e.a.MaintainSessionsAt(ctx, later, e.loc, SessionMaintainOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.a.RollupSessions(ctx, e.now, e.loc, "2026-03-19"); err == nil || !strings.Contains(err.Error(), "finalized") {
		t.Errorf("finalized day: err = %v, want a refusal", err)
	}
}

// TestPruneKeepsAttentionAndListingWorking: a pruned session simply disappears
// from the attention rollup and from listings.
func TestPruneKeepsAttentionAndListingWorking(t *testing.T) {
	e := newE2E(t)
	ctx := context.Background()
	machine := "machine-b"
	// A needs_you session that nobody reports any more, and a fresh one.
	e.put(t, machine, "abandoned", core.SessionNeedsYou, e.now.AddDate(0, 0, -45), "api", 1, 1)
	e.age(t, machine, "abandoned", e.now.AddDate(0, 0, -45))
	e.put(t, machine, "fresh", core.SessionWorking, time.Now(), "api", 1, 1)

	out, err := e.a.Status.RefreshAttention(ctx, machine)
	if err != nil {
		t.Fatalf("attention before prune: %v (%v)", err, out)
	}
	comp := core.AttentionKey(machine)
	before, err := e.a.Store.LatestCheck(ctx, comp)
	if err != nil || before.State == core.StateOperational {
		t.Fatalf("before prune: %+v, %v; want attention raised", before, err)
	}
	if _, err := e.a.MaintainSessionsAt(ctx, time.Now(), time.Local, SessionMaintainOptions{}); err != nil {
		t.Fatal(err)
	}
	left, err := e.a.Sessions.ListSessions(ctx, core.SessionFilter{})
	if err != nil || len(left) != 1 || left[0].SessionID != "fresh" {
		t.Fatalf("sessions after prune = %+v, %v", left, err)
	}
	if out, err = e.a.Status.RefreshAttention(ctx, machine); err != nil && out != status.AttentionUnchanged {
		t.Fatalf("attention after prune: %v (%v)", err, out)
	}
	after, err := e.a.Store.LatestCheck(ctx, comp)
	if err != nil || after.State != core.StateOperational {
		t.Fatalf("after prune: %+v, %v; want attention cleared", after, err)
	}
}
