package app

import (
	"context"
	"testing"
	"time"

	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
)

func newStaleTestApp(t *testing.T, interval time.Duration) *App {
	t.Helper()
	cfg := config.Default()
	cfg.DB = ":memory:"
	cfg.StaleSweepInterval = interval
	a, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func TestRunStaleSweeperReturnsAtIntervalZero(t *testing.T) {
	a := newStaleTestApp(t, 0)
	var events []core.Event
	a.Status.SetEmitter(func(ev core.Event) { events = append(events, ev) })
	done := make(chan struct{})
	go func() { defer close(done); a.RunStaleSweeper(context.Background()) }()
	<-done // would block forever if the sweeper started
	if len(events) != 0 {
		t.Fatalf("events = %+v", events)
	}
}

func TestRunStaleSweeperStopsOnCancel(t *testing.T) {
	a := newStaleTestApp(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.RunStaleSweeper(ctx) }()
	cancel()
	<-done
}
