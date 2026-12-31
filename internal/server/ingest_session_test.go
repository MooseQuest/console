package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/flags"
	"github.com/moosequest/console/internal/obs"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store/sqlite"
)

// Sentinels that must never appear in a log line, a response or a metric.
const (
	sntlName = "SNTL-name-7f3a"
	sntlRepo = "SNTL-repo-7f3a"
	sntlWT   = "SNTL-wt-7f3a"
	sntlSID  = "SNTL-sid-7f3a"
)

// flakySessions wraps the SQLite store: it counts UpsertSession calls and can
// fail the next N of them with an error that carries the row's identity, like
// a database error can.
type flakySessions struct {
	*sqlite.Store
	mu       sync.Mutex
	calls    int
	failNext int
	// failList, when set, fails every ListSessions with an error that carries
	// session values, like a database error can.
	failList bool
}

func (f *flakySessions) UpsertSession(ctx context.Context, s core.AgentSession) (bool, error) {
	f.mu.Lock()
	f.calls++
	fail := f.failNext > 0
	if fail {
		f.failNext--
	}
	f.mu.Unlock()
	if fail {
		return false, fmt.Errorf("duplicate key value violates constraint: (%s, %s, %s)", s.SessionID, s.Name, s.Repo)
	}
	return f.Store.UpsertSession(ctx, s)
}

func (f *flakySessions) ListSessions(ctx context.Context, fl core.SessionFilter) ([]core.AgentSession, error) {
	f.mu.Lock()
	fail := f.failList
	f.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("query failed for machine %s: %s %s", fl.Machine, sntlSID, sntlName)
	}
	return f.Store.ListSessions(ctx, fl)
}

func (f *flakySessions) upserts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type sessEnv struct {
	h    http.Handler
	srv  *Server
	app  *app.App
	st   *flakySessions
	logs *bytes.Buffer
	rec  *obs.Memory
	ks   *auth.MemKeyStore
}

func newSessEnv(t *testing.T, withSessions bool, authz func(context.Context, auth.Principal, string) error) *sessEnv {
	t.Helper()
	sq, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "console.db"))
	if err != nil {
		t.Fatal(err)
	}
	e := &sessEnv{st: &flakySessions{Store: sq}, logs: &bytes.Buffer{}, rec: obs.NewMemory(), ks: auth.NewMemKeyStore()}
	a := &app.App{
		Obs: e.rec, Config: config.Config{Metrics: true}, Store: sq, History: sq, Keys: e.ks,
		Flags:  flags.New(sq),
		Status: status.New(sq, sq),
	}
	if withSessions {
		a.Sessions = e.st
		a.Status.SetSessions(e.st)
	}
	t.Cleanup(func() { _ = a.Close() })
	e.app = a
	static := auth.NewStatic(map[auth.Scope][]string{
		auth.Admin: {tokAdmin}, auth.Ingest: {tokIngest},
	})
	e.srv = New(a).WithLogger(NewLogger(e.logs, "text")).WithAuthenticator(auth.NewChain(static, e.ks))
	if authz != nil {
		e.srv.WithIngestAuthorizer(authz)
	}
	e.h = e.srv.Handler()
	for _, key := range []string{"claude.machine-a.heartbeat", "claude.machine-b.heartbeat"} {
		c := core.Component{Key: key, Name: key, Provider: "push", Config: map[string]string{"stale_after": "1h"}}
		if err := a.Status.CreateComponent(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func allowAll(context.Context, auth.Principal, string) error { return nil }

func (e *sessEnv) req(method, path, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	return rr
}

func (e *sessEnv) post(body string) *httptest.ResponseRecorder {
	return e.req("POST", "/api/ingest", body, tokIngest)
}

// mint creates a managed key through the admin API and returns its token.
func (e *sessEnv) mint(t *testing.T, name, scope string, allow []string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "scope": scope, "ingest_allow": allow})
	rr := e.req("POST", "/api/auth/keys", string(body), tokAdmin)
	if rr.Code != 201 {
		t.Fatalf("mint %s: %d %s", name, rr.Code, rr.Body.String())
	}
	var v struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v.Key
}

