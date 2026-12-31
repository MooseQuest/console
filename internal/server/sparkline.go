package server

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moosequest/console/internal/core"
)

// Sparkline geometry: a fixed box with integer coordinates, so the markup stays
// small and identical for identical data.
const (
	sparkW   = 112 // box width
	sparkH   = 28  // box height
	sparkPad = 4   // padding on every side
	sparkMin = sparkPad
	sparkMax = sparkW - sparkPad // right edge of the plot
	sparkTop = sparkPad
	sparkBot = sparkH - sparkPad // y of the lowest plotted value (and the baseline)

	// sparkMaxMarks caps the state markers drawn per chart; the summary still
	// counts every period.
	sparkMaxMarks = 12
	// sparkMinBar is the narrowest down bar, so a one-check outage stays visible.
	sparkMinBar = 6
)

// sparkBudget is how long one build may spend reading history.
const sparkBudget = time.Second

// Marker kinds. Each has its own shape (rect, path, circle) so state is never
// carried by color alone.
const (
	markDown     = "down"
	markDegraded = "degraded"
	markUnknown  = "unknown"
)

// sparkMark is one non-operational period drawn on the chart.
type sparkMark struct {
	Kind string
	X, Y int
	W    int    // down only: bar width
	D    string // degraded only: path data
}

// sparkDot is a lone point (a segment of one) or the newest point.
type sparkDot struct {
	X, Y int
	Now  bool
}

// sparkView is plain data for the template, which builds every element itself
// (nothing here is trusted markup).
type sparkView struct {
	// ID prefixes the <title> and <desc> ids; it is the row's DOMID, so it is
	// unique per component and safe inside an id.
	ID    string
	Title string
	Desc  string
	// Label is the newest plotted value as text, drawn next to the chart.
	Label string
	// Lines are the points attributes of the polylines.
	Lines []string
	Dots  []sparkDot
	Marks []sparkMark
}

// sparkPoint is one plotted sample of the chosen series.
type sparkPoint struct {
	idx  int // index into the oldest-first checks
	x, y int
	v    float64
}

