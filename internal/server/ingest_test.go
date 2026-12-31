package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// countingChecks wraps the check store: it counts RecordCheck calls and can be
// told to fail the Nth call (1-based).
type countingChecks struct {
	*sqlite.Store
	mu     sync.Mutex
	calls  int
	failAt int
}

func (c *countingChecks) RecordCheck(ctx context.Context, ck core.Check) error {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	if c.failAt != 0 && n == c.failAt {
		return errors.New("disk full")
	}
	return c.Store.RecordCheck(ctx, ck)
}

func (c *countingChecks) recorded() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type ingestEnv struct {
	h      http.Handler
	app    *app.App
	checks *countingChecks
	logs   *bytes.Buffer
	rec    *obs.Memory
	events []core.Event
}

func newIngestEnv(t *testing.T, cfg config.Config, authz func(context.Context, auth.Principal, string) error) *ingestEnv {
	t.Helper()
	st, err := sqlite.Open(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	e := &ingestEnv{checks: &countingChecks{Store: st}, logs: &bytes.Buffer{}, rec: obs.NewMemory()}
	cfg.Metrics = true
	a := &app.App{
		Obs: e.rec, Config: cfg, Store: st, History: st,
		Flags:  flags.New(st),
		Status: status.New(st, e.checks),
	}
	a.Status.SetEmitter(func(ev core.Event) { e.events = append(e.events, ev) })
	t.Cleanup(func() { _ = a.Close() })
	e.app = a
	s := New(a).WithLogger(NewLogger(e.logs, "text")).WithAuthenticator(authnWithIngest())
	// These tests use an env-defined ingest token, which the default
	// allow-list authorizer denies (no key id); they exercise the handler, not
	// the list, so install a permissive authorizer unless a test supplies one.
	// The real default is covered by ingest_allow_test.go.
	if authz == nil {
		authz = func(context.Context, auth.Principal, string) error { return nil }
	}
	s.WithIngestAuthorizer(authz)
	e.h = s.Handler()
	for _, key := range []string{"job.nightly", "job.hourly"} {
		if err := a.Status.CreateComponent(context.Background(), core.Component{Key: key, Name: key, Provider: "push", Config: map[string]string{"stale_after": "1h"}}); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *ingestEnv) post(token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/ingest", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	return rr
}

type outResult struct {
	Index      int    `json:"index"`
	Key        string `json:"key"`
	Outcome    string `json:"outcome"`
	CheckedAt  string `json:"checked_at"`
	ObservedAt string `json:"observed_at"`
}
type outBody struct {
	Error   string      `json:"error"`
	Results []outResult `json:"results"`
}

func parseOut(t *testing.T, rr *httptest.ResponseRecorder) outBody {
	t.Helper()
	var b outBody
	if err := json.Unmarshal(rr.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	return b
}

func rec(key string, state int, extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return fmt.Sprintf(`{"kind":"result","key":%q,"state":%d%s}`, key, state, extra)
}

func batch(recs ...string) string { return `{"records":[` + strings.Join(recs, ",") + `]}` }

func TestIngestHappyBatch(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	obsAt := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	rr := e.post(tokIngest, batch(
		rec("job.nightly", 0, `"message":"ok","seq":1767225600001,"observed_at":"`+obsAt+`"`),
		rec("job.hourly", 2, `"values":{"queue_depth":3},"unit":"jobs"`),
	))
	if rr.Code != 200 {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	b := parseOut(t, rr)
	if len(b.Results) != 2 || b.Results[0].Outcome != "applied" || b.Results[1].Outcome != "applied" ||
		b.Results[0].Key != "job.nightly" || b.Results[1].Index != 1 {
		t.Fatalf("results = %+v", b.Results)
	}
	if b.Results[0].ObservedAt != obsAt || b.Results[1].ObservedAt != "" || b.Results[0].CheckedAt == "" {
		t.Errorf("echo wrong: %+v", b.Results)
	}
	ck := e.app.Status.Evaluate(context.Background(), core.Component{Key: "job.hourly", Provider: "push", Config: map[string]string{"stale_after": "1h"}})
	if ck.State != core.StateDegraded || ck.Values["queue_depth"] != 3 || ck.Unit != "jobs" {
		t.Errorf("stored check = %+v", ck)
	}
	// The same staleness evaluation as the single route: a fresh push is not stale.
	if ck.Stale {
		t.Errorf("fresh ingest evaluated as stale: %+v", ck)
	}
	if got := e.checks.recorded(); got != 2 {
		t.Errorf("recorded %d checks, want 2", got)
	}
	if !strings.Contains(rr.Header().Get("Content-Type"), "application/json") {
		t.Errorf("content type %q", rr.Header().Get("Content-Type"))
	}
}

func TestIngestScopesAccepted(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	for _, tok := range []string{tokIngest, tokWrite, tokAdmin} {
		if rr := e.post(tok, batch(rec("job.nightly", 0, ""))); rr.Code != 200 {
			t.Errorf("token %s: %d %s", tok, rr.Code, rr.Body.String())
		}
	}
	for tok, want := range map[string]int{tokEval: 403, tokRead: 403, "": 401, "csk_wrong": 401} {
		if rr := e.post(tok, batch(rec("job.nightly", 0, ""))); rr.Code != want {
			t.Errorf("token %q: %d, want %d", tok, rr.Code, want)
		}
	}
	if got := e.checks.recorded(); got != 3 {
		t.Errorf("recorded %d, want 3 (refused tokens must store nothing)", got)
	}
}

func TestIngestBadRequests(t *testing.T) {
	now := time.Now().UTC()
	ts := func(d time.Duration) string { return `"observed_at":"` + now.Add(d).Format(time.RFC3339) + `"` }
	for _, tc := range []struct {
		name, body, wantErr string
	}{
		{"not json", `nope`, "invalid ingest JSON"},
		{"empty body", ``, "invalid ingest JSON"},
		{"trailing data", batch(rec("job.nightly", 0, "")) + ` {}`, "invalid ingest JSON"},
		{"unknown envelope field", `{"records":[` + rec("job.nightly", 0, "") + `],"extra":1}`, "invalid ingest JSON"},
		{"records missing", `{}`, "records is required"},
		{"records null", `{"records":null}`, "records is required"},
		{"records empty", `{"records":[]}`, "records must not be empty"},
		{"records wrong type", `{"records":{"a":1}}`, "invalid ingest JSON"},
		{"record not an object", `{"records":[5]}`, "records[0]: record must be a JSON object"},
		{"kind missing", `{"records":[{"key":"job.nightly","state":0}]}`, "records[0]: kind is required"},
		{"kind empty", `{"records":[{"kind":"","key":"job.nightly","state":0}]}`, "records[0]: kind is required"},
		{"unknown kind", batch(rec("job.nightly", 0, ""), `{"kind":"zzz","key":"a"}`), "records[1]: unknown kind (supported: result, session)"},
		{"unknown record field", batch(rec("job.nightly", 0, `"bogus":1`)), "records[0]: unknown field"},
		{"checked_at rejected", batch(rec("job.nightly", 0, `"checked_at":"2030-01-01T00:00:00Z"`)), "records[0]: unknown field"},
		{"state string", `{"records":[{"kind":"result","key":"job.nightly","state":"up"}]}`, `records[0]: field "state" has the wrong type`},
		{"state missing", `{"records":[{"kind":"result","key":"job.nightly"}]}`, "records[0]: state is required"},
		{"state 4", batch(rec("job.nightly", 4, "")), "records[0]: state must be 0..3"},
		{"state negative", batch(rec("job.nightly", -1, "")), "records[0]: state must be 0..3"},
		{"key empty", batch(rec("", 0, "")), "records[0]: key is required"},
		{"key missing", `{"records":[{"kind":"result","state":0}]}`, "records[0]: key is required"},
		{"key too long", batch(rec(strings.Repeat("k", 254), 0, "")), "records[0]: key is longer than 253 bytes"},
		{"key control char", `{"records":[{"kind":"result","key":"a\nb","state":0}]}`, "records[0]: key contains invalid characters"},
		{"message over cap", batch(rec("job.nightly", 0, `"message":"`+strings.Repeat("m", status.MaxIngestMessage+1)+`"`)), "message longer than"},
		{"seq negative", batch(rec("job.nightly", 0, `"seq":-1`)), `records[0]: field "seq" has the wrong type`},
		{"seq fractional", batch(rec("job.nightly", 0, `"seq":1.5`)), `records[0]: field "seq" has the wrong type`},
		{"unit without values", batch(rec("job.nightly", 0, `"unit":"ms"`)), "unit requires values"},
		{"bad value name", batch(rec("job.nightly", 0, `"values":{"Bad Name":1}`)), "invalid value name"},
		{"too many values", batch(rec("job.nightly", 0, `"values":{`+manyValues(status.MaxValues+1)+`}`)), "at most"},
		{"observed_at not rfc3339", batch(rec("job.nightly", 0, `"observed_at":"yesterday"`)), "records[0]: observed_at must be an RFC 3339 time"},
		{"observed_at too old", batch(rec("job.nightly", 0, ""), rec("job.nightly", 0, ts(-25*time.Hour))), "records[1]: observed_at is outside the accepted window"},
		{"observed_at too far ahead", batch(rec("job.nightly", 0, ts(10*time.Minute))), "records[0]: observed_at is outside the accepted window"},
		{"values entry wrong type", batch(rec("job.nightly", 0, `"values":{"q":"x"}`)), `records[0]: field "values" has the wrong type`},
		{"bad second record", batch(rec("job.nightly", 0, ""), rec("job.hourly", 9, "")), "records[1]: state must be 0..3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newIngestEnv(t, config.Config{}, nil)
			rr := e.post(tokIngest, tc.body)
			if rr.Code != 400 {
				t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
			}
			if got := parseOut(t, rr).Error; !strings.Contains(got, tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", got, tc.wantErr)
			}
			if n := e.checks.recorded(); n != 0 {
				t.Errorf("a rejected batch stored %d checks", n)
			}
			if len(e.events) != 0 {
				t.Errorf("a rejected batch emitted %d events", len(e.events))
			}
		})
	}
}

func manyValues(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`"v%d":%d`, i, i)
	}
	return strings.Join(parts, ",")
}

func TestIngestErrorsDoNotEchoValues(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	for _, body := range []string{
		`{"records":[{"kind":"SECRETKIND","key":"x"}]}`,
		`{"records":[{"kind":"result","key":"x","state":0,"observed_at":"SECRETSTAMP"}]}`,
		`{"records":[{"kind":"result","key":"x","state":"SECRETSTATE"}]}`,
		`{"records":[{"kind":"result","key":"x","state":0,"SECRETFIELD":1}]}`,
		`{"records":[{"kind":"result","key":"x","state":0,"values":{"SECRETVALNAME":"x"}}]}`,
	} {
		rr := e.post(tokIngest, body)
		if rr.Code != 400 || strings.Contains(rr.Body.String(), "SECRET") {
			t.Errorf("%s -> %d %s", body, rr.Code, rr.Body.String())
		}
	}
}

func TestIngestCaps(t *testing.T) {
	t.Run("batch over max is 400 and stores nothing", func(t *testing.T) {
		e := newIngestEnv(t, config.Config{IngestMaxBatch: 2}, nil)
		rr := e.post(tokIngest, batch(rec("job.nightly", 0, ""), rec("job.nightly", 0, ""), rec("job.nightly", 0, "")))
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), "records: at most 2") {
			t.Fatalf("got %d %s", rr.Code, rr.Body.String())
		}
		if e.checks.recorded() != 0 {
			t.Error("stored checks")
		}
		if rr := e.post(tokIngest, batch(rec("job.nightly", 0, ""), rec("job.nightly", 0, ""))); rr.Code != 200 {
			t.Errorf("batch at max = %d", rr.Code)
		}
	})
	t.Run("default max is 100", func(t *testing.T) {
		e := newIngestEnv(t, config.Config{}, nil)
		recs := func(n int) string {
			parts := make([]string, n)
			for i := range parts {
				parts[i] = rec("job.nightly", 0, "")
			}
			return batch(parts...)
		}
		if rr := e.post(tokIngest, recs(100)); rr.Code != 200 {
			t.Errorf("100 records = %d: %s", rr.Code, rr.Body.String())
		}
		if rr := e.post(tokIngest, recs(101)); rr.Code != 400 {
			t.Errorf("101 records = %d, want 400", rr.Code)
		}
	})
	t.Run("oversized body is 413", func(t *testing.T) {
		e := newIngestEnv(t, config.Config{IngestMaxBatch: 2}, nil)
		// Cap is 4 KiB + 2*2 KiB = 8192 bytes.
		big := batch(rec("job.nightly", 0, `"message":"`+strings.Repeat("m", 9000)+`"`))
		rr := e.post(tokIngest, big)
		if rr.Code != 413 {
			t.Fatalf("got %d, want 413", rr.Code)
		}
		if e.checks.recorded() != 0 {
			t.Error("stored checks")
		}
		// Trailing garbage past the cap is also 413, not a stored batch.
		pad := batch(rec("job.nightly", 0, "")) + strings.Repeat(" ", 9000)
		if rr := e.post(tokIngest, pad); rr.Code != 413 {
			t.Errorf("padded body = %d, want 413", rr.Code)
		}
		// Just under the cap still works.
		ok := batch(rec("job.nightly", 0, `"message":"`+strings.Repeat("m", 900)+`"`))
		if rr := e.post(tokIngest, ok); rr.Code != 200 {
			t.Errorf("small body = %d", rr.Code)
		}
	})
	t.Run("body cap scales with the batch size", func(t *testing.T) {
		e := newIngestEnv(t, config.Config{IngestMaxBatch: 1000}, nil)
		// 20 KiB is far above the cap of a 2-record deployment but fine here.
		body := batch(rec("job.nightly", 0, `"message":"`+strings.Repeat("m", 1000)+`"`)) + strings.Repeat(" ", 20<<10)
		if rr := e.post(tokIngest, body); rr.Code != 200 {
			t.Errorf("got %d: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestIngestObservedAtWindow(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	now := time.Now().UTC()
	for _, d := range []time.Duration{-23 * time.Hour, -time.Minute, 0, 2 * time.Minute} {
		at := now.Add(d).Format(time.RFC3339)
		rr := e.post(tokIngest, batch(rec("job.nightly", 0, `"observed_at":"`+at+`"`)))
		if rr.Code != 200 {
			t.Errorf("observed_at %v: %d %s", d, rr.Code, rr.Body.String())
			continue
		}
		if got := parseOut(t, rr).Results[0].ObservedAt; got != at {
			t.Errorf("echoed observed_at = %q, want %q", got, at)
		}
	}
	// A non-UTC offset is normalized to UTC in the echo.
	off := now.In(time.FixedZone("x", 3*3600)).Format(time.RFC3339)
	rr := e.post(tokIngest, batch(rec("job.nightly", 0, `"observed_at":"`+off+`"`)))
	if got := parseOut(t, rr).Results[0].ObservedAt; got != now.Format(time.RFC3339) {
		t.Errorf("offset echo = %q, want %q", got, now.Format(time.RFC3339))
	}
	for _, d := range []time.Duration{-25 * time.Hour, 6 * time.Minute, 48 * time.Hour} {
		at := now.Add(d).Format(time.RFC3339)
		if rr := e.post(tokIngest, batch(rec("job.nightly", 0, `"observed_at":"`+at+`"`))); rr.Code != 400 {
			t.Errorf("observed_at %v: %d, want 400", d, rr.Code)
		}
	}
	// observed_at never changes the stored check time: checked_at is the server's.
	ck, _ := e.app.Store.LatestCheck(context.Background(), "job.nightly")
	if time.Since(ck.CheckedAt) > time.Minute {
		t.Errorf("checked_at = %v, want the server clock", ck.CheckedAt)
	}
}

func TestIngestUnknownComponent404NothingApplied(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	rr := e.post(tokIngest, batch(rec("job.nightly", 2, ""), rec("missing.service", 0, "")))
	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "missing.service") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if e.checks.recorded() != 0 || len(e.events) != 0 {
		t.Errorf("recorded %d, events %d; want none", e.checks.recorded(), len(e.events))
	}
}

func TestIngestSeqDedupe(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	post := func(rs ...string) outBody {
		rr := e.post(tokIngest, batch(rs...))
		if rr.Code != 200 {
			t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
		}
		return parseOut(t, rr)
	}
	if b := post(rec("job.nightly", 0, `"seq":10`)); b.Results[0].Outcome != "applied" {
		t.Fatalf("first: %+v", b)
	}
	before := e.checks.recorded()
	b := post(rec("job.nightly", 0, `"seq":10`))
	if b.Results[0].Outcome != "duplicate" || b.Results[0].CheckedAt != "" {
		t.Errorf("repeat seq: %+v", b.Results[0])
	}
	if b := post(rec("job.nightly", 0, `"seq":9`)); b.Results[0].Outcome != "duplicate" {
		t.Errorf("lower seq: %+v", b.Results[0])
	}
	if e.checks.recorded() != before {
		t.Errorf("duplicates created %d checks", e.checks.recorded()-before)
	}
	if b := post(rec("job.nightly", 0, `"seq":11`)); b.Results[0].Outcome != "applied" {
		t.Errorf("higher seq: %+v", b.Results[0])
	}
	// Per component.
	if b := post(rec("job.hourly", 0, `"seq":10`)); b.Results[0].Outcome != "applied" {
		t.Errorf("other component, same seq: %+v", b.Results[0])
	}
	// Without seq, a repeat applies each time.
	n := e.checks.recorded()
	post(rec("job.nightly", 0, ""))
	post(rec("job.nightly", 0, ""))
	if e.checks.recorded() != n+2 {
		t.Errorf("no-seq repeats recorded %d, want 2", e.checks.recorded()-n)
	}
	// Same seq twice inside one batch: second is a duplicate, order preserved.
	b = post(rec("job.hourly", 0, `"seq":50`), rec("job.hourly", 0, `"seq":50`), rec("job.hourly", 0, `"seq":51`))
	got := []string{b.Results[0].Outcome, b.Results[1].Outcome, b.Results[2].Outcome}
	if strings.Join(got, ",") != "applied,duplicate,applied" {
		t.Errorf("in-batch outcomes = %v", got)
	}
}

func TestIngestAuthorizerHook(t *testing.T) {
	var seen []string
	var principals []auth.Principal
	deny := errors.New("no")
	e := newIngestEnv(t, config.Config{}, func(_ context.Context, p auth.Principal, key string) error {
		seen = append(seen, key)
		principals = append(principals, p)
		if key == "job.hourly" {
			return deny
		}
		return nil
	})
	rr := e.post(tokIngest, batch(rec("job.nightly", 0, ""), rec("job.hourly", 0, "")))
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), "job.hourly") || !strings.Contains(rr.Body.String(), "records[1]") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if e.checks.recorded() != 0 || len(e.events) != 0 {
		t.Errorf("a refused batch applied something (%d checks)", e.checks.recorded())
	}
	if len(principals) == 0 || principals[0].Scope != auth.Ingest || !strings.HasPrefix(principals[0].Name, "ingest-") {
		t.Errorf("authorizer principal = %+v", principals)
	}
	if !strings.Contains(e.logs.String(), "key=job.hourly") {
		t.Errorf("403 log line should carry the offending key:\n%s", e.logs.String())
	}
	// The hook runs before the existence check, so a forbidden key is 403 even if it also does not exist.
	if rr := e.post(tokIngest, batch(rec("job.nightly", 0, ""))); rr.Code != 200 {
		t.Errorf("allowed batch = %d", rr.Code)
	}
}

