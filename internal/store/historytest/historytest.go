// Package historytest is the shared contract for stores that implement
// store.CheckHistory and persist Check.ObservedAt. The SQLite and Postgres
// test suites both run it, so the two backends cannot drift.
package historytest

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

// Backend is what the contract needs from a store.
type Backend interface {
	store.Store
	store.CheckHistory
}

// New returns an empty backend (no components, no checks) and a context.
type New func(t *testing.T) (Backend, context.Context)

// Run executes every contract case against fresh backends from newStore.
func Run(t *testing.T, newStore New) {
	t.Run("ObservedAtRoundTrip", func(t *testing.T) { observedRoundTrip(t, newStore) })
	t.Run("ListChecks", func(t *testing.T) { listChecks(t, newStore) })
	t.Run("PruneByAge", func(t *testing.T) { pruneByAge(t, newStore) })
	t.Run("PruneKeepsLatest", func(t *testing.T) { pruneKeepsLatest(t, newStore) })
	t.Run("PruneMaxRows", func(t *testing.T) { pruneMaxRows(t, newStore) })
	t.Run("PruneBatches", func(t *testing.T) { pruneBatches(t, newStore) })
	t.Run("PruneNoRules", func(t *testing.T) { pruneNoRules(t, newStore) })
	t.Run("PruneCancelled", func(t *testing.T) { pruneCancelled(t, newStore) })
}

var base = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func seed(t *testing.T, st Backend, ctx context.Context, comp string, n int, step time.Duration, start time.Time) {
	t.Helper()
	if _, err := st.GetComponent(ctx, comp); err != nil {
		if err := st.CreateComponent(ctx, core.Component{Key: comp}); err != nil {
			t.Fatalf("CreateComponent %s: %v", comp, err)
		}
	}
	for i := 0; i < n; i++ {
		c := core.Check{Component: comp, State: core.StateOperational, CheckedAt: start.Add(time.Duration(i) * step)}
		if err := st.RecordCheck(ctx, c); err != nil {
			t.Fatalf("RecordCheck: %v", err)
		}
	}
}

func count(t *testing.T, st Backend, ctx context.Context, comp string) int {
	t.Helper()
	cs, err := st.ListChecks(ctx, comp, time.Time{}, 100000)
	if err != nil {
		t.Fatal(err)
	}
	return len(cs)
}

