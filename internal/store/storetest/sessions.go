// Package storetest holds shared contracts for optional store interfaces. The
// SQLite and Postgres suites both run them, so the two backends cannot drift.
package storetest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

// NewSessionStore returns an empty store (no sessions) and a context.
type NewSessionStore func(t *testing.T) (store.SessionStore, context.Context)

// base is whole-second and microsecond aligned: Postgres keeps microseconds,
// so the contract never relies on finer resolution.
var base = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func i64(v int64) *int64        { return &v }
func f64(v float64) *float64    { return &v }
func at(t time.Time) *time.Time { return &t }

func sess(machine, id, state string, last time.Time) core.AgentSession {
	return core.AgentSession{Machine: machine, SessionID: id, State: state, LastEventAt: last}
}

// RunSessionStoreContract executes every contract case against fresh stores
// from newStore.
func RunSessionStoreContract(t *testing.T, newStore NewSessionStore) {
	cases := []struct {
		name string
		fn   func(t *testing.T, st store.SessionStore, ctx context.Context)
	}{
		{"InsertListRoundTrip", insertRoundTrip},
		{"SecondUpsertOverwrites", secondOverwrites},
		{"OlderIsNoop", olderNoop},
		{"EqualTimestampRefreshApplies", equalRefresh},
		{"GoneIsStickyAtEqualTimestamp", goneSticky},
		{"NewerAfterGoneRevives", goneRevives},
		{"StartedAtOnlyMovesEarlier", startedAt},
		{"AbsentUsageKeepsStored", usageKeeps},
		{"FirstInsertWithoutUsageReadsZeros", firstInsertZeros},
		{"EmptyNameOverwrites", emptyName},
		{"SubSecondOrdering", subSecond},
		{"UpdatedAtIsServerClock", updatedAtServerClock},
		{"SameSessionIDOnTwoMachines", twoMachines},
		{"ListFilters", listFilters},
		{"ListOrder", listOrder},
		{"ListStates", listStates},
		{"ListOldestFirst", listOldestFirst},
		{"ListLimits", listLimits},
		{"ListEmpty", listEmpty},
		{"LargeValues", largeValues},
		{"ConcurrentUpserts", concurrent},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			st, ctx := newStore(t)
			c.fn(t, st, ctx)
		})
	}
}

func upsert(t *testing.T, st store.SessionStore, ctx context.Context, s core.AgentSession) bool {
	t.Helper()
	applied, err := st.UpsertSession(ctx, s)
	if err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	return applied
}

func only(t *testing.T, st store.SessionStore, ctx context.Context, f core.SessionFilter) core.AgentSession {
	t.Helper()
	got, err := st.ListSessions(ctx, f)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListSessions returned %d rows, want 1: %+v", len(got), got)
	}
	return got[0]
}

// requireUsage fails unless every usage field of a read-back session is set.
func requireUsage(t *testing.T, u core.SessionUsage) {
	t.Helper()
	if u.CostUSDEst == nil {
		t.Fatal("read-back CostUSDEst is nil")
	}
	for _, c := range u.Counters() {
		if c.Value == nil {
			t.Fatalf("read-back %s is nil", c.Name)
		}
	}
}

func counters(u core.SessionUsage) map[string]int64 {
	m := map[string]int64{}
	for _, c := range u.Counters() {
		m[c.Name] = *c.Value
	}
	return m
}

