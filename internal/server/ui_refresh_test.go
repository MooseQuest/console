package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/flags"
	"github.com/moosequest/console/internal/obs"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store"
	"github.com/moosequest/console/internal/store/sqlite"
)

// countingStore counts component listings (one per fragment build) and can be
// told to fail them.
type countingStore struct {
	store.Store
	lists atomic.Int64
	fail  atomic.Bool
}

func (c *countingStore) ListComponents(ctx context.Context) ([]core.Component, error) {
	c.lists.Add(1)
	if c.fail.Load() {
		return nil, errors.New("store down: secret-dsn-detail")
	}
	return c.Store.ListComponents(ctx)
}

// fakeClock is the one clock behind staleness, the cache TTL and the stamp.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type refreshEnv struct {
	srv   *httptest.Server
	app   *app.App
	store *countingStore
	clock *fakeClock
}

// newRefreshEnv serves the dashboard over a counting store and a fake clock
// with the given Status refresh interval (0 = auto-refresh off).
func newRefreshEnv(t *testing.T, interval time.Duration) *refreshEnv {
	t.Helper()
	raw, err := sqlite.Open(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: raw}
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Second)}
	st := status.New(cs, cs, &status.HTTPProvider{})
	st.SetClock(clock.Now)
	a := &app.App{
		Store: cs, Flags: flags.New(cs), Status: st,
		Config: config.Config{StatusRefresh: interval},
	}
	srv := httptest.NewServer(New(a).WithLogger(NewLogger(&bytes.Buffer{}, "text")).Handler())
	t.Cleanup(func() { srv.Close(); _ = a.Close() })
	return &refreshEnv{srv: srv, app: a, store: cs, clock: clock}
}

