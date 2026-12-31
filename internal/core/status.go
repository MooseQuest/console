package core

import "time"

// HealthState is the coarse health of a monitored target. The ordering matters:
// higher states are worse, so aggregating a set of checks is a max().
type HealthState int

const (
	StateUnknown     HealthState = iota // not yet checked
	StateOperational                    // healthy
	StateDegraded                       // working but impaired
	StateDown                           // not working
)

func (s HealthState) String() string {
	switch s {
	case StateOperational:
		return "operational"
	case StateDegraded:
		return "degraded"
	case StateDown:
		return "down"
	default:
		return "unknown"
	}
}

// Component is a monitored part of an application — an API, a worker, a
// database. Its current health is the latest Check result for it.
type Component struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Provider names the StatusProvider plugin that checks this component.
	Provider string            `json:"provider"`
	Config   map[string]string `json:"config,omitempty"`

	// Group is an optional free-form grouping (for example a product or tier)
	// used to organize components. Empty means ungrouped.
	Group string `json:"group,omitempty"`
	// Labels are optional key/value tags. Dotted key prefixes (for example
	// "team.owner") are the interim convention for namespacing. Unlike Config,
	// labels are never treated as secret.
	Labels map[string]string `json:"labels,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Check is a single point-in-time health observation for a component.
type Check struct {
	Component string        `json:"component"`
	State     HealthState   `json:"state"`
	Message   string        `json:"message,omitempty"`
	Latency   time.Duration `json:"latency,omitempty"`
	CheckedAt time.Time     `json:"checked_at"`
	// Values are optional named numeric measurements taken with the check (for
	// example "queue_depth"). Names and counts are validated by
	// status.ValidateValues. Nil when the check carries none.
	Values map[string]float64 `json:"values,omitempty"`
	// Unit is the single unit shared by every entry in Values. It is empty
	// whenever Values is empty.
	Unit string `json:"unit,omitempty"`
	// ObservedAt is the time a collector says it observed the result, in UTC.
	// Only POST /api/ingest can set it (after window validation); nil means
	// "not supplied". It is informational: CheckedAt, the server clock, is the
	// only time used for ordering, history, retention and staleness
	// (EvaluateStale never reads ObservedAt).
	ObservedAt *time.Time `json:"observed_at,omitempty"`

	// Stale and LastState are computed by EvaluateStale on read and are never
	// stored. Stale is true when a push component has gone silent for longer
	// than its stale_after; State then holds the configured stale state and
	// LastState the last state the component pushed.
	Stale     bool         `json:"stale"`
	LastState *HealthState `json:"last_state,omitempty"`
}

// Health is an aggregate snapshot across components, suitable for a status page
// or the dashboard overview.
type Health struct {
	State      HealthState `json:"state"`
	Components []Check     `json:"components"`
	CheckedAt  time.Time   `json:"checked_at"`
}
