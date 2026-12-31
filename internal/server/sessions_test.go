package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

var sessBase = time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

func sessRow(machine, id, state string, at time.Time) core.AgentSession {
	return core.AgentSession{Machine: machine, SessionID: id, State: state, LastEventAt: at}
}

func (e *sessEnv) seed(t *testing.T, rows ...core.AgentSession) {
	t.Helper()
	for _, r := range rows {
		if _, err := e.st.UpsertSession(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *sessEnv) readKey(t *testing.T) string { return e.mint(t, "reader", "read", nil) }

type listBody struct {
	Sessions    []core.AgentSession `json:"sessions"`
	Count       int                 `json:"count"`
	Truncated   bool                `json:"truncated"`
	GeneratedAt time.Time           `json:"generated_at"`
}

func (e *sessEnv) list(t *testing.T, tok, query string, wantCode int) (listBody, string) {
	t.Helper()
	rr := e.req("GET", "/api/sessions"+query, "", tok)
	if rr.Code != wantCode {
		t.Fatalf("GET /api/sessions%s = %d %s, want %d", query, rr.Code, rr.Body.String(), wantCode)
	}
	var lb listBody
	if wantCode == 200 {
		if err := json.Unmarshal(rr.Body.Bytes(), &lb); err != nil {
			t.Fatal(err)
		}
	}
	return lb, rr.Body.String()
}

func order(ss []core.AgentSession) string {
	var out []string
	for _, s := range ss {
		out = append(out, s.Machine+"/"+s.SessionID)
	}
	return strings.Join(out, " ")
}

func seedFour(e *sessEnv, t *testing.T) {
	e.seed(t,
		sessRow("machine-a", "s1", core.SessionWorking, sessBase.Add(1*time.Second)),
		sessRow("machine-a", "s2", core.SessionGone, sessBase.Add(2*time.Second)),
		sessRow("machine-b", "s1", core.SessionNeedsYou, sessBase.Add(3*time.Second)),
		sessRow("machine-b", "s2", core.SessionYourTurn, sessBase.Add(4*time.Second)),
	)
}

func TestSessionsFiltersAndOrder(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	tok := e.readKey(t)
	seedFour(e, t)
	for _, tc := range []struct{ q, want string }{
		{"", "machine-b/s2 machine-b/s1 machine-a/s2 machine-a/s1"},
		{"?order=newest", "machine-b/s2 machine-b/s1 machine-a/s2 machine-a/s1"},
		{"?order=oldest", "machine-a/s1 machine-a/s2 machine-b/s1 machine-b/s2"},
		{"?machine=machine-a", "machine-a/s2 machine-a/s1"},
		{"?state=needs_you", "machine-b/s1"},
		{"?state=needs_you,your_turn", "machine-b/s2 machine-b/s1"},
		{"?state=needs_you,your_turn&order=oldest", "machine-b/s1 machine-b/s2"},
		{"?state=working,your_turn,needs_you,failed,stopped,gone", "machine-b/s2 machine-b/s1 machine-a/s2 machine-a/s1"},
		{"?machine=machine-b&state=your_turn", "machine-b/s2"},
		{"?machine=machine-c", ""},
		{"?state=failed", ""},
		{"?limit=2", "machine-b/s2 machine-b/s1"},
	} {
		lb, _ := e.list(t, tok, tc.q, 200)
		if got := order(lb.Sessions); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.q, got, tc.want)
		}
		if lb.Count != len(lb.Sessions) {
			t.Errorf("%q: count %d != %d rows", tc.q, lb.Count, len(lb.Sessions))
		}
	}
}

func TestSessionsOrderTieBreak(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	tok := e.readKey(t)
	for _, k := range [][2]string{{"machine-b", "s2"}, {"machine-a", "s2"}, {"machine-a", "s1"}, {"machine-b", "s1"}} {
		e.seed(t, sessRow(k[0], k[1], core.SessionWorking, sessBase))
	}
	want := "machine-a/s1 machine-a/s2 machine-b/s1 machine-b/s2"
	for _, q := range []string{"", "?order=oldest"} {
		lb, _ := e.list(t, tok, q, 200)
		if got := order(lb.Sessions); got != want {
			t.Errorf("%q: got %q, want %q", q, got, want)
		}
	}
}

