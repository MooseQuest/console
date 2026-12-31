package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/config"
)

type keyJSON struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Scope       string   `json:"scope"`
	IngestAllow []string `json:"ingest_allow"`
}

func TestCreateKeyWithIngestAllow(t *testing.T) {
	e := newKeysEnv(t, config.Config{})
	rr := e.req("POST", "/api/auth/keys", `{"name":"collector-machine-a","scope":"ingest","ingest_allow":["claude.machine-a.*","claude.machine-a.*","job.nightly"]}`, tokAdmin)
	if rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	k := decode[keyJSON](t, rr)
	if want := []string{"claude.machine-a.*", "job.nightly"}; strings.Join(k.IngestAllow, ",") != strings.Join(want, ",") {
		t.Errorf("echoed list = %v, want %v (deduplicated, sorted)", k.IngestAllow, want)
	}
	evs, _ := e.ks.ListAudit(context.Background(), auth.AuditFilter{})
	if len(evs) != 1 || evs[0].Action != auth.ActionKeyCreate || evs[0].Detail != `{"ingest_allow":["claude.machine-a.*","job.nightly"]}` {
		t.Errorf("audit = %+v", evs)
	}

	// Without the field, the key view still carries an empty array (never null).
	rr = e.req("POST", "/api/auth/keys", `{"name":"plain","scope":"read"}`, tokAdmin)
	if rr.Code != 201 || !strings.Contains(rr.Body.String(), `"ingest_allow":[]`) {
		t.Errorf("create without list: %d %s", rr.Code, rr.Body.String())
	}

	// Rejections: nothing is created.
	n0, _ := e.ks.ListKeys(context.Background())
	for name, c := range map[string]struct{ body, want string }{
		"bad pattern index": {`{"name":"x","scope":"ingest","ingest_allow":["a.b","c.d","e*"]}`, `ingest_allow[2]: \"e*\"`},
		"bare star":         {`{"name":"x","scope":"ingest","ingest_allow":["*"]}`, `ingest_allow[0]`},
		"read key list":     {`{"name":"x","scope":"read","ingest_allow":["a.b"]}`, "only valid for ingest, write and admin"},
		"eval key list":     {`{"name":"x","scope":"eval","ingest_allow":["a.b"]}`, "only valid for ingest, write and admin"},
		"too many":          {`{"name":"x","scope":"ingest","ingest_allow":[` + manyPatterns(33) + `]}`, "at most 32"},
		"wrong type":        {`{"name":"x","scope":"ingest","ingest_allow":"a.b"}`, "invalid key JSON"},
	} {
		rr := e.req("POST", "/api/auth/keys", c.body, tokAdmin)
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), c.want) {
			t.Errorf("%s: %d %s, want 400 containing %q", name, rr.Code, rr.Body.String(), c.want)
		}
	}
	if n1, _ := e.ks.ListKeys(context.Background()); len(n1) != len(n0) {
		t.Errorf("rejected creates stored keys: %d -> %d", len(n0), len(n1))
	}
	// A full list (32 patterns of 253 bytes) fits the body cap.
	full := make([]string, 32)
	for i := range full {
		full[i] = strings.Repeat("a", 240) + "." + fmt.Sprintf("%012d", i) // 253 bytes
	}
	b, _ := json.Marshal(map[string]any{"name": "full", "scope": "ingest", "ingest_allow": full})
	if rr := e.req("POST", "/api/auth/keys", string(b), tokAdmin); rr.Code != 201 {
		t.Errorf("full-size list: %d %s", rr.Code, rr.Body.String())
	}
}

func manyPatterns(n int) string {
	var parts []string
	for i := 0; i < n; i++ {
		parts = append(parts, `"p`+strings.Repeat("x", i)+`.q"`)
	}
	return strings.Join(parts, ",")
}

