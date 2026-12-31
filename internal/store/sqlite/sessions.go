package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

var _ store.SessionStore = (*Store)(nil)

// sessionCounters lists the integer usage columns in storage order; the
// pointer accessors keep UpsertSession and scanSession in step with the schema.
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

// Parameter numbers 1..14 are the fixed columns; the cost, cost source and
// counters follow. Numbered parameters let the INSERT default an absent
// counter to 0 while the UPDATE keeps the stored value for the same input.
const (
	pCostUSD    = 15
	pCostSource = 16
	pCounter0   = 17
)

var upsertSessionSQL = func() string {
	cols := `machine, session_id, session_kind, state, waiting_for, permission_mode, model, version, name, repo, worktree, started_at, last_event_at, updated_at, cost_usd_est, cost_source`
	vals := `?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, COALESCE(?15, 0), ?16`
	set := `session_kind = excluded.session_kind, state = excluded.state, waiting_for = excluded.waiting_for,
		permission_mode = excluded.permission_mode, model = excluded.model, version = excluded.version,
		name = excluded.name, repo = excluded.repo, worktree = excluded.worktree,
		last_event_at = excluded.last_event_at, updated_at = excluded.updated_at,
		started_at = CASE
			WHEN excluded.started_at IS NULL THEN agent_sessions.started_at
			WHEN agent_sessions.started_at IS NULL OR excluded.started_at < agent_sessions.started_at THEN excluded.started_at
			ELSE agent_sessions.started_at END,
		cost_usd_est = COALESCE(?15, agent_sessions.cost_usd_est),
		cost_source = COALESCE(?16, agent_sessions.cost_source)`
	for i, c := range sessionCounters {
		n := pCounter0 + i
		cols += ", " + c.col
		vals += fmt.Sprintf(", COALESCE(?%d, 0)", n)
		set += fmt.Sprintf(",\n\t\t%s = COALESCE(?%d, agent_sessions.%s)", c.col, n, c.col)
	}
	return `INSERT INTO agent_sessions (` + cols + `) VALUES (` + vals + `)
	ON CONFLICT (machine, session_id) DO UPDATE SET ` + set + `
	WHERE excluded.last_event_at > agent_sessions.last_event_at
		OR (excluded.last_event_at = agent_sessions.last_event_at
			AND NOT (agent_sessions.state = 'gone' AND excluded.state <> 'gone'))`
}()

// UpsertSession implements store.SessionStore. last_event_at is compared as
// TEXT, which is chronological because every stored time uses the fixed-width
// layout of fmtKeyTime.
func (s *Store) UpsertSession(ctx context.Context, a core.AgentSession) (bool, error) {
	args := make([]any, pCounter0-1+len(sessionCounters))
	args[0], args[1], args[2], args[3] = a.Machine, a.SessionID, a.SessionKind, a.State
	args[4], args[5], args[6], args[7] = a.WaitingFor, a.PermissionMode, a.Model, a.Version
	args[8], args[9], args[10] = a.Name, a.Repo, a.Worktree
	if a.StartedAt != nil {
		args[11] = fmtKeyTime(*a.StartedAt)
	}
	args[12] = fmtKeyTime(a.LastEventAt)
	args[13] = fmtKeyTime(time.Now())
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
		return false, fmt.Errorf("upsert session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("upsert session: %w", err)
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
	q := `SELECT ` + sessionColumns + ` FROM agent_sessions WHERE 1 = 1`
	var args []any
	if f.Machine != "" {
		q += ` AND machine = ?`
		args = append(args, f.Machine)
	}
	if states := f.EffectiveStates(); len(states) > 0 {
		q += ` AND state IN (?` + strings.Repeat(`, ?`, len(states)-1) + `)`
		for _, st := range states {
			args = append(args, st)
		}
	}
	q += ` ORDER BY last_event_at ` + sessionDirection(f) + `, machine, session_id LIMIT ?`
	args = append(args, store.ClampSessionLimit(f.Limit))
	rows, err := s.rdb.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	out := []core.AgentSession{}
	for rows.Next() {
		a, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	return out, nil
}

func scanSession(sc scanner) (core.AgentSession, error) {
	var (
		a                  core.AgentSession
		started            sql.NullString
		lastEvent, updated string
		cost               float64
		source             sql.NullString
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
	var err error
	if a.StartedAt, err = parseOptionalTime(started); err != nil {
		return a, err
	}
	if a.LastEventAt, err = time.Parse(time.RFC3339Nano, lastEvent); err != nil {
		return a, err
	}
	if a.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated); err != nil {
		return a, err
	}
	a.LastEventAt, a.UpdatedAt = a.LastEventAt.UTC(), a.UpdatedAt.UTC()
	a.Usage.CostUSDEst = &cost
	a.CostSource = source.String
	for i, c := range sessionCounters {
		*c.ptr(&a.Usage) = &vals[i]
	}
	return a, nil
}

func parseOptionalTime(s sql.NullString) (*time.Time, error) {
	t, err := parseKeyTime(s)
	if err != nil || t.IsZero() {
		return nil, err
	}
	return &t, nil
}
