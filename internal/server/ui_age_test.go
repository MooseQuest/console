package server

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

func TestFormatAge(t *testing.T) {
	min, h, d := time.Minute, time.Hour, 24*time.Hour
	tests := []struct {
		name               string
		age                time.Duration
		short, spoken, iso string
	}{
		{"negative skew", -5 * time.Second, "<1m", "less than a minute", "PT0M"},
		{"zero", 0, "<1m", "less than a minute", "PT0M"},
		{"30s", 30 * time.Second, "<1m", "less than a minute", "PT0M"},
		{"59s", 59 * time.Second, "<1m", "less than a minute", "PT0M"},
		{"60s", 60 * time.Second, "1m", "1 minute", "PT1M"},
		{"4m20s floors", 4*min + 20*time.Second, "4m", "4 minutes", "PT4M"},
		{"59m59s floors", 59*min + 59*time.Second, "59m", "59 minutes", "PT59M"},
		{"1h", h, "1h", "1 hour", "PT1H"},
		{"1h5m", h + 5*min, "1h 5m", "1 hour 5 minutes", "PT1H5M"},
		{"3h", 3 * h, "3h", "3 hours", "PT3H"},
		{"23h59m", 23*h + 59*min, "23h 59m", "23 hours 59 minutes", "PT23H59M"},
		{"24h", 24 * h, "1d", "1 day", "P1D"},
		{"2d3h2m", 2*d + 3*h + 2*min, "2d 3h", "2 days 3 hours", "P2DT3H2M"},
		{"5d", 5 * d, "5d", "5 days", "P5D"},
		{"120d", 120 * d, "120d", "120 days", "P120D"},
		{"1d1h", d + h, "1d 1h", "1 day 1 hour", "P1DT1H"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			short, spoken, iso := formatAge(tc.age)
			if short != tc.short || spoken != tc.spoken || iso != tc.iso {
				t.Errorf("formatAge(%v) = %q, %q, %q; want %q, %q, %q", tc.age, short, spoken, iso, tc.short, tc.spoken, tc.iso)
			}
		})
	}
}

