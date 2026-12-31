package status

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

func u64(n uint64) *uint64 { return &n }

func seqEngine(t *testing.T) (*Engine, *fakeStore) {
	t.Helper()
	st := newFakeStore()
	e := New(st, st)
	if err := e.CreateComponent(context.Background(), core.Component{Key: "a"}); err != nil {
		t.Fatal(err)
	}
	return e, st
}

func TestIngestAtSeqHighWater(t *testing.T) {
	ctx := context.Background()
	e, st := seqEngine(t)
	steps := []struct {
		seq     *uint64
		applied bool
	}{
		{u64(10), true},
		{u64(10), false}, // repeat
		{u64(9), false},  // lower
		{u64(11), true},
		{nil, true}, // no seq always applies
		{nil, true},
		{u64(11), false},
		{u64(0), false}, // 0 is not above the mark
	}
	want := 0
	for i, s := range steps {
		_, applied, err := e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", s.seq, nil)
		if err != nil || applied != s.applied {
			t.Fatalf("step %d: applied=%v err=%v, want applied=%v", i, applied, err, s.applied)
		}
		if s.applied {
			want++
		}
	}
	if len(st.records) != want {
		t.Errorf("recorded %d checks, want %d", len(st.records), want)
	}
}

func TestIngestAtSeqIsPerComponent(t *testing.T) {
	ctx := context.Background()
	e, _ := seqEngine(t)
	if err := e.CreateComponent(ctx, core.Component{Key: "b"}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "b"} {
		if _, applied, err := e.IngestAt(ctx, k, core.StateOperational, "", nil, "", u64(5), nil); err != nil || !applied {
			t.Fatalf("%s: applied=%v err=%v", k, applied, err)
		}
	}
}

func TestIngestAtFirstSeqZeroApplies(t *testing.T) {
	e, _ := seqEngine(t)
	if _, applied, err := e.IngestAt(context.Background(), "a", core.StateOperational, "", nil, "", u64(0), nil); err != nil || !applied {
		t.Fatalf("seq 0 first: applied=%v err=%v", applied, err)
	}
}

func TestIngestAtValidationMatchesIngest(t *testing.T) {
	ctx := context.Background()
	e, st := seqEngine(t)
	for name, f := range map[string]func() error{
		"state":   func() error { _, _, err := e.IngestAt(ctx, "a", 9, "", nil, "", u64(1), nil); return err },
		"unit":    func() error { _, _, err := e.IngestAt(ctx, "a", 0, "", nil, "ms", u64(1), nil); return err },
		"missing": func() error { _, _, err := e.IngestAt(ctx, "zz", 0, "", nil, "", u64(1), nil); return err },
	} {
		err := f()
		if name == "missing" {
			if !errors.Is(err, core.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if !errors.Is(err, ErrInvalidIngest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A rejected record must not consume the sequence number.
	if _, applied, err := e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", u64(1), nil); err != nil || !applied {
		t.Fatalf("seq 1 after rejects: applied=%v err=%v", applied, err)
	}
	if len(st.records) != 1 {
		t.Errorf("records = %d", len(st.records))
	}
}

// flakyChecks fails the first RecordCheck, then succeeds.
type flakyChecks struct {
	*fakeStore
	failed atomic.Bool
}

func (f *flakyChecks) RecordCheck(ctx context.Context, c core.Check) error {
	if !f.failed.Swap(true) {
		return errors.New("disk full")
	}
	return f.fakeStore.RecordCheck(ctx, c)
}

func TestIngestAtStoreFailureReleasesSeq(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	e := New(st, &flakyChecks{fakeStore: st})
	if err := e.CreateComponent(ctx, core.Component{Key: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.IngestAt(ctx, "a", core.StateDown, "", nil, "", u64(7), nil); err == nil {
		t.Fatal("expected store error")
	}
	// The retry of the same seq must apply, not be reported as a duplicate.
	if _, applied, err := e.IngestAt(ctx, "a", core.StateDown, "", nil, "", u64(7), nil); err != nil || !applied {
		t.Fatalf("retry: applied=%v err=%v", applied, err)
	}
}

func TestIngestAtConcurrentSameSeqAppliesOnce(t *testing.T) {
	ctx := context.Background()
	e, st := seqEngine(t)
	var wg sync.WaitGroup
	var applied atomic.Int32
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", u64(42), nil); err == nil && ok {
				applied.Add(1)
			}
		}()
	}
	wg.Wait()
	if applied.Load() != 1 || len(st.records) != 1 {
		t.Errorf("applied %d, recorded %d; want exactly 1", applied.Load(), len(st.records))
	}
}

func TestIngestAtConcurrentIncreasingSeq(t *testing.T) {
	ctx := context.Background()
	e, st := seqEngine(t)
	var wg sync.WaitGroup
	for i := uint64(1); i <= 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", u64(i), nil)
		}()
	}
	wg.Wait()
	e.seqMu.Lock()
	mark := e.seqs["a"]
	e.seqMu.Unlock()
	if mark != 50 {
		t.Errorf("high-water mark = %d, want 50", mark)
	}
	if n := len(st.records); n < 1 || n > 50 {
		t.Errorf("records = %d", n)
	}
}