func insertRoundTrip(t *testing.T, st store.SessionStore, ctx context.Context) {
	in := core.AgentSession{
		Machine: "machine-a", SessionID: "sess-1", SessionKind: "interactive", State: core.SessionNeedsYou,
		WaitingFor: "permission", PermissionMode: "default", Model: "model-x", Version: "1.2.3",
		Name: "example", Repo: "example-repo", Worktree: "wt-1",
		StartedAt: at(base.Add(-time.Hour)), LastEventAt: base,
		Usage: core.SessionUsage{
			CostUSDEst: f64(1.25), TokensIn: i64(1), TokensOut: i64(2), TokensCacheRead: i64(3), TokensCacheCreation: i64(4),
			APIErrors: i64(5), RetriesExhausted: i64(6), ToolFailures: i64(7), PermissionPrompts: i64(8),
			SubagentsRunning: i64(9), SubagentsDone: i64(10), WorkflowRuns: i64(11), Compactions: i64(12),
		},
		CostSource: "subscription",
	}
	before := time.Now()
	if !upsert(t, st, ctx, in) {
		t.Fatal("first insert: applied = false")
	}
	got := only(t, st, ctx, core.SessionFilter{})
	requireUsage(t, got.Usage)
	if got.Machine != in.Machine || got.SessionID != in.SessionID || got.SessionKind != in.SessionKind ||
		got.State != in.State || got.WaitingFor != in.WaitingFor || got.PermissionMode != in.PermissionMode ||
		got.Model != in.Model || got.Version != in.Version || got.Name != in.Name ||
		got.Repo != in.Repo || got.Worktree != in.Worktree || got.CostSource != in.CostSource {
		t.Fatalf("text fields differ:\n got %+v\nwant %+v", got, in)
	}
	if got.StartedAt == nil || !got.StartedAt.Equal(*in.StartedAt) || !got.LastEventAt.Equal(in.LastEventAt) {
		t.Fatalf("times differ: started %v last %v", got.StartedAt, got.LastEventAt)
	}
	if *got.Usage.CostUSDEst != 1.25 {
		t.Errorf("cost = %v", *got.Usage.CostUSDEst)
	}
	want := map[string]int64{"tokens_in": 1, "tokens_out": 2, "tokens_cache_read": 3, "tokens_cache_creation": 4,
		"api_errors": 5, "retries_exhausted": 6, "tool_failures": 7, "permission_prompts": 8,
		"subagents_running": 9, "subagents_done": 10, "workflow_runs": 11, "compactions": 12}
	for k, v := range counters(got.Usage) {
		if want[k] != v {
			t.Errorf("%s = %d, want %d", k, v, want[k])
		}
	}
	if got.UpdatedAt.Before(before.Add(-time.Second)) || got.UpdatedAt.After(time.Now().Add(time.Second)) {
		t.Errorf("updated_at %v is not near now", got.UpdatedAt)
	}
	if got.LastEventAt.Location() != time.UTC || got.UpdatedAt.Location() != time.UTC {
		t.Errorf("times are not UTC: %v %v", got.LastEventAt.Location(), got.UpdatedAt.Location())
	}
}

func secondOverwrites(t *testing.T, st store.SessionStore, ctx context.Context) {
	a := sess("m", "s", core.SessionWorking, base)
	a.Model, a.Usage = "model-a", core.SessionUsage{TokensIn: i64(10), CostUSDEst: f64(1)}
	upsert(t, st, ctx, a)
	b := sess("m", "s", core.SessionNeedsYou, base.Add(time.Second))
	b.WaitingFor, b.Model, b.Usage = "input", "model-b", core.SessionUsage{TokensIn: i64(20), CostUSDEst: f64(2)}
	if !upsert(t, st, ctx, b) {
		t.Fatal("newer record: applied = false")
	}
	got := only(t, st, ctx, core.SessionFilter{})
	if got.State != core.SessionNeedsYou || got.WaitingFor != "input" || got.Model != "model-b" ||
		*got.Usage.TokensIn != 20 || *got.Usage.CostUSDEst != 2 || !got.LastEventAt.Equal(base.Add(time.Second)) {
		t.Fatalf("not overwritten: %+v", got)
	}
}

func olderNoop(t *testing.T, st store.SessionStore, ctx context.Context) {
	a := sess("m", "s", core.SessionWorking, base)
	a.Name = "kept"
	upsert(t, st, ctx, a)
	first := only(t, st, ctx, core.SessionFilter{})
	old := sess("m", "s", core.SessionFailed, base.Add(-time.Second))
	old.Name = "replayed"
	old.Usage.TokensIn = i64(99)
	if upsert(t, st, ctx, old) {
		t.Fatal("older record: applied = true")
	}
	got := only(t, st, ctx, core.SessionFilter{})
	if got.State != core.SessionWorking || got.Name != "kept" || *got.Usage.TokensIn != 0 || !got.UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("older record changed the row: %+v", got)
	}
}

