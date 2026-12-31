package storetest

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

// RetentionBackend is a session store with retention plus the one test hook
// the contract needs: the server clock cannot be set through the public API,
// so a backend moves a row's updated_at itself.
type RetentionBackend interface {
	store.SessionStore
	store.SessionRetention
	// BackdateUpdatedAt sets updated_at of one row.
	BackdateUpdatedAt(ctx context.Context, machine, sessionID string, at time.Time) error
}

// NewRetentionBackend returns an empty backend and a context.
type NewRetentionBackend func(t *testing.T) (RetentionBackend, context.Context)

// RunSessionRetentionContract executes every retention case against fresh
// stores from newStore. The SQLite and Postgres suites both run it.
func RunSessionRetentionContract(t *testing.T, newStore NewRetentionBackend) {
	cases := []struct {
		name string
		fn   func(t *testing.T, st RetentionBackend, ctx context.Context)
	}{
		{"RollupTotalsEqualSourceSums", rollupTotals},
		{"UnknownCostSourceIsItsOwnRow", rollupUnknownSource},
		{"LargeCountersDoNotOverflow", rollupLarge},
		{"MultiDaySessionCountsOnLastEventDay", rollupMultiDay},
		{"RerunReplacesAndDoesNotDouble", rollupIdempotent},
		{"SessionMovesToLaterDay", rollupMoves},
		{"EmptyDayLeavesNoRows", rollupEmptyDay},
		{"FinalizedDayIsNotRecomputed", rollupFinalizedFrozen},
		{"FinalizeStoresFinalizedRows", rollupFinalizeFlag},
		{"DSTDaysBucketExactly", rollupDST},
		{"MidnightBoundaryGoesToLaterDay", rollupMidnight},
		{"NextSessionTime", nextSessionTime},
		{"PruneNeedsBothTimesOld", pruneBothOld},
		{"PruneDeletesGone", pruneGone},
		{"PruneBatchesOfOne", pruneBatches},
		{"PruneDryRunDeletesNothing", pruneDryRun},
		{"PruneZeroBeforeDeletesNothing", pruneZero},
		{"PruneRollupsByDay", pruneRollups},
		{"RollupBeforePruneKeepsTotals", rollupThenPrune},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			st, ctx := newStore(t)
			c.fn(t, st, ctx)
		})
	}
}

var (
	utc = time.UTC
	// dayJune1 is the local day of base in UTC.
	dayJune1 = "2026-06-01"
)

func nyc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	return loc
}

// rollup computes one local day exactly as the app does.
func rollup(t *testing.T, st RetentionBackend, ctx context.Context, loc *time.Location, day string, finalize bool) int {
	t.Helper()
	from, to, err := core.DayBounds(day, loc)
	if err != nil {
		t.Fatal(err)
	}
	n, err := st.RollupSessionDay(ctx, day, from, to, finalize)
	if err != nil {
		t.Fatalf("RollupSessionDay(%s): %v", day, err)
	}
	return n
}

