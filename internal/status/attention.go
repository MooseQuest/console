package status

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

// AttentionOutcome says what RefreshAttention did, for metrics and tests.
type AttentionOutcome string

const (
	// AttentionNoop: the store has no session support; nothing was read or written.
	AttentionNoop AttentionOutcome = "noop"
	// AttentionWritten: a check was recorded.
	AttentionWritten AttentionOutcome = "written"
	// AttentionUnchanged: the state and message match a check under the write
	// throttle age, so nothing was recorded.
	AttentionUnchanged AttentionOutcome = "unchanged"
	// AttentionSkippedForeign: a component with the key exists but is not
	// derived, so it was left alone.
	AttentionSkippedForeign AttentionOutcome = "skipped_foreign"
	// AttentionSkippedCap: the derived component cap was reached, so none was created.
	AttentionSkippedCap AttentionOutcome = "skipped_cap"
)

const (
	// attentionWriteEvery is the longest a refresh may skip rewriting an
	// unchanged check. It keeps history near one row a minute per quiet
	// machine and the component fresh inside its 2 minute window.
	attentionWriteEvery = 60 * time.Second
	// attentionCapWarnEvery spaces the cap warning.
	attentionCapWarnEvery = time.Hour
)

// AttentionError is returned by RefreshAttention. Its text is the failed step
// only; the wrapped error is available through errors.Unwrap but is never
// logged, because a store error can carry a key or a session value.
type AttentionError struct {
	Step string
	err  error
}

func (e *AttentionError) Error() string { return "attention refresh failed: " + e.Step }
func (e *AttentionError) Unwrap() error { return e.err }

// attentionState holds the Engine's attention settings and the cap warning
// throttle.
type attentionState struct {
	sessions store.SessionStore
	notify   bool

	warnMu     sync.Mutex
	warnedAt   time.Time
	skippedCap int
	warnedEver bool
}

// SetSessions gives the engine the session store the attention rollup reads.
// nil (a store plugin, which has no session support) makes RefreshAttention a
// silent no-op. Call once at startup.
func (e *Engine) SetSessions(ss store.SessionStore) { e.att.sessions = ss }

// SetDerivedNotify makes derived components (the attention rollups) emit
// events on a transition and be swept for staleness. Off by default.
func (e *Engine) SetDerivedNotify(on bool) { e.att.notify = on }

// HasSessions reports whether the attention rollup is active.
func (e *Engine) HasSessions() bool { return e.att.sessions != nil }

// RefreshAttention recomputes the attention component of machine from its
// sessions and records one check. It never goes through the ingest key path:
// the check is written by Console. The machine must satisfy the session
// machine rule (callers pass a validated record's machine).
//
// With no session store it returns AttentionNoop at once. A component is
// created lazily (push, stale_after 2m, stale_state degraded, labeled
// derived) and never rewritten afterward, so an operator's edit sticks. An
// existing component without the derived label is left alone.
func (e *Engine) RefreshAttention(ctx context.Context, machine string) (AttentionOutcome, error) {
	ss := e.att.sessions
	if ss == nil {
		return AttentionNoop, nil
	}
	key := core.AttentionKey(machine)

	comp, err := e.comps.GetComponent(ctx, key)
	switch {
	case err == nil:
		if comp.Labels[core.LabelDerived] != core.DerivedAttention {
			return AttentionSkippedForeign, nil
		}
	case errors.Is(err, core.ErrNotFound):
		var out AttentionOutcome
		comp, out, err = e.createAttention(ctx, machine, key)
		if err != nil || out != "" {
			return out, err
		}
	default:
		return "", &AttentionError{Step: "read component", err: err}
	}

	now := e.now()
	needs, err := ss.ListSessions(ctx, core.SessionFilter{Machine: machine, State: core.SessionNeedsYou, Limit: store.MaxSessionLimit})
	if err != nil {
		return "", &AttentionError{Step: "read sessions", err: err}
	}
	// Newest first, so the failed sessions inside the window come first.
	failed, err := ss.ListSessions(ctx, core.SessionFilter{Machine: machine, State: core.SessionFailed, Limit: store.MaxSessionLimit})
	if err != nil {
		return "", &AttentionError{Step: "read sessions", err: err}
	}
	roll := core.AttentionState(append(needs, failed...), now)

	prev := e.prevAttention(ctx, key)
	if prev != nil && prev.State == roll.State && prev.Message == roll.Message && now.Sub(prev.CheckedAt) < attentionWriteEvery {
		return AttentionUnchanged, nil
	}
	check := core.Check{
		Component: key,
		State:     roll.State,
		Message:   roll.Message,
		CheckedAt: now.UTC(),
		// attention (needs_you + recent failed) is above zero exactly when the
		// row is degraded. It sorts first, so the Status page Trend column,
		// which plots the first name on a tie, charts it.
		Values: map[string]float64{
			"attention": float64(roll.NeedsYou + roll.Failed),
			"needs_you": float64(roll.NeedsYou),
			"failed":    float64(roll.Failed),
		},
		Unit: "sessions",
	}
	if e.att.notify {
		prevState := core.StateUnknown
		if prev != nil {
			prevState = prev.State
		}
		err = e.recordAndEmit(ctx, comp, prevState, check)
	} else {
		err = e.checks.RecordCheck(ctx, check)
	}
	if err != nil {
		return "", &AttentionError{Step: "record check", err: err}
	}
	return AttentionWritten, nil
}

