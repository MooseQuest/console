package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

var _ store.SessionStore = (*Store)(nil)

var sessionCounters = []struct {
	col string
	ptr func(*core.SessionUsage) **int64
}{
	{"tokens_in", func(u *core.SessionUsage) **int64 { return &u.TokensIn }},
	{"tokens_out", func(u *core.SessionUsage) **int64 { return &u.TokensOut }},
	{"tokens_cache_read", func(u *core.SessionUsage) **int64 { return &u.TokensCacheRead }},
	{"tokens_cache_creation", func(u *core.SessionUsage) **int64 { return &u.TokensCacheCreation }},
	{"api_errors", func(u *core.SessionUsage) **int64 { return &u.APIErrors }},
	{"retries_exhausted", func(u *core.SessionUsage) **int64 { return &u.RetriesExhausted }},
	{"tool_failures", func(u *core.SessionUsage) **int64 { return &u.ToolFailures }},
	{"permission_prompts", func(u *core.SessionUsage) **int64 { return &u.PermissionPrompts }},
	{"subagents_running", func(u *core.SessionUsage) **int64 { return &u.SubagentsRunning }},
	{"subagents_done", func(u *core.SessionUsage) **int64 { return &u.SubagentsDone }},
	{"workflow_runs", func(u *core.SessionUsage) **int64 { return &u.WorkflowRuns }},
	{"compactions", func(u *core.SessionUsage) **int64 { return &u.Compactions }},
}

const (
	pCostUSD    = 15
	pCostSource = 16
	pCounter0   = 17
)

// The explicit casts matter: without them Postgres infers int4 for a
// parameter used in COALESCE(..., 0) and rejects counters above 2^31.
var upsertSessionSQL = func() string {
	cols := `machine, session_id, session_kind, state, waiting_for, permission_mode, model, version, name, repo, worktree, started_at, last_event_at, updated_at, cost_usd_est, cost_source`
	vals := `$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::timestamptz, $13::timestamptz, $14::timestamptz, COALESCE($15::double precision, 0), $16::text`
	set := `session_kind = excluded.session_kind, state = excluded.state, waiting_for = excluded.waiting_for,
		permission_mode = excluded.permission_mode, model = excluded.model, version = excluded.version,
		name = excluded.name, repo = excluded.repo, worktree = excluded.worktree,
		last_event_at = excluded.last_event_at, updated_at = excluded.updated_at,
		started_at = LEAST(agent_sessions.started_at, excluded.started_at),
		cost_usd_est = COALESCE($15::double precision, agent_sessions.cost_usd_est),
		cost_source = COALESCE($16::text, agent_sessions.cost_source)`
	for i, c := range sessionCounters {
		n := pCounter0 + i
		cols += ", " + c.col
		vals += fmt.Sprintf(", COALESCE($%d::bigint, 0)", n)
		set += fmt.Sprintf(",\n\t\t%s = COALESCE($%d::bigint, agent_sessions.%s)", c.col, n, c.col)
	}
	return `INSERT INTO agent_sessions (` + cols + `) VALUES (` + vals + `)
	ON CONFLICT (machine, session_id) DO UPDATE SET ` + set + `
	WHERE excluded.last_event_at > agent_sessions.last_event_at
		OR (excluded.last_event_at = agent_sessions.last_event_at
			AND NOT (agent_sessions.state = 'gone' AND excluded.state <> 'gone'))`
}()

