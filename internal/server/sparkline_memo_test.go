package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

func TestSparkMemo(t *testing.T) {
	e := newSparkEnv(t, 60, false)
	e.seedMixed(t) // eligible: long and short (values); none, plain are not
	e.get(t, "/status/fragment", nil)
	if got := e.hist.calls.Load(); got != 2 {
		t.Fatalf("build 1 queried %d components, want 2", got)
	}

	e.clock.Add(6 * time.Second) // past the TTL, no new checks
	_, body := e.get(t, "/status/fragment", nil)
	if got := e.hist.calls.Load(); got != 2 {
		t.Errorf("build 2 queried again: %d calls", got)
	}
	if !strings.Contains(body, "<svg") {
		t.Error("memoized chart missing")
	}
	// A full page load bypasses the fragment cache but not the memo.
	e.get(t, "/status", nil)
	if got := e.hist.calls.Load(); got != 2 {
		t.Errorf("page load queried again: %d calls", got)
	}

	e.clock.Add(time.Second)
	if err := e.raw.RecordCheck(context.Background(), core.Check{Component: "long", State: core.StateOperational,
		CheckedAt: e.clock.Now(), Values: map[string]float64{"p95_ms": 50}, Unit: "ms"}); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(6 * time.Second)
	e.get(t, "/status/fragment", nil)
	if got := e.hist.calls.Load(); got != 3 {
		t.Errorf("one new check queried %d times in total, want 3", got)
	}

	e.s.spark.mu.Lock()
	_, has := e.s.spark.m["short"]
	e.s.spark.mu.Unlock()
	if !has {
		t.Fatal("precondition: short is memoized")
	}
	if r := e.send(t, http.MethodDelete, "/api/components/short", nil); r.StatusCode >= 300 {
		t.Fatalf("delete: %d", r.StatusCode)
	}
	e.clock.Add(6 * time.Second)
	e.get(t, "/status/fragment", nil)
	e.s.spark.mu.Lock()
	_, has = e.s.spark.m["short"]
	e.s.spark.mu.Unlock()
	if has {
		t.Error("a deleted component's memo entry survived")
	}
}

func TestSparkBudgetAndErrors(t *testing.T) {
	for _, mode := range []string{"error", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			e := newSparkEnv(t, 60, false)
			e.s.sparkBudget = 250 * time.Millisecond
			e.seedMixed(t)
			if mode == "error" {
				e.hist.fail.Store(true)
			} else {
				e.hist.block.Store(true)
			}
			for _, path := range []string{"/status", "/status/fragment"} {
				start := time.Now()
				resp, body := e.get(t, path, nil)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("%s: status %d", path, resp.StatusCode)
				}
				if time.Since(start) > 3*time.Second {
					t.Errorf("%s took %s", path, time.Since(start))
				}
				for _, bad := range []string{"<svg", "Trend", `id="refresh-error"`, "secret-dsn-detail"} {
					if strings.Contains(body, bad) {
						t.Errorf("%s: body has %q", path, bad)
					}
				}
				// Other rows are unaffected.
				if !strings.Contains(body, `id="component-plain"`) || !strings.Contains(body, `id="component-none"`) {
					t.Errorf("%s: rows missing", path)
				}
			}
			if !strings.Contains(e.log.String(), "status sparklines skipped") {
				t.Errorf("no warning logged:\n%s", e.log.String())
			}

			// The next build retries and recovers: nothing was memoized.
			e.hist.fail.Store(false)
			e.hist.block.Store(false)
			e.clock.Add(6 * time.Second)
			_, body := e.get(t, "/status/fragment", nil)
			if !strings.Contains(body, "<svg") {
				t.Error("chart did not come back after history recovered")
			}
		})
	}
}
