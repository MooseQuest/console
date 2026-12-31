package status

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

// Engine runs status providers against components and aggregates the results.
// It depends only on the narrow ComponentStore and CheckStore seams so it can
// be wired against any backend (or a fake in tests).
type Engine struct {
	comps  store.ComponentStore
	checks store.CheckStore

	mu        sync.RWMutex
	providers map[string]Provider

	// emit, when set, receives an Event on a meaningful health transition. It is
	// optional: nil disables emission (and the extra read it requires).
	emit func(core.Event)

	// seqMu guards seqs, the per-component high-water mark of the optional
	// sequence number on ingested results (see IngestAt). It lives in memory
	// only, so a restart clears it; dedupe is best effort across restarts.
	seqMu sync.Mutex
	seqs  map[string]uint64

	// att is the attention rollup state (see attention.go).
	att attentionState

	// now is the server clock used to evaluate staleness; tests override it.
	now func() time.Time
}

// Now returns the engine clock: the time staleness is judged against. Callers
// that must agree with the engine (the dashboard's fragment cache and its
// "Updated" stamp) read it here instead of time.Now.
func (e *Engine) Now() time.Time { return e.now() }

// SetClock replaces the engine clock. It exists so tests in other packages can
// drive staleness, cache expiry and the dashboard stamp from one fake clock;
// call it before the engine serves requests. A nil fn restores time.Now.
func (e *Engine) SetClock(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	e.now = fn
}

// SetEmitter installs an event sink (e.g. a notify.Dispatcher's Emit). Passing
// nil disables emission. Safe to call once at startup before checks run.
func (e *Engine) SetEmitter(fn func(core.Event)) { e.emit = fn }

// New builds an Engine and registers the given providers by Name.
func New(comps store.ComponentStore, checks store.CheckStore, providers ...Provider) *Engine {
	e := &Engine{
		comps:     comps,
		checks:    checks,
		providers: make(map[string]Provider, len(providers)),
		now:       time.Now,
	}
	for _, p := range providers {
		e.Register(p)
	}
	return e
}

// Register adds (or replaces) a provider, keyed by its Name.
func (e *Engine) Register(p Provider) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.providers[p.Name()] = p
}

// provider returns the named provider, if registered.
func (e *Engine) provider(name string) (Provider, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	p, ok := e.providers[name]
	return p, ok
}

// Component CRUD passthroughs to the ComponentStore.

// CreateComponent persists a new component.
func (e *Engine) CreateComponent(ctx context.Context, c core.Component) error {
	if err := core.ValidateComponent(c); err != nil {
		return err
	}
	return e.comps.CreateComponent(ctx, c)
}

// GetComponent returns a component by key, or core.ErrNotFound.
func (e *Engine) GetComponent(ctx context.Context, key string) (core.Component, error) {
	return e.comps.GetComponent(ctx, key)
}

// ListComponents returns all components.
func (e *Engine) ListComponents(ctx context.Context) ([]core.Component, error) {
	return e.comps.ListComponents(ctx)
}

// UpdateComponent persists changes to an existing component. Secret config
// values are write-only: an omitted secret key, or one set to
// core.SecretPlaceholder, keeps its stored value (see core.MergeSecretConfig).
func (e *Engine) UpdateComponent(ctx context.Context, c core.Component) error {
	stored, err := e.comps.GetComponent(ctx, c.Key)
	if err != nil {
		return err
	}
	c.Config = core.MergeSecretConfig(stored.Config, c.Config)
	if err := core.ValidateComponent(c); err != nil {
		return err
	}
	return e.comps.UpdateComponent(ctx, c)
}

// DeleteComponent removes a component by key.
func (e *Engine) DeleteComponent(ctx context.Context, key string) error {
	if err := e.comps.DeleteComponent(ctx, key); err != nil {
		return err
	}
	// Drop the dedupe mark so the map stays bounded by the live components and
	// a recreated component starts fresh.
	e.seqMu.Lock()
	delete(e.seqs, key)
	e.seqMu.Unlock()
	return nil
}