func equalRefresh(t *testing.T, st store.SessionStore, ctx context.Context) {
	upsert(t, st, ctx, sess("m", "s", core.SessionWorking, base))
	b := sess("m", "s", core.SessionYourTurn, base)
	b.Name = "refreshed"
	if !upsert(t, st, ctx, b) {
		t.Fatal("equal-timestamp refresh of a live session: applied = false")
	}
	if got := only(t, st, ctx, core.SessionFilter{}); got.State != core.SessionYourTurn || got.Name != "refreshed" {
		t.Fatalf("equal refresh not applied: %+v", got)
	}
}

func goneSticky(t *testing.T, st store.SessionStore, ctx context.Context) {
	upsert(t, st, ctx, sess("m", "s", core.SessionGone, base))
	late := sess("m", "s", core.SessionWorking, base)
	late.Name = "late"
	if upsert(t, st, ctx, late) {
		t.Fatal("equal-timestamp non-gone after gone: applied = true")
	}
	if got := only(t, st, ctx, core.SessionFilter{}); got.State != core.SessionGone || got.Name != "" {
		t.Fatalf("gone was not sticky: %+v", got)
	}
	// gone over gone at an equal time is a refresh, not a no-op.
	g := sess("m", "s", core.SessionGone, base)
	g.Name = "still gone"
	if !upsert(t, st, ctx, g) {
		t.Fatal("equal-timestamp gone after gone: applied = false")
	}
	// An older non-gone record is also a no-op.
	if upsert(t, st, ctx, sess("m", "s", core.SessionWorking, base.Add(-time.Minute))) {
		t.Fatal("older record after gone: applied = true")
	}
}

func goneRevives(t *testing.T, st store.SessionStore, ctx context.Context) {
	upsert(t, st, ctx, sess("m", "s", core.SessionGone, base))
	if !upsert(t, st, ctx, sess("m", "s", core.SessionWorking, base.Add(time.Microsecond))) {
		t.Fatal("strictly newer record after gone: applied = false")
	}
	if got := only(t, st, ctx, core.SessionFilter{}); got.State != core.SessionWorking {
		t.Fatalf("not revived: %+v", got)
	}
}

func startedAt(t *testing.T, st store.SessionStore, ctx context.Context) {
	step := func(n int, started *time.Time, want *time.Time) {
		t.Helper()
		s := sess("m", "s", core.SessionWorking, base.Add(time.Duration(n)*time.Second))
		s.StartedAt = started
		upsert(t, st, ctx, s)
		got := only(t, st, ctx, core.SessionFilter{}).StartedAt
		switch {
		case want == nil && got != nil:
			t.Fatalf("step %d: started_at = %v, want nil", n, got)
		case want != nil && (got == nil || !got.Equal(*want)):
			t.Fatalf("step %d: started_at = %v, want %v", n, got, want)
		}
	}
	t1, t0 := base.Add(-time.Hour), base.Add(-2*time.Hour)
	step(0, nil, nil)       // none stored, none supplied
	step(1, at(t1), at(t1)) // stored NULL, incoming set
	step(2, nil, at(t1))    // nil keeps stored
	step(3, at(base), at(t1))
	step(4, at(t0), at(t0)) // earlier moves it earlier
}

func usageKeeps(t *testing.T, st store.SessionStore, ctx context.Context) {
	a := sess("m", "s", core.SessionWorking, base)
	a.Usage = core.SessionUsage{CostUSDEst: f64(3.5), TokensIn: i64(5), Compactions: i64(2)}
	a.CostSource = "api"
	upsert(t, st, ctx, a)

	// Nothing supplied: everything stored stays.
	b := sess("m", "s", core.SessionYourTurn, base.Add(time.Second))
	upsert(t, st, ctx, b)
	got := only(t, st, ctx, core.SessionFilter{})
	if *got.Usage.CostUSDEst != 3.5 || *got.Usage.TokensIn != 5 || *got.Usage.Compactions != 2 || got.CostSource != "api" {
		t.Fatalf("absent usage did not keep stored values: %+v", got)
	}

	// Present values overwrite, including an explicit zero.
	c := sess("m", "s", core.SessionYourTurn, base.Add(2*time.Second))
	c.Usage = core.SessionUsage{CostUSDEst: f64(0), TokensIn: i64(0), TokensOut: i64(9)}
	c.CostSource = "subscription"
	upsert(t, st, ctx, c)
	got = only(t, st, ctx, core.SessionFilter{})
	if *got.Usage.CostUSDEst != 0 || *got.Usage.TokensIn != 0 || *got.Usage.TokensOut != 9 ||
		*got.Usage.Compactions != 2 || got.CostSource != "subscription" {
		t.Fatalf("present usage did not overwrite: %+v", got)
	}
}

