package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func captureLogs(t *testing.T) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

func newCheckApp(t *testing.T, days, maxRows int) *App {
	t.Helper()
	ctx := context.Background()
	a, err := New(ctx, config.Config{DB: "", CheckRetentionDays: days, CheckMaxRowsPerComponent: maxRows})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if a.History == nil {
		t.Fatal("sqlite app has no check history")
	}
	if err := a.Store.CreateComponent(ctx, core.Component{Key: "api"}); err != nil {
		t.Fatal(err)
	}
	return a
}

// seedChecks records n daily checks ending at now.
func seedChecks(t *testing.T, a *App, now time.Time, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		c := core.Check{Component: "api", State: core.StateOperational, Message: "SECRET-" + string(rune('a'+i)),
			CheckedAt: now.Add(-time.Duration(n-1-i) * 24 * time.Hour)}
		if err := a.Store.RecordCheck(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
}

func remaining(t *testing.T, a *App) int {
	t.Helper()
	cs, err := a.History.ListChecks(context.Background(), "api", time.Time{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(cs)
}

func TestCheckPruneOptions(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		days, maxRow int
		wantOK       bool
		wantBefore   time.Time
	}{
		{"default 30 days", 30, 0, true, now.Add(-30 * 24 * time.Hour)},
		{"forever", 0, 0, false, time.Time{}},
		{"cap only", 0, 50, true, time.Time{}},
		{"both", 7, 50, true, now.Add(-7 * 24 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &App{Config: config.Config{CheckRetentionDays: tc.days, CheckMaxRowsPerComponent: tc.maxRow}}
			o, ok := a.CheckPruneOptions(now)
			if ok != tc.wantOK || !o.Before.Equal(tc.wantBefore) || o.MaxPerComponent != tc.maxRow {
				t.Fatalf("opts = %+v ok=%v", o, ok)
			}
		})
	}
}

func TestPruneChecksOnceDeletesOldKeepsLatestAndLogsCountsOnly(t *testing.T) {
	logs := captureLogs(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	a := newCheckApp(t, 30, 0)
	seedChecks(t, a, now, 45) // days -44 .. 0: 14 are older than 30 days
	a.pruneChecksOnce(context.Background(), func() time.Time { return now })
	if got := remaining(t, a); got != 31 {
		t.Fatalf("remaining = %d, want 31 (30 days plus the boundary day)", got)
	}
	out := logs.String()
	if !strings.Contains(out, "checks pruned") || !strings.Contains(out, "deleted=14") {
		t.Errorf("log = %s", out)
	}
	if strings.Contains(out, "SECRET") || strings.Contains(out, "api") {
		t.Errorf("prune log carries row content: %s", out)
	}
}

func TestPruneKeepsComponentLatestEvenWhenAllOld(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	a := newCheckApp(t, 1, 0)
	seedChecks(t, a, now.Add(-400*24*time.Hour), 5)
	a.pruneChecksOnce(context.Background(), func() time.Time { return now })
	if got := remaining(t, a); got != 1 {
		t.Fatalf("remaining = %d, want only the latest", got)
	}
}

func TestCheckPrunerFirstPassWaitsAnInterval(t *testing.T) {
	a := newCheckApp(t, 30, 0)
	seedChecks(t, a, time.Now().UTC(), 1)
	// An ancient row that a pass at start would delete.
	old := core.Check{Component: "api", State: core.StateOperational, CheckedAt: time.Now().UTC().Add(-90 * 24 * time.Hour)}
	if err := a.Store.RecordCheck(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.runCheckPruneLoop(ctx, 300*time.Millisecond, time.Now) }()

	time.Sleep(100 * time.Millisecond)
	if got := remaining(t, a); got != 2 {
		t.Fatalf("pruned at startup: %d rows, want 2 before the first interval", got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for remaining(t, a) != 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := remaining(t, a); got != 1 {
		t.Fatalf("not pruned after the interval: %d rows", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not stop on cancel")
	}
}

func TestRunCheckPrunerReturnsWhenOffOrUnavailable(t *testing.T) {
	for name, a := range map[string]*App{
		"forever":    newCheckApp(t, 0, 0),
		"no history": {Config: config.Config{CheckRetentionDays: 30}},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			done := make(chan struct{})
			go func() { defer close(done); a.RunCheckPruner(context.Background()) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("RunCheckPruner blocked")
			}
			if !strings.Contains(logs.String(), "check retention") {
				t.Errorf("no retention line logged: %s", logs.String())
			}
		})
	}
}

func TestRunCheckPrunerAnnouncesRetention(t *testing.T) {
	logs := captureLogs(t)
	a := newCheckApp(t, 30, 100)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.RunCheckPruner(ctx) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	out := logs.String()
	for _, want := range []string{"retention=\"30 days\"", "max_rows_per_component=100", "first_prune_in=24h0m0s"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s: %s", want, out)
		}
	}
	if strings.Contains(out, "checks pruned") {
		t.Errorf("pruned at boot: %s", out)
	}
}