func TestSessionsLimitAndTruncated(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	tok := e.readKey(t)
	for i := 0; i < 101; i++ {
		e.seed(t, sessRow("machine-a", fmt.Sprintf("s%03d", i), core.SessionWorking, sessBase.Add(time.Duration(i)*time.Second)))
	}
	lb, _ := e.list(t, tok, "", 200)
	if lb.Count != 100 || !lb.Truncated || lb.Sessions[0].SessionID != "s100" {
		t.Errorf("default limit: count %d truncated %v first %s", lb.Count, lb.Truncated, lb.Sessions[0].SessionID)
	}
	lb, _ = e.list(t, tok, "?limit=101", 200)
	if lb.Count != 101 || lb.Truncated {
		t.Errorf("limit equal to rows: count %d truncated %v", lb.Count, lb.Truncated)
	}
	lb, _ = e.list(t, tok, "?limit=500", 200)
	if lb.Count != 101 || lb.Truncated {
		t.Errorf("limit=500: count %d truncated %v", lb.Count, lb.Truncated)
	}
	lb, _ = e.list(t, tok, "?limit=1&order=oldest", 200)
	if lb.Count != 1 || !lb.Truncated || lb.Sessions[0].SessionID != "s000" {
		t.Errorf("limit=1 oldest: %+v", lb)
	}
	lb, _ = e.list(t, tok, "?limit=100&machine=machine-a&state=working", 200)
	if lb.Count != 100 || !lb.Truncated {
		t.Errorf("limit=100 filtered: count %d truncated %v", lb.Count, lb.Truncated)
	}
}

func TestSessionsBadQuery(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	tok := e.readKey(t)
	const secret = "SNTL-query-9c1d"
	for _, q := range []string{
		"?limit=501", "?limit=0", "?limit=-1", "?limit=abc", "?limit=%2B5", "?limit=", "?limit=1.5",
		"?machine=Bad_Name", "?machine=", "?machine=" + secret,
		"?state=bogus", "?state=", "?state=working,", "?state=,working", "?state=working,working",
		"?state=working,bogus", "?state=" + secret, "?state=working%20", "?state=Working",
		"?order=sideways", "?order=", "?order=" + secret,
		"?unknown=1", "?" + secret + "=1", "?machine=machine-a&machine=machine-b",
		"?limit=1&limit=2", "?state=working&state=gone", "?order=newest&order=oldest",
		"?limit=%zz",
	} {
		_, body := e.list(t, tok, q, 400)
		if strings.Contains(body, secret) {
			t.Errorf("%q: error body echoes the value: %s", q, body)
		}
		var eb struct{ Error string }
		if json.Unmarshal([]byte(body), &eb) != nil || eb.Error == "" {
			t.Errorf("%q: body is not an error envelope: %s", q, body)
		}
	}
	_, body := e.list(t, tok, "?state=bogus", 400)
	if want := `{"error":"state must be one or more of: working, your_turn, needs_you, failed, stopped, gone"}`; strings.TrimSpace(body) != want {
		t.Errorf("state error body = %s", body)
	}
	if strings.Contains(e.logs.String(), secret) {
		t.Error("a query value reached the log")
	}
}

func TestSessionsEmptyIsArray(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	tok := e.readKey(t)
	lb, body := e.list(t, tok, "", 200)
	if lb.Count != 0 || lb.Truncated || !strings.Contains(body, `"sessions":[]`) {
		t.Errorf("empty store: %s", body)
	}
	if lb.GeneratedAt.IsZero() || time.Since(lb.GeneratedAt) > time.Minute {
		t.Errorf("generated_at = %v", lb.GeneratedAt)
	}
}

func TestSessionsNoSessionStoreIs501BeforeParsing(t *testing.T) {
	e := newSessEnv(t, false, allowAll)
	tok := e.readKey(t)
	for _, q := range []string{"", "?limit=abc", "?bogus=1"} {
		rr := e.req("GET", "/api/sessions"+q, "", tok)
		if rr.Code != 501 {
			t.Fatalf("%q: = %d, want 501", q, rr.Code)
		}
		if want := `{"error":"sessions are not available on this storage backend"}`; strings.TrimSpace(rr.Body.String()) != want {
			t.Errorf("501 body = %s", rr.Body.String())
		}
	}
}

