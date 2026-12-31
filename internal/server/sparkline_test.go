package server

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

var sparkT0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// seriesChecks builds oldest-first checks 30 s apart carrying "p95_ms" = vals[i]
// (NaN-free; use skip to leave a value out) and returns them newest first, as
// ListChecks does.
func seriesChecks(step time.Duration, vals ...float64) []core.Check {
	cs := make([]core.Check, len(vals))
	for i, v := range vals {
		cs[i] = core.Check{Component: "api", State: core.StateOperational, CheckedAt: sparkT0.Add(time.Duration(i) * step),
			Values: map[string]float64{"p95_ms": v}, Unit: "ms"}
	}
	return newestFirst(cs)
}

func newestFirst(cs []core.Check) []core.Check {
	out := make([]core.Check, len(cs))
	for i, c := range cs {
		out[len(cs)-1-i] = c
	}
	return out
}

var pointRE = regexp.MustCompile(`(-?\d+),(-?\d+)`)

func allPoints(sv *sparkView) [][2]int {
	var out [][2]int
	for _, l := range sv.Lines {
		for _, m := range pointRE.FindAllStringSubmatch(l, -1) {
			x, _ := strconv.Atoi(m[1])
			y, _ := strconv.Atoi(m[2])
			out = append(out, [2]int{x, y})
		}
	}
	for _, d := range sv.Dots {
		out = append(out, [2]int{d.X, d.Y})
	}
	return out
}

