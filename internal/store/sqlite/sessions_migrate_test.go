package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

// currentMainSchema is the database as main created it after the check history
// (#147) and ingest allow-list (#144) changes, before agent_sessions: checks
// with observed_at, api_keys with ingest_allow, audit_events with detail.
const currentMainSchema = `
CREATE TABLE flags (
	key TEXT PRIMARY KEY, description TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 0,
	scope TEXT NOT NULL DEFAULT '', rollout INTEGER NOT NULL DEFAULT 0, variants TEXT NOT NULL DEFAULT '[]',
	cohort TEXT NOT NULL DEFAULT '', experiment TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE components (
	key TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '', config TEXT NOT NULL DEFAULT '{}', grp TEXT NOT NULL DEFAULT '',
	labels TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE checks (
	id INTEGER PRIMARY KEY AUTOINCREMENT, component TEXT NOT NULL, state INTEGER NOT NULL,
	message TEXT NOT NULL DEFAULT '', latency INTEGER NOT NULL DEFAULT 0, checked_at TEXT NOT NULL,
	vals TEXT, unit TEXT NOT NULL DEFAULT '', observed_at TEXT,
	FOREIGN KEY (component) REFERENCES components(key) ON DELETE CASCADE
);
CREATE INDEX idx_checks_component_checked_at ON checks (component, checked_at DESC, id DESC);
CREATE TABLE api_keys (
	id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, digest BLOB NOT NULL UNIQUE, scope TEXT NOT NULL,
	created_at TEXT NOT NULL, expires_at TEXT, last_used_at TEXT, revoked_at TEXT,
	ingest_allow TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE audit_events (
	id TEXT PRIMARY KEY, at TEXT NOT NULL, principal TEXT NOT NULL, action TEXT NOT NULL,
	target TEXT NOT NULL, request_id TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_events_at ON audit_events (at);
INSERT INTO components (key, created_at, updated_at) VALUES ('old', '2026-01-02T03:04:05Z', '2026-01-02T03:04:05Z');
INSERT INTO checks (component, state, message, latency, checked_at, vals, unit, observed_at)
	VALUES ('old', 2, 'main', 3, '2026-01-02T03:04:05Z', '{"depth":4}', 'jobs', '2026-01-02T03:04:00Z');
INSERT INTO api_keys (id, name, digest, scope, created_at, ingest_allow)
	VALUES ('k1', 'collector', x'0102', 'ingest', '2026-01-02T03:04:05.000000000Z', '["claude.machine-a.*"]');
INSERT INTO audit_events (id, at, principal, action, target) VALUES ('e1', '2026-01-02T03:04:05.000000000Z', 'admin', 'key.create', 'k1');`

var sessionTableColumns = []string{
	"machine", "session_id", "session_kind", "state", "waiting_for", "permission_mode", "model", "version",
	"name", "repo", "worktree", "started_at", "last_event_at", "updated_at", "cost_usd_est", "cost_source",
	"tokens_in", "tokens_out", "tokens_cache_read", "tokens_cache_creation", "api_errors", "retries_exhausted",
	"tool_failures", "permission_prompts", "subagents_running", "subagents_done", "workflow_runs", "compactions",
}

func tableColumns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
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
	return cols
}

