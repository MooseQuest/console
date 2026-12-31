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