func (e *sessEnv) sessions(t *testing.T) []core.AgentSession {
	t.Helper()
	got, err := e.st.Store.ListSessions(context.Background(), core.SessionFilter{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (e *sessEnv) one(t *testing.T) core.AgentSession {
	t.Helper()
	got := e.sessions(t)
	if len(got) != 1 {
		t.Fatalf("stored %d sessions, want 1: %+v", len(got), got)
	}
	return got[0]
}

func (e *sessEnv) checks(t *testing.T, key string) int {
	t.Helper()
	cs, err := e.st.ListChecks(context.Background(), key, time.Time{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(cs)
}

func (e *sessEnv) metrics(t *testing.T) string {
	t.Helper()
	var b bytes.Buffer
	if err := e.rec.WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// t0 is the base time of the fixtures: a minute in the past, whole seconds.
var t0 = time.Now().UTC().Add(-time.Minute).Truncate(time.Second)

func ts(d time.Duration) string { return t0.Add(d).Format(time.RFC3339) }

// srec builds a minimal valid session record; over replaces or adds fields
// (a nil value deletes one).
func srec(over map[string]any) string {
	m := map[string]any{
		"kind": "session", "machine": "machine-a", "session_id": "sess-1",
		"state": "working", "last_event_at": ts(0),
	}
	for k, v := range over {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func outcomes(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var got []string
	for _, r := range parseOut(t, rr).Results {
		got = append(got, r.Outcome)
	}
	return strings.Join(got, ",")
}

func TestSessionIngest400Table(t *testing.T) {
	sentinel := "SNTL-bad-9c1d"
	long := func(c string, n int) string { return strings.Repeat(c, n) }
	type tc struct {
		name string
		over map[string]any
		want string
		// secret is a bad value the error text must not repeat.
		secret string
	}
	cases := []tc{
		{"kind missing", map[string]any{"kind": nil}, "kind is required", ""},
		{"kind misspelled", map[string]any{"kind": "sessions"}, "unknown kind (supported: result, session)", ""},
		{"old style kind", map[string]any{"kind": "interactive"}, "unknown kind", ""},
		{"bad state", map[string]any{"state": "paused"}, "session state must be one of", ""},
		{"state missing", map[string]any{"state": nil}, "session state must be one of", ""},
		{"waiting_for without needs_you", map[string]any{"waiting_for": "input"}, "waiting_for is only allowed with state needs_you", ""},
		{"waiting_for bad value", map[string]any{"state": "needs_you", "waiting_for": sentinel}, "waiting_for must be permission, input or other", sentinel},
		{"name 81 runes", map[string]any{"name": long("é", 81)}, "name must be at most 80 characters", ""},
		{"name control char", map[string]any{"name": "a\u0007" + sentinel}, "name must not contain control characters", sentinel},
		{"name newline", map[string]any{"name": "a\nb"}, "name must not contain control characters", ""},
		{"repo slash", map[string]any{"repo": "a/" + sentinel}, "repo must be a single name", sentinel},
		{"repo backslash", map[string]any{"repo": `a\` + sentinel}, "repo must be a single name", sentinel},
		{"repo 101 bytes", map[string]any{"repo": long("r", 101)}, "repo must be at most 100 bytes", ""},
		{"repo control", map[string]any{"repo": "a\tb"}, "repo must be a single name", ""},
		{"worktree slash", map[string]any{"worktree": "../" + sentinel}, "worktree must be a single name", sentinel},
		{"worktree 101 bytes", map[string]any{"worktree": long("w", 101)}, "worktree must be at most 100 bytes", ""},
		{"cost negative", map[string]any{"cost_usd_est": -0.01}, "cost_usd_est must be a finite number", ""},
		{"cost over cap", map[string]any{"cost_usd_est": 1e9 + 1}, "cost_usd_est must be a finite number", ""},
		{"cost 1e999", map[string]any{"cost_usd_est": json.RawMessage(`1e999`)}, `field "cost_usd_est" has the wrong type`, ""},
		{"cost string", map[string]any{"cost_usd_est": sentinel}, `field "cost_usd_est" has the wrong type`, sentinel},
		{"cost_source upper", map[string]any{"cost_source": "API"}, "cost_source must match", ""},
		{"cost_source 33 chars", map[string]any{"cost_source": long("a", 33)}, "cost_source must match", ""},
		{"cost_source space", map[string]any{"cost_source": "a b"}, "cost_source must match", ""},
		{"session_kind bad", map[string]any{"session_kind": "Bad Kind"}, "session_kind must match", ""},
		{"permission_mode bad", map[string]any{"permission_mode": "a b"}, "permission_mode must match", ""},
		{"model bad", map[string]any{"model": long("m", 65)}, "model must match", ""},
		{"version bad", map[string]any{"version": "1/2"}, "version must match", ""},
		{"machine upper", map[string]any{"machine": "Machine-A"}, "machine must match", ""},
		{"machine dot", map[string]any{"machine": "machine.a"}, "machine must match", ""},
		{"machine empty", map[string]any{"machine": ""}, "machine must match", ""},
		{"machine 64 chars", map[string]any{"machine": long("m", 64)}, "machine must match", ""},
		{"machine missing", map[string]any{"machine": nil}, "machine must match", ""},
		{"session_id space", map[string]any{"session_id": "a b " + sentinel}, "session_id must match", sentinel},
		{"session_id 129", map[string]any{"session_id": long("s", 129)}, "session_id must match", ""},
		{"session_id empty", map[string]any{"session_id": ""}, "session_id must match", ""},
		{"session_id slash", map[string]any{"session_id": "a/b"}, "session_id must match", ""},
		{"last_event_at missing", map[string]any{"last_event_at": nil}, "last_event_at is required", ""},
		{"last_event_at future", map[string]any{"last_event_at": time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)}, "last_event_at is more than 5 minutes in the future", ""},
		{"last_event_at before 2000", map[string]any{"last_event_at": "1999-12-31T23:59:59Z"}, "last_event_at is before 2000-01-01", ""},
		{"last_event_at not rfc3339", map[string]any{"last_event_at": "yesterday " + sentinel}, "last_event_at must be an RFC 3339 time", sentinel},
		{"last_event_at wrong type", map[string]any{"last_event_at": 5}, `field "last_event_at" has the wrong type`, ""},
		{"started_at future", map[string]any{"started_at": time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)}, "started_at is more than 5 minutes in the future", ""},
		{"started_at not rfc3339", map[string]any{"started_at": "soon"}, "started_at must be an RFC 3339 time", ""},
		{"observed_at not rfc3339", map[string]any{"observed_at": "yesterday"}, "observed_at must be an RFC 3339 time", ""},
		{"observed_at too old", map[string]any{"observed_at": time.Now().UTC().Add(-25 * time.Hour).Format(time.RFC3339)}, "observed_at is outside the accepted window", ""},
		{"observed_at too far ahead", map[string]any{"observed_at": time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)}, "observed_at is outside the accepted window", ""},
		{"seq negative", map[string]any{"seq": -1}, `field "seq" has the wrong type`, ""},
		{"seq fractional", map[string]any{"seq": 1.5}, `field "seq" has the wrong type`, ""},
		{"state wrong type", map[string]any{"state": 3}, `field "state" has the wrong type`, ""},
	}
	// Fields the design rejects, each one a 400 for the whole batch.
	for _, f := range []string{"prompt", "cwd", "path", "email", "transcript", "checked_at", "key", "payload"} {
		cases = append(cases, tc{"unknown field " + f, map[string]any{f: sentinel}, "records[1]: unknown field", sentinel})
	}
	// Every counter at both bounds and with a wrong type.
	for _, c := range (core.SessionUsage{}).Counters() {
		cases = append(cases,
			tc{c.Name + " negative", map[string]any{c.Name: -1}, c.Name + " must be from 0 to 1e12", ""},
			tc{c.Name + " over 1e12", map[string]any{c.Name: int64(1e12) + 1}, c.Name + " must be from 0 to 1e12", ""},
			tc{c.Name + " fractional", map[string]any{c.Name: 1.5}, `field "` + c.Name + `" has the wrong type`, ""},
			tc{c.Name + " string", map[string]any{c.Name: sentinel}, `field "` + c.Name + `" has the wrong type`, sentinel},
		)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newSessEnv(t, true, allowAll)
			// A valid first record: the whole batch must be refused.
			rr := e.post(batch(srec(map[string]any{"session_id": "ok-first"}), srec(c.over)))
			wantIdx := "records[1]"
			if rr.Code != 400 {
				t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
			}
			body := parseOut(t, rr).Error
			if !strings.Contains(body, c.want) {
				t.Errorf("error = %q, want it to contain %q", body, c.want)
			}
			if !strings.Contains(body, wantIdx) {
				t.Errorf("error = %q, want index %s", body, wantIdx)
			}
			if c.secret != "" && strings.Contains(rr.Body.String(), c.secret) {
				t.Errorf("error text repeats the request value: %s", rr.Body.String())
			}
			if n := len(e.sessions(t)); n != 0 || e.st.upserts() != 0 {
				t.Errorf("a rejected batch stored %d sessions (%d upserts)", n, e.st.upserts())
			}
		})
	}
}

func TestSessionIngestLimitsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name string
		over map[string]any
	}{
		{"name 80 runes", map[string]any{"name": strings.Repeat("é", 80)}},
		{"name empty", map[string]any{"name": ""}},
		{"repo 100 bytes", map[string]any{"repo": strings.Repeat("r", 100)}},
		{"worktree 100 bytes", map[string]any{"worktree": strings.Repeat("w", 100)}},
		{"machine 63 chars", map[string]any{"machine": "m" + strings.Repeat("a", 62)}},
		{"session_id 128 chars", map[string]any{"session_id": strings.Repeat("s", 128)}},
		{"cost 0", map[string]any{"cost_usd_est": 0}},
		{"cost 1e9", map[string]any{"cost_usd_est": 1e9}},
		{"counters 1e12", map[string]any{"tokens_in": int64(1e12), "compactions": int64(1e12)}},
		{"counters 0", map[string]any{"tokens_in": 0, "compactions": 0}},
		{"last_event_at 2000-01-01", map[string]any{"last_event_at": "2000-01-01T00:00:00Z"}},
		{"started_at 2000-01-01", map[string]any{"started_at": "2000-01-01T00:00:00Z"}},
		{"observed_at 23h ago", map[string]any{"observed_at": time.Now().UTC().Add(-23 * time.Hour).Format(time.RFC3339)}},
		{"seq zero", map[string]any{"seq": 0}},
		{"needs_you permission", map[string]any{"state": "needs_you", "waiting_for": "permission"}},
		{"empty session_kind and token fields", map[string]any{"session_kind": "", "model": "", "version": "", "permission_mode": "", "cost_source": ""}},
		{"unicode name with punctuation", map[string]any{"name": "fix: the <thing> & more"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSessEnv(t, true, allowAll)
			rr := e.post(batch(srec(tc.over)))
			if rr.Code != 200 || outcomes(t, rr) != "applied" {
				t.Fatalf("got %d %s", rr.Code, rr.Body.String())
			}
			e.one(t)
		})
	}
}

func TestSessionIngestMinimalAndFullRoundTrip(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	rr := e.post(batch(srec(nil)))
	b := parseOut(t, rr)
	if rr.Code != 200 || len(b.Results) != 1 || b.Results[0].Outcome != "applied" || b.Results[0].Key != "claude.machine-a.sessions" || b.Results[0].CheckedAt == "" {
		t.Fatalf("minimal: %d %s", rr.Code, rr.Body.String())
	}
	got := e.one(t)
	if got.Machine != "machine-a" || got.SessionID != "sess-1" || got.State != "working" || !got.LastEventAt.Equal(t0) {
		t.Errorf("stored = %+v", got)
	}
	if got.CostSource != "" || got.StartedAt != nil || got.Name != "" {
		t.Errorf("absent optional fields not empty: %+v", got)
	}
	for _, c := range got.Usage.Counters() {
		if c.Value == nil || *c.Value != 0 {
			t.Errorf("absent counter %s reads %v, want 0", c.Name, c.Value)
		}
	}
	if got.Usage.CostUSDEst == nil || *got.Usage.CostUSDEst != 0 {
		t.Errorf("absent cost reads %v, want 0", got.Usage.CostUSDEst)
	}
	if got.UpdatedAt.IsZero() {
		t.Error("updated_at not stamped")
	}
	// checked_at in the response is a server time.
	if ca, err := time.Parse(time.RFC3339Nano, b.Results[0].CheckedAt); err != nil || time.Since(ca) > time.Minute || time.Until(ca) > time.Minute {
		t.Errorf("checked_at = %q (%v)", b.Results[0].CheckedAt, err)
	}

	// A full record, then a partial one: absent counters and cost_source keep
	// the stored value; an absent name clears it.
	obsAt := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	full := srec(map[string]any{
		"session_id": "sess-2", "seq": 1767225600001, "observed_at": obsAt,
		"session_kind": "interactive", "state": "needs_you", "waiting_for": "permission",
		"permission_mode": "default", "model": "model-x", "version": "1.2.3",
		"name": "example", "repo": "example-repo", "worktree": "wt-1",
		"started_at": ts(-time.Hour), "cost_usd_est": 1.25, "cost_source": "subscription",
		"tokens_in": 10, "tokens_out": 20, "tokens_cache_read": 30, "tokens_cache_creation": 40,
		"api_errors": 1, "retries_exhausted": 2, "tool_failures": 3, "permission_prompts": 4,
		"subagents_running": 5, "subagents_done": 6, "workflow_runs": 7, "compactions": 8,
	})
	rr = e.post(batch(full))
	b = parseOut(t, rr)
	if rr.Code != 200 || b.Results[0].Outcome != "applied" || b.Results[0].ObservedAt != obsAt {
		t.Fatalf("full: %d %s", rr.Code, rr.Body.String())
	}
	var s2 core.AgentSession
	for _, s := range e.sessions(t) {
		if s.SessionID == "sess-2" {
			s2 = s
		}
	}
	if s2.SessionKind != "interactive" || s2.State != "needs_you" || s2.WaitingFor != "permission" || s2.PermissionMode != "default" ||
		s2.Model != "model-x" || s2.Version != "1.2.3" || s2.Name != "example" || s2.Repo != "example-repo" || s2.Worktree != "wt-1" ||
		s2.CostSource != "subscription" || s2.StartedAt == nil || !s2.StartedAt.Equal(t0.Add(-time.Hour)) {
		t.Errorf("full record stored = %+v", s2)
	}
	want := map[string]int64{"tokens_in": 10, "tokens_out": 20, "tokens_cache_read": 30, "tokens_cache_creation": 40,
		"api_errors": 1, "retries_exhausted": 2, "tool_failures": 3, "permission_prompts": 4,
		"subagents_running": 5, "subagents_done": 6, "workflow_runs": 7, "compactions": 8}
	for _, c := range s2.Usage.Counters() {
		if c.Value == nil || *c.Value != want[c.Name] {
			t.Errorf("counter %s = %v, want %d", c.Name, c.Value, want[c.Name])
		}
	}
	if s2.Usage.CostUSDEst == nil || *s2.Usage.CostUSDEst != 1.25 {
		t.Errorf("cost = %v", s2.Usage.CostUSDEst)
	}

	partial := srec(map[string]any{"session_id": "sess-2", "state": "working", "last_event_at": ts(time.Second)})
	if rr := e.post(batch(partial)); rr.Code != 200 || outcomes(t, rr) != "applied" {
		t.Fatalf("partial: %d %s", rr.Code, rr.Body.String())
	}
	for _, s := range e.sessions(t) {
		if s.SessionID != "sess-2" {
			continue
		}
		if s.State != "working" || s.Name != "" || s.CostSource != "subscription" || *s.Usage.TokensIn != 10 || *s.Usage.CostUSDEst != 1.25 {
			t.Errorf("after partial: %+v", s)
		}
	}
}

func TestSessionIngestSeqAndStoreGuards(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	post := func(over map[string]any) string {
		t.Helper()
		rr := e.post(batch(srec(over)))
		if rr.Code != 200 {
			t.Fatalf("got %d %s", rr.Code, rr.Body.String())
		}
		return outcomes(t, rr)
	}
	if got := post(map[string]any{"seq": 10}); got != "applied" {
		t.Fatalf("first = %s", got)
	}
	calls := e.st.upserts()
	if got := post(map[string]any{"seq": 10}); got != "duplicate" {
		t.Errorf("repeated seq = %s", got)
	}
	if got := post(map[string]any{"seq": 9, "last_event_at": ts(time.Second)}); got != "duplicate" {
		t.Errorf("lower seq = %s", got)
	}
	if e.st.upserts() != calls {
		t.Errorf("a seq duplicate reached the store (%d upserts, want %d)", e.st.upserts(), calls)
	}
	if e.one(t).LastEventAt.Equal(t0.Add(time.Second)) {
		t.Error("a seq duplicate wrote")
	}
	if got := post(map[string]any{"seq": 10, "session_id": "sess-other"}); got != "applied" {
		t.Errorf("same seq, other session = %s", got)
	}
	if got := post(map[string]any{"seq": 10, "machine": "machine-b"}); got != "applied" {
		t.Errorf("same seq, same id, other machine = %s", got)
	}
	if got := post(map[string]any{"seq": 11, "last_event_at": ts(2 * time.Second)}); got != "applied" {
		t.Errorf("higher seq = %s", got)
	}

	// Older last_event_at without seq is a store no-op, reported as duplicate.
	if got := post(map[string]any{"last_event_at": ts(-time.Hour)}); got != "duplicate" {
		t.Errorf("stale = %s", got)
	}
	// A stale record with a fresh seq is also a no-op, and not a 4xx.
	if got := post(map[string]any{"seq": 12, "last_event_at": ts(-time.Hour)}); got != "duplicate" {
		t.Errorf("stale with seq = %s", got)
	}
	for _, s := range e.sessions(t) {
		if s.SessionID == "sess-1" && s.Machine == "machine-a" && !s.LastEventAt.Equal(t0.Add(2*time.Second)) {
			t.Errorf("a stale record changed last_event_at to %v", s.LastEventAt)
		}
	}

	// gone is sticky at an equal last_event_at.
	if got := post(map[string]any{"session_id": "sess-g", "state": "gone"}); got != "applied" {
		t.Fatal(got)
	}
	if got := post(map[string]any{"session_id": "sess-g", "state": "working"}); got != "duplicate" {
		t.Errorf("working after gone at equal time = %s", got)
	}
	for _, s := range e.sessions(t) {
		if s.SessionID == "sess-g" && s.State != "gone" {
			t.Errorf("gone session became %s", s.State)
		}
	}
	// A later record does move it.
	if got := post(map[string]any{"session_id": "sess-g", "state": "working", "last_event_at": ts(time.Second)}); got != "applied" {
		t.Errorf("later working after gone = %s", got)
	}

	// started_at: a stale record is dropped whole, so it never moves
	// started_at; a newer one keeps the earliest value it has seen.
	post(map[string]any{"session_id": "sess-s", "started_at": ts(-time.Minute)})
	post(map[string]any{"session_id": "sess-s", "started_at": ts(-time.Hour), "last_event_at": ts(-time.Hour)}) // stale: dropped whole
	post(map[string]any{"session_id": "sess-s", "started_at": ts(-time.Second), "last_event_at": ts(time.Second)})
	for _, s := range e.sessions(t) {
		if s.SessionID == "sess-s" && (s.StartedAt == nil || !s.StartedAt.Equal(t0.Add(-time.Minute))) {
			t.Errorf("started_at = %v, want %v (a stale record must not converge it)", s.StartedAt, t0.Add(-time.Minute))
		}
	}

	m := e.metrics(t)
	for _, want := range []string{
		`console_ingest_session_noop_total{reason="seq"} 2`,
		`console_ingest_session_noop_total{reason="stale"} 4`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics missing %s:\n%s", want, grepLines(m, "console_ingest"))
		}
	}
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func TestSessionIngestStoreFailureRollsBackSeq(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.st.failNext = 1
	rr := e.post(batch(
		srec(map[string]any{"session_id": "s1", "seq": 5}),
		srec(map[string]any{"session_id": "s2", "seq": 5}),
	))
	if rr.Code != 500 {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	b := parseOut(t, rr)
	if outcomes(t, rr) != "failed,not_attempted" || b.Error == "" {
		t.Errorf("outcomes = %s, error %q", outcomes(t, rr), b.Error)
	}
	if strings.Contains(rr.Body.String(), "violates") {
		t.Errorf("store error text leaked to the client: %s", rr.Body.String())
	}
	if len(e.sessions(t)) != 0 {
		t.Error("a failed write stored a row")
	}
	// The replay applies both: the failed item's seq mark was released.
	rr = e.post(batch(
		srec(map[string]any{"session_id": "s1", "seq": 5}),
		srec(map[string]any{"session_id": "s2", "seq": 5}),
	))
	if rr.Code != 200 || outcomes(t, rr) != "applied,applied" {
		t.Fatalf("replay = %d %s", rr.Code, rr.Body.String())
	}
	// And now they are duplicates.
	if rr := e.post(batch(srec(map[string]any{"session_id": "s1", "seq": 5}))); outcomes(t, rr) != "duplicate" {
		t.Errorf("after replay = %s", rr.Body.String())
	}
	if !strings.Contains(e.metrics(t), `console_ingest_records_total{outcome="rejected"} 2`) {
		t.Errorf("rejected metric missing:\n%s", grepLines(e.metrics(t), "console_ingest"))
	}
}

func TestSessionIngestMixedBatchAndComponentExistence(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	// No component is named claude.machine-a.sessions, and none is needed.
	rr := e.post(batch(
		srec(nil),
		rec("claude.machine-a.heartbeat", 1, `"message":"ok"`),
		srec(map[string]any{"session_id": "sess-2", "machine": "machine-b"}),
	))
	if rr.Code != 200 || outcomes(t, rr) != "applied,applied,applied" {
		t.Fatalf("mixed = %d %s", rr.Code, rr.Body.String())
	}
	if n := len(e.sessions(t)); n != 2 {
		t.Errorf("stored %d sessions, want 2", n)
	}
	if e.checks(t, "claude.machine-a.heartbeat") != 1 {
		t.Error("result item not stored")
	}
	b := parseOut(t, rr)
	if b.Results[0].Key != "claude.machine-a.sessions" || b.Results[1].Key != "claude.machine-a.heartbeat" {
		t.Errorf("keys = %+v", b.Results)
	}

	// A result item with a missing component still 404s the whole batch, and
	// the session item before it is not applied.
	e2 := newSessEnv(t, true, allowAll)
	rr = e2.post(batch(srec(nil), rec("claude.machine-a.nope", 1, "")))
	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "claude.machine-a.nope") {
		t.Fatalf("missing component = %d %s", rr.Code, rr.Body.String())
	}
	if len(e2.sessions(t)) != 0 || e2.st.upserts() != 0 {
		t.Error("a 404 batch applied a session")
	}
	// A pure session batch with no components at all is fine.
	if rr := e2.post(batch(srec(nil))); rr.Code != 200 {
		t.Errorf("session-only batch = %d %s", rr.Code, rr.Body.String())
	}
}

func TestSessionIngestUnsupportedStore501(t *testing.T) {
	e := newSessEnv(t, false, allowAll)
	rr := e.post(batch(rec("claude.machine-a.heartbeat", 1, ""), srec(nil)))
	if rr.Code != 501 || !strings.Contains(rr.Body.String(), "session ingest is not supported by this store") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if e.checks(t, "claude.machine-a.heartbeat") != 0 {
		t.Error("a 501 batch applied the result item")
	}
	if !strings.Contains(e.logs.String(), "status=501") {
		t.Errorf("501 not logged:\n%s", e.logs.String())
	}
	// A result-only batch still works without a session store.
	if rr := e.post(batch(rec("claude.machine-a.heartbeat", 1, ""))); rr.Code != 200 {
		t.Errorf("result-only batch = %d %s", rr.Code, rr.Body.String())
	}
	// Validation comes first: a bad session item is a 400, not a 501.
	if rr := e.post(batch(srec(map[string]any{"state": "x"}))); rr.Code != 400 {
		t.Errorf("bad session on unsupported store = %d", rr.Code)
	}
}

func TestSessionIngestAuthorizerStub(t *testing.T) {
	var seen []string
	e := newSessEnv(t, true, func(_ context.Context, _ auth.Principal, key string) error {
		seen = append(seen, key)
		if strings.HasPrefix(key, "claude.machine-a.") {
			return nil
		}
		return errors.New("no")
	})
	if rr := e.post(batch(srec(nil))); rr.Code != 200 {
		t.Fatalf("machine-a = %d %s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(seen, []string{"claude.machine-a.sessions"}) {
		t.Errorf("authorizer saw %v, want exactly [claude.machine-a.sessions]", seen)
	}
	seen = nil
	rr := e.post(batch(srec(map[string]any{"session_id": "x"}), srec(map[string]any{"machine": "machine-b"})))
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), "records[1]") || !strings.Contains(rr.Body.String(), "claude.machine-b.sessions") {
		t.Fatalf("machine-b = %d %s", rr.Code, rr.Body.String())
	}
	if n := len(e.sessions(t)); n != 1 {
		t.Errorf("a refused batch stored sessions: %d (want only the earlier batch's 1)", n)
	}
	// The key cannot be supplied by the client.
	if rr := e.post(batch(srec(map[string]any{"key": "claude.machine-a.sessions", "machine": "machine-b"}))); rr.Code != 400 {
		t.Errorf("client-supplied key = %d, want 400", rr.Code)
	}
}

func TestSessionIngestRealAuthorizer(t *testing.T) {
	e := newSessEnv(t, true, nil) // the real default authorizer
	keys := map[string]string{
		"allowed":       e.mint(t, "k-allowed", "ingest", []string{"claude.machine-a.*"}),
		"exact":         e.mint(t, "k-exact", "ingest", []string{"claude.machine-a.sessions", "claude.machine-a.heartbeat"}),
		"other":         e.mint(t, "k-other", "ingest", []string{"claude.machine-b.*"}),
		"emptyIngest":   e.mint(t, "k-empty", "ingest", nil),
		"heartbeatOnly": e.mint(t, "k-hb", "ingest", []string{"claude.machine-a.heartbeat"}),
		"writeFree":     e.mint(t, "k-write", "write", nil),
		"writeLimited":  e.mint(t, "k-writel", "write", []string{"claude.machine-a.*"}),
	}
	post := func(key string, recs ...string) *httptest.ResponseRecorder {
		return e.req("POST", "/api/ingest", batch(recs...), keys[key])
	}
	stored := func() int { return len(e.sessions(t)) }

	// Denied: nothing stored, 403 names the virtual key and the index.
	for _, key := range []string{"other", "emptyIngest", "heartbeatOnly"} {
		rr := post(key, srec(nil))
		if rr.Code != 403 || !strings.Contains(rr.Body.String(), "claude.machine-a.sessions") || !strings.Contains(rr.Body.String(), "records[0]") {
			t.Errorf("%s: %d %s, want 403", key, rr.Code, rr.Body.String())
		}
		if stored() != 0 || e.st.upserts() != 0 {
			t.Fatalf("%s: a 403 stored a session", key)
		}
	}
	// A limited write key is denied another machine.
	if rr := post("writeLimited", srec(map[string]any{"machine": "machine-b"})); rr.Code != 403 || stored() != 0 {
		t.Errorf("writeLimited machine-b = %d, stored %d", rr.Code, stored())
	}
	// A mixed batch with one denied item stores nothing, even the allowed items.
	rr := post("allowed", srec(nil), rec("claude.machine-a.heartbeat", 1, ""), srec(map[string]any{"machine": "machine-b", "session_id": "z"}))
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), "records[2]") {
		t.Fatalf("mixed denied = %d %s", rr.Code, rr.Body.String())
	}
	if stored() != 0 || e.checks(t, "claude.machine-a.heartbeat") != 0 {
		t.Error("a 403 batch stored something")
	}

	// Allowed.
	for _, key := range []string{"allowed", "exact"} {
		rr := post(key, srec(map[string]any{"session_id": key}), rec("claude.machine-a.heartbeat", 1, ""))
		if rr.Code != 200 || outcomes(t, rr) != "applied,applied" {
			t.Errorf("%s: %d %s", key, rr.Code, rr.Body.String())
		}
	}
	// A write key with no list is unrestricted on ingest (documented).
	if rr := post("writeFree", srec(map[string]any{"machine": "machine-b", "session_id": "w"})); rr.Code != 200 {
		t.Errorf("writeFree = %d %s", rr.Code, rr.Body.String())
	}
	if rr := post("writeLimited", srec(map[string]any{"session_id": "wl"})); rr.Code != 200 {
		t.Errorf("writeLimited machine-a = %d %s", rr.Code, rr.Body.String())
	}
	if stored() != 4 {
		t.Errorf("stored %d sessions, want 4", stored())
	}
	// The env-defined ingest token has no key id, so the default authorizer
	// denies it (fails closed).
	if rr := e.post(batch(srec(map[string]any{"session_id": "env"}))); rr.Code != 403 {
		t.Errorf("env ingest token = %d, want 403", rr.Code)
	}
}

func TestSessionIngestNothingLeaks(t *testing.T) {
	sentinels := []string{sntlName, sntlRepo, sntlWT, sntlSID}
	e := newSessEnv(t, true, func(_ context.Context, _ auth.Principal, key string) error {
		if key == "claude.machine-b.sessions" {
			return errors.New("denied " + sntlSID)
		}
		return nil
	})
	var bodies []string
	over := func(extra map[string]any) string {
		m := map[string]any{"name": sntlName, "repo": sntlRepo, "worktree": sntlWT, "session_id": sntlSID}
		for k, v := range extra {
			m[k] = v
		}
		return srec(m)
	}
	do := func(code int, recs ...string) {
		t.Helper()
		rr := e.post(batch(recs...))
		bodies = append(bodies, rr.Body.String())
		if rr.Code != code {
			t.Fatalf("got %d, want %d: %s", rr.Code, code, rr.Body.String())
		}
	}
	do(200, over(map[string]any{"seq": 1}))                        // success
	do(200, over(map[string]any{"seq": 1}))                        // duplicate (seq)
	do(200, over(map[string]any{"last_event_at": ts(-time.Hour)})) // duplicate (stale)
	do(400, over(map[string]any{"state": "nope"}))                 // 400
	do(400, over(map[string]any{"prompt": sntlName}))              // 400 unknown field
	do(400, over(map[string]any{"cost_usd_est": sntlName}))        // 400 wrong type
	do(403, over(map[string]any{"machine": "machine-b"}))          // 403
	e.st.failNext = 1
	do(500, over(map[string]any{"last_event_at": ts(time.Second), "seq": 2})) // store error carrying the row

	all := strings.Join(bodies, "\n") + "\n" + e.logs.String() + "\n" + e.metrics(t)
	for _, s := range sentinels {
		if strings.Contains(all, s) {
			t.Errorf("sentinel %q leaked into logs, responses or metrics:\n%s", s, e.logs.String())
		}
	}
	// The store error is logged as a class, not its text.
	if !strings.Contains(e.logs.String(), "ingest store error") || !strings.Contains(e.logs.String(), "class=store") || strings.Contains(e.logs.String(), "violates") {
		t.Errorf("store error log line wrong:\n%s", e.logs.String())
	}
	// No metric carries a machine, session or name label.
	for _, l := range strings.Split(e.metrics(t), "\n") {
		if strings.HasPrefix(l, "console_ingest_session_noop_total") && !strings.Contains(l, `{reason="`) {
			t.Errorf("unexpected labels: %s", l)
		}
		if strings.Contains(l, "machine-") {
			t.Errorf("metric line carries a machine: %s", l)
		}
	}
}

func TestSessionRecordFieldAllowList(t *testing.T) {
	golden := []string{
		"api_errors", "compactions", "cost_source", "cost_usd_est", "kind", "last_event_at", "machine",
		"model", "name", "observed_at", "permission_mode", "permission_prompts", "repo", "retries_exhausted",
		"seq", "session_id", "session_kind", "started_at", "state", "subagents_done", "subagents_running",
		"tokens_cache_creation", "tokens_cache_read", "tokens_in", "tokens_out", "tool_failures",
		"version", "waiting_for", "workflow_runs", "worktree",
	}
	var got []string
	rt := reflect.TypeOf(sessionRecord{})
	for i := 0; i < rt.NumField(); i++ {
		if tag := rt.Field(i).Tag.Get("json"); tag != "" {
			got = append(got, strings.Split(tag, ",")[0])
		}
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, golden) {
		t.Errorf("sessionRecord JSON fields changed (review for privacy before updating the golden):\n got  %v\n want %v", got, golden)
	}
	set := make([]string, 0, len(sessionFieldNames))
	for k := range sessionFieldNames {
		set = append(set, k)
	}
	sort.Strings(set)
	if !reflect.DeepEqual(set, golden) {
		t.Errorf("sessionFieldNames differs from the golden:\n got  %v\n want %v", set, golden)
	}
	// The wire contract has no field for a prompt, path, email or transcript.
	for _, banned := range []string{"prompt", "cwd", "path", "email", "transcript", "text", "content"} {
		if sessionFieldNames[banned] {
			t.Errorf("sessionFieldNames contains %q", banned)
		}
	}
}

func TestSessionRecordMaximumSizeUnderPerRecordCap(t *testing.T) {
	m := map[string]any{
		"kind": "session", "seq": uint64(1<<63 + 1<<62), "observed_at": "2026-12-31T00:00:00.123456789Z",
		"machine": "m" + strings.Repeat("a", 62), "session_id": strings.Repeat("s", 128),
		"session_kind": strings.Repeat("k", 32), "state": "needs_you", "waiting_for": "permission",
		"permission_mode": strings.Repeat("p", 64), "model": strings.Repeat("m", 64), "version": strings.Repeat("v", 64),
		"name": strings.Repeat("\U0001F600", 80), "repo": strings.Repeat("r", 100), "worktree": strings.Repeat("w", 100),
		"started_at": "2026-12-31T00:00:00.123456789Z", "last_event_at": "2026-12-31T00:00:00.123456789Z",
		"cost_usd_est": 999999999.999999, "cost_source": strings.Repeat("c", 32),
	}
	for _, c := range (core.SessionUsage{}).Counters() {
		m[c.Name] = int64(1e12)
	}
	b, _ := json.Marshal(m)
	if len(b) >= ingestPerRecordBytes {
		t.Errorf("maximum-size session record is %d bytes, want < %d", len(b), ingestPerRecordBytes)
	}
	t.Logf("maximum-size session record: %d bytes", len(b))
	// The maximum record is itself valid.
	e := newSessEnv(t, true, allowAll)
	m["state"] = "needs_you"
	m["observed_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	m["started_at"] = t0.Format(time.RFC3339Nano)
	m["last_event_at"] = t0.Format(time.RFC3339Nano)
	b, _ = json.Marshal(m)
	if rr := e.post(`{"records":[` + string(b) + `]}`); rr.Code != 200 {
		t.Fatalf("maximum record = %d %s", rr.Code, rr.Body.String())
	}
	// A batch of maximum-size records fits the body cap.
	var recs []string
	for i := 0; i < 100; i++ {
		m["session_id"] = fmt.Sprintf("%0128d", i)
		b, _ = json.Marshal(m)
		recs = append(recs, string(b))
	}
	if rr := e.post(`{"records":[` + strings.Join(recs, ",") + `]}`); rr.Code != 200 {
		t.Errorf("batch of 100 maximum records = %d %s", rr.Code, rr.Body.String()[:min(200, rr.Body.Len())])
	}
}

func TestSessionSeqsReserveRollbackSweep(t *testing.T) {
	q := newSessionSeqs()
	now := time.Now()
	ok, rb := q.reserve("m", "s", 5, now)
	if !ok {
		t.Fatal("first reserve refused")
	}
	if ok, _ := q.reserve("m", "s", 5, now); ok {
		t.Error("equal seq reserved")
	}
	if ok, _ := q.reserve("m", "s", 4, now); ok {
		t.Error("lower seq reserved")
	}
	rb()
	if ok, _ := q.reserve("m", "s", 5, now); !ok {
		t.Error("seq not released after rollback")
	}
	// Rollback restores the previous mark, not zero.
	ok, rb = q.reserve("m", "s", 9, now)
	if !ok {
		t.Fatal()
	}
	rb()
	if ok, _ := q.reserve("m", "s", 6, now); !ok {
		t.Error("rollback did not restore the previous mark")
	}
	if ok, _ := q.reserve("m", "s", 6, now); ok {
		t.Error("restored mark lost")
	}
	// A rollback after a newer reserve does not clobber it.
	ok, rbOld := q.reserve("m", "t", 1, now)
	_ = ok
	q.reserve("m", "t", 2, now)
	rbOld()
	if ok, _ := q.reserve("m", "t", 2, now); ok {
		t.Error("stale rollback clobbered a newer mark")
	}

	// Idle sweep: entries untouched for over 48 h go on the next reserve.
	q = newSessionSeqs()
	old := now.Add(-49 * time.Hour)
	for i := 0; i < 100; i++ {
		q.reserve("m", fmt.Sprintf("old-%d", i), 1, old)
	}
	q.reserve("m", "fresh", 1, now)
	if len(q.m) != 1 || q.lru.Len() != 1 {
		t.Errorf("idle entries not swept: %d entries", len(q.m))
	}
	if ok, _ := q.reserve("m", "fresh", 1, now); ok {
		t.Error("fresh entry swept")
	}
}

func TestSessionSeqsBoundedUnderChurn(t *testing.T) {
	q := newSessionSeqs()
	now := time.Now()
	n := sessionSeqMax*2 + 1000
	start := time.Now()
	for i := 0; i < n; i++ {
		q.reserve("m", fmt.Sprintf("s-%d", i), 1, now)
		if len(q.m) > sessionSeqMax {
			t.Fatalf("table grew to %d, cap %d", len(q.m), sessionSeqMax)
		}
	}
	el := time.Since(start)
	if len(q.m) != sessionSeqMax || q.lru.Len() != sessionSeqMax {
		t.Errorf("size = %d/%d, want %d", len(q.m), q.lru.Len(), sessionSeqMax)
	}
	// The old per-insert scan cost about 1 ms at 100k entries. Measured cost is
	// under 1 us plain and under 20 us with -race on a loaded machine; 250 us
	// leaves room for slow CI runners and still catches the old scan.
	if per := el / time.Duration(n); per > 250*time.Microsecond {
		t.Errorf("%v per insert, want well under 250us", per)
	}
	// LRU: the newest entries survive, the oldest were evicted.
	if ok, _ := q.reserve("m", fmt.Sprintf("s-%d", n-1), 1, now); ok {
		t.Error("newest entry evicted")
	}
	if ok, _ := q.reserve("m", "s-0", 1, now); !ok {
		t.Error("oldest entry survived past the cap")
	}
	// A touched entry is not the eviction victim.
	q = newSessionSeqs()
	q.reserve("m", "keep", 1, now)
	for i := 0; i < sessionSeqMax-1; i++ {
		q.reserve("m", fmt.Sprintf("f-%d", i), 1, now)
	}
	q.reserve("m", "keep", 1, now) // duplicate touch
	q.reserve("m", "overflow", 1, now)
	if ok, _ := q.reserve("m", "keep", 1, now); ok {
		t.Error("recently used entry evicted")
	}
	// Rollback of an evicted reservation does not disturb the table.
	q = newSessionSeqs()
	_, rb := q.reserve("m", "gone", 1, now)
	for i := 0; i < sessionSeqMax; i++ {
		q.reserve("m", fmt.Sprintf("x-%d", i), 1, now)
	}
	rb()
	if len(q.m) != sessionSeqMax || q.lru.Len() != sessionSeqMax {
		t.Errorf("rollback of evicted entry changed size: %d/%d", len(q.m), q.lru.Len())
	}
}

func BenchmarkSessionSeqsReserveNew(b *testing.B) {
	q := newSessionSeqs()
	now := time.Now()
	ids := make([]string, b.N)
	for i := range ids {
		ids[i] = fmt.Sprintf("s-%d", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q.reserve("m", ids[i], 1, now)
	}
}

func TestSessionSeqsConcurrentReserve(t *testing.T) {
	q := newSessionSeqs()
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := q.reserve("m", "s", 7, time.Now()); ok {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Errorf("%d reservations won, want 1", won)
	}
}