func TestDeleteComponentClearsSeqMark(t *testing.T) {
	ctx := context.Background()
	e, _ := seqEngine(t)
	if _, _, err := e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", u64(100), nil); err != nil {
		t.Fatal(err)
	}
	if err := e.DeleteComponent(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateComponent(ctx, core.Component{Key: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, applied, err := e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", u64(1), nil); err != nil || !applied {
		t.Fatalf("after recreate: applied=%v err=%v", applied, err)
	}
	e.seqMu.Lock()
	n := len(e.seqs)
	e.seqMu.Unlock()
	if n != 1 {
		t.Errorf("seq map size = %d", n)
	}
}

func TestHasComponents(t *testing.T) {
	ctx := context.Background()
	e, _ := seqEngine(t)
	if err := e.CreateComponent(ctx, core.Component{Key: "b"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		keys []string
		want string
	}{
		{nil, ""},
		{[]string{"a"}, ""},
		{[]string{"a", "b", "a"}, ""},
		{[]string{"a", "x", "y"}, "x"},
		{[]string{"y", "a"}, "y"},
	} {
		got, err := e.HasComponents(ctx, tc.keys)
		if err != nil || got != tc.want {
			t.Errorf("HasComponents(%v) = %q, %v; want %q", tc.keys, got, err, tc.want)
		}
	}
}

func TestIngestObservedAt(t *testing.T) {
	ctx := context.Background()
	e, st := seqEngine(t)

	// Plain Ingest never carries an observation time.
	if _, err := e.Ingest(ctx, "a", core.StateOperational, "", nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := st.records[0]; got.ObservedAt != nil {
		t.Fatalf("Ingest recorded observed_at %v, want nil", got.ObservedAt)
	}

	// IngestAt stores the given time in UTC, beside the server-clock CheckedAt.
	obs := time.Now().Add(-6 * time.Hour).In(time.FixedZone("x", 5*3600))
	check, applied, err := e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", nil, &obs)
	if err != nil || !applied {
		t.Fatalf("IngestAt: applied=%v err=%v", applied, err)
	}
	rec := st.records[1]
	if rec.ObservedAt == nil || !rec.ObservedAt.Equal(obs) || rec.ObservedAt.Location() != time.UTC {
		t.Fatalf("recorded observed_at = %v, want %v in UTC", rec.ObservedAt, obs.UTC())
	}
	if rec.CheckedAt.Before(obs.Add(5*time.Hour)) || time.Since(rec.CheckedAt) > time.Minute {
		t.Errorf("CheckedAt = %v, want the server clock, not the observed time", rec.CheckedAt)
	}
	if check.ObservedAt == nil || !check.ObservedAt.Equal(obs) {
		t.Errorf("returned check observed_at = %v", check.ObservedAt)
	}
	// The caller's time is copied, not aliased.
	obs = obs.Add(time.Hour)
	if rec.ObservedAt.Equal(obs) {
		t.Error("recorded observed_at aliases the caller's value")
	}

	// A duplicate (seq) records nothing, so nothing is stored for it.
	before := len(st.records)
	for i := 0; i < 2; i++ {
		_, applied, err := e.IngestAt(ctx, "a", core.StateOperational, "", nil, "", u64(50), &obs)
		if err != nil || applied != (i == 0) {
			t.Fatalf("seq pass %d: applied=%v err=%v", i, applied, err)
		}
	}
	if len(st.records) != before+1 {
		t.Errorf("recorded %d new checks, want 1", len(st.records)-before)
	}
}
