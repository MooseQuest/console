-- Schema for the Postgres-backed store. Timestamps are stored as TIMESTAMPTZ in
-- UTC. The flags.variants and components.config columns hold JSONB.

CREATE TABLE IF NOT EXISTS flags (
	key         TEXT PRIMARY KEY,
	description TEXT NOT NULL DEFAULT '',
	enabled     BOOLEAN NOT NULL DEFAULT false,
	scope       TEXT NOT NULL DEFAULT 'all',
	rollout     INT NOT NULL DEFAULT 0,
	variants    JSONB, -- JSON array of core.Variant
	cohort      TEXT NOT NULL DEFAULT '',
	experiment  TEXT NOT NULL DEFAULT '',
	created_at  TIMESTAMPTZ NOT NULL,
	updated_at  TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS components (
	key         TEXT PRIMARY KEY,
	name        TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	provider    TEXT NOT NULL DEFAULT '',
	config      JSONB, -- JSON object of string->string
	grp         TEXT NOT NULL DEFAULT '', -- optional group ("group" is reserved)
	labels      JSONB, -- JSON object of string->string
	created_at  TIMESTAMPTZ NOT NULL,
	updated_at  TIMESTAMPTZ NOT NULL
);

-- Databases created by an older release lack these columns; add them in place
-- without touching existing rows. Idempotent, so it runs on every open.
ALTER TABLE components ADD COLUMN IF NOT EXISTS grp TEXT NOT NULL DEFAULT '';
ALTER TABLE components ADD COLUMN IF NOT EXISTS labels JSONB;

CREATE TABLE IF NOT EXISTS checks (
	id         BIGSERIAL PRIMARY KEY,
	component  TEXT NOT NULL REFERENCES components(key) ON DELETE CASCADE,
	state      INT NOT NULL,
	message    TEXT NOT NULL DEFAULT '',
	latency    BIGINT NOT NULL DEFAULT 0, -- nanoseconds (time.Duration)
	checked_at TIMESTAMPTZ NOT NULL,
	vals       JSONB, -- name -> number; NULL when none
	unit       TEXT NOT NULL DEFAULT '',
	observed_at TIMESTAMPTZ -- collector-supplied observation time; NULL when not supplied
);
ALTER TABLE checks ADD COLUMN IF NOT EXISTS vals JSONB;
ALTER TABLE checks ADD COLUMN IF NOT EXISTS unit TEXT NOT NULL DEFAULT '';
ALTER TABLE checks ADD COLUMN IF NOT EXISTS observed_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS checks_component_time
	ON checks (component, checked_at DESC, id DESC);

-- Agent sessions (docs/sessions.md). One row per (machine, session_id), kept
-- until pruned (see agent_session_daily).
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
	started_at      TIMESTAMPTZ,
	last_event_at   TIMESTAMPTZ NOT NULL,
	updated_at      TIMESTAMPTZ NOT NULL, -- server clock, set on every applied write
	cost_usd_est    DOUBLE PRECISION NOT NULL DEFAULT 0,
	cost_source     TEXT,
	tokens_in             BIGINT NOT NULL DEFAULT 0,
	tokens_out            BIGINT NOT NULL DEFAULT 0,
	tokens_cache_read     BIGINT NOT NULL DEFAULT 0,
	tokens_cache_creation BIGINT NOT NULL DEFAULT 0,
	api_errors            BIGINT NOT NULL DEFAULT 0,
	retries_exhausted     BIGINT NOT NULL DEFAULT 0,
	tool_failures         BIGINT NOT NULL DEFAULT 0,
	permission_prompts    BIGINT NOT NULL DEFAULT 0,
	subagents_running     BIGINT NOT NULL DEFAULT 0,
	subagents_done        BIGINT NOT NULL DEFAULT 0,
	workflow_runs         BIGINT NOT NULL DEFAULT 0,
	compactions           BIGINT NOT NULL DEFAULT 0,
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
	sessions              BIGINT NOT NULL DEFAULT 0,
	cost_usd_est          DOUBLE PRECISION NOT NULL DEFAULT 0,
	tokens_in             BIGINT NOT NULL DEFAULT 0,
	tokens_out            BIGINT NOT NULL DEFAULT 0,
	tokens_cache_read     BIGINT NOT NULL DEFAULT 0,
	tokens_cache_creation BIGINT NOT NULL DEFAULT 0,
	finalized             BOOLEAN NOT NULL DEFAULT FALSE,
	computed_at           TIMESTAMPTZ NOT NULL, -- server clock
	PRIMARY KEY (machine, day, cost_source)
);

CREATE INDEX IF NOT EXISTS idx_agent_session_daily_day
	ON agent_session_daily (day);
