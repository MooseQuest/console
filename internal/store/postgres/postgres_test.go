package postgres

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
	"github.com/moosequest/console/internal/store/historytest"
	"github.com/moosequest/console/internal/store/storetest"
)

// setup opens the store against CONSOLE_TEST_POSTGRES_DSN, runs migrations
// (via Open), and truncates the tables for test isolation. It skips the test
// when no DSN is configured so `go test` stays green without a database.
func setup(t *testing.T) (*Store, context.Context) {
	t.Helper()
	dsn := os.Getenv("CONSOLE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set CONSOLE_TEST_POSTGRES_DSN to run Postgres store tests")
	}
	ctx := context.Background()
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	if _, err := st.db.ExecContext(ctx, `TRUNCATE checks, components, flags, agent_sessions, agent_session_daily RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return st, ctx
}

func TestFlagRoundtrip(t *testing.T) {
	st, ctx := setup(t)

	in := core.Flag{
		Key:         "f1",
		Description: "first flag",
		Enabled:     true,
		Scope:       core.ScopeExperiment,
		Rollout:     42,
		Variants: []core.Variant{
			{Key: "on", Value: "true", Weight: 70},
			{Key: "off", Value: "false", Weight: 30},
		},
		Cohort:     "beta-cohort",
		Experiment: "exp-1",
	}
	if err := st.CreateFlag(ctx, in); err != nil {
		t.Fatalf("create flag: %v", err)
	}

	got, err := st.GetFlag(ctx, "f1")
	if err != nil {
		t.Fatalf("get flag: %v", err)
	}
	if got.Key != in.Key || got.Description != in.Description || got.Enabled != in.Enabled ||
		got.Scope != in.Scope || got.Rollout != in.Rollout || got.Cohort != in.Cohort ||
		got.Experiment != in.Experiment {
		t.Fatalf("flag mismatch: got %+v want %+v", got, in)
	}
	if len(got.Variants) != 2 || got.Variants[0] != in.Variants[0] || got.Variants[1] != in.Variants[1] {
		t.Fatalf("variants mismatch: got %+v", got.Variants)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not set: %+v", got)
	}
	if got.CreatedAt.Location() != time.UTC {
		t.Fatalf("created_at not UTC: %v", got.CreatedAt.Location())
	}
}

func TestFlagNotFound(t *testing.T) {
	st, ctx := setup(t)

	if _, err := st.GetFlag(ctx, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("get: want ErrNotFound, got %v", err)
	}
	if err := st.UpdateFlag(ctx, core.Flag{Key: "missing"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("update: want ErrNotFound, got %v", err)
	}
	if err := st.DeleteFlag(ctx, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("delete: want ErrNotFound, got %v", err)
	}
}

func TestFlagConflict(t *testing.T) {
	st, ctx := setup(t)

	f := core.Flag{Key: "dup"}
	if err := st.CreateFlag(ctx, f); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := st.CreateFlag(ctx, f); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("create dup: want ErrConflict, got %v", err)
	}
}

func TestFlagUpdate(t *testing.T) {
	st, ctx := setup(t)

	created := time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Microsecond)
	in := core.Flag{Key: "u1", Description: "old", CreatedAt: created, UpdatedAt: created}
	if err := st.CreateFlag(ctx, in); err != nil {
		t.Fatalf("create: %v", err)
	}

	in.Description = "new"
	in.Enabled = true
	in.UpdatedAt = time.Time{} // force now()
	if err := st.UpdateFlag(ctx, in); err != nil {
		t.Fatalf("update: %v", err)
	}

	got, err := st.GetFlag(ctx, "u1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Description != "new" || !got.Enabled {
		t.Fatalf("update not applied: %+v", got)
	}
	if !got.CreatedAt.Equal(created) {
		t.Fatalf("created_at not preserved: got %v want %v", got.CreatedAt, created)
	}
	if !got.UpdatedAt.After(created) {
		t.Fatalf("updated_at not advanced: got %v", got.UpdatedAt)
	}
}

func TestFlagListAndDelete(t *testing.T) {
	st, ctx := setup(t)

	for _, k := range []string{"b", "a", "c"} {
		if err := st.CreateFlag(ctx, core.Flag{Key: k}); err != nil {
			t.Fatalf("create %s: %v", k, err)
		}
	}
	flags, err := st.ListFlags(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(flags) != 3 || flags[0].Key != "a" || flags[1].Key != "b" || flags[2].Key != "c" {
		t.Fatalf("list order wrong: %+v", flags)
	}

	if err := st.DeleteFlag(ctx, "b"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	flags, _ = st.ListFlags(ctx)
	if len(flags) != 2 {
		t.Fatalf("after delete want 2, got %d", len(flags))
	}
}

func TestComponentRoundtrip(t *testing.T) {
	st, ctx := setup(t)

	in := core.Component{
		Key:         "c1",
		Name:        "API",
		Description: "the api",
		Provider:    "http",
		Config:      map[string]string{"url": "https://example.com", "timeout": "5s"},
	}
	if err := st.CreateComponent(ctx, in); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := st.GetComponent(ctx, "c1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != in.Name || got.Description != in.Description || got.Provider != in.Provider {
		t.Fatalf("component mismatch: %+v", got)
	}
	if len(got.Config) != 2 || got.Config["url"] != "https://example.com" || got.Config["timeout"] != "5s" {
		t.Fatalf("config mismatch: %+v", got.Config)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not set: %+v", got)
	}
}

func TestComponentNotFoundAndConflict(t *testing.T) {
	st, ctx := setup(t)

	if _, err := st.GetComponent(ctx, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("get: want ErrNotFound, got %v", err)
	}
	if err := st.UpdateComponent(ctx, core.Component{Key: "missing"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("update: want ErrNotFound, got %v", err)
	}
	if err := st.DeleteComponent(ctx, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("delete: want ErrNotFound, got %v", err)
	}

	c := core.Component{Key: "dup"}
	if err := st.CreateComponent(ctx, c); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := st.CreateComponent(ctx, c); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("create dup: want ErrConflict, got %v", err)
	}
}

func TestComponentUpdate(t *testing.T) {
	st, ctx := setup(t)

	created := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Microsecond)
	in := core.Component{Key: "cu", Name: "old", CreatedAt: created, UpdatedAt: created}
	if err := st.CreateComponent(ctx, in); err != nil {
		t.Fatalf("create: %v", err)
	}
	in.Name = "new"
	in.Config = map[string]string{"k": "v"}
	in.UpdatedAt = time.Time{}
	if err := st.UpdateComponent(ctx, in); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err := st.GetComponent(ctx, "cu")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "new" || got.Config["k"] != "v" {
		t.Fatalf("update not applied: %+v", got)
	}
	if !got.CreatedAt.Equal(created) {
		t.Fatalf("created_at not preserved: %v", got.CreatedAt)
	}
	if !got.UpdatedAt.After(created) {
		t.Fatalf("updated_at not advanced: %v", got.UpdatedAt)
	}
}

func TestComponentList(t *testing.T) {
	st, ctx := setup(t)

	for _, k := range []string{"z", "x", "y"} {
		if err := st.CreateComponent(ctx, core.Component{Key: k}); err != nil {
			t.Fatalf("create %s: %v", k, err)
		}
	}
	comps, err := st.ListComponents(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(comps) != 3 || comps[0].Key != "x" || comps[1].Key != "y" || comps[2].Key != "z" {
		t.Fatalf("list order wrong: %+v", comps)
	}
}

func TestChecks(t *testing.T) {
	st, ctx := setup(t)

	// Checks reference components via FK; create the components first.
	for _, k := range []string{"api", "db"} {
		if err := st.CreateComponent(ctx, core.Component{Key: k}); err != nil {
			t.Fatalf("create component %s: %v", k, err)
		}
	}

	// No checks yet.
	if _, err := st.LatestCheck(ctx, "api"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("latest with no checks: want ErrNotFound, got %v", err)
	}

	base := time.Now().UTC().Truncate(time.Microsecond)
	checks := []core.Check{
		{Component: "api", State: core.StateOperational, Message: "ok", Latency: 10 * time.Millisecond, CheckedAt: base.Add(-2 * time.Minute)},
		{Component: "api", State: core.StateDegraded, Message: "slow", Latency: 200 * time.Millisecond, CheckedAt: base.Add(-1 * time.Minute)},
		{Component: "api", State: core.StateDown, Message: "down", Latency: 0, CheckedAt: base},
		{Component: "db", State: core.StateOperational, Message: "fine", Latency: 5 * time.Millisecond, CheckedAt: base.Add(-30 * time.Second)},
	}
	for _, c := range checks {
		if err := st.RecordCheck(ctx, c); err != nil {
			t.Fatalf("record: %v", err)
		}
	}

	latest, err := st.LatestCheck(ctx, "api")
	if err != nil {
		t.Fatalf("latest check: %v", err)
	}
	if latest.State != core.StateDown || latest.Message != "down" {
		t.Fatalf("latest api wrong: %+v", latest)
	}
	if !latest.CheckedAt.Equal(base) {
		t.Fatalf("latest checked_at mismatch: got %v want %v", latest.CheckedAt, base)
	}

	all, err := st.LatestChecks(ctx)
	if err != nil {
		t.Fatalf("latest checks: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("want 2 latest checks, got %d: %+v", len(all), all)
	}
	byComp := map[string]core.Check{}
	for _, c := range all {
		byComp[c.Component] = c
	}
	if byComp["api"].State != core.StateDown {
		t.Fatalf("api latest wrong: %+v", byComp["api"])
	}
	if byComp["db"].State != core.StateOperational || byComp["db"].Latency != 5*time.Millisecond {
		t.Fatalf("db latest wrong: %+v", byComp["db"])
	}
}

func TestPing(t *testing.T) {
	st, ctx := setup(t)
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func TestComponentGroupAndLabels(t *testing.T) {
	st, ctx := setup(t)

	in := core.Component{
		Key: "g1", Name: "G1", Provider: "http",
		Group:  "payments",
		Labels: map[string]string{"team.owner": "platform", "tier": "1"},
	}
	if err := st.CreateComponent(ctx, in); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := st.GetComponent(ctx, "g1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Group != "payments" || len(got.Labels) != 2 || got.Labels["team.owner"] != "platform" {
		t.Fatalf("roundtrip: group=%q labels=%v", got.Group, got.Labels)
	}

	got.Group = "billing"
	got.Labels = map[string]string{"tier": "2"}
	if err := st.UpdateComponent(ctx, got); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _ = st.GetComponent(ctx, "g1")
	if got.Group != "billing" || len(got.Labels) != 1 || got.Labels["tier"] != "2" {
		t.Fatalf("after update: group=%q labels=%v", got.Group, got.Labels)
	}

	if err := st.CreateComponent(ctx, core.Component{Key: "plain", Name: "Plain"}); err != nil {
		t.Fatal(err)
	}
	plain, _ := st.GetComponent(ctx, "plain")
	if plain.Group != "" || plain.Labels != nil {
		t.Fatalf("plain: group=%q labels=%v", plain.Group, plain.Labels)
	}
}

// TestMigrateLegacyComponentsKeepsData recreates the components table as older
// releases had it (no group or labels), seeds a row, and re-opens the store.
func TestMigrateLegacyComponentsKeepsData(t *testing.T) {
	st, ctx := setup(t)
	dsn := os.Getenv("CONSOLE_TEST_POSTGRES_DSN")

	for _, q := range []string{
		`ALTER TABLE components DROP COLUMN grp`,
		`ALTER TABLE components DROP COLUMN labels`,
		`INSERT INTO components (key, name, description, provider, config, created_at, updated_at)
		 VALUES ('old', 'Old API', 'pre-upgrade', 'http', '{"url":"https://example.com"}', now(), now())`,
	} {
		if _, err := st.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// Open twice: the migration must be idempotent.
	for i := 0; i < 2; i++ {
		st2, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("reopen #%d: %v", i, err)
		}
		got, err := st2.GetComponent(ctx, "old")
		if err != nil {
			t.Fatalf("get #%d: %v", i, err)
		}
		if got.Name != "Old API" || got.Description != "pre-upgrade" || got.Config["url"] != "https://example.com" ||
			got.Group != "" || got.Labels != nil {
			t.Fatalf("legacy row changed: %+v", got)
		}
		st2.Close()
	}
}

func TestChecksValuesAndUnit(t *testing.T) {
	st, ctx := setup(t)
	for _, k := range []string{"api", "db"} {
		if err := st.CreateComponent(ctx, core.Component{Key: k}); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().UTC().Truncate(time.Microsecond)
	vc := core.Check{Component: "api", State: core.StateOperational, CheckedAt: base,
		Values: map[string]float64{"depth": 12, "ratio": 0.1}, Unit: "jobs"}
	for _, c := range []core.Check{
		{Component: "db", State: core.StateOperational, CheckedAt: base},
		vc,
	} {
		if err := st.RecordCheck(ctx, c); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	got, err := st.LatestCheck(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Values, vc.Values) || got.Unit != "jobs" {
		t.Fatalf("LatestCheck: %+v", got)
	}
	all, err := st.LatestChecks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range all {
		switch c.Component {
		case "api":
			if !reflect.DeepEqual(c.Values, vc.Values) || c.Unit != "jobs" {
				t.Errorf("LatestChecks api: %+v", c)
			}
		case "db":
			if c.Values != nil || c.Unit != "" {
				t.Errorf("LatestChecks db: %+v", c)
			}
		}
	}
	var nulls int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checks WHERE vals IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("rows with NULL vals = %d (err %v), want 1", nulls, err)
	}
}

// TestMigrateLegacyChecksTable recreates the checks table as v0.9.0 had it (no
// vals or unit), seeds a row, and re-opens the store twice.
func TestMigrateLegacyChecksTable(t *testing.T) {
	st, ctx := setup(t)
	dsn := os.Getenv("CONSOLE_TEST_POSTGRES_DSN")

	for _, q := range []string{
		`ALTER TABLE checks DROP COLUMN vals`,
		`ALTER TABLE checks DROP COLUMN unit`,
		`ALTER TABLE checks DROP COLUMN observed_at`,
		`INSERT INTO components (key, created_at, updated_at) VALUES ('old', now(), now())`,
		`INSERT INTO checks (component, state, message, latency, checked_at) VALUES ('old', 3, 'was down', 7, now() - interval '1 hour')`,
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
		got, err := st2.LatestCheck(ctx, "old")
		if err != nil {
			t.Fatalf("latest #%d: %v", i, err)
		}
		if i == 0 && (got.State != core.StateDown || got.Message != "was down" || got.Values != nil || got.Unit != "") {
			t.Fatalf("legacy row changed: %+v", got)
		}
		want := core.Check{Component: "old", State: core.StateOperational, Values: map[string]float64{"depth": float64(i + 1)}, Unit: "jobs"}
		if err := st2.RecordCheck(ctx, want); err != nil {
			t.Fatalf("record #%d: %v", i, err)
		}
		got, err = st2.LatestCheck(ctx, "old")
		if err != nil || !reflect.DeepEqual(got.Values, want.Values) || got.Unit != "jobs" {
			t.Fatalf("new row #%d: %+v (err %v)", i, got, err)
		}
		st2.Close()
	}
	// An older binary names its columns and omits the new ones.
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO checks (component, state, message, latency, checked_at) VALUES ('old', 1, 'old binary', 0, now())`); err != nil {
		t.Fatalf("older-binary insert: %v", err)
	}
	assertChecksColumns(t, st, "vals", "unit", "observed_at")
	assertHistoryIndex(t, st)
	st3, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	if c, err := st3.LatestCheck(ctx, "old"); err != nil || c.Message != "old binary" || c.ObservedAt != nil {
		t.Fatalf("row written by older binary: %+v (err %v)", c, err)
	}
}

