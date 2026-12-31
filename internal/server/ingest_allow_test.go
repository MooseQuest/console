package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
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

// allowEnv serves the real default ingest authorizer (no WithIngestAuthorizer
// stub) behind a Chain over an in-memory KeyStore, with the SQLite store
// exposed so tests can count stored checks.
type allowEnv struct {
	*keysEnv
	st *sqlite.Store
}

func newAllowEnv(t *testing.T) *allowEnv {
	t.Helper()
	st, err := sqlite.Open(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	a := &app.App{
		Obs: obs.NewMemory(), Config: config.Config{Metrics: true}, Store: st, History: st,
		Flags:  flags.New(st),
		Status: status.New(st, st, &status.HTTPProvider{}),
	}
	t.Cleanup(func() { _ = a.Close() })
	e := &keysEnv{ks: auth.NewMemKeyStore(), logs: &bytes.Buffer{}}
	a.Keys = e.ks
	static := auth.NewStatic(map[auth.Scope][]string{
		auth.Eval: {tokEval}, auth.Read: {tokRead}, auth.Write: {tokWrite}, auth.Admin: {tokAdmin},
	})
	e.srv = New(a).WithLogger(NewLogger(e.logs, "text")).WithAuthenticator(auth.NewChain(static, e.ks))
	e.h = e.srv.Handler()
	for _, key := range []string{"claude.machine-a.sessions", "claude.machine-a.heartbeat", "claude.machine-b.sessions", "job.nightly"} {
		c := core.Component{Key: key, Name: key, Provider: "push", Config: map[string]string{"stale_after": "1h"}}
		if err := a.Status.CreateComponent(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	return &allowEnv{keysEnv: e, st: st}
}

// stored counts every check stored across the fixture components.
func (e *allowEnv) stored(t *testing.T) int {
	t.Helper()
	n := 0
	for _, key := range []string{"claude.machine-a.sessions", "claude.machine-a.heartbeat", "claude.machine-b.sessions", "job.nightly"} {
		cs, err := e.st.ListChecks(context.Background(), key, time.Time{}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		n += len(cs)
	}
	return n
}

// mint creates a managed key through the admin API and returns its id and token.
func (e *allowEnv) mint(t *testing.T, name, scope string, allow []string) (id, tok string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "scope": scope, "ingest_allow": allow})
	rr := e.req("POST", "/api/auth/keys", string(body), tokAdmin)
	if rr.Code != 201 {
		t.Fatalf("mint %s: %d %s", name, rr.Code, rr.Body.String())
	}
	v := decode[struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}](t, rr)
	return v.ID, v.Key
}

func (e *allowEnv) ingest(tok string, recs ...string) *httptest.ResponseRecorder {
	return e.req("POST", "/api/ingest", batch(recs...), tok)
}

func TestIngestAllowListEnforced(t *testing.T) {
	e := newAllowEnv(t)
	_, tok := e.mint(t, "collector-machine-a", "ingest", []string{"claude.machine-a.*"})

	// In-list records succeed and are stored.
	rr := e.ingest(tok, rec("claude.machine-a.sessions", 0, ""), rec("claude.machine-a.heartbeat", 0, ""))
	if rr.Code != 200 || e.stored(t) != 2 {
		t.Fatalf("in-list: %d %s (stored %d)", rr.Code, rr.Body.String(), e.stored(t))
	}

	// One out-of-list record fails the whole batch: 403 naming records[i],
	// nothing stored.
	rr = e.ingest(tok, rec("claude.machine-a.sessions", 1, ""), rec("claude.machine-b.sessions", 1, ""))
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), "records[1]") || !strings.Contains(rr.Body.String(), "claude.machine-b.sessions") {
		t.Fatalf("mixed batch: %d %s", rr.Code, rr.Body.String())
	}
	if e.stored(t) != 2 {
		t.Errorf("a refused batch stored checks (%d, want 2)", e.stored(t))
	}

	// 403 before 404: an out-of-list key that does not exist is not probed.
	rr = e.ingest(tok, rec("claude.machine-z.nope", 0, ""))
	if rr.Code != 403 {
		t.Errorf("unknown out-of-list component = %d %s, want 403", rr.Code, rr.Body.String())
	}
	// An in-list key that does not exist is a 404 (the component must exist).
	if rr := e.ingest(tok, rec("claude.machine-a.nope", 0, "")); rr.Code != 404 {
		t.Errorf("unknown in-list component = %d, want 404", rr.Code)
	}
	// The message never distinguishes "no list" from "not in list".
	if strings.Contains(rr.Body.String(), "allow") || strings.Contains(rr.Body.String(), "list") {
		t.Errorf("403 body hints at the list: %s", rr.Body.String())
	}

	// The 403 log line carries reason=not_allowed and no message text.
	e.logs.Reset()
	e.ingest(tok, rec("job.nightly", 0, `"message":"secret-message-text"`))
	logs := e.logs.String()
	if !strings.Contains(logs, "reason=not_allowed") || !strings.Contains(logs, "status=403") || strings.Contains(logs, "secret-message-text") || strings.Contains(logs, tok) {
		t.Errorf("403 log line wrong:\n%s", logs)
	}
	// Validation errors are not reported as not_allowed.
	e.logs.Reset()
	e.ingest(tok, `{"kind":"result","key":"claude.machine-a.sessions"}`)
	if strings.Contains(e.logs.String(), "not_allowed") {
		t.Errorf("400 logged as not_allowed:\n%s", e.logs.String())
	}
}

