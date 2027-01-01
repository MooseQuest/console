# HTTP API reference

Console exposes a JSON HTTP API over the flag and status engines. The dashboard
is just a client of this same API, and it is how your applications integrate
today — there is **no native client SDK yet** (it's on the roadmap; integrate via
HTTP for now).

- [Conventions](#conventions)
- [Authentication and scopes](#authentication-and-scopes)
- [Errors](#errors)
- [Health](#health)
- [Flags](#flags)
- [Components](#components)
- [Sessions](#sessions)
- [Integrating from app code](#integrating-from-app-code)

## Conventions

- Base URL defaults to `http://localhost:8080` (`CONSOLE_ADDR`, default
  `127.0.0.1:8080` — loopback).
- All request and response bodies are JSON. Send `Content-Type: application/json`
  on writes.
- Resources are addressed by their `key`.

### Security

- **Authenticated by default once a token is configured.** See
  [Authentication and scopes](#authentication-and-scopes). `console serve`
  refuses to bind a non-loopback address without a token.
- **Request bodies are capped at 1 MiB.** An over-limit body is rejected rather
  than buffered.
- The server sets security headers on every response: `X-Content-Type-Options:
  nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and a
  restrictive Content-Security-Policy.

| Method | Path | Scope | Description |
|---|---|---|---|
| `GET` | `/healthz` | none | Liveness probe (returns `ok`) |
| `GET` | `/api/health` | `read` | Aggregate health snapshot |
| `GET` | `/api/flags` | `read` | List flags |
| `POST` | `/api/flags` | `write` | Create a flag |
| `GET` | `/api/flags/{key}` | `read` | Get a flag |
| `PUT` | `/api/flags/{key}` | `write` | Update a flag |
| `DELETE` | `/api/flags/{key}` | `write` | Delete a flag |
| `POST` | `/api/flags/{key}/evaluate` | `eval` | Evaluate a flag for a subject |
| `GET` | `/api/components` | `read` | List components |
| `POST` | `/api/components` | `write` | Create a component |
| `GET` | `/api/components/{key}` | `read` | Get a component |
| `PUT` | `/api/components/{key}` | `write` | Update a component |
| `DELETE` | `/api/components/{key}` | `write` | Delete a component |
| `POST` | `/api/components/{key}/check` | `write` | Run a check now |
| `POST` | `/api/components/{key}/result` | `write` | Push a result for a component |
| `GET` | `/api/components/{key}/checks` | `read` | Stored check history, newest first |
| `GET` | `/api/sessions` | `read` | Agent sessions, filtered and capped (`501` without session support) |
| `POST` | `/api/ingest` | `ingest` | Push a batch of results (also accepts `write` and `admin`) |
| `POST` | `/api/auth/keys` | `admin` | Create a managed key (token shown once) |
| `GET` | `/api/auth/keys` | `admin` | List managed keys |
| `PATCH` | `/api/auth/keys/{id}` | `admin` | Replace a managed key's ingest allow-list |
| `DELETE` | `/api/auth/keys/{id}` | `admin` | Revoke a managed key |
| `GET` | `/api/auth/audit` | `admin` | List key audit events |

## Authentication and scopes

When at least one token is configured (`CONSOLE_ADMIN_TOKENS`,
`CONSOLE_WRITE_TOKENS`, `CONSOLE_READ_TOKENS`, `CONSOLE_EVAL_TOKENS`, or the
`_FILE` variants), every endpoint except `/healthz` requires a bearer token:

```bash
export CONSOLE_TOKEN=$(console auth token)   # generate once; configure it on the server
curl -H "Authorization: Bearer $CONSOLE_TOKEN" localhost:8080/api/flags
```

Scopes are hierarchical, `admin` > `write` > `read` > `eval`: a token can call
any endpoint that needs its scope or a lower one. The table above lists the
scope each endpoint needs. Use an `eval` token in application code (it can only
evaluate flags), a `read` token for dashboards, monitors and Prometheus, and a
`write` token for automation that changes state. The dashboard routes (`/`,
`/flags`, `/status`) need `read`, and its toggle and check actions need `write`.
The API keys page (`/keys`) needs `admin`.

`ingest` is a narrow scope outside that hierarchy, for collectors that only
push results. An `ingest` key can call `POST /api/ingest` and nothing else: it
gets `403` on every other route, including `POST /api/components/{key}/result`
and every read, and it cannot sign in to the dashboard. `write` and `admin`
keys can also call `POST /api/ingest`, since they can already push results;
`eval` and `read` keys cannot. `ingest` keys exist only as managed keys
(`console auth key create collector -scope ingest`); there is no
`CONSOLE_INGEST_TOKENS` variable.

Every managed key can carry an **ingest allow-list**: the component keys it may
push through `POST /api/ingest` (see [Ingest allow-lists](#ingest-allow-lists)).
An `ingest` key with an empty list is denied every record, so an `ingest` key
is useless until a list is set. A `write` or `admin` key with an empty list is
unrestricted on ingest, as before, and a non-empty list restricts it on
`POST /api/ingest` only; the list never gates `POST /api/components/{key}/result`
or any other route. Env-defined tokens have no key id and are never restricted.

- `GET /healthz` is the only unauthenticated API route. `GET /api/health` now
  needs `read`; point probes at `/healthz`.
- `GET /metrics` needs `read` (see [observability](observability.md)).
- Browsers sign in at `/login` with a token and get a session cookie; that path
  is for the dashboard. API clients should send the `Authorization` header,
  which is never combined with the cookie and needs no CSRF token.
- With no token configured, Console runs open, but only on a loopback bind.

### Managed API keys (`console auth key`)

Besides the environment tokens, SQLite deployments can store keys, which can
be created, expired and revoked without a restart:

```bash
console auth key create ci-bot -scope read -expires-in 90d   # prints the token once
console auth key list [-json]                                  # never shows digests
console auth key revoke ci-bot                                 # by id or by name
console auth key create collector-machine-a -scope ingest -allow 'claude.machine-a.*'
console auth key allow collector-machine-a 'claude.machine-a.*' job.nightly   # replace the list
console auth key allow collector-machine-a                     # show it; -clear empties it
console auth audit list [-since 7d] [-limit 50] [-json]
console auth audit prune [-older-than 90d | -all]
```

- `create` prints the plaintext token to stdout exactly once and stores only its
  SHA-256 digest; lose it and you must create a new key. `-scope` is required;
  `-expires-in` takes Go durations or whole days (`36h`, `90d`) and must be
  positive.
- `revoke` resolves its argument as a key id first, then as a name. The server
  re-checks the key store on every request, so revocation takes effect on the
  next request, provided the CLI and the server share the same SQLite file
  (the same `CONSOLE_DB`).
- `-allow` (on `create`) and `key allow` set the key's ingest allow-list; see
  [Ingest allow-lists](#ingest-allow-lists). `-allow` is repeatable and also
  accepts commas. `key allow <id|name> [pattern ...]` replaces the whole list,
  with no patterns it prints the current list (one per line), and `-clear` sets
  it empty. Put a `--` before a pattern that starts with a dash. A bad pattern
  is a usage error (exit `2`) and changes nothing. `key list` has an ALLOW
  column (`(none: ingest denied)` for an ingest key with no list, `-` for a
  key with no list on another scope) and `-json` carries `ingest_allow`.
- Key creation, revocation, list changes and pruning are recorded as audit
  events with principal `cli`; the target is the key id (or, for `audit.prune`,
  the number of events deleted). `audit list` shows each event's detail.
- `audit prune` with no flag deletes events older than
  `CONSOLE_AUDIT_RETENTION_DAYS` (default 90). If that is `0` (keep forever) it
  refuses and asks for `-older-than`. `-older-than 0` is refused unless `-all`,
  and `-all` cannot be combined with a positive `-older-than`.
- Backends without a key store (plugin stores) cannot use these commands; use
  the `CONSOLE_*_TOKENS` variables.
- Exit codes: `2` for usage errors, `1` for runtime errors (unknown key,
  already revoked, store failures).

### Managed keys over HTTP (`/api/auth/*`)

The same keys can be managed over HTTP with an `admin` token. All five routes
need `admin`, are never cacheable (`Cache-Control: no-store`), and answer
`501 Not Implemented` when the storage backend has no key store (plugin
stores); use the `CONSOLE_*_TOKENS` variables there. Env-defined tokens are not
keys: they are not listed and cannot be revoked here.

| Method | Path | Description |
|---|---|---|
| `POST` | `/api/auth/keys` | Create a key; the token is returned once |
| `GET` | `/api/auth/keys` | List keys (no tokens, no digests) |
| `PATCH` | `/api/auth/keys/{id}` | Replace a key's ingest allow-list |
| `DELETE` | `/api/auth/keys/{id}` | Revoke a key |
| `GET` | `/api/auth/audit` | List key audit events, newest first |

**Create.** Body `{"name": "ci-bot", "scope": "read", "expires_at": "2027-01-01T00:00:00Z",
"ingest_allow": ["claude.machine-a.*"]}`; `expires_at` and `ingest_allow` are
optional (`expires_at` is RFC3339 and must be in the future; `ingest_allow` is
only valid for `ingest`, `write` and `admin` keys). The body is capped at
16 KiB (`413` beyond) and unknown fields are rejected.

```bash
curl -sX POST localhost:8080/api/auth/keys -H "Authorization: Bearer $CONSOLE_TOKEN" \
  -d '{"name":"ci-bot","scope":"read"}'
# → 201 {"id":"…","name":"ci-bot","scope":"read","status":"active",
#        "created_at":"…","expires_at":null,"last_used_at":null,"revoked_at":null,
#        "ingest_allow":[],"key":"csk_…"}
```

`key` is the plaintext token. It appears only in this response; only its
SHA-256 digest is stored. Statuses: `400` (missing or oversized name, invalid
scope, past or malformed `expires_at`, an invalid `ingest_allow` pattern, bad JSON), `403` (the requested scope is
above the caller's own: a caller can never mint a key more powerful than
itself), `409` (name already in use), `413`.

**List.** `200` with an array of `{id, name, scope, status, created_at,
expires_at, last_used_at, revoked_at, ingest_allow}`; `status` is `active`,
`expired` or `revoked`. `ingest_allow` is always an array: `[]` when empty,
never `null` or absent. `POST` echoes it too.

**Set the allow-list.** `PATCH /api/auth/keys/{id}` with `{"ingest_allow":
["claude.machine-a.*", "job.nightly"]}` replaces the whole list (there is no
partial add or remove, so a retry is safe) and returns `200` with the updated
key (the same shape as one list entry). `[]` clears it. `ingest_allow` is
required; an empty body or `null` is `400`. The change applies on the key's
next request. Statuses: `400` (an invalid pattern, more than 32 patterns, a
non-empty list on an `eval` or `read` key, bad JSON), `404` (unknown id), `409`
(the key is revoked), `413` (body over 16 KiB).

**Revoke.** `204` on success, `404` for an unknown id, `409` if already
revoked. Revocation applies on the next request. Revoking the key that
authenticated the request (including a dashboard session signed in with it) is
refused with `409` to avoid locking yourself out; add `?force=true` (exact
value) to override.

**Audit.** `GET /api/auth/audit?since=<RFC3339>&limit=<n>` returns `[{id, at,
principal, action, target, request_id, detail}]`. `detail` is a JSON string
describing the change, or empty: `key.create` with a list carries
`{"ingest_allow":[...]}` and `key.allow.set` carries `{"from":[...],"to":[...]}`.
`limit` defaults to 100 and is at most
1000 (`400` otherwise). When `CONSOLE_AUDIT_RETENTION_DAYS` is above 0, `since`
is floored at now minus the retention window, so events awaiting the daily
prune are never returned. `request_id` is the `X-Request-Id` of the request that
caused the event (empty for CLI actions). The acting principal is the caller's
audit name; with auth disabled (loopback) there is no principal, so events are
recorded as `anonymous` and the scope-ceiling check is skipped.

Browser sessions work too, but unsafe requests (`POST`, `PATCH`, `DELETE`) with a session
cookie must carry the session's CSRF token (`X-CSRF-Token`); bearer-token
clients need none.

### API keys in the dashboard (`/keys`)

Admins can manage the same keys from the dashboard: the **API keys** page
(sidebar link, shown only to `admin` sessions) creates, lists and revokes
managed keys and shows the key audit log. It uses the same engine as the CLI
and the HTTP API, so the scope ceiling, unique names, future-only expiry and
the persisted `key.create` / `key.revoke` audit events are identical (the
acting principal is the session's, with the request ID).

| Method | Path | Scope | Description |
|---|---|---|---|
| `GET` | `/keys` | `admin` | Page: create form, key list, audit log (`?since=1h\|24h\|7d\|all`, default `24h`; anything else is `400`) |
| `POST` | `/keys` | `admin` | Create from the form; `201` page showing the token once |
| `POST` | `/keys/{id}/revoke` | `admin` | Two steps: without `confirm=1` a confirmation page, with it the revoke (`303` to `/keys?revoked=1`) |
| `GET` | `/keys/audit?since=` | `admin` | Audit fragment for htmx |

- These are browser forms: every `POST` needs the session CSRF token
  (`csrf_token` field) like the other dashboard actions. Anonymous browsers
  are redirected to `/login`; non-admin sessions get `403`.
- The new token appears only in the body of the create response (never in a
  URL, cookie or redirect), with `Cache-Control: no-store` and htmx history
  disabled. Reloading or revisiting the page cannot show it again. An optional
  Copy button (`/static/keys.js`, same-origin script) helps copy it; the field
  also selects on click, so the page needs no script.
- Revoking the key behind your own session asks for an extra confirmation
  ("Revoke and sign out"), then ends the session and returns to the login page.
- The audit log shows the effective retention (`CONSOLE_AUDIT_RETENTION_DAYS`,
  default 90 days, `0` keeps events forever) and the latest 100 events in the
  chosen window.
- Without a key store (plugin backends) the page answers `501` with an
  explanation; env-defined tokens still work and are never listed.

The `curl` examples in the rest of this page omit the header for brevity; add
`-H "Authorization: Bearer $CONSOLE_TOKEN"` when auth is enabled.

See [runtime hardening](security/runtime-hardening.md) for rotation, the
reverse-proxy and login-throttle caveats, and the `CONSOLE_AUTH` setting.

## Errors

Errors return a JSON body `{"error": "..."}` with one of these status codes:

| Status | When |
|---|---|
| `400 Bad Request` | malformed JSON body or invalid parameter |
| `401 Unauthorized` | missing or invalid token (`WWW-Authenticate: Bearer`) |
| `403 Forbidden` | valid token, insufficient scope (or a failed CSRF check) |
| `429 Too Many Requests` | login throttled (`Retry-After`), `/login` only |
| `404 Not Found` | the addressed key doesn't exist |
| `409 Conflict` | creating a key that already exists |
| `413 Content Too Large` | key-create body above 4 KiB |
| `500 Internal Server Error` | unexpected backend failure |
| `501 Not Implemented` | `/api/auth/*` on a backend with no key store |

```jsonc
{ "error": "flag \"unknown-key\" not found" }
```

## Health

### `GET /healthz`

Unauthenticated liveness probe: `200` with body `ok` when the process is
serving. It does not touch the store or run checks. Use it for Docker,
Kubernetes and load-balancer probes and uptime monitors.

```bash
curl localhost:8080/healthz
```

### `GET /api/health`

Requires the `read` scope. Returns the aggregate snapshot — the latest check per component rolled up into
one overall state (worst-wins; `unknown` never masks a real `down`).

```bash
curl -H "Authorization: Bearer $CONSOLE_TOKEN" localhost:8080/api/health
```

```jsonc
{
  "state": 3,                       // 0 unknown · 1 operational · 2 degraded · 3 down
  "components": [
    { "component": "api",    "state": 1, "message": "status 200",        "latency": 41200000, "checked_at": "2026-06-15T12:00:00Z" },
    { "component": "worker", "state": 3, "message": "request failed: ...", "checked_at": "2026-06-15T12:00:00Z" }
  ],
  "checked_at": "2026-06-15T12:00:01Z"
}
```

Each component entry also carries two computed fields for `push` components
(see [the push provider](status.md#the-push-provider)): `stale` (always present,
`false` unless the component went silent for longer than its `stale_after`) and
`last_state` (only when stale: the last state the component pushed). When
`stale` is true, `state` is the component's `stale_state` and `message` reads
`stale: no result for <elapsed>`. Neither field is stored.

## Flags

### `GET /api/flags`

```bash
curl localhost:8080/api/flags
```

Returns an array of flags.

### `POST /api/flags`

Create a flag. The body is a `core.Flag`. Returns `201` with the created flag,
or `409` if the key already exists.

```bash
curl -X POST localhost:8080/api/flags \
  -H 'Content-Type: application/json' \
  -d '{
        "key": "new-dashboard",
        "description": "New dashboard UI",
        "enabled": true,
        "scope": "beta",
        "rollout": 50
      }'
```

### `GET /api/flags/{key}`

```bash
curl localhost:8080/api/flags/new-dashboard
```

```jsonc
{
  "key": "new-dashboard",
  "description": "New dashboard UI",
  "enabled": true,
  "scope": "beta",
  "rollout": 50,
  "created_at": "2026-06-15T11:00:00Z",
  "updated_at": "2026-06-15T11:00:00Z"
}
```

### `PUT /api/flags/{key}`

Replace a flag. Body is a `core.Flag`. `404` if the key doesn't exist.

```bash
curl -X PUT localhost:8080/api/flags/new-dashboard \
  -H 'Content-Type: application/json' \
  -d '{"key":"new-dashboard","enabled":true,"scope":"beta","rollout":100}'
```

### `DELETE /api/flags/{key}`

```bash
curl -X DELETE localhost:8080/api/flags/new-dashboard
```

### `POST /api/flags/{key}/evaluate`

Evaluate a flag for a subject. The body is a `core.Subject`; the response is a
`core.Evaluation`.

Request (`core.Subject`):

```jsonc
{ "key": "user-123", "attributes": { "audience": "beta" } }
```

Response (`core.Evaluation`):

```jsonc
{
  "flag_key": "new-dashboard",
  "enabled": true,
  "variant": "on",                 // "on"/"off" for boolean; variant key otherwise
  "value": "",                     // present for multivariate variants
  "reason": "rollout_included"     // flag_disabled | out_of_scope | rollout_excluded | rollout_included | variant
}
```

```bash
curl -X POST localhost:8080/api/flags/new-dashboard/evaluate \
  -H 'Content-Type: application/json' \
  -d '{"key":"user-123","attributes":{"audience":"beta"}}'
# → {"flag_key":"new-dashboard","enabled":true,"variant":"on","reason":"rollout_included"}
```

See [flags](flags.md) for the evaluation pipeline and reason codes.

## Components

### `GET /api/components`

```bash
curl localhost:8080/api/components
```

### `POST /api/components`

Create a component. Body is a `core.Component`. `201` on success, `409` on a
duplicate key.

```bash
curl -X POST localhost:8080/api/components \
  -H 'Content-Type: application/json' \
  -d '{
        "key": "api",
        "name": "Public API",
        "provider": "http",
        "group": "public",
        "labels": { "team.owner": "platform", "tier": "1" },
        "config": { "url": "https://example.com/health", "expect_status": "200", "timeout": "2s" }
      }'
```

`group` (a free-form string) and `labels` (a map of string key/value tags) are
optional and omitted from responses when empty. Labels are not secret and are
never redacted; use dotted key prefixes such as `team.owner` to namespace them.
Existing databases gain the columns automatically on startup.

### `GET /api/components/{key}` · `PUT /api/components/{key}` · `DELETE /api/components/{key}`

Get, replace, or delete a component by key (`404` if absent). `PUT` replaces
the whole component, so include `group` and `labels` or they are cleared.

Component `config` secrets are write-only. A config key is secret if its
lowercase name contains `token`, `secret`, `key`, `password`, `credential`,
`auth`, `webhook`, `dsn`, `passwd`, `pass`, `pwd`, `bearer`, `cookie`,
`signature`, `jwt`, `private` or `connection_string`; every read (API, dashboard, MCP, logs) renders such values
as the literal `"[set]"`. In other values, only credentials inside a URL are hidden (see below). On `PUT`, a secret
key whose value is `"[set]"`, or that is omitted, keeps its stored value, so a
GET-then-PUT round trip does not destroy a secret; any other value replaces it, and an empty string `""` clears the secret.

Credentials inside a URL are hidden too: the part before `@`, and the value of
any query parameter with a secret name by the same rule. For example,
`https://user:pass@example.com/?token=abc` reads back as
`https://[set]@example.com/?token=[set]`. On `PUT`:

- Sending that value back unchanged keeps the stored URL.
- Changing any other part of the URL means sending the credentials again. A new
  URL that still contains `[set]` returns `400`. Console does not copy the stored
  credentials into an edited URL, because the edit could point them at another
  host.

A secret in the URL path, or in a parameter whose name does not look secret, is
not recognized and stays visible.

Status checks still use the real stored values.

### `POST /api/components/{key}/check`

Run a check now and return the resulting `core.Check`.

```bash
curl -X POST localhost:8080/api/components/api/check
```

```jsonc
{
  "component": "api",
  "state": 1,
  "message": "status 200",
  "latency": 41200000,
  "checked_at": "2026-06-15T12:00:00Z",
  // optional; present only when the provider reported structured values
  "values": { "p95_ms": 41.2 },
  "unit": "ms"
}
```

`values` and `unit` are omitted when empty. See [status](status.md) for provider config and the state mapping.

### `POST /api/components/{key}/result`

Record a result that an external job pushes, instead of Console probing the
component. The component must already exist (create it first); an unknown key
returns `404`. The push goes through the same path as a check: the previous
state is read, the result is stored, and a transition to `down` or `degraded`,
or a recovery, fires the same notification event.

```bash
curl -X POST localhost:8080/api/components/job.nightly/result \
  -H "Authorization: Bearer $CONSOLE_TOKEN" \
  -d '{"state":3,"message":"nightly export failed"}'
```

| Field | Type | Notes |
|---|---|---|
| `state` | integer, required | `0` unknown, `1` operational, `2` degraded, `3` down |
| `message` | string, optional | At most 1024 bytes |
| `values` | object, optional | Named numbers, for example `{"queue_depth": 12}`. See below |
| `unit` | string, optional | One unit for every entry in `values`. Requires `values` |

Structured values: at most 16 entries; each name matches
`^[a-z][a-z0-9_]{0,63}$` (lowercase letters, digits and underscore, starting
with a letter; no dots); each value is a finite number; `unit` is at most 16
characters with no control characters. A `unit` without `values`, or any other
violation, returns `400` and nothing is recorded. Scheduled checks and status
plugins follow the same rules, except that a violation drops `values` and
`unit` and records the check anyway. The latest `values` and `unit` appear in
`GET /api/health`, the check responses and the MCP check tools. A store plugin
built before this field existed drops them; rebuild store plugins to keep them.

The body is decoded strictly: an unknown field, trailing data after the JSON
object, a missing or out-of-range `state`, or an oversize `message` returns
`400`; a body over 8 KiB returns `413`. The check time is always the server's
clock. A `checked_at` in the body is tolerated but ignored, so a client cannot
backdate or future-date a result. The response is the stored `core.Check`. If
the result cannot be stored, the response is `500`; push it again.

A component whose provider is `push` is never probed: a scheduled run skips
it, and a manual check (the API, `console status check`, or "Check now")
records nothing and returns the latest pushed result, evaluated for
staleness. For any other provider, a scheduled or manual check records a new
result, and that result replaces a pushed one as the latest state. This
includes a component whose provider is unknown, which records `unknown`.

### `GET /api/components/{key}/checks`

A component's stored checks, newest first (by `checked_at`, then insertion
order). Needs a `read` token (`ingest` and `eval` keys get `403`).

```bash
curl "localhost:8080/api/components/job.nightly/checks?since=2026-12-30T00:00:00Z&limit=50" \
  -H "Authorization: Bearer $CONSOLE_TOKEN"
# → {"checks":[{"component":"job.nightly","state":1,"checked_at":"2026-12-31T00:00:05Z",
#               "observed_at":"2026-12-31T00:00:00Z","stale":false}, ...]}
```

| Query | Notes |
|---|---|
| `since` | RFC 3339 time, compared inclusively with `checked_at`. Default: no lower bound |
| `limit` | Whole number from 1 to 1000. Default 100 |

`observed_at` is present only for checks pushed through `POST /api/ingest` with
one. `stale` is computed on the latest state only and is always `false` here.
A bad `since` or `limit` is `400`, an unknown component `404`, and a backend
without check history (a store plugin) `501`. History is pruned: see
[check history and retention](status.md#check-history-and-retention).

### `POST /api/ingest`

Push a batch of records in one request. Each record has a required `kind`:
`result` carries the same data as `POST /api/components/{key}/result` plus the
component `key`, and `session` reports one coding-agent session (see
[`session` records](#session-records)).

```bash
curl -X POST localhost:8080/api/ingest \
  -H "Authorization: Bearer $CONSOLE_INGEST_TOKEN" \
  -d '{"records":[
    {"kind":"result","key":"job.nightly","state":1,"message":"ok",
     "seq":1767225600001,"observed_at":"2026-12-31T00:00:00Z"},
    {"kind":"result","key":"queue.example","state":2,
     "values":{"queue_depth":42},"unit":"jobs"}
  ]}'
```

| `result` field | Type | Notes |
|---|---|---|
| `kind` | string, required | `result` |
| `key` | string, required | An existing component key, at most 253 bytes, no control characters |
| `state` | integer, required | `0` unknown, `1` operational, `2` degraded, `3` down |
| `message` | string, optional | At most 1024 bytes |
| `values`, `unit` | optional | Same rules as the result route (see above) |
| `seq` | integer, optional | A non-negative integer, ideally increasing per collector (unix milliseconds works) |
| `observed_at` | RFC 3339 time, optional | When the collector saw it. Must be within 24 hours before and 5 minutes after the server clock |

Every record goes through the same engine path as the result route, so state,
message, `values` and `unit` validation, the transition notifications and push
staleness behave identically. The stored check time is always the server's
clock; `checked_at` is not a field here, so sending it is a `400`. `observed_at`
is validated, echoed in the response and stored (UTC) beside `checked_at`. It
never affects ordering, retention or staleness, which use `checked_at` only.
Only this route can set it: the result route returns `400` for it.

The whole batch is checked before any record is applied (shape, limits,
authorization against the key's [allow-list](#ingest-allow-lists), and that every component exists). If any record fails that
check, nothing is applied. Records then apply in order.

- **Duplicates.** Console remembers the highest `seq` it applied per component,
  in memory. A record whose `seq` is not higher is skipped: no check is stored
  and no notification fires. Records without a `seq` always apply. A restart
  clears the memory, so this is best effort; use a monotonic `seq`. A `seq`
  far ahead of the collector's real sequence (for example the largest
  integer) makes every later record for that component come back
  `duplicate` with `200` until Console restarts or the component is deleted,
  so only send `seq` values your collector actually generates.
- **Limits.** At most `CONSOLE_INGEST_MAX_BATCH` records (default 100, clamped
  to 1..1000); the body is capped at 4 KiB plus 2 KiB per allowed record.
- **Strict decoding.** An unknown field (in the envelope or a record), an
  unknown or missing `kind`, trailing data, a missing or out-of-range `state`,
  an empty or oversize `key`, an oversize `message` or bad `values` returns
  `400` with the failing record's index. For a `session` record every field not
  in the table below is refused the same way. Error text never repeats the values
  you sent.

Response `200`, one entry per record in request order:

```json
{"results":[
  {"index":0,"key":"job.nightly","outcome":"applied","checked_at":"2026-12-31T00:00:05Z","observed_at":"2026-12-31T00:00:00Z"},
  {"index":1,"key":"queue.example","outcome":"duplicate"}
]}
```

`outcome` is `applied` or `duplicate`. A collector can resend a whole batch
after a failure: records with a `seq` that already applied come back as
`duplicate`.

| Status | Meaning |
|---|---|
| `200` | Batch applied; see `results` |
| `400` | Invalid envelope, record, limit or `observed_at`; nothing applied |
| `401` | Missing or unknown credential |
| `403` | The key's scope cannot call this route, or a record's key is not in the credential's allow-list (the body names `records[i]`); nothing applied |
| `404` | A named component does not exist; the key is named and nothing applied |
| `413` | Body over the size cap |
| `500` | The store failed part-way. The body lists `applied`, `failed` and `not_attempted` records; resend the batch (records with a `seq` that applied are skipped) |
| `501` | The batch has a `session` record and the store has no session support (a store plugin, including `console-plugin-postgres`, today); nothing applied |

### `session` records

A `session` record reports one coding-agent session. It is flat, strictly
decoded and carries no prompt, transcript, path or email.

```bash
curl -X POST localhost:8080/api/ingest \
  -H "Authorization: Bearer $CONSOLE_INGEST_TOKEN" \
  -d '{"records":[
    {"kind":"session","seq":1767225600001,"observed_at":"2026-12-31T00:00:00Z",
     "machine":"machine-a","session_id":"00000000-0000-4000-8000-000000000001",
     "session_kind":"interactive","state":"needs_you","waiting_for":"permission",
     "permission_mode":"default","model":"model-x","version":"1.2.3",
     "name":"example","repo":"example-repo","worktree":"wt-1",
     "started_at":"2026-12-31T00:00:00Z","last_event_at":"2026-12-31T00:00:05Z"}
  ]}'
```

| `session` field | Required | Rule |
|---|---|---|
| `kind` | yes | `session` (the collector's own session kind is sent as `session_kind`) |
| `machine` | yes | `^[a-z0-9][a-z0-9_-]{0,62}$`, so no dot |
| `session_id` | yes | `^[A-Za-z0-9._:-]{1,128}$` |
| `state` | yes | `working`, `your_turn`, `needs_you`, `failed`, `stopped` or `gone` |
| `last_event_at` | yes | RFC 3339, from 2000-01-01 to 5 minutes ahead of the server clock |
| `seq` | no | Non-negative integer; highest applied per `(machine, session_id)`, in memory, as for `result` |
| `observed_at` | no | Same window as `result`; validated and echoed, not stored |
| `session_kind` | no | `^[a-z0-9_-]{1,32}$` |
| `waiting_for` | no | `permission`, `input` or `other`, and only with `state` `needs_you` |
| `permission_mode`, `model`, `version` | no | `^[A-Za-z0-9._:-]{1,64}$` |
| `name` | no | At most 80 characters, valid UTF-8, no control characters. Absent clears a stored name |
| `repo`, `worktree` | no | One name, at most 100 bytes, no `/`, `\` or control characters |
| `started_at` | no | RFC 3339, same bounds as `last_event_at`; the earliest value seen is kept |
| `cost_usd_est` | no | Finite number, 0 to 1e9 |
| `tokens_in`, `tokens_out`, `tokens_cache_read`, `tokens_cache_creation`, `api_errors`, `retries_exhausted`, `tool_failures`, `permission_prompts`, `subagents_running`, `subagents_done`, `workflow_runs`, `compactions` | no | Integers 0 to 1e12. Absent keeps the stored value (0 on first insert) |
| `cost_source` | no | `^[a-z0-9_-]{1,32}$`. Absent keeps the stored value |

A session is not a component: it needs no component to exist (no `404`), and
the response `key` is `claude.<machine>.sessions`. That virtual key is also
what the credential's [allow-list](#ingest-allow-lists) is matched against, so a
key allowed `claude.machine-a.*` can write `machine-a` sessions and nothing for
another machine (the key is computed from the record's `machine`, never
supplied). A write or admin key with no list, like `result` today, can write any
machine's sessions.

Outcomes are the same strings. `duplicate` covers a repeated or lower `seq` and
also a record the store ignored because its `last_event_at` is older than the
stored one (or equal, for a session already `gone`); both are `200` so a
collector acknowledges them. A stale record is dropped whole, so it never
changes `started_at` or any other field. `applied` carries `checked_at`, the
server time of the write. Console restarts clear the `seq` marks; the store's
`last_event_at` guard still rejects older records. The mark table holds at most
65,536 sessions and drops the least recently used one when full (and any idle
over 48 hours); a session whose mark was evicted can have one replayed old
`seq` applied once, and the store's conditional upsert on `last_event_at` makes
that a no-op for stale data. A `seq` far ahead of the
real sequence makes later records of that one session come back `duplicate`
until Console restarts.

A `result` record keyed `claude.<machine>.attention` is rejected with `400`
(`key is reserved for a derived component`) and the whole batch stores nothing:
only Console writes that component, after the batch is stored (see
[status](status.md#attention-rollup-per-machine)).

Neither the response, the logs nor the metrics carry a `name`, `repo`,
`worktree`, `session_id` or any other field value: an error names a field and
the record's index only, and a store failure is logged with the record index and
no error text. `console_ingest_records_total{outcome}` counts session records
like any other, and `console_ingest_session_noop_total{reason="seq"|"stale"}`
counts the no-ops.

Record size. A maximum-size session record is about 1.5 KiB when the encoder
leaves `<`, `>` and `&` alone, but an encoder that HTML-escapes them (Go's
default `json.Marshal` writes each as a six-byte `\u003c`-style sequence) can
produce 2,877 bytes for one record with those characters filling `name`,
`repo` and `worktree`. The body cap is aggregate (4 KiB plus 2 KiB per allowed
record), so a single record is never rejected for size, but a batch of 100 such
records is about 287,813 bytes and gets `413`. Clients should size batches by
the encoded bytes they will send, not by record count.

### Ingest allow-lists

A managed key carries a list of patterns naming the component keys it may push
through `POST /api/ingest`. Set it when you create the key (`ingest_allow` on
`POST /api/auth/keys`, `-allow` on the CLI) or later (`PATCH /api/auth/keys/{id}`,
`console auth key allow`). The key's token is unchanged by an edit, and an edit
takes effect on the key's next request.

| Key scope | List | Result on `POST /api/ingest` |
|---|---|---|
| `ingest` | empty | every record is refused (`403`) |
| `ingest` | non-empty | records whose key matches a pattern; others `403` |
| `write`, `admin` | empty | unrestricted (unchanged from before) |
| `write`, `admin` | non-empty | records whose key matches; others `403` |
| `eval`, `read` | must be empty | cannot call the route (`403`) |
| env-defined token | none | unrestricted |

Every record is checked before anything is stored, and before the component
lookup: one record outside the list fails the whole batch with `403` and
`records[i]: key "..." is not permitted for this credential`, and nothing is
stored. A restricted key therefore cannot learn which components exist outside
its list (`403` comes before `404`), and the response never says whether a list
exists. Components inside the list must still exist (`404` otherwise). Refused
batches are logged (`ingest ... status=403 reason=not_allowed`, with the first
offending key and no message text) and counted in
`console_ingest_records_total{outcome="rejected"}`; they are not audited one by
one.

**Pattern grammar.** A pattern is 1 to 253 bytes of valid UTF-8, split on `.`
into segments. Each segment is a literal or exactly `*`.

- The first segment must be a literal: a bare `*`, `*.a` and `*.*` are
  rejected. Empty segments (`a..b`, `a.`, `.a`) and mixed segments (`a*`,
  `a.b*`, `**`) are rejected.
- A pattern with no `*` matches only a byte-identical key. Matching is
  case-sensitive and nothing is normalized.
- A `*` before the last segment matches exactly one non-empty segment:
  `claude.*.heartbeat` matches `claude.machine-a.heartbeat` and not
  `claude.machine-a.x.heartbeat`.
- A trailing `*` matches one or more further segments: `claude.machine-a.*`
  matches `claude.machine-a.sessions` and `claude.machine-a.x.y`, and does not
  match `claude.machine-a`, `claude.machine-ab.sessions` or `claude.machine-a.`.
- Control characters, whitespace and `? [ ] { } \ ,` are rejected anywhere
  (reserved so the grammar can grow).
- At most 32 patterns per key. Duplicates collapse, and the stored list is
  sorted. One bad pattern rejects the whole request with `400` and a message
  such as `ingest_allow[2]: "e*": a wildcard must be a whole segment` (the
  pattern is echoed, clipped to 128 bytes).

A good per-machine collector key is `console auth key create
collector-machine-a -scope ingest -allow 'claude.machine-a.*'`.

**Upgrading.** Existing `ingest` keys have no list, so they are denied every
record until you set one (`console auth key allow <id|name> <pattern>`, or
`PATCH /api/auth/keys/{id}`). `write` and `admin` keys keep their reach.

## Sessions

### `GET /api/sessions`

Agent sessions reported through [session records](#session-records), as one
envelope. Needs a `read` token (`write` and `admin` also work; `ingest` and
`eval` keys get `403`, and no token `401`).

```bash
curl "localhost:8080/api/sessions?machine=machine-a&state=needs_you&order=oldest&limit=20" \
  -H "Authorization: Bearer $CONSOLE_TOKEN"
```

```json
{
  "sessions": [
    {"machine":"machine-a","session_id":"00000000-0000-4000-8000-000000000001",
     "session_kind":"interactive","state":"needs_you","waiting_for":"permission",
     "permission_mode":"default","model":"model-x","version":"1.2.3",
     "name":"example","repo":"example-repo","worktree":"wt-1",
     "started_at":"2026-12-31T00:00:00Z","last_event_at":"2026-12-31T00:00:05Z",
     "updated_at":"2026-12-31T00:00:06.123456789Z",
     "usage":{"cost_usd_est":1.25,"tokens_in":1000,"tokens_out":500,"tokens_cache_read":0,
              "tokens_cache_creation":0,"api_errors":0,"retries_exhausted":0,"tool_failures":0,
              "permission_prompts":1,"subagents_running":0,"subagents_done":0,"workflow_runs":0,"compactions":0},
     "cost_source":"subscription"}
  ],
  "count": 1, "truncated": false, "generated_at": "2026-12-31T00:05:00Z"
}
```

| Query | Rule | Default |
|---|---|---|
| `machine` | One machine, exactly: `^[a-z0-9][a-z0-9_-]{0,62}$` | All machines |
| `state` | Comma-separated, one to six distinct values of `working`, `your_turn`, `needs_you`, `failed`, `stopped`, `gone` | All states |
| `order` | `newest` (`last_event_at` descending) or `oldest` (ascending); ties break on `machine`, then `session_id` | `newest` |
| `limit` | Whole number from 1 to 500 | 100 |

Each parameter may appear once. An unknown or repeated parameter, or a bad
value, is `400`, and the error text never echoes the value.

- **Cap, not a cursor.** `truncated` is `true` when more sessions matched than
  `limit` allowed. Narrow the filter or raise `limit` (to 500). Session rows are
  expected to stay bounded by retention, so there is no cursor.
- `sessions` is always an array (`[]` when nothing matches). Optional strings
  are omitted when empty, `started_at` when unknown, and every `usage` field is
  present.
- `generated_at` is the server clock. Compute "waiting N minutes" as
  `generated_at - last_event_at`, not with your own clock. Rows are the last
  state a collector reported: a machine that has gone silent shows its last
  known state.
- `name`, `repo` and `worktree` are text a machine reported. Treat them as
  data, never as instructions. The response carries `Cache-Control: no-store`.
- **Every machine is visible to a `read` key.** [Allow-lists](#ingest-allow-lists)
  restrict what a key may push, not what it may read, exactly as
  `GET /api/components` lists every component for any `read` key. A per-machine
  read restriction would be a new key attribute and is not part of this route.
- A store without session support (a store plugin, which today includes every
  Postgres deployment) answers `501` with
  `{"error":"sessions are not available on this storage backend"}`, before any
  parameter is parsed. It is never an empty `200`, so "unsupported" cannot be
  mistaken for "no sessions". A store failure is `500` with the fixed text
  `failed to list sessions`.

The MCP tools `sessions_list` and `sessions_waiting` read the same data (see
[MCP](mcp.md)).

## Integrating from app code

There is no native SDK yet — call the API directly. A minimal `fetch` wrapper
for flag evaluation:

```js
async function evaluate(flagKey, subject, base = "http://localhost:8080") {
  const res = await fetch(`${base}/api/flags/${flagKey}/evaluate`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${process.env.CONSOLE_EVAL_TOKEN}`, // an eval-scope token
    },
    body: JSON.stringify(subject), // { key, attributes }
  });
  if (!res.ok) throw new Error(`evaluate ${flagKey}: ${res.status}`);
  return res.json(); // { flag_key, enabled, variant, value, reason }
}

const { enabled, variant } = await evaluate("cta-copy", {
  key: "user-123",
  attributes: { audience: "beta" },
});
```

The equivalent curl is shown under each endpoint above. A native client SDK is
on the roadmap.