// TestMigrateChecksFromPost146 drops only observed_at (the post-#146 shape),
// seeds a row, and re-opens the store twice.
func TestMigrateChecksFromPost146(t *testing.T) {
	st, ctx := setup(t)
	dsn := os.Getenv("CONSOLE_TEST_POSTGRES_DSN")

	for _, q := range []string{
		`ALTER TABLE checks DROP COLUMN observed_at`,
		`INSERT INTO components (key, created_at, updated_at) VALUES ('old', now(), now())`,
		`INSERT INTO checks (component, state, message, latency, checked_at, vals, unit) VALUES ('old', 2, 'post146', 3, now() - interval '1 hour', '{"depth":4}', 'jobs')`,
	} {
		if _, err := st.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	obs := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	for i := 0; i < 2; i++ {
		st2, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("reopen #%d: %v", i, err)
		}
		hist, err := st2.ListChecks(ctx, "old", time.Time{}, 10)
		if err != nil {
			t.Fatalf("ListChecks #%d: %v", i, err)
		}
		old := hist[len(hist)-1]
		if old.Message != "post146" || old.Values["depth"] != 4 || old.Unit != "jobs" || old.ObservedAt != nil {
			t.Fatalf("post-#146 row changed on open #%d: %+v", i, old)
		}
		want := core.Check{Component: "old", State: core.StateOperational, ObservedAt: &obs}
		if err := st2.RecordCheck(ctx, want); err != nil {
			t.Fatalf("record #%d: %v", i, err)
		}
		got, err := st2.LatestCheck(ctx, "old")
		if err != nil || got.ObservedAt == nil || !got.ObservedAt.Equal(obs) {
			t.Fatalf("new row #%d: %+v (err %v)", i, got, err)
		}
		st2.Close()
	}
	assertChecksColumns(t, st, "vals", "unit", "observed_at")
	assertHistoryIndex(t, st)
	// A post-#146 binary names vals and unit but not observed_at.
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO checks (component, state, message, latency, checked_at, vals, unit) VALUES ('old', 1, 'post146 binary', 0, now(), '{"a":1}', 'ms')`); err != nil {
		t.Fatalf("post-#146 insert: %v", err)
	}
	c, err := st.LatestCheck(ctx, "old")
	if err != nil || c.Message != "post146 binary" || c.ObservedAt != nil {
		t.Fatalf("row written by post-#146 binary: %+v (err %v)", c, err)
	}
	var nulls int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checks WHERE observed_at IS NULL`).Scan(&nulls); err != nil || nulls != 2 {
		t.Errorf("rows with NULL observed_at = %d (err %v), want 2", nulls, err)
	}
}

