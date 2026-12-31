package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/flags"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store/sqlite"
)

// sparkEnv serves the dashboard over a real SQLite store with check history, a
// counting history wrapper and a fake clock.
type sparkEnv struct {
	*refreshEnv
	hist *countingHistory
	raw  *sqlite.Store
	log  *bytes.Buffer
	s    *Server
}

// newSparkEnv builds the environment. points is CONSOLE_STATUS_SPARKLINE_POINTS;
// noHistory leaves app.History nil, as a plugin store does.
func newSparkEnv(t *testing.T, points int, noHistory bool) *sparkEnv {
	t.Helper()
	raw, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "spark.db"))
	if err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: raw}
	hist := &countingHistory{CheckHistory: raw}
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Second)}
	st := status.New(cs, cs, &status.HTTPProvider{})
	st.SetClock(clock.Now)
	a := &app.App{
		Store: cs, Flags: flags.New(cs), Status: st,
		Config: config.Config{StatusRefresh: 30 * time.Second, StatusSparklinePoints: points},
	}
	if !noHistory {
		a.History = hist
	}
	logbuf := &bytes.Buffer{}
	sv := New(a).WithLogger(NewLogger(logbuf, "text"))
	srv := httptest.NewServer(sv.Handler())
	t.Cleanup(func() { srv.Close(); _ = a.Close() })
	return &sparkEnv{refreshEnv: &refreshEnv{srv: srv, app: a, store: cs, clock: clock}, hist: hist, raw: raw, log: logbuf, s: sv}
}

