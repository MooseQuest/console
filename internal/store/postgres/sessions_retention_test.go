package postgres

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store/storetest"
)

// retentionBackend adds the contract's test hook to a Store.
type retentionBackend struct{ *Store }

func (b retentionBackend) BackdateUpdatedAt(ctx context.Context, machine, sessionID string, at time.Time) error {
	_, err := b.db.ExecContext(ctx, `UPDATE agent_sessions SET updated_at = $1 WHERE machine = $2 AND session_id = $3`,
		at.UTC(), machine, sessionID)
	return err
}

// TestSessionRetentionContract runs the shared retention contract.
func TestSessionRetentionContract(t *testing.T) {
	storetest.RunSessionRetentionContract(t, func(t *testing.T) (storetest.RetentionBackend, context.Context) {
		st, ctx := setup(t)
		return retentionBackend{st}, ctx
	})
}

func assertDailySchema(t *testing.T, st *Store) {
	t.Helper()
	rows, err := st.db.Query(`SELECT column_name FROM information_schema.columns WHERE table_name = 'agent_session_daily' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	want := []string{"machine", "day", "cost_source", "sessions", "cost_usd_est", "tokens_in", "tokens_out",
		"tokens_cache_read", "tokens_cache_creation", "finalized", "computed_at"}
	if !reflect.DeepEqual(cols, want) {
		t.Errorf("agent_session_daily columns = %v", cols)
	}
	var def string
	if err := st.db.QueryRow(`SELECT indexdef FROM pg_indexes WHERE tablename = 'agent_session_daily' AND indexname = 'idx_agent_session_daily_day'`).Scan(&def); err != nil {
		t.Fatalf("daily index missing: %v", err)
	}
	if !strings.Contains(def, "(day)") {
		t.Errorf("daily index definition = %s", def)
	}
	var pk string
	if err := st.db.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'agent_session_daily'::regclass AND contype = 'p'`).Scan(&pk); err != nil || pk != "PRIMARY KEY (machine, day, cost_source)" {
		t.Errorf("primary key = %q (err %v)", pk, err)
	}
}

// TestMigrateAgentSessionDailyFromPost159 drops the rollup table (the shape
// after #159) with a legacy session in place, then opens the store twice: the
// table returns, the session is untouched, and the new table works.
func TestMigrateAgentSessionDailyFromPost159(t *testing.T) {
	st, ctx := setup(t)
	dsn := os.Getenv("CONSOLE_TEST_POSTGRES_DSN")
	for _, q := range []string{
		`DROP TABLE agent_session_daily`,
		`INSERT INTO agent_sessions (machine, session_id, state, last_event_at, updated_at, cost_usd_est, cost_source, tokens_in)
		 VALUES ('machine-a', 'legacy', 'stopped', '2026-05-01T10:00:00Z', '2026-05-01T10:00:00Z', 1.5, 'api', 42)`,
	} {
		if _, err := st.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i := 0; i < 2; i++ {
		st2, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("reopen #%d: %v", i, err)
		}
		assertDailySchema(t, st2)
		assertSessionsSchema(t, st2)
		got, err := st2.ListSessions(ctx, core.SessionFilter{})
		if err != nil || len(got) != 1 || got[0].SessionID != "legacy" || *got[0].Usage.TokensIn != 42 {
			t.Fatalf("open #%d: legacy session = %+v (err %v)", i, got, err)
		}
		from, to, _ := core.DayBounds("2026-05-01", time.UTC)
		if n, err := st2.RollupSessionDay(ctx, "2026-05-01", from, to, false); err != nil || n != 1 {
			t.Fatalf("open #%d: rollup n=%d err=%v", i, n, err)
		}
		rolled, err := st2.ListSessionRollups(ctx, "2026-05-01", "2026-05-01")
		if err != nil || len(rolled) != 1 || rolled[0].CostUSDEst != 1.5 || rolled[0].CostSource != "api" {
			t.Fatalf("open #%d: rollup = %+v (err %v)", i, rolled, err)
		}
		st2.Close()
	}
}

// TestFreshDatabaseHasDailyTable covers a database created by this binary.
func TestFreshDatabaseHasDailyTable(t *testing.T) {
	st, _ := setup(t)
	assertDailySchema(t, st)
}