func TestIngestStoreFailureMidBatch(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	e.checks.failAt = 2
	rr := e.post(tokIngest, batch(
		rec("job.nightly", 0, `"seq":1`),
		rec("job.hourly", 0, `"seq":1`),
		rec("job.nightly", 0, `"seq":2`),
	))
	if rr.Code != 500 {
		t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
	}
	b := parseOut(t, rr)
	var got []string
	for _, r := range b.Results {
		got = append(got, r.Outcome)
	}
	if strings.Join(got, ",") != "applied,failed,not_attempted" || b.Error == "" {
		t.Errorf("outcomes = %v, error %q", got, b.Error)
	}
	if strings.Contains(rr.Body.String(), "disk full") {
		t.Error("store error text leaked to the client")
	}
	// Retrying the whole batch: seq'd items already applied are duplicates, the
	// failed one applies (its seq mark was released).
	rr = e.post(tokIngest, batch(
		rec("job.nightly", 0, `"seq":1`),
		rec("job.hourly", 0, `"seq":1`),
		rec("job.nightly", 0, `"seq":2`),
	))
	b = parseOut(t, rr)
	got = got[:0]
	for _, r := range b.Results {
		got = append(got, r.Outcome)
	}
	if rr.Code != 200 || strings.Join(got, ",") != "duplicate,applied,applied" {
		t.Errorf("retry = %d %v", rr.Code, got)
	}
}