func firstInsertZeros(t *testing.T, st store.SessionStore, ctx context.Context) {
	upsert(t, st, ctx, sess("m", "s", core.SessionWorking, base))
	got := only(t, st, ctx, core.SessionFilter{})
	requireUsage(t, got.Usage)
	if *got.Usage.CostUSDEst != 0 || got.CostSource != "" || got.StartedAt != nil {
		t.Fatalf("first insert without usage: %+v", got)
	}
	for k, v := range counters(got.Usage) {
		if v != 0 {
			t.Errorf("%s = %d, want 0", k, v)
		}
	}
}

func emptyName(t *testing.T, st store.SessionStore, ctx context.Context) {
	a := sess("m", "s", core.SessionWorking, base)
	a.Name, a.Repo, a.Model = "named", "repo", "model-x"
	upsert(t, st, ctx, a)
	upsert(t, st, ctx, sess("m", "s", core.SessionWorking, base.Add(time.Second)))
	got := only(t, st, ctx, core.SessionFilter{})
	if got.Name != "" || got.Repo != "" || got.Model != "" {
		t.Fatalf("empty live-state fields did not overwrite: %+v", got)
	}
}

func subSecond(t *testing.T, st store.SessionStore, ctx context.Context) {
	// Stored values mix whole-second and fractional times: an encoding that
	// trims trailing zeros would order these wrongly as text.
	half := base.Add(500 * time.Millisecond)
	steps := []struct {
		last    time.Time
		name    string
		applied bool
	}{
		{half, "half", true},
		{base.Add(900 * time.Millisecond), "ninety", true},
		{base.Add(800 * time.Millisecond), "eighty", false},
		{base.Add(time.Second), "whole", true}, // 1.000 > 0.900
		{base.Add(time.Second - time.Microsecond), "late", false},
		{base.Add(time.Second + time.Microsecond), "micro", true},
		{base.Add(time.Second), "back", false},
	}
	for i, s := range steps {
		in := sess("m", "s", core.SessionWorking, s.last)
		in.Name = s.name
		if got := upsert(t, st, ctx, in); got != s.applied {
			t.Fatalf("step %d (%s): applied = %v, want %v", i, s.name, got, s.applied)
		}
	}
	got := only(t, st, ctx, core.SessionFilter{})
	if got.Name != "micro" || !got.LastEventAt.Equal(base.Add(time.Second+time.Microsecond)) {
		t.Fatalf("final row: %+v", got)
	}
}

func updatedAtServerClock(t *testing.T, st store.SessionStore, ctx context.Context) {
	s := sess("m", "s", core.SessionWorking, base)
	s.UpdatedAt = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	upsert(t, st, ctx, s)
	got := only(t, st, ctx, core.SessionFilter{})
	if got.UpdatedAt.Year() < 2026 {
		t.Fatalf("updated_at took the caller's value: %v", got.UpdatedAt)
	}
	time.Sleep(5 * time.Millisecond)
	upsert(t, st, ctx, sess("m", "s", core.SessionYourTurn, base.Add(time.Second)))
	if next := only(t, st, ctx, core.SessionFilter{}); !next.UpdatedAt.After(got.UpdatedAt) {
		t.Fatalf("updated_at did not advance on an applied write: %v then %v", got.UpdatedAt, next.UpdatedAt)
	}
}

func twoMachines(t *testing.T, st store.SessionStore, ctx context.Context) {
	upsert(t, st, ctx, sess("machine-a", "same", core.SessionWorking, base))
	upsert(t, st, ctx, sess("machine-b", "same", core.SessionStopped, base))
	got, err := st.ListSessions(ctx, core.SessionFilter{})
	if err != nil || len(got) != 2 {
		t.Fatalf("want 2 rows, got %d (err %v)", len(got), err)
	}
	if b := only(t, st, ctx, core.SessionFilter{Machine: "machine-b"}); b.State != core.SessionStopped {
		t.Fatalf("machine-b row: %+v", b)
	}
}

