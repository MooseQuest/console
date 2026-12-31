package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
	"github.com/moosequest/console/internal/store/historytest"
	"github.com/moosequest/console/internal/store/storetest"
)

var memCounter int64

// newStore opens a fresh, isolated in-memory database for a single test. Each
// store gets a uniquely named shared-cache DSN so tests do not share state.
func newStore(t *testing.T) *Store {
	t.Helper()
	dsn := fmt.Sprintf("file:memdb%d?mode=memory&cache=shared", atomic.AddInt64(&memCounter, 1))
	s, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestPing(t *testing.T) {
	s := newStore(t)
	if err := s.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestFlagRoundtrip(t *testing.T) {
	tests := []struct {
		name string
		flag core.Flag
	}{
		{
			name: "boolean flag, no variants",
			flag: core.Flag{
				Key:         "new-ui",
				Description: "the new dashboard",
				Enabled:     true,
				Scope:       core.ScopeBeta,
				Rollout:     50,
			},
		},
		{
			name: "multivariate flag with variants",
			flag: core.Flag{
				Key:     "checkout-color",
				Enabled: true,
				Scope:   core.ScopeExperiment,
				Rollout: 100,
				Variants: []core.Variant{
					{Key: "green", Value: "#0f0", Weight: 1},
					{Key: "blue", Value: "#00f", Weight: 2},
				},
				Experiment: "exp-42",
			},
		},
		{
			name: "cohort flag",
			flag: core.Flag{
				Key:    "vip",
				Scope:  core.ScopeCohort,
				Cohort: "whales",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			ctx := context.Background()
			if err := s.CreateFlag(ctx, tc.flag); err != nil {
				t.Fatalf("CreateFlag: %v", err)
			}
			got, err := s.GetFlag(ctx, tc.flag.Key)
			if err != nil {
				t.Fatalf("GetFlag: %v", err)
			}
			if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
				t.Errorf("timestamps not set: created=%v updated=%v", got.CreatedAt, got.UpdatedAt)
			}
			// Compare ignoring timestamps (set by store).
			want := tc.flag
			want.CreatedAt, want.UpdatedAt = got.CreatedAt, got.UpdatedAt
			if !reflect.DeepEqual(got, want) {
				t.Errorf("roundtrip mismatch:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestFlagNotFound(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.GetFlag(ctx, "nope"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("GetFlag: want ErrNotFound, got %v", err)
	}
	if err := s.UpdateFlag(ctx, core.Flag{Key: "nope"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("UpdateFlag: want ErrNotFound, got %v", err)
	}
	if err := s.DeleteFlag(ctx, "nope"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("DeleteFlag: want ErrNotFound, got %v", err)
	}
}

func TestFlagConflict(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	f := core.Flag{Key: "dup"}
	if err := s.CreateFlag(ctx, f); err != nil {
		t.Fatalf("CreateFlag: %v", err)
	}
	if err := s.CreateFlag(ctx, f); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CreateFlag dup: want ErrConflict, got %v", err)
	}
}

func TestFlagUpdateAndList(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.CreateFlag(ctx, core.Flag{Key: "a", CreatedAt: created, UpdatedAt: created}); err != nil {
		t.Fatalf("CreateFlag a: %v", err)
	}
	if err := s.CreateFlag(ctx, core.Flag{Key: "b"}); err != nil {
		t.Fatalf("CreateFlag b: %v", err)
	}

	upd := core.Flag{
		Key:         "a",
		Description: "updated",
		Enabled:     true,
		Rollout:     25,
		Variants:    []core.Variant{{Key: "x", Value: "1", Weight: 1}},
	}
	if err := s.UpdateFlag(ctx, upd); err != nil {
		t.Fatalf("UpdateFlag: %v", err)
	}
	got, err := s.GetFlag(ctx, "a")
	if err != nil {
		t.Fatalf("GetFlag: %v", err)
	}
	if got.Description != "updated" || !got.Enabled || got.Rollout != 25 || len(got.Variants) != 1 {
		t.Errorf("update not applied: %+v", got)
	}
	if !got.CreatedAt.Equal(created) {
		t.Errorf("CreatedAt not preserved: got %v want %v", got.CreatedAt, created)
	}

	flags, err := s.ListFlags(ctx)
	if err != nil {
		t.Fatalf("ListFlags: %v", err)
	}
	if len(flags) != 2 || flags[0].Key != "a" || flags[1].Key != "b" {
		t.Errorf("ListFlags ordering: %+v", flags)
	}

	if err := s.DeleteFlag(ctx, "a"); err != nil {
		t.Fatalf("DeleteFlag: %v", err)
	}
	flags, _ = s.ListFlags(ctx)
	if len(flags) != 1 || flags[0].Key != "b" {
		t.Errorf("after delete: %+v", flags)
	}
}

func TestComponentRoundtrip(t *testing.T) {
	tests := []struct {
		name string
		comp core.Component
	}{
		{
			name: "with config",
			comp: core.Component{
				Key:         "api",
				Name:        "API",
				Description: "the public API",
				Provider:    "http",
				Config:      map[string]string{"url": "https://example.com", "method": "GET"},
			},
		},
		{
			name: "no config",
			comp: core.Component{
				Key:      "worker",
				Name:     "Worker",
				Provider: "tcp",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			ctx := context.Background()
			if err := s.CreateComponent(ctx, tc.comp); err != nil {
				t.Fatalf("CreateComponent: %v", err)
			}
			got, err := s.GetComponent(ctx, tc.comp.Key)
			if err != nil {
				t.Fatalf("GetComponent: %v", err)
			}
			if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
				t.Errorf("timestamps not set")
			}
			want := tc.comp
			want.CreatedAt, want.UpdatedAt = got.CreatedAt, got.UpdatedAt
			if !reflect.DeepEqual(got, want) {
				t.Errorf("roundtrip mismatch:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestComponentNotFoundAndConflict(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.GetComponent(ctx, "nope"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("GetComponent: want ErrNotFound, got %v", err)
	}
	if err := s.UpdateComponent(ctx, core.Component{Key: "nope"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("UpdateComponent: want ErrNotFound, got %v", err)
	}
	if err := s.DeleteComponent(ctx, "nope"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("DeleteComponent: want ErrNotFound, got %v", err)
	}
	c := core.Component{Key: "dup"}
	if err := s.CreateComponent(ctx, c); err != nil {
		t.Fatalf("CreateComponent: %v", err)
	}
	if err := s.CreateComponent(ctx, c); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CreateComponent dup: want ErrConflict, got %v", err)
	}
}

func TestComponentUpdateAndList(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.CreateComponent(ctx, core.Component{Key: "a", Name: "A"}); err != nil {
		t.Fatalf("CreateComponent a: %v", err)
	}
	if err := s.CreateComponent(ctx, core.Component{Key: "b", Name: "B"}); err != nil {
		t.Fatalf("CreateComponent b: %v", err)
	}
	if err := s.UpdateComponent(ctx, core.Component{Key: "a", Name: "A2", Config: map[string]string{"k": "v"}}); err != nil {
		t.Fatalf("UpdateComponent: %v", err)
	}
	got, _ := s.GetComponent(ctx, "a")
	if got.Name != "A2" || got.Config["k"] != "v" {
		t.Errorf("update not applied: %+v", got)
	}
	comps, err := s.ListComponents(ctx)
	if err != nil {
		t.Fatalf("ListComponents: %v", err)
	}
	if len(comps) != 2 || comps[0].Key != "a" || comps[1].Key != "b" {
		t.Errorf("ListComponents ordering: %+v", comps)
	}
	if err := s.DeleteComponent(ctx, "b"); err != nil {
		t.Fatalf("DeleteComponent: %v", err)
	}
	comps, _ = s.ListComponents(ctx)
	if len(comps) != 1 || comps[0].Key != "a" {
		t.Errorf("after delete: %+v", comps)
	}
}

func TestChecks(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	for _, k := range []string{"api", "db"} {
		if err := s.CreateComponent(ctx, core.Component{Key: k}); err != nil {
			t.Fatalf("CreateComponent %s: %v", k, err)
		}
	}

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	checks := []core.Check{
		{Component: "api", State: core.StateOperational, Message: "ok", Latency: 5 * time.Millisecond, CheckedAt: base},
		{Component: "api", State: core.StateDegraded, Message: "slow", Latency: 200 * time.Millisecond, CheckedAt: base.Add(time.Minute)},
		{Component: "db", State: core.StateDown, Message: "gone", CheckedAt: base.Add(30 * time.Second)},
	}
	for _, c := range checks {
		if err := s.RecordCheck(ctx, c); err != nil {
			t.Fatalf("RecordCheck: %v", err)
		}
	}

	// LatestCheck for api should be the degraded one.
	got, err := s.LatestCheck(ctx, "api")
	if err != nil {
		t.Fatalf("LatestCheck: %v", err)
	}
	if got.State != core.StateDegraded || got.Message != "slow" || got.Latency != 200*time.Millisecond {
		t.Errorf("LatestCheck api: %+v", got)
	}
	if !got.CheckedAt.Equal(base.Add(time.Minute)) {
		t.Errorf("LatestCheck api CheckedAt: got %v", got.CheckedAt)
	}

	// Values and unit round-trip through LatestCheck and LatestChecks; checks
	// without them read back nil and "".
	vc := core.Check{Component: "api", State: core.StateOperational, CheckedAt: base.Add(2 * time.Minute),
		Values: map[string]float64{"depth": 12, "ratio": 0.1}, Unit: "jobs"}
	if err := s.RecordCheck(ctx, vc); err != nil {
		t.Fatalf("RecordCheck values: %v", err)
	}
	gv, err := s.LatestCheck(ctx, "api")
	if err != nil {
		t.Fatalf("LatestCheck values: %v", err)
	}
	if !reflect.DeepEqual(gv.Values, vc.Values) || gv.Unit != "jobs" {
		t.Fatalf("LatestCheck values: %+v", gv)
	}
	lcs, err := s.LatestChecks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range lcs {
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
	// Plain checks store NULL, not '{}'.
	var nulls int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checks WHERE vals IS NULL`).Scan(&nulls); err != nil || nulls != 3 {
		t.Errorf("rows with NULL vals = %d (err %v), want 3", nulls, err)
	}
	// Restore the plain latest check the rest of the test expects.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM checks WHERE vals IS NOT NULL`); err != nil {
		t.Fatal(err)
	}

	// LatestCheck for a component with no checks.
	if err := s.CreateComponent(ctx, core.Component{Key: "empty"}); err != nil {
		t.Fatalf("CreateComponent empty: %v", err)
	}
	if _, err := s.LatestCheck(ctx, "empty"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("LatestCheck empty: want ErrNotFound, got %v", err)
	}

	// LatestChecks should return one row per component (api degraded, db down).
	all, err := s.LatestChecks(ctx)
	if err != nil {
		t.Fatalf("LatestChecks: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("LatestChecks: want 2 rows, got %d: %+v", len(all), all)
	}
	byComp := map[string]core.Check{}
	for _, c := range all {
		byComp[c.Component] = c
	}
	if byComp["api"].State != core.StateDegraded {
		t.Errorf("LatestChecks api: %+v", byComp["api"])
	}
	if byComp["db"].State != core.StateDown {
		t.Errorf("LatestChecks db: %+v", byComp["db"])
	}
}

func TestComponentGroupAndLabels(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	in := core.Component{
		Key: "g1", Name: "G1", Provider: "http",
		Group:  "payments",
		Labels: map[string]string{"team.owner": "platform", "tier": "1"},
	}
	if err := s.CreateComponent(ctx, in); err != nil {
		t.Fatalf("CreateComponent: %v", err)
	}
	got, err := s.GetComponent(ctx, "g1")
	if err != nil {
		t.Fatalf("GetComponent: %v", err)
	}
	if got.Group != "payments" || !reflect.DeepEqual(got.Labels, in.Labels) {
		t.Fatalf("roundtrip: group=%q labels=%v", got.Group, got.Labels)
	}

	got.Group = "billing"
	got.Labels = map[string]string{"team.owner": "billing"}
	if err := s.UpdateComponent(ctx, got); err != nil {
		t.Fatalf("UpdateComponent: %v", err)
	}
	list, err := s.ListComponents(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListComponents: %v, %v", list, err)
	}
	if list[0].Group != "billing" || !reflect.DeepEqual(list[0].Labels, got.Labels) {
		t.Fatalf("after update: group=%q labels=%v", list[0].Group, list[0].Labels)
	}

	// Optional: a component without them reads back empty/nil.
	if err := s.CreateComponent(ctx, core.Component{Key: "plain", Name: "Plain"}); err != nil {
		t.Fatal(err)
	}
	plain, _ := s.GetComponent(ctx, "plain")
	if plain.Group != "" || plain.Labels != nil {
		t.Fatalf("plain: group=%q labels=%v", plain.Group, plain.Labels)
	}
}

// preGroupSchema is the components table exactly as releases before group and
// labels created it.
const preGroupSchema = `
CREATE TABLE components (
	key         TEXT PRIMARY KEY,
	name        TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	provider    TEXT NOT NULL DEFAULT '',
	config      TEXT NOT NULL DEFAULT '{}',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);
INSERT INTO components (key, name, description, provider, config, created_at, updated_at)
VALUES ('old', 'Old API', 'pre-upgrade', 'http', '{"url":"https://example.com"}',
        '2026-01-02T03:04:05Z', '2026-01-02T03:04:05Z');`

func TestMigrateLegacyDatabaseKeepsData(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "legacy.db")

	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, preGroupSchema); err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}
	raw.Close()

	// Open twice: the migration must be idempotent.
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		got, err := s.GetComponent(ctx, "old")
		if err != nil {
			t.Fatalf("GetComponent #%d: %v", i, err)
		}
		if got.Name != "Old API" || got.Description != "pre-upgrade" || got.Provider != "http" ||
			got.Config["url"] != "https://example.com" {
			t.Fatalf("legacy row changed: %+v", got)
		}
		if wantGroup := []string{"", "edge"}[i]; got.Group != wantGroup {
			t.Fatalf("open #%d: group = %q, want %q", i, got.Group, wantGroup)
		}
		got.Group = "edge"
		got.Labels = map[string]string{"team.owner": "platform"}
		if err := s.UpdateComponent(ctx, got); err != nil {
			t.Fatalf("UpdateComponent #%d: %v", i, err)
		}
		s.Close()
	}
}

// v090ChecksSchema is the components and checks tables exactly as v0.9.0
// created them (before values and unit).
const v090ChecksSchema = `
CREATE TABLE components (
	key         TEXT PRIMARY KEY,
	name        TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	provider    TEXT NOT NULL DEFAULT '',
	config      TEXT NOT NULL DEFAULT '{}',
	grp         TEXT NOT NULL DEFAULT '',
	labels      TEXT NOT NULL DEFAULT '{}',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);
CREATE TABLE checks (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	component  TEXT NOT NULL,
	state      INTEGER NOT NULL,
	message    TEXT NOT NULL DEFAULT '',
	latency    INTEGER NOT NULL DEFAULT 0,
	checked_at TEXT NOT NULL,
	FOREIGN KEY (component) REFERENCES components(key) ON DELETE CASCADE
);
CREATE INDEX idx_checks_component_checked_at ON checks (component, checked_at DESC, id DESC);
INSERT INTO components (key, created_at, updated_at) VALUES ('old', '2026-01-02T03:04:05Z', '2026-01-02T03:04:05Z');
INSERT INTO checks (component, state, message, latency, checked_at) VALUES ('old', 3, 'was down', 7, '2026-01-02T03:04:05Z');`

func TestMigrateLegacyChecksTable(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "legacy-checks.db")
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, v090ChecksSchema); err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}
	raw.Close()

	// Open twice: the migration must be idempotent.
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		got, err := s.LatestCheck(ctx, "old")
		if err != nil {
			t.Fatalf("LatestCheck #%d: %v", i, err)
		}
		if i == 0 && (got.State != core.StateDown || got.Message != "was down" || got.Latency != 7 || got.Values != nil || got.Unit != "") {
			t.Fatalf("legacy row changed: %+v", got)
		}
		want := core.Check{Component: "old", State: core.StateOperational, CheckedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			Values: map[string]float64{"depth": float64(i + 1)}, Unit: "jobs"}
		want.CheckedAt = want.CheckedAt.Add(time.Duration(i) * time.Hour)
		if err := s.RecordCheck(ctx, want); err != nil {
			t.Fatalf("RecordCheck #%d: %v", i, err)
		}
		got, err = s.LatestCheck(ctx, "old")
		if err != nil || !reflect.DeepEqual(got.Values, want.Values) || got.Unit != "jobs" {
			t.Fatalf("new row #%d: %+v (err %v)", i, got, err)
		}
		s.Close()
	}

	// All three added columns exist and the (component, checked_at, id) index
	// survived.
	raw, err = sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	assertChecksColumns(t, raw, "vals", "unit", "observed_at")
	assertHistoryIndex(t, raw)
	raw.Close()

	// An older binary names its columns and omits the new ones: its insert and
	// select must still work on the upgraded database.
	raw, err = sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO checks (component, state, message, latency, checked_at) VALUES ('old', 1, 'old binary', 0, '2026-07-01T00:00:00Z')`); err != nil {
		t.Fatalf("older-binary insert: %v", err)
	}
	var msg string
	if err := raw.QueryRowContext(ctx,
		`SELECT message FROM checks WHERE component = 'old' ORDER BY checked_at DESC, id DESC LIMIT 1`).Scan(&msg); err != nil || msg != "old binary" {
		t.Fatalf("older-binary select: %q, %v", msg, err)
	}
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if c, err := s.LatestCheck(ctx, "old"); err != nil || c.Message != "old binary" || c.Values != nil || c.Unit != "" || c.ObservedAt != nil {
		t.Fatalf("row written by older binary: %+v (err %v)", c, err)
	}
}

// post146ChecksSchema is the checks table as the #146 release created it: with
// vals and unit, before observed_at.
const post146ChecksSchema = `
CREATE TABLE components (
	key         TEXT PRIMARY KEY,
	name        TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	provider    TEXT NOT NULL DEFAULT '',
	config      TEXT NOT NULL DEFAULT '{}',
	grp         TEXT NOT NULL DEFAULT '',
	labels      TEXT NOT NULL DEFAULT '{}',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);
CREATE TABLE checks (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	component  TEXT NOT NULL,
	state      INTEGER NOT NULL,
	message    TEXT NOT NULL DEFAULT '',
	latency    INTEGER NOT NULL DEFAULT 0,
	checked_at TEXT NOT NULL,
	vals       TEXT,
	unit       TEXT NOT NULL DEFAULT '',
	FOREIGN KEY (component) REFERENCES components(key) ON DELETE CASCADE
);
CREATE INDEX idx_checks_component_checked_at ON checks (component, checked_at DESC, id DESC);
INSERT INTO components (key, created_at, updated_at) VALUES ('old', '2026-01-02T03:04:05Z', '2026-01-02T03:04:05Z');
INSERT INTO checks (component, state, message, latency, checked_at, vals, unit) VALUES ('old', 2, 'post146', 3, '2026-01-02T03:04:05Z', '{"depth":4}', 'jobs');`

func TestMigrateChecksFromPost146(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "post146.db")
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, post146ChecksSchema); err != nil {
		t.Fatalf("seed post-#146 db: %v", err)
	}
	raw.Close()

	obs := time.Date(2026, 6, 1, 11, 59, 0, 0, time.UTC)
	// Open twice: the migration must be idempotent.
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		hist, err := s.ListChecks(ctx, "old", time.Time{}, 10)
		if err != nil {
			t.Fatalf("ListChecks #%d: %v", i, err)
		}
		old := hist[len(hist)-1]
		if old.Message != "post146" || old.Values["depth"] != 4 || old.Unit != "jobs" || old.ObservedAt != nil {
			t.Fatalf("post-#146 row changed on open #%d: %+v", i, old)
		}
		want := core.Check{Component: "old", State: core.StateOperational,
			CheckedAt: time.Date(2026, 6, 1, 12, i, 0, 0, time.UTC), ObservedAt: &obs}
		if err := s.RecordCheck(ctx, want); err != nil {
			t.Fatalf("RecordCheck #%d: %v", i, err)
		}
		got, err := s.LatestCheck(ctx, "old")
		if err != nil || got.ObservedAt == nil || !got.ObservedAt.Equal(obs) {
			t.Fatalf("new row #%d: %+v (err %v)", i, got, err)
		}
		s.Close()
	}

	raw, err = sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	assertChecksColumns(t, raw, "vals", "unit", "observed_at")
	assertHistoryIndex(t, raw)
	// A post-#146 binary names vals and unit but not observed_at.
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO checks (component, state, message, latency, checked_at, vals, unit) VALUES ('old', 1, 'post146 binary', 0, '2026-07-01T00:00:00Z', '{"a":1}', 'ms')`); err != nil {
		t.Fatalf("post-#146 insert: %v", err)
	}
	var msg, unit string
	if err := raw.QueryRowContext(ctx,
		`SELECT message, unit FROM checks WHERE component = 'old' ORDER BY checked_at DESC, id DESC LIMIT 1`).Scan(&msg, &unit); err != nil || msg != "post146 binary" || unit != "ms" {
		t.Fatalf("post-#146 select: %q %q, %v", msg, unit, err)
	}
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if c, err := s.LatestCheck(ctx, "old"); err != nil || c.Message != "post146 binary" || c.ObservedAt != nil {
		t.Fatalf("row written by post-#146 binary: %+v (err %v)", c, err)
	}
	// Rows written without observed_at are NULL (not '' or a zero time).
	var nulls int
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM checks WHERE observed_at IS NULL`).Scan(&nulls); err != nil || nulls != 2 {
		t.Errorf("rows with NULL observed_at = %d (err %v), want 2", nulls, err)
	}
}

func assertChecksColumns(t *testing.T, db *sql.DB, want ...string) {
	t.Helper()
	for _, col := range want {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('checks') WHERE name = ?`, col).Scan(&n); err != nil || n != 1 {
			t.Errorf("checks.%s present = %d (err %v), want 1", col, n, err)
		}
	}
}

