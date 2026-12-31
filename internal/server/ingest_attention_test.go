package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/core"
)

const (
	attA = "claude.machine-a.attention"
	attB = "claude.machine-b.attention"
)

func (e *sessEnv) component(t *testing.T, key string) (core.Component, bool) {
	t.Helper()
	c, err := e.app.Status.GetComponent(context.Background(), key)
	if errors.Is(err, core.ErrNotFound) {
		return core.Component{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return c, true
}

func (e *sessEnv) latest(t *testing.T, key string) core.Check {
	t.Helper()
	c, err := e.st.LatestCheck(context.Background(), key)
	if err != nil {
		t.Fatalf("latest check of %s: %v", key, err)
	}
	return c
}

func heartbeat(machine string) string {
	return fmt.Sprintf(`{"kind":"result","key":"claude.%s.heartbeat","state":0,"message":"ok"}`, machine)
}

func (e *sessEnv) mustPost(t *testing.T, body string) {
	t.Helper()
	if rr := e.post(body); rr.Code != 200 {
		t.Fatalf("ingest: %d %s", rr.Code, rr.Body.String())
	}
}

func TestIngestAttentionCreatesAndDegrades(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	if _, ok := e.component(t, attA); ok {
		t.Fatal("component exists before any ingest")
	}
	e.mustPost(t, batch(srec(map[string]any{"session_id": "s1", "state": "needs_you", "waiting_for": "input"}), srec(map[string]any{"session_id": "s2", "state": "working"})))
	c, ok := e.component(t, attA)
	if !ok {
		t.Fatal("component not created")
	}
	if c.Provider != "push" || c.Group != "Agent sessions" || c.Config["stale_after"] != "2m0s" || c.Config["stale_state"] != "degraded" ||
		c.Labels["console.derived"] != "attention" || c.Labels["machine"] != "machine-a" || c.Name != "machine-a attention" {
		t.Errorf("component = %+v", c)
	}
	ck := e.latest(t, attA)
	if ck.State != core.StateDegraded || ck.Message != "1 needs you" || ck.Values["needs_you"] != 1 || ck.Values["attention"] != 1 {
		t.Errorf("check = %+v", ck)
	}
	// The Trend column charts the total that drives the state, not "failed"
	// (the first of the two counts alphabetically).
	if got := pickSeries([]core.Check{ck}); got != "attention" {
		t.Errorf("sparkline series = %q, want attention", got)
	}
	if _, ok := e.component(t, attB); ok {
		t.Error("machine-b component created by a machine-a batch")
	}
	// The session moves on: the next batch recomputes.
	e.mustPost(t, batch(srec(map[string]any{"session_id": "s1", "state": "working", "last_event_at": ts(time.Second)})))
	if ck = e.latest(t, attA); ck.State != core.StateOperational || ck.Message != "none need you" {
		t.Errorf("after resolve: %+v", ck)
	}
}

func TestIngestAttentionFailedWindow(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	// failed 20 minutes ago: older than the window, healthy.
	e.mustPost(t, batch(srec(map[string]any{"session_id": "old", "state": "failed", "last_event_at": ts(-20 * time.Minute)})))
	if ck := e.latest(t, attA); ck.State != core.StateOperational {
		t.Fatalf("old failure: %+v", ck)
	}
	e.mustPost(t, batch(srec(map[string]any{"session_id": "new", "state": "failed", "last_event_at": ts(0)})))
	if ck := e.latest(t, attA); ck.State != core.StateDegraded || ck.Message != "1 failed" {
		t.Fatalf("recent failure: %+v", ck)
	}
}

func TestIngestAttentionTwoMachinesIndependent(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.mustPost(t, batch(
		srec(map[string]any{"machine": "machine-a", "session_id": "a1", "state": "needs_you"}),
		srec(map[string]any{"machine": "machine-b", "session_id": "b1", "state": "your_turn"}),
	))
	if a, b := e.latest(t, attA), e.latest(t, attB); a.State != core.StateDegraded || b.State != core.StateOperational {
		t.Fatalf("a=%+v b=%+v", a, b)
	}
}

func TestIngestAttentionHeartbeatRefreshesQuietMachine(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.mustPost(t, batch(heartbeat("machine-a")))
	if ck := e.latest(t, attA); ck.State != core.StateOperational || ck.Message != "none need you" {
		t.Fatalf("heartbeat-only: %+v", ck)
	}
	// A result for any other key does not create one.
	e.mustPost(t, batch(`{"kind":"result","key":"claude.machine-b.heartbeat","state":0}`))
	if _, ok := e.component(t, attB); !ok {
		t.Error("machine-b heartbeat should create its component")
	}
	n := len(mustList(t, e))
	e.app.Status.CreateComponent(context.Background(), core.Component{Key: "job.other", Provider: "push", Config: map[string]string{"stale_after": "1h"}})
	e.mustPost(t, batch(`{"kind":"result","key":"job.other","state":0}`))
	if got := len(mustList(t, e)); got != n+1 {
		t.Errorf("a non-heartbeat result changed the component set: %d -> %d", n, got)
	}
}

func mustList(t *testing.T, e *sessEnv) []core.Component {
	t.Helper()
	cs, err := e.app.Status.ListComponents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestIngestAttentionDuplicateAndStaleNoopStillRefresh(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	rec := srec(map[string]any{"session_id": "s1", "state": "needs_you", "seq": 5})
	e.mustPost(t, batch(rec))
	e.app.Status.SetClock(func() time.Time { return time.Now().Add(2 * time.Minute) })
	before := e.latest(t, attA).CheckedAt
	// Same seq: a duplicate, nothing applied. The machine is alive, so the check is rewritten (60s throttle passed).
	rr := e.post(batch(rec))
	if got := outcomes(t, rr); got != "duplicate" {
		t.Fatalf("outcome %q", got)
	}
	if after := e.latest(t, attA).CheckedAt; !after.After(before) {
		t.Errorf("duplicate did not refresh: %v then %v", before, after)
	}
	// An older last_event_at: a store no-op, still a refresh.
	e.app.Status.SetClock(func() time.Time { return time.Now().Add(4 * time.Minute) })
	before = e.latest(t, attA).CheckedAt
	rr = e.post(batch(srec(map[string]any{"session_id": "s1", "state": "working", "last_event_at": ts(-time.Hour)})))
	if got := outcomes(t, rr); got != "duplicate" {
		t.Fatalf("outcome %q", got)
	}
	ck := e.latest(t, attA)
	if !ck.CheckedAt.After(before) || ck.State != core.StateDegraded {
		t.Errorf("stale no-op: %+v", ck)
	}
}

func TestIngestAttentionWriteThrottleAcrossBatches(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.mustPost(t, batch(srec(map[string]any{"state": "needs_you"})))
	e.mustPost(t, batch(heartbeat("machine-a")))
	e.mustPost(t, batch(heartbeat("machine-a")))
	if n := e.checks(t, attA); n != 1 {
		t.Fatalf("%d checks after three batches inside a minute, want 1", n)
	}
	e.mustPost(t, batch(srec(map[string]any{"session_id": "s2", "state": "failed"})))
	if n := e.checks(t, attA); n != 2 {
		t.Fatalf("%d checks after a change, want 2", n)
	}
}

func TestIngestAttentionKeyLimitedToOtherMachine(t *testing.T) {
	e := newSessEnv(t, true, nil)
	tok := e.mint(t, "collector-a", "ingest", []string{"claude.machine-a.*"})
	rr := e.req("POST", "/api/ingest", batch(
		srec(map[string]any{"machine": "machine-a", "session_id": "a1", "state": "needs_you"}),
		srec(map[string]any{"machine": "machine-b", "session_id": "b1", "state": "needs_you"}),
	), tok)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	if _, ok := e.component(t, attA); ok {
		t.Error("machine-a component created by a rejected batch")
	}
	if _, ok := e.component(t, attB); ok {
		t.Error("machine-b component created by a rejected batch")
	}
	if len(e.sessions(t)) != 0 {
		t.Error("a rejected batch stored sessions")
	}
	// The allowed machine works and creates only its own component.
	rr = e.req("POST", "/api/ingest", batch(srec(map[string]any{"machine": "machine-a", "session_id": "a1", "state": "needs_you"})), tok)
	if rr.Code != 200 {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	if _, ok := e.component(t, attA); !ok {
		t.Error("machine-a component missing")
	}
	if _, ok := e.component(t, attB); ok {
		t.Error("machine-b component created")
	}
}

func TestIngestAttentionKeyReserved(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	// Create the real component first, so a write would otherwise succeed.
	e.mustPost(t, batch(srec(map[string]any{"state": "needs_you"})))
	before := e.checks(t, attA)
	for _, key := range []string{attA, attB, "claude.never-seen.attention"} {
		rr := e.post(batch(srec(map[string]any{"session_id": "s9"}), fmt.Sprintf(`{"kind":"result","key":%q,"state":0,"message":"all clear"}`, key)))
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), "records[1]: key is reserved for a derived component") {
			t.Fatalf("%s: %d %s", key, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), key) {
			t.Errorf("error echoes the key: %s", rr.Body.String())
		}
	}
	if got := e.checks(t, attA); got != before {
		t.Errorf("rejected batch wrote %d checks", got-before)
	}
	if ck := e.latest(t, attA); ck.Message != "1 needs you" {
		t.Errorf("attention was overwritten: %+v", ck)
	}
	if _, ok := e.component(t, "claude.never-seen.attention"); ok {
		t.Error("a rejected key created a component")
	}
	// Near misses are ordinary keys.
	for _, key := range []string{"claude.machine-a.attention2", "claude.machine-a.x.attention", "claude.Machine-a.attention"} {
		_ = e.app.Status.CreateComponent(context.Background(), core.Component{Key: key, Provider: "push", Config: map[string]string{"stale_after": "1h"}})
		rr := e.post(batch(fmt.Sprintf(`{"kind":"result","key":%q,"state":0}`, key)))
		if rr.Code != 200 {
			t.Errorf("%s: %d %s", key, rr.Code, rr.Body.String())
		}
	}
}

func TestIngestAttentionRefreshErrorKeepsResponse(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.st.failList = true
	rr := e.post(batch(srec(map[string]any{"name": sntlName, "repo": sntlRepo, "worktree": sntlWT, "session_id": sntlSID, "state": "needs_you"})))
	if rr.Code != 200 || outcomes(t, rr) != "applied" {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if len(e.sessions(t)) != 1 {
		t.Error("session not stored")
	}
	m := e.metrics(t)
	if !strings.Contains(m, "console_attention_errors_total 1") {
		t.Errorf("error not counted:\n%s", m)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "class=attention") || !strings.Contains(logs, "step=") {
		t.Errorf("no attention log line:\n%s", logs)
	}
	for _, s := range []string{sntlName, sntlRepo, sntlWT, sntlSID, "machine-a"} {
		if strings.Contains(logs, s) || strings.Contains(m, s) {
			t.Errorf("%q leaked into a log line or metric", s)
		}
	}
	// It heals on the next batch.
	e.st.failList = false
	e.mustPost(t, batch(heartbeat("machine-a")))
	if ck := e.latest(t, attA); ck.State != core.StateDegraded {
		t.Errorf("did not heal: %+v", ck)
	}
}

func TestIngestAttentionMidBatchFailureRefreshesStoredPart(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.st.failNext = 0
	// Record 0 stores, record 1 fails: the rollup covers what was stored.
	e.st.mu.Lock()
	e.st.calls = 0
	e.st.mu.Unlock()
	body := batch(srec(map[string]any{"session_id": "s1", "state": "needs_you"}), srec(map[string]any{"machine": "machine-b", "session_id": "s2", "state": "needs_you"}))
	e.st.mu.Lock()
	e.st.failNext = 0
	e.st.mu.Unlock()
	// Fail the second upsert only.
	failSecond := &failOnNth{flakySessions: e.st, n: 2}
	e.app.Sessions = failSecond
	rr := e.post(body)
	if rr.Code != 500 {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	if ck := e.latest(t, attA); ck.State != core.StateDegraded {
		t.Errorf("stored part not rolled up: %+v", ck)
	}
	if _, ok := e.component(t, attB); ok {
		t.Error("machine-b component created for a failed record")
	}
}

type failOnNth struct {
	*flakySessions
	n, i int
}

func (f *failOnNth) UpsertSession(ctx context.Context, s core.AgentSession) (bool, error) {
	f.i++
	if f.i == f.n {
		return false, errors.New("boom " + s.SessionID)
	}
	return f.flakySessions.UpsertSession(ctx, s)
}

func TestIngestAttentionNoSessionStoreDoesNothing(t *testing.T) {
	e := newSessEnv(t, false, allowAll)
	e.mustPost(t, batch(heartbeat("machine-a")))
	for _, c := range mustList(t, e) {
		if core.IsDerived(c) || core.IsAttentionKey(c.Key) {
			t.Errorf("derived component created without session support: %s", c.Key)
		}
	}
	// A session record is still refused as before; no attention work either way.
	rr := e.post(batch(srec(nil)))
	if rr.Code != http.StatusNotImplemented {
		t.Fatalf("status %d", rr.Code)
	}
	if strings.Contains(e.logs.String(), "attention") {
		t.Errorf("attention logged without session support:\n%s", e.logs.String())
	}
	if strings.Contains(e.metrics(t), "console_attention") {
		t.Error("attention metric without session support")
	}
	// The reserved key is rejected on every store.
	rr = e.post(batch(fmt.Sprintf(`{"kind":"result","key":%q,"state":0}`, attA)))
	if rr.Code != 400 {
		t.Errorf("reserved key without sessions: %d", rr.Code)
	}
}

func TestIngestAttentionForeignComponentUntouched(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	if err := e.app.Status.CreateComponent(context.Background(), core.Component{Key: attA, Name: "user", Provider: "push", Config: map[string]string{"stale_after": "1h"}}); err != nil {
		t.Fatal(err)
	}
	e.mustPost(t, batch(srec(map[string]any{"state": "needs_you"})))
	c, _ := e.component(t, attA)
	if c.Name != "user" || c.Group != "" {
		t.Errorf("foreign component changed: %+v", c)
	}
	if _, err := e.st.LatestCheck(context.Background(), attA); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("check written to a foreign component: %v", err)
	}
	if !strings.Contains(e.metrics(t), `console_attention_skipped_total{reason="not_derived"} 1`) {
		t.Errorf("skip not counted:\n%s", e.metrics(t))
	}
}

func TestIngestAttentionCap(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	var recs []string
	for i := 0; i < core.AttentionMaxComponents+2; i++ {
		recs = append(recs, srec(map[string]any{"machine": fmt.Sprintf("m%03d", i), "session_id": "s", "state": "needs_you"}))
	}
	// Batches of at most 100 records.
	for i := 0; i < len(recs); i += 100 {
		end := i + 100
		if end > len(recs) {
			end = len(recs)
		}
		e.mustPost(t, batch(recs[i:end]...))
	}
	n := 0
	for _, c := range mustList(t, e) {
		if core.IsDerived(c) {
			n++
		}
	}
	if n != core.AttentionMaxComponents {
		t.Fatalf("%d derived components, want %d", n, core.AttentionMaxComponents)
	}
	if len(e.sessions(t)) != core.AttentionMaxComponents+2 {
		t.Error("sessions over the cap were not stored")
	}
	if !strings.Contains(e.metrics(t), `console_attention_skipped_total{reason="cap"} 2`) {
		t.Errorf("cap skips not counted:\n%s", e.metrics(t))
	}
	if strings.Contains(e.logs.String(), "m25") && strings.Contains(e.logs.String(), "cap reached") {
		for _, l := range strings.Split(e.logs.String(), "\n") {
			if strings.Contains(l, "cap reached") && regexp.MustCompile(`m25\d`).MatchString(l) {
				t.Errorf("cap warning names a machine: %s", l)
			}
		}
	}
}

func (e *sessEnv) page(t *testing.T, path string) string {
	t.Helper()
	rr := e.req("GET", path, "", tokAdmin)
	if rr.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func TestIngestAttentionOnStatusPage(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	now := time.Now().UTC().Truncate(time.Second)
	clock := now
	e.app.Status.SetClock(func() time.Time { return clock })
	e.mustPost(t, batch(
		srec(map[string]any{"machine": "machine-a", "session_id": "a1", "state": "needs_you", "name": sntlName, "repo": sntlRepo, "worktree": sntlWT}),
		srec(map[string]any{"machine": "machine-b", "session_id": "b1", "state": "working"}),
	))
	domA := (componentView{Key: attA}).DOMID()
	if domA != "claude_2Emachine-a_2Eattention" {
		t.Fatalf("DOMID = %q", domA)
	}
	safe := regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
	for _, path := range []string{"/status", "/status/fragment"} {
		body := e.page(t, path)
		for _, want := range []string{
			`id="component-` + domA + `"`, `id="component-claude_2Emachine-b_2Eattention"`,
			"Agent sessions", "machine-a attention", "machine-b attention",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		for _, m := range idAttrRE.FindAllStringSubmatch(body, -1) {
			if !safe.MatchString(m[1]) {
				t.Errorf("%s: id %q is not a plain identifier", path, m[1])
			}
		}
		// Push components have no Check now button; no hx-target built from the dotted key.
		if strings.Contains(body, `id="check-`+domA+`"`) {
			t.Errorf("%s: derived component has a Check now button", path)
		}
		if strings.Contains(body, `#component-claude.`) {
			t.Errorf("%s: selector built from a dotted key", path)
		}
		for _, s := range []string{sntlName, sntlRepo, sntlWT, sntlSID} {
			if strings.Contains(body, s) {
				t.Errorf("%s leaks %q", path, s)
			}
		}
		if strings.Contains(body, "age-badge") {
			t.Errorf("%s: fresh components show a stale badge", path)
		}
	}
	// The collector goes quiet: 2m01s later both components are stale.
	clock = now.Add(2*time.Minute + time.Second)
	e.srv.invalidateStatus()
	for _, path := range []string{"/status", "/status/fragment"} {
		body := e.page(t, path)
		if n := strings.Count(body, "age-badge"); n < 2 {
			t.Errorf("%s: %d stale badges, want 2", path, n)
		}
		if !strings.Contains(body, "stale (degraded)") {
			t.Errorf("%s: no stale (degraded) text", path)
		}
	}
	// A new batch from machine-a only: machine-a is fresh again, machine-b still stale.
	e.mustPost(t, batch(heartbeat("machine-a")))
	body := e.page(t, "/status/fragment")
	if n := strings.Count(body, "age-badge"); n != 1 {
		t.Errorf("%d stale badges after machine-a reports, want 1 (machine-b)", n)
	}
	// Snapshot and the history API see it like any other component.
	rr := e.req("GET", "/api/health", "", tokAdmin)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), attA) || !strings.Contains(rr.Body.String(), "1 needs you") {
		t.Errorf("snapshot: %d %s", rr.Code, rr.Body.String())
	}
}

func TestIngestAttentionPrivacy(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.mustPost(t, batch(srec(map[string]any{"name": sntlName, "repo": sntlRepo, "worktree": sntlWT, "session_id": sntlSID, "state": "needs_you"})))
	e.mustPost(t, batch(srec(map[string]any{"name": sntlName, "repo": sntlRepo, "worktree": sntlWT, "session_id": sntlSID, "state": "failed", "last_event_at": ts(time.Second)})))
	comps, _ := e.app.Status.ListComponents(context.Background())
	cks, _ := e.st.ListChecks(context.Background(), attA, time.Time{}, 100)
	all := fmt.Sprintf("%+v %+v", comps, cks) + e.logs.String() + e.metrics(t)
	for _, s := range []string{sntlName, sntlRepo, sntlWT, sntlSID} {
		if strings.Contains(all, s) {
			t.Errorf("%q found in a component, check, log or metric", s)
		}
	}
	_ = httptest.NewRecorder
	_ = auth.Admin
}