// HasComponents checks that every key names an existing component. It returns
// the first key (in argument order) that does not, or "" when all exist. A
// store error other than core.ErrNotFound is returned as err. It writes
// nothing, so a batch can be checked before any item is applied.
func (e *Engine) HasComponents(ctx context.Context, keys []string) (missing string, err error) {
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		if _, err := e.comps.GetComponent(ctx, k); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return k, nil
			}
			return "", err
		}
	}
	return "", nil
}

// Run checks a single component with its configured provider, records the
// result, and returns it. If the provider is unknown the result is a
// StateUnknown check; it is still recorded so the snapshot reflects reality.
func (e *Engine) Run(ctx context.Context, comp core.Component) core.Check {
	if comp.Provider == core.ProviderPush {
		// Push components are never probed and nothing is recorded, so a manual
		// check cannot overwrite a pushed result.
		return e.Evaluate(ctx, comp)
	}
	prevState := e.prevState(ctx, comp.Key)

	var check core.Check
	if p, ok := e.provider(comp.Provider); ok {
		check = p.Check(ctx, comp)
		if check.Component == "" {
			check.Component = comp.Key
		}
		// A provider is not a client: bad values are dropped, the check kept.
		if ValidateValues(check.Values, check.Unit) != nil {
			check.Values, check.Unit = nil, ""
		}
	} else {
		check = core.Check{
			Component: comp.Key,
			State:     core.StateUnknown,
			Message:   fmt.Sprintf("unknown provider %q", comp.Provider),
			CheckedAt: time.Now().UTC(),
		}
	}

	_ = e.recordAndEmit(ctx, comp, prevState, check)
	return check
}

// MaxIngestMessage is the longest message, in bytes, Ingest accepts.
const MaxIngestMessage = 1024

// ErrInvalidIngest is wrapped by Ingest errors caused by a bad state or
// message, so callers can map them to a client error.
var ErrInvalidIngest = errors.New("invalid result")

// ValidateIngest checks the client-supplied parts of a pushed result: the
// state (0..3), the message length and the values and unit. Any failure wraps
// ErrInvalidIngest. It is the one validator behind Ingest, IngestAt and the
// batch endpoint's up-front pass, so they cannot disagree.
func ValidateIngest(state core.HealthState, message string, values map[string]float64, unit string) error {
	if state < core.StateUnknown || state > core.StateDown {
		return fmt.Errorf("%w: state must be 0..3", ErrInvalidIngest)
	}
	if len(message) > MaxIngestMessage {
		return fmt.Errorf("%w: message longer than %d bytes", ErrInvalidIngest, MaxIngestMessage)
	}
	if err := ValidateValues(values, unit); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidIngest, err)
	}
	return nil
}

// Ingest records an externally pushed result for an existing component. It
// shares Run's prior-state lookup, RecordCheck and transition emission, so a
// push that takes a component down (or brings it back) notifies exactly like a
// pulled check. The check time is always the server's clock; callers cannot
// supply one. The state must be one of the core.HealthState values (0..3) and
// the message at most MaxIngestMessage bytes. Optional values and unit are
// checked by ValidateValues. An unknown key returns
// core.ErrNotFound. If the result cannot be stored, Ingest returns the error so
// the caller can push it again.
func (e *Engine) Ingest(ctx context.Context, key string, state core.HealthState, message string, values map[string]float64, unit string) (core.Check, error) {
	check, _, err := e.IngestAt(ctx, key, state, message, values, unit, nil, nil)
	return check, err
}

