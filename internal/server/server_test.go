package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/flags"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store/sqlite"
)

// newTestServer builds an App by hand over an in-memory SQLite store (no
// network, no LLM) and returns an httptest server fronting it. The returned
// cleanup closes both.
func newTestServer(t *testing.T) (*httptest.Server, *app.App) {
	t.Helper()

	st, err := sqlite.Open(context.Background(), "") // empty DSN => shared in-memory DB
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	a := &app.App{
		Store:  st,
		Flags:  flags.New(st),
		Status: status.New(st, st, &status.HTTPProvider{}),
		// LLM left nil: AI-Assisted mode is unavailable in tests.
	}

	srv := httptest.NewServer(New(a).Handler())
	t.Cleanup(func() {
		srv.Close()
		_ = a.Close()
	})
	return srv, a
}

// do issues a request and returns the response; body may be nil.
func do(t *testing.T, method, url string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func decodeBody(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		t.Fatalf("decode body: %v", err)
	}
}

func TestFlagLifecycleAPI(t *testing.T) {
	srv, _ := newTestServer(t)

	// Create.
	create := core.Flag{
		Key:         "checkout-v2",
		Description: "New checkout flow",
		Enabled:     true,
		Scope:       core.ScopeAll,
		Rollout:     100,
	}
	resp := do(t, http.MethodPost, srv.URL+"/api/flags", create)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create flag: got %d, want 201", resp.StatusCode)
	}
	resp.Body.Close()

	// List.
	resp = do(t, http.MethodGet, srv.URL+"/api/flags", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list flags: got %d, want 200", resp.StatusCode)
	}
	var list []core.Flag
	decodeBody(t, resp, &list)
	if len(list) != 1 || list[0].Key != "checkout-v2" {
		t.Fatalf("list flags: got %+v, want one checkout-v2 flag", list)
	}

	// Get.
	resp = do(t, http.MethodGet, srv.URL+"/api/flags/checkout-v2", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get flag: got %d, want 200", resp.StatusCode)
	}
	var got core.Flag
	decodeBody(t, resp, &got)
	if got.Key != "checkout-v2" || !got.Enabled {
		t.Fatalf("get flag: got %+v, want enabled checkout-v2", got)
	}

	// Evaluate: enabled, 100% ScopeAll => Enabled true.
	resp = do(t, http.MethodPost, srv.URL+"/api/flags/checkout-v2/evaluate", core.Subject{Key: "user-1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("evaluate flag: got %d, want 200", resp.StatusCode)
	}
	var eval core.Evaluation
	decodeBody(t, resp, &eval)
	if !eval.Enabled {
		t.Fatalf("evaluate flag: got Enabled=false, want true (reason %q)", eval.Reason)
	}
}

func TestGetMissingFlag404(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := do(t, http.MethodGet, srv.URL+"/api/flags/nope", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing flag: got %d, want 404", resp.StatusCode)
	}
}

func TestHealthEndpoint(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := do(t, http.MethodGet, srv.URL+"/api/health", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health: got %d, want 200", resp.StatusCode)
	}
	var h core.Health
	decodeBody(t, resp, &h)
	// No components yet => aggregate state is Unknown.
	if h.State != core.StateUnknown {
		t.Fatalf("health: got state %v, want unknown", h.State)
	}
}

func TestComponentCreateAndCheck(t *testing.T) {
	srv, _ := newTestServer(t)

	// Create a component with the built-in HTTP provider pointed at our own
	// test server, so the check resolves without external network.
	comp := core.Component{
		Key:      "self",
		Name:     "Self",
		Provider: "http",
		Config:   map[string]string{"url": srv.URL + "/api/health"},
	}
	resp := do(t, http.MethodPost, srv.URL+"/api/components", comp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create component: got %d, want 201", resp.StatusCode)
	}
	resp.Body.Close()

	// Check now.
	resp = do(t, http.MethodPost, srv.URL+"/api/components/self/check", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("check component: got %d, want 200", resp.StatusCode)
	}
	var check core.Check
	decodeBody(t, resp, &check)
	if check.Component != "self" {
		t.Fatalf("check component: got component %q, want self", check.Component)
	}
}