func rollups(t *testing.T, st RetentionBackend, ctx context.Context, from, to string) []core.SessionDay {
	t.Helper()
	rows, err := st.ListSessionRollups(ctx, from, to)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func withUsage(s core.AgentSession, source string, cost float64, in, out, cr, cc int64) core.AgentSession {
	s.CostSource = source
	s.Usage = core.SessionUsage{CostUSDEst: &cost, TokensIn: &in, TokensOut: &out, TokensCacheRead: &cr, TokensCacheCreation: &cc}
	return s
}

func rollupTotals(t *testing.T, st RetentionBackend, ctx context.Context) {
	for _, s := range []core.AgentSession{
		withUsage(sess("m1", "a", core.SessionWorking, base), "subscription", 1.5, 100, 10, 1, 2),
		withUsage(sess("m1", "b", core.SessionStopped, base.Add(time.Hour)), "subscription", 0.25, 50, 5, 3, 4),
		withUsage(sess("m1", "c", core.SessionFailed, base.Add(2*time.Hour)), "api", 4, 7, 8, 9, 10),
		withUsage(sess("m2", "a", core.SessionGone, base), "subscription", 2, 1, 1, 1, 1),
		// A different day is not part of this total.
		withUsage(sess("m1", "d", core.SessionWorking, base.Add(48*time.Hour)), "subscription", 100, 1000, 1000, 1000, 1000),
	} {
		upsert(t, st, ctx, s)
	}
	if n := rollup(t, st, ctx, utc, dayJune1, false); n != 3 {
		t.Fatalf("rows written = %d, want 3 (m1 subscription, m1 api, m2 subscription)", n)
	}
	got := rollups(t, st, ctx, dayJune1, dayJune1)
	for i := range got {
		if got[i].ComputedAt.IsZero() {
			t.Errorf("row %d: ComputedAt is zero", i)
		}
		got[i].ComputedAt = time.Time{}
	}
	want := []core.SessionDay{
		{Machine: "m1", Day: dayJune1, CostSource: "api", Sessions: 1, CostUSDEst: 4, TokensIn: 7, TokensOut: 8, TokensCacheRead: 9, TokensCacheCreation: 10},
		{Machine: "m1", Day: dayJune1, CostSource: "subscription", Sessions: 2, CostUSDEst: 1.75, TokensIn: 150, TokensOut: 15, TokensCacheRead: 4, TokensCacheCreation: 6},
		{Machine: "m2", Day: dayJune1, CostSource: "subscription", Sessions: 1, CostUSDEst: 2, TokensIn: 1, TokensOut: 1, TokensCacheRead: 1, TokensCacheCreation: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rollups =\n%+v\nwant\n%+v", got, want)
	}
}

func rollupUnknownSource(t *testing.T, st RetentionBackend, ctx context.Context) {
	upsert(t, st, ctx, sess("m1", "a", core.SessionWorking, base)) // no cost source, no usage
	upsert(t, st, ctx, withUsage(sess("m1", "b", core.SessionWorking, base), "", 3, 1, 1, 1, 1))
	rollup(t, st, ctx, utc, dayJune1, false)
	got := rollups(t, st, ctx, dayJune1, dayJune1)
	if len(got) != 1 || got[0].CostSource != "" || got[0].Sessions != 2 || got[0].CostUSDEst != 3 {
		t.Fatalf("rollups = %+v, want one unknown-source row with 2 sessions and cost 3", got)
	}
}

func rollupLarge(t *testing.T, st RetentionBackend, ctx context.Context) {
	big := int64(3_000_000_000)
	upsert(t, st, ctx, withUsage(sess("m1", "a", core.SessionWorking, base), "api", 1, big, big, big, big))
	upsert(t, st, ctx, withUsage(sess("m1", "b", core.SessionWorking, base), "api", 1, big, big, big, big))
	rollup(t, st, ctx, utc, dayJune1, false)
	got := rollups(t, st, ctx, dayJune1, dayJune1)
	if len(got) != 1 || got[0].TokensIn != 2*big || got[0].TokensCacheCreation != 2*big {
		t.Fatalf("rollups = %+v, want tokens %d", got, 2*big)
	}
}

func rollupMultiDay(t *testing.T, st RetentionBackend, ctx context.Context) {
	started := base.Add(-48 * time.Hour) // day 1 (May 30)
	s := withUsage(sess("m1", "long", core.SessionWorking, base), "subscription", 9, 900, 90, 9, 1)
	s.StartedAt = &started
	upsert(t, st, ctx, s)
	for _, day := range []string{"2026-05-30", "2026-05-31", dayJune1} {
		rollup(t, st, ctx, utc, day, false)
	}
	got := rollups(t, st, ctx, "2026-05-30", dayJune1)
	if len(got) != 1 || got[0].Day != dayJune1 || got[0].Sessions != 1 || got[0].CostUSDEst != 9 || got[0].TokensIn != 900 {
		t.Fatalf("rollups = %+v, want one row on %s with the cumulative cost", got, dayJune1)
	}
}

func rollupIdempotent(t *testing.T, st RetentionBackend, ctx context.Context) {
	upsert(t, st, ctx, withUsage(sess("m1", "a", core.SessionWorking, base), "api", 2, 20, 2, 1, 1))
	upsert(t, st, ctx, withUsage(sess("m1", "b", core.SessionWorking, base.Add(time.Minute)), "api", 3, 30, 3, 1, 1))
	var first []core.SessionDay
	for i := 0; i < 3; i++ {
		rollup(t, st, ctx, utc, dayJune1, false)
		got := rollups(t, st, ctx, dayJune1, dayJune1)
		for j := range got {
			got[j].ComputedAt = time.Time{}
		}
		if i == 0 {
			first = got
			continue
		}
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d changed the rollup:\n%+v\nwas\n%+v", i, got, first)
		}
	}
	if len(first) != 1 || first[0].Sessions != 2 || first[0].CostUSDEst != 5 {
		t.Fatalf("rollup = %+v", first)
	}
}

func rollupMoves(t *testing.T, st RetentionBackend, ctx context.Context) {
	upsert(t, st, ctx, withUsage(sess("m1", "a", core.SessionWorking, base), "api", 2, 1, 1, 1, 1))
	rollup(t, st, ctx, utc, dayJune1, false)
	if got := rollups(t, st, ctx, dayJune1, dayJune1); len(got) != 1 {
		t.Fatalf("setup: %+v", got)
	}
	// The session revives on the next day with a larger cumulative cost.
	upsert(t, st, ctx, withUsage(sess("m1", "a", core.SessionWorking, base.Add(24*time.Hour)), "api", 5, 1, 1, 1, 1))
	rollup(t, st, ctx, utc, dayJune1, false)
	rollup(t, st, ctx, utc, "2026-06-02", false)
	got := rollups(t, st, ctx, dayJune1, "2026-06-02")
	if len(got) != 1 || got[0].Day != "2026-06-02" || got[0].CostUSDEst != 5 || got[0].Sessions != 1 {
		t.Fatalf("rollups = %+v, want the session on 2026-06-02 only", got)
	}
}

func rollupEmptyDay(t *testing.T, st RetentionBackend, ctx context.Context) {
	if n := rollup(t, st, ctx, utc, dayJune1, false); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
	if got := rollups(t, st, ctx, "2000-01-01", "2100-01-01"); len(got) != 0 {
		t.Fatalf("rollups = %+v, want none", got)
	}
}

func rollupFinalizedFrozen(t *testing.T, st RetentionBackend, ctx context.Context) {
	upsert(t, st, ctx, withUsage(sess("m1", "a", core.SessionStopped, base), "api", 2, 20, 2, 1, 1))
	if n := rollup(t, st, ctx, utc, dayJune1, true); n != 1 {
		t.Fatalf("finalize wrote %d rows", n)
	}
	want := rollups(t, st, ctx, dayJune1, dayJune1)
	// A late replay re-creates an old session, and a new one appears on the day.
	upsert(t, st, ctx, withUsage(sess("m1", "zombie", core.SessionWorking, base.Add(time.Minute)), "api", 50, 500, 5, 1, 1))
	upsert(t, st, ctx, withUsage(sess("m2", "other", core.SessionWorking, base.Add(time.Minute)), "api", 7, 1, 1, 1, 1))
	for _, fin := range []bool{false, true} {
		if n := rollup(t, st, ctx, utc, dayJune1, fin); n != 0 {
			t.Fatalf("recompute (finalize=%v) wrote %d rows on a finalized day", fin, n)
		}
	}
	if got := rollups(t, st, ctx, dayJune1, dayJune1); !reflect.DeepEqual(got, want) {
		t.Fatalf("finalized day changed:\n%+v\nwas\n%+v", got, want)
	}
}

func rollupFinalizeFlag(t *testing.T, st RetentionBackend, ctx context.Context) {
	upsert(t, st, ctx, withUsage(sess("m1", "a", core.SessionStopped, base), "api", 2, 1, 1, 1, 1))
	rollup(t, st, ctx, utc, dayJune1, false)
	if got := rollups(t, st, ctx, dayJune1, dayJune1); len(got) != 1 || got[0].Finalized {
		t.Fatalf("open day: %+v", got)
	}
	// An open day becomes finalized in place when it crosses the cutoff.
	rollup(t, st, ctx, utc, dayJune1, true)
	if got := rollups(t, st, ctx, dayJune1, dayJune1); len(got) != 1 || !got[0].Finalized {
		t.Fatalf("finalized day: %+v", got)
	}
}

func rollupDST(t *testing.T, st RetentionBackend, ctx context.Context) {
	loc := nyc(t)
	z := func(s string) time.Time {
		tm, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	// Spring forward 2026-03-08 (23 hours) and fall back 2026-11-01 (25 hours).
	// Each pair straddles a local midnight; the last second of a day stays in it.
	rows := map[string]string{
		"spring-before": "2026-03-08T04:59:59Z", // 23:59:59 EST on 03-07
		"spring-start":  "2026-03-08T05:00:00Z", // 00:00:00 EST on 03-08
		"spring-end":    "2026-03-09T03:59:59Z", // 23:59:59 EDT on 03-08
		"spring-next":   "2026-03-09T04:00:00Z", // 00:00:00 EDT on 03-09
		"fall-before":   "2026-11-01T03:59:59Z", // 23:59:59 EDT on 10-31
		"fall-start":    "2026-11-01T04:00:00Z", // 00:00:00 EDT on 11-01
		"fall-mid":      "2026-11-01T06:30:00Z", // 01:30 EST, the repeated hour's second pass
		"fall-end":      "2026-11-02T04:59:59Z", // 23:59:59 EST on 11-01
		"fall-next":     "2026-11-02T05:00:00Z", // 00:00:00 EST on 11-02
	}
	for id, ts := range rows {
		upsert(t, st, ctx, withUsage(sess("m1", id, core.SessionWorking, z(ts)), "api", 1, 1, 1, 1, 1))
	}
	want := map[string]int64{
		"2026-03-07": 1, "2026-03-08": 2, "2026-03-09": 1,
		"2026-10-31": 1, "2026-11-01": 3, "2026-11-02": 1,
	}
	for day := range want {
		rollup(t, st, ctx, loc, day, false)
	}
	got := map[string]int64{}
	for _, r := range rollups(t, st, ctx, "2026-01-01", "2026-12-31") {
		got[r.Day] += r.Sessions
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sessions per local day = %v, want %v", got, want)
	}
	// Every session is counted exactly once across the days.
	var total int64
	for _, n := range got {
		total += n
	}
	if total != int64(len(rows)) {
		t.Fatalf("total = %d, want %d", total, len(rows))
	}
}

func rollupMidnight(t *testing.T, st RetentionBackend, ctx context.Context) {
	midnight := time.Date(2026, 6, 2, 0, 0, 0, 0, utc)
	upsert(t, st, ctx, sess("m1", "before", core.SessionWorking, midnight.Add(-time.Microsecond)))
	upsert(t, st, ctx, sess("m1", "at", core.SessionWorking, midnight))
	rollup(t, st, ctx, utc, "2026-06-01", false)
	rollup(t, st, ctx, utc, "2026-06-02", false)
	got := map[string]int64{}
	for _, r := range rollups(t, st, ctx, "2026-06-01", "2026-06-02") {
		got[r.Day] = r.Sessions
	}
	if got["2026-06-01"] != 1 || got["2026-06-02"] != 1 {
		t.Fatalf("sessions per day = %v, want one each (midnight goes to the later day)", got)
	}
}

func nextSessionTime(t *testing.T, st RetentionBackend, ctx context.Context) {
	if _, ok, err := st.NextSessionTime(ctx, time.Time{}); err != nil || ok {
		t.Fatalf("empty store: ok=%v err=%v", ok, err)
	}
	upsert(t, st, ctx, sess("m1", "a", core.SessionWorking, base.Add(48*time.Hour)))
	upsert(t, st, ctx, sess("m1", "b", core.SessionWorking, base))
	upsert(t, st, ctx, sess("m2", "c", core.SessionWorking, base.Add(24*time.Hour)))
	for _, tc := range []struct {
		from time.Time
		want time.Time
		ok   bool
	}{
		{time.Date(2000, 1, 1, 0, 0, 0, 0, utc), base, true},
		{base, base, true},
		{base.Add(time.Microsecond), base.Add(24 * time.Hour), true},
		{base.Add(25 * time.Hour), base.Add(48 * time.Hour), true},
		{base.Add(49 * time.Hour), time.Time{}, false},
	} {
		got, ok, err := st.NextSessionTime(ctx, tc.from)
		if err != nil || ok != tc.ok || (ok && !got.Equal(tc.want)) {
			t.Errorf("NextSessionTime(%v) = %v, %v, %v; want %v, %v", tc.from, got, ok, err, tc.want, tc.ok)
		}
	}
}

// retNow is the reference clock of the prune cases; the stores stamp
// updated_at with the real clock, so rows written "now" are recent.
func retNow() time.Time { return time.Now().UTC().Truncate(time.Second) }

func pruneBothOld(t *testing.T, st RetentionBackend, ctx context.Context) {
	now := retNow()
	old := now.Add(-40 * 24 * time.Hour)
	cutoff := now.Add(-30 * 24 * time.Hour)
	upsert(t, st, ctx, sess("m1", "ancient", core.SessionStopped, old))
	upsert(t, st, ctx, sess("m1", "live-idle", core.SessionYourTurn, old)) // old event, written just now
	upsert(t, st, ctx, sess("m1", "recent", core.SessionWorking, now))
	upsert(t, st, ctx, sess("m1", "stale-write", core.SessionWorking, now.Add(-time.Hour)))
	for _, id := range []string{"ancient", "stale-write"} {
		if err := st.BackdateUpdatedAt(ctx, "m1", id, old); err != nil {
			t.Fatal(err)
		}
	}
	res, err := st.PruneSessions(ctx, store.PruneOptions{Before: cutoff, Pause: -1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows != 1 {
		t.Fatalf("deleted %d rows, want 1 (only the row with both times old)", res.Rows)
	}
	left, err := st.ListSessions(ctx, core.SessionFilter{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, s := range left {
		ids[s.SessionID] = true
	}
	if ids["ancient"] || !ids["live-idle"] || !ids["recent"] || !ids["stale-write"] {
		t.Fatalf("survivors = %v", ids)
	}
}

func pruneGone(t *testing.T, st RetentionBackend, ctx context.Context) {
	now := retNow()
	old := now.Add(-40 * 24 * time.Hour)
	for _, state := range []string{core.SessionGone, core.SessionWorking, core.SessionNeedsYou, core.SessionFailed} {
		upsert(t, st, ctx, sess("m1", "s-"+state, state, old))
		if err := st.BackdateUpdatedAt(ctx, "m1", "s-"+state, old); err != nil {
			t.Fatal(err)
		}
	}
	res, err := st.PruneSessions(ctx, store.PruneOptions{Before: now.Add(-30 * 24 * time.Hour), Pause: -1})
	if err != nil || res.Rows != 4 {
		t.Fatalf("res = %+v, err %v; want 4 rows (gone is an ordinary row)", res, err)
	}
}

func pruneBatches(t *testing.T, st RetentionBackend, ctx context.Context) {
	now := retNow()
	old := now.Add(-40 * 24 * time.Hour)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("s%d", i)
		upsert(t, st, ctx, sess("m1", id, core.SessionStopped, old.Add(time.Duration(i)*time.Minute)))
		if err := st.BackdateUpdatedAt(ctx, "m1", id, old); err != nil {
			t.Fatal(err)
		}
	}
	res, err := st.PruneSessions(ctx, store.PruneOptions{Before: now, BatchSize: 1, Pause: -1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows != 5 || res.Batches < 5 {
		t.Fatalf("res = %+v, want 5 rows over at least 5 batches", res)
	}
	if left, _ := st.ListSessions(ctx, core.SessionFilter{}); len(left) != 0 {
		t.Fatalf("%d rows left", len(left))
	}
}

func pruneDryRun(t *testing.T, st RetentionBackend, ctx context.Context) {
	now := retNow()
	old := now.Add(-40 * 24 * time.Hour)
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("s%d", i)
		upsert(t, st, ctx, sess("m1", id, core.SessionStopped, old))
		if err := st.BackdateUpdatedAt(ctx, "m1", id, old); err != nil {
			t.Fatal(err)
		}
	}
	upsert(t, st, ctx, sess("m1", "kept", core.SessionWorking, now))
	res, err := st.PruneSessions(ctx, store.PruneOptions{Before: now.Add(-30 * 24 * time.Hour), DryRun: true})
	if err != nil || res.Rows != 3 || res.Batches != 0 {
		t.Fatalf("dry run = %+v, err %v; want 3 rows, 0 batches", res, err)
	}
	if left, _ := st.ListSessions(ctx, core.SessionFilter{}); len(left) != 4 {
		t.Fatalf("dry run left %d rows, want 4", len(left))
	}
	if n, err := st.PruneSessionRollups(ctx, "2100-01-01", true); err != nil || n != 0 {
		t.Fatalf("dry-run rollup prune = %d, %v", n, err)
	}
}

func pruneZero(t *testing.T, st RetentionBackend, ctx context.Context) {
	old := retNow().Add(-400 * 24 * time.Hour)
	upsert(t, st, ctx, sess("m1", "a", core.SessionStopped, old))
	if err := st.BackdateUpdatedAt(ctx, "m1", "a", old); err != nil {
		t.Fatal(err)
	}
	res, err := st.PruneSessions(ctx, store.PruneOptions{})
	if err != nil || res.Rows != 0 || res.Batches != 0 {
		t.Fatalf("res = %+v, err %v; a zero Before must delete nothing", res, err)
	}
}

func pruneRollups(t *testing.T, st RetentionBackend, ctx context.Context) {
	for _, d := range []time.Time{base, base.Add(24 * time.Hour), base.Add(48 * time.Hour)} {
		upsert(t, st, ctx, sess("m1", d.Format("0102"), core.SessionStopped, d))
	}
	for _, day := range []string{"2026-06-01", "2026-06-02", "2026-06-03"} {
		rollup(t, st, ctx, utc, day, true)
	}
	if n, err := st.PruneSessionRollups(ctx, "2026-06-03", true); err != nil || n != 2 {
		t.Fatalf("dry run = %d, %v; want 2", n, err)
	}
	if got := rollups(t, st, ctx, "2026-06-01", "2026-06-03"); len(got) != 3 {
		t.Fatalf("dry run deleted rollups: %+v", got)
	}
	if n, err := st.PruneSessionRollups(ctx, "2026-06-03", false); err != nil || n != 2 {
		t.Fatalf("prune = %d, %v; want 2", n, err)
	}
	got := rollups(t, st, ctx, "2026-06-01", "2026-06-03")
	if len(got) != 1 || got[0].Day != "2026-06-03" {
		t.Fatalf("rollups = %+v, want only 2026-06-03", got)
	}
}

// rollupThenPrune is the ordering the app enforces: the totals of the rows a
// prune deletes are still in the rollup afterwards.
func rollupThenPrune(t *testing.T, st RetentionBackend, ctx context.Context) {
	now := retNow()
	old := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, utc).Add(-40 * 24 * time.Hour)
	day := old.Format(core.DayLayout)
	for i, cost := range []float64{1.5, 2.5} {
		id := fmt.Sprintf("s%d", i)
		upsert(t, st, ctx, withUsage(sess("m1", id, core.SessionStopped, old.Add(time.Duration(i)*time.Minute)), "api", cost, 10, 1, 1, 1))
		if err := st.BackdateUpdatedAt(ctx, "m1", id, old); err != nil {
			t.Fatal(err)
		}
	}
	rollup(t, st, ctx, utc, day, true)
	res, err := st.PruneSessions(ctx, store.PruneOptions{Before: now.Add(-30 * 24 * time.Hour), Pause: -1})
	if err != nil || res.Rows != 2 {
		t.Fatalf("prune = %+v, %v", res, err)
	}
	got := rollups(t, st, ctx, day, day)
	if len(got) != 1 || got[0].Sessions != 2 || math.Abs(got[0].CostUSDEst-4) > 1e-9 || got[0].TokensIn != 20 || !got[0].Finalized {
		t.Fatalf("rollup after prune = %+v", got)
	}
}
