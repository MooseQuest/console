package status

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

const sweepInterval = 30 * time.Second

// fakeClock is the engine clock for sweeper tests. It is atomic so a test can
// move it while a Run goroutine reads it.
type fakeClock struct{ ns atomic.Int64 }

func (c *fakeClock) now() time.Time      { return time.Unix(0, c.ns.Load()).UTC() }
func (c *fakeClock) set(t time.Time)     { c.ns.Store(t.UnixNano()) }
func (c *fakeClock) add(d time.Duration) { c.ns.Add(int64(d)) }

// flakyStore wraps fakeStore with failure and interleaving hooks.
type flakyStore struct {
	*fakeStore
	failList   atomic.Bool
	failLatest atomic.Bool
	onList     func()                  // after a successful ListComponents
	onLatest   func(key string, n int) // before the nth LatestCheck of any key
	latestN    atomic.Int32
}

func (s *flakyStore) ListComponents(ctx context.Context) ([]core.Component, error) {
	if s.failList.Load() {
		return nil, errors.New("list down")
	}
	out, err := s.fakeStore.ListComponents(ctx)
	if s.onList != nil {
		s.onList()
	}
	return out, err
}

func (s *flakyStore) LatestChecks(ctx context.Context) ([]core.Check, error) {
	if s.failLatest.Load() {
		return nil, errors.New("checks down")
	}
	return s.fakeStore.LatestChecks(ctx)
}

func (s *flakyStore) LatestCheck(ctx context.Context, key string) (core.Check, error) {
	n := int(s.latestN.Add(1))
	if s.onLatest != nil {
		s.onLatest(key, n)
	}
	return s.fakeStore.LatestCheck(ctx, key)
}

type sweepFixture struct {
	t    *testing.T
	st   *flakyStore
	e    *Engine
	rec  *recorder
	clk  *fakeClock
	s    *Sweeper
	errs atomic.Int32
	base time.Time // three hours before real now, so Ingest's real clock reads as fresh later
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	f := &sweepFixture{t: t, st: &flakyStore{fakeStore: newFakeStore()}, rec: &recorder{}, clk: &fakeClock{}}
	f.base = time.Now().Add(-3 * time.Hour).Truncate(time.Second).UTC()
	f.clk.set(f.base)
	f.e = New(f.st, f.st)
	f.e.now = f.clk.now
	f.e.SetEmitter(f.rec.emit)
	f.s = NewSweeper(f.e, sweepInterval, func() { f.errs.Add(1) })
	return f
}

func (f *sweepFixture) push(key string, cfg map[string]string) core.Component {
	f.t.Helper()
	if cfg == nil {
		cfg = map[string]string{"stale_after": "1h"}
	}
	c := core.Component{Key: key, Name: "Job " + key, Provider: core.ProviderPush, Config: cfg, CreatedAt: f.base}
	if err := f.e.CreateComponent(context.Background(), c); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *sweepFixture) record(key string, state core.HealthState, at time.Time) {
	f.t.Helper()
	if err := f.st.RecordCheck(context.Background(), core.Check{Component: key, State: state, CheckedAt: at}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sweepFixture) sweep() { f.s.Sweep(context.Background()) }

// pastGrace seeds the sweeper at the current clock, then moves the clock to d
// after it (which must be past the grace period).
func (f *sweepFixture) seedAndAdvance(d time.Duration) {
	f.sweep()
	f.clk.add(d)
}

func (r *recorder) events() []core.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]core.Event(nil), r.evs...)
}

func TestSweepStaleEmitsOnce(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)

	f.seedAndAdvance(2 * time.Hour)
	f.sweep()
	evs := f.rec.events()
	if len(evs) != 1 {
		t.Fatalf("events = %+v, want exactly one", evs)
	}
	ev := evs[0]
	if ev.Type != core.EventComponentDown || ev.Component != "job" ||
		ev.Title != "Job job is stale (down)" ||
		ev.Message != "stale: no result for 2h0m0s; last reported operational" ||
		ev.From != core.StateOperational || ev.To != core.StateDown ||
		!ev.At.Equal(f.base.Add(time.Hour)) {
		t.Fatalf("event = %+v", ev)
	}
	for i := 0; i < 3; i++ {
		f.clk.add(time.Minute)
		f.sweep()
	}
	if n := len(f.rec.events()); n != 1 {
		t.Fatalf("%d events after repeat sweeps, want still 1", n)
	}
	if f.errs.Load() != 0 {
		t.Fatalf("errors = %d", f.errs.Load())
	}
}