// buildSpark turns a component's recent checks (newest first, as ListChecks
// returns them) into a chart. It returns nil when there is nothing worth
// drawing: fewer than two checks, no time span, or fewer than two samples of
// one numeric series. It is pure and reads no clock, so the same checks always
// give the same output.
func buildSpark(id string, newestFirst []core.Check) *sparkView {
	if len(newestFirst) < 2 {
		return nil
	}
	cs := make([]core.Check, len(newestFirst))
	for i, c := range newestFirst {
		cs[len(cs)-1-i] = c
	}
	t0, t1 := cs[0].CheckedAt, cs[len(cs)-1].CheckedAt
	span := t1.Sub(t0)
	if span <= 0 {
		return nil
	}
	name := pickSeries(cs)
	if name == "" {
		return nil
	}
	// The unit of the newest check that carries the series wins; samples with
	// another unit are dropped (the scale would be meaningless).
	unit := ""
	for i := len(cs) - 1; i >= 0; i-- {
		if _, ok := sampleOf(cs[i], name); ok {
			unit = cs[i].Unit
			break
		}
	}
	usable := func(c core.Check) (float64, bool) {
		v, ok := sampleOf(c, name)
		return v, ok && c.Unit == unit
	}

	var raw []sparkPoint
	lo, hi := math.Inf(1), math.Inf(-1)
	for i, c := range cs {
		if v, ok := usable(c); ok {
			raw = append(raw, sparkPoint{idx: i, v: v})
			lo, hi = math.Min(lo, v), math.Max(hi, v)
		}
	}
	if len(raw) < 2 {
		return nil
	}

	xOf := func(t time.Time) int {
		return sparkMin + int(math.Round(float64(t.Sub(t0))/float64(span)*float64(sparkMax-sparkMin)))
	}
	// Autoscale to min..max. A flat or near-flat series (range under 10 percent
	// of the larger magnitude) is drawn on a floor span, centered, so noise does
	// not look like drama; the real range stays in the summary.
	plotLo, plotSpan := lo, hi-lo
	mag := math.Max(math.Abs(lo), math.Abs(hi))
	if plotSpan <= 0.10*mag || plotSpan == 0 {
		floor := 0.10 * mag
		if floor == 0 {
			floor = 1
		}
		plotLo, plotSpan = (lo+hi)/2-floor/2, floor
	}
	yOf := func(v float64) int {
		y := sparkBot - int(math.Round((v-plotLo)/plotSpan*float64(sparkBot-sparkTop)))
		return min(max(y, sparkTop), sparkBot)
	}
	for i := range raw {
		raw[i].x = xOf(cs[raw[i].idx].CheckedAt)
		raw[i].y = yOf(raw[i].v)
	}

	// Break the line where a check has no sample or the collector went quiet
	// for more than 3x the median interval (at least 1 s).
	gap := 3 * medianInterval(cs)
	if gap < time.Second {
		gap = time.Second
	}
	var segs [][]sparkPoint
	for i, p := range raw {
		if i > 0 {
			prev := raw[i-1]
			contiguous := prev.idx == p.idx-1 && cs[p.idx].CheckedAt.Sub(cs[prev.idx].CheckedAt) <= gap
			if contiguous {
				segs[len(segs)-1] = append(segs[len(segs)-1], p)
				continue
			}
		}
		segs = append(segs, []sparkPoint{p})
	}

	sv := &sparkView{ID: id}
	last := raw[len(raw)-1]
	for _, seg := range segs {
		// Drop consecutive duplicates: a flat stretch costs no extra bytes.
		pts := seg[:1:1]
		for _, p := range seg[1:] {
			if q := pts[len(pts)-1]; q.x != p.x || q.y != p.y {
				pts = append(pts, p)
			}
		}
		if len(pts) == 1 {
			if pts[0].idx != last.idx {
				sv.Dots = append(sv.Dots, sparkDot{X: pts[0].x, Y: pts[0].y})
			}
			continue
		}
		var b strings.Builder
		for i, p := range pts {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(strconv.Itoa(p.x))
			b.WriteByte(',')
			b.WriteString(strconv.Itoa(p.y))
		}
		sv.Lines = append(sv.Lines, b.String())
	}
	sv.Dots = append(sv.Dots, sparkDot{X: last.x, Y: last.y, Now: true})

	// Markers and the per-state period totals for the summary.
	type period struct {
		kind   string
		start  int
		dur    time.Duration
		x0, x1 int
		py     int
	}
	var periods []period
	byIdx := map[int]sparkPoint{}
	for _, p := range raw {
		byIdx[p.idx] = p
	}
	for a := 0; a < len(cs); {
		st := cs[a].State
		b := a
		for b+1 < len(cs) && cs[b+1].State == st {
			b++
		}
		if st != core.StateOperational {
			end := cs[b].CheckedAt
			if b+1 < len(cs) {
				end = cs[b+1].CheckedAt
			}
			p := period{start: a, dur: end.Sub(cs[a].CheckedAt), x0: xOf(cs[a].CheckedAt), x1: xOf(end), py: sparkBot}
			if bp, ok := byIdx[a]; ok {
				p.py = bp.y
			}
			switch st {
			case core.StateDown:
				p.kind = markDown
			case core.StateDegraded:
				p.kind = markDegraded
			default:
				p.kind = markUnknown
			}
			periods = append(periods, p)
		}
		a = b + 1
	}
	shown := append([]period(nil), periods...)
	sort.SliceStable(shown, func(i, j int) bool {
		if di, dj := shown[i].kind == markDown, shown[j].kind == markDown; di != dj {
			return di
		}
		return shown[i].start > shown[j].start
	})
	if len(shown) > sparkMaxMarks {
		shown = shown[:sparkMaxMarks]
	}
	sort.Slice(shown, func(i, j int) bool { return shown[i].start < shown[j].start })
	for _, p := range shown {
		m := sparkMark{Kind: p.kind}
		switch p.kind {
		case markDown:
			w := p.x1 - p.x0
			x := p.x0
			if w < sparkMinBar {
				x, w = (p.x0+p.x1)/2-sparkMinBar/2, sparkMinBar
			}
			m.X, m.W, m.Y = min(max(x, sparkMin), sparkMax-w), w, sparkBot+1
		case markDegraded:
			m.X, m.Y = p.x0, p.py
			m.D = fmt.Sprintf("M%d %dl3 6h-6z", m.X, m.Y-3)
		default:
			m.X, m.Y = p.x0, sparkBot
		}
		sv.Marks = append(sv.Marks, m)
	}

	sv.Label = formatValue(last.v, unit)
	sv.Title = fmt.Sprintf("%s, last %d checks", name, len(cs))
	sv.Desc = sparkSummary(name, unit, cs, len(raw), span, lo, hi, last, periodStats(periods, func(p period) (string, time.Duration) { return p.kind, p.dur }))
	return sv
}