func assertChecksColumns(t *testing.T, st *Store, want ...string) {
	t.Helper()
	for _, col := range want {
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_name = 'checks' AND column_name = $1`, col).Scan(&n); err != nil || n != 1 {
			t.Errorf("checks.%s present = %d (err %v), want 1", col, n, err)
		}
	}
}

// assertHistoryIndex checks the (component, checked_at DESC, id DESC) index
// that serves history and pruning exists.
func assertHistoryIndex(t *testing.T, st *Store) {
	t.Helper()
	var def string
	if err := st.db.QueryRow(`SELECT indexdef FROM pg_indexes WHERE tablename = 'checks' AND indexname = 'checks_component_time'`).Scan(&def); err != nil {
		t.Fatalf("history index missing: %v", err)
	}
	if !strings.Contains(def, "(component, checked_at DESC, id DESC)") {
		t.Errorf("history index definition = %s", def)
	}
}

// TestCheckHistory runs the shared history, observed_at and prune contract.
func TestCheckHistory(t *testing.T) {
	historytest.Run(t, func(t *testing.T) (historytest.Backend, context.Context) {
		return setup(t)
	})
}

// TestSessionStoreContract runs the shared agent-session contract.
func TestSessionStoreContract(t *testing.T) {
	storetest.RunSessionStoreContract(t, func(t *testing.T) (store.SessionStore, context.Context) {
		return setup(t)
	})
}

func assertSessionsSchema(t *testing.T, st *Store) {
	t.Helper()
	rows, err := st.db.Query(`SELECT column_name FROM information_schema.columns WHERE table_name = 'agent_sessions' ORDER BY ordinal_position`)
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
	want := []string{"machine", "session_id", "session_kind", "state", "waiting_for", "permission_mode", "model", "version",
		"name", "repo", "worktree", "started_at", "last_event_at", "updated_at", "cost_usd_est", "cost_source",
		"tokens_in", "tokens_out", "tokens_cache_read", "tokens_cache_creation", "api_errors", "retries_exhausted",
		"tool_failures", "permission_prompts", "subagents_running", "subagents_done", "workflow_runs", "compactions"}
	if !reflect.DeepEqual(cols, want) {
		t.Errorf("agent_sessions columns = %v", cols)
	}
	var def string
	if err := st.db.QueryRow(`SELECT indexdef FROM pg_indexes WHERE tablename = 'agent_sessions' AND indexname = 'idx_agent_sessions_machine_last_event'`).Scan(&def); err != nil {
		t.Fatalf("sessions index missing: %v", err)
	}
	if !strings.Contains(def, "(machine, last_event_at DESC)") {
		t.Errorf("sessions index definition = %s", def)
	}
	var pk string
	if err := st.db.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'agent_sessions'::regclass AND contype = 'p'`).Scan(&pk); err != nil || pk != "PRIMARY KEY (machine, session_id)" {
		t.Errorf("primary key = %q (err %v)", pk, err)
	}
}