func TestIngestEmitsTransitionOnce(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	e.post(tokIngest, batch(rec("job.nightly", 3, `"seq":1,"message":"boom"`), rec("job.nightly", 3, `"seq":2`)))
	if len(e.events) != 1 || e.events[0].Type != core.EventComponentDown || e.events[0].Component != "job.nightly" {
		t.Fatalf("events = %+v", e.events)
	}
	// A duplicate must not emit.
	e.post(tokIngest, batch(rec("job.nightly", 0, `"seq":2`)))
	if len(e.events) != 1 {
		t.Errorf("duplicate emitted: %+v", e.events)
	}
	e.post(tokIngest, batch(rec("job.nightly", 1, `"seq":3`)))
	if len(e.events) != 2 || e.events[1].Type != core.EventComponentRecovered {
		t.Errorf("events = %+v", e.events)
	}
}

func TestIngestParityWithResultRoute(t *testing.T) {
	// The same payload yields the same stored check through either route.
	e := newIngestEnv(t, config.Config{}, nil)
	ctx := context.Background()
	vals := `"message":"m","values":{"queue_depth":4,"lag":0.5},"unit":"s"`
	if rr := e.post(tokIngest, batch(rec("job.nightly", 2, vals))); rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	viaBatch, _ := e.app.Store.LatestCheck(ctx, "job.nightly")

	req := httptest.NewRequest("POST", "/api/components/job.hourly/result", strings.NewReader(`{"state":2,`+vals+`}`))
	req.Header.Set("Authorization", "Bearer "+tokWrite)
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	viaSingle, _ := e.app.Store.LatestCheck(ctx, "job.hourly")
	if viaBatch.State != viaSingle.State || viaBatch.Message != viaSingle.Message || viaBatch.Unit != viaSingle.Unit ||
		len(viaBatch.Values) != len(viaSingle.Values) || viaBatch.Values["lag"] != viaSingle.Values["lag"] {
		t.Errorf("batch %+v vs single %+v", viaBatch, viaSingle)
	}
}