// assertSessionsSchema checks the agent_sessions table, its primary key and
// the (machine, last_event_at DESC) index that serves ListSessions.
func assertSessionsSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	if got := tableColumns(t, db, "agent_sessions"); !reflect.DeepEqual(got, sessionTableColumns) {
		t.Errorf("agent_sessions columns = %v", got)
	}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('agent_sessions') WHERE pk > 0 ORDER BY pk`)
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
	if !reflect.DeepEqual(pk, []string{"machine", "session_id"}) {
		t.Errorf("agent_sessions primary key = %v", pk)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_index_list('agent_sessions') WHERE name = 'idx_agent_sessions_machine_last_event'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("sessions index present = %d (err %v), want 1", n, err)
	}
	type ic struct {
		name string
		desc int
	}
	irows, err := db.Query(`SELECT name, "desc" FROM pragma_index_xinfo('idx_agent_sessions_machine_last_event') WHERE key = 1 ORDER BY seqno`)
	if err != nil {
		t.Fatal(err)
	}
	defer irows.Close()
	var got []ic
	for irows.Next() {
		var c ic
		if err := irows.Scan(&c.name, &c.desc); err != nil {
			t.Fatal(err)
		}
		got = append(got, c)
	}
	if want := []ic{{"machine", 0}, {"last_event_at", 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sessions index columns = %v, want %v", got, want)
	}
}

// migrateToSessions seeds a database with seed, opens it twice with the new
// binary, and checks agent_sessions appears, is usable and leaves the other
// tables alone. wantChecks is the checks column list after migration.
func migrateToSessions(t *testing.T, seed string, wantChecks []string) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, seed); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	if got := tableColumns(t, raw, "agent_sessions"); len(got) != 0 {
		t.Fatalf("seed already has agent_sessions: %v", got)
	}
	var keys, audits int
	_ = raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('api_keys')`).Scan(&keys)
	_ = raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('audit_events')`).Scan(&audits)
	raw.Close()

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	// Open twice: the migration must be idempotent.
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		assertSessionsSchema(t, s.db)
		if got := tableColumns(t, s.db, "checks"); !reflect.DeepEqual(got, wantChecks) {
			t.Errorf("open #%d: checks columns = %v, want %v", i, got, wantChecks)
		}
		// The pre-existing check row is untouched.
		if c, err := s.LatestCheck(ctx, "old"); err != nil || c.Component != "old" {
			t.Fatalf("open #%d: legacy check: %+v (err %v)", i, c, err)
		}
		in := core.AgentSession{Machine: "machine-a", SessionID: "s1", State: core.SessionWorking,
			LastEventAt: base.Add(time.Duration(i) * time.Second)}
		if applied, err := s.UpsertSession(ctx, in); err != nil || !applied {
			t.Fatalf("open #%d: UpsertSession applied=%v err=%v", i, applied, err)
		}
		got, err := s.ListSessions(ctx, core.SessionFilter{})
		if err != nil || len(got) != 1 || !got[0].LastEventAt.Equal(in.LastEventAt) {
			t.Fatalf("open #%d: ListSessions = %+v (err %v)", i, got, err)
		}
		s.Close()
	}

	raw, err = sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	assertHistoryIndex(t, raw)
	// An older binary names its columns and never mentions agent_sessions.
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO checks (component, state, message, latency, checked_at) VALUES ('old', 1, 'old binary', 0, '2026-07-01T00:00:00Z')`); err != nil {
		t.Fatalf("older-binary insert: %v", err)
	}
	var msg string
	if err := raw.QueryRowContext(ctx,
		`SELECT message FROM checks WHERE component = 'old' ORDER BY checked_at DESC, id DESC LIMIT 1`).Scan(&msg); err != nil || msg != "old binary" {
		t.Fatalf("older-binary select: %q, %v", msg, err)
	}
	var k, a int
	_ = raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('api_keys')`).Scan(&k)
	_ = raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('audit_events')`).Scan(&a)
	if k < keys || a < audits {
		t.Errorf("api_keys/audit_events lost columns: %d->%d, %d->%d", keys, k, audits, a)
	}
}

func TestMigrateAgentSessionsFromV090(t *testing.T) {
	migrateToSessions(t, v090ChecksSchema,
		[]string{"id", "component", "state", "message", "latency", "checked_at", "vals", "unit", "observed_at"})
}

func TestMigrateAgentSessionsFromCurrentMain(t *testing.T) {
	migrateToSessions(t, currentMainSchema,
		[]string{"id", "component", "state", "message", "latency", "checked_at", "vals", "unit", "observed_at"})
}

// TestMigrateAgentSessionsKeepsKeys checks the #144 key and audit rows on a
// current-main database survive the open that creates agent_sessions.
func TestMigrateAgentSessionsKeepsKeys(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "main.db")
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, currentMainSchema); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		var allow string
		if err := s.db.QueryRowContext(ctx, `SELECT ingest_allow FROM api_keys WHERE id = 'k1'`).Scan(&allow); err != nil || allow != `["claude.machine-a.*"]` {
			t.Fatalf("open #%d: ingest_allow = %q (err %v)", i, allow, err)
		}
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("open #%d: audit rows = %d (err %v)", i, n, err)
		}
		s.Close()
	}
}

// TestSessionTimesAreFixedWidth pins the stored layout the upsert WHERE relies
// on: nine fractional digits, also for whole-second values.
func TestSessionTimesAreFixedWidth(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	started := base.Add(-time.Hour)
	for _, last := range []time.Time{base, base.Add(500 * time.Millisecond)} {
		in := core.AgentSession{Machine: "m", SessionID: "s" + last.Format("05.000"), State: core.SessionWorking, LastEventAt: last, StartedAt: &started}
		if _, err := s.UpsertSession(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT started_at, last_event_at, updated_at FROM agent_sessions ORDER BY session_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var a, b, c string
		if err := rows.Scan(&a, &b, &c); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{a, b, c} {
			if len(v) != len("2026-06-01T12:00:00.000000000Z") {
				t.Errorf("stored time %q is not fixed width", v)
			}
		}
		n++
	}
	if n != 2 {
		t.Fatalf("rows = %d", n)
	}
}