// IngestAt is Ingest with an optional per-component sequence number. It shares
// every validation and the record/emit path with Ingest, so the two cannot
// drift. When seq is non-nil and not greater than the highest sequence already
// applied for key since the process started, the result is a duplicate: nothing
// is recorded, no event is emitted, and applied is false with a nil error. A nil
// seq is always applied. observedAt, when non-nil, is the collector's
// observation time (already window-validated by the ingest route); it is
// stored in UTC beside, never instead of, the server-clock CheckedAt. If
// recording fails the sequence mark is rolled back so
// the caller can send the same result again.
func (e *Engine) IngestAt(ctx context.Context, key string, state core.HealthState, message string, values map[string]float64, unit string, seq *uint64, observedAt *time.Time) (check core.Check, applied bool, err error) {
	if err := ValidateIngest(state, message, values, unit); err != nil {
		return core.Check{}, false, err
	}
	comp, err := e.comps.GetComponent(ctx, key)
	if err != nil {
		return core.Check{}, false, err
	}
	var prevMark uint64
	var hadMark bool
	if seq != nil {
		// Reserve the sequence before recording so two concurrent requests with
		// the same seq cannot both apply.
		e.seqMu.Lock()
		prevMark, hadMark = e.seqs[comp.Key]
		if hadMark && *seq <= prevMark {
			e.seqMu.Unlock()
			return core.Check{}, false, nil
		}
		if e.seqs == nil {
			e.seqs = make(map[string]uint64)
		}
		e.seqs[comp.Key] = *seq
		e.seqMu.Unlock()
	}
	prevState := e.prevState(ctx, comp.Key)
	check = core.Check{
		Component: comp.Key,
		State:     state,
		Message:   message,
		CheckedAt: time.Now().UTC(),
		Values:    values,
		Unit:      unit,
	}
	if observedAt != nil {
		t := observedAt.UTC()
		check.ObservedAt = &t
	}
	if err := e.recordAndEmit(ctx, comp, prevState, check); err != nil {
		if seq != nil {
			e.seqMu.Lock()
			if e.seqs[comp.Key] == *seq {
				if hadMark {
					e.seqs[comp.Key] = prevMark
				} else {
					delete(e.seqs, comp.Key)
				}
			}
			e.seqMu.Unlock()
		}
		return core.Check{}, false, fmt.Errorf("record result: %w", err)
	}
	return check, true, nil
}

// prevState returns the latest recorded state for key, or StateUnknown. It is
// only read when an emitter is installed; otherwise the extra read is skipped.
func (e *Engine) prevState(ctx context.Context, key string) core.HealthState {
	if e.emit == nil {
		return core.StateUnknown
	}
	if prev, err := e.checks.LatestCheck(ctx, key); err == nil {
		return prev.State
	}
	return core.StateUnknown
}

// recordAndEmit persists check and emits a transition event when one applies.
// The event is emitted even if the write fails, so a storage problem does not
// also silence alerts; the write error is returned.
func (e *Engine) recordAndEmit(ctx context.Context, comp core.Component, prevState core.HealthState, check core.Check) error {
	err := e.checks.RecordCheck(ctx, check)
	if e.emit != nil {
		if et, ok := classifyTransition(prevState, check.State); ok {
			e.emit(transitionEvent(et, comp, prevState, check))
		}
	}
	return err
}

// classifyTransition maps a state change to an event type, returning false when
// the change is not noteworthy. A first-ever check is modeled as a transition
// from StateUnknown, so a newly-added broken component still alerts, while a
// healthy first check (unknown -> operational) stays quiet.
func classifyTransition(prev, cur core.HealthState) (core.EventType, bool) {
	if cur == prev {
		return "", false
	}
	switch cur {
	case core.StateDown:
		return core.EventComponentDown, true
	case core.StateDegraded:
		return core.EventComponentDegraded, true
	case core.StateOperational:
		if prev == core.StateDown || prev == core.StateDegraded {
			return core.EventComponentRecovered, true
		}
		return "", false
	default: // -> unknown is not noteworthy
		return "", false
	}
}

