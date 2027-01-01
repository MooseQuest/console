package core

import (
	"fmt"
	"time"
)

// ProviderPush is the provider name of components that report their own state
// through the result endpoint instead of being probed.
const ProviderPush = "push"

// Config keys that configure staleness on a push component.
const (
	ConfigStaleAfter = "stale_after"
	ConfigStaleState = "stale_state"
)

// StaleConfig is the parsed staleness setting of a push component.
type StaleConfig struct {
	After time.Duration
	State HealthState
}

// ParseStaleConfig reads stale_after and stale_state from a push component.
// The bool is false (and the error nil) for any other provider. stale_after is
// required, a Go duration greater than zero. stale_state is "degraded" or
// "down"; empty means down.
func ParseStaleConfig(c Component) (StaleConfig, bool, error) {
	if c.Provider != ProviderPush {
		return StaleConfig{}, false, nil
	}
	raw := c.Config[ConfigStaleAfter]
	if raw == "" {
		return StaleConfig{}, true, fmt.Errorf("%w: push component requires config.%s (for example \"1h\")", ErrInvalid, ConfigStaleAfter)
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return StaleConfig{}, true, fmt.Errorf("%w: config.%s %q is not a duration", ErrInvalid, ConfigStaleAfter, raw)
	}
	if d <= 0 {
		return StaleConfig{}, true, fmt.Errorf("%w: config.%s must be greater than zero", ErrInvalid, ConfigStaleAfter)
	}
	cfg := StaleConfig{After: d, State: StateDown}
	switch c.Config[ConfigStaleState] {
	case "", "down":
	case "degraded":
		cfg.State = StateDegraded
	default:
		return StaleConfig{}, true, fmt.Errorf("%w: config.%s must be \"degraded\" or \"down\"", ErrInvalid, ConfigStaleState)
	}
	return cfg, true, nil
}

// ValidateComponent checks the settings a component's provider needs (today
// only push components have requirements) and that no config value holds a
// redaction placeholder in place of a URL credential.
func ValidateComponent(c Component) error {
	if err := validateNoPlaceholder(c.Config); err != nil {
		return err
	}
	_, _, err := ParseStaleConfig(c)
	return err
}

// EvaluateStale returns the effective check for a component at now. For a
// non-push component, or a push component with an unusable config, latest is
// returned unchanged (a zero Check with the component key when latest is nil).
// For a push component the reference time is latest.CheckedAt, or CreatedAt
// when nothing has been pushed; once now minus that time is strictly greater
// than stale_after the result is stale: State becomes stale_state and
// LastState keeps the last pushed state. A never-pushed component still inside
// its window is reported as unknown and not stale.
func EvaluateStale(c Component, latest *Check, now time.Time) Check {
	cfg, push, err := ParseStaleConfig(c)
	if !push || err != nil {
		if latest != nil {
			return *latest
		}
		return Check{Component: c.Key, State: StateUnknown}
	}

	var out Check
	ref := c.CreatedAt
	if latest != nil {
		out = *latest
		ref = latest.CheckedAt
	} else {
		out = Check{Component: c.Key, State: StateUnknown, CheckedAt: c.CreatedAt}
	}
	out.Stale, out.LastState = false, nil

	elapsed := now.Sub(ref)
	if elapsed > cfg.After {
		if latest != nil {
			last := latest.State
			out.LastState = &last
		}
		out.Stale = true
		out.State = cfg.State
		out.Message = fmt.Sprintf("stale: no result for %s", elapsed.Truncate(time.Second))
		out.Latency = 0
	}
	return out
}
