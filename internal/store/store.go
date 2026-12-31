// Package store defines the persistence seam for Console. Store is the plugin
// interface; concrete backends (SQLite by default, Postgres later) live in
// subpackages and are selected at startup. Nothing above this package knows
// which backend is in use.
package store

import (
	"context"
	"time"

	"github.com/moosequest/console/internal/core"
)

// Store persists Console's domain objects. Implementations must be safe for
// concurrent use. All lookups return core.ErrNotFound when the key is absent;
// creates return core.ErrConflict when the key already exists.
type Store interface {
	FlagStore
	ComponentStore
	CheckStore

	// Ping verifies the backend is reachable.
	Ping(ctx context.Context) error
	// Close releases any held resources.
	Close() error
}

// FlagStore persists feature flags.
type FlagStore interface {
	CreateFlag(ctx context.Context, f core.Flag) error
	GetFlag(ctx context.Context, key string) (core.Flag, error)
	ListFlags(ctx context.Context) ([]core.Flag, error)
	UpdateFlag(ctx context.Context, f core.Flag) error
	DeleteFlag(ctx context.Context, key string) error
}

// ComponentStore persists monitored components.
type ComponentStore interface {
	CreateComponent(ctx context.Context, c core.Component) error
	GetComponent(ctx context.Context, key string) (core.Component, error)
	ListComponents(ctx context.Context) ([]core.Component, error)
	UpdateComponent(ctx context.Context, c core.Component) error
	DeleteComponent(ctx context.Context, key string) error
}

// CheckStore persists health-check observations. RecordCheck appends; the
// Latest* methods read back the most recent state.
type CheckStore interface {
	RecordCheck(ctx context.Context, c core.Check) error
	LatestCheck(ctx context.Context, component string) (core.Check, error)
	LatestChecks(ctx context.Context) ([]core.Check, error)
}

// Defaults for CheckHistory.PruneChecks batching.
const (
	// DefaultPruneBatch is the number of rows one DELETE removes.
	DefaultPruneBatch = 1000
	// DefaultPrunePause is the pause between DELETE batches, so a large
	// first prune never holds the database busy.
	DefaultPrunePause = 100 * time.Millisecond
)

// PruneOptions selects which check rows PruneChecks removes. A row is removed
// when it matches either rule, except that each component's latest check is
// never removed: staleness is computed from it. With neither rule set nothing
// is removed.
type PruneOptions struct {
	// Before removes rows whose checked_at (the server clock) is earlier.
	// Zero disables the age rule.
	Before time.Time
	// MaxPerComponent removes rows beyond the newest N per component. Zero
	// disables the count rule.
	MaxPerComponent int
	// DryRun counts the rows that would be removed and deletes nothing.
	DryRun bool
	// BatchSize is rows per DELETE; zero means DefaultPruneBatch.
	BatchSize int
	// Pause is the wait between batches; zero means DefaultPrunePause and a
	// negative value means no pause.
	Pause time.Duration
}

// PruneResult reports counts only, never row content.
type PruneResult struct {
	// Rows is how many rows were deleted, or in a dry run would be.
	Rows int64
	// Batches is how many DELETE batches ran (0 in a dry run).
	Batches int
}

// CheckHistory is the optional history seam. It is not part of Store, so
// plugin stores (which have no history RPCs) simply do not implement it and
// callers reach it by type assertion, like the Postgres-only key store.
type CheckHistory interface {
	// ListChecks returns a component's checks newest first (checked_at DESC,
	// then id DESC). A zero since means no lower bound (otherwise checked_at
	// is compared inclusively); limit is applied as given, so callers clamp.
	ListChecks(ctx context.Context, component string, since time.Time, limit int) ([]core.Check, error)
	// PruneChecks deletes old check rows per opts, in batches.
	PruneChecks(ctx context.Context, opts PruneOptions) (PruneResult, error)
}

// SessionRetention is the optional session retention seam: daily rollups and
// pruning of agent_sessions. It is separate from SessionStore so that contract
// and any fake store stay unchanged. Plugin stores do not implement it and
// callers reach it by type assertion on the concrete store, before
// obs.WrapStore. No method logs or returns a session field value.
type SessionRetention interface {
	// RollupSessionDay replaces the rollup rows of one local day with the
	// per-(machine, cost_source) totals of the sessions whose last_event_at is
	// in [from, to), in one transaction. finalize stores the rows as
	// finalized. It writes nothing when the day already has a finalized row,
	// and a day with no sessions ends with no rollup rows. It returns the
	// number of rows written.
	RollupSessionDay(ctx context.Context, day string, from, to time.Time, finalize bool) (rows int, err error)
	// NextSessionTime is the smallest last_event_at that is not before from
	// (ok=false when there is none). Callers walk the populated days with it.
	NextSessionTime(ctx context.Context, from time.Time) (t time.Time, ok bool, err error)
	// PruneSessions deletes rows whose last_event_at AND updated_at are both
	// before opts.Before, in batches (BatchSize, Pause, DryRun as for
	// PruneChecks; MaxPerComponent is ignored). A zero Before deletes nothing.
	PruneSessions(ctx context.Context, opts PruneOptions) (PruneResult, error)
	// PruneSessionRollups deletes rollup rows whose day is before beforeDay
	// ("YYYY-MM-DD"), or counts them when dryRun is set.
	PruneSessionRollups(ctx context.Context, beforeDay string, dryRun bool) (int64, error)
	// ListSessionRollups returns the rollup rows of fromDay..toDay inclusive,
	// ordered by day, machine, cost_source.
	ListSessionRollups(ctx context.Context, fromDay, toDay string) ([]core.SessionDay, error)
}

// SessionStore is the optional agent-session seam. It is not part of Store, so
// plugin stores (which have no session RPCs) do not implement it and callers
// reach it by type assertion on the concrete store, before obs.WrapStore.
type SessionStore interface {
	// UpsertSession inserts or updates the session keyed by (Machine,
	// SessionID) in one statement and reports whether it changed anything.
	// An incoming record with an older LastEventAt, or an equal one that
	// would move a gone session out of gone, is a no-op (applied=false).
	// On apply, a nil usage pointer or empty CostSource keeps the stored
	// value (zero and unset on first insert), StartedAt keeps the earliest
	// non-nil value, and UpdatedAt is the server clock. The caller validates
	// with core.ValidateSession; the store never logs field values and its
	// errors never contain them.
	UpsertSession(ctx context.Context, s core.AgentSession) (applied bool, err error)
	// ListSessions returns sessions newest first (last_event_at DESC, then
	// machine, session_id; ASC for OldestFirst), filtered by exact Machine
	// and by State or States (any of). Limit
	// defaults to 100 (also for a value below 1) and is capped at 1000. Every usage field of a
	// returned session is non-nil, and an unset cost source reads "".
	ListSessions(ctx context.Context, f core.SessionFilter) ([]core.AgentSession, error)
}

// Session list limits.
const (
	DefaultSessionLimit = 100
	MaxSessionLimit     = 1000
)

// ClampSessionLimit applies the ListSessions limit rule.
func ClampSessionLimit(n int) int {
	switch {
	case n <= 0:
		return DefaultSessionLimit
	case n > MaxSessionLimit:
		return MaxSessionLimit
	}
	return n
}
