package server

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

func seedGroups(t *testing.T, srvURL string, comps []core.Component) {
	t.Helper()
	for _, c := range comps {
		if resp := do(t, http.MethodPost, srvURL+"/api/components", c); resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s: got %d", c.Key, resp.StatusCode)
		}
	}
}

var sectionID = regexp.MustCompile(`<section class="group" id="(group-[^"]*)"`)
var rowID = regexp.MustCompile(`<tr id="component-([^"]*)"`)

func TestStatusPageGroupOrder(t *testing.T) {
	srv, a := newTestServer(t)
	// The page carries an "Updated" time; pin the clock so two renders match.
	fixed := time.Date(2026, 12, 31, 7, 42, 59, 0, time.UTC)
	a.Status.SetClock(func() time.Time { return fixed })
	push := func(key, group string) core.Component {
		return core.Component{Key: key, Provider: "push", Group: group, Config: pushCfg}
	}
	seedGroups(t, srv.URL, []core.Component{
		push("pay-b", "Payments"), push("pay-a", "Payments"),
		push("gw", "api"),
		push("plat", "Platform"),
		push("loose", ""),
		push("blank", "   "),
	})

	first := readAll(t, do(t, http.MethodGet, srv.URL+"/status", nil))
	second := readAll(t, do(t, http.MethodGet, srv.URL+"/status", nil))
	if first != second {
		t.Error("two requests rendered different output")
	}

	var ids []string
	for _, m := range sectionID.FindAllStringSubmatch(first, -1) {
		ids = append(ids, m[1])
	}
	want := []string{"group-api", "group-payments", "group-platform", "group--none"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("section order = %v, want %v", ids, want)
	}

	parts := strings.Split(first, `<section class="group"`)[1:]
	wantRows := [][]string{{"gw"}, {"pay-a", "pay-b"}, {"plat"}, {"blank", "loose"}}
	for i, part := range parts {
		var keys []string
		for _, m := range rowID.FindAllStringSubmatch(part, -1) {
			keys = append(keys, m[1])
		}
		if strings.Join(keys, ",") != strings.Join(wantRows[i], ",") {
			t.Errorf("section %s rows = %v, want %v", ids[i], keys, wantRows[i])
		}
	}
}

func TestGroupWorstState(t *testing.T) {
	v := func(key string, st core.HealthState, stale bool) componentView {
		return componentView{Key: key, State: st, Stale: stale, Group: "g"}
	}
	cases := []struct {
		name   string
		rows   []componentView
		worst  core.HealthState
		counts string
	}{
		{"all unknown", []componentView{v("a", core.StateUnknown, false), v("b", core.StateUnknown, false)}, core.StateUnknown, ""},
		{"unknown never masks operational", []componentView{v("a", core.StateUnknown, false), v("b", core.StateOperational, false)}, core.StateOperational, "1 operational, 1 unknown"},
		{"mixed", []componentView{v("a", core.StateOperational, false), v("b", core.StateDegraded, false), v("c", core.StateOperational, false)}, core.StateDegraded, "1 degraded, 2 operational"},
		{"down wins", []componentView{v("a", core.StateDegraded, false), v("b", core.StateDown, false), v("c", core.StateUnknown, false)}, core.StateDown, "1 down, 1 degraded, 1 unknown"},
		{"stale push counts as its stale state", []componentView{v("a", core.StateOperational, false), v("b", core.StateDown, true)}, core.StateDown, "1 down, 1 operational"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gs := groupComponents(c.rows)
			if len(gs) != 1 {
				t.Fatalf("groups = %d", len(gs))
			}
			if gs[0].Worst != c.worst || gs[0].Counts != c.counts {
				t.Errorf("worst=%v counts=%q, want %v %q", gs[0].Worst, gs[0].Counts, c.worst, c.counts)
			}
		})
	}
}