// transitionEvent builds the Event for a component health transition.
func transitionEvent(et core.EventType, comp core.Component, prev core.HealthState, check core.Check) core.Event {
	name := comp.Name
	if name == "" {
		name = comp.Key
	}
	title := fmt.Sprintf("%s is %s", name, check.State)
	if et == core.EventComponentRecovered {
		title = fmt.Sprintf("%s recovered (now %s)", name, check.State)
	}
	return core.Event{
		Type:      et,
		Title:     title,
		Message:   check.Message,
		Component: comp.Key,
		From:      prev,
		To:        check.State,
		At:        check.CheckedAt,
	}
}

// RunAll checks every pull component and returns the resulting checks. Push
// components are skipped. Components
// are probed concurrently; an error is returned only if listing fails.
func (e *Engine) RunAll(ctx context.Context) ([]core.Check, error) {
	comps, err := e.comps.ListComponents(ctx)
	if err != nil {
		return nil, err
	}

	checks := make([]core.Check, len(comps))
	// Bound concurrency so a large component set can't fan out into an unbounded
	// number of goroutines and outbound requests at once.
	sem := make(chan struct{}, maxConcurrentChecks)
	var wg sync.WaitGroup
	for i, comp := range comps {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, comp core.Component) {
			defer wg.Done()
			defer func() { <-sem }()
			if comp.Provider == core.ProviderPush {
				return
			}
			checks[i] = e.Run(ctx, comp)
		}(i, comp)
	}
	wg.Wait()
	out := checks[:0]
	for i, c := range checks {
		if comps[i].Provider != core.ProviderPush {
			out = append(out, c)
		}
	}
	return out, nil
}

// maxConcurrentChecks caps how many components RunAll probes at once.
const maxConcurrentChecks = 16

// Evaluate returns the effective check for one component: its latest stored
// check passed through core.EvaluateStale with the engine clock. A store read
// error is treated like no check yet, as the dashboard always has.
func (e *Engine) Evaluate(ctx context.Context, comp core.Component) core.Check {
	var latest *core.Check
	if c, err := e.checks.LatestCheck(ctx, comp.Key); err == nil {
		latest = &c
	}
	return core.EvaluateStale(comp, latest, e.now())
}

// Snapshot reads the latest check per component, evaluates staleness, and
// aggregates the effective states into a core.Health.
//
// Aggregation rule: the overall State is the worst (highest) state across
// components, but StateUnknown is treated as least-severe so a single
// not-yet-checked component cannot mask a real StateDown. When there are no
// checks at all, the overall State is StateUnknown. Push components that have
// never reported are included (unknown, or stale once past stale_after).
func (e *Engine) Snapshot(ctx context.Context) (core.Health, error) {
	checks, err := e.checks.LatestChecks(ctx)
	if err != nil {
		return core.Health{}, err
	}
	comps, err := e.comps.ListComponents(ctx)
	if err != nil {
		return core.Health{}, err
	}
	byKey := make(map[string]core.Component, len(comps))
	for _, c := range comps {
		byKey[c.Key] = c
	}

	now := e.now()
	seen := make(map[string]bool, len(checks))
	effective := make([]core.Check, 0, len(checks))
	for _, c := range checks {
		seen[c.Component] = true
		if comp, ok := byKey[c.Component]; ok {
			c = core.EvaluateStale(comp, &c, now)
		}
		effective = append(effective, c)
	}
	for _, comp := range comps {
		if comp.Provider == core.ProviderPush && !seen[comp.Key] {
			effective = append(effective, core.EvaluateStale(comp, nil, now))
		}
	}
	checks = effective

	health := core.Health{
		Components: checks,
		CheckedAt:  now.UTC(),
	}
	if len(checks) == 0 {
		health.State = core.StateUnknown
		return health, nil
	}

	// severity orders Unknown below Operational so it never dominates; the
	// other states keep their natural ordering.
	severity := func(s core.HealthState) int {
		switch s {
		case core.StateUnknown:
			return -1
		default:
			return int(s)
		}
	}

	worst := checks[0].State
	for _, c := range checks[1:] {
		if severity(c.State) > severity(worst) {
			worst = c.State
		}
	}
	health.State = worst
	return health, nil
}