// prevAttention returns the latest check of key, or nil when none or unreadable.
func (e *Engine) prevAttention(ctx context.Context, key string) *core.Check {
	c, err := e.checks.LatestCheck(ctx, key)
	if err != nil {
		return nil
	}
	return &c
}

// createAttention creates the component for machine. A non-empty outcome means
// "stop, nothing more to do".
func (e *Engine) createAttention(ctx context.Context, machine, key string) (core.Component, AttentionOutcome, error) {
	all, err := e.comps.ListComponents(ctx)
	if err != nil {
		return core.Component{}, "", &AttentionError{Step: "list components", err: err}
	}
	n := 0
	for _, c := range all {
		if c.Labels[core.LabelDerived] == core.DerivedAttention {
			n++
		}
	}
	if n >= core.AttentionMaxComponents {
		e.warnCap(n)
		return core.Component{}, AttentionSkippedCap, nil
	}
	comp := core.Component{
		Key:         key,
		Name:        machine + " attention",
		Description: "Derived by Console: agent sessions on this machine that need a person.",
		Provider:    core.ProviderPush,
		Config: map[string]string{
			core.ConfigStaleAfter: core.AttentionStaleAfter.String(),
			core.ConfigStaleState: "degraded",
		},
		Group:  core.AttentionGroup,
		Labels: map[string]string{core.LabelDerived: core.DerivedAttention, core.LabelMachine: machine},
	}
	switch err := e.CreateComponent(ctx, comp); {
	case err == nil:
		return comp, "", nil
	case errors.Is(err, core.ErrConflict):
		// Another replica or request created it first: use the stored one.
		stored, gerr := e.comps.GetComponent(ctx, key)
		if gerr != nil {
			return core.Component{}, "", &AttentionError{Step: "read component", err: gerr}
		}
		if stored.Labels[core.LabelDerived] != core.DerivedAttention {
			return core.Component{}, AttentionSkippedForeign, nil
		}
		return stored, "", nil
	default:
		return core.Component{}, "", &AttentionError{Step: "create component", err: err}
	}
}

// warnCap logs the cap warning at most once an hour, with counts only.
func (e *Engine) warnCap(have int) {
	a := &e.att
	a.warnMu.Lock()
	defer a.warnMu.Unlock()
	a.skippedCap++
	now := e.now()
	if a.warnedEver && now.Sub(a.warnedAt) < attentionCapWarnEvery {
		return
	}
	slog.Warn("attention component cap reached; new machines get no attention component",
		"cap", core.AttentionMaxComponents, "components", have, "skipped_since_last_warning", a.skippedCap)
	a.warnedEver, a.warnedAt, a.skippedCap = true, now, 0
}

// sweepConfig is pushConfig for the sweeper: a derived component is left out
// unless derived notifications are on.
func (e *Engine) sweepConfig(c core.Component) (core.StaleConfig, bool) {
	if core.IsDerived(c) && !e.att.notify {
		return core.StaleConfig{}, false
	}
	return pushConfig(c)
}