func observedRoundTrip(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	if err := st.CreateComponent(ctx, core.Component{Key: "api"}); err != nil {
		t.Fatal(err)
	}
	// A non-UTC observation time is stored as the same instant in UTC.
	obs := time.Date(2026, 6, 1, 8, 59, 30, 0, time.FixedZone("x", -3*3600))
	want := obs.UTC()
	withObs := core.Check{Component: "api", State: core.StateOperational, CheckedAt: base,
		Values: map[string]float64{"depth": 2}, Unit: "jobs", ObservedAt: &obs}
	plain := core.Check{Component: "api", State: core.StateDegraded, CheckedAt: base.Add(-time.Hour)}
	for _, c := range []core.Check{plain, withObs} {
		if err := st.RecordCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.LatestCheck(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if got.ObservedAt == nil || !got.ObservedAt.Equal(want) || got.ObservedAt.Location() != time.UTC {
		t.Fatalf("LatestCheck observed_at = %v, want %v UTC", got.ObservedAt, want)
	}
	if !got.CheckedAt.Equal(base) || !reflect.DeepEqual(got.Values, withObs.Values) {
		t.Fatalf("LatestCheck: %+v", got)
	}
	all, err := st.LatestChecks(ctx)
	if err != nil || len(all) != 1 || all[0].ObservedAt == nil || !all[0].ObservedAt.Equal(want) {
		t.Fatalf("LatestChecks: %+v (err %v)", all, err)
	}
	hist, err := st.ListChecks(ctx, "api", time.Time{}, 10)
	if err != nil || len(hist) != 2 {
		t.Fatalf("ListChecks: %+v (err %v)", hist, err)
	}
	if hist[0].ObservedAt == nil || !hist[0].ObservedAt.Equal(want) {
		t.Errorf("ListChecks[0] observed_at = %v", hist[0].ObservedAt)
	}
	if hist[1].ObservedAt != nil {
		t.Errorf("a check recorded without observed_at reads back %v, want nil", hist[1].ObservedAt)
	}
}

func listChecks(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	seed(t, st, ctx, "api", 5, time.Minute, base)
	seed(t, st, ctx, "db", 2, time.Minute, base)
	// Two checks at the same instant: the later insert sorts first (id DESC).
	same := base.Add(10 * time.Minute)
	for _, m := range []string{"first", "second"} {
		if err := st.RecordCheck(ctx, core.Check{Component: "api", State: core.StateOperational, Message: m, CheckedAt: same}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := st.ListChecks(ctx, "api", time.Time{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Fatalf("api history = %d rows, want 7 (db rows must not leak in)", len(got))
	}
	if got[0].Message != "second" || got[1].Message != "first" {
		t.Errorf("tie order = %q, %q; want second, first", got[0].Message, got[1].Message)
	}
	for i := 1; i < len(got); i++ {
		if got[i].CheckedAt.After(got[i-1].CheckedAt) {
			t.Fatalf("not newest first at %d: %v after %v", i, got[i].CheckedAt, got[i-1].CheckedAt)
		}
	}

	if lim, _ := st.ListChecks(ctx, "api", time.Time{}, 3); len(lim) != 3 {
		t.Errorf("limit 3 returned %d", len(lim))
	}
	// since is inclusive: base+3m keeps minutes 3 and 4 plus the two ties.
	since, err := st.ListChecks(ctx, "api", base.Add(3*time.Minute), 100)
	if err != nil || len(since) != 4 {
		t.Errorf("since base+3m = %d rows (err %v), want 4", len(since), err)
	}
	none, err := st.ListChecks(ctx, "api", base.Add(time.Hour), 100)
	if err != nil || len(none) != 0 {
		t.Errorf("since in the future = %d rows (err %v), want 0", len(none), err)
	}
	if none, err := st.ListChecks(ctx, "nope", time.Time{}, 10); err != nil || len(none) != 0 {
		t.Errorf("unknown component = %d rows (err %v), want 0, nil", len(none), err)
	}
}

func opts(before time.Time, max int) store.PruneOptions {
	return store.PruneOptions{Before: before, MaxPerComponent: max, Pause: -1}
}

func pruneByAge(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	seed(t, st, ctx, "api", 10, time.Hour, base) // base .. base+9h
	seed(t, st, ctx, "db", 4, time.Hour, base)   // base .. base+3h
	cut := base.Add(2 * time.Hour)               // older than +2h: api 2 rows, db 2 rows

	dry := opts(cut, 0)
	dry.DryRun = true
	res, err := st.PruneChecks(ctx, dry)
	if err != nil || res.Rows != 4 || res.Batches != 0 {
		t.Fatalf("dry run = %+v (err %v), want 4 rows, 0 batches", res, err)
	}
	if n := count(t, st, ctx, "api") + count(t, st, ctx, "db"); n != 14 {
		t.Fatalf("dry run deleted rows: %d left, want 14", n)
	}

	res, err = st.PruneChecks(ctx, opts(cut, 0))
	if err != nil || res.Rows != 4 {
		t.Fatalf("prune = %+v (err %v), want 4 rows", res, err)
	}
	if n := count(t, st, ctx, "api"); n != 8 {
		t.Errorf("api left %d, want 8", n)
	}
	if n := count(t, st, ctx, "db"); n != 2 {
		t.Errorf("db left %d, want 2", n)
	}
	// Idempotent: a second pass has nothing to do.
	if res, err := st.PruneChecks(ctx, opts(cut, 0)); err != nil || res.Rows != 0 {
		t.Errorf("second prune = %+v (err %v), want 0", res, err)
	}
	// The row exactly at the cutoff is kept (checked_at < cutoff).
	old, _ := st.ListChecks(ctx, "api", time.Time{}, 100)
	if last := old[len(old)-1]; !last.CheckedAt.Equal(cut) {
		t.Errorf("oldest api row = %v, want the one at the cutoff %v", last.CheckedAt, cut)
	}
}

func pruneKeepsLatest(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	// Every row is far older than the cutoff, so only the latest-row rule
	// keeps anything.
	seed(t, st, ctx, "api", 3, time.Hour, base)
	seed(t, st, ctx, "db", 1, time.Hour, base)
	if err := st.CreateComponent(ctx, core.Component{Key: "empty"}); err != nil {
		t.Fatal(err)
	}
	// Equal checked_at: the larger id is the latest and must survive.
	if err := st.CreateComponent(ctx, core.Component{Key: "tie"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"a", "b"} {
		if err := st.RecordCheck(ctx, core.Check{Component: "tie", State: core.StateOperational, Message: m, CheckedAt: base}); err != nil {
			t.Fatal(err)
		}
	}
	future := base.Add(1000 * time.Hour)
	res, err := st.PruneChecks(ctx, opts(future, 0))
	if err != nil || res.Rows != 3 { // api 2, db 0, tie 1
		t.Fatalf("prune = %+v (err %v), want 3", res, err)
	}
	for comp, want := range map[string]int{"api": 1, "db": 1, "tie": 1} {
		if n := count(t, st, ctx, comp); n != want {
			t.Errorf("%s left %d, want %d", comp, n, want)
		}
	}
	if c, err := st.LatestCheck(ctx, "api"); err != nil || !c.CheckedAt.Equal(base.Add(2*time.Hour)) {
		t.Errorf("api latest = %+v (err %v), want the newest row", c, err)
	}
	if c, err := st.LatestCheck(ctx, "tie"); err != nil || c.Message != "b" {
		t.Errorf("tie latest = %+v (err %v), want message b", c, err)
	}
	// The same holds with the cap at 1 and no age rule.
	if res, err := st.PruneChecks(ctx, opts(time.Time{}, 1)); err != nil || res.Rows != 0 {
		t.Errorf("cap 1 on single-row components = %+v (err %v), want 0", res, err)
	}
}

func pruneMaxRows(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	seed(t, st, ctx, "api", 10, time.Minute, base)
	seed(t, st, ctx, "db", 3, time.Minute, base)

	dry := opts(time.Time{}, 4)
	dry.DryRun = true
	if res, err := st.PruneChecks(ctx, dry); err != nil || res.Rows != 6 {
		t.Fatalf("dry run = %+v (err %v), want 6", res, err)
	}
	res, err := st.PruneChecks(ctx, opts(time.Time{}, 4))
	if err != nil || res.Rows != 6 {
		t.Fatalf("prune = %+v (err %v), want 6", res, err)
	}
	if n := count(t, st, ctx, "api"); n != 4 {
		t.Errorf("api left %d, want 4", n)
	}
	if n := count(t, st, ctx, "db"); n != 3 {
		t.Errorf("db left %d, want 3 (under the cap)", n)
	}
	got, _ := st.ListChecks(ctx, "api", time.Time{}, 10)
	if !got[0].CheckedAt.Equal(base.Add(9*time.Minute)) || !got[3].CheckedAt.Equal(base.Add(6*time.Minute)) {
		t.Errorf("kept the wrong rows: newest %v oldest kept %v", got[0].CheckedAt, got[3].CheckedAt)
	}

	// Age and count rules together remove the union.
	seed(t, st, ctx, "web", 6, time.Hour, base) // base .. base+5h
	res, err = st.PruneChecks(ctx, opts(base.Add(time.Hour), 4))
	// web (6 rows, hourly): the age rule takes row 0, the cap takes rows 0
	// and 1, so the union is 2. api (4 rows left, all older than the cutoff):
	// the age rule takes 3 and the latest stays. db (3 rows) loses 2 the same
	// way. Total 7.
	if err != nil || res.Rows != 7 {
		t.Fatalf("combined prune = %+v (err %v), want 7 (api 3, db 2, web 2)", res, err)
	}
}

func pruneBatches(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	seed(t, st, ctx, "api", 11, time.Minute, base)
	o := opts(base.Add(time.Hour), 0)
	o.BatchSize = 3
	res, err := st.PruneChecks(ctx, o)
	// 10 deletable rows in batches of 3: 3, 3, 3, 1.
	if err != nil || res.Rows != 10 || res.Batches != 4 {
		t.Fatalf("prune = %+v (err %v), want 10 rows in 4 batches", res, err)
	}
	if n := count(t, st, ctx, "api"); n != 1 {
		t.Errorf("api left %d, want 1", n)
	}
}

func pruneNoRules(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	seed(t, st, ctx, "api", 3, time.Minute, base)
	for _, dry := range []bool{false, true} {
		res, err := st.PruneChecks(ctx, store.PruneOptions{DryRun: dry})
		if err != nil || res.Rows != 0 || res.Batches != 0 {
			t.Fatalf("no rules (dry=%v) = %+v (err %v), want a no-op", dry, res, err)
		}
	}
	if n := count(t, st, ctx, "api"); n != 3 {
		t.Errorf("api left %d, want 3", n)
	}
}

func pruneCancelled(t *testing.T, newStore New) {
	st, ctx := newStore(t)
	seed(t, st, ctx, "api", 6, time.Minute, base)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.PruneChecks(cctx, opts(base.Add(time.Hour), 0)); err == nil {
		t.Fatal("prune with a cancelled context returned nil")
	}
	if n := count(t, st, ctx, "api"); n != 6 {
		t.Errorf("cancelled prune deleted rows: %d left, want 6", n)
	}
}