func TestSweepRecoversAfterPush(t *testing.T) {
	t.Run("last pushed operational", func(t *testing.T) {
		f := newSweepFixture(t)
		f.push("job", nil)
		f.record("job", core.StateOperational, f.base)
		f.seedAndAdvance(2 * time.Hour)
		f.sweep() // stale event

		if _, err := f.e.Ingest(context.Background(), "job", core.StateOperational, "ok", nil, ""); err != nil {
			t.Fatal(err)
		}
		f.clk.set(time.Now().UTC())
		f.sweep()
		evs := f.rec.events()
		if len(evs) != 2 {
			t.Fatalf("events = %+v, want stale then recovered", evs)
		}
		rec := evs[1]
		if rec.Type != core.EventComponentRecovered || rec.Title != "Job job recovered (now operational)" ||
			rec.Message != "no longer stale" || rec.From != core.StateDown || rec.To != core.StateOperational {
			t.Fatalf("recovered = %+v", rec)
		}
		f.sweep()
		if n := len(f.rec.events()); n != 2 {
			t.Fatalf("%d events after another sweep, want 2", n)
		}
	})
	t.Run("last pushed down is announced by Ingest only", func(t *testing.T) {
		f := newSweepFixture(t)
		f.push("job", nil)
		f.record("job", core.StateDown, f.base)
		f.seedAndAdvance(2 * time.Hour)
		f.sweep() // stale event (new information: no result)

		if _, err := f.e.Ingest(context.Background(), "job", core.StateOperational, "ok", nil, ""); err != nil {
			t.Fatal(err)
		}
		f.clk.set(time.Now().UTC())
		f.sweep()
		recovered := 0
		for _, ev := range f.rec.events() {
			if ev.Type == core.EventComponentRecovered {
				recovered++
			}
		}
		if recovered != 1 || len(f.rec.events()) != 2 {
			t.Fatalf("events = %+v, want stale + exactly one recovered (from Ingest)", f.rec.events())
		}
	})
	t.Run("push to down is silent in the sweeper", func(t *testing.T) {
		f := newSweepFixture(t)
		f.push("job", nil)
		f.record("job", core.StateOperational, f.base)
		f.seedAndAdvance(2 * time.Hour)
		f.sweep()
		if _, err := f.e.Ingest(context.Background(), "job", core.StateDown, "bad", nil, ""); err != nil {
			t.Fatal(err)
		}
		f.clk.set(time.Now().UTC())
		before := len(f.rec.events())
		f.sweep()
		// Ingest announced operational -> down itself; the sweeper adds nothing.
		if got := len(f.rec.events()); got != before {
			t.Fatalf("sweeper emitted %d extra events", got-before)
		}
		if f.s.seen["job"].stale {
			t.Fatal("entry still stale")
		}
	})
	t.Run("raising stale_after recovers", func(t *testing.T) {
		f := newSweepFixture(t)
		c := f.push("job", nil)
		f.record("job", core.StateOperational, f.base)
		f.seedAndAdvance(2 * time.Hour)
		f.sweep()
		c.Config = map[string]string{"stale_after": "24h"}
		if err := f.e.UpdateComponent(context.Background(), c); err != nil {
			t.Fatal(err)
		}
		f.sweep()
		evs := f.rec.events()
		if len(evs) != 2 || evs[1].Type != core.EventComponentRecovered {
			t.Fatalf("events = %+v", evs)
		}
	})
}

func TestSweepDegradedStaleState(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", map[string]string{"stale_after": "1h", "stale_state": "degraded"})
	f.record("job", core.StateOperational, f.base)
	f.seedAndAdvance(2 * time.Hour)
	f.sweep()
	evs := f.rec.events()
	if len(evs) != 1 || evs[0].Type != core.EventComponentDegraded || evs[0].To != core.StateDegraded ||
		evs[0].Title != "Job job is stale (degraded)" {
		t.Fatalf("events = %+v", evs)
	}
}