func TestOverviewPageRenders(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := do(t, http.MethodGet, srv.URL+"/", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overview page: got %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("overview page: content-type %q, want text/html", ct)
	}
	body := readAll(t, resp)
	for _, want := range []string{"Console", "Overview", "Components"} {
		if !strings.Contains(body, want) {
			t.Fatalf("overview page missing %q", want)
		}
	}
}

func TestFlagsPageRenders(t *testing.T) {
	srv, _ := newTestServer(t)

	// Seed a flag so the table has a row with the htmx toggle.
	resp := do(t, http.MethodPost, srv.URL+"/api/flags", core.Flag{
		Key:     "show-banner",
		Scope:   core.ScopeAll,
		Enabled: true,
		Rollout: 50,
	})
	resp.Body.Close()

	resp = do(t, http.MethodGet, srv.URL+"/flags", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("flags page: got %d, want 200", resp.StatusCode)
	}
	body := readAll(t, resp)
	for _, want := range []string{"show-banner", "Feature flags", "/flags/show-banner/toggle"} {
		if !strings.Contains(body, want) {
			t.Fatalf("flags page missing %q", want)
		}
	}
}

func TestToggleFlagPartial(t *testing.T) {
	srv, _ := newTestServer(t)

	resp := do(t, http.MethodPost, srv.URL+"/api/flags", core.Flag{
		Key:     "t",
		Scope:   core.ScopeAll,
		Enabled: false,
	})
	resp.Body.Close()

	resp = do(t, http.MethodPost, srv.URL+"/flags/t/toggle", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("toggle: got %d, want 200", resp.StatusCode)
	}
	body := readAll(t, resp)
	// After toggling a disabled flag it should now render "On".
	if !strings.Contains(body, "On") || !strings.Contains(body, `id="flag-t"`) {
		t.Fatalf("toggle partial unexpected: %q", body)
	}
}

