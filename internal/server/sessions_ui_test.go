package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

// The Sessions page tests drive the real handler over the SQLite store through
// the shared sessEnv. The engine clock is fixed (uiNow) so waiting times, ages
// and staleness are exact.

var uiNow = time.Date(2026, 12, 31, 0, 5, 0, 0, time.UTC)

// uiClock is a settable engine clock.
type uiClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *uiClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *uiClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type uiEnv struct {
	*sessEnv
	clock *uiClock
	tok   string
}

// newUIEnv builds a sessEnv whose engine clock is fixed at uiNow and whose
// Status refresh interval is 30 s (auto-refresh on).
func newUIEnv(t *testing.T, withSessions bool) *uiEnv {
	t.Helper()
	e := &uiEnv{sessEnv: newSessEnv(t, withSessions, allowAll), clock: &uiClock{t: uiNow}}
	e.app.Status.SetClock(e.clock.now)
	e.app.Config.StatusRefresh = 30 * time.Second
	e.tok = e.readKey(t)
	return e
}

func (e *uiEnv) get(path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+e.tok)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	return rr
}

var htmxHdr = map[string]string{"HX-Request": "true"}

// page returns the body of GET /sessions, failing unless it is a 200.
func (e *uiEnv) page(t *testing.T) string {
	t.Helper()
	rr := e.get("/sessions", nil)
	if rr.Code != 200 {
		t.Fatalf("GET /sessions = %d %s", rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func (e *uiEnv) frag(t *testing.T) string {
	t.Helper()
	rr := e.get("/sessions/fragment", htmxHdr)
	if rr.Code != 200 {
		t.Fatalf("GET /sessions/fragment = %d %s", rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

// refresh recomputes the attention component of each machine, like an ingest
// batch does.
func (e *uiEnv) refresh(t *testing.T, machines ...string) {
	t.Helper()
	for _, m := range machines {
		if _, err := e.app.Status.RefreshAttention(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
}

func ago(d time.Duration) time.Time { return uiNow.Add(-d) }

func named(s core.AgentSession, name, repo, wt string) core.AgentSession {
	s.Name, s.Repo, s.Worktree = name, repo, wt
	return s
}

func waiting(s core.AgentSession, wf string) core.AgentSession { s.WaitingFor = wf; return s }

// seedDefault is mockup 01: machine-a degraded, machine-b operational.
func (e *uiEnv) seedDefault(t *testing.T) {
	e.seed(t,
		waiting(named(sessRow("machine-a", "a1", core.SessionNeedsYou, ago(4*time.Minute)), "example-task", "example-repo", "wt-1"), "permission"),
		waiting(named(sessRow("machine-a", "a2", core.SessionNeedsYou, ago(1*time.Minute)), "example-refactor", "example-repo", "wt-2"), "input"),
		named(sessRow("machine-a", "a3", core.SessionWorking, ago(20*time.Second)), "example-docs", "example-docs-repo", "main"),
		named(sessRow("machine-a", "a4", core.SessionYourTurn, ago(2*time.Minute)), "example-tests", "example-repo", "wt-3"),
		named(sessRow("machine-a", "a5", core.SessionFailed, ago(6*time.Minute)), "example-old", "example-repo", "wt-4"),
		named(sessRow("machine-a", "a6", core.SessionGone, ago(time.Hour)), "example-ended", "example-repo", "wt-5"),
		named(sessRow("machine-b", "b1", core.SessionWorking, ago(10*time.Second)), "example-build", "example-repo", "main"),
		named(sessRow("machine-b", "b2", core.SessionStopped, ago(40*time.Minute)), "example-review", "example-docs-repo", "wt-1"),
	)
	e.refresh(t, "machine-a", "machine-b")
}

func idx(t *testing.T, body string, subs ...string) {
	t.Helper()
	at := 0
	for _, s := range subs {
		i := strings.Index(body[at:], s)
		if i < 0 {
			t.Fatalf("%q not found (in order) after offset %d in:\n%s", s, at, body)
		}
		at += i + len(s)
	}
}

func has(t *testing.T, body string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(body, s) {
			t.Errorf("missing %q in:\n%s", s, body)
		}
	}
}

func lacks(t *testing.T, body string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if strings.Contains(body, s) {
			t.Errorf("unexpected %q in:\n%s", s, body)
		}
	}
}

// Mockup 01: two panels, Needs you first, one section per machine.
func TestSessionsPageDefault(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	body := e.page(t)

	idx(t, body, "<h1>Sessions</h1>", `<h2 id="need-h">Needs you (2)</h2>`, `<h2 id="machines-h">Machines (2)</h2>`,
		`<h3 id="machinehead-machine-a"`, `<h3 id="machinehead-machine-b"`)
	has(t, body, "<title>Console — Sessions</title>",
		`<a href="/sessions" class="active" aria-current="page">Sessions</a>`,
		`hx-get="/sessions/fragment"`, `hx-trigger="every 30s, focus from:window"`,
		`<script src="/static/status-live.js" defer></script>`,
		// the Needs you table: longest wait (4 min) first, then 1 min
		`<th class="num">Waiting</th>`, "4 min", "1 min",
		`<nav aria-label="Machines">`,
		`>machine-a: 2 need you, 1 failed</a>`, `>machine-b: none need you</a>`,
		`<span class="state-label">degraded</span> · 2 need you, 1 failed`,
		`<span class="state-label">operational</span> · none need you`,
		`<span class="group-count">6 sessions</span>`, `<span class="group-count">2 sessions</span>`,
		`<span class="state-label">Needs you</span>`, `<span class="state-label">Failed</span>`,
		`<span class="state-label">Your turn</span>`, `<span class="state-label">Working</span>`,
		`<span class="state-label">Stopped</span>`, `<span class="state-label">Gone</span>`,
		`<div class="muted">permission</div>`, "20 s ago", "4 min ago", "1 h ago",
		`<time datetime="2026-12-31T00:04:40Z" title="2026-12-31T00:04:40Z">20 s ago</time>`,
		`example-repo / wt-1`, `<noscript>`, `href="/sessions">Reload</a>`)
	// Rows are ordered needs_you, failed, your_turn, working, stopped, gone.
	idx(t, body, `id="session-machine-a_2F`, "example-refactor", "example-task", "example-old", "example-tests", "example-docs", "example-ended")
	// Needs you: the longer wait (a1, 4 min) comes first.
	idx(t, body, `id="need-machine-a_2Fa1"`, `id="need-machine-a_2Fa2"`)
	lacks(t, body, "cost", "tokens", `stale (`)
}

// Needs you rows also appear under their machine, with distinct ids.
func TestSessionsNeedRowsAreDuplicatedWithDistinctIDs(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	body := e.page(t)
	has(t, body, `id="need-machine-a_2Fa1"`, `id="session-machine-a_2Fa1"`, `id="needlink-machine-a_2Fa1"`,
		`id="jump-machine-a"`, `href="#machine-machine-a"`)
}

// Mockup 02: a supported store with no rows.
func TestSessionsPageNoSessions(t *testing.T) {
	e := newUIEnv(t, true)
	body := e.page(t)
	has(t, body, `<h2 id="need-h">Needs you</h2>`, "No sessions yet.", "POST /api/ingest", `hx-get="/sessions/fragment"`)
	lacks(t, body, `id="machines-h"`, "<table")
}

// Mockup 03: a silent collector. Rows are last-known, never shown as live.
func TestSessionsCollectorStale(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	// machine-a goes silent; machine-b keeps reporting.
	e.clock.add(6 * time.Minute)
	e.refresh(t, "machine-b")
	body := e.page(t)

	has(t, body,
		`<span class="state-label stale-label">stale (degraded)</span> · last reported: degraded, 2 need you, 1 failed`,
		`>machine-a: stale, 2 need you, 1 failed</a>`,
		`<span class="state-label stale-label">stale (needs you)</span>`,
		`<span class="state-label stale-label">stale (failed)</span>`,
		`<div class="muted">last reported: needs you</div>`,
		`<div class="muted">at last report</div>`,
		`stale · <time datetime="PT6M">6m</time> ago`,
		`stale · 6m ago`, "collector silent, last report 6 minutes ago",
		// waiting is measured at the last report (4 min), not at page time (10 min)
		`<td class="num">4 min<div class="muted">at last report</div></td>`)
	// the live machine is unchanged
	has(t, body, `<span class="state-label">operational</span> · none need you`)
	// the stale machine is an attention machine, so it is still listed first
	idx(t, body, `id="machine-machine-a"`, `id="machine-machine-b"`)
}

// A live need row sorts ahead of a last-known one, whatever the waits.
func TestSessionsNeedOrderLiveBeforeLastKnown(t *testing.T) {
	e := newUIEnv(t, true)
	e.seed(t,
		sessRow("machine-a", "old", core.SessionNeedsYou, ago(30*time.Minute)),
		sessRow("machine-b", "new", core.SessionNeedsYou, ago(1*time.Minute)),
	)
	e.refresh(t, "machine-a")
	e.clock.add(5 * time.Minute)
	e.refresh(t, "machine-b")
	body := e.page(t)
	idx(t, body, `id="need-machine-b_2Fnew"`, `id="need-machine-a_2Fold"`)
}

// Mockup 04: a machine whose sessions all ended.
func TestSessionsGoneOnlyMachine(t *testing.T) {
	e := newUIEnv(t, true)
	e.seed(t,
		sessRow("machine-c", "g1", core.SessionGone, ago(3*time.Hour)),
		sessRow("machine-c", "g2", core.SessionGone, ago(5*time.Hour)),
		named(sessRow("machine-c", "g3", core.SessionGone, ago(30*time.Hour)), "", "example-repo", "wt-9"),
		sessRow("machine-b", "b1", core.SessionWorking, ago(10*time.Second)),
	)
	e.refresh(t, "machine-b", "machine-c")
	body := e.page(t)
	has(t, body, "Nothing needs you right now.", "Checked 2 machines.", "No live sessions. Every session on this machine has ended.",
		`<span class="muted">(no name)</span>`, "3 h ago", "1 d ago", ">machine-c: none need you</a>")
	lacks(t, body, `class="group need"`)
}

// A machine with sessions and no attention component is shown live, with its
// message computed from its rows.
func TestSessionsMachineWithoutAttentionComponent(t *testing.T) {
	e := newUIEnv(t, true)
	e.seed(t, sessRow("machine-z", "z1", core.SessionNeedsYou, ago(time.Minute)), sessRow("machine-z", "z2", core.SessionFailed, ago(time.Minute)))
	body := e.page(t)
	has(t, body, `<span class="state-label">degraded</span> · 1 needs you, 1 failed`)
	lacks(t, body, "stale")
}

// Machines needing attention come first, then alphabetical.
func TestSessionsMachineOrder(t *testing.T) {
	e := newUIEnv(t, true)
	e.seed(t,
		sessRow("alpha", "s", core.SessionWorking, ago(time.Second)),
		sessRow("bravo", "s", core.SessionNeedsYou, ago(time.Second)),
		sessRow("charlie", "s", core.SessionWorking, ago(time.Second)),
		sessRow("delta", "s", core.SessionFailed, ago(time.Second)),
	)
	e.refresh(t, "alpha", "bravo", "charlie", "delta")
	body := e.page(t)
	idx(t, body, `<h3 id="machinehead-bravo"`, `<h3 id="machinehead-delta"`, `<h3 id="machinehead-alpha"`, `<h3 id="machinehead-charlie"`)
}

// Mockup 07: caps and truncation notes.
func TestSessionsCapsAndTruncation(t *testing.T) {
	e := newUIEnv(t, true)
	var rows []core.AgentSession
	for i := 0; i < 60; i++ {
		rows = append(rows, sessRow("machine-a", fmt.Sprintf("n%02d", i), core.SessionNeedsYou, ago(time.Duration(i+1)*time.Minute)))
	}
	for i := 0; i < 41; i++ {
		rows = append(rows, sessRow("machine-b", fmt.Sprintf("w%02d", i), core.SessionWorking, ago(time.Duration(i+1)*time.Second)))
	}
	e.seed(t, rows...)
	e.refresh(t, "machine-a", "machine-b")
	body := e.page(t)
	has(t, body, `<h2 id="need-h">Needs you (60)</h2>`, "Showing the 50 longest waits of 60.",
		"Showing the 25 most urgent of 60 sessions on this machine, then newest first.",
		"Showing the 25 most urgent of 41 sessions on this machine, then newest first.",
		`<span class="group-count">60 sessions</span>`)
	if n := strings.Count(body, `id="need-machine-a_2F`); n != 50 {
		t.Errorf("%d need rows, want 50", n)
	}
	if n := strings.Count(body, `id="session-machine-a_2F`); n != 25 {
		t.Errorf("%d machine-a rows, want 25", n)
	}
	// the 50 longest waits: the 60 min wait is in, the 1 min wait is not
	has(t, body, `id="need-machine-a_2Fn59"`)
	lacks(t, body, `id="need-machine-a_2Fn00"`, "More sessions exist than the page reads")

	// 501 rows: the read is truncated and says so.
	e2 := newUIEnv(t, true)
	var many []core.AgentSession
	for i := 0; i < 501; i++ {
		many = append(many, sessRow("machine-a", fmt.Sprintf("s%03d", i), core.SessionWorking, ago(time.Duration(i+1)*time.Second)))
	}
	e2.seed(t, many...)
	has(t, e2.page(t), "More sessions exist than the page reads (500 newest). Older sessions are not shown.", `<span class="group-count">500 sessions</span>`)
}

// Mockup 05: a store without session support is a page, not an error.
func TestSessionsUnsupportedStore(t *testing.T) {
	e := newUIEnv(t, false)
	rr := e.get("/sessions", nil)
	if rr.Code != 200 {
		t.Fatalf("code %d", rr.Code)
	}
	body := rr.Body.String()
	has(t, body, "Sessions are not available", "This storage backend does not keep agent sessions.")
	lacks(t, body, "hx-get", "hx-trigger", `id="machines-h"`)
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	// The fragment route has nothing to serve: a fixed 501, no store read.
	fr := e.get("/sessions/fragment", htmxHdr)
	if fr.Code != http.StatusNotImplemented {
		t.Errorf("fragment code %d", fr.Code)
	}
	has(t, fr.Body.String(), `id="refresh-error"`, `href="/sessions">Reload page</a>`)
}

// Mockup 06: a read failure on page load is a 500 with fixed text.
func TestSessionsReadError(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	e.st.mu.Lock()
	e.st.failList = true
	e.st.mu.Unlock()
	rr := e.get("/sessions", nil)
	if rr.Code != 500 {
		t.Fatalf("code %d", rr.Code)
	}
	body := rr.Body.String()
	has(t, body, `role="alert"`, "Sessions could not be read (HTTP 500).", "Console could not read the session store. Nothing was changed.")
	lacks(t, body, "hx-get", sntlSID, sntlName, "query failed", "machine-a")
	if strings.Contains(e.logs.String(), sntlSID) || strings.Contains(e.logs.String(), sntlName) {
		t.Errorf("session text reached the log:\n%s", e.logs.String())
	}
	has(t, e.logs.String(), "sessions page failed", "class=store")

	// Mockup 06b: a failed poll answers the existing banner, fixed text.
	fr := e.get("/sessions/fragment", htmxHdr)
	if fr.Code != 500 {
		t.Fatalf("fragment code %d", fr.Code)
	}
	has(t, fr.Body.String(), `id="refresh-error"`, "Dashboard refresh failed (HTTP 500).", "The session store could not be read.",
		"Showing data from the last successful update. Retrying automatically.", `href="/sessions">Reload page</a>`)
	lacks(t, fr.Body.String(), sntlSID, sntlName)
	// a non-htmx caller gets plain fixed text
	pr := e.get("/sessions/fragment", nil)
	if pr.Code != 500 || strings.TrimSpace(pr.Body.String()) != "sessions fragment failed" {
		t.Errorf("plain error %d %q", pr.Code, pr.Body.String())
	}
	if strings.Contains(e.logs.String(), sntlSID) || strings.Contains(e.logs.String(), sntlName) {
		t.Errorf("session text reached the log:\n%s", e.logs.String())
	}
}

// The fragment: the inner HTML plus the out-of-band clear of #refresh-alert,
// a 304 for an unchanged body, never stored by a browser.
func TestSessionsFragment(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	rr := e.get("/sessions/fragment", htmxHdr)
	body := rr.Body.String()
	if rr.Code != 200 {
		t.Fatalf("code %d", rr.Code)
	}
	has(t, body, `<div id="refresh-alert" hx-swap-oob="innerHTML"></div>`, `<h2 id="need-h">Needs you (2)</h2>`, `<p class="refresh-note">Updated <time datetime="2026-12-31T00:05:00Z">00:05:00 UTC</time></p>`)
	lacks(t, body, "<html", "<title", `id="session-groups"`, `hx-get`)
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	// The full page holds no out-of-band node: it would duplicate the id.
	lacks(t, e.page(t), "hx-swap-oob")

	etag := rr.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	nm := e.get("/sessions/fragment", map[string]string{"HX-Request": "true", "If-None-Match": etag})
	if nm.Code != http.StatusNotModified || nm.Body.Len() != 0 {
		t.Errorf("If-None-Match: %d %q", nm.Code, nm.Body.String())
	}
	// A different body gets a different tag and a 200.
	e.clock.add(time.Minute)
	e.refresh(t, "machine-a", "machine-b")
	ch := e.get("/sessions/fragment", map[string]string{"HX-Request": "true", "If-None-Match": etag})
	if ch.Code != 200 || ch.Header().Get("ETag") == etag {
		t.Errorf("changed body: %d etag %q", ch.Code, ch.Header().Get("ETag"))
	}
}

// Within the TTL the fragment is one store read for any number of viewers; an
// ingest write drops the entry at once.
func TestSessionsFragmentCacheAndInvalidation(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	first := e.frag(t)
	// A write that bypasses the server (another process) waits for the TTL.
	e.seed(t, waiting(named(sessRow("machine-b", "late", core.SessionNeedsYou, ago(time.Second)), "late-one", "r", "w"), "input"))
	if got := e.frag(t); got != first {
		t.Error("fragment rebuilt inside the TTL")
	}
	// An ingest write through the server invalidates it.
	rec := srec(map[string]any{"machine": "machine-b", "session_id": "via-ingest", "state": "needs_you", "waiting_for": "input", "name": "ingested-name", "last_event_at": ts(0)})
	if rr := e.post(`{"records":[` + rec + `]}`); rr.Code != 200 {
		t.Fatalf("ingest %d %s", rr.Code, rr.Body.String())
	}
	got := e.frag(t)
	has(t, got, "ingested-name", "late-one")
	// And the TTL ends the cache for writes the server did not see.
	e.seed(t, sessRow("machine-b", "ttl", core.SessionWorking, ago(time.Second)))
	e.clock.add(6 * time.Second)
	has(t, e.frag(t), `id="session-machine-b_2Fttl"`)
}

// Both routes sit behind the session-auth middleware: an anonymous request is
// sent to the login form and never sees a cached body.
func TestSessionsRoutesRequireLogin(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	// Warm the shared cache with a signed-in viewer.
	warm := e.frag(t)
	if !strings.Contains(warm, "example-task") {
		t.Fatal("fragment not warm")
	}
	anon := func(path string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		e.h.ServeHTTP(rr, req)
		return rr
	}
	for _, path := range []string{"/sessions", "/sessions/fragment"} {
		rr := anon(path, map[string]string{"Accept": "text/html"})
		if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/login" {
			t.Errorf("%s anonymous html: %d %q", path, rr.Code, rr.Header().Get("Location"))
		}
		if strings.Contains(rr.Body.String(), "example-task") {
			t.Errorf("%s leaked a session to an anonymous request", path)
		}
		rr = anon(path, htmxHdr)
		if rr.Code != 401 || rr.Header().Get("HX-Redirect") != "/login" || strings.Contains(rr.Body.String(), "example-task") {
			t.Errorf("%s anonymous htmx: %d %q", path, rr.Code, rr.Header().Get("HX-Redirect"))
		}
		rr = anon(path, nil)
		if rr.Code != 401 {
			t.Errorf("%s anonymous: %d", path, rr.Code)
		}
	}
	// An ingest-scope key cannot read the page either.
	rr := e.get("/sessions", map[string]string{"Authorization": "Bearer " + tokIngest})
	if rr.Code != 403 {
		t.Errorf("ingest key: %d", rr.Code)
	}
}

var (
	hrefRE   = regexp.MustCompile(`\s(?:href|hx-get|hx-target|hx-post|action|src)="([^"]*)"`)
	idsRE    = regexp.MustCompile(`\sid="([^"]*)"`)
	titleRE  = regexp.MustCompile(`<title>([^<]*)</title>`)
	tagRE    = regexp.MustCompile(`<[^>]+>`)
	scriptRE = regexp.MustCompile(`(?s)<script\b([^>]*)>(.*?)</script>`)
)

// Session strings are untrusted text: escaped in the body, absent from every
// id, selector, href, hx attribute, the <title>, the logs and the metrics.
func TestSessionsSentinelsStayInTheBody(t *testing.T) {
	e := newUIEnv(t, true)
	hostile := `<img src=x onerror=alert(1)>"'&`
	name := sntlName + hostile
	e.seed(t,
		waiting(named(sessRow("machine-a", sntlSID+".dot:colon_under", core.SessionNeedsYou, ago(time.Minute)), name, sntlRepo+hostile, sntlWT+hostile), "input"),
		named(sessRow("machine-a", sntlSID+"-2", core.SessionFailed, ago(time.Minute)), sntlName+"2", sntlRepo, sntlWT),
	)
	e.refresh(t, "machine-a")
	for _, body := range []string{e.page(t), e.frag(t)} {
		lacks(t, body, "<img", "onerror=alert(1)>")
		has(t, body, sntlName, sntlRepo, sntlWT, "&lt;img src=x")
		for _, m := range hrefRE.FindAllStringSubmatch(body, -1) {
			for _, s := range []string{sntlName, sntlRepo, sntlWT, sntlSID, "SNTL"} {
				if strings.Contains(m[1], s) {
					t.Errorf("session text %q in a navigable attribute: %q", s, m[0])
				}
			}
		}
		for _, m := range idsRE.FindAllStringSubmatch(body, -1) {
			if strings.Contains(m[1], "SNTL-") && !safeIDRE.MatchString(m[1]) {
				t.Errorf("unsafe id %q", m[1])
			}
			if strings.ContainsAny(m[1], ".:/ ") {
				t.Errorf("id %q has a selector metacharacter", m[1])
			}
		}
	}
	if tm := titleRE.FindStringSubmatch(e.page(t)); tm == nil || tm[1] != "Console — Sessions" {
		t.Errorf("title %v", tm)
	}
	// Drive the failure paths too, then look at everything the process wrote.
	e.st.mu.Lock()
	e.st.failList = true
	e.st.mu.Unlock()
	e.get("/sessions", nil)
	e.get("/sessions/fragment", htmxHdr)
	all := e.logs.String() + "\n" + e.metrics(t)
	for _, s := range []string{sntlName, sntlRepo, sntlWT, sntlSID, "SNTL"} {
		if strings.Contains(all, s) {
			t.Errorf("sentinel %q leaked into logs or metrics:\n%s", s, all)
		}
	}
}

// Ids come from the shared injective encoder: dotted, slashed, underscored and
// look-alike values never share an id, and every id is a plain identifier.
func TestSessionsIDsSafeUniqueAndInjective(t *testing.T) {
	e := newUIEnv(t, true)
	ids := []string{"a.b", "a-b", "a_b", "a:b", "a_2Eb", "a__b", "a.", ".a", "a%2Eb", "x/y", "é"}
	for i, id := range ids {
		e.seed(t, sessRow("machine-a", id, core.SessionNeedsYou, ago(time.Duration(i+1)*time.Minute)))
	}
	// Machines are shaped by core validation at ingest; the page must stay safe
	// even for names that validation would refuse (a hand-edited database).
	// "aa" and "aa-h" once collided: the heading id of one was the section id
	// of the other.
	for _, m := range []string{"m.dot", "m-dot", "m_dot", "m/slash", "m:colon", "aa", "aa-h"} {
		e.seed(t, sessRow(m, "s", core.SessionWorking, ago(time.Second)))
	}
	for _, path := range []string{"/sessions", "/sessions/fragment"} {
		var body string
		if path == "/sessions" {
			body = e.page(t)
		} else {
			body = e.frag(t)
		}
		seen := map[string]bool{}
		for _, m := range idsRE.FindAllStringSubmatch(body, -1) {
			id := m[1]
			if !safeIDRE.MatchString(id) {
				t.Errorf("%s: id %q is not a plain identifier", path, id)
			}
			if seen[id] {
				t.Errorf("%s: duplicate id %q", path, id)
			}
			seen[id] = true
		}
		for _, id := range ids {
			if !seen["session-"+domID("machine-a/"+id)] || !seen["need-"+domID("machine-a/"+id)] {
				t.Errorf("%s: no row ids for %q", path, id)
			}
		}
		// Every in-page anchor points at an existing section.
		for _, m := range hrefRE.FindAllStringSubmatch(body, -1) {
			if strings.HasPrefix(m[1], "#") && !seen[strings.TrimPrefix(m[1], "#")] {
				t.Errorf("%s: dangling anchor %q", path, m[1])
			}
		}
	}
	if domID("machine-a/a.b") == domID("machine-a/a_b") || domID("m-a") == domID("m_a") {
		t.Error("domID collides")
	}
}

// The strict CSP holds: no inline style, no inline script, no hx-on, no eval.
func TestSessionsStrictCSPMarkup(t *testing.T) {
	e := newUIEnv(t, true)
	e.seedDefault(t)
	e.clock.add(6 * time.Minute) // include the stale markup too
	for name, body := range map[string]string{"page": e.page(t), "fragment": e.frag(t)} {
		lacks(t, body, " style=", "hx-on", "javascript:", "onclick", "hx-vals", "hx-vars", "eval(")
		for _, m := range scriptRE.FindAllStringSubmatch(body, -1) {
			if !strings.Contains(m[1], `src="/static/`) || strings.TrimSpace(m[2]) != "" {
				t.Errorf("%s: inline script %q", name, m[0])
			}
		}
	}
	rr := e.get("/sessions", nil)
	csp := rr.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP %q", csp)
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("page Cache-Control = %q", cc)
	}
	// the page takes no query parameters: the same body whatever it is sent
	a := e.page(t)
	b := e.get("/sessions?machine=machine-b&state=working&x="+sntlName, nil).Body.String()
	if stripStamp(a) != stripStamp(b) {
		t.Error("the page reads query parameters")
	}
	if strings.Contains(b, sntlName) {
		t.Error("a query value was echoed")
	}
}

func stripStamp(s string) string { return stampRE2.ReplaceAllString(s, "") }

var stampRE2 = regexp.MustCompile(`Updated <time[^>]*>[^<]*</time>`)

// The refresh interval comes from CONSOLE_STATUS_REFRESH: off renders no
// polling attributes (and no dead-man alert).
func TestSessionsAutoRefreshOff(t *testing.T) {
	e := newUIEnv(t, true)
	e.app.Config.StatusRefresh = 0
	e.seedDefault(t)
	body := e.page(t)
	lacks(t, body, "hx-get", "hx-trigger", "refresh-lost")
	has(t, body, "example-task")

	e.app.Config.StatusRefresh = 20 * time.Second
	body = e.frag(t)
	has(t, body, `class="alert refresh-lost lost-75"`)
}

// Mockup state names for waiting-time and age formats.
func TestSessionsAgeFormats(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "0 s", 0: "0 s", 59 * time.Second: "59 s", time.Minute: "1 min", 59*time.Minute + 59*time.Second: "59 min",
		time.Hour: "1 h", 65 * time.Minute: "1 h 5 min", 23*time.Hour + 59*time.Minute: "23 h 59 min",
		24 * time.Hour: "1 d", 51 * time.Hour: "2 d 3 h",
	} {
		if got := relAge(d); got != want {
			t.Errorf("relAge(%v) = %q, want %q", d, got, want)
		}
	}
	for d, want := range map[time.Duration]string{
		-time.Second: "0 s ago", 20 * time.Second: "20 s ago", 4 * time.Minute: "4 min ago",
		3 * time.Hour: "3 h ago", 30 * time.Hour: "1 d ago",
	} {
		if got := agoText(d); got != want {
			t.Errorf("agoText(%v) = %q, want %q", d, got, want)
		}
	}
}