// ageEnv seeds one component per state with a 1m stale_after and pins the fake
// clock 6m20s after the never-pushed component was created.
func ageEnv(t *testing.T) *refreshEnv {
	t.Helper()
	e := newRefreshEnv(t, 30*time.Second)
	cfg := map[string]string{"stale_after": "1m"}
	e.seed(t,
		core.Component{Key: "late", Provider: "push", Config: cfg},
		core.Component{Key: "never", Provider: "push", Config: cfg},
		core.Component{Key: "fresh", Provider: "push", Config: cfg},
		core.Component{Key: "edge", Provider: "push", Config: cfg},
		e.httpComp("web", ""),
	)
	ctx := context.Background()
	never, err := e.app.Status.GetComponent(ctx, "never")
	if err != nil {
		t.Fatal(err)
	}
	now := never.CreatedAt.UTC().Add(6*time.Minute + 20*time.Second)
	e.clock.mu.Lock()
	e.clock.t = now
	e.clock.mu.Unlock()
	rec := func(key string, ago time.Duration) {
		c := core.Check{Component: key, State: core.StateOperational, CheckedAt: now.Add(-ago)}
		if err := e.store.RecordCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	rec("late", 4*time.Minute+20*time.Second)
	rec("fresh", 30*time.Second)
	rec("edge", time.Minute) // exactly stale_after: not stale (strictly greater)
	return e
}

var rowRE = regexp.MustCompile(`(?s)<tr id="component-([^"]+)">.*?</tr>`)

func rowsOf(body string) map[string]string {
	out := map[string]string{}
	for _, m := range rowRE.FindAllStringSubmatch(body, -1) {
		out[m[1]] = m[0]
	}
	return out
}

func assertBadges(t *testing.T, body string, minutes string, spoken string) {
	t.Helper()
	rows := rowsOf(body)
	late := rows["late"]
	for _, want := range []string{
		`<span class="age-badge" title="Last result `,
		`<span aria-hidden="true">stale · <time datetime="PT` + minutes + `M">` + minutes + `m</time> ago</span>`,
		`<span class="sr-only">last result ` + spoken + ` ago</span>`,
		`stale (down)`,
	} {
		if !strings.Contains(late, want) {
			t.Errorf("late row missing %q:\n%s", want, late)
		}
	}
	never := rows["never"]
	for _, want := range []string{
		`<span class="age-badge" title="Added `,
		`stale · <time datetime="PT6M">6m</time> since added</span>`,
		`<span class="sr-only">no result since added, 6 minutes ago</span>`,
		`<span class="muted">never</span>`,
	} {
		if !strings.Contains(never, want) {
			t.Errorf("never row missing %q:\n%s", want, never)
		}
	}
	for _, key := range []string{"fresh", "edge", "web"} {
		r, ok := rows[key]
		if !ok {
			t.Fatalf("no row %s", key)
		}
		if strings.Contains(r, "age-badge") {
			t.Errorf("%s row must have no badge:\n%s", key, r)
		}
	}
	if n := strings.Count(body, `class="age-badge"`); n != 2 {
		t.Errorf("badges = %d, want 2", n)
	}
}

func TestStatusStaleBadge(t *testing.T) {
	e := ageEnv(t)
	resp, body := e.get(t, "/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	assertBadges(t, body, "4", "4 minutes")
}

func TestStaleBadgeInFragment(t *testing.T) {
	e := ageEnv(t)
	_, body := e.get(t, "/status/fragment", nil)
	assertBadges(t, body, "4", "4 minutes")

	// Past the cache TTL but inside the same minute bucket: the badges are
	// byte-identical, so an unchanged-data comparison stays possible.
	e.clock.Add(6 * time.Second)
	_, same := e.get(t, "/status/fragment", nil)
	if same == body {
		t.Fatal("fragment was not rebuilt past the TTL")
	}
	if a, b := rowsOf(body)["late"], rowsOf(same)["late"]; a != b {
		t.Errorf("badge row changed inside one minute bucket:\n%s\n%s", a, b)
	}

	// Past a minute boundary the badge moves on.
	e.clock.Add(50 * time.Second)
	_, later := e.get(t, "/status/fragment", nil)
	if !strings.Contains(rowsOf(later)["late"], `<time datetime="PT5M">5m</time> ago`) {
		t.Errorf("badge did not advance:\n%s", rowsOf(later)["late"])
	}
	if !strings.Contains(rowsOf(later)["never"], `<time datetime="PT7M">7m</time> since added`) {
		t.Errorf("since-added badge did not advance:\n%s", rowsOf(later)["never"])
	}
}

func TestStaleBadgeClearsOnNewResult(t *testing.T) {
	e := ageEnv(t)
	_, before := e.get(t, "/status/fragment", nil)
	if !strings.Contains(rowsOf(before)["late"], "age-badge") {
		t.Fatal("precondition: late is stale")
	}
	c := core.Check{Component: "late", State: core.StateOperational, CheckedAt: e.clock.Now().Add(-time.Second)}
	if err := e.store.RecordCheck(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(6 * time.Second) // past the cache TTL
	_, after := e.get(t, "/status/fragment", nil)
	if strings.Contains(rowsOf(after)["late"], "age-badge") {
		t.Errorf("badge must clear after a fresh result:\n%s", rowsOf(after)["late"])
	}
}

func TestStaleBadgeNotColorOnly(t *testing.T) {
	e := ageEnv(t)
	_, body := e.get(t, "/status", nil)
	for key, row := range rowsOf(body) {
		if !strings.Contains(row, "age-badge") {
			continue
		}
		if !strings.Contains(row, "stale (") {
			t.Errorf("%s: badge without the stale (<state>) text label", key)
		}
		for _, cls := range []string{"down", "degraded", "operational"} {
			if regexp.MustCompile(`class="age-badge[^"]*\b` + cls + `\b`).MatchString(row) {
				t.Errorf("%s: .age-badge carries state class %q", key, cls)
			}
		}
	}
}

func TestStaleBadgeNoReferenceTime(t *testing.T) {
	v := viewOf(core.Component{Key: "x", Provider: "push"}, core.Check{Stale: true}, false, time.Now())
	if v.AgeShort != "" {
		t.Errorf("zero reference must render no badge, got %q", v.AgeShort)
	}
}