func (e *refreshEnv) get(t *testing.T, path string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func (e *refreshEnv) send(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	resp := do(t, method, e.srv.URL+path, body)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func (e *refreshEnv) seed(t *testing.T, comps ...core.Component) {
	t.Helper()
	for _, c := range comps {
		if r := e.send(t, http.MethodPost, "/api/components", c); r.StatusCode != http.StatusCreated {
			t.Fatalf("create %s: %d", c.Key, r.StatusCode)
		}
	}
}

func (e *refreshEnv) pushComp(key, group string) core.Component {
	return core.Component{Key: key, Provider: "push", Group: group, Config: pushCfg}
}

func (e *refreshEnv) httpComp(key, group string) core.Component {
	return core.Component{Key: key, Provider: "http", Group: group, Config: map[string]string{"url": e.srv.URL + "/healthz"}}
}

var stampRE = regexp.MustCompile(`<p class="refresh-note">Updated <time datetime="[^"]+">([^<]+)</time>`)

func stampOf(t *testing.T, body string) string {
	t.Helper()
	m := stampRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no Updated note in:\n%s", body)
	}
	return m[1]
}

func TestFragmentRendersSectionsOnly(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	e.seed(t, e.httpComp("web", "Edge"), e.pushComp("cdn", "Edge"), e.httpComp("db", "Data"))

	resp, body := e.get(t, "/status/fragment", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if strings.Contains(body, "<html") || strings.Contains(body, "<body") {
		t.Error("fragment is a whole page")
	}
	for _, want := range []string{
		`class="refresh-note"`, `<section class="group" id="group-data"`, `<section class="group" id="group-edge"`,
		`id="refresh-alert" hx-swap-oob="innerHTML"`, `role="alert"`, `lost-75`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("fragment missing %q", want)
		}
	}
	if n := strings.Count(body, `<section class="group"`); n != 2 {
		t.Errorf("sections = %d, want 2", n)
	}
	// Check now buttons carry hx-preserve; push rows have no button at all.
	if got, want := strings.Count(body, `hx-preserve="true"`), 2; got != want {
		t.Errorf("hx-preserve count = %d, want %d (one per Check now button)", got, want)
	}
	if strings.Count(body, `<button`) != 2 || strings.Contains(body, `id="check-cdn"`) {
		t.Error("push row must not have a Check now button")
	}
	if got := stampOf(t, body); got != e.clock.Now().Format(statusStampLayout) {
		t.Errorf("stamp = %q, want the engine clock", got)
	}

	// The full page includes the same markup but not the out-of-band clear:
	// that would duplicate the #refresh-alert id.
	_, page := e.get(t, "/status", nil)
	if strings.Contains(page, "hx-swap-oob") {
		t.Error("page must not carry the out-of-band clear")
	}
	if strings.Count(page, `id="refresh-alert"`) != 1 {
		t.Error("page must have exactly one #refresh-alert")
	}
}

func TestFragmentEmptyState(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	_, body := e.get(t, "/status/fragment", nil)
	if !strings.Contains(body, "No components yet.") || strings.Contains(body, `<section class="group"`) {
		t.Errorf("bad empty state:\n%s", body)
	}
	if !strings.Contains(body, `class="refresh-note"`) {
		t.Error("empty state lost the Updated note")
	}
}

func TestFragmentCache(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	e.seed(t, e.pushComp("a", "One"))
	base := e.store.lists.Load()

	_, first := e.get(t, "/status/fragment", nil)
	if got := e.store.lists.Load() - base; got != 1 {
		t.Fatalf("first request made %d store reads, want 1", got)
	}
	e.clock.Add(4 * time.Second)
	_, second := e.get(t, "/status/fragment", nil)
	if got := e.store.lists.Load() - base; got != 1 {
		t.Fatalf("request inside the TTL made %d total reads, want 1", got)
	}
	if first != second {
		t.Error("cached body differs")
	}
	e.clock.Add(time.Second) // exactly 5 s: still cached
	e.get(t, "/status/fragment", nil)
	if got := e.store.lists.Load() - base; got != 1 {
		t.Fatalf("at exactly the TTL: %d reads, want 1", got)
	}
	e.clock.Add(time.Millisecond) // 5 s + 1 ms
	_, third := e.get(t, "/status/fragment", nil)
	if got := e.store.lists.Load() - base; got != 2 {
		t.Fatalf("after the TTL: %d reads, want 2", got)
	}
	if stampOf(t, third) == stampOf(t, first) {
		t.Error("Updated time did not advance on the rebuild")
	}
	// The stamp is the engine clock, not the wall clock.
	if got := stampOf(t, third); got != e.clock.Now().Format(statusStampLayout) {
		t.Errorf("stamp %q is not the fake clock %q", got, e.clock.Now().Format(statusStampLayout))
	}

	// The page itself bypasses the cache.
	before := e.store.lists.Load()
	e.get(t, "/status", nil)
	if e.store.lists.Load() != before+1 {
		t.Error("GET /status must read the store, not the fragment cache")
	}
}

func TestFragmentCoalescesConcurrentBuilds(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	e.seed(t, e.pushComp("a", "One"))
	base := e.store.lists.Load()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.get(t, "/status/fragment", nil)
		}()
	}
	wg.Wait()
	if got := e.store.lists.Load() - base; got != 1 {
		t.Fatalf("8 concurrent first requests made %d builds, want 1", got)
	}
}