// migrateToSessions drops agent_sessions (the pre-#159 shape), applies seed,
// then opens the store twice and checks the table returns and works.
func migrateToSessions(t *testing.T, seed []string, wantChecks []string) {
	st, ctx := setup(t)
	dsn := os.Getenv("CONSOLE_TEST_POSTGRES_DSN")
	for _, q := range append([]string{`DROP TABLE agent_sessions`}, seed...) {
		if _, err := st.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		st2, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("reopen #%d: %v", i, err)
		}
		assertSessionsSchema(t, st2)
		if c, err := st2.LatestCheck(ctx, "old"); err != nil || c.Component != "old" {
			t.Fatalf("open #%d: legacy check %+v (err %v)", i, c, err)
		}
		in := core.AgentSession{Machine: "machine-a", SessionID: "s1", State: core.SessionWorking, LastEventAt: base.Add(time.Duration(i) * time.Second)}
		if applied, err := st2.UpsertSession(ctx, in); err != nil || !applied {
			t.Fatalf("open #%d: UpsertSession applied=%v err=%v", i, applied, err)
		}
		got, err := st2.ListSessions(ctx, core.SessionFilter{})
		if err != nil || len(got) != 1 || !got[0].LastEventAt.Equal(in.LastEventAt) {
			t.Fatalf("open #%d: ListSessions = %+v (err %v)", i, got, err)
		}
		st2.Close()
	}
	assertChecksColumns(t, st, wantChecks...)
	assertHistoryIndex(t, st)
	// An older binary names its columns and never mentions agent_sessions.
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO checks (component, state, message, latency, checked_at) VALUES ('old', 1, 'old binary', 0, now())`); err != nil {
		t.Fatalf("older-binary insert: %v", err)
	}
}

// TestMigrateAgentSessionsFromV090 starts from the v0.9.0 checks shape.
func TestMigrateAgentSessionsFromV090(t *testing.T) {
	migrateToSessions(t, []string{
		`ALTER TABLE checks DROP COLUMN vals`,
		`ALTER TABLE checks DROP COLUMN unit`,
		`ALTER TABLE checks DROP COLUMN observed_at`,
		`INSERT INTO components (key, created_at, updated_at) VALUES ('old', now(), now())`,
		`INSERT INTO checks (component, state, message, latency, checked_at) VALUES ('old', 3, 'was down', 7, now() - interval '1 hour')`,
	}, []string{"vals", "unit", "observed_at"})
}

// TestMigrateAgentSessionsFromCurrentMain starts from main after #147 (checks
// has observed_at). The Postgres schema has no other tables from #144.
func TestMigrateAgentSessionsFromCurrentMain(t *testing.T) {
	migrateToSessions(t, []string{
		`INSERT INTO components (key, created_at, updated_at) VALUES ('old', now(), now())`,
		`INSERT INTO checks (component, state, message, latency, checked_at, vals, unit, observed_at) VALUES ('old', 2, 'main', 3, now() - interval '1 hour', '{"depth":4}', 'jobs', now() - interval '2 hours')`,
	}, []string{"vals", "unit", "observed_at"})
}

// TestSessionErrorHidesRow checks a server error is reduced to its SQLSTATE so
// a constraint message that echoes the row never reaches a caller. It needs no
// database.
func TestSessionErrorHidesRow(t *testing.T) {
	pgErr := &pgconn.PgError{Code: "23505", Message: "duplicate key", Detail: "Key (machine, session_id)=(machine-a, secret-id) already exists."}
	got := sessionErr("upsert session", pgErr)
	if strings.Contains(got.Error(), "secret-id") || !strings.Contains(got.Error(), "23505") {
		t.Fatalf("error = %q", got)
	}
	cancel := sessionErr("upsert session", context.Canceled)
	if !errors.Is(cancel, context.Canceled) {
		t.Fatalf("non-server errors must stay wrapped: %v", cancel)
	}
}