// periodStat is the count and longest duration of one marker kind.
type periodStat struct {
	n       int
	longest time.Duration
}

func periodStats[T any](ps []T, f func(T) (string, time.Duration)) map[string]periodStat {
	out := map[string]periodStat{}
	for _, p := range ps {
		k, d := f(p)
		s := out[k]
		s.n++
		s.longest = max(s.longest, d)
		out[k] = s
	}
	return out
}

// sparkSummary is the text alternative's <desc>. It holds no wall-clock or
// relative time, so it is byte-stable until the data changes.
// plotted is the number of checks that carried the charted series in its unit;
// when it is fewer than len(cs) the text says so, so the count is not overstated.
func sparkSummary(name, unit string, cs []core.Check, plotted int, span time.Duration, lo, hi float64, last sparkPoint, stats map[string]periodStat) string {
	var b strings.Builder
	_, spoken, _ := formatAge(span)
	if span < time.Minute {
		fmt.Fprintf(&b, "Last %d checks within a minute.", len(cs))
	} else {
		fmt.Fprintf(&b, "Last %d checks over %s.", len(cs), spoken)
	}
	if plotted < len(cs) {
		fmt.Fprintf(&b, " %d of them reported %s.", plotted, name)
	}
	fmt.Fprintf(&b, " Range %s to %s, ", formatValue(lo, unit), formatValue(hi, unit))
	if last.idx == len(cs)-1 {
		fmt.Fprintf(&b, "latest value %s.", formatValue(last.v, unit))
	} else {
		fmt.Fprintf(&b, "last value %s; the newest check did not report %s.", formatValue(last.v, unit), name)
	}
	for _, k := range []struct{ kind, label string }{{markDown, "Down"}, {markDegraded, "Degraded"}, {markUnknown, "Unknown"}} {
		s, ok := stats[k.kind]
		if !ok {
			continue
		}
		noun := "periods"
		if s.n == 1 {
			noun = "period"
		}
		_, long, _ := formatAge(s.longest)
		fmt.Fprintf(&b, " %s %d %s, longest %s.", k.label, s.n, noun, long)
	}
	if others := otherSeries(cs, name); len(others) > 0 {
		const show = 5
		more := ""
		if len(others) > show {
			more = fmt.Sprintf(" and %d more", len(others)-show)
			others = others[:show]
		}
		fmt.Fprintf(&b, " Other values: %s%s.", strings.Join(others, ", "), more)
	}
	return b.String()
}