// TestFragmentInvalidatedByWrites: each in-process write is followed by
// exactly one rebuild, and the next poll shows the write.
func TestFragmentInvalidatedByWrites(t *testing.T) {
	ingestBody := map[string]any{"records": []map[string]any{{"kind": "result", "key": "p", "state": 3}}}
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, e *refreshEnv) *http.Response
		show  string // substring the rebuilt fragment must contain
	}{
		{"check now", func(t *testing.T, e *refreshEnv) *http.Response {
			return e.send(t, http.MethodPost, "/status/web/check", nil)
		}, `id="component-web"`},
		{"api check", func(t *testing.T, e *refreshEnv) *http.Response {
			return e.send(t, http.MethodPost, "/api/components/web/check", nil)
		}, `id="component-web"`},
		{"push result", func(t *testing.T, e *refreshEnv) *http.Response {
			return e.send(t, http.MethodPost, "/api/components/p/result", map[string]any{"state": 3})
		}, `<span class="state-label">down</span>`},
		{"ingest", func(t *testing.T, e *refreshEnv) *http.Response {
			return e.send(t, http.MethodPost, "/api/ingest", ingestBody)
		}, `<span class="state-label">down</span>`},
		{"component create", func(t *testing.T, e *refreshEnv) *http.Response {
			return e.send(t, http.MethodPost, "/api/components", e.pushComp("fresh", "New"))
		}, `id="component-fresh"`},
		{"component update", func(t *testing.T, e *refreshEnv) *http.Response {
			c := e.pushComp("p", "Moved")
			c.Name = "Renamed"
			return e.send(t, http.MethodPut, "/api/components/p", c)
		}, `Renamed`},
		{"component delete", func(t *testing.T, e *refreshEnv) *http.Response {
			return e.send(t, http.MethodDelete, "/api/components/p", nil)
		}, `id="component-web"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRefreshEnv(t, 30*time.Second)
			e.seed(t, e.httpComp("web", "Edge"), e.pushComp("p", "Edge"))
			_, warm := e.get(t, "/status/fragment", nil)
			e.clock.Add(time.Second) // still inside the TTL: only a write can force a rebuild
			if _, again := e.get(t, "/status/fragment", nil); again != warm {
				t.Fatal("cache did not hold before the write")
			}

			if r := tc.write(t, e); r.StatusCode >= 300 {
				t.Fatalf("write failed: %d", r.StatusCode)
			}
			before := e.store.lists.Load()
			_, rebuilt := e.get(t, "/status/fragment", nil)
			if got := e.store.lists.Load() - before; got != 1 {
				t.Fatalf("after the write: %d rebuilds, want exactly 1", got)
			}
			if stampOf(t, rebuilt) == stampOf(t, warm) {
				t.Error("the poll after a write served the old entry")
			}
			if !strings.Contains(rebuilt, tc.show) {
				t.Errorf("rebuilt fragment does not show the write (%q)", tc.show)
			}
			e.get(t, "/status/fragment", nil)
			if e.store.lists.Load()-before != 1 {
				t.Error("a second poll rebuilt again")
			}
		})
	}
}

func TestFragmentETag(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	e.seed(t, e.pushComp("a", "One"))

	resp, body := e.get(t, "/status/fragment", nil)
	etag := resp.Header.Get("ETag")
	if !regexp.MustCompile(`^"[0-9a-f]{16}"$`).MatchString(etag) {
		t.Fatalf("ETag = %q, want a strong tag of 16 hex digits", etag)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "private, no-cache" {
		t.Errorf("Cache-Control = %q", cc)
	}

	for _, inm := range []string{etag, `"nope", ` + etag, `W/` + etag, "*"} {
		r, b := e.get(t, "/status/fragment", map[string]string{"If-None-Match": inm})
		if r.StatusCode != http.StatusNotModified || b != "" {
			t.Errorf("If-None-Match %q: %d with %d body bytes, want empty 304", inm, r.StatusCode, len(b))
		}
		if r.Header.Get("ETag") != etag {
			t.Errorf("304 lost the ETag")
		}
	}
	if r, b := e.get(t, "/status/fragment", map[string]string{"If-None-Match": `"other"`}); r.StatusCode != http.StatusOK || b != body {
		t.Errorf("non-matching tag: %d", r.StatusCode)
	}

	// A changed store gives 200 and a new ETag even for a client holding the old one.
	e.seed(t, e.pushComp("b", "Two"))
	r, b := e.get(t, "/status/fragment", map[string]string{"If-None-Match": etag})
	if r.StatusCode != http.StatusOK || r.Header.Get("ETag") == etag || !strings.Contains(b, `id="component-b"`) {
		t.Errorf("changed store: status %d, etag %q (old %q)", r.StatusCode, r.Header.Get("ETag"), etag)
	}
	// A rebuild with an unchanged store still moves the clock, so the tag moves:
	// the Updated time is the liveness signal and is never skipped.
	e.clock.Add(time.Minute)
	r2, _ := e.get(t, "/status/fragment", map[string]string{"If-None-Match": r.Header.Get("ETag")})
	if r2.StatusCode != http.StatusOK {
		t.Errorf("rebuild with a moved clock answered %d, want 200", r2.StatusCode)
	}
}

func TestFragmentAuth(t *testing.T) {
	a := newMetricsApp(t, obs.NewMemory(), config.Config{Metrics: true, StatusRefresh: 30 * time.Second})
	h := New(a).WithLogger(NewLogger(&bytes.Buffer{}, "text")).WithAuthenticator(authnWithIngest()).Handler()
	req := func(tok string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/status/fragment", nil)
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		return rr
	}

	if rr := req("", map[string]string{"HX-Request": "true"}); rr.Code != http.StatusUnauthorized || rr.Header().Get("HX-Redirect") != "/login" {
		t.Errorf("htmx without credentials: %d HX-Redirect=%q", rr.Code, rr.Header().Get("HX-Redirect"))
	}
	if rr := req("", map[string]string{"Accept": "text/html"}); rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/login" {
		t.Errorf("browser navigation without credentials: %d -> %q", rr.Code, rr.Header().Get("Location"))
	}
	if rr := req("", nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("API caller without credentials: %d", rr.Code)
	}
	for _, tok := range []string{tokRead, tokWrite, tokAdmin} {
		if rr := req(tok, nil); rr.Code != http.StatusOK {
			t.Errorf("token %q: %d, want 200", tok, rr.Code)
		}
	}
	for _, tok := range []string{tokIngest, tokEval} {
		if rr := req(tok, nil); rr.Code != http.StatusForbidden {
			t.Errorf("token %q: %d, want 403", tok, rr.Code)
		}
	}
}

func TestFragmentErrors(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	e.seed(t, e.httpComp("web", "Edge"))

	e.store.fail.Store(true)
	resp, body := e.get(t, "/status/fragment", map[string]string{"HX-Request": "true"})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("store error with HX-Request: %d", resp.StatusCode)
	}
	for _, want := range []string{`id="refresh-error"`, `Dashboard refresh failed (HTTP 500).`, `The status store could not be read.`, `Retrying automatically.`, `href="/status"`} {
		if !strings.Contains(body, want) {
			t.Errorf("banner missing %q in %s", want, body)
		}
	}
	if strings.Contains(body, "secret-dsn-detail") {
		t.Error("banner leaks the store error text")
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("error Cache-Control = %q", cc)
	}

	// Without HX-Request the caller gets the plain-text error it always got.
	resp, body = e.get(t, "/status/fragment", nil)
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "refresh-error") || !strings.Contains(body, "store down") {
		t.Errorf("plain caller: %d %q", resp.StatusCode, body)
	}

	// The failure is not cached: once the store recovers the next poll is a 200.
	e.store.fail.Store(false)
	if resp, _ = e.get(t, "/status/fragment", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("after recovery: %d", resp.StatusCode)
	}

	// Check now on an unknown key.
	post := func(path string, hx bool) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, nil)
		if hx {
			req.Header.Set("HX-Request", "true")
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		return r.StatusCode, string(b)
	}
	code, b := post("/status/nope/check", true)
	if code != http.StatusNotFound || !strings.Contains(b, `id="refresh-error"`) || !strings.Contains(b, "That component no longer exists.") || strings.Contains(b, "Retrying") {
		t.Errorf("Check now unknown key with HX-Request: %d %s", code, b)
	}
	if code, b = post("/status/nope/check", false); code != http.StatusNotFound || strings.Contains(b, "refresh-error") {
		t.Errorf("Check now unknown key, plain: %d %s", code, b)
	}
	e.store.fail.Store(true)
	if code, b = post("/status/web/check", true); code != http.StatusInternalServerError || !strings.Contains(b, `id="refresh-error"`) {
		t.Errorf("Check now with a failing store: %d %s", code, b)
	}
}

func TestPageRefreshWiring(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	e.seed(t, e.httpComp("web", "Edge"))
	_, page := e.get(t, "/status", nil)
	for _, want := range []string{
		`hx-get="/status/fragment"`,
		`hx-trigger="every 30s, focus from:window"`,
		`hx-swap="innerHTML"`,
		`hx-sync="this:drop"`,
		`<div id="refresh-alert" class="refresh-alert" role="status" aria-atomic="true"></div>`,
		`hx-sync="closest #component-groups:queue last"`,
		`hx-preserve="true"`,
		`data-check-now`,
		`<script src="/static/status-live.js" defer></script>`,
		`<noscript><p class="refresh-note">JavaScript is off, so this page does not refresh itself. <a href="/status">Reload</a></p></noscript>`,
		`lost-75`,
		`role="alert"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(page, "http-equiv") {
		t.Error("page must not use a meta refresh")
	}
	if strings.Contains(page, "[document") || strings.Contains(page, "hx-on") {
		t.Error("page uses a trigger filter or hx-on, which need eval")
	}
	// The wrapper is never replaced: the preserved buttons and the poll live
	// below it, the alert region above it.
	if a, w := strings.Index(page, `id="refresh-alert"`), strings.Index(page, `id="component-groups"`); a < 0 || w < 0 || a > w {
		t.Error("#refresh-alert must precede #component-groups")
	}

	// Rounds up to whole seconds.
	e.app.Config.StatusRefresh = 5500 * time.Millisecond
	_, page = e.get(t, "/status", nil)
	if !strings.Contains(page, `hx-trigger="every 6s, focus from:window"`) {
		t.Error("interval not rounded up")
	}

	// Off: no polling attributes and no dead-man alert; the rest is the same.
	e.app.Config.StatusRefresh = 0
	_, off := e.get(t, "/status", nil)
	for _, bad := range []string{`hx-get=`, `hx-trigger=`, `hx-sync="this:drop"`, `refresh-lost`, `role="alert"`} {
		if strings.Contains(off, bad) {
			t.Errorf("refresh off: page still has %q", bad)
		}
	}
	for _, want := range []string{`id="refresh-alert"`, `<noscript>`, `hx-sync="closest #component-groups:queue last"`, `class="refresh-note"`, `id="component-groups"`} {
		if !strings.Contains(off, want) {
			t.Errorf("refresh off: page lost %q", want)
		}
	}
	_, frag := e.get(t, "/status/fragment", nil)
	if strings.Contains(frag, "refresh-lost") {
		t.Error("refresh off: fragment carries the dead-man alert")
	}
}

var (
	srcHref = regexp.MustCompile(`(?:src|href|hx-get|hx-post|action)="([^"]*)"`)
	linkTag = regexp.MustCompile(`<link [^>]*>`)
)

func TestNoThirdPartyOrigin(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	e.seed(t, e.httpComp("web", "Edge"))
	pageResp, page := e.get(t, "/status", nil)
	fragResp, frag := e.get(t, "/status/fragment", nil)

	const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'"
	for name, r := range map[string]*http.Response{"page": pageResp, "fragment": fragResp} {
		if got := r.Header.Get("Content-Security-Policy"); got != csp {
			t.Errorf("%s CSP changed: %q", name, got)
		}
	}
	for name, body := range map[string]string{"page": page, "fragment": frag} {
		for _, m := range srcHref.FindAllStringSubmatch(body, -1) {
			v := m[1]
			if strings.HasPrefix(v, "https://github.com/moosequest/console") {
				continue // sidebar source and licence anchors
			}
			if strings.Contains(v, "://") || strings.HasPrefix(v, "//") {
				t.Errorf("%s points at another origin: %q", name, m[0])
			}
		}
		for _, l := range linkTag.FindAllString(body, -1) {
			if strings.Contains(l, "://") {
				t.Errorf("%s stylesheet link leaves the origin: %s", name, l)
			}
		}
		if regexp.MustCompile(`<script[^>]*>[^<]`).MatchString(body) || strings.Contains(body, "style=") {
			t.Errorf("%s has inline script or style", name)
		}
	}
}

var metaCfg = regexp.MustCompile(`<meta name="htmx-config" content='([^']*)'>`)

func TestHTMXConfigResponseHandling(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	_, page := e.get(t, "/status", nil)
	m := metaCfg.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no htmx-config meta")
	}
	var cfg struct {
		AllowEval        bool `json:"allowEval"`
		ResponseHandling []struct {
			Code         string `json:"code"`
			Swap         bool   `json:"swap"`
			Error        bool   `json:"error"`
			Target       string `json:"target"`
			Select       string `json:"select"`
			SwapOverride string `json:"swapOverride"`
		} `json:"responseHandling"`
	}
	if err := json.Unmarshal([]byte(m[1]), &cfg); err != nil {
		t.Fatalf("meta is not JSON: %v", err)
	}
	if cfg.AllowEval {
		t.Error("allowEval must stay false")
	}
	if len(cfg.ResponseHandling) != 3 {
		t.Fatalf("rules = %+v", cfg.ResponseHandling)
	}
	if r := cfg.ResponseHandling[0]; r.Code != "204" || r.Swap {
		t.Errorf("204 rule = %+v", r)
	}
	if r := cfg.ResponseHandling[1]; r.Code != "[23].." || !r.Swap {
		t.Errorf("2xx/3xx rule = %+v", r)
	}
	r := cfg.ResponseHandling[2]
	if r.Code != "[45].." || !r.Swap || !r.Error || r.Target != "#refresh-alert" || r.Select != "#refresh-error" || r.SwapOverride != "innerHTML" {
		t.Errorf("error rule = %+v", r)
	}
}