func TestSessionsHeadersAndGolden(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	tok := e.readKey(t)
	started := sessBase
	cost, n := 1.25, int64(7)
	one := int64(1)
	e.seed(t, core.AgentSession{
		Machine: "machine-a", SessionID: "00000000-0000-4000-8000-000000000001",
		SessionKind: "interactive", State: core.SessionNeedsYou, WaitingFor: "permission",
		PermissionMode: "default", Model: "model-x", Version: "1.2.3",
		Name: "example", Repo: "example-repo", Worktree: "wt-1",
		StartedAt: &started, LastEventAt: sessBase.Add(5 * time.Second), CostSource: "subscription",
		Usage: core.SessionUsage{CostUSDEst: &cost, TokensIn: &n, PermissionPrompts: &one},
	})
	rr := e.req("GET", "/api/sessions", "", tok)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	var raw struct {
		Sessions []map[string]json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil || len(raw.Sessions) != 1 {
		t.Fatal(err, rr.Body.String())
	}
	row := raw.Sessions[0]
	updated := strings.Trim(string(row["updated_at"]), `"`)
	if _, err := time.Parse(time.RFC3339Nano, updated); err != nil {
		t.Fatalf("updated_at %q: %v", updated, err)
	}
	want := `{"machine":"machine-a","session_id":"00000000-0000-4000-8000-000000000001",` +
		`"session_kind":"interactive","state":"needs_you","waiting_for":"permission",` +
		`"permission_mode":"default","model":"model-x","version":"1.2.3",` +
		`"name":"example","repo":"example-repo","worktree":"wt-1",` +
		`"started_at":"2026-12-31T00:00:00Z","last_event_at":"2026-12-31T00:00:05Z",` +
		`"updated_at":"` + updated + `",` +
		`"usage":{"cost_usd_est":1.25,"tokens_in":7,"tokens_out":0,"tokens_cache_read":0,` +
		`"tokens_cache_creation":0,"api_errors":0,"retries_exhausted":0,"tool_failures":0,` +
		`"permission_prompts":1,"subagents_running":0,"subagents_done":0,"workflow_runs":0,"compactions":0},` +
		`"cost_source":"subscription"}`
	if !strings.Contains(rr.Body.String(), want) {
		t.Errorf("session JSON differs from the golden shape:\n got %s\nwant %s", rr.Body.String(), want)
	}
	for _, f := range []string{`"count":1`, `"truncated":false`, `"generated_at":"`} {
		if !strings.Contains(rr.Body.String(), f) {
			t.Errorf("envelope lacks %s: %s", f, rr.Body.String())
		}
	}
}

// failingList makes ListSessions fail with an error that carries row values,
// as a database error can.
type failingList struct{ *flakySessions }

func (failingList) ListSessions(context.Context, core.SessionFilter) ([]core.AgentSession, error) {
	return nil, errors.New("scan failed for row (" + sntlSID + ", " + sntlName + ", " + sntlRepo + ")")
}

func TestSessionsStoreErrorIsFixedAndNotLogged(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	e.app.Sessions = failingList{e.st}
	tok := e.readKey(t)
	rr := e.req("GET", "/api/sessions", "", tok)
	if rr.Code != 500 {
		t.Fatalf("code = %d", rr.Code)
	}
	if want := `{"error":"failed to list sessions"}`; strings.TrimSpace(rr.Body.String()) != want {
		t.Errorf("500 body = %s", rr.Body.String())
	}
	logs := e.logs.String()
	for _, s := range []string{sntlSID, sntlName, sntlRepo} {
		if strings.Contains(logs, s) || strings.Contains(rr.Body.String(), s) {
			t.Errorf("sentinel %s leaked", s)
		}
	}
	if !strings.Contains(logs, "class=store") || !strings.Contains(logs, "request_id=") {
		t.Errorf("log lacks class and request_id: %s", logs)
	}
}

func TestSessionsNeverLoggedOrLabelled(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	tok := e.readKey(t)
	e.seed(t, core.AgentSession{Machine: "machine-a", SessionID: sntlSID, State: core.SessionWorking,
		Name: sntlName, Repo: sntlRepo, Worktree: sntlWT, LastEventAt: sessBase})
	_, body := e.list(t, tok, "", 200)
	for _, s := range []string{sntlName, sntlRepo, sntlWT, sntlSID} {
		if !strings.Contains(body, s) {
			t.Fatalf("a read key should see %s", s)
		}
	}
	e.list(t, tok, "?machine=machine-a&state=working", 200)
	e.list(t, tok, "?limit=abc", 400)
	e.req("GET", "/metrics", "", tok)
	var prom strings.Builder
	if err := e.rec.WritePrometheus(&prom); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{sntlName, sntlRepo, sntlWT, sntlSID} {
		if strings.Contains(e.logs.String(), s) {
			t.Errorf("%s reached the log", s)
		}
		if strings.Contains(prom.String(), s) {
			t.Errorf("%s reached the metrics", s)
		}
	}
}

func TestSessionsScopes(t *testing.T) {
	e := newSessEnv(t, true, allowAll)
	seedFour(e, t)
	for _, tc := range []struct {
		scope string
		want  int
	}{{"read", 200}, {"write", 200}, {"admin", 200}, {"ingest", 403}, {"eval", 403}} {
		var tok string
		if tc.scope == "admin" {
			tok = tokAdmin
		} else {
			tok = e.mint(t, "k-"+tc.scope, tc.scope, nil)
		}
		if rr := e.req("GET", "/api/sessions", "", tok); rr.Code != tc.want {
			t.Errorf("%s key: %d, want %d", tc.scope, rr.Code, tc.want)
		}
	}
	if rr := e.req("GET", "/api/sessions", "", ""); rr.Code != 401 {
		t.Errorf("no token: %d", rr.Code)
	}
	if rr := e.req("GET", "/api/sessions", "", "csk_bogus"); rr.Code != 401 {
		t.Errorf("bad token: %d", rr.Code)
	}
	if rr := e.req("POST", "/api/sessions", "{}", tokAdmin); rr.Code != 405 && rr.Code != 404 {
		t.Errorf("POST: %d", rr.Code)
	}
	// An ingest key stays denied even with an allow-list naming the machine.
	tok := e.mint(t, "k-ingest-allow", "ingest", []string{"claude.machine-a.heartbeat"})
	if rr := e.req("GET", "/api/sessions", "", tok); rr.Code != 403 {
		t.Errorf("allow-listed ingest key: %d", rr.Code)
	}
}
