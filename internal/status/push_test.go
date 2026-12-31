package status

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

type countingProvider struct{ calls atomic.Int32 }

func (p *countingProvider) Name() string { return core.ProviderPush }
func (p *countingProvider) Check(_ context.Context, c core.Component) core.Check {
	p.calls.Add(1)
	return core.Check{Component: c.Key, State: core.StateOperational}
}

var pushCfg = map[string]string{"stale_after": "1h"}

func TestPushProviderNeverProbed(t *testing.T) {
	st := newFakeStore()
	p := &countingProvider{}
	e := New(st, st, p)
	ctx := context.Background()
	comp := core.Component{Key: "job", Provider: core.ProviderPush, Config: pushCfg, CreatedAt: time.Now()}
	if err := e.CreateComponent(ctx, comp); err != nil {
		t.Fatal(err)
	}
	got := e.Run(ctx, comp)
	if got.Component != "job" {
		t.Fatalf("Run = %+v", got)
	}
	checks, err := e.RunAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(checks) != 0 {
		t.Fatalf("RunAll returned %d checks, want 0", len(checks))
	}
	if p.calls.Load() != 0 || st.recordCount() != 0 {
		t.Fatalf("calls=%d recorded=%d, want 0 and 0", p.calls.Load(), st.recordCount())
	}
}

func TestRunDoesNotOverwritePushedState(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	comp := core.Component{Key: "job", Provider: core.ProviderPush, Config: pushCfg, CreatedAt: time.Now()}
	_ = e.CreateComponent(ctx, comp)
	if _, err := e.Ingest(ctx, "job", core.StateDegraded, "slow", nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := e.Run(ctx, comp); got.State != core.StateDegraded || got.Stale {
		t.Fatalf("Run = %+v", got)
	}
	if st.recordCount() != 1 {
		t.Fatalf("recorded %d, want 1", st.recordCount())
	}
}

func TestSnapshotReportsStale(t *testing.T) {
	st := newFakeStore()
	e := New(st, st, &fakeProvider{name: "fake", state: core.StateOperational})
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return base }

	_ = e.CreateComponent(ctx, core.Component{Key: "api", Provider: "fake", CreatedAt: base})
	_ = e.CreateComponent(ctx, core.Component{Key: "job", Provider: core.ProviderPush, Config: pushCfg, CreatedAt: base})
	e.Run(ctx, core.Component{Key: "api", Provider: "fake"})
	_ = st.RecordCheck(ctx, core.Check{Component: "job", State: core.StateOperational, CheckedAt: base})

	h, err := e.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.State == core.StateDown {
		t.Fatalf("fresh snapshot is down: %+v", h)
	}

	e.now = func() time.Time { return base.Add(2 * time.Hour) }
	h, err = e.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.State != core.StateDown {
		t.Fatalf("aggregate = %v, want down (stale beats operational http)", h.State)
	}
	var found bool
	for _, c := range h.Components {
		if c.Component == "job" {
			found = true
			if !c.Stale || c.State != core.StateDown || c.LastState == nil || *c.LastState != core.StateOperational {
				t.Fatalf("job = %+v", c)
			}
		}
		if c.Component == "api" && c.Stale {
			t.Fatalf("pull component marked stale: %+v", c)
		}
	}
	if !found {
		t.Fatal("job missing from snapshot")
	}
}

func TestSnapshotNeverPushedIncluded(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return base.Add(10 * time.Minute) }
	_ = e.CreateComponent(ctx, core.Component{Key: "job", Provider: core.ProviderPush, Config: pushCfg, CreatedAt: base})
	h, err := e.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Components) != 1 || h.Components[0].State != core.StateUnknown || h.Components[0].Stale {
		t.Fatalf("snapshot = %+v", h)
	}
	e.now = func() time.Time { return base.Add(2 * time.Hour) }
	h, _ = e.Snapshot(ctx)
	if !h.Components[0].Stale || h.State != core.StateDown {
		t.Fatalf("snapshot = %+v", h)
	}
}

func TestCreateComponentValidatesPush(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	for name, cfg := range map[string]map[string]string{
		"missing": nil, "bad": {"stale_after": "soon"}, "zero": {"stale_after": "0"},
		"bad state": {"stale_after": "1h", "stale_state": "up"},
	} {
		err := e.CreateComponent(ctx, core.Component{Key: "j-" + name, Provider: core.ProviderPush, Config: cfg})
		if !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if err := e.CreateComponent(ctx, core.Component{Key: "ok", Provider: core.ProviderPush, Config: pushCfg}); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateComponent(ctx, core.Component{Key: "pull", Provider: "http"}); err != nil {
		t.Fatalf("pull component rejected: %v", err)
	}
}

func TestUpdateComponentValidatesPush(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	_ = e.CreateComponent(ctx, core.Component{Key: "job", Provider: core.ProviderPush, Config: pushCfg})
	err := e.UpdateComponent(ctx, core.Component{Key: "job", Provider: core.ProviderPush})
	if !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	if err := e.UpdateComponent(ctx, core.Component{Key: "job", Provider: core.ProviderPush, Config: map[string]string{"stale_after": "2h"}}); err != nil {
		t.Fatal(err)
	}
}