// sessionErr wraps a driver error. A Postgres error can echo the failing row
// (constraint detail), so a server error is reduced to its SQLSTATE; anything
// else (a cancelled context, a closed pool) is wrapped as is.
func sessionErr(op string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("%s: postgres error %s", op, pgErr.Code)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// UpsertSession implements store.SessionStore with one conditional upsert.
func (s *Store) UpsertSession(ctx context.Context, a core.AgentSession) (bool, error) {
	args := make([]any, pCounter0-1+len(sessionCounters))
	args[0], args[1], args[2], args[3] = a.Machine, a.SessionID, a.SessionKind, a.State
	args[4], args[5], args[6], args[7] = a.WaitingFor, a.PermissionMode, a.Model, a.Version
	args[8], args[9], args[10] = a.Name, a.Repo, a.Worktree
	if a.StartedAt != nil {
		args[11] = a.StartedAt.UTC()
	}
	args[12] = a.LastEventAt.UTC()
	args[13] = time.Now().UTC()
	u := a.Usage
	args[pCostUSD-1] = u.CostUSDEst
	if a.CostSource != "" {
		args[pCostSource-1] = a.CostSource
	}
	for i, c := range sessionCounters {
		args[pCounter0-1+i] = *c.ptr(&u)
	}
	res, err := s.db.ExecContext(ctx, upsertSessionSQL, args...)
	if err != nil {
		return false, sessionErr("upsert session", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, sessionErr("upsert session", err)
	}
	return n > 0, nil
}

const sessionColumns = `machine, session_id, session_kind, state, waiting_for, permission_mode, model, version, name, repo, worktree, started_at, last_event_at, updated_at, cost_usd_est, cost_source, tokens_in, tokens_out, tokens_cache_read, tokens_cache_creation, api_errors, retries_exhausted, tool_failures, permission_prompts, subagents_running, subagents_done, workflow_runs, compactions`

// sessionDirection is the primary sort direction of a listing.
func sessionDirection(f core.SessionFilter) string {
	if f.OldestFirst {
		return "ASC"
	}
	return "DESC"
}

// ListSessions implements store.SessionStore.
func (s *Store) ListSessions(ctx context.Context, f core.SessionFilter) ([]core.AgentSession, error) {
	q := `SELECT ` + sessionColumns + ` FROM agent_sessions WHERE true`
	var args []any
	if f.Machine != "" {
		args = append(args, f.Machine)
		q += fmt.Sprintf(` AND machine = $%d`, len(args))
	}
	if states := f.EffectiveStates(); len(states) > 0 {
		marks := make([]string, len(states))
		for i, st := range states {
			args = append(args, st)
			marks[i] = fmt.Sprintf(`$%d`, len(args))
		}
		q += ` AND state IN (` + strings.Join(marks, `, `) + `)`
	}
	args = append(args, store.ClampSessionLimit(f.Limit))
	q += fmt.Sprintf(` ORDER BY last_event_at `+sessionDirection(f)+`, machine, session_id LIMIT $%d`, len(args))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, sessionErr("list sessions", err)
	}
	defer rows.Close()
	out := []core.AgentSession{}
	for rows.Next() {
		a, err := scanSession(rows)
		if err != nil {
			return nil, sessionErr("scan session", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, sessionErr("list sessions", err)
	}
	return out, nil
}

func scanSession(sc scanner) (core.AgentSession, error) {
	var (
		a         core.AgentSession
		started   sql.NullTime
		lastEvent time.Time
		updated   time.Time
		cost      float64
		source    sql.NullString
	)
	dest := []any{&a.Machine, &a.SessionID, &a.SessionKind, &a.State, &a.WaitingFor, &a.PermissionMode,
		&a.Model, &a.Version, &a.Name, &a.Repo, &a.Worktree, &started, &lastEvent, &updated, &cost, &source}
	vals := make([]int64, len(sessionCounters))
	for i := range vals {
		dest = append(dest, &vals[i])
	}
	if err := sc.Scan(dest...); err != nil {
		return a, err
	}
	if started.Valid {
		t := started.Time.UTC()
		a.StartedAt = &t
	}
	a.LastEventAt, a.UpdatedAt = lastEvent.UTC(), updated.UTC()
	a.Usage.CostUSDEst = &cost
	a.CostSource = source.String
	for i, c := range sessionCounters {
		*c.ptr(&a.Usage) = &vals[i]
	}
	return a, nil
}
