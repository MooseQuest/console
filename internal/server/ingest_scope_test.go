package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/obs"
)

const tokIngest = "csk_ingest-token"

func scopeTokens() map[auth.Scope]string {
	return map[auth.Scope]string{
		auth.Eval: tokEval, auth.Read: tokRead, auth.Write: tokWrite,
		auth.Admin: tokAdmin, auth.Ingest: tokIngest,
	}
}

func authnWithIngest() auth.Authenticator {
	return auth.NewStatic(map[auth.Scope][]string{
		auth.Eval: {tokEval}, auth.Read: {tokRead}, auth.Write: {tokWrite},
		auth.Admin: {tokAdmin}, auth.Ingest: {tokIngest},
	})
}

// concretePath fills a mux pattern's wildcards with placeholder values.
func concretePath(p string) (method, path string) {
	method, path, _ = strings.Cut(p, " ")
	path = strings.ReplaceAll(path, "{key}", "example.service")
	path = strings.ReplaceAll(path, "{id}", "0123")
	path = strings.ReplaceAll(path, "{$}", "")
	return method, path
}

// TestScopeMatrix drives every registered, non-exempt route with a token of
// every scope. A scope is let through (anything but 401/403) exactly when
// auth.Scope.Allows says so, and the ladder scopes behave as before the ingest
// scope existed on every route.
func TestScopeMatrix(t *testing.T) {
	a := newMetricsApp(t, obs.NewMemory(), config.Config{Metrics: true})
	s := New(a).WithLogger(NewLogger(&bytes.Buffer{}, "text")).WithAuthenticator(authnWithIngest())
	h := s.Handler()

	patterns := append([]string(nil), s.patterns...)
	sort.Strings(patterns)

	ladder := map[auth.Scope]int{auth.Eval: 1, auth.Read: 2, auth.Write: 3, auth.Admin: 4}
	for _, p := range patterns {
		rule := routeScopes[p]
		if rule.exempt {
			continue
		}
		method, path := concretePath(p)
		for sc, tok := range scopeTokens() {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+tok)
			h.ServeHTTP(rr, req)
			denied := rr.Code == http.StatusForbidden || rr.Code == http.StatusUnauthorized

			var want bool
			// Independent statement of the intended rule, so the matrix does not
			// merely restate Allows.
			switch {
			case rule.scope == auth.Ingest:
				want = sc == auth.Ingest || sc == auth.Write || sc == auth.Admin
			case sc == auth.Ingest:
				want = false
			default:
				want = ladder[sc] >= ladder[rule.scope]
			}
			if want == denied {
				t.Errorf("%s with %s token = %d, want allowed=%v", p, sc, rr.Code, want)
			}
			if want != sc.Allows(rule.scope) {
				t.Errorf("%s: Allows disagrees with the intended rule for %s", p, sc)
			}
		}
		// No credential is always 401.
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Accept", "application/json")
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusSeeOther {
			t.Errorf("%s without a token = %d, want 401", p, rr.Code)
		}
	}
}

// TestIngestTokenOnlyReachesIngest names the acceptance criterion directly:
// an ingest key is refused on the single result route and every read.
func TestIngestTokenOnlyReachesIngest(t *testing.T) {
	a := newMetricsApp(t, obs.NewMemory(), config.Config{Metrics: true})
	h := New(a).WithLogger(NewLogger(&bytes.Buffer{}, "text")).WithAuthenticator(authnWithIngest()).Handler()
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/components/example.service/result"},
		{"POST", "/api/components/example.service/check"},
		{"GET", "/api/components"},
		{"GET", "/api/components/example.service"},
		{"GET", "/api/health"},
		{"GET", "/api/flags"},
		{"POST", "/api/flags/x/evaluate"},
		{"GET", "/metrics"},
		{"GET", "/"},
		{"GET", "/api/auth/keys"},
		{"POST", "/api/auth/keys"},
	} {
		if rr := call(h, c.method, c.path, tokIngest); rr.Code != http.StatusForbidden {
			t.Errorf("%s %s with ingest token = %d, want 403", c.method, c.path, rr.Code)
		}
	}
	for _, tok := range []string{tokEval, tokRead} {
		if rr := call(h, "POST", "/api/ingest", tok); rr.Code != http.StatusForbidden {
			t.Errorf("POST /api/ingest with %s = %d, want 403", tok, rr.Code)
		}
	}
	if rr := call(h, "POST", "/api/ingest", ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("POST /api/ingest without a token = %d, want 401", rr.Code)
	}
}