func TestComponentConfigWriteOnly(t *testing.T) {
	srv, a := newTestServer(t)
	const raw = "raw-secret-value-123"
	ctx := context.Background()
	comp := core.Component{
		Key: "svc", Name: "Svc", Provider: "http",
		Config: map[string]string{"url": "https://svc.test/health", "api_token": raw},
	}
	resp := do(t, http.MethodPost, srv.URL+"/api/components", comp)
	if body := readAll(t, resp); strings.Contains(body, raw) {
		t.Fatalf("create response leaked secret: %s", body)
	}

	// GET, list, status page, and overview never contain the raw value.
	for _, path := range []string{"/api/components/svc", "/api/components", "/status", "/"} {
		if body := readAll(t, do(t, http.MethodGet, srv.URL+path, nil)); strings.Contains(body, raw) {
			t.Fatalf("GET %s leaked secret", path)
		}
	}
	var got core.Component
	decodeBody(t, do(t, http.MethodGet, srv.URL+"/api/components/svc", nil), &got)
	if got.Config["api_token"] != core.SecretPlaceholder || got.Config["url"] != "https://svc.test/health" {
		t.Fatalf("config = %v", got.Config)
	}

	// Round trip unchanged (placeholder) keeps the stored secret.
	resp = do(t, http.MethodPut, srv.URL+"/api/components/svc", got)
	if body := readAll(t, resp); strings.Contains(body, raw) {
		t.Fatalf("update response leaked secret: %s", body)
	}
	stored, err := a.Status.GetComponent(ctx, "svc")
	if err != nil || stored.Config["api_token"] != raw {
		t.Fatalf("stored after round trip = %v, %v", stored.Config, err)
	}

	// Omitting the key also keeps it.
	got.Config = map[string]string{"url": "https://svc.test/health2"}
	readAll(t, do(t, http.MethodPut, srv.URL+"/api/components/svc", got))
	stored, _ = a.Status.GetComponent(ctx, "svc")
	if stored.Config["api_token"] != raw || stored.Config["url"] != "https://svc.test/health2" {
		t.Fatalf("stored after omit = %v", stored.Config)
	}

	// A new value replaces it.
	got.Config = map[string]string{"api_token": "new-value"}
	readAll(t, do(t, http.MethodPut, srv.URL+"/api/components/svc", got))
	stored, _ = a.Status.GetComponent(ctx, "svc")
	if stored.Config["api_token"] != "new-value" {
		t.Fatalf("stored after replace = %v", stored.Config)
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func TestPushResult(t *testing.T) {
	srv, a := newTestServer(t)
	resp := do(t, http.MethodPost, srv.URL+"/api/components", core.Component{Key: "job.nightly", Name: "Nightly", Provider: "push", Config: map[string]string{"stale_after": "1h"}})
	resp.Body.Close()
	url := srv.URL + "/api/components/job.nightly/result"

	// Valid push; a client-supplied future checked_at is ignored.
	future := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)
	resp = do(t, http.MethodPost, url, map[string]any{"state": 3, "message": "backup failed", "checked_at": future})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push: got %d, want 200", resp.StatusCode)
	}
	var check core.Check
	decodeBody(t, resp, &check)
	if check.CheckedAt.After(time.Now().UTC().Add(time.Minute)) {
		t.Fatalf("checked_at = %v, client time was honored", check.CheckedAt)
	}
	latest, err := a.Store.LatestCheck(context.Background(), "job.nightly")
	if err != nil {
		t.Fatal(err)
	}
	if latest.State != core.StateDown || latest.Message != "backup failed" {
		t.Fatalf("latest = %+v", latest)
	}

	// A later push wins over the earlier one despite the earlier "future" claim.
	resp = do(t, http.MethodPost, url, map[string]any{"state": 1, "message": "ok"})
	resp.Body.Close()
	latest, _ = a.Store.LatestCheck(context.Background(), "job.nightly")
	if latest.State != core.StateOperational {
		t.Fatalf("latest after second push = %+v", latest)
	}

	bad := map[string]string{
		"state too high":   `{"state":4}`,
		"state negative":   `{"state":-1}`,
		"state missing":    `{"message":"x"}`,
		"state not number": `{"state":"down"}`,
		"oversize message": `{"state":1,"message":"` + strings.Repeat("x", 2000) + `"}`,
		"unknown field":    `{"state":1,"bogus":true}`,
		"trailing data":    `{"state":1} {"state":3}`,
		"empty body":       ``,
	}
	for name, body := range bad {
		resp, err := http.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, resp.StatusCode)
		}
	}

	big, err := http.Post(url, "application/json", strings.NewReader(`{"state":1,"message":"`+strings.Repeat("x", 9000)+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	big.Body.Close()
	if big.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize body: got %d, want 413", big.StatusCode)
	}

	resp = do(t, http.MethodPost, srv.URL+"/api/components/nope/result", map[string]any{"state": 1})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown component: got %d, want 404", resp.StatusCode)
	}
}

func TestPushResultValues(t *testing.T) {
	srv, a := newTestServer(t)
	resp := do(t, http.MethodPost, srv.URL+"/api/components", core.Component{Key: "q", Name: "Queue", Provider: "push", Config: map[string]string{"stale_after": "1h"}})
	resp.Body.Close()
	url := srv.URL + "/api/components/q/result"

	resp = do(t, http.MethodPost, url, map[string]any{"state": 1, "values": map[string]float64{"depth": 12, "ratio": 0.1}, "unit": "jobs"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push values: got %d, want 200", resp.StatusCode)
	}
	var check core.Check
	decodeBody(t, resp, &check)
	if check.Unit != "jobs" || check.Values["depth"] != 12 || check.Values["ratio"] != 0.1 {
		t.Fatalf("response check = %+v", check)
	}
	latest, err := a.Store.LatestCheck(context.Background(), "q")
	if err != nil || latest.Unit != "jobs" || latest.Values["depth"] != 12 {
		t.Fatalf("stored = %+v (err %v)", latest, err)
	}
	resp = do(t, http.MethodGet, srv.URL+"/api/health", nil)
	body := readAll(t, resp)
	if !strings.Contains(body, `"values":{"depth":12,"ratio":0.1}`) || !strings.Contains(body, `"unit":"jobs"`) {
		t.Fatalf("health body lacks values: %s", body)
	}

	// An old-style body (state only) still works and carries no values.
	resp = do(t, http.MethodPost, url, map[string]any{"state": 1})
	body = readAll(t, resp)
	if resp.StatusCode != http.StatusOK || strings.Contains(body, "values") || strings.Contains(body, "unit") {
		t.Fatalf("old-style push: %d %s", resp.StatusCode, body)
	}

	seventeen := map[string]float64{}
	for i := 0; i < 17; i++ {
		seventeen[fmt.Sprintf("v%d", i)] = 1
	}
	bad := map[string]map[string]any{
		"17 values":           {"state": 1, "values": seventeen},
		"bad name":            {"state": 1, "values": map[string]float64{"Bad-Name": 1}},
		"long unit":           {"state": 1, "values": map[string]float64{"a": 1}, "unit": strings.Repeat("u", 17)},
		"unit without values": {"state": 1, "unit": "ms"},
	}
	before, _ := a.Store.LatestCheck(context.Background(), "q")
	for name, payload := range bad {
		resp := do(t, http.MethodPost, url, payload)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, resp.StatusCode)
		}
	}
	after, _ := a.Store.LatestCheck(context.Background(), "q")
	if !after.CheckedAt.Equal(before.CheckedAt) {
		t.Errorf("an invalid push was recorded")
	}
}