func TestSweepNeverPushedComponent(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.seedAndAdvance(2 * time.Hour)
	f.sweep()
	evs := f.rec.events()
	if len(evs) != 1 {
		t.Fatalf("events = %+v", evs)
	}
	ev := evs[0]
	if ev.From != core.StateUnknown || ev.To != core.StateDown || !ev.At.Equal(f.base.Add(time.Hour)) ||
		!strings.HasSuffix(ev.Message, "last reported unknown") {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := f.e.Ingest(context.Background(), "job", core.StateOperational, "first", nil, ""); err != nil {
		t.Fatal(err)
	}
	f.clk.set(time.Now().UTC())
	f.sweep()
	evs = f.rec.events()
	if len(evs) != 2 || evs[1].Type != core.EventComponentRecovered {
		t.Fatalf("events = %+v, want stale then recovered", evs)
	}
}

// httpLike is a pull provider that must never be called by the sweeper.
type httpLike struct{ calls atomic.Int32 }

func (p *httpLike) Name() string { return "http" }
func (p *httpLike) Check(_ context.Context, c core.Component) core.Check {
	p.calls.Add(1)
	return core.Check{Component: c.Key, State: core.StateOperational}
}

func TestSweepIgnoresNonPush(t *testing.T) {
	f := newSweepFixture(t)
	p := &httpLike{}
	f.e.Register(p)
	ctx := context.Background()
	for _, k := range []string{"api", "web"} {
		if err := f.e.CreateComponent(ctx, core.Component{Key: k, Provider: "http", CreatedAt: f.base}); err != nil {
			t.Fatal(err)
		}
		f.record(k, core.StateDown, f.base) // looks ancient
	}
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)

	f.seedAndAdvance(2 * time.Hour)
	f.record("api", core.StateOperational, f.clk.now()) // a pull check recorded elsewhere
	f.sweep()
	f.clk.add(time.Hour)
	f.sweep()

	for _, ev := range f.rec.events() {
		if ev.Component != "job" {
			t.Fatalf("event for non-push component: %+v", ev)
		}
	}
	if p.calls.Load() != 0 {
		t.Fatalf("provider called %d times", p.calls.Load())
	}
	if len(f.s.seen) != 1 {
		t.Fatalf("tracking %d components, want only the push one", len(f.s.seen))
	}
}

func TestSweepStartupGrace(t *testing.T) {
	f := newSweepFixture(t)
	T := f.base.Add(3 * time.Hour)
	f.clk.set(T)
	f.push("already", nil) // stale at start
	f.record("already", core.StateOperational, f.base)
	f.push("inside", nil) // crosses 10s after start, inside the grace window
	f.record("inside", core.StateOperational, T.Add(-time.Hour+10*time.Second))
	f.push("later", nil) // crosses 30 minutes after start
	f.record("later", core.StateOperational, T.Add(-30*time.Minute))

	f.sweep() // sweep 0: seeds silently
	if n := len(f.rec.events()); n != 0 {
		t.Fatalf("%d events at sweep 0", n)
	}
	f.clk.add(15 * time.Second) // "inside" is stale now, grace not over
	f.sweep()
	if n := len(f.rec.events()); n != 0 {
		t.Fatalf("%d events inside the grace window", n)
	}
	f.clk.add(15 * time.Second) // exactly one interval after start
	f.sweep()
	evs := f.rec.events()
	if len(evs) != 1 || evs[0].Component != "inside" {
		t.Fatalf("events = %+v, want only the crossing from inside the window", evs)
	}
	f.clk.add(time.Hour)
	f.sweep()
	evs = f.rec.events()
	if len(evs) != 2 || evs[1].Component != "later" {
		t.Fatalf("events = %+v, want later announced, already never", evs)
	}
}

func TestSweepRestartReseeds(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)
	f.seedAndAdvance(2 * time.Hour)
	f.sweep() // first process announces stale
	if n := len(f.rec.events()); n != 1 {
		t.Fatalf("%d events, want 1", n)
	}

	s2 := NewSweeper(f.e, sweepInterval, nil) // restart: map is lost
	ctx := context.Background()
	s2.Sweep(ctx)
	f.clk.add(time.Minute)
	s2.Sweep(ctx)
	if n := len(f.rec.events()); n != 1 {
		t.Fatalf("restart re-announced: %d events", n)
	}
	if _, err := f.e.Ingest(ctx, "job", core.StateOperational, "back", nil, ""); err != nil {
		t.Fatal(err)
	}
	f.clk.set(time.Now().UTC())
	s2.Sweep(ctx)
	evs := f.rec.events()
	if len(evs) != 2 || evs[1].Type != core.EventComponentRecovered {
		t.Fatalf("events = %+v, want recovery after restart", evs)
	}
}

func TestSweepPushRaceSkips(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)
	f.seedAndAdvance(2 * time.Hour)

	// The sweep reads checks in bulk; its first per-key read is the confirm.
	// A push lands right before it.
	f.st.onLatest = func(key string, _ int) {
		f.st.onLatest = nil
		f.record(key, core.StateOperational, f.clk.now())
	}
	f.sweep()
	if evs := f.rec.events(); len(evs) != 0 {
		t.Fatalf("events = %+v, want none after the racing push", evs)
	}
	f.clk.add(time.Minute)
	f.sweep()
	if evs := f.rec.events(); len(evs) != 0 {
		t.Fatalf("events = %+v, want none on the next sweep either", evs)
	}
}