func seedList(t *testing.T, st store.SessionStore, ctx context.Context) {
	for i, s := range []core.AgentSession{
		sess("machine-a", "s1", core.SessionWorking, base.Add(1*time.Second)),
		sess("machine-a", "s2", core.SessionGone, base.Add(2*time.Second)),
		sess("machine-b", "s1", core.SessionWorking, base.Add(3*time.Second)),
		sess("machine-b", "s2", core.SessionNeedsYou, base.Add(4*time.Second)),
	} {
		if !upsert(t, st, ctx, s) {
			t.Fatalf("seed %d not applied", i)
		}
	}
}

func ids(ss []core.AgentSession) string {
	out := ""
	for _, s := range ss {
		out += s.Machine + "/" + s.SessionID + " "
	}
	return out
}

func listFilters(t *testing.T, st store.SessionStore, ctx context.Context) {
	seedList(t, st, ctx)
	for _, tc := range []struct {
		f    core.SessionFilter
		want string
	}{
		{core.SessionFilter{}, "machine-b/s2 machine-b/s1 machine-a/s2 machine-a/s1 "},
		{core.SessionFilter{Machine: "machine-a"}, "machine-a/s2 machine-a/s1 "},
		{core.SessionFilter{State: core.SessionWorking}, "machine-b/s1 machine-a/s1 "},
		{core.SessionFilter{Machine: "machine-b", State: core.SessionWorking}, "machine-b/s1 "},
		{core.SessionFilter{Machine: "machine-c"}, ""},
		{core.SessionFilter{State: core.SessionFailed}, ""},
	} {
		got, err := st.ListSessions(ctx, tc.f)
		if err != nil {
			t.Fatal(err)
		}
		if g := ids(got); g != tc.want {
			t.Errorf("filter %+v: got %q, want %q", tc.f, g, tc.want)
		}
		for _, s := range got {
			requireUsage(t, s.Usage)
		}
	}
}

func listOrder(t *testing.T, st store.SessionStore, ctx context.Context) {
	// Equal last_event_at falls back to machine, then session_id.
	for _, k := range [][2]string{{"machine-b", "s2"}, {"machine-a", "s2"}, {"machine-a", "s1"}, {"machine-b", "s1"}} {
		upsert(t, st, ctx, sess(k[0], k[1], core.SessionWorking, base))
	}
	upsert(t, st, ctx, sess("machine-z", "newest", core.SessionWorking, base.Add(time.Microsecond)))
	got, _ := st.ListSessions(ctx, core.SessionFilter{})
	if want := "machine-z/newest machine-a/s1 machine-a/s2 machine-b/s1 machine-b/s2 "; ids(got) != want {
		t.Fatalf("order = %q, want %q", ids(got), want)
	}
}

func listStates(t *testing.T, st store.SessionStore, ctx context.Context) {
	seedList(t, st, ctx)
	for _, tc := range []struct {
		f    core.SessionFilter
		want string
	}{
		{core.SessionFilter{States: []string{core.SessionNeedsYou}}, "machine-b/s2 "},
		{core.SessionFilter{States: []string{core.SessionWorking, core.SessionGone}}, "machine-b/s1 machine-a/s2 machine-a/s1 "},
		{core.SessionFilter{States: []string{core.SessionGone, core.SessionNeedsYou, core.SessionWorking}}, "machine-b/s2 machine-b/s1 machine-a/s2 machine-a/s1 "},
		{core.SessionFilter{States: []string{core.SessionWorking, core.SessionFailed}, Machine: "machine-a"}, "machine-a/s1 "},
		{core.SessionFilter{States: []string{core.SessionFailed, core.SessionStopped}}, ""},
		{core.SessionFilter{States: []string{}}, "machine-b/s2 machine-b/s1 machine-a/s2 machine-a/s1 "},
		{core.SessionFilter{States: []string{core.SessionWorking}, Limit: 1}, "machine-b/s1 "},
	} {
		got, err := st.ListSessions(ctx, tc.f)
		if err != nil {
			t.Fatal(err)
		}
		if g := ids(got); g != tc.want {
			t.Errorf("filter %+v: got %q, want %q", tc.f, g, tc.want)
		}
	}
}