func TestIngestLogsAndMetrics(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	obsAt := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	e.post(tokIngest, batch(
		rec("job.nightly", 0, `"seq":1,"message":"TOPSECRET-MESSAGE","observed_at":"`+obsAt+`"`),
		rec("job.nightly", 0, `"seq":1`),
	))
	e.post(tokIngest, batch(rec("job.nightly", 9, `"message":"TOPSECRET-MESSAGE"`)))
	e.post(tokIngest, batch(rec("nope.example", 0, `"message":"TOPSECRET-MESSAGE"`)))

	logs := e.logs.String()
	for _, banned := range []string{"TOPSECRET-MESSAGE", tokIngest, obsAt, "Bearer"} {
		if strings.Contains(logs, banned) {
			t.Errorf("logs contain %q:\n%s", banned, logs)
		}
	}
	var line string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "msg=ingest ") && strings.Contains(l, "applied=1") {
			line = l
		}
	}
	for _, want := range []string{"principal=ingest-1-", "key_id=-", "records=2", "applied=1", "duplicate=1", "status=200", "request_id="} {
		if !strings.Contains(line, want) {
			t.Errorf("ingest log line missing %q: %q", want, line)
		}
	}
	if !strings.Contains(logs, "key=nope.example") {
		t.Errorf("404 line should name the key:\n%s", logs)
	}

	var sb strings.Builder
	if err := e.rec.WritePrometheus(&sb); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`console_ingest_records_total{outcome="applied"} 1`,
		`console_ingest_records_total{outcome="duplicate"} 1`,
		`console_ingest_records_total{outcome="rejected"} 2`,
	} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(sb.String(), "nightly") && strings.Contains(sb.String(), "console_ingest_records_total{outcome=\"applied\",") {
		t.Error("ingest metric must not carry key-derived labels")
	}
}

func TestIngestAuthDisabled(t *testing.T) {
	// With no authenticator the route is open like every other and the
	// authorizer (which needs a principal) is not consulted.
	st, err := sqlite.Open(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	a := &app.App{Store: st, Flags: flags.New(st), Status: status.New(st, st)}
	t.Cleanup(func() { _ = a.Close() })
	_ = a.Status.CreateComponent(context.Background(), core.Component{Key: "job.nightly", Provider: "push", Config: map[string]string{"stale_after": "1h"}})
	called := false
	h := New(a).WithIngestAuthorizer(func(context.Context, auth.Principal, string) error { called = true; return errors.New("no") }).Handler()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/api/ingest", strings.NewReader(batch(rec("job.nightly", 0, "")))))
	if rr.Code != 200 || called {
		t.Errorf("got %d, authorizer called=%v", rr.Code, called)
	}
}

func TestIngestRegistryKinds(t *testing.T) {
	if len(ingestKinds) != 2 || ingestKinds["result"].decode == nil || ingestKinds["session"].decode == nil {
		t.Errorf("registry = %v", ingestKinds)
	}
}
