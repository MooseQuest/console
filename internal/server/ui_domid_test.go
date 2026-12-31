package server

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/core"
)

// htmx 2.0.11 looks a preserved element up with the selector "#"+id, so an id
// holding "." or ":" breaks the swap in Chromium (issue #175). These tests pin
// the id the templates produce for every key shape, in the page and the
// fragment.

var (
	idAttrRE   = regexp.MustCompile(`\sid="([^"]*)"`)
	safeIDRE   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
	checkBtnRE = regexp.MustCompile(`<button[^>]*\sid="(check-[^"]*)"[^>]*\shx-post="/status/([^"]*)/check"`)
)

func TestDOMIDEncoding(t *testing.T) {
	cases := map[string]string{
		"web":             "web",
		"a-b":             "a-b",
		"a.b":             "a_2Eb",
		"a_b":             "a_5Fb",
		"svc:one":         "svc_3Aone",
		"example.service": "example_2Eservice",
		"A.B":             "A_2EB",
		"é":               "_C3_A9",
	}
	for key, want := range cases {
		if got := (componentView{Key: key}).DOMID(); got != want {
			t.Errorf("DOMID(%q) = %q, want %q", key, got, want)
		}
	}
	// Injective over the awkward set: no two keys share an id.
	seen := map[string]string{}
	for _, k := range []string{"a.b", "a-b", "a_b", "a:b", "a b", "a_2Eb", "a__b", "a.", ".a", "a%2Eb", "a/b"} {
		id := (componentView{Key: k}).DOMID()
		if prev, dup := seen[id]; dup {
			t.Errorf("keys %q and %q share id %q", prev, k, id)
		}
		seen[id] = k
		if !safeIDRE.MatchString("check-" + id) {
			t.Errorf("DOMID(%q) = %q is not a plain identifier", k, id)
		}
	}
}

func TestStatusIDsSafeUniqueAndConsistent(t *testing.T) {
	keys := []string{"example.service", "a.b", "a-b", "a_b", "svc:one", "plain", "a_2Eb"}
	e := newRefreshEnv(t, 5e9)
	for _, k := range keys {
		e.seed(t, e.httpComp(k, "G"))
	}
	e.seed(t, e.pushComp("push.one", "G"))

	for _, path := range []string{"/status", "/status/fragment"} {
		_, body := e.get(t, path, nil)
		seen := map[string]bool{}
		for _, m := range idAttrRE.FindAllStringSubmatch(body, -1) {
			id := m[1]
			if !safeIDRE.MatchString(id) {
				t.Errorf("%s: id %q is not a plain identifier", path, id)
			}
			if seen[id] {
				t.Errorf("%s: duplicate id %q", path, id)
			}
			seen[id] = true
		}
		btns := checkBtnRE.FindAllStringSubmatch(body, -1)
		if len(btns) != len(keys) {
			t.Fatalf("%s: %d Check now buttons, want %d", path, len(btns), len(keys))
		}
		for _, m := range btns {
			id, rawKey := m[1], m[2]
			key, err := url.PathUnescape(rawKey)
			if err != nil {
				t.Fatalf("%s: bad post path %q", path, rawKey)
			}
			enc := (componentView{Key: key}).DOMID()
			if id != "check-"+enc {
				t.Errorf("%s: button for %q has id %q, want check-%s", path, key, id, enc)
			}
			if !seen["component-"+enc] {
				t.Errorf("%s: no row id component-%s for %q", path, enc, key)
			}
			// The button's accessible name still carries the real key.
			if !strings.Contains(body, `<span class="sr-only"> `+key+`</span>`) {
				t.Errorf("%s: sr-only label for %q missing", path, key)
			}
		}
		// Our own markup selects by static ids only; none embeds a key.
		if strings.Contains(body, `hx-target="#`) {
			t.Errorf("%s: unexpected id-based hx-target", path)
		}
	}
}

// TestFlagToggleTargetHasNoKeySelector covers the same class of bug on the
// Flags page: hx-target="#flag-a.b" reads ".b" as a class and misses the row,
// so the toggle targets its own row with "closest tr" instead.
func TestFlagToggleTargetHasNoKeySelector(t *testing.T) {
	e := newRefreshEnv(t, 5e9)
	for _, k := range []string{"checkout.new-flow", "svc:one", "plain"} {
		if err := e.app.Flags.Create(context.Background(), core.Flag{Key: k, Scope: "global", Rollout: 100}); err != nil {
			t.Fatalf("create flag %q: %v", k, err)
		}
	}
	_, body := e.get(t, "/flags", nil)
	if strings.Contains(body, `hx-target="#flag-`) {
		t.Fatal("a flag toggle still targets a selector built from the key")
	}
	if n := strings.Count(body, `hx-target="closest tr"`); n != 3 {
		t.Fatalf("%d toggles target closest tr, want 3", n)
	}
}