// TestIngestTokenCannotLogIn: a dashboard session for an ingest key would be
// useless, so it gets the same generic failure as a wrong token.
func TestIngestTokenCannotLogIn(t *testing.T) {
	e := newLoginEnv(t, config.Config{})
	e.authn.set(auth.NewStatic(map[auth.Scope][]string{auth.Read: {tokRead}, auth.Ingest: {tokIngest}}))

	rr := e.login(tokIngest, nil)
	bad := e.login("csk_wrong", nil)
	if rr.Code != http.StatusUnauthorized || sessionCookieOf(rr) != nil {
		t.Fatalf("ingest login = %d, cookie %v; want 401 and no cookie", rr.Code, sessionCookieOf(rr))
	}
	if rr.Body.String() != bad.Body.String() {
		t.Error("ingest login failure differs from the wrong-token failure")
	}
	if strings.Contains(rr.Body.String(), "ingest") {
		t.Error("login failure must not reveal the token's scope")
	}
	if e.login(tokRead, nil).Code != http.StatusSeeOther {
		t.Error("a read token must still log in")
	}
}

// TestIngestKeyLifecycleViaAdminAPI mints an ingest key through the admin API,
// uses it, lists it, and revokes it, checking the audit trail.
func TestIngestKeyLifecycleViaAdminAPI(t *testing.T) {
	e := newKeysEnv(t, config.Config{})
	if rr := e.req("POST", "/api/components", `{"key":"example.service","provider":"push","config":{"stale_after":"1h"}}`, tokAdmin); rr.Code != 201 {
		t.Fatalf("create component: %d %s", rr.Code, rr.Body.String())
	}

	// A write-scope caller may mint ingest (it can already push); read cannot
	// reach the route at all.
	rr := e.req("POST", "/api/auth/keys", `{"name":"collector","scope":"ingest","ingest_allow":["example.service"]}`, tokAdmin)
	if rr.Code != 201 {
		t.Fatalf("create ingest key: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		ID    string `json:"id"`
		Scope string `json:"scope"`
		Token string `json:"key"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil || created.Scope != "ingest" || created.Token == "" {
		t.Fatalf("created = %+v, %v (%s)", created, err, rr.Body.String())
	}

	body := `{"records":[{"kind":"result","key":"example.service","state":1}]}`
	if rr := e.req("POST", "/api/ingest", body, created.Token); rr.Code != 200 {
		t.Errorf("ingest with the new key = %d %s", rr.Code, rr.Body.String())
	}
	for _, c := range []struct{ m, p string }{
		{"GET", "/api/health"}, {"GET", "/api/components"}, {"POST", "/api/components/example.service/result"},
		{"POST", "/api/auth/keys"}, {"GET", "/api/auth/keys"},
	} {
		if rr := e.req(c.m, c.p, "{}", created.Token); rr.Code != 403 {
			t.Errorf("%s %s with the ingest key = %d, want 403", c.m, c.p, rr.Code)
		}
	}

	list := e.req("GET", "/api/auth/keys", "", tokAdmin)
	if !strings.Contains(list.Body.String(), `"scope":"ingest"`) {
		t.Errorf("key list does not show the ingest scope: %s", list.Body.String())
	}
	if rr := e.req("DELETE", "/api/auth/keys/"+created.ID, "", tokAdmin); rr.Code != 204 && rr.Code != 200 {
		t.Fatalf("revoke: %d %s", rr.Code, rr.Body.String())
	}
	if rr := e.req("POST", "/api/ingest", body, created.Token); rr.Code != 401 {
		t.Errorf("revoked ingest key = %d, want 401", rr.Code)
	}
	audit := e.req("GET", "/api/auth/audit", "", tokAdmin).Body.String()
	if !strings.Contains(audit, "key.create") || !strings.Contains(audit, "key.revoke") || strings.Count(audit, created.ID) < 2 {
		t.Errorf("audit lacks create/revoke for the ingest key: %s", audit)
	}

	// An invalid scope message lists ingest.
	if rr := e.req("POST", "/api/auth/keys", `{"name":"x","scope":"root"}`, tokAdmin); rr.Code != 400 || !strings.Contains(rr.Body.String(), "ingest") {
		t.Errorf("bad scope: %d %s", rr.Code, rr.Body.String())
	}
}

func TestScopeOptionsOffersIngest(t *testing.T) {
	has := func(opts []string, s string) bool {
		for _, o := range opts {
			if o == s {
				return true
			}
		}
		return false
	}
	if !has(scopeOptions(auth.Admin), "ingest") || !has(scopeOptions(auth.Write), "ingest") {
		t.Error("write and admin creators should be offered ingest")
	}
	if has(scopeOptions(auth.Read), "ingest") || has(scopeOptions(auth.Eval), "ingest") || has(scopeOptions(auth.Ingest), "write") {
		t.Error("ceiling leaks: read/eval must not mint ingest, ingest must not mint write")
	}
}
