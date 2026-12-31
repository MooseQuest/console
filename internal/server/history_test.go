package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
)

func (e *ingestEnv) get(token, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	return rr
}

type historyBody struct {
	Checks []struct {
		State      int    `json:"state"`
		Message    string `json:"message"`
		CheckedAt  string `json:"checked_at"`
		ObservedAt string `json:"observed_at"`
	} `json:"checks"`
	Error string `json:"error"`
}

func parseHistory(t *testing.T, rr *httptest.ResponseRecorder) historyBody {
	t.Helper()
	var b historyBody
	if err := json.Unmarshal(rr.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	return b
}

// A batch record with observed_at is stored and round-trips through the
// history route and /api/health; checked_at stays the server clock.
func TestIngestObservedAtRoundTrip(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	obsAt := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	rr := e.post(tokIngest, batch(
		rec("job.nightly", 0, `"message":"with","observed_at":"`+obsAt.Format(time.RFC3339)+`"`),
		rec("job.nightly", 2, `"message":"without"`),
	))
	if rr.Code != 200 {
		t.Fatalf("ingest = %d: %s", rr.Code, rr.Body.String())
	}

	h := parseHistory(t, e.get(tokRead, "/api/components/job.nightly/checks"))
	if len(h.Checks) != 2 {
		t.Fatalf("history = %+v", h)
	}
	// Newest first: "without" (no observed_at), then "with".
	if h.Checks[0].Message != "without" || h.Checks[0].ObservedAt != "" {
		t.Errorf("newest = %+v, want no observed_at", h.Checks[0])
	}
	if h.Checks[1].Message != "with" || h.Checks[1].ObservedAt != obsAt.Format(time.RFC3339) {
		t.Errorf("older = %+v, want observed_at %s", h.Checks[1], obsAt.Format(time.RFC3339))
	}
	checked, err := time.Parse(time.RFC3339Nano, h.Checks[1].CheckedAt)
	if err != nil || time.Since(checked) > time.Minute {
		t.Errorf("checked_at = %q (err %v), want the server clock, not the observed time", h.Checks[1].CheckedAt, err)
	}

	hr := e.get(tokRead, "/api/health")
	if hr.Code != 200 {
		t.Fatalf("health = %d", hr.Code)
	}
	// job.nightly's latest check is the one without observed_at: the key is
	// omitted. job.hourly has no checks.
	if strings.Contains(hr.Body.String(), "observed_at") {
		t.Errorf("health shows observed_at for a check without one: %s", hr.Body.String())
	}
	if rr := e.post(tokIngest, batch(rec("job.hourly", 0, `"observed_at":"`+obsAt.Format(time.RFC3339)+`"`))); rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	hr = e.get(tokRead, "/api/health")
	if !strings.Contains(hr.Body.String(), `"observed_at":"`+obsAt.Format(time.RFC3339)+`"`) {
		t.Errorf("health lacks observed_at for the ingested check: %s", hr.Body.String())
	}
}

// The single result route never accepts observed_at, and stores NULL.
func TestResultRouteRejectsObservedAt(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	req := httptest.NewRequest("POST", "/api/components/job.nightly/result",
		strings.NewReader(`{"state":0,"observed_at":"`+time.Now().UTC().Format(time.RFC3339)+`"}`))
	req.Header.Set("Authorization", "Bearer "+tokWrite)
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("result with observed_at = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	if got := e.checks.recorded(); got != 0 {
		t.Errorf("recorded %d checks, want 0", got)
	}
	req = httptest.NewRequest("POST", "/api/components/job.nightly/result", strings.NewReader(`{"state":0}`))
	req.Header.Set("Authorization", "Bearer "+tokWrite)
	rr = httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	if rr.Code != 200 || strings.Contains(rr.Body.String(), "observed_at") {
		t.Errorf("plain result = %d %s", rr.Code, rr.Body.String())
	}
}

func TestHistoryRoute(t *testing.T) {
	e := newIngestEnv(t, config.Config{}, nil)
	ctx := context.Background()
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	for i := 0; i < 5; i++ {
		c := core.Check{Component: "job.nightly", State: core.StateOperational, Message: string(rune('a' + i)), CheckedAt: base.Add(time.Duration(i) * time.Hour / 2)}
		if err := e.app.Store.RecordCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("default is newest first", func(t *testing.T) {
		rr := e.get(tokRead, "/api/components/job.nightly/checks")
		h := parseHistory(t, rr)
		if rr.Code != 200 || len(h.Checks) != 5 || h.Checks[0].Message != "e" || h.Checks[4].Message != "a" {
			t.Fatalf("%d %+v", rr.Code, h)
		}
	})
	t.Run("limit", func(t *testing.T) {
		if h := parseHistory(t, e.get(tokRead, "/api/components/job.nightly/checks?limit=2")); len(h.Checks) != 2 || h.Checks[0].Message != "e" {
			t.Errorf("%+v", h)
		}
	})
	t.Run("since is inclusive", func(t *testing.T) {
		at := base.Add(time.Hour).Format(time.RFC3339) // third check
		if h := parseHistory(t, e.get(tokRead, "/api/components/job.nightly/checks?since="+at)); len(h.Checks) != 3 {
			t.Errorf("since %s: %+v", at, h)
		}
	})
	t.Run("empty history is an empty array", func(t *testing.T) {
		rr := e.get(tokRead, "/api/components/job.hourly/checks")
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"checks":[]`) {
			t.Errorf("%d %s", rr.Code, rr.Body.String())
		}
	})
	t.Run("validation", func(t *testing.T) {
		for _, q := range []string{"limit=0", "limit=1001", "limit=-1", "limit=abc", "limit=1.5", "since=yesterday", "since=2026-01-01"} {
			if rr := e.get(tokRead, "/api/components/job.nightly/checks?"+q); rr.Code != 400 {
				t.Errorf("?%s = %d, want 400", q, rr.Code)
			}
		}
		if rr := e.get(tokRead, "/api/components/job.nightly/checks?limit=1000"); rr.Code != 200 {
			t.Errorf("limit=1000 = %d, want 200", rr.Code)
		}
		if rr := e.get(tokRead, "/api/components/nope/checks"); rr.Code != 404 {
			t.Errorf("unknown component = %d, want 404", rr.Code)
		}
	})
	t.Run("scopes", func(t *testing.T) {
		for tok, want := range map[string]int{tokRead: 200, tokWrite: 200, tokAdmin: 200, tokEval: 403, tokIngest: 403, "": 401} {
			if rr := e.get(tok, "/api/components/job.nightly/checks"); rr.Code != want {
				t.Errorf("token %q = %d, want %d", tok, rr.Code, want)
			}
		}
	})
	t.Run("no history on the backend is 501", func(t *testing.T) {
		e.app.History = nil
		if rr := e.get(tokRead, "/api/components/job.nightly/checks"); rr.Code != http.StatusNotImplemented {
			t.Errorf("= %d, want 501", rr.Code)
		}
	})
}
