package status

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

func TestIngestRecordsCheckWithServerTime(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	if err := e.CreateComponent(ctx, core.Component{Key: "job.nightly", Provider: "push", Config: map[string]string{"stale_after": "1h"}}); err != nil {
		t.Fatal(err)
	}

	before := time.Now().UTC().Add(-time.Second)
	check, err := e.Ingest(ctx, "job.nightly", core.StateDegraded, "slow", nil, "")
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if check.CheckedAt.Before(before) || check.CheckedAt.After(time.Now().UTC().Add(time.Second)) {
		t.Fatalf("CheckedAt = %v, want server now", check.CheckedAt)
	}
	latest, err := st.LatestCheck(ctx, "job.nightly")
	if err != nil {
		t.Fatal(err)
	}
	if latest.State != core.StateDegraded || latest.Message != "slow" {
		t.Fatalf("latest = %+v", latest)
	}
}

func TestIngestValidation(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	_ = e.CreateComponent(ctx, core.Component{Key: "a"})

	for _, state := range []core.HealthState{-1, 4, 99} {
		if _, err := e.Ingest(ctx, "a", state, "", nil, ""); !errors.Is(err, ErrInvalidIngest) {
			t.Errorf("state %d: err = %v, want ErrInvalidIngest", state, err)
		}
	}
	if _, err := e.Ingest(ctx, "a", core.StateDown, strings.Repeat("x", MaxIngestMessage+1), nil, ""); !errors.Is(err, ErrInvalidIngest) {
		t.Errorf("long message: err = %v", err)
	}
	if _, err := e.Ingest(ctx, "a", core.StateDown, strings.Repeat("x", MaxIngestMessage), nil, ""); err != nil {
		t.Errorf("max-length message rejected: %v", err)
	}
	if _, err := e.Ingest(ctx, "missing", core.StateDown, "", nil, ""); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("missing component: err = %v, want ErrNotFound", err)
	}
	if st.recordCount() != 1 {
		t.Errorf("recorded %d checks, want only the valid one", st.recordCount())
	}
}

func TestIngestEmitsSameEventsAsRun(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	rec := &recorder{}
	e.SetEmitter(rec.emit)
	ctx := context.Background()
	_ = e.CreateComponent(ctx, core.Component{Key: "api", Name: "API"})

	steps := []core.HealthState{core.StateOperational, core.StateDown, core.StateDown, core.StateOperational, core.StateDegraded}
	for _, s := range steps {
		if _, err := e.Ingest(ctx, "api", s, "", nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	want := []core.EventType{core.EventComponentDown, core.EventComponentRecovered, core.EventComponentDegraded}
	got := rec.types()
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events = %v, want %v", got, want)
		}
	}
}

// failingChecks is a check store whose writes fail.
type failingChecks struct{ *fakeStore }

func (failingChecks) RecordCheck(context.Context, core.Check) error {
	return errors.New("disk full")
}

func TestIngestReportsStoreFailure(t *testing.T) {
	st := newFakeStore()
	e := New(st, failingChecks{st})
	ctx := context.Background()
	if err := e.CreateComponent(ctx, core.Component{Key: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Ingest(ctx, "a", core.StateDown, "", nil, ""); err == nil {
		t.Fatal("Ingest succeeded although the result was not stored")
	}
}

func TestIngestStoresValuesAndUnit(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	if err := e.CreateComponent(ctx, core.Component{Key: "q", Provider: "push", Config: map[string]string{"stale_after": "1h"}}); err != nil {
		t.Fatal(err)
	}
	vals := map[string]float64{"depth": 12, "ratio": 0.1}
	check, err := e.Ingest(ctx, "q", core.StateOperational, "", vals, "jobs")
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if check.Unit != "jobs" || check.Values["depth"] != 12 || check.Values["ratio"] != 0.1 {
		t.Fatalf("returned check = %+v", check)
	}
	latest, err := st.LatestCheck(ctx, "q")
	if err != nil {
		t.Fatal(err)
	}
	if latest.Unit != "jobs" || len(latest.Values) != 2 || latest.Values["depth"] != 12 {
		t.Fatalf("recorded check = %+v", latest)
	}
}

func TestIngestRejectsInvalidValues(t *testing.T) {
	st := newFakeStore()
	e := New(st, st)
	ctx := context.Background()
	if err := e.CreateComponent(ctx, core.Component{Key: "q"}); err != nil {
		t.Fatal(err)
	}
	seventeen := map[string]float64{}
	for i := 0; i < 17; i++ {
		seventeen["v"+strings.Repeat("a", i)] = 1
	}
	cases := map[string]struct {
		values map[string]float64
		unit   string
	}{
		"17 values":           {seventeen, ""},
		"bad name":            {map[string]float64{"Bad.Name": 1}, ""},
		"NaN":                 {map[string]float64{"a": math.NaN()}, ""},
		"Inf":                 {map[string]float64{"a": math.Inf(1)}, ""},
		"long unit":           {map[string]float64{"a": 1}, strings.Repeat("u", 17)},
		"unit without values": {nil, "ms"},
	}
	for name, tc := range cases {
		if _, err := e.Ingest(ctx, "q", core.StateOperational, "", tc.values, tc.unit); !errors.Is(err, ErrInvalidIngest) {
			t.Errorf("%s: err = %v, want ErrInvalidIngest", name, err)
		}
	}
	if n := st.recordCount(); n != 0 {
		t.Fatalf("recorded %d checks after invalid pushes, want 0", n)
	}
}
