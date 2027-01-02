# Changelog

All notable changes to Console are documented here. This project adheres to
[Semantic Versioning](https://semver.org). While on `0.x`, minor releases may
include breaking changes to the API and plugin protocol.

## [Unreleased]

## [0.10.1] - 2027-01-01

Security release. Upgrade promptly if you run Console without a token
configured (the default loopback quickstart) or with `CONSOLE_AUTH=disabled`.
Details are in the advisory
[GHSA-qmgr-wjjj-4hqp](https://github.com/MooseQuest/console/security/advisories/GHSA-qmgr-wjjj-4hqp).
Servers with authentication on are not affected by it, but should still upgrade
for the other fixes below.

### Security
- Fixes GHSA-qmgr-wjjj-4hqp (high). With no token configured, Console now
  refuses (`403`) state-changing requests that fail the browser cross-origin
  check (`Origin` / `Sec-Fetch-Site`). On a loopback bind it also refuses any
  request whose `Host` is not `localhost`, a loopback IP, or the host of a
  `CONSOLE_TRUSTED_ORIGINS` entry. Clients that send neither header, such as
  `curl`, scripts, SDKs and `console mcp -addr`, are unaffected. If you reach a
  loopback Console through another name, such as a hosts-file alias, add it to
  `CONSOLE_TRUSTED_ORIGINS`. See
  [open mode](docs/security/runtime-hardening.md#open-mode-no-token).
- Credentials inside a component's URL are no longer shown to `read` tokens.
  `https://user:pass@host/?token=abc` now reads back as
  `https://[set]@host/?token=[set]` in the API, MCP and CLI output. Sending it
  back unchanged keeps the stored URL. **If a client edits such a URL, it must
  now include the credentials**; a value that still contains `[set]` returns
  `400`. Checks still use the real URL.
- A check on a malformed URL no longer quotes part of it in the check message.
- Container image: the runtime base is now `gcr.io/distroless/static-debian13`
  (was `static-debian12`). The Debian 12 base still ships `ca-certificates` and
  `tzdata` packages that predate Debian advisories DLA-4845-1, DLA-4792-1,
  DLA-4854-1 and DLA-4867-1; the Debian 13 base has no open advisories. The
  image still runs as the `nonroot` user (uid 65532) with no shell.

## [0.10.0] - 2026-12-31

> **Upgrade note: agent sessions are now pruned.** After you upgrade, an existing
> install running the built-in SQLite store **deletes agent sessions older than
> 30 days** (`CONSOLE_SESSION_RETENTION_DAYS`, default `30`), once their usage
> has been summarized into daily rollups (`CONSOLE_SESSION_ROLLUP_RETENTION_DAYS`,
> default `365`). Deleted session rows cannot be recovered, so back up
> `console.db` first if you want them. The first pass runs one hour after
> `console serve` starts, never at boot, and then hourly. Neither variable
> accepts `0`: startup stops with an error naming the variable. A session that a
> collector still reports is kept even when its last event is old.
>
> - To preview, run `console sessions prune --dry-run`. It prints counts and
>   writes nothing.
> - A session counts toward the server-local day of its `last_event_at` (the
>   process time zone, `TZ`). See [sessions](docs/sessions.md#retention-and-daily-rollups).
> - Stores behind a plugin (including `console-plugin-postgres`) have no session
>   support: nothing runs and nothing is logged there.

> **Upgrade note: check history is now pruned.** After you upgrade, an existing
> install running the built-in SQLite store **deletes checks older than 30
> days** (`CONSOLE_CHECK_RETENTION_DAYS`, default `30`). Deleted rows cannot be
> recovered, so back up `console.db` first if you want the old history. The
> first prune runs 24 hours after `console serve` starts, never at boot, and
> then once a day. Each component's latest check is never deleted, so current
> status and staleness are unaffected.
>
> - To keep everything, set `CONSOLE_CHECK_RETENTION_DAYS=0` before you start
>   the new version.
> - To see what would go before anything is deleted, run
>   `console checks prune --dry-run`. It prints a count and deletes nothing.
> - Stores behind a plugin (including `console-plugin-postgres`) have no check
>   history yet: nothing is pruned there and `GET /api/components/{key}/checks`
>   answers `501`.

> **Upgrade note: `ingest` keys are denied until they have an allow-list.**
> The `ingest` scope has not been in a tagged release, so this only affects
> builds of the Unreleased code. Any `ingest` key created before the allow-list
> existed has an empty list and is refused every record (`403`) until you run
> `console auth key allow <id|name> <pattern>` or send
> `PATCH /api/auth/keys/{id}` with `{"ingest_allow":[...]}`. `eval`, `read`,
> `write` and `admin` keys are unchanged.

Existing SQLite databases also gain `api_keys.ingest_allow` and
`audit_events.detail` on first start (additive; Postgres has no key store and
is unchanged), and an older binary simply ignores them. A stored list that
cannot be read (a hand edit or a corrupt row) matches nothing, whatever the
key's scope, and shows in the key listing as `(unreadable stored list)`; set
it again with `console auth key allow`. A binary from before the `ingest`
scope (v0.9.0 and earlier) cannot list keys once an `ingest` key exists,
because it does not know that scope.

Existing SQLite and Postgres databases gain three columns on `checks` (`vals`,
`unit`, `observed_at`) on first start. No manual step is needed, and an older
binary (v0.8.1 or v0.9.0) can still read and write an upgraded database; it
simply never sees the new columns. Rolling back needs no data change (pruned
history stays deleted). Store plugins must be rebuilt to carry `values`, `unit`
and `observed_at`; one that is not rebuilt silently drops them.

Existing SQLite and Postgres databases also gain a new `agent_sessions` table
and one index on first start (`CREATE TABLE IF NOT EXISTS`; no existing table
changes). It is additive: v0.8.1, v0.9.0 and the current Unreleased binaries
never reference it, so rolling back needs no data change (`DROP TABLE
agent_sessions` is optional).

### Added
- Sessions page. `GET /sessions` (`read` scope) lists coding-agent sessions
  in the Status mold: a `Needs you` table first (every `needs_you` session of
  every machine, longest wait first, last-known rows of a silent collector
  after the live ones, at most 50 rows), then one section per machine with the
  attention state and message of its `claude.<machine>.attention` component
  and a table of its sessions (most urgent first, at most 25 rows, with a note
  that says how many exist). A machine whose collector is silent shows `stale`
  and its rows are marked `stale (<state>)`, never as live. It refreshes every
  `CONSOLE_STATUS_REFRESH` from `GET /sessions/fragment` (`read` scope, its own
  5 second shared cache, dropped after every write made through the process,
  `Cache-Control: no-store`). The page takes no query parameters and shows no
  cost or tokens (they stay on the API and the MCP tools). A store without
  session support (a store plugin, Postgres today) gets an explanatory page
  (`200`, no polling), and a store read failure is a `500` with fixed text.
  Session text is escaped, and it never reaches a log, a metric, the page
  title, an id or a URL. See [sessions](docs/sessions.md#sessions-page).
- Session retention and daily rollups. A new table, `agent_session_daily`, keeps
  one row per machine, local day and cost source (session count, summed
  estimated cost, four token counters; no names). `console serve` runs
  `MaintainSessions` hourly: it rolls up every day inside or leaving the window,
  then deletes sessions whose `last_event_at` and `updated_at` are both before a
  whole-local-day cutoff, in batches. New `console sessions prune
  [--older-than 30d] [--dry-run]` and `console sessions rollup [--day
  YYYY-MM-DD]`. New variables `CONSOLE_SESSION_RETENTION_DAYS` (default `30`)
  and `CONSOLE_SESSION_ROLLUP_RETENTION_DAYS` (default `365`), both `1` to
  `36500`. Logs counts only. Existing SQLite and Postgres databases gain the
  table and one index on first start (additive, `CREATE TABLE IF NOT EXISTS`);
  older binaries never reference it, so rolling back needs no data change, but
  keep the table because after a prune it holds the only copy of old totals.
- Per-machine attention rollup. Console keeps one derived push component per
  machine, `claude.<machine>.attention`, `degraded` while a session is
  `needs_you` or `failed` within the last 15 minutes (message such as `2 need
  you, 1 failed`, counts only), created lazily with `stale_after: 2m` and
  `stale_state: degraded` in the `Agent sessions` group. It is recomputed after
  each `POST /api/ingest` batch stored a session record or a
  `claude.<machine>.heartbeat` result for that machine, outside the batch's
  transaction (a failure is logged and counted, never changes the response).
  `POST /api/ingest` now rejects a `result` record keyed
  `claude.<machine>.attention` with `400`. No notification by default; set
  `CONSOLE_ATTENTION_NOTIFY=true` to opt in. At most 256 such components exist.
  A store plugin (Postgres today) has no session support, so it does nothing
  there. New metrics `console_attention_errors_total` and
  `console_attention_skipped_total{reason}`. See
  [status](docs/status.md#attention-rollup-per-machine).
- Status page sparklines. Components whose checks carry numeric `values` get a
  Trend column: a server-rendered inline-SVG chart of the last
  `CONSOLE_STATUS_SPARKLINE_POINTS` checks (default `60`; `0` or `off` disables
  it; otherwise `10` to `240`), with shape markers for down, degraded and
  unknown periods and a text alternative (title plus range and latest value).
  It also renders in the auto-refresh fragment and after Check now. History is
  read through `ListChecks`, kept in memory per component and read again only
  when the component's latest check changes. A store without check history (a
  store plugin, including `console-plugin-postgres`, until #171) shows no
  column and no error. See [status](docs/status.md#trend-sparklines).
- Read sessions. `GET /api/sessions` (`read` scope; `ingest` keys get `403`)
  lists agent sessions as `{sessions, count, truncated, generated_at}` with
  filters `machine`, `state` (comma-separated), `order` (`newest` or `oldest`)
  and `limit` (1 to 500, default 100). Unknown or repeated parameters and bad
  values are `400`, and a store without session support (a store plugin, so
  Postgres today) answers `501`, never an empty `200`. The MCP tools
  `sessions_list` and `sessions_waiting` (sessions in `needs_you`, longest
  waiting first; `include_your_turn` adds `your_turn`) read the same data and
  mark `name`, `repo` and `worktree` as untrusted text. A `read` key sees every
  machine (allow-lists limit pushes, not reads). No session value is logged or
  used as a metric label. See [sessions](docs/sessions.md#reading).
- Status page auto-refresh. The page now refreshes its component list every
  `CONSOLE_STATUS_REFRESH` (default `30s`; `0` or `off` disables it; otherwise
  `5s` to `1h`) from the new `GET /status/fragment` (`read` scope), which shares
  one render for 5 seconds between viewers (`ETag`, `304`) and drops it after
  every write made through the process. The page shows an `Updated` time, a
  banner when Console answers a refresh with an error, and an `Updates have
  stopped` notice when no answer arrives. Check now and the poll now share one
  in-flight slot (one Check now at a time page-wide; a press during a poll
  waits and runs right after it), a small same-origin script
  (`/static/status-live.js`) keeps keyboard focus on a Check now button across
  refreshes in WebKit, and the sideways scroll on narrow screens moved from
  each section to the whole list. See
  [status](docs/status.md#auto-refresh).
- Session records on `POST /api/ingest`. A new record `kind` of `session` reports
  a coding-agent session (flat, strictly decoded, no prompt, path or email) and
  is written with `UpsertSession`. A session is not a component: it needs no
  component to exist, and an ingest allow-list matches it against the virtual
  key `claude.<machine>.sessions`. `duplicate` also covers a record the store
  ignored as older, and a batch with a session record answers `501` when the
  store has no session support (a store plugin today, so Postgres via the
  plugin). New metric `console_ingest_session_noop_total{reason}`; no session
  value is ever logged, echoed or used as a label. The unknown-kind error now
  reads `supported: result, session`. See [the ingest docs](docs/api.md#session-records).
- Agent sessions store, written by session records on `POST /api/ingest`. A new
  `agent_sessions` table keyed by `(machine, session_id)` holds coding-agent
  session state, usage counters and an optional `cost_source`, behind a new
  optional `store.SessionStore` (`UpsertSession`, `ListSessions`) and
  `core.ValidateSession`, which owns every field limit. An upsert is one
  statement and is order-safe: a record with an older `last_event_at` changes
  nothing, `gone` stays `gone` at an equal timestamp, and absent counters or
  `cost_source` keep the stored values. The built-in SQLite store implements
  it. **The Postgres implementation exists and is tested, but is not reachable
  yet:** Postgres runs only as `console-plugin-postgres`, and the plugin
  protocol has no session calls, so with a store plugin `App.Sessions` is nil.
  The same is true of check history today. The HTTP ingest route for sessions
  is a separate change.
- **No retention yet.** `agent_sessions` keeps one row (roughly 300 bytes) per
  session ever seen, and a `gone` session stays as a row. Nothing prunes the
  table until a retention change lands. See [sessions](docs/sessions.md).
- Check history. `GET /api/components/{key}/checks?since=&limit=` (`read`
  scope) returns a component's stored checks newest first, with `values`,
  `unit` and `observed_at`; `since` is an RFC 3339 time on `checked_at`
  (inclusive), `limit` defaults to 100 and must be 1..1000. A backend without
  history (a store plugin) answers `501`.
- `observed_at` is stored. A record sent to `POST /api/ingest` with an
  `observed_at` keeps it in a new nullable `checks.observed_at` column, returned
  by `GET /api/health`, the history route and the MCP check tools. The result
  route still rejects it, and `checked_at` (the server clock) remains the only
  time used for ordering, retention and staleness, so a skewed collector clock
  cannot keep a component fresh or make it stale.
- Check retention. `console serve` prunes checks older than
  `CONSOLE_CHECK_RETENTION_DAYS` (default `30`, `0` keeps everything), and
  optionally trims each component to its newest `CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT`
  (default off). It deletes in batches of 1000 with a pause between batches,
  never deletes a component's latest check, waits 24 hours after startup before
  the first pass, and logs counts only. `console checks prune [--older-than 30d]
  [--max-rows N] [--dry-run]` prunes on demand. See
  [status](docs/status.md#check-history-and-retention).
- New `ingest` key scope and `POST /api/ingest`, for collectors that only push
  results. An `ingest` key can call that one route and gets `403` everywhere
  else (including `POST /api/components/{key}/result` and every read), and it
  cannot sign in to the dashboard. `write` and `admin` keys can call the route
  too. The body is a batch, `{"records":[{"kind":"result","key":"...",
  "state":1,...}]}`, with an optional per-record `seq` (a repeated or lower
  `seq` for a component is reported as `duplicate` and stores nothing) and an
  optional `observed_at` (validated within 24 hours back and 5 minutes ahead,
  echoed and stored). The whole batch is validated before any record
  applies, and records go through the same engine path as the result route, so
  `values`, `unit` and staleness behave the same. `CONSOLE_INGEST_MAX_BATCH`
  sets the batch cap (default 100, clamped to 1..1000). Create a key with
  `console auth key create collector -scope ingest`. New metric
  `console_ingest_records_total{outcome}`.
- Per-key ingest allow-lists. A managed key carries a list of component-key
  patterns that restricts `POST /api/ingest`: `claude.machine-a.*` covers
  `claude.machine-a.sessions` and `claude.machine-a.heartbeat`. A `*` segment
  matches one segment, a trailing `*` matches one or more, and a bare `*` is
  rejected. A record outside the list fails the whole batch with `403`
  (`records[i]: ...`) before the component lookup, so nothing is stored and the
  key cannot probe other components. **An `ingest` key with an empty list is
  denied every record**, so after upgrading, set `-allow` on each `ingest` key
  (`console auth key allow <id|name> <pattern>`, or
  `PATCH /api/auth/keys/{id}`). `write` and `admin` keys may carry a list too,
  which restricts only `POST /api/ingest`; with no list they are unrestricted,
  as before. Set a list with `ingest_allow` on `POST /api/auth/keys`, the new
  `PATCH /api/auth/keys/{id}` (replaces the whole list), `console auth key
  create -allow` or `console auth key allow`. `GET /api/auth/keys` and the
  dashboard keys page show it (`ingest_allow` is always an array), and changes
  are audited as `key.create` (with the list) and the new `key.allow.set`
  (`{"from":[...],"to":[...]}`), shown by the new `detail` field of
  `GET /api/auth/audit` and `console auth audit list`. See
  [api](docs/api.md#ingest-allow-lists).
- Push components report staleness. Set `config.stale_after` (required, a Go
  duration) and optionally `config.stale_state` (`degraded` or `down`, default
  `down`). When no result arrives for longer than `stale_after`, `GET
  /api/health`, the MCP health tools and the dashboard show the component as
  stale, with the new `stale` and `last_state` fields. The Status and Overview
  pages show `stale (down)` or `stale (degraded)` as text.
- `console serve` notifies when a push component goes stale and when it
  recovers, using the existing `component_down`, `component_degraded` and
  `component_recovered` events (stale messages start with `stale:`). It sweeps
  every `CONSOLE_STALE_SWEEP_INTERVAL` (default `30s`, `0` turns it off), sends
  nothing for one interval after startup, and keeps no state in the database.
  Run it on one replica only. Failed sweeps count in
  `console_notify_sent_total{sink="stale_sweeper",outcome="error"}`. See
  [status](docs/status.md#stale-notifications).
- A check can carry structured numeric `values` (up to 16 named entries) and a
  single `unit`. Push them with `POST /api/components/{key}/result`; status
  providers and status plugins can return them too. They appear in
  `GET /api/health`, the check responses and the MCP check tools. Invalid
  values from a push return `400`; invalid values from a provider are dropped
  and the check is still recorded. See `docs/api.md`.

### Changed
- Creating or updating a `push` component without a valid `stale_after` now
  returns `400`. Existing push components without it must be updated.
- `check` on a push component, and `RunAll`, no longer record a result for it.
- `GET /api/health` now lists push components that have not reported yet.
- Out-of-process store plugins must be rebuilt to carry values. A store plugin
  built before this release keeps working but silently drops `values` and
  `unit` when checks cross the plugin boundary. Status plugins that have not
  been rebuilt simply emit none.

### Security
- `console serve` no longer prints the database password in its startup
  line. A Postgres URL's password and password query parameters, and a
  key/value DSN's `password=`, now show as `xxxxx`.

## [0.9.0] - 2026-12-30

Existing SQLite and Postgres databases gain two columns on first start. No
manual step is needed.

`PUT /api/components/{key}` replaces the whole component, so a client that
updates components must send `group` and `labels` back or they are cleared. The
MCP `add_component` tool and the CLI do not set them yet.

### Security
- The dashboard no longer loads htmx from `unpkg.com`. htmx 2.0.11 (was 2.0.4)
  is embedded in the binary and served with an integrity hash, and the
  Content-Security-Policy now allows scripts only from Console itself. The
  dashboard also works without internet access.

### Added
- `POST /api/components/{key}/result` (needs a `write` token) lets an external
  job push a component's state and message. Input is validated strictly, the
  check time is always stamped by the server, and state transitions fire the
  same notifications as a pulled check. If the result cannot be stored, the
  response is `500` so the job can push again.
- `console-plugin-ntfy`: a notifier that publishes events to an ntfy topic
  (`CONSOLE_NTFY_TOPIC`, `CONSOLE_NTFY_SERVER`, `CONSOLE_NTFY_TOKEN_FILE`), with
  severity mapped to ntfy priority, a title, and tags. The access token is read
  from a file and never logged.
- `console healthz` probes `GET /healthz` and exits non-zero when the server is
  unhealthy; the container image now declares a `HEALTHCHECK` that uses it.
- `ConsoleNotifyErrors` alert rule for failing notification sinks
  (`console_notify_sent_total{outcome="error"}`).
- `CONSOLE_CLIENT_IP_HEADER` (off by default): behind a trusted reverse proxy,
  key the login throttle on the client IP in this header instead of the proxy's
  address, so clients get separate buckets.
- `CONSOLE_TRUSTED_ORIGINS`: origins allowed through the dashboard cross-origin
  check when a proxy rewrites `Host`, which previously made every dashboard
  POST (including login) fail with `403`. A trailing slash, uppercase letters
  and a default port are normalized.
- Components accept an optional `group` string and an optional `labels` map of
  string key/value tags, over the HTTP API, the plugin store protocol (fields 8
  and 9) and both built-in stores. Both fields are omitted from JSON when empty,
  so existing clients and payloads are unaffected. Labels are never redacted;
  dotted key prefixes (for example `team.owner`) are the interim namespacing
  convention.

## [0.8.1] - 2026-12-30

Security release. Upgrade from v0.8.0 promptly: a remote client can crash its
HTTP server (GO-2026-6859).

Before upgrading:

- **SQLite backups:** the database now runs in WAL mode, so `console.db-wal` and
  `console.db-shm` appear next to `console.db`. Copying only `console.db` from a
  running server can miss recent changes. Keep the database on a local
  filesystem, not NFS or SMB. See
  [SQLite files and backups](docs/docker.md#sqlite-files-and-backups).
- **Postgres plugin:** check DSNs that use `sslmode=verify-ca` (see Changed).

### Security
- Floor raised to **Go 1.26.12**, which clears stdlib advisories GO-2026-6859
  (`net/http`: remote HTTP/1 server crash through a `MaxBytesReader` header
  race), GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051,
  and GO-2026-7052.
- `golang.org/x/net` updated to v0.65.0 (GO-2026-6860, GO-2026-6866,
  GO-2026-7051).
- Postgres plugin: `pgx` updated to v5.14.1. The most serious fix is
  GHSA-w722-7wvf-5whx (high): `sslmode=verify-ca` without a root certificate
  accepted a certificate for any host name. Also fixes GHSA-xj8m-whmx-jxhc,
  GHSA-6h54-xp68-7vc5, and GHSA-m6r9-8553-h4xj.

### Added
- Managed API keys, stored in SQLite, that can be created, expired and revoked
  without a restart. Only the SHA-256 digest is stored, and the token is shown
  once. They work alongside the `CONSOLE_*_TOKENS` variables, at least one of
  which must still be set to turn authentication on. Plugin stores do not support
  managed keys.
  - CLI: `console auth key create|list|revoke`.
  - API (`admin` scope): `POST` and `GET /api/auth/keys`,
    `DELETE /api/auth/keys/{id}`. A caller cannot create a key with more access
    than its own.
  - Dashboard: an **API keys** page at `/keys` for `admin` sessions.
- Audit log of key creation, revocation and pruning, available through
  `console auth audit list|prune`, `GET /api/auth/audit` (`admin` scope) and the
  API keys page. `CONSOLE_AUDIT_RETENTION_DAYS` sets how long `console serve`
  keeps events (default `90`; `0` keeps them forever).

### Changed
- SQLite databases use WAL mode, with writes serialized and reads concurrent.
- Postgres plugin: a DSN with `sslmode=verify-ca` and no root certificate now
  also checks the host name, so a mismatched host fails to connect. Set
  `sslrootcert` to keep the previous `verify-ca` behavior. PostgreSQL 14 is no
  longer supported by `pgx`.
- Dependencies updated: `modernc.org/sqlite` v1.64.0, `grpc` v1.86.0, MCP
  `go-sdk` v1.9.1, and OpenTelemetry v1.48.0 (`contrib/otel`).

### Fixed
- Concurrent writes to a SQLite database could fail with `SQLITE_BUSY`.

## [0.8.0] - 2026-10-30

### BREAKING

Console now ships built-in authentication, default-deny, in a single `0.x`
release (no warn-first period). Review before upgrading:

- **`console serve` (and the container) refuses to start on a non-loopback
  address** (including `:8080` and `0.0.0.0`, which the container image uses by
  default) unless a token is configured or `CONSOLE_AUTH=disabled` is set. The
  same check covers a non-loopback `CONSOLE_METRICS_ADDR`. Loopback without
  tokens still runs open, as before.
- **`GET /api/health` now needs a `read` token** once auth is enabled. Use the
  new unauthenticated `GET /healthz` (returns `ok`) for liveness probes: Docker,
  Kubernetes, load balancers, uptime monitors.
- **`/metrics` needs a `read` token** once auth is enabled, on the main listener
  and on `CONSOLE_METRICS_ADDR`. Configure Prometheus with an `authorization`
  scrape setting.
- **`console mcp -addr` against an authenticated server needs a token**:
  `CONSOLE_TOKEN` or `-token-file`.
- The JSON API and dashboard otherwise require a bearer token (or a dashboard
  login session) with the right scope: `eval` < `read` < `write` < `admin`.

Upgrade checklist:

1. Generate a token: `console auth token` (or
   `docker run --rm ghcr.io/moosequest/console auth token`).
2. Set `CONSOLE_ADMIN_TOKENS` (or `CONSOLE_ADMIN_TOKENS_FILE`) on the server,
   plus `CONSOLE_WRITE_TOKENS` / `CONSOLE_READ_TOKENS` / `CONSOLE_EVAL_TOKENS`
   for least-privilege clients.
3. Point health probes at `/healthz` instead of `/api/health`.
4. Give Prometheus a `read` token; give app clients an `eval` token and send
   `Authorization: Bearer <token>`; give `console mcp -addr` a `CONSOLE_TOKEN`.
5. Behind a reverse proxy: read the proxy and login-throttle notes in
   [runtime hardening](docs/security/runtime-hardening.md). If your own
   authenticating proxy already protects Console you can keep working by adding
   a token, or by setting `CONSOLE_AUTH=disabled` (startup logs a warning).

Migration is configuration-only (no data migration). Rolling back to the
previous release restores the old open behaviour.

### Added
- Built-in authentication: static bearer tokens with `eval`/`read`/`write`/`admin`
  scopes, `console auth token`, dashboard login with server-side sessions,
  CSRF protection for cookie sessions, login throttling, and audit log lines for
  mutating requests.
- `GET /healthz`, an unauthenticated liveness endpoint.
- Component `config` secrets are write-only: secret-named keys render as
  `"[set]"` on every read path.
- `CONSOLE_COOKIE_SECURE` (`auto` | `always`) for the session cookie.

### Security
- Documented known limitations: secrets embedded in a component `url` value are
  not redacted (redaction is by config key name), and `localhost` is trusted
  by name for the loopback checks.

## [0.7.0] - 2026-10-27

### Security
- Floor set to **Go 1.26.10**, which clears stdlib advisory GO-2026-6809
  (`crypto/x509`). Release bundles are built with this toolchain.

### Changed
- **Raised the `go.mod` floor to Go 1.26** (from 1.25.13). Building from source
  now needs Go 1.26.10+; the container build image moves to `golang:1.26`. This
  unblocks dependency releases that require Go 1.26.
- Dependency bumps: `modernc.org/sqlite` v1.53.0 → v1.60.1 (with `modernc.org/libc`
  v1.78.0), and indirect `x/net`, `x/sys`, `x/text`, `x/sync`, `x/term`, `x/oauth2`
  and others to their latest. `govulncheck ./...` reports no vulnerabilities.

- CI actions (SHA-pinned): `actions/checkout` v7.0.0 → v7.0.1, `actions/setup-go`
  v6.5.0 → v7.0.0, `docker/login-action` → v4.6.0, `docker/setup-buildx-action`
  and `docker/setup-qemu-action` → v4.3.0. The `govulncheck` CI job now installs
  its tool with `GOTOOLCHAIN=auto` so it keeps working across Go floors.

### Added
- Design doc for an APM harness (`docs/design/apm.md`); tracked in epic #54.

## [0.6.2] - 2026-10-07

### Security
- Raised the `go.mod` floor to **Go 1.25.13**, clearing eight standard-library
  advisories (GO-2026-6218 `net/url`, -6091 `html/template`, -6090 `crypto/tls`,
  -6089 / -5026 `net/http`, -6088 `encoding/xml`, -5972 `encoding/asn1`).
  Release bundles are built with this floor toolchain.
- Dependency advisories fixed: `google.golang.org/grpc` v1.82.0 → v1.84.0
  (GO-2026-6443, -6348, -6061) and `golang.org/x/text` v0.37.0 → v0.41.0
  (GO-2026-6629, -5970). `govulncheck ./...` now reports no vulnerabilities.

### Changed
- Dependency bumps: `github.com/jackc/pgx/v5` v5.10.0 → v5.11.0,
  `github.com/modelcontextprotocol/go-sdk` v1.6.1 → v1.8.0,
  `google.golang.org/protobuf` v1.36.11 → v1.36.12, plus indirect `x/net`,
  `x/sys`, `x/sync`, `x/term` and `genproto`. `modernc.org/sqlite` is held at
  v1.53.0 (and `x/net`/`x/sys` etc. short of their latest) because the newest
  releases require Go 1.26; the floor stays on 1.25.

## [0.6.1] - 2026-07-14

### Security
- **Release binaries are now built with the pinned `go.mod` floor toolchain.**
  The v0.6.0 downloadable bundles were built with a local Go toolchain
  (go1.26.4) that predated the fix for stdlib advisory GO-2026-5856 (Encrypted
  Client Hello privacy leak in `crypto/tls`, fixed in go1.25.12 / go1.26.5), so
  they carried it; v0.6.1 rebuilds every bundle clean (verified with
  `govulncheck -mode=binary`). `scripts/dist.sh` now exports
  `GOTOOLCHAIN=go<go.mod floor>` so release artifacts always match the declared
  floor and this can't recur. (The container image was already built in CI with
  a patched toolchain and was unaffected.)

### Changed
- Dependency bumps: `google.golang.org/grpc` v1.81.1 → v1.82.0,
  `modernc.org/sqlite` v1.52.0 → v1.53.0; CI actions `actions/checkout`
  v6.0.3 → v7.0.0 and `actions/setup-go` v6.4.0 → v6.5.0 (both SHA-pinned).

## [0.6.0] - 2026-07-13

### Added
- **Container image** — Console now ships as a small multi-arch
  (`linux/amd64` + `linux/arm64`) image (~20 MB, distroless, nonroot) published
  to `ghcr.io/moosequest/console` and `moosequest/console` on Docker Hub. Run it
  with `docker run -p 8080:8080 ghcr.io/moosequest/console`. A `docker.yml`
  workflow builds and pushes on version tags (and manual dispatch); a
  `docker-compose.yml` and [docs/docker.md](docs/docker.md) cover persistence
  and configuration.

### Security
- Raised the `go.mod` floor to **Go 1.25.12**, which clears a new standard-library
  advisory (GO-2026-5856, Encrypted Client Hello privacy leak in `crypto/tls`);
  docs updated.

### Docs
- Documentation-accuracy pass (per `docs/librarian/remediation-2026-07-02.md`):
  corrected the plugin catalog (12 plugins; notify seam's five sinks now include
  Discord and PagerDuty) across the README, architecture, and notifications docs;
  added the `mcp` subcommand to CLI listings; refreshed stale version references
  (getting-started download links, CONTRIBUTING, license analysis → v0.5.0);
  reframed the "only dependency is sqlite" claims to the current pure-Go,
  cgo-free dependency set; corrected the plugin env-inheritance mechanism and the
  notifier egress/secret enumerations in the security SOPs; and added a
  `CONTRIBUTORS.md` (previously referenced but missing).

## [0.5.0] - 2026-07-02

### Added
- **MCP server** — a new `console mcp` subcommand serves Console over the Model
  Context Protocol (stdio), so an AI agent (Claude Desktop, Claude Code, or any
  MCP host) can operate an instance: list and evaluate feature flags, read
  component health, and — with `-write` — create, toggle, and delete flags and
  components (`delete_*` annotated destructive). Also exposes `console://health`
  and `console://flags` resources and an `onboard` prompt. By default it drives
  the engines in-process (no running server); `-addr host:port` instead targets
  a running `console serve`. See [docs/mcp.md](docs/mcp.md).

### Changed
- Second direct dependency added: `github.com/modelcontextprotocol/go-sdk`
  (pure-Go; the binary stays cgo-free and statically linkable). `modernc.org/sqlite`
  remains the only other direct dependency.

## [0.4.0] - 2026-06-22

### Plugins
- **Notifiers** — `console-plugin-discord` (posts each event to a Discord
  channel Webhook as a colored embed; no bot token, reads
  `CONSOLE_DISCORD_WEBHOOK_URL`) and `console-plugin-pagerduty` (PagerDuty Events
  API v2 — a component going down/degraded *triggers* an alert and the matching
  recovery *resolves* it, correlated by a per-component dedup key so the pair
  becomes one incident; flag changes are skipped; reads
  `CONSOLE_PAGERDUTY_ROUTING_KEY`). The notifier seam now ships five sinks.

## [0.3.1] - 2026-06-20

Cleanup + hardening release.

### Changed
- The binary now reports an accurate version: release builds stamp the tag, and
  `go install`-ed builds fall back to the module version (was a hardcoded
  `0.1.0-dev`).
- Removed dead configuration fields (`CONSOLE_LLM_PROVIDER` and the unused
  Anthropic/Cloudflare/model/Slack config) — AI-Assisted onboarding is enabled
  solely via `CONSOLE_LLM_PLUGIN`; provider-specific env vars are read by the
  relevant plugin. CLI help and the generated onboarding guide updated to match.
- Set the `go.mod` floor to **Go 1.25.11** — the patched toolchain that clears
  the latest stdlib advisories (was over-specified at 1.26.4); docs updated.

### Security
- Added a `Permissions-Policy` response header (`camera=(), microphone=(),
  geolocation=()`).
- Pinned GitHub Actions bumped to `actions/checkout@v6` and `actions/setup-go@v6`.

### Docs
- Implemented the librarian documentation-accuracy pass and refreshed the docs
  site (`docs/index.html`) to the out-of-process four-seam plugin model.

## [0.3.0] - 2026-06-17

### Added
- **Open the dashboard on your phone** — `console qr` renders a scannable
  terminal QR code of `http://<LAN-IP>:<port>`, and `console serve --qr` prints
  it at startup. `-url` encodes any address (e.g. a tunnel URL) for remote
  access. Same-Wi-Fi use is the safe default; it warns when bound to loopback
  and that exposing the (still unauthenticated) dashboard needs a trusted
  network. README documents the LAN and tunnel paths.

### Distribution
- Release bundles now include **Windows** (amd64/arm64) alongside macOS/Linux,
  plus a **`SHA256SUMS.txt`** for integrity. New `make dist` builds all bundles.
- README **Install** section with verify-and-run steps per OS.

## [0.2.1] - 2026-06-17

Security hardening release (from a repo-wide security review + `govulncheck`).

### Security
- Bumped `golang.org/x/net` → v0.55.0 and `golang.org/x/sys` → v0.45.0, clearing
  8 transitive advisories (none were reachable from Console's code).
- Plugins: enabled go-plugin **AutoMTLS** so only the launching host can talk to
  a plugin's gRPC port.
- The HTTP server now **defaults to loopback** (`127.0.0.1:8080`) — it has no
  built-in auth yet, so exposing it is now a deliberate opt-in behind an
  authenticating reverse proxy. Added server timeouts, a 1 MiB request-body cap,
  and security headers (nosniff, `X-Frame-Options`, `Referrer-Policy`, CSP).
- Bounded LLM provider response reads; bounded `RunAll` concurrency; redacted
  secret-bearing URLs from notifier error logs.
- Supply chain: pinned GitHub Actions to commit SHAs, added a `govulncheck` CI
  job, and enabled Dependabot.
- Added security SOPs under `docs/security/` (supply chain, plugin trust,
  runtime hardening) and a hardening/deployment note in `SECURITY.md`.

## [0.2.0] - 2026-06-16

Six new plugins, a cross-platform developer guide, and a support contact.

### Plugins

- **Status providers** — `console-plugin-heroku` (`heroku`; maps dyno state) and
  `console-plugin-sentry` (`sentry`; maps a project's unresolved-issue count),
  both selected via `CONSOLE_STATUS_PLUGINS`.
- **Notifiers** — `console-plugin-webhook` (POSTs each event as JSON, with an
  optional `X-Webhook-Secret`) and `console-plugin-email` (SMTP), both selected
  via `CONSOLE_NOTIFY_PLUGINS`.
- **LLM providers** — `console-plugin-openai` (GPT; default model `gpt-4o-mini`)
  and `console-plugin-ollama` (local, no API key; default model `llama3.1`),
  selected via `CONSOLE_LLM_PLUGIN`.

The plugin catalog now spans ten binaries across all four seams; see
[docs/plugins-architecture.md](docs/plugins-architecture.md).

### Project

- **Developer guide** — `docs/development.md` covers building, running with
  plugins, testing, and cross-compiling on **macOS, Linux, and Windows**.
- **Support contact** — questions and security reports go to
  **support@moosequest.net** (see `SECURITY.md`).

## [0.1.0] - 2026-06-16

First release: a modular, self-hostable control plane for feature flags and
status monitoring, with an out-of-process plugin system.

### Core

- **Feature flags** — scopes (`all` / `beta` / `alpha` / `cohort` / `experiment`),
  deterministic percentage rollout (stable per `flag`+`subject`), and boolean or
  weighted multivariate variants.
- **Status monitoring** — components checked by named providers, with a built-in
  `http` provider and worst-wins health aggregation (an unchecked component never
  masks a real outage).
- **Events & notifications** — the engines emit events on health transitions
  (down / degraded / recovered) and flag changes, fanned out to notifier sinks.
- **Onboarding** — a Human (interactive) mode and an AI-Assisted mode that drafts
  a setup plan, both producing an applyable plan and a Markdown setup guide.
- **Interfaces** — JSON API, a server-rendered htmx dashboard, and a `console`
  CLI (`serve`, `flag`, `status`, `onboard`).
- **Single static binary** — pure-Go, cgo-free, with an embedded SQLite default.

### Plugins (out-of-process, gRPC)

All four extension seams run as separate executables the host launches and talks
to over gRPC ([hashicorp/go-plugin](https://github.com/hashicorp/go-plugin)), so
capabilities are added by dropping a binary — no core recompile. Defaults
(SQLite storage, `http` status) stay built in.

- `console-plugin-postgres` — Postgres storage backend (`CONSOLE_STORE_PLUGIN`).
- `console-plugin-cloudflare` — Cloudflare Workers health status provider
  (`CONSOLE_STATUS_PLUGINS`).
- `console-plugin-slack` — Slack Incoming Webhook notifier (`CONSOLE_NOTIFY_PLUGINS`).
- `console-plugin-anthropic` — Anthropic (Claude) LLM for AI-Assisted onboarding
  (`CONSOLE_LLM_PLUGIN`).

Host↔plugin compatibility is governed by the go-plugin handshake
`ProtocolVersion` (currently `1`), independent of this release version.

### Project

- Licensed under **AGPL-3.0** with a contributor CLA.
- Documentation site under `docs/` (GitHub Pages).

[0.6.1]: https://github.com/MooseQuest/console/releases/tag/v0.6.1
[0.6.0]: https://github.com/MooseQuest/console/releases/tag/v0.6.0
[0.5.0]: https://github.com/MooseQuest/console/releases/tag/v0.5.0
[0.4.0]: https://github.com/MooseQuest/console/releases/tag/v0.4.0
[0.3.1]: https://github.com/MooseQuest/console/releases/tag/v0.3.1
[0.3.0]: https://github.com/MooseQuest/console/releases/tag/v0.3.0
[0.2.1]: https://github.com/MooseQuest/console/releases/tag/v0.2.1
[0.2.0]: https://github.com/MooseQuest/console/releases/tag/v0.2.0
[0.1.0]: https://github.com/MooseQuest/console/releases/tag/v0.1.0