func TestSweepErrorCounted(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)

	f.st.failList.Store(true)
	f.sweep()
	if f.errs.Load() != 1 {
		t.Fatalf("errors = %d after list failure, want 1", f.errs.Load())
	}
	f.st.failList.Store(false)
	f.st.failLatest.Store(true)
	f.sweep()
	if f.errs.Load() != 2 {
		t.Fatalf("errors = %d after read failure, want 2", f.errs.Load())
	}
	f.st.failLatest.Store(false)

	// A failed pass must not count as the seed pass: the next good one seeds
	// silently, and later ones work normally.
	f.sweep()
	f.clk.add(2 * time.Hour)
	f.sweep()
	if f.errs.Load() != 2 || len(f.rec.events()) != 1 {
		t.Fatalf("errors=%d events=%+v, want 2 errors and a stale event", f.errs.Load(), f.rec.events())
	}
}

func TestSweepConfirmReadErrorSkips(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)
	f.seedAndAdvance(2 * time.Hour)
	// Fail only the per-key confirm read; the bulk read still works.
	orig := f.e.checks
	f.e.checks = confirmFails{orig}
	f.sweep()
	f.e.checks = orig
	if len(f.rec.events()) != 0 || f.errs.Load() != 1 {
		t.Fatalf("events=%+v errors=%d, want no event and one error", f.rec.events(), f.errs.Load())
	}
	f.sweep()
	if len(f.rec.events()) != 1 {
		t.Fatalf("events = %+v, want the stale event on the retry", f.rec.events())
	}
}

type confirmFails struct {
	inner interface {
		RecordCheck(context.Context, core.Check) error
		LatestCheck(context.Context, string) (core.Check, error)
		LatestChecks(context.Context) ([]core.Check, error)
	}
}

func (c confirmFails) RecordCheck(ctx context.Context, ch core.Check) error {
	return c.inner.RecordCheck(ctx, ch)
}
func (c confirmFails) LatestCheck(context.Context, string) (core.Check, error) {
	return core.Check{}, errors.New("read failed")
}
func (c confirmFails) LatestChecks(ctx context.Context) ([]core.Check, error) {
	return c.inner.LatestChecks(ctx)
}

func TestSweepNilEmitter(t *testing.T) {
	f := newSweepFixture(t)
	f.e.SetEmitter(nil)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)
	f.seedAndAdvance(2 * time.Hour)
	f.sweep()
	if !f.s.seen["job"].stale {
		t.Fatal("state not tracked without an emitter")
	}
	f.record("job", core.StateOperational, f.clk.now())
	f.sweep()
	if f.s.seen["job"].stale || len(f.rec.events()) != 0 {
		t.Fatalf("seen=%+v events=%+v", f.s.seen["job"], f.rec.events())
	}
}

func TestSweepDisabledIsSingleWriter(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)
	off := NewSweeper(f.e, 0, nil) // a replica with CONSOLE_STALE_SWEEP_INTERVAL=0
	off.Run(context.Background())  // returns at once; would hang the test otherwise
	if off.seeded {
		t.Fatal("disabled sweeper swept")
	}
	f.seedAndAdvance(2 * time.Hour)
	f.sweep()
	off.Run(context.Background())
	if n := len(f.rec.events()); n != 1 {
		t.Fatalf("%d events, want exactly one", n)
	}
}

// fakeTicker lets a test drive Run's loop.
type fakeTicker struct {
	c       chan time.Time
	stopped atomic.Bool
}

func useFakeTicker(s *Sweeper) *fakeTicker {
	ft := &fakeTicker{c: make(chan time.Time)}
	s.newTicker = func(time.Duration) (<-chan time.Time, func()) {
		return ft.c, func() { ft.stopped.Store(true) }
	}
	return ft
}

func TestSweeperRunStopsOnCancel(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	listed := make(chan struct{}, 8)
	f.st.onList = func() { listed <- struct{}{} }
	ft := useFakeTicker(f.s)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()

	<-listed // sweep 0 ran
	ft.c <- f.clk.now()
	<-listed // the tick was swept
	cancel()
	<-done // Run returned; the test would time out otherwise
	if !ft.stopped.Load() {
		t.Fatal("ticker not stopped")
	}

	// Already-cancelled context: Run returns without hanging.
	f.s = NewSweeper(f.e, sweepInterval, nil)
	useFakeTicker(f.s)
	done2 := make(chan struct{})
	go func() { defer close(done2); f.s.Run(ctx) }()
	<-done2
}

func TestSweeperRunSweepsOnTick(t *testing.T) {
	f := newSweepFixture(t)
	f.push("job", nil)
	f.record("job", core.StateOperational, f.base)
	ft := useFakeTicker(f.s)
	emitted := make(chan core.Event, 4)
	f.e.SetEmitter(func(ev core.Event) { emitted <- ev })
	listed := make(chan struct{}, 8)
	f.st.onList = func() { listed <- struct{}{} }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()

	<-listed // sweep 0 seeded at base
	f.clk.add(2 * time.Hour)
	ft.c <- f.clk.now()
	ev := <-emitted
	if ev.Type != core.EventComponentDown {
		t.Fatalf("event = %+v", ev)
	}
	cancel()
	<-done
}
