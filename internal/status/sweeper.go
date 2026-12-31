package status

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/moosequest/console/internal/core"
)

// sweepEntry is the last effective state the sweeper saw for a push component.
type sweepEntry struct {
	stale      bool
	lastPushed core.HealthState
	staleState core.HealthState
}

// Sweeper watches push components for staleness and notifies when one goes
// stale and when it comes back. It keeps its only state in memory (the last
// seen effective state per component), so a restart announces nothing: the
// first sweep only seeds that state. Exactly one serve instance should run
// it; see docs/status.md.
//
// A Sweeper is owned by a single goroutine (Run, or the caller of Sweep) and
// is not safe for concurrent use.
type Sweeper struct {
	e        *Engine
	interval time.Duration
	onError  func()

	// newTicker builds the loop ticker; tests replace it.
	newTicker func(time.Duration) (<-chan time.Time, func())

	seen    map[string]sweepEntry
	seeded  bool
	started time.Time
}

// NewSweeper builds a Sweeper for e. interval is both the tick period and the
// startup grace period; Run does nothing when it is zero or negative. onError,
// when non-nil, is called once per failed sweep step (the app wires it to the
// console_notify_sent_total error counter; this package cannot import obs,
// which imports it).
func NewSweeper(e *Engine, interval time.Duration, onError func()) *Sweeper {
	return &Sweeper{
		e:        e,
		interval: interval,
		onError:  onError,
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		},
		seen: make(map[string]sweepEntry),
	}
}

// Run sweeps once immediately, then on every tick of the interval, until ctx
// is cancelled. It blocks and returns at once when the interval is not
// positive.
func (s *Sweeper) Run(ctx context.Context) {
	if s.interval <= 0 {
		return
	}
	tick, stop := s.newTicker(s.interval)
	defer stop()
	s.Sweep(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			s.Sweep(ctx)
		}
	}
}

// Sweep runs one pass. The first pass only seeds state and emits nothing; any
// pass inside the grace period (one interval after the first) also emits
// nothing and leaves the state alone, so a crossing in that window is
// announced by the first pass after it. Errors are logged and counted, never
// returned.
func (s *Sweeper) Sweep(ctx context.Context) {
	e := s.e
	comps, err := e.comps.ListComponents(ctx)
	if err != nil {
		s.fail(ctx, "list components", err)
		return
	}
	latest, err := e.checks.LatestChecks(ctx)
	if err != nil {
		s.fail(ctx, "read latest checks", err)
		return
	}
	byKey := make(map[string]core.Check, len(latest))
	for _, c := range latest {
		byKey[c.Component] = c
	}
	now := e.now()

	if !s.seeded {
		s.seeded = true
		s.started = now
		s.seen = make(map[string]sweepEntry)
		for _, comp := range comps {
			if cfg, ok := e.sweepConfig(comp); ok {
				s.seen[comp.Key] = entryFor(core.EvaluateStale(comp, lookup(byKey, comp.Key), now), cfg)
			}
		}
		return
	}
	if now.Sub(s.started) < s.interval {
		return
	}

	present := make(map[string]bool, len(comps))
	for _, comp := range comps {
		cfg, ok := e.sweepConfig(comp)
		if !ok {
			continue
		}
		present[comp.Key] = true
		if ctx.Err() != nil {
			return
		}
		cur := core.EvaluateStale(comp, lookup(byKey, comp.Key), now)
		prev := s.seen[comp.Key] // zero value: fresh, so a new component that is already stale is announced
		switch {
		case cur.Stale && !prev.stale:
			s.goStale(ctx, comp, cfg, cur, prev)
		case !cur.Stale && prev.stale:
			s.recover(comp, cur, prev)
		}
	}
	for key := range s.seen {
		if !present[key] {
			delete(s.seen, key)
		}
	}
}

// goStale handles a fresh -> stale crossing: it re-reads the latest check to
// narrow the race with a concurrent push, then emits and records the state.
func (s *Sweeper) goStale(ctx context.Context, comp core.Component, cfg core.StaleConfig, cur core.Check, prev sweepEntry) {
	e := s.e
	var fresh *core.Check
	if c, err := e.checks.LatestCheck(ctx, comp.Key); err == nil {
		fresh = &c
	} else if !errors.Is(err, core.ErrNotFound) {
		s.fail(ctx, "confirm latest check", err)
		return
	}
	cur = core.EvaluateStale(comp, fresh, e.now())
	if !cur.Stale {
		return // a push landed; the next sweep sees it as stale -> fresh
	}
	last := core.StateUnknown
	if cur.LastState != nil {
		last = *cur.LastState
	}
	if e.emit != nil {
		et := core.EventComponentDown
		if cfg.State == core.StateDegraded {
			et = core.EventComponentDegraded
		}
		elapsed := e.now().Sub(cur.CheckedAt).Truncate(time.Second)
		e.emit(core.Event{
			Type:      et,
			Title:     fmt.Sprintf("%s is stale (%s)", displayName(comp), cfg.State),
			Message:   fmt.Sprintf("stale: no result for %s; last reported %s", elapsed, last),
			Component: comp.Key,
			From:      last,
			To:        cfg.State,
			At:        cur.CheckedAt.Add(cfg.After),
		})
	}
	s.seen[comp.Key] = sweepEntry{stale: true, lastPushed: last, staleState: cfg.State}
}

// recover handles a stale -> fresh crossing. It announces only a recovery to
// operational that Ingest did not already announce itself.
func (s *Sweeper) recover(comp core.Component, cur core.Check, prev sweepEntry) {
	if s.e.emit != nil && cur.State == core.StateOperational {
		if _, announced := classifyTransition(prev.lastPushed, cur.State); !announced {
			s.e.emit(core.Event{
				Type:      core.EventComponentRecovered,
				Title:     fmt.Sprintf("%s recovered (now %s)", displayName(comp), cur.State),
				Message:   "no longer stale",
				Component: comp.Key,
				From:      prev.staleState,
				To:        cur.State,
				At:        cur.CheckedAt,
			})
		}
	}
	s.seen[comp.Key] = sweepEntry{lastPushed: cur.State}
}

// fail logs and counts a failed sweep step. A cancelled context is shutdown,
// not an error.
func (s *Sweeper) fail(ctx context.Context, what string, err error) {
	if ctx.Err() != nil {
		return
	}
	slog.Error("stale sweep failed", "step", what, "err", err)
	if s.onError != nil {
		s.onError()
	}
}

// pushConfig returns the staleness config of a usable push component.
func pushConfig(c core.Component) (core.StaleConfig, bool) {
	cfg, push, err := core.ParseStaleConfig(c)
	return cfg, push && err == nil
}

func entryFor(cur core.Check, cfg core.StaleConfig) sweepEntry {
	en := sweepEntry{lastPushed: cur.State, staleState: cfg.State}
	if cur.Stale {
		en.stale = true
		en.lastPushed = core.StateUnknown
		if cur.LastState != nil {
			en.lastPushed = *cur.LastState
		}
	}
	return en
}

func lookup(m map[string]core.Check, key string) *core.Check {
	if c, ok := m[key]; ok {
		return &c
	}
	return nil
}

func displayName(c core.Component) string {
	if c.Name != "" {
		return c.Name
	}
	return c.Key
}