func TestComponentGroupAndLabels(t *testing.T) {
	srv, _ := newTestServer(t)

	comp := core.Component{
		Key: "grouped", Name: "Grouped", Provider: "http",
		Config: map[string]string{"url": "https://svc.test/health"},
		Group:  "payments",
		Labels: map[string]string{"team.owner": "platform", "tier": "1"},
	}
	if resp := do(t, http.MethodPost, srv.URL+"/api/components", comp); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: got %d, want 201", resp.StatusCode)
	}
	var got core.Component
	decodeBody(t, do(t, http.MethodGet, srv.URL+"/api/components/grouped", nil), &got)
	if got.Group != "payments" || got.Labels["team.owner"] != "platform" || got.Labels["tier"] != "1" {
		t.Fatalf("get: group/labels = %q %v", got.Group, got.Labels)
	}

	// Update replaces them; the list endpoint shows the new values.
	got.Group = "billing"
	got.Labels = map[string]string{"team.owner": "billing"}
	if resp := do(t, http.MethodPut, srv.URL+"/api/components/grouped", got); resp.StatusCode != http.StatusOK {
		t.Fatalf("update: got %d, want 200", resp.StatusCode)
	}
	var list []core.Component
	decodeBody(t, do(t, http.MethodGet, srv.URL+"/api/components", nil), &list)
	if len(list) != 1 || list[0].Group != "billing" || len(list[0].Labels) != 1 || list[0].Labels["team.owner"] != "billing" {
		t.Fatalf("list after update: %+v", list)
	}
}