func TestIngestEmptyListDeniesIngestKey(t *testing.T) {
	e := newAllowEnv(t)
	_, tok := e.mint(t, "no-list", "ingest", nil)
	for _, key := range []string{"claude.machine-a.sessions", "job.nightly", "nope.nope"} {
		if rr := e.ingest(tok, rec(key, 0, "")); rr.Code != 403 {
			t.Errorf("empty-list ingest key, %s = %d %s, want 403", key, rr.Code, rr.Body.String())
		}
	}
	if e.stored(t) != 0 {
		t.Error("deny-all key stored a check")
	}
}

func TestIngestAllowListOnWriteAndAdminKeys(t *testing.T) {
	e := newAllowEnv(t)
	for _, scope := range []string{"write", "admin"} {
		t.Run(scope, func(t *testing.T) {
			_, free := e.mint(t, scope+"-free", scope, nil)
			_, limited := e.mint(t, scope+"-limited", scope, []string{"claude.machine-a.*"})

			// Empty list: unrestricted on ingest, as before.
			if rr := e.ingest(free, rec("job.nightly", 0, ""), rec("claude.machine-b.sessions", 0, "")); rr.Code != 200 {
				t.Errorf("empty-list %s key = %d %s, want 200", scope, rr.Code, rr.Body.String())
			}
			// Non-empty list restricts ingest only.
			if rr := e.ingest(limited, rec("job.nightly", 0, "")); rr.Code != 403 {
				t.Errorf("limited %s key out of list = %d, want 403", scope, rr.Code)
			}
			if rr := e.ingest(limited, rec("claude.machine-a.sessions", 0, "")); rr.Code != 200 {
				t.Errorf("limited %s key in list = %d %s, want 200", scope, rr.Code, rr.Body.String())
			}
			// The list never gates the single-result route.
			if rr := e.req("POST", "/api/components/job.nightly/result", `{"state":0}`, limited); rr.Code != 200 {
				t.Errorf("limited %s key on the result route = %d %s", scope, rr.Code, rr.Body.String())
			}
		})
	}
}

func TestIngestAllowEnvTokensUnrestricted(t *testing.T) {
	e := newAllowEnv(t)
	for _, tok := range []string{tokWrite, tokAdmin} {
		if rr := e.ingest(tok, rec("job.nightly", 0, ""), rec("claude.machine-b.sessions", 0, "")); rr.Code != 200 {
			t.Errorf("env token %s = %d %s, want 200", tok, rr.Code, rr.Body.String())
		}
	}
}

func TestIngestAllowEditAndRevokeTakeEffectNextRequest(t *testing.T) {
	e := newAllowEnv(t)
	id, tok := e.mint(t, "collector", "ingest", []string{"claude.machine-a.*"})
	if rr := e.ingest(tok, rec("claude.machine-b.sessions", 0, "")); rr.Code != 403 {
		t.Fatalf("before edit = %d", rr.Code)
	}
	if rr := e.req("PATCH", "/api/auth/keys/"+id, `{"ingest_allow":["claude.machine-b.*"]}`, tokAdmin); rr.Code != 200 {
		t.Fatalf("patch: %d %s", rr.Code, rr.Body.String())
	}
	if rr := e.ingest(tok, rec("claude.machine-b.sessions", 0, "")); rr.Code != 200 {
		t.Errorf("after edit, new list = %d %s", rr.Code, rr.Body.String())
	}
	if rr := e.ingest(tok, rec("claude.machine-a.sessions", 0, "")); rr.Code != 403 {
		t.Errorf("after edit, old list = %d, want 403", rr.Code)
	}
	// Clearing an ingest key's list makes it deny-all on the next request.
	if rr := e.req("PATCH", "/api/auth/keys/"+id, `{"ingest_allow":[]}`, tokAdmin); rr.Code != 200 {
		t.Fatalf("clear: %d", rr.Code)
	}
	if rr := e.ingest(tok, rec("claude.machine-b.sessions", 0, "")); rr.Code != 403 {
		t.Errorf("after clear = %d, want 403", rr.Code)
	}
	// Revoking is a 401.
	if rr := e.req("DELETE", "/api/auth/keys/"+id, "", tokAdmin); rr.Code != 204 {
		t.Fatalf("revoke: %d", rr.Code)
	}
	if rr := e.ingest(tok, rec("claude.machine-b.sessions", 0, "")); rr.Code != 401 {
		t.Errorf("revoked = %d, want 401", rr.Code)
	}
}

// TestIngestAllowWithAuthDisabled: with no authenticator there is no
// principal, so no allow-list applies (as before).
func TestIngestAllowWithAuthDisabled(t *testing.T) {
	a := newMetricsApp(t, obs.NewMemory(), config.Config{})
	if err := a.Status.CreateComponent(context.Background(), core.Component{Key: "job.nightly", Name: "j", Provider: "push", Config: map[string]string{"stale_after": "1h"}}); err != nil {
		t.Fatal(err)
	}
	h := New(a).Handler()
	req := httptest.NewRequest("POST", "/api/ingest", strings.NewReader(batch(rec("job.nightly", 0, ""))))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Errorf("auth disabled = %d %s, want 200", rr.Code, rr.Body.String())
	}
}