func TestGroupSlugsAndOrderTieBreak(t *testing.T) {
	gs := groupComponents([]componentView{
		{Key: "1", Group: "Team A"}, {Key: "2", Group: "team-a"}, {Key: "3", Group: "!!!"},
		{Key: "4", Group: "api"}, {Key: "5", Group: "API"},
	})
	var got []string
	for _, g := range gs {
		got = append(got, g.Name+"="+g.Slug)
	}
	want := "!!!=x,API=api,api=api-2,Team A=team-a,team-a=team-a-2"
	if strings.Join(got, ",") != want {
		t.Errorf("got %v, want %s", got, want)
	}
}

func TestStatusNoGroupsHasNoHeader(t *testing.T) {
	srv, _ := newTestServer(t)
	seedGroups(t, srv.URL, []core.Component{{Key: "a", Provider: "push", Config: pushCfg}, {Key: "b", Provider: "push", Config: pushCfg, Group: " "}})
	body := readAll(t, do(t, http.MethodGet, srv.URL+"/status", nil))
	if strings.Count(body, `<section class="group"`) != 1 {
		t.Errorf("want exactly one section:\n%s", body)
	}
	if strings.Contains(body, "group-head") || strings.Contains(body, "Ungrouped") {
		t.Error("ungrouped-only page rendered a header")
	}
	if !strings.Contains(body, `aria-label="Components"`) {
		t.Error("headless section missing aria-label")
	}
}

func TestStatusEmpty(t *testing.T) {
	srv, _ := newTestServer(t)
	body := readAll(t, do(t, http.MethodGet, srv.URL+"/status", nil))
	if !strings.Contains(body, "No components yet.") || strings.Contains(body, `<section class="group"`) {
		t.Errorf("bad empty state:\n%s", body)
	}
}

func TestCheckNowReturnsSection(t *testing.T) {
	srv, _ := newTestServer(t)
	seedGroups(t, srv.URL, []core.Component{
		{Key: "web", Provider: "http", Group: "Edge", Config: map[string]string{"url": srv.URL + "/healthz"}},
		{Key: "cdn", Provider: "push", Config: pushCfg, Group: "Edge"},
		{Key: "other", Provider: "push", Config: pushCfg, Group: "Zed"},
	})
	body := readAll(t, do(t, http.MethodPost, srv.URL+"/status/web/check", nil))
	for _, want := range []string{`<section class="group" id="group-edge"`, `id="component-web"`, `id="component-cdn"`, `id="check-web"`, `hx-target="closest section.group"`, `hx-sync="closest #component-groups:queue last"`, `hx-preserve="true"`, `<span class="sr-only"> web</span>`, "group-summary"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "hx-disabled-elt") {
		t.Error("Check now must not disable the button: it would drop keyboard focus")
	}
	if !regexp.MustCompile(`<time datetime="\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ" title="[^"]+">\d{4}-\d\d-\d\d \d\d:\d\d:\d\d UTC</time>`).MatchString(body) {
		t.Errorf("Last checked is not a short <time> element in:\n%s", body)
	}
	if strings.Contains(body, "component-other") {
		t.Error("section contains another group's row")
	}
	if strings.Contains(body, "check-cdn") {
		t.Error("push component has Check now")
	}
	if resp := do(t, http.MethodPost, srv.URL+"/status/nope/check", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown key: got %d", resp.StatusCode)
	}
}

func TestStatusPageNoJS(t *testing.T) {
	srv, _ := newTestServer(t)
	seedGroups(t, srv.URL, []core.Component{
		{Key: "a", Provider: "push", Config: pushCfg, Group: "One"}, {Key: "b", Provider: "push", Config: pushCfg, Group: "Two"},
	})
	body := readAll(t, do(t, http.MethodGet, srv.URL+"/status", nil))
	for _, want := range []string{`<h3 id="group-one-h">One</h3>`, `<h3 id="group-two-h">Two</h3>`, `id="component-a"`, `id="component-b"`, "1 component<"} {
		if !strings.Contains(body, want) {
			t.Errorf("server-rendered page missing %q", want)
		}
	}
	// The only script is the htmx shell asset; section content must not depend
	// on any script or inline handler.
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick") {
		t.Error("page relies on inline script")
	}
}

var pushCfg = map[string]string{"stale_after": "1h"}
