package core

import (
	"errors"
	"testing"
	"time"
)

func pushComp(cfg map[string]string) Component {
	return Component{Key: "job.nightly", Provider: ProviderPush, Config: cfg, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func TestParseStaleConfig(t *testing.T) {
	tests := []struct {
		name    string
		comp    Component
		push    bool
		wantErr bool
		after   time.Duration
		state   HealthState
	}{
		{"missing", pushComp(nil), true, true, 0, 0},
		{"zero", pushComp(map[string]string{"stale_after": "0s"}), true, true, 0, 0},
		{"negative", pushComp(map[string]string{"stale_after": "-5m"}), true, true, 0, 0},
		{"garbage", pushComp(map[string]string{"stale_after": "abc"}), true, true, 0, 0},
		{"valid default down", pushComp(map[string]string{"stale_after": "5m"}), true, false, 5 * time.Minute, StateDown},
		{"degraded", pushComp(map[string]string{"stale_after": "5m", "stale_state": "degraded"}), true, false, 5 * time.Minute, StateDegraded},
		{"explicit down", pushComp(map[string]string{"stale_after": "5m", "stale_state": "down"}), true, false, 5 * time.Minute, StateDown},
		{"up rejected", pushComp(map[string]string{"stale_after": "5m", "stale_state": "up"}), true, true, 0, 0},
		{"case sensitive", pushComp(map[string]string{"stale_after": "5m", "stale_state": "Down"}), true, true, 0, 0},
		{"non-push ignored", Component{Key: "a", Provider: "http", Config: map[string]string{"stale_after": "abc"}}, false, false, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, push, err := ParseStaleConfig(tt.comp)
			if push != tt.push {
				t.Fatalf("push = %v, want %v", push, tt.push)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("err %v does not wrap ErrInvalid", err)
			}
			if err == nil && (cfg.After != tt.after || (tt.push && cfg.State != tt.state)) {
				t.Fatalf("cfg = %+v", cfg)
			}
		})
	}
}

func TestEvaluateStale(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	comp := pushComp(map[string]string{"stale_after": "1h"})
	comp.CreatedAt = now.Add(-30 * time.Minute)
	checkAt := func(d time.Duration, st HealthState) *Check {
		return &Check{Component: comp.Key, State: st, Message: "ok", CheckedAt: now.Add(-d)}
	}

	t.Run("fresh", func(t *testing.T) {
		got := EvaluateStale(comp, checkAt(time.Minute, StateOperational), now)
		if got.Stale || got.State != StateOperational || got.LastState != nil || got.Message != "ok" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("exactly at stale_after is not stale", func(t *testing.T) {
		if got := EvaluateStale(comp, checkAt(time.Hour, StateOperational), now); got.Stale {
			t.Fatalf("stale at boundary: %+v", got)
		}
	})
	t.Run("one ns past is stale", func(t *testing.T) {
		got := EvaluateStale(comp, checkAt(time.Hour+1, StateOperational), now)
		if !got.Stale || got.State != StateDown || got.LastState == nil || *got.LastState != StateOperational {
			t.Fatalf("got %+v", got)
		}
		if !got.CheckedAt.Equal(now.Add(-time.Hour - 1)) {
			t.Fatalf("CheckedAt moved: %v", got.CheckedAt)
		}
	})
	// Staleness is keyed on CheckedAt (the server clock). A collector's
	// observed_at, skewed either way, neither keeps a component fresh nor makes
	// it stale, and it passes through untouched.
	t.Run("skewed old observed_at with a fresh checked_at is not stale", func(t *testing.T) {
		c := checkAt(time.Minute, StateOperational)
		old := now.Add(-48 * time.Hour)
		c.ObservedAt = &old
		got := EvaluateStale(comp, c, now)
		if got.Stale || got.State != StateOperational || got.ObservedAt == nil || !got.ObservedAt.Equal(old) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("future observed_at with an old checked_at is stale", func(t *testing.T) {
		c := checkAt(2*time.Hour, StateOperational)
		future := now.Add(4 * time.Minute)
		c.ObservedAt = &future
		got := EvaluateStale(comp, c, now)
		if !got.Stale || got.State != StateDown || got.ObservedAt == nil || !got.ObservedAt.Equal(future) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("degraded stale state", func(t *testing.T) {
		c := comp
		c.Config = map[string]string{"stale_after": "1h", "stale_state": "degraded"}
		got := EvaluateStale(c, checkAt(2*time.Hour, StateDown), now)
		if !got.Stale || got.State != StateDegraded || *got.LastState != StateDown {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("never pushed within window", func(t *testing.T) {
		got := EvaluateStale(comp, nil, now)
		if got.Stale || got.State != StateUnknown || got.Component != comp.Key {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("never pushed past window", func(t *testing.T) {
		c := comp
		c.CreatedAt = now.Add(-2 * time.Hour)
		got := EvaluateStale(c, nil, now)
		if !got.Stale || got.State != StateDown || got.LastState != nil || !got.CheckedAt.Equal(c.CreatedAt) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("non-push untouched", func(t *testing.T) {
		c := Component{Key: "api", Provider: "http"}
		in := checkAt(100*time.Hour, StateOperational)
		got := EvaluateStale(c, in, now)
		if got.Stale || got.State != StateOperational || got.Message != "ok" {
			t.Fatalf("got %+v", got)
		}
	})
}
