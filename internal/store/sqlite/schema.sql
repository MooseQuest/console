-- Schema for the SQLite-backed store. Timestamps are stored as RFC3339 TEXT in
-- UTC. The flags.variants and components.config columns hold JSON.

CREATE TABLE IF NOT EXISTS flags (
	key         TEXT PRIMARY KEY,
	description TEXT NOT NULL DEFAULT '',
	enabled     INTEGER NOT NULL DEFAULT 0,
	scope       TEXT NOT NULL DEFAULT '',
	rollout     INTEGER NOT NULL DEFAULT 0,
	variants    TEXT NOT NULL DEFAULT '[]', -- JSON array of core.Variant
	cohort      TEXT NOT NULL DEFAULT '',
	experiment  TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS components (
	key         TEXT PRIMARY KEY,
	name        TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	provider    TEXT NOT NULL DEFAULT '',
	config      TEXT NOT NULL DEFAULT '{}', -- JSON object of string->string
	grp         TEXT NOT NULL DEFAULT '',   -- optional group ("group" is reserved)
	labels      TEXT NOT NULL DEFAULT '{}', -- JSON object of string->string
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS checks (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	component  TEXT NOT NULL,
	state      INTEGER NOT NULL,
	message    TEXT NOT NULL DEFAULT '',
	latency    INTEGER NOT NULL DEFAULT 0, -- nanoseconds (time.Duration)
	checked_at TEXT NOT NULL,
	vals       TEXT, -- JSON object name -> number; NULL when none
	unit       TEXT NOT NULL DEFAULT '',
	observed_at TEXT, -- collector-supplied observation time (UTC); NULL when not supplied
	FOREIGN KEY (component) REFERENCES components(key) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_checks_component_checked_at
	ON checks (component, checked_at DESC, id DESC);

-- Agent sessions (docs/sessions.md). One row per (machine, session_id), kept
-- until pruned (see agent_session_daily). Times use the fixed-width layout (see
-- fmtKeyTime) because the upsert WHERE compares last_event_at as TEXT.
CREATE TABLE IF NOT EXISTS agent_sessions (
	machine         TEXT NOT NULL,
	session_id      TEXT NOT NULL,
	session_kind    TEXT NOT NULL DEFAULT '',
	state           TEXT NOT NULL,
	waiting_for     TEXT NOT NULL DEFAULT '',
	permission_mode TEXT NOT NULL DEFAULT '',
	model           TEXT NOT NULL DEFAULT '',
	version         TEXT NOT NULL DEFAULT '',
	name            TEXT NOT NULL DEFAULT '',
	repo            TEXT NOT NULL DEFAULT '',
	worktree        TEXT NOT NULL DEFAULT '',
	started_at      TEXT,
	last_event_at   TEXT NOT NULL,
	updated_at      TEXT NOT NULL, -- server clock, set on every applied write
	cost_usd_est    REAL NOT NULL DEFAULT 0,
	cost_source     TEXT,
	tokens_in             INTEGER NOT NULL DEFAULT 0,
	tokens_out            INTEGER NOT NULL DEFAULT 0,
	tokens_cache_read     INTEGER NOT NULL DEFAULT 0,
	tokens_cache_creation INTEGER NOT NULL DEFAULT 0,
	api_errors            INTEGER NOT NULL DEFAULT 0,
	retries_exhausted     INTEGER NOT NULL DEFAULT 0,
	tool_failures         INTEGER NOT NULL DEFAULT 0,
	permission_prompts    INTEGER NOT NULL DEFAULT 0,
	subagents_running     INTEGER NOT NULL DEFAULT 0,
	subagents_done        INTEGER NOT NULL DEFAULT 0,
	workflow_runs         INTEGER NOT NULL DEFAULT 0,
	compactions           INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (machine, session_id)
);

CREATE INDEX IF NOT EXISTS idx_agent_sessions_machine_last_event
	ON agent_sessions (machine, last_event_at DESC);

-- Daily rollups of agent_sessions (docs/sessions.md). One row per machine, local
-- day and cost source; counts and sums only, no session values. A session counts
-- toward the server-local day of its last_event_at. Additive: older binaries
-- never reference this table.
CREATE TABLE IF NOT EXISTS agent_session_daily (
	machine               TEXT NOT NULL,
	day                   TEXT NOT NULL, -- server-local YYYY-MM-DD
	cost_source           TEXT NOT NULL DEFAULT '', -- '' = unknown
	sessions              INTEGER NOT NULL DEFAULT 0,
	cost_usd_est          REAL NOT NULL DEFAULT 0,
	tokens_in             INTEGER NOT NULL DEFAULT 0,
	tokens_out            INTEGER NOT NULL DEFAULT 0,
	tokens_cache_read     INTEGER NOT NULL DEFAULT 0,
	tokens_cache_creation INTEGER NOT NULL DEFAULT 0,
	finalized             INTEGER NOT NULL DEFAULT 0,
	computed_at           TEXT NOT NULL, -- server clock
	PRIMARY KEY (machine, day, cost_source)
);

CREATE INDEX IF NOT EXISTS idx_agent_session_daily_day
	ON agent_session_daily (day);

-- Managed API keys and the key-management audit trail (docs/design/auth.md
-- section 5). These statements are idempotent, so they run on every open and
-- are a no-op on a database that already has them; older binaries ignore the
-- extra tables. Only the SHA-256 digest of a token is stored. Timestamps use
-- a fixed-width UTC format (see fmtKeyTime) so TEXT comparison and ORDER BY
-- agree with chronological order.
CREATE TABLE IF NOT EXISTS api_keys (
	id           TEXT PRIMARY KEY,
	name         TEXT NOT NULL UNIQUE,
	digest       BLOB NOT NULL UNIQUE, -- sha256 of the token
	scope        TEXT NOT NULL,        -- eval|read|write|admin
	created_at   TEXT NOT NULL,
	expires_at   TEXT,
	last_used_at TEXT,
	revoked_at   TEXT,
	ingest_allow TEXT NOT NULL DEFAULT '[]' -- JSON array of ingest allow-list patterns
);

CREATE TABLE IF NOT EXISTS audit_events (
	id         TEXT PRIMARY KEY,
	at         TEXT NOT NULL,
	principal  TEXT NOT NULL,
	action     TEXT NOT NULL,
	target     TEXT NOT NULL,
	request_id TEXT NOT NULL DEFAULT '',
	detail     TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS audit_events_at ON audit_events (at);