func TestLostDelayClass(t *testing.T) {
	for _, tc := range []struct {
		in   time.Duration
		want string
	}{
		{5 * time.Second, "lost-15"},
		{10 * time.Second, "lost-30"},
		{15 * time.Second, "lost-45"},
		{30 * time.Second, "lost-75"},
		{time.Minute, "lost-150"},
		{2 * time.Minute, "lost-300"},
		{5 * time.Minute, "lost-750"},
		{10 * time.Minute, "lost-1500"},
		{30 * time.Minute, "lost-4500"},
		{time.Hour, "lost-9000"},
	} {
		if got := lostDelayClass(tc.in); got != tc.want {
			t.Errorf("lostDelayClass(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// TestLostClassesHaveCSS keeps the ladder and the stylesheet in step.
func TestLostClassesHaveCSS(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	_, css := e.get(t, "/static/console.css", nil)
	for _, n := range lostLadder {
		want := ".lost-" + strconv.Itoa(n) + " { animation-delay: " + strconv.Itoa(n) + "s; }"
		if !strings.Contains(css, want) {
			t.Errorf("console.css lacks %q", want)
		}
	}
}

// The focus and single-flight helper is a same-origin static file, so the CSP
// (script-src 'self') stays as it is, and it is served like htmx.
func TestStatusLiveScriptServed(t *testing.T) {
	e := newRefreshEnv(t, 30*time.Second)
	resp, body := e.get(t, "/static/status-live.js", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status-live.js: %d", resp.StatusCode)
	}
	for _, want := range []string{"htmx:beforeSwap", "htmx:afterSettle", "htmx:confirm", "preventScroll"} {
		if !strings.Contains(body, want) {
			t.Errorf("status-live.js lost %q", want)
		}
	}
	if strings.Contains(body, "eval(") || strings.Contains(body, "innerHTML") {
		t.Error("status-live.js must not use eval or innerHTML")
	}
}