// assertHistoryIndex checks the (component, checked_at DESC, id DESC) index
// that serves history and pruning exists.
func assertHistoryIndex(t *testing.T, db *sql.DB) {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_index_list('checks') WHERE name = 'idx_checks_component_checked_at'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("history index present = %d (err %v), want 1", n, err)
	}
	var cols []string
	rows, err := db.Query(`SELECT name FROM pragma_index_info('idx_checks_component_checked_at') ORDER BY seqno`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	if !reflect.DeepEqual(cols, []string{"component", "checked_at", "id"}) {
		t.Errorf("history index columns = %v", cols)
	}
}

// TestCheckHistory runs the shared history, observed_at and prune contract.
func TestCheckHistory(t *testing.T) {
	historytest.Run(t, func(t *testing.T) (historytest.Backend, context.Context) {
		return newStore(t), context.Background()
	})
}

func TestChecksObservedAtNullWhenUnset(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.CreateComponent(ctx, core.Component{Key: "api"}); err != nil {
		t.Fatal(err)
	}
	obs := time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)
	for _, c := range []core.Check{
		{Component: "api", CheckedAt: obs},
		{Component: "api", CheckedAt: obs.Add(time.Minute), ObservedAt: &obs},
	} {
		if err := s.RecordCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	var nulls, set int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checks WHERE observed_at IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("NULL observed_at rows = %d (err %v), want 1", nulls, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checks WHERE observed_at = '2026-06-01T11:00:00Z'`).Scan(&set); err != nil || set != 1 {
		t.Errorf("stored observed_at rows = %d (err %v), want 1 in the checked_at format", set, err)
	}
}

// TestSessionStoreContract runs the shared agent-session contract.
func TestSessionStoreContract(t *testing.T) {
	storetest.RunSessionStoreContract(t, func(t *testing.T) (store.SessionStore, context.Context) {
		return newStore(t), context.Background()
	})
}

// TestSessionStoreContractFile runs the contract on a file-backed database,
// which uses separate writer and reader pools.
func TestSessionStoreContractFile(t *testing.T) {
	storetest.RunSessionStoreContract(t, func(t *testing.T) (store.SessionStore, context.Context) {
		s, err := Open(context.Background(), filepath.Join(t.TempDir(), "sessions.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s, context.Background()
	})
}