func TestComponentGroupAndLabelsOptional(t *testing.T) {
	srv, _ := newTestServer(t)

	// An old-style payload with neither field still works, and the fields stay
	// absent from the response.
	body := `{"key":"old","name":"Old","provider":"http","config":{"url":"https://svc.test/health"}}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/components", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: got %d, want 201", resp.StatusCode)
	}
	resp.Body.Close()

	raw := readAll(t, do(t, http.MethodGet, srv.URL+"/api/components/old", nil))
	if strings.Contains(raw, `"group"`) || strings.Contains(raw, `"labels"`) {
		t.Fatalf("absent fields leaked into response: %s", raw)
	}
}

func TestCreatePushComponentValidation(t *testing.T) {
	srv, _ := newTestServer(t)
	cases := []struct {
		name string
		cfg  map[string]string
		want int
	}{
		{"missing", nil, http.StatusBadRequest},
		{"invalid", map[string]string{"stale_after": "abc"}, http.StatusBadRequest},
		{"bad state", map[string]string{"stale_after": "1h", "stale_state": "up"}, http.StatusBadRequest},
		{"valid", map[string]string{"stale_after": "1h", "stale_state": "degraded"}, http.StatusCreated},
	}
	for _, c := range cases {
		resp := do(t, http.MethodPost, srv.URL+"/api/components", core.Component{Key: "job-" + strings.ReplaceAll(c.name, " ", "-"), Provider: "push", Config: c.cfg})
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s: got %d, want %d", c.name, resp.StatusCode, c.want)
		}
	}
}

func staleJob(t *testing.T) (*httptest.Server, *app.App) {
	t.Helper()
	srv, a := newTestServer(t)
	resp := do(t, http.MethodPost, srv.URL+"/api/components", core.Component{Key: "job.nightly", Name: "Nightly", Provider: "push", Config: map[string]string{"stale_after": "1h"}})
	resp.Body.Close()
	err := a.Store.RecordCheck(context.Background(), core.Check{Component: "job.nightly", State: core.StateOperational, Message: "ok", CheckedAt: time.Now().UTC().Add(-3 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return srv, a
}

func TestHealthJSONStaleFields(t *testing.T) {
	srv, _ := staleJob(t)
	var h struct {
		State      int `json:"state"`
		Components []struct {
			Component string `json:"component"`
			State     int    `json:"state"`
			Stale     bool   `json:"stale"`
			LastState *int   `json:"last_state"`
		} `json:"components"`
	}
	decodeBody(t, do(t, http.MethodGet, srv.URL+"/api/health", nil), &h)
	if h.State != int(core.StateDown) || len(h.Components) != 1 {
		t.Fatalf("health = %+v", h)
	}
	c := h.Components[0]
	if !c.Stale || c.State != int(core.StateDown) || c.LastState == nil || *c.LastState != int(core.StateOperational) {
		t.Fatalf("component = %+v", c)
	}
}

func TestStatusPageShowsStale(t *testing.T) {
	srv, _ := staleJob(t)
	for _, path := range []string{"/status", "/"} {
		resp := do(t, http.MethodGet, srv.URL+path, nil)
		body := readAll(t, resp)
		if !strings.Contains(body, "stale (down)") || !strings.Contains(body, "dot down stale") {
			t.Errorf("%s: missing stale marker:\n%s", path, body)
		}
		if strings.Contains(body, "dot operational") {
			t.Errorf("%s: stale row shows operational dot", path)
		}
		if strings.Contains(body, "Check now") {
			t.Errorf("%s: push row has Check now button", path)
		}
	}
}

// Credentials inside a URL are hidden on reads, survive an unchanged round
// trip, are still used by checks, and never follow an edit to another host.
func TestComponentURLCredentialsHidden(t *testing.T) {
	srv, a := newTestServer(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "user" || p != "hunter2" || r.URL.Query().Get("token") != "sekrit" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer target.Close()
	raw := strings.Replace(target.URL, "http://", "http://user:hunter2@", 1) + "/?token=sekrit"
	want := strings.Replace(target.URL, "http://", "http://[set]@", 1) + "/?token=[set]"

	leaks := func(where, body string) {
		t.Helper()
		if strings.Contains(body, "hunter2") || strings.Contains(body, "sekrit") {
			t.Errorf("%s leaked a credential: %s", where, body)
		}
	}
	comp := core.Component{Key: "svc", Provider: "http", Config: map[string]string{"url": raw}}
	leaks("create", readAll(t, do(t, http.MethodPost, srv.URL+"/api/components", comp)))
	for _, path := range []string{"/api/components/svc", "/api/components", "/status", "/"} {
		leaks(path, readAll(t, do(t, http.MethodGet, srv.URL+path, nil)))
	}
	var got core.Component
	decodeBody(t, do(t, http.MethodGet, srv.URL+"/api/components/svc", nil), &got)
	if got.Config["url"] != want {
		t.Fatalf("url = %q, want %q", got.Config["url"], want)
	}

	resp := do(t, http.MethodPut, srv.URL+"/api/components/svc", got)
	leaks("update", readAll(t, resp))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("round trip = %d, want 200", resp.StatusCode)
	}
	var chk core.Check
	decodeBody(t, do(t, http.MethodPost, srv.URL+"/api/components/svc/check", nil), &chk)
	if chk.State != core.StateOperational {
		t.Fatalf("check after round trip = %v %q, want operational", chk.State, chk.Message)
	}

	got.Config = map[string]string{"url": "http://[set]@evil.test/?token=[set]"}
	resp = do(t, http.MethodPut, srv.URL+"/api/components/svc", got)
	leaks("rejected update", readAll(t, resp))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("edited host = %d, want 400", resp.StatusCode)
	}
	if stored, _ := a.Status.GetComponent(context.Background(), "svc"); stored.Config["url"] != raw {
		t.Fatalf("stored url changed to %q", stored.Config["url"])
	}
}