func TestBuildSparkGeometry(t *testing.T) {
	step := 30 * time.Second
	tests := []struct {
		name      string
		checks    []core.Check
		wantNil   bool
		wantLines int
		wantDots  int // including the newest dot
		check     func(t *testing.T, sv *sparkView)
	}{
		{name: "rising", checks: seriesChecks(step, 1, 2, 3, 4, 5, 6), wantLines: 1, wantDots: 1,
			check: func(t *testing.T, sv *sparkView) {
				pts := allPoints(sv)
				if pts[0][1] != 24 || pts[len(pts)-1][1] != 4 {
					t.Errorf("rising series must span the full height: %v", pts)
				}
			}},
		{name: "flat is centered", checks: seriesChecks(step, 5, 5, 5, 5), wantLines: 1, wantDots: 1,
			check: func(t *testing.T, sv *sparkView) {
				for _, p := range allPoints(sv) {
					if p[1] != 14 {
						t.Errorf("flat point not centered: %v", p)
					}
				}
				if !strings.Contains(sv.Desc, "Range 5 ms to 5 ms") {
					t.Errorf("real range missing from desc: %s", sv.Desc)
				}
			}},
		{name: "all zero", checks: seriesChecks(step, 0, 0, 0), wantLines: 1, wantDots: 1,
			check: func(t *testing.T, sv *sparkView) {
				for _, p := range allPoints(sv) {
					if p[1] != 14 {
						t.Errorf("zero point not centered: %v", p)
					}
				}
			}},
		{name: "near flat uses a floor span", checks: seriesChecks(step, 100, 101, 100, 101), wantLines: 1, wantDots: 1,
			check: func(t *testing.T, sv *sparkView) {
				for _, p := range allPoints(sv) {
					if p[1] <= 4 || p[1] >= 24 {
						t.Errorf("near-flat noise drawn at an extreme: %v", p)
					}
				}
			}},
		{name: "single check", checks: seriesChecks(step, 1), wantNil: true},
		{name: "two points", checks: seriesChecks(step, 1, 3), wantLines: 1, wantDots: 1},
		{name: "same instant", checks: seriesChecks(0, 1, 2, 3), wantNil: true},
		{name: "no history", checks: nil, wantNil: true},
		{name: "one sample among checks", wantNil: true, checks: func() []core.Check {
			cs := seriesChecks(step, 1, 2, 3)
			cs[0].Values, cs[1].Values = nil, nil
			return cs
		}()},
		{name: "null value breaks the line", wantLines: 2, wantDots: 1, checks: func() []core.Check {
			cs := seriesChecks(step, 1, 2, 3, 4, 5, 6, 7) // newest first
			cs[3].Values, cs[3].Unit = nil, ""            // the middle check
			return cs
		}()},
		{name: "gap over 3x the median breaks the line", wantLines: 2, wantDots: 1, checks: func() []core.Check {
			base := []core.Check{}
			for i := 0; i < 8; i++ {
				at := sparkT0.Add(time.Duration(i) * step)
				if i >= 4 {
					at = at.Add(10 * time.Minute)
				}
				base = append(base, core.Check{Component: "api", CheckedAt: at, Values: map[string]float64{"p95_ms": float64(i)}, Unit: "ms"})
			}
			return newestFirst(base)
		}()},
		{name: "lone point becomes a dot", wantLines: 1, wantDots: 2, checks: func() []core.Check {
			cs := seriesChecks(step, 1, 2, 3, 4, 5, 6)
			cs[4].Values, cs[4].Unit = nil, "" // isolates cs[5] (oldest)
			return cs
		}()},
		{name: "older unit is dropped", wantLines: 1, wantDots: 1, checks: func() []core.Check {
			cs := seriesChecks(step, 1, 2, 3, 4, 5, 6)
			cs[4].Unit, cs[5].Unit = "s", "s"
			return cs
		}(), check: func(t *testing.T, sv *sparkView) {
			if !strings.HasSuffix(sv.Label, " ms") {
				t.Errorf("label unit = %q", sv.Label)
			}
		}},
		{name: "most points wins over alphabetical", wantLines: 1, wantDots: 1, checks: func() []core.Check {
			cs := seriesChecks(step, 1, 2, 3, 4)
			for i := range cs {
				cs[i].Values = map[string]float64{"aaa": 1, "zzz": float64(i)}
			}
			delete(cs[0].Values, "aaa")
			return cs
		}(), check: func(t *testing.T, sv *sparkView) {
			if !strings.HasPrefix(sv.Title, "zzz,") {
				t.Errorf("title %q", sv.Title)
			}
		}},
		{name: "most points wins, ties alphabetical", wantLines: 1, wantDots: 1, checks: func() []core.Check {
			cs := seriesChecks(step, 1, 2, 3, 4)
			for i := range cs {
				cs[i].Values = map[string]float64{"qps": 9, "queue_depth": float64(i)}
			}
			return cs
		}(), check: func(t *testing.T, sv *sparkView) {
			if !strings.HasPrefix(sv.Title, "qps,") || !strings.Contains(sv.Desc, "Other values: queue_depth.") {
				t.Errorf("title %q desc %q", sv.Title, sv.Desc)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sv := buildSpark("api", tc.checks)
			if tc.wantNil {
				if sv != nil {
					t.Fatalf("want no chart, got %+v", sv)
				}
				return
			}
			if sv == nil {
				t.Fatal("want a chart, got nil")
			}
			if len(sv.Lines) != tc.wantLines || len(sv.Dots) != tc.wantDots {
				t.Errorf("lines=%d dots=%d, want %d and %d: %+v", len(sv.Lines), len(sv.Dots), tc.wantLines, tc.wantDots, sv)
			}
			for _, p := range allPoints(sv) {
				if p[0] < 4 || p[0] > 108 || p[1] < 4 || p[1] > 24 {
					t.Errorf("point %v outside the plot box", p)
				}
			}
			if !sv.Dots[len(sv.Dots)-1].Now {
				t.Error("the last dot must be the newest point")
			}
			if again := buildSpark("api", tc.checks); !sameSpark(sv, again) {
				t.Error("output differs between two calls")
			}
			if tc.check != nil {
				tc.check(t, sv)
			}
		})
	}
}

func sameSpark(a, b *sparkView) bool {
	return a.ID == b.ID && a.Title == b.Title && a.Desc == b.Desc && a.Label == b.Label &&
		strings.Join(a.Lines, "|") == strings.Join(b.Lines, "|") && len(a.Dots) == len(b.Dots) && len(a.Marks) == len(b.Marks)
}

// withStates sets the state of oldest-first index ranges on seriesChecks output.
func withStates(cs []core.Check, states ...core.HealthState) []core.Check {
	for i, st := range states { // i is oldest-first
		cs[len(cs)-1-i].State = st
	}
	return cs
}

func TestSparkMarkers(t *testing.T) {
	step := 30 * time.Second
	up, down, deg, unk := core.StateOperational, core.StateDown, core.StateDegraded, core.StateUnknown

	t.Run("one run is one bar spanning it", func(t *testing.T) {
		st := make([]core.HealthState, 40)
		for i := range st {
			st[i] = up
			if i >= 10 && i < 30 {
				st[i] = down
			}
		}
		vals := make([]float64, 40)
		for i := range vals {
			vals[i] = float64(i % 7)
		}
		sv := buildSpark("api", withStates(seriesChecks(step, vals...), st...))
		if len(sv.Marks) != 1 || sv.Marks[0].Kind != markDown {
			t.Fatalf("marks = %+v", sv.Marks)
		}
		// 20 down checks, then recovery at index 30: spans index 10..30 of 39.
		want := 53
		if w := sv.Marks[0].W; w < want-1 || w > want+1 {
			t.Errorf("bar width %d, want about %d", w, want)
		}
		if !strings.Contains(sv.Desc, "Down 1 period, longest 10 minutes.") {
			t.Errorf("desc: %s", sv.Desc)
		}
	})
	t.Run("separate runs get separate markers and tiny runs a minimum bar", func(t *testing.T) {
		sv := buildSpark("api", withStates(seriesChecks(step, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12),
			up, down, up, up, down, up, up, up, up, up, up, up))
		if len(sv.Marks) != 2 {
			t.Fatalf("marks = %+v", sv.Marks)
		}
		for _, m := range sv.Marks {
			if m.W < sparkMinBar {
				t.Errorf("bar narrower than the minimum: %+v", m)
			}
			if m.X < 4 || m.X+m.W > 108 {
				t.Errorf("bar outside the plot: %+v", m)
			}
		}
		if !strings.Contains(sv.Desc, "Down 2 periods, longest") {
			t.Errorf("desc: %s", sv.Desc)
		}
	})
	t.Run("degraded is a path on the line, unknown a circle", func(t *testing.T) {
		sv := buildSpark("api", withStates(seriesChecks(step, 1, 2, 3, 4, 5, 6),
			up, deg, up, unk, up, up))
		var kinds []string
		for _, m := range sv.Marks {
			kinds = append(kinds, m.Kind)
			if m.Kind == markDegraded && (m.D == "" || m.Y < 4 || m.Y > 24) {
				t.Errorf("degraded mark %+v", m)
			}
		}
		if strings.Join(kinds, ",") != "degraded,unknown" {
			t.Errorf("kinds = %v", kinds)
		}
	})
	t.Run("marker without a value sits on the baseline", func(t *testing.T) {
		cs := withStates(seriesChecks(step, 1, 2, 3, 4, 5, 6), up, up, deg, up, up, up)
		cs[3].Values, cs[3].Unit = nil, "" // oldest-first index 2
		sv := buildSpark("api", cs)
		for _, m := range sv.Marks {
			if m.Kind == markDegraded && m.Y != 24 {
				t.Errorf("degraded without a value must sit on the baseline: %+v", m)
			}
		}
	})
	t.Run("more than 12 periods keeps down first then newest", func(t *testing.T) {
		const n = 60
		vals := make([]float64, n)
		st := make([]core.HealthState, n)
		for i := range st {
			vals[i] = float64(i)
			st[i] = up
			if i%2 == 1 && i < 50 { // 25 isolated degraded periods
				st[i] = deg
			}
		}
		st[3] = down // the oldest period overall, but down keeps its slot
		sv := buildSpark("api", withStates(seriesChecks(step, vals...), st...))
		if len(sv.Marks) != sparkMaxMarks {
			t.Fatalf("marks = %d, want %d", len(sv.Marks), sparkMaxMarks)
		}
		if sv.Marks[0].Kind != markDown {
			t.Errorf("down must be kept: %+v", sv.Marks)
		}
		if !strings.Contains(sv.Desc, "Degraded 24 periods") || !strings.Contains(sv.Desc, "Down 1 period") {
			t.Errorf("desc must count every period: %s", sv.Desc)
		}
	})
}

func TestSparkSummary(t *testing.T) {
	step := 30 * time.Second
	cs := withStates(seriesChecks(step, 35.8, 40, 44.7, 41, 38, 41),
		core.StateOperational, core.StateDown, core.StateDown, core.StateOperational, core.StateDegraded, core.StateOperational)
	sv := buildSpark("api", cs)
	want := "Last 6 checks over 2 minutes. Range 35.8 ms to 44.7 ms, latest value 41 ms. Down 1 period, longest 1 minute. Degraded 1 period, longest 30 seconds."
	// 30 s is under a minute, so formatAge says "less than a minute".
	want = strings.Replace(want, "longest 30 seconds", "longest less than a minute", 1)
	if sv.Desc != want {
		t.Errorf("desc =\n%s\nwant\n%s", sv.Desc, want)
	}
	if sv.Title != "p95_ms, last 6 checks" || sv.Label != "41 ms" {
		t.Errorf("title %q label %q", sv.Title, sv.Label)
	}

	t.Run("newest reported none", func(t *testing.T) {
		cs := seriesChecks(step, 1, 2, 3, 4)
		cs[0].Values, cs[0].Unit, cs[0].State = nil, "", core.StateDown
		sv := buildSpark("api", cs)
		if !strings.Contains(sv.Desc, "last value 3 ms; the newest check did not report p95_ms.") {
			t.Errorf("desc: %s", sv.Desc)
		}
		if !strings.Contains(sv.Desc, "Last 4 checks over") || !strings.Contains(sv.Desc, " 3 of them reported p95_ms.") {
			t.Errorf("desc does not give the plotted count: %s", sv.Desc)
		}
		if sv.Label != "3 ms" {
			t.Errorf("label = %q", sv.Label)
		}
	})
	t.Run("newest reported another series", func(t *testing.T) {
		// Alternating a and b: the tie picks a, and the newest check carries only b.
		cs := make([]core.Check, 6)
		for i := range cs {
			name := "a"
			if i%2 == 1 {
				name = "b"
			}
			cs[i] = core.Check{Component: "api", State: core.StateOperational, CheckedAt: sparkT0.Add(time.Duration(i) * step),
				Values: map[string]float64{name: float64(10 * (i + 1))}, Unit: "u"}
		}
		sv := buildSpark("api", newestFirst(cs))
		if strings.Contains(sv.Desc, "reported none") {
			t.Errorf("desc says the newest check reported none: %s", sv.Desc)
		}
		for _, want := range []string{"the newest check did not report a.", " 3 of them reported a.", "Other values: b."} {
			if !strings.Contains(sv.Desc, want) {
				t.Errorf("desc missing %q: %s", want, sv.Desc)
			}
		}
	})
	t.Run("every check plotted adds no count sentence", func(t *testing.T) {
		sv := buildSpark("api", seriesChecks(step, 1, 2, 3))
		if strings.Contains(sv.Desc, "of them reported") {
			t.Errorf("desc: %s", sv.Desc)
		}
	})
	t.Run("under a minute", func(t *testing.T) {
		sv := buildSpark("api", seriesChecks(5*time.Second, 1, 2, 3))
		if !strings.HasPrefix(sv.Desc, "Last 3 checks within a minute.") {
			t.Errorf("desc: %s", sv.Desc)
		}
	})
	t.Run("long span uses the spoken age", func(t *testing.T) {
		sv := buildSpark("api", seriesChecks(5*time.Minute, make([]float64, 60)...))
		if !strings.HasPrefix(sv.Desc, "Last 60 checks over 4 hours 55 minutes.") {
			t.Errorf("desc: %s", sv.Desc)
		}
	})
	t.Run("many other values are capped", func(t *testing.T) {
		cs := seriesChecks(step, 1, 2, 3)
		cs[0].Values = map[string]float64{"p95_ms": 1, "a": 1, "b": 1, "c": 1, "d": 1, "e": 1, "f": 1, "g": 1}
		sv := buildSpark("api", cs)
		if !strings.Contains(sv.Desc, "Other values: a, b, c, d, e and 2 more.") {
			t.Errorf("desc: %s", sv.Desc)
		}
	})
}

func TestFormatValue(t *testing.T) {
	for _, tc := range []struct {
		v    float64
		unit string
		want string
	}{
		{0, "ms", "0 ms"},
		{0.025, "s", "0.025 s"},
		{4.1, "ms", "4.1 ms"},
		{4.1234, "ms", "4.12 ms"},
		{41.2, "ms", "41.2 ms"},
		{41, "ms", "41 ms"},
		{100.4, "ms", "100 ms"},
		{1234.5, "jobs", "1,235 jobs"},
		{1234567, "", "1,234,567"},
		{-4.1, "ms", "-4.1 ms"},
		{-1234.5, "", "-1,235"},
		{20.7, "jobs", "20.7 jobs"},
		{99.5, "%", "99.5%"},
		{-0.0001, "", "-0.0001"},
	} {
		if got := formatValue(tc.v, tc.unit); got != tc.want {
			t.Errorf("formatValue(%v, %q) = %q, want %q", tc.v, tc.unit, got, tc.want)
		}
	}
}

// countingHistory counts ListChecks calls and can block or fail them.
type countingHistory struct {
	store.CheckHistory
	calls   atomic.Int64
	fail    atomic.Bool
	block   atomic.Bool
	timeout atomic.Int64 // calls that ended on a context deadline
}

func (h *countingHistory) ListChecks(ctx context.Context, comp string, since time.Time, limit int) ([]core.Check, error) {
	h.calls.Add(1)
	if h.block.Load() {
		<-ctx.Done()
		h.timeout.Add(1)
		return nil, ctx.Err()
	}
	if h.fail.Load() {
		return nil, errors.New("history down: secret-dsn-detail")
	}
	return h.CheckHistory.ListChecks(ctx, comp, since, limit)
}
