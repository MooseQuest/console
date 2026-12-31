package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
	"github.com/moosequest/console/internal/store/storetest"
)

// retentionBackend adds the contract's test hook to a Store.
type retentionBackend struct{ *Store }

func (b retentionBackend) BackdateUpdatedAt(ctx context.Context, machine, sessionID string, at time.Time) error {
	_, err := b.db.ExecContext(ctx, `UPDATE agent_sessions SET updated_at = ?1 WHERE machine = ?2 AND session_id = ?3`,
		fmtKeyTime(at), machine, sessionID)
	return err
}

// TestSessionRetentionContract runs the shared retention contract.
func TestSessionRetentionContract(t *testing.T) {
	storetest.RunSessionRetentionContract(t, func(t *testing.T) (storetest.RetentionBackend, context.Context) {
		return retentionBackend{newStore(t)}, context.Background()
	})
}

// TestSessionRetentionContractFile runs it on a file database, which uses
// separate writer and reader pools.
func TestSessionRetentionContractFile(t *testing.T) {
	storetest.RunSessionRetentionContract(t, func(t *testing.T) (storetest.RetentionBackend, context.Context) {
		s, err := Open(context.Background(), filepath.Join(t.TempDir(), "retention.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return retentionBackend{s}, context.Background()
	})
}

// post159Schema is current main plus agent_sessions: the database a binary
// built from #159 leaves, before the daily rollup table exists.
const post159Schema = currentMainSchema + `;
CREATE TABLE agent_sessions (
	machine TEXT NOT NULL, session_id TEXT NOT NULL, session_kind TEXT NOT NULL DEFAULT '', state TEXT NOT NULL,
	waiting_for TEXT NOT NULL DEFAULT '', permission_mode TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
	version TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '', repo TEXT NOT NULL DEFAULT '', worktree TEXT NOT NULL DEFAULT '',
	started_at TEXT, last_event_at TEXT NOT NULL, updated_at TEXT NOT NULL, cost_usd_est REAL NOT NULL DEFAULT 0, cost_source TEXT,
	tokens_in INTEGER NOT NULL DEFAULT 0, tokens_out INTEGER NOT NULL DEFAULT 0, tokens_cache_read INTEGER NOT NULL DEFAULT 0,
	tokens_cache_creation INTEGER NOT NULL DEFAULT 0, api_errors INTEGER NOT NULL DEFAULT 0, retries_exhausted INTEGER NOT NULL DEFAULT 0,
	tool_failures INTEGER NOT NULL DEFAULT 0, permission_prompts INTEGER NOT NULL DEFAULT 0, subagents_running INTEGER NOT NULL DEFAULT 0,
	subagents_done INTEGER NOT NULL DEFAULT 0, workflow_runs INTEGER NOT NULL DEFAULT 0, compactions INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (machine, session_id)
);
CREATE INDEX idx_agent_sessions_machine_last_event ON agent_sessions (machine, last_event_at DESC);
INSERT INTO agent_sessions (machine, session_id, state, last_event_at, updated_at, cost_usd_est, cost_source, tokens_in)
	VALUES ('machine-a', 'legacy', 'stopped', '2026-05-01T10:00:00.000000000Z', '2026-05-01T10:00:00.000000000Z', 1.5, 'api', 42);`

var dailyColumns = []string{"machine", "day", "cost_source", "sessions", "cost_usd_est", "tokens_in", "tokens_out",
	"tokens_cache_read", "tokens_cache_creation", "finalized", "computed_at"}

func assertDailySchema(t *testing.T, db *sql.DB) {
	t.Helper()
	if got := tableColumns(t, db, "agent_session_daily"); !reflect.DeepEqual(got, dailyColumns) {
		t.Errorf("agent_session_daily columns = %v", got)
	}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('agent_session_daily') WHERE pk > 0 ORDER BY pk`)
	if err != nil {
		t.Fatal(err)
	}
	var pk []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		pk = append(pk, c)
	}
	rows.Close()
	if !reflect.DeepEqual(pk, []string{"machine", "day", "cost_source"}) {
		t.Errorf("agent_session_daily primary key = %v", pk)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_index_list('agent_session_daily') WHERE name = 'idx_agent_session_daily_day'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("daily index present = %d (err %v), want 1", n, err)
	}
}

// TestMigrateAgentSessionDailyFromPost159 opens a database that has agent_sessions
// but no rollup table, twice: the table and index appear, nothing else changes,
// and an older binary's insert into agent_sessions still works.
func TestMigrateAgentSessionDailyFromPost159(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "post159.db")
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, post159Schema); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	if got := tableColumns(t, raw, "agent_session_daily"); len(got) != 0 {
		t.Fatalf("seed already has the rollup table: %v", got)
	}
	raw.Close()

	for i := 0; i < 2; i++ {
		s, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		assertDailySchema(t, s.db)
		assertSessionsSchema(t, s.db)
		got, err := s.ListSessions(ctx, core.SessionFilter{})
		if err != nil || len(got) != 1 || got[0].SessionID != "legacy" || *got[0].Usage.TokensIn != 42 {
			t.Fatalf("open #%d: legacy session = %+v (err %v)", i, got, err)
		}
		// The new table is usable end to end on the migrated database.
		from, to, _ := core.DayBounds("2026-05-01", time.UTC)
		if n, err := s.RollupSessionDay(ctx, "2026-05-01", from, to, false); err != nil || n != 1 {
			t.Fatalf("open #%d: rollup n=%d err=%v", i, n, err)
		}
		rolled, err := s.ListSessionRollups(ctx, "2026-05-01", "2026-05-01")
		if err != nil || len(rolled) != 1 || rolled[0].CostUSDEst != 1.5 || rolled[0].CostSource != "api" {
			t.Fatalf("open #%d: rollup = %+v (err %v)", i, rolled, err)
		}
		s.Close()
	}

	raw, err = sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// An older binary names its columns and never mentions the new table.
	if _, err := raw.ExecContext(ctx, `INSERT INTO agent_sessions (machine, session_id, state, last_event_at, updated_at)
		VALUES ('machine-a', 'old-binary', 'working', '2026-05-02T10:00:00.000000000Z', '2026-05-02T10:00:00.000000000Z')`); err != nil {
		t.Fatalf("older-binary insert: %v", err)
	}
}

// TestFreshDatabaseHasDailyTable covers a database created by this binary.
func TestFreshDatabaseHasDailyTable(t *testing.T) {
	s := newStore(t)
	assertDailySchema(t, s.db)
	var _ store.SessionRetention = s
}