// record stores n checks for key, step apart, ending at the fake clock's now.
// val(i) returns the value of check i (oldest first), or ok=false for none.
func (e *sparkEnv) record(t *testing.T, key string, n int, step time.Duration, val func(i int) (float64, bool), state func(i int) core.HealthState) {
	t.Helper()
	now := e.clock.Now()
	for i := 0; i < n; i++ {
		c := core.Check{Component: key, State: core.StateOperational, CheckedAt: now.Add(-time.Duration(n-1-i) * step)}
		if state != nil {
			c.State = state(i)
		}
		if val != nil {
			if v, ok := val(i); ok {
				c.Values, c.Unit = map[string]float64{"p95_ms": v}, "ms"
			}
		}
		if err := e.store.RecordCheck(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
}

func wave(i int) (float64, bool) { return 40 + float64(i%9), true }

// seedMixed gives one component with long history and state changes, one with a
// single check, one with no checks, and one with checks but no values.
func (e *sparkEnv) seedMixed(t *testing.T) {
	t.Helper()
	e.seed(t,
		e.pushComp("long", "Core"), e.pushComp("short", "Core"), e.pushComp("none", "Core"), e.pushComp("plain", "Edge"))
	e.record(t, "long", 40, 30*time.Second, wave, func(i int) core.HealthState {
		switch {
		case i >= 10 && i < 14:
			return core.StateDown
		case i == 20:
			return core.StateDegraded
		}
		return core.StateOperational
	})
	e.record(t, "short", 1, 30*time.Second, wave, nil)
	e.record(t, "plain", 10, 30*time.Second, nil, nil)
}

func TestStatusSparkline(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	e.seedMixed(t)
	resp, body := e.get(t, "/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for _, want := range []string{
		`<th title="Primary numeric value over the recent checks">Trend</th>`,
		`<section class="group has-trend" id="group-core"`,
		`<section class="group has-trend" id="group-edge"`,
		`<p class="refresh-note has-trend">`,
		`<svg class="spark-svg" viewBox="0 0 112 28" width="112" height="28" role="img" focusable="false" aria-labelledby="sp-long-t sp-long-d">`,
		`<title id="sp-long-t">p95_ms, last 40 checks</title>`,
		`<desc id="sp-long-d">Last 40 checks over 19 minutes. Range 40 ms to 48 ms, latest value 43 ms. Down 1 period, longest 2 minutes. Degraded 1 period, longest less than a minute.</desc>`,
		`<polyline class="spark-line" points="`,
		`<span class="spark-val" aria-hidden="true">`,
		`<circle class="spark-now"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q\n%s", want, regexp.MustCompile(`<desc[^>]*>[^<]*`).FindString(body))
		}
	}
	// Every aria-labelledby id exists exactly once.
	for _, m := range regexp.MustCompile(`aria-labelledby="(sp-[^" ]+) (sp-[^" ]+)"`).FindAllStringSubmatch(body, -1) {
		for _, id := range m[1:] {
			if n := strings.Count(body, `id="`+id+`"`); n != 1 {
				t.Errorf("id %s appears %d times", id, n)
			}
		}
	}
	if strings.Contains(body, "style=") || regexp.MustCompile(`<script[^>]*>[^<]`).MatchString(body) || regexp.MustCompile(`\son[a-z]+=`).MatchString(body) {
		t.Error("inline style, script or event handler in the page")
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'" {
		t.Errorf("CSP changed: %q", got)
	}
	// Rows with no chart keep an empty cell, so the columns stay aligned.
	rows := rowsOf(body)
	for _, key := range []string{"short", "none", "plain"} {
		if !strings.Contains(rows[key], `<td class="trend"></td>`) {
			t.Errorf("%s: want an empty trend cell:\n%s", key, rows[key])
		}
		if strings.Contains(rows[key], "<svg") || strings.Contains(rows[key], "refresh-error") {
			t.Errorf("%s: chart or error where there is no history", key)
		}
	}
	if n := strings.Count(body, "<svg"); n != 1 {
		t.Errorf("svg count = %d, want 1", n)
	}
	// 4 cells per row before Last checked: every row has the same cell count.
	for key, row := range rows {
		if n := strings.Count(row, "<td"); n != 6 {
			t.Errorf("%s: %d cells, want 6", key, n)
		}
	}
}

func TestStatusSparklineNoHistory(t *testing.T) {
	plain := newSparkEnv(t, 0, false) // feature off
	noHist := newSparkEnv(t, 60, true)
	for _, e := range []*sparkEnv{plain, noHist} {
		e.seedMixed(t)
	}
	_, a := plain.get(t, "/status/fragment", nil)
	_, b := noHist.get(t, "/status/fragment", nil)
	for name, body := range map[string]string{"off": a, "no history": b} {
		for _, bad := range []string{"Trend", "<svg", "has-trend", `class="trend"`} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: output has %q", name, bad)
			}
		}
	}
	norm := regexp.MustCompile(`<time datetime="[^"]*"( title="[^"]*")?>[^<]*</time>`)
	if norm.ReplaceAllString(a, "") != norm.ReplaceAllString(b, "") {
		t.Error("no-history output differs from the feature-off output")
	}
	if n := plain.hist.calls.Load() + noHist.hist.calls.Load(); n != 0 {
		t.Errorf("ListChecks calls = %d, want 0", n)
	}
}

func TestStatusSparklineMissing(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	e.seed(t, e.pushComp("short", ""), e.pushComp("none", ""), e.pushComp("plain", ""))
	e.record(t, "short", 1, 30*time.Second, wave, nil)
	e.record(t, "plain", 10, 30*time.Second, nil, nil)
	_, body := e.get(t, "/status", nil)
	for _, bad := range []string{"Trend", "<svg", "has-trend", `class="trend"`, `id="refresh-error"`} {
		if strings.Contains(body, bad) {
			t.Errorf("a page with no chart has %q", bad)
		}
	}
}

func TestSparklineInFragment(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	e.seedMixed(t)
	_, frag := e.get(t, "/status/fragment", nil)
	for _, want := range []string{`<svg class="spark-svg"`, `<p class="refresh-note has-trend">`, `<th title=`, `class="group has-trend"`} {
		if !strings.Contains(frag, want) {
			t.Errorf("fragment missing %q", want)
		}
	}
	lab := regexp.MustCompile(`<span class="spark-val" aria-hidden="true">([^<]*)</span>`)
	before := lab.FindStringSubmatch(frag)[1]

	e.clock.Add(time.Second)
	if err := e.raw.RecordCheck(context.Background(), core.Check{Component: "long", State: core.StateOperational, CheckedAt: e.clock.Now(),
		Values: map[string]float64{"p95_ms": 90}, Unit: "ms"}); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(6 * time.Second) // past the fragment TTL
	_, after := e.get(t, "/status/fragment", nil)
	if got := lab.FindStringSubmatch(after)[1]; got != "90 ms" || got == before {
		t.Errorf("label after a new check = %q (before %q)", got, before)
	}
}

func TestCheckNowSectionKeepsTrend(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	// The Check now target probes this server's own /healthz.
	e.seed(t, e.httpComp("web", "Edge"), e.pushComp("long", "Core"))
	e.record(t, "long", 30, 30*time.Second, wave, nil)
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/status/web/check", nil)
	req.Header.Set("HX-Request", "true")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	body := string(b)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	// The Edge section has no chart itself, but another section does, so the
	// column must exist here too.
	for _, want := range []string{`class="group has-trend"`, `<th title="Primary numeric value over the recent checks">Trend</th>`, `<td class="trend"></td>`} {
		if !strings.Contains(body, want) {
			t.Errorf("Check now section missing %q:\n%s", want, body)
		}
	}
}

func TestSparklineNotColorOnly(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	e.seed(t, e.pushComp("long", ""))
	e.record(t, "long", 40, 30*time.Second, wave, func(i int) core.HealthState {
		switch {
		case i >= 5 && i < 9:
			return core.StateDown
		case i == 15:
			return core.StateDegraded
		case i == 25:
			return core.StateUnknown
		}
		return core.StateOperational
	})
	_, body := e.get(t, "/status", nil)
	for cls, tag := range map[string]string{"spark-down": "rect", "spark-degraded": "path", "spark-unknown": "circle"} {
		re := regexp.MustCompile(`<(\w+) class="` + cls + `"`)
		ms := re.FindAllStringSubmatch(body, -1)
		if len(ms) == 0 {
			t.Errorf("no %s marker", cls)
		}
		for _, m := range ms {
			if m[1] != tag {
				t.Errorf("%s is a <%s>, want <%s>", cls, m[1], tag)
			}
		}
	}
	for _, want := range []string{"Down 1 period", "Degraded 1 period", "Unknown 1 period"} {
		if !strings.Contains(body, want) {
			t.Errorf("desc lacks %q", want)
		}
	}
}

// TestSparklineNoThirdParty extends TestNoThirdPartyOrigin to the chart markup.
func TestSparklineNoThirdParty(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	e.seedMixed(t)
	for _, path := range []string{"/status", "/status/fragment"} {
		_, body := e.get(t, path, nil)
		if !strings.Contains(body, "<svg") {
			t.Fatalf("%s has no chart", path)
		}
		for _, m := range regexp.MustCompile(`(?:href|src|xlink:href)="([^"]*)"`).FindAllStringSubmatch(body, -1) {
			v := m[1]
			if strings.HasPrefix(v, "https://github.com/moosequest/console") {
				continue
			}
			if strings.Contains(v, "://") || strings.HasPrefix(v, "//") {
				t.Errorf("%s points at another origin: %q", path, m[0])
			}
		}
		if strings.Contains(body, "<image") || strings.Contains(body, "<use") || strings.Contains(body, "<foreignObject") {
			t.Errorf("%s: chart pulls in an external or embedded element", path)
		}
	}
}

// TestSparklineDeterministic keeps #174 possible: the chart markup is byte
// identical for unchanged data across rebuilds.
func TestSparklineDeterministic(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	e.seedMixed(t)
	svg := regexp.MustCompile(`(?s)<svg.*?</svg>.*?</span></span>`)
	_, a := e.get(t, "/status", nil)
	e.clock.Add(7 * time.Second)
	_, b := e.get(t, "/status", nil)
	if x, y := svg.FindString(a), svg.FindString(b); x == "" || x != y {
		t.Errorf("chart changed between two builds of unchanged data:\n%s\n%s", x, y)
	}
}