func listOldestFirst(t *testing.T, st store.SessionStore, ctx context.Context) {
	seedList(t, st, ctx)
	// Equal last_event_at keeps the machine, session_id tie-break ascending in
	// both directions.
	for _, k := range [][2]string{{"machine-b", "s9"}, {"machine-a", "s9"}} {
		upsert(t, st, ctx, sess(k[0], k[1], core.SessionWorking, base.Add(10*time.Second)))
	}
	for _, tc := range []struct {
		f    core.SessionFilter
		want string
	}{
		{core.SessionFilter{OldestFirst: true}, "machine-a/s1 machine-a/s2 machine-b/s1 machine-b/s2 machine-a/s9 machine-b/s9 "},
		{core.SessionFilter{}, "machine-a/s9 machine-b/s9 machine-b/s2 machine-b/s1 machine-a/s2 machine-a/s1 "},
		{core.SessionFilter{OldestFirst: true, Limit: 2}, "machine-a/s1 machine-a/s2 "},
		{core.SessionFilter{OldestFirst: true, States: []string{core.SessionWorking}}, "machine-a/s1 machine-b/s1 machine-a/s9 machine-b/s9 "},
		{core.SessionFilter{OldestFirst: true, State: core.SessionNeedsYou}, "machine-b/s2 "},
	} {
		got, err := st.ListSessions(ctx, tc.f)
		if err != nil {
			t.Fatal(err)
		}
		if g := ids(got); g != tc.want {
			t.Errorf("filter %+v: got %q, want %q", tc.f, g, tc.want)
		}
	}
}

func listLimits(t *testing.T, st store.SessionStore, ctx context.Context) {
	const n = 1005
	for i := 0; i < n; i++ {
		upsert(t, st, ctx, sess("m", fmt.Sprintf("s%04d", i), core.SessionWorking, base.Add(time.Duration(i)*time.Second)))
	}
	for _, tc := range []struct{ limit, want int }{
		{0, 100}, {-5, 100}, {1, 1}, {7, 7}, {1000, 1000}, {5000, 1000},
	} {
		got, err := st.ListSessions(ctx, core.SessionFilter{Limit: tc.limit})
		if err != nil || len(got) != tc.want {
			t.Errorf("limit %d: got %d rows (err %v), want %d", tc.limit, len(got), err, tc.want)
		}
	}
	got, _ := st.ListSessions(ctx, core.SessionFilter{Limit: 1})
	if got[0].SessionID != fmt.Sprintf("s%04d", n-1) {
		t.Errorf("limit 1 returned %s, want the newest", got[0].SessionID)
	}
}

func listEmpty(t *testing.T, st store.SessionStore, ctx context.Context) {
	got, err := st.ListSessions(ctx, core.SessionFilter{})
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty store: %v (nil=%v), err %v", got, got == nil, err)
	}
}

func largeValues(t *testing.T, st store.SessionStore, ctx context.Context) {
	s := sess("m", "s", core.SessionWorking, base)
	s.Usage = core.SessionUsage{CostUSDEst: f64(1e9), TokensIn: i64(core.SessionCounterMax), Compactions: i64(1 << 40)}
	upsert(t, st, ctx, s)
	got := only(t, st, ctx, core.SessionFilter{})
	if *got.Usage.TokensIn != core.SessionCounterMax || *got.Usage.Compactions != 1<<40 || *got.Usage.CostUSDEst != 1e9 {
		t.Fatalf("large values lost: %+v", counters(got.Usage))
	}
	// A counter above int32 must also survive an UPDATE that omits it.
	upsert(t, st, ctx, sess("m", "s", core.SessionYourTurn, base.Add(time.Second)))
	if got := only(t, st, ctx, core.SessionFilter{}); *got.Usage.TokensIn != core.SessionCounterMax {
		t.Fatalf("large counter lost on update: %d", *got.Usage.TokensIn)
	}
}

func concurrent(t *testing.T, st store.SessionStore, ctx context.Context) {
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := sess("m", "s", core.SessionWorking, base.Add(time.Duration(i)*time.Second))
			s.Name = fmt.Sprintf("n%02d", i)
			s.Usage.TokensIn = i64(int64(i))
			if _, err := st.UpsertSession(ctx, s); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent upsert: %v", err)
	}
	got := only(t, st, ctx, core.SessionFilter{})
	if want := base.Add((n - 1) * time.Second); !got.LastEventAt.Equal(want) || got.Name != fmt.Sprintf("n%02d", n-1) || *got.Usage.TokensIn != n-1 {
		t.Fatalf("newest record did not win: %+v", got)
	}
}