// sampleOf returns the finite value of a named series on a check.
func sampleOf(c core.Check, name string) (float64, bool) {
	v, ok := c.Values[name]
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// pickSeries chooses the series to plot: the name present on the most checks,
// ties to the first name alphabetically. It does not depend on the newest
// check alone, so it is stable across polls.
func pickSeries(cs []core.Check) string {
	counts := map[string]int{}
	for _, c := range cs {
		for n := range c.Values {
			if _, ok := sampleOf(c, n); ok {
				counts[n]++
			}
		}
	}
	best, bestN := "", 0
	for n, k := range counts {
		if k > bestN || (k == bestN && n < best) {
			best, bestN = n, k
		}
	}
	return best
}

// otherSeries lists the names that were not plotted, sorted.
func otherSeries(cs []core.Check, plotted string) []string {
	seen := map[string]bool{}
	for _, c := range cs {
		for n := range c.Values {
			if n != plotted {
				seen[n] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// medianInterval is the median gap between consecutive checks.
func medianInterval(cs []core.Check) time.Duration {
	d := make([]time.Duration, 0, len(cs)-1)
	for i := 1; i < len(cs); i++ {
		d = append(d, cs[i].CheckedAt.Sub(cs[i-1].CheckedAt))
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[len(d)/2]
}

// formatValue renders a measurement with three significant digits, thousands
// separators from 1,000 up, and the unit after a space ("41 ms", "20.7 jobs";
// "%" attaches). It is pure.
func formatValue(v float64, unit string) string {
	var s string
	a := math.Abs(v)
	switch {
	case a == 0:
		s = "0"
	case a >= 100:
		s = groupThousands(strconv.FormatFloat(math.Round(v), 'f', 0, 64))
	default:
		dec := 2 - int(math.Floor(math.Log10(a)))
		dec = min(max(dec, 0), 8)
		s = strconv.FormatFloat(v, 'f', dec, 64)
		if strings.Contains(s, ".") {
			s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		}
	}
	if s == "-0" {
		s = "0"
	}
	switch unit {
	case "":
		return s
	case "%":
		return s + "%"
	}
	return s + " " + unit
}

func groupThousands(s string) string {
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

// sparkMemoEntry is a built chart (nil when the history had none) for one
// component, valid while its latest check and the window size are unchanged.
type sparkMemoEntry struct {
	checkedAt time.Time
	n         int
	spark     *sparkView
}

// sparkMemo remembers charts per component so a rebuild only reads history for
// components that have a new result.
type sparkMemo struct {
	mu sync.Mutex
	m  map[string]sparkMemoEntry
}

// attachSparks fills componentView.Spark for every row that qualifies and
// reports whether any row has a chart, which decides the page-wide Trend column
// (and is written to every view so a row template needs no page data). History
// comes through app.History, never the HTTP route. A store without history, or
// CONSOLE_STATUS_SPARKLINE_POINTS=0, makes it a no-op: no column, no query.
//
// Reads are one bounded ListChecks per eligible component, skipped on a memo
// hit, and the whole phase runs under sparkBudget. A failed read or a spent
// budget leaves that row without a chart (no banner); the next build retries.
func (s *Server) attachSparks(ctx context.Context, views []componentView) bool {
	n := s.app.Config.StatusSparklinePoints
	if s.app.History == nil || n <= 0 {
		return false
	}
	budget := sparkBudget
	if s.sparkBudget > 0 {
		budget = s.sparkBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	s.spark.mu.Lock()
	defer s.spark.mu.Unlock()
	if s.spark.m == nil {
		s.spark.m = map[string]sparkMemoEntry{}
	}
	live := make(map[string]bool, len(views))
	failed := 0
	var firstErr error
	for i := range views {
		v := &views[i]
		live[v.Key] = true
		if !v.HasCheck || !(v.hasValues || v.State != core.StateOperational || v.Stale) {
			continue
		}
		if e, ok := s.spark.m[v.Key]; ok && e.n == n && e.checkedAt.Equal(v.CheckedAt) {
			v.Spark = e.spark
			continue
		}
		if ctx.Err() != nil {
			failed++
			continue
		}
		checks, err := s.app.History.ListChecks(ctx, v.Key, time.Time{}, n)
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sp := buildSpark(v.DOMID(), checks)
		s.spark.m[v.Key] = sparkMemoEntry{checkedAt: v.CheckedAt, n: n, spark: sp}
		v.Spark = sp
	}
	for k := range s.spark.m {
		if !live[k] {
			delete(s.spark.m, k)
		}
	}
	if failed > 0 {
		reason := "history budget spent"
		if firstErr != nil {
			reason = firstErr.Error()
		}
		s.log.Warn("status sparklines skipped for some components", "components", failed, "reason", reason)
	}
	trend := false
	for i := range views {
		if views[i].Spark != nil {
			trend = true
			break
		}
	}
	for i := range views {
		views[i].Trend = trend
	}
	return trend
}
