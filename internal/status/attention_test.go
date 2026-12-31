package status

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

// fakeSessions is an in-memory store.SessionStore. It filters by machine and
// state and returns newest first, like the real stores.
type fakeSessions struct {
	mu       sync.Mutex
	rows     []core.AgentSession
	failList error
	lists    int
}

func (f *fakeSessions) UpsertSession(_ context.Context, s core.AgentSession) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, r := range f.rows {
		if r.Machine == s.Machine && r.SessionID == s.SessionID {
			f.rows[i] = s
			return true, nil
		}
	}
	f.rows = append(f.rows, s)
	return true, nil
}

func (f *fakeSessions) ListSessions(_ context.Context, fl core.SessionFilter) ([]core.AgentSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if f.failList != nil {
		return nil, f.failList
	}
	var out []core.AgentSession
	for _, r := range f.rows {
		if fl.Machine != "" && r.Machine != fl.Machine {
			continue
		}
		if fl.State != "" && r.State != fl.State {
			continue
		}
		out = append(out, r)
	}
	// newest first
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].LastEventAt.After(out[j-1].LastEventAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

type attFixture struct {
	t    *testing.T
	st   *fakeStore
	ss   *fakeSessions
	e    *Engine
	clk  *fakeClock
	rec  *recorder
	base time.Time
}

func newAttFixture(t *testing.T, notify bool) *attFixture {
	t.Helper()
	f := &attFixture{t: t, st: newFakeStore(), ss: &fakeSessions{}, clk: &fakeClock{}, rec: &recorder{}}
	f.base = time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	f.clk.set(f.base)
	f.e = New(f.st, f.st)
	f.e.now = f.clk.now
	f.e.SetEmitter(f.rec.emit)
	f.e.SetSessions(f.ss)
	f.e.SetDerivedNotify(notify)
	return f
}

func (f *attFixture) put(machine, id, state string, at time.Time) {
	f.t.Helper()
	if _, err := f.ss.UpsertSession(context.Background(), core.AgentSession{Machine: machine, SessionID: id, State: state, LastEventAt: at,
		Name: "SNTL-name-1", Repo: "SNTL-repo-1", Worktree: "SNTL-wt-1"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *attFixture) refresh(machine string) AttentionOutcome {
	f.t.Helper()
	out, err := f.e.RefreshAttention(context.Background(), machine)
	if err != nil {
		f.t.Fatalf("RefreshAttention: %v", err)
	}
	return out
}

func (f *attFixture) latest(machine string) core.Check {
	f.t.Helper()
	c, err := f.st.LatestCheck(context.Background(), core.AttentionKey(machine))
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func TestAttentionLazyCreate(t *testing.T) {
	f := newAttFixture(t, false)
	if _, err := f.st.GetComponent(context.Background(), core.AttentionKey("machine-a")); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("component exists before the first refresh")
	}
	if got := f.refresh("machine-a"); got != AttentionWritten {
		t.Fatalf("outcome %q", got)
	}
	c, err := f.st.GetComponent(context.Background(), "claude.machine-a.attention")
	if err != nil {
		t.Fatal(err)
	}
	if c.Provider != core.ProviderPush || c.Name != "machine-a attention" || c.Group != "Agent sessions" {
		t.Errorf("component = %+v", c)
	}
	if c.Config["stale_after"] != "2m0s" || c.Config["stale_state"] != "degraded" || len(c.Config) != 2 {
		t.Errorf("config = %v", c.Config)
	}
	if c.Labels["console.derived"] != "attention" || c.Labels["machine"] != "machine-a" || len(c.Labels) != 2 {
		t.Errorf("labels = %v", c.Labels)
	}
	cfg, push, err := core.ParseStaleConfig(c)
	if err != nil || !push || cfg.After != 2*time.Minute || cfg.State != core.StateDegraded {
		t.Errorf("stale config = %+v %v %v", cfg, push, err)
	}
	ck := f.latest("machine-a")
	if ck.State != core.StateOperational || ck.Message != "none need you" || ck.Unit != "sessions" ||
		ck.Values["needs_you"] != 0 || ck.Values["failed"] != 0 {
		t.Errorf("first check = %+v", ck)
	}
}

func TestAttentionDegradesAndRecovers(t *testing.T) {
	f := newAttFixture(t, false)
	f.put("machine-a", "s1", core.SessionNeedsYou, f.base)
	f.put("machine-a", "s2", core.SessionFailed, f.base)
	f.put("machine-b", "s3", core.SessionNeedsYou, f.base)
	f.refresh("machine-a")
	ck := f.latest("machine-a")
	if ck.State != core.StateDegraded || ck.Message != "1 needs you, 1 failed" || ck.Values["needs_you"] != 1 || ck.Values["failed"] != 1 || ck.Values["attention"] != 2 {
		t.Errorf("check = %+v", ck)
	}
	f.put("machine-a", "s1", core.SessionWorking, f.base)
	f.clk.add(61 * time.Second)
	f.refresh("machine-a")
	ck = f.latest("machine-a")
	if ck.State != core.StateDegraded || ck.Message != "1 failed" {
		t.Errorf("after s1 resolved: %+v", ck)
	}
	// The failed window ends: 15m after the session's last event.
	f.clk.add(15 * time.Minute)
	f.refresh("machine-a")
	if ck = f.latest("machine-a"); ck.State != core.StateOperational || ck.Message != "none need you" {
		t.Errorf("after failed window: %+v", ck)
	}
}

func TestAttentionConfigNotRewritten(t *testing.T) {
	f := newAttFixture(t, false)
	f.refresh("machine-a")
	key := core.AttentionKey("machine-a")
	c, _ := f.st.GetComponent(context.Background(), key)
	c.Config["stale_after"] = "10m"
	c.Description = "operator edit"
	if err := f.e.UpdateComponent(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	f.clk.add(2 * time.Minute)
	f.refresh("machine-a")
	got, _ := f.st.GetComponent(context.Background(), key)
	if got.Config["stale_after"] != "10m" || got.Description != "operator edit" {
		t.Errorf("operator edit lost: %+v", got)
	}
}

func TestAttentionForeignComponentUntouched(t *testing.T) {
	f := newAttFixture(t, false)
	own := core.Component{Key: "claude.machine-a.attention", Name: "mine", Provider: core.ProviderPush,
		Config: map[string]string{"stale_after": "1h"}, Labels: map[string]string{"team": "x"}}
	if err := f.e.CreateComponent(context.Background(), own); err != nil {
		t.Fatal(err)
	}
	f.put("machine-a", "s1", core.SessionNeedsYou, f.base)
	if got := f.refresh("machine-a"); got != AttentionSkippedForeign {
		t.Fatalf("outcome %q", got)
	}
	got, _ := f.st.GetComponent(context.Background(), own.Key)
	if got.Name != "mine" || got.Config["stale_after"] != "1h" || got.Group != "" {
		t.Errorf("component changed: %+v", got)
	}
	if f.st.recordCount() != 0 {
		t.Error("a check was written to a component that is not derived")
	}
}

func TestAttentionWriteThrottle(t *testing.T) {
	f := newAttFixture(t, false)
	f.put("machine-a", "s1", core.SessionNeedsYou, f.base)
	if got := f.refresh("machine-a"); got != AttentionWritten {
		t.Fatalf("first: %q", got)
	}
	n := f.st.recordCount()
	f.clk.add(59 * time.Second)
	if got := f.refresh("machine-a"); got != AttentionUnchanged || f.st.recordCount() != n {
		t.Fatalf("same state inside 60s: %q, %d records (want %d)", got, f.st.recordCount(), n)
	}
	// A changed message writes at once.
	f.put("machine-a", "s2", core.SessionNeedsYou, f.base)
	if got := f.refresh("machine-a"); got != AttentionWritten || f.st.recordCount() != n+1 {
		t.Fatalf("changed message: %q, %d records", got, f.st.recordCount())
	}
	// Unchanged for 60s: writes again, so the component stays inside stale_after.
	f.clk.add(60 * time.Second)
	if got := f.refresh("machine-a"); got != AttentionWritten || f.st.recordCount() != n+2 {
		t.Fatalf("after 60s: %q, %d records", got, f.st.recordCount())
	}
}

func TestAttentionStaleAfterTwoMinutes(t *testing.T) {
	f := newAttFixture(t, false)
	f.refresh("machine-a")
	key := core.AttentionKey("machine-a")
	comp, _ := f.st.GetComponent(context.Background(), key)
	// The component's CreatedAt is the fake store's zero time; set it for the evaluator.
	comp.CreatedAt = f.base
	f.clk.add(2 * time.Minute)
	if c := f.e.Evaluate(context.Background(), comp); c.Stale {
		t.Fatalf("stale at exactly 2m: %+v", c)
	}
	f.clk.add(time.Second)
	c := f.e.Evaluate(context.Background(), comp)
	if !c.Stale || c.State != core.StateDegraded || c.LastState == nil || *c.LastState != core.StateOperational {
		t.Fatalf("after 2m1s: %+v", c)
	}
	// A refresh brings it back.
	f.refresh("machine-a")
	if c := f.e.Evaluate(context.Background(), comp); c.Stale {
		t.Fatalf("still stale after a refresh: %+v", c)
	}
}

func TestAttentionNoEmitByDefault(t *testing.T) {
	f := newAttFixture(t, false)
	f.refresh("machine-a")
	f.put("machine-a", "s1", core.SessionNeedsYou, f.base)
	f.clk.add(time.Minute)
	f.refresh("machine-a")
	if f.latest("machine-a").State != core.StateDegraded {
		t.Fatal("not degraded")
	}
	f.put("machine-a", "s1", core.SessionWorking, f.base)
	f.clk.add(time.Minute)
	f.refresh("machine-a")
	if got := f.rec.types(); len(got) != 0 {
		t.Fatalf("events emitted by default: %v", got)
	}
}

func TestAttentionEmitsWithOptIn(t *testing.T) {
	f := newAttFixture(t, true)
	f.refresh("machine-a") // unknown -> operational: quiet
	f.put("machine-a", "s1", core.SessionNeedsYou, f.base)
	f.clk.add(time.Minute)
	f.refresh("machine-a")
	f.put("machine-a", "s1", core.SessionWorking, f.base)
	f.clk.add(time.Minute)
	f.refresh("machine-a")
	got := f.rec.types()
	if len(got) != 2 || got[0] != core.EventComponentDegraded || got[1] != core.EventComponentRecovered {
		t.Fatalf("events = %v", got)
	}
	for _, ev := range f.rec.events() {
		if strings.Contains(ev.Title+ev.Message, "SNTL") {
			t.Errorf("event leaks a session value: %+v", ev)
		}
	}
}

func TestAttentionCap(t *testing.T) {
	f := newAttFixture(t, false)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	for i := 0; i < core.AttentionMaxComponents; i++ {
		if got := f.refresh(fmt.Sprintf("m%03d", i)); got != AttentionWritten {
			t.Fatalf("machine %d: %q", i, got)
		}
	}
	if got := f.refresh("one-too-many"); got != AttentionSkippedCap {
		t.Fatalf("over the cap: %q", got)
	}
	if _, err := f.st.GetComponent(context.Background(), core.AttentionKey("one-too-many")); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("component created over the cap")
	}
	// An existing machine still refreshes at the cap.
	f.clk.add(time.Minute)
	if got := f.refresh("m000"); got != AttentionWritten {
		t.Fatalf("existing machine at the cap: %q", got)
	}
	// A second skip inside the hour is counted but not logged again.
	f.refresh("another")
	if n := strings.Count(logs.String(), "cap reached"); n != 1 {
		t.Fatalf("%d warnings, want 1 (rate limited):\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "one-too-many") || strings.Contains(logs.String(), "another") || strings.Contains(logs.String(), "m000") {
		t.Errorf("cap warning names a machine:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "skipped_since_last_warning=1") {
		t.Errorf("warning has no count:\n%s", logs.String())
	}
	// After an hour the next skip warns again, with the count since.
	f.clk.add(time.Hour)
	f.refresh("yet-another")
	if n := strings.Count(logs.String(), "cap reached"); n != 2 {
		t.Fatalf("%d warnings after an hour, want 2", n)
	}
}

func TestAttentionNoSessionStoreIsSilentNoop(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	st := newFakeStore()
	e := New(st, st)
	e.SetSessions(nil)
	if e.HasSessions() {
		t.Fatal("HasSessions with no store")
	}
	out, err := e.RefreshAttention(context.Background(), "machine-a")
	if err != nil || out != AttentionNoop {
		t.Fatalf("got %q %v", out, err)
	}
	if comps, _ := st.ListComponents(context.Background()); len(comps) != 0 || st.recordCount() != 0 {
		t.Fatal("no-op created a component or a check")
	}
	if logs.Len() != 0 {
		t.Fatalf("no-op logged: %s", logs.String())
	}
}

// conflictStore makes the first GetComponent for a key miss and CreateComponent
// conflict, as when another replica created the component in between.
type conflictStore struct {
	*fakeStore
	key    string
	gets   int
	mu     sync.Mutex
	secret *core.Component
}

func (c *conflictStore) GetComponent(ctx context.Context, key string) (core.Component, error) {
	c.mu.Lock()
	c.gets++
	first := c.gets == 1
	c.mu.Unlock()
	if key == c.key && first {
		return core.Component{}, core.ErrNotFound
	}
	return c.fakeStore.GetComponent(ctx, key)
}

func TestAttentionCreateConflictTolerated(t *testing.T) {
	cs := &conflictStore{fakeStore: newFakeStore(), key: core.AttentionKey("machine-a")}
	// The "other replica" already created a derived component.
	_ = cs.fakeStore.CreateComponent(context.Background(), core.Component{Key: cs.key, Name: "machine-a attention", Provider: core.ProviderPush,
		Config: map[string]string{"stale_after": "5m"}, Labels: map[string]string{core.LabelDerived: core.DerivedAttention}})
	e := New(cs, cs)
	e.SetSessions(&fakeSessions{})
	out, err := e.RefreshAttention(context.Background(), "machine-a")
	if err != nil || out != AttentionWritten {
		t.Fatalf("got %q %v", out, err)
	}
	got, _ := cs.fakeStore.GetComponent(context.Background(), cs.key)
	if got.Config["stale_after"] != "5m" {
		t.Errorf("conflicting create overwrote the stored component: %v", got.Config)
	}
}

func TestAttentionErrorsNameOnlyTheStep(t *testing.T) {
	f := newAttFixture(t, false)
	f.ss.failList = errors.New("db: row (SNTL-sid, SNTL-name) exploded")
	_, err := f.e.RefreshAttention(context.Background(), "machine-a")
	var ae *AttentionError
	if !errors.As(err, &ae) || ae.Step != "read sessions" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "SNTL") {
		t.Errorf("error text leaks: %q", err.Error())
	}
}

func TestAttentionNeverTouchesSessionValues(t *testing.T) {
	f := newAttFixture(t, true)
	f.put("machine-a", "SNTL-sid-1", core.SessionNeedsYou, f.base)
	f.put("machine-a", "SNTL-sid-2", core.SessionFailed, f.base)
	f.refresh("machine-a")
	all := fmt.Sprintf("%+v %+v", f.st.comps, f.st.records)
	if strings.Contains(all, "SNTL") {
		t.Errorf("component or check holds a session value: %s", all)
	}
}

// TestSweeperSkipsDerivedByDefault: a silent collector makes the attention
// component stale, and the sweeper announces nothing unless the opt-in is set.
func TestSweeperSkipsDerivedByDefault(t *testing.T) {
	for _, tc := range []struct {
		name   string
		notify bool
		want   int
	}{{"default", false, 0}, {"opt-in", true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAttFixture(t, tc.notify)
			f.refresh("machine-a")
			// The store's zero CreatedAt would make the component look old; the
			// check time is what counts here.
			errs := 0
			sw := NewSweeper(f.e, sweepInterval, func() { errs++ })
			sw.Sweep(context.Background()) // seeds
			f.clk.add(sweepInterval + time.Second)
			sw.Sweep(context.Background()) // grace over, still fresh (31s)
			f.clk.add(2 * time.Minute)
			sw.Sweep(context.Background()) // stale
			got := f.rec.events()
			if len(got) != tc.want {
				t.Fatalf("%d events, want %d: %+v", len(got), tc.want, got)
			}
			if tc.want == 1 {
				ev := got[0]
				if ev.Type != core.EventComponentDegraded || ev.Component != "claude.machine-a.attention" || !strings.Contains(ev.Message, "stale:") {
					t.Errorf("event = %+v", ev)
				}
			}
			if errs != 0 {
				t.Errorf("%d sweep errors", errs)
			}
		})
	}
}