func TestPatchKeyIngestAllow(t *testing.T) {
	e := newKeysEnv(t, config.Config{})
	_, rdID := e.mintKey(t, "reader", auth.Read)
	_, wrID := e.mintKey(t, "writer", auth.Write)
	ing := mustCreate(t, e, `{"name":"c1","scope":"ingest"}`).ID

	// Replace.
	rr := e.req("PATCH", "/api/auth/keys/"+ing, `{"ingest_allow":["b.*","a.x"]}`, tokAdmin, RequestIDHeader, "req-patch-1")
	if rr.Code != 200 || rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("patch: %d %s", rr.Code, rr.Body.String())
	}
	k := decode[keyJSON](t, rr)
	if k.ID != ing || k.Scope != "ingest" || strings.Join(k.IngestAllow, ",") != "a.x,b.*" {
		t.Errorf("patch view = %+v", k)
	}
	// Full replace, not merge; idempotent on retry.
	for i := 0; i < 2; i++ {
		rr = e.req("PATCH", "/api/auth/keys/"+ing, `{"ingest_allow":["c.d"]}`, tokAdmin)
		if k := decode[keyJSON](t, rr); rr.Code != 200 || strings.Join(k.IngestAllow, ",") != "c.d" {
			t.Fatalf("replace #%d: %d %s", i, rr.Code, rr.Body.String())
		}
	}
	// Clear returns [] not null.
	rr = e.req("PATCH", "/api/auth/keys/"+ing, `{"ingest_allow":[]}`, tokAdmin)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"ingest_allow":[]`) {
		t.Errorf("clear: %d %s", rr.Code, rr.Body.String())
	}

	// Audit: from/to detail, acting principal, request id.
	evs, _ := e.ks.ListAudit(context.Background(), auth.AuditFilter{})
	var set []auth.Event
	for _, ev := range evs {
		if ev.Action == auth.ActionKeyAllowSet {
			set = append(set, ev)
		}
	}
	if len(set) != 4 {
		t.Fatalf("key.allow.set events = %d, want 4", len(set))
	}
	found := false
	for _, ev := range set {
		if ev.RequestID == "req-patch-1" {
			found = true
			if ev.Target != ing || !strings.HasPrefix(ev.Principal, "admin-") || ev.Detail != `{"from":[],"to":["a.x","b.*"]}` {
				t.Errorf("first set event = %+v", ev)
			}
		}
	}
	if !found {
		t.Error("no key.allow.set event with the request id")
	}
	// The audit API shows the detail.
	if a := e.req("GET", "/api/auth/audit", "", tokAdmin).Body.String(); !strings.Contains(a, `"action":"key.allow.set"`) || !strings.Contains(a, `\"from\"`) {
		t.Errorf("audit API lacks detail: %s", a)
	}

	// Errors.
	for name, c := range map[string]struct {
		id, body string
		want     int
	}{
		"unknown id":        {"nope", `{"ingest_allow":["a.b"]}`, 404},
		"bad pattern":       {ing, `{"ingest_allow":["a.b","*"]}`, 400},
		"read key list":     {rdID, `{"ingest_allow":["a.b"]}`, 400},
		"missing field":     {ing, `{}`, 400},
		"null field":        {ing, `{"ingest_allow":null}`, 400},
		"unknown field":     {ing, `{"ingest_allow":[],"name":"x"}`, 400},
		"not json":          {ing, `nope`, 400},
		"trailing data":     {ing, `{"ingest_allow":[]}{}`, 400},
		"oversized":         {ing, `{"ingest_allow":["` + strings.Repeat("a", 17000) + `"]}`, 413},
		"write key allowed": {wrID, `{"ingest_allow":["a.b"]}`, 200},
		"read key clear ok": {rdID, `{"ingest_allow":[]}`, 200},
	} {
		if rr := e.req("PATCH", "/api/auth/keys/"+c.id, c.body, tokAdmin); rr.Code != c.want {
			t.Errorf("%s: %d %s, want %d", name, rr.Code, rr.Body.String(), c.want)
		}
	}
	// A rejected patch leaves the list alone.
	if l := listKeysJSON(t, e); keyByID(l, ing).IngestAllow == nil || len(keyByID(l, ing).IngestAllow) != 0 {
		t.Errorf("list after rejected patches = %+v", keyByID(l, ing))
	}

	// Revoked: 409.
	if rr := e.req("DELETE", "/api/auth/keys/"+ing, "", tokAdmin); rr.Code != 204 {
		t.Fatalf("revoke: %d", rr.Code)
	}
	if rr := e.req("PATCH", "/api/auth/keys/"+ing, `{"ingest_allow":["a.b"]}`, tokAdmin); rr.Code != 409 {
		t.Errorf("revoked key patch = %d, want 409", rr.Code)
	}
}

func mustCreate(t *testing.T, e *keysEnv, body string) keyJSON {
	t.Helper()
	rr := e.req("POST", "/api/auth/keys", body, tokAdmin)
	if rr.Code != 201 {
		t.Fatalf("create %s: %d %s", body, rr.Code, rr.Body.String())
	}
	return decode[keyJSON](t, rr)
}

func listKeysJSON(t *testing.T, e *keysEnv) []keyJSON {
	t.Helper()
	rr := e.req("GET", "/api/auth/keys", "", tokAdmin)
	if rr.Code != 200 {
		t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
	}
	return decode[[]keyJSON](t, rr)
}

func keyByID(l []keyJSON, id string) keyJSON {
	for _, k := range l {
		if k.ID == id {
			return k
		}
	}
	return keyJSON{}
}

// TestKeyListAlwaysCarriesIngestAllow pins the contract external tooling
// relies on: every listed key has ingest_allow as an array ([] when empty,
// never null or absent), and POST echoes it.
func TestKeyListAlwaysCarriesIngestAllow(t *testing.T) {
	e := newKeysEnv(t, config.Config{})
	for _, sc := range []string{"eval", "read", "write", "admin", "ingest"} {
		mustCreate(t, e, `{"name":"k-`+sc+`","scope":"`+sc+`"}`)
	}
	mustCreate(t, e, `{"name":"k-listed","scope":"ingest","ingest_allow":["a.b"]}`)
	rr := e.req("GET", "/api/auth/keys", "", tokAdmin)
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil || len(raw) != 6 {
		t.Fatalf("list: %v %s", err, rr.Body.String())
	}
	for _, k := range raw {
		v, ok := k["ingest_allow"]
		if !ok || string(v) == "null" || !strings.HasPrefix(string(v), "[") {
			t.Errorf("key %s ingest_allow = %s (present %v)", k["name"], v, ok)
		}
	}
}
