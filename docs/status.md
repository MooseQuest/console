# Status monitoring

Console's status engine watches the parts of your application and rolls their
health up into a single snapshot suitable for a status page or the dashboard
overview.

- [Components](#components)
- [Dashboard grouping](#dashboard-grouping)
- [Trend sparklines](#trend-sparklines)
- [Providers](#providers)
- [The http provider](#the-http-provider)
- [The cloudflare-workers provider](#the-cloudflare-workers-provider)
- [Checks and health states](#checks-and-health-states)
- [Snapshot aggregation](#snapshot-aggregation)
- [CLI](#cli)
- [HTTP API](#http-api)

## Components

A **component** is a monitored part of your app — an API, a worker, a database.
Each component names the **provider** that checks it and carries a free-form
config map the provider interprets.

```jsonc
{
  "key": "api",                 // unique identifier
  "name": "Public API",         // display name
  "description": "",
  "provider": "http",           // which status.Provider checks it
  "config": { "url": "https://example.com/health" }
}
```

### Dashboard grouping

The dashboard's Status page shows components in one section per `group`. The
order is fixed so the page does not shuffle between requests:

- A group name is the component's `group` with surrounding whitespace trimmed.
  An empty or whitespace-only group means ungrouped.
- Named groups sort case-insensitively A to Z (`api` before `Platform`); names
  that differ only by case keep raw byte order and stay separate sections.
- An **Ungrouped** section is always last. If no component has a group, the
  page shows a single table without a section header.
- Rows inside a section sort by component key, never by state, so rows do not
  move when health changes.
- Each section header shows the worst state in the section, using the same
  rule as [snapshot aggregation](#snapshot-aggregation) (a stale push component
  counts as its stale state), plus per-state counts when states are mixed.

### Auto-refresh

The Status page refreshes itself. Every `CONSOLE_STATUS_REFRESH` (default `30s`)
it asks `GET /status/fragment` for the whole component list and swaps it in
place; it also refreshes the moment the tab or window regains focus. `0` or
`off` turns it off. Otherwise the value is a Go duration from `5s` to `1h`, and
anything else stops startup with an error that names the variable.

- **One cached render for everyone.** Console renders the fragment at most once
  every 5 seconds and shares it between all viewers, so any number of open tabs
  cost at most one store read per 5 seconds. The fragment needs the same `read`
  scope as the page. Results, ingest, Check now and component create, update and
  delete made through this process drop the cached render at once; a change made
  from outside the process (another replica, a store plugin) shows up within
  5 seconds. `GET /status` itself never uses the cache, so a manual reload is
  always current.
- **An "Updated hh:mm:ss UTC" note** at the top of the list is the time the
  fragment was built. It moves on every poll that lands, so a frozen time means
  the page is not refreshing. A poll with nothing new still answers `200` (a
  repeated request inside the cache window can answer `304`; browsers hand the
  cached body to the page as a `200`, so the swap still happens).
- **Failures.** When Console itself answers a poll with an error, a banner
  above the list says so (`Dashboard refresh failed (HTTP 503).`), the last data
  stays on screen, and the next good poll clears the banner. When no answer
  reaches the page at all (a reverse proxy's own error page, the network is
  down, the server hangs), an `Updates have stopped` notice appears after about
  2.5 refresh intervals without a successful poll and disappears when polling
  resumes. Both are announced to screen readers.
- **Focus and scroll.** The list is replaced in place; the scroll position and
  the sideways scroll on a narrow screen are kept. Keyboard focus on a Check now
  button is kept too (checked in Chromium and WebKit; Firefox was not tested).
  Chromium keeps the focused button through the swap, so nothing happens and a
  screen reader says nothing. WebKit cannot move the button without dropping
  focus, so a small script (`/static/status-live.js`, same origin, no inline
  script) puts focus back on the same button after each swap, but only if focus
  was lost and nothing else has it. Because that is a real focus event, a screen
  reader on WebKit may announce the button again on every refresh; a longer
  `CONSOLE_STATUS_REFRESH` makes that rarer. Without the script (blocked or
  failed to load) WebKit drops focus on each refresh. Selected text inside the
  list is not kept; set `CONSOLE_STATUS_REFRESH=off` if you need that.
- **Check now and the poll share one slot.** While a Check now is running no
  poll starts, and a further press on any Check now button is ignored until the
  first finishes (repeated Enter sends one check). A press that lands while a
  poll is in flight is not lost: it waits for the poll and then runs, so the
  check starts right after the poll finishes. Pressing two different buttons
  during the same poll runs only the last one.
- **Hidden tabs are not paused.** htmx cannot pause a poll declaratively, and
  Console does not use script evaluation. Browsers already slow timers in
  background tabs, every poll is served from the 5 second cache, and the
  window-focus refresh means coming back never shows old data.
- **JavaScript off.** The page is server-rendered and readable without script.
  It does not refresh itself (a notice above the list says so and links
  `Reload`), and Check now needs JavaScript. There is deliberately no
  `<meta http-equiv="refresh">`: it would reset scroll and focus on every tick
  and cannot be turned off.

### Trend sparklines

When a component's checks carry numeric `values` (see
[checks and health states](#checks-and-health-states)), the Status page adds a
**Trend** column with a small inline chart of the recent checks and the latest
value beside it. It is plain server-rendered SVG: no script, no charting
library, nothing the strict Content Security Policy has to allow, and the same
markup appears in the auto-refresh fragment and after Check now.

- **What is plotted.** One series per component: the value name present on the
  most of the recent checks (ties go to the first name alphabetically), in the
  unit of the newest check that has it. Other names are listed in the text
  summary. The x axis is time, so a collector that went quiet shows as a gap
  (the line breaks where a check has no value or the gap is over 3 times the
  median interval). The y axis fits the range; a flat or nearly flat line is
  drawn in the middle so noise does not look like drama (the real range is in
  the summary).
- **Problems are marked by shape, not color alone.** A run of checks in the same
  non-operational state is one marker: a bar on the baseline for `down`, as
  wide as the outage; a triangle on the line for `degraded`; a hollow circle on
  the baseline for `unknown`. At most 12 markers are drawn (down first, then the
  newest); the summary counts them all.
- **Window.** `CONSOLE_STATUS_SPARKLINE_POINTS` (default `60`) is how many
  recent checks are read per component. `0` or `off` turns sparklines off;
  otherwise `10` to `240`, anything else stops startup with an error that names
  the variable. The time the chart covers is whatever those checks span (60
  checks at 30 seconds is about 30 minutes) and the summary says so.
- **Nothing to draw, nothing shown.** A component needs at least two checks that
  carry the series. Rows without a chart keep an empty cell, with no dash, no
  placeholder and no error. If no row on the page has a chart the column is not
  rendered and the page is exactly what it is without this feature. A component
  with no `values` is only looked up when it is down, degraded, unknown or
  stale, so an outage that reports no values still shows the line that led up
  to it.
- **Accessibility.** Each chart is an `img` named by the series and window
  (`p95_ms, last 60 checks`) and described by a summary (`Last 60 checks over 29
  minutes. Range 35.8 ms to 44.7 ms, latest value 41 ms. Down 2 periods, longest
  12 minutes.`). The visible latest value is hidden from screen readers so the
  cell is read once. The summary has no relative or wall-clock time, so a
  refresh that changes nothing announces nothing. Charts add no tab stops.
- **Cost.** History is read through the store's `ListChecks` (one query of at
  most N rows per component, never the HTTP route) and kept in memory per
  component: a component is read again only when its latest check changes. The
  whole read phase has a 1 second budget; when a read fails or the budget runs
  out, the affected rows render without a chart, the page still answers `200`
  with no banner, a warning is logged, and the next build retries. A chart adds
  about 1 KB to the page and to every fragment poll (500 charts is about
  0.5 MB per fragment, which Console does not compress), so a long window or a
  large fleet is better served by a longer `CONSOLE_STATUS_REFRESH`.
- **Needs the built-in SQLite store.** Check history is not available through a
  store plugin yet, including `console-plugin-postgres`
  ([#171](https://github.com/MooseQuest/console/issues/171)). There the page has
  no Trend column, no history query and no error, and looks exactly as it does
  with sparklines off. Sparklines appear when that store gains history.

## Providers

A provider performs a single health check and returns its state. Providers are
registered by name (built-in providers in-process, plugin providers loaded from
their `console-plugin-*` binaries at startup); a component selects one via its
`provider` field. Console ships with the built-in **`http`** provider and a
**`cloudflare-workers`** provider. Additional providers (TCP, a custom probe, a
downstream dependency check) are added by implementing the `status.Provider`
interface and serving them as out-of-process plugins — see
[plugin architecture](plugins-architecture.md).

If a component names a provider that isn't registered, its check is recorded as
`unknown` with a message — it is still recorded so the snapshot reflects reality.

> Additional providers ship as out-of-process plugins. Alongside
> `cloudflare-workers` (below), `console-plugin-heroku` adds a `heroku` provider
> (dyno state) and `console-plugin-sentry` adds a `sentry` provider (unresolved
> issue count). List them in `CONSOLE_STATUS_PLUGINS`; see
> [plugin architecture](plugins-architecture.md) for the full catalog.

## The http provider

The `http` provider issues an HTTP request and maps the response to a health
state. It reads these keys from the component's `config`:

| Key | Required | Default | Meaning |
|---|---|---|---|
| `url` | yes | — | endpoint to probe |
| `method` | no | `GET` | request method |
| `expect_status` | no | — | exact status code that means *operational* |
| `timeout` | no | `5s` | per-probe timeout (Go duration string, e.g. `2s`) |

State mapping:

| Outcome | State |
|---|---|
| 2xx, or the exact `expect_status` when set | **operational** |
| any other HTTP response received | **degraded** |
| connection error or timeout | **down** |
| missing `url` | **unknown** |

> When `expect_status` is set, *only* that exact code is operational — a 2xx
> that doesn't match it is reported as degraded (`status 204, expected 200`).

Example component using a custom method, expected code, and timeout:

```jsonc
{
  "key": "checkout",
  "name": "Checkout service",
  "provider": "http",
  "config": {
    "url": "https://example.com/healthz",
    "method": "GET",
    "expect_status": "200",
    "timeout": "2s"
  }
}
```

## The cloudflare-workers provider

> Ships as the out-of-process **`console-plugin-cloudflare`** plugin — set
> `CONSOLE_STATUS_PLUGINS` to its path (see
> [plugin architecture](plugins-architecture.md)). The config keys below are set
> on the component as usual.

The `cloudflare-workers` provider reports a Cloudflare Worker's health from its
recent invocation analytics. It queries the Cloudflare GraphQL Analytics API
(`workersInvocationsAdaptive`) for the request and error counts over a trailing
window and maps the error rate to a state.

Config keys:

| Key | Required | Default | Meaning |
|---|---|---|---|
| `account_id` | yes | — | Cloudflare account tag |
| `worker` | yes | — | Worker script name (alias: `script`) |
| `api_token` | no | `CLOUDFLARE_API_TOKEN` | per-component token override |
| `window` | no | `15m` | trailing window (Go duration) |
| `degraded_pct` | no | `1` | error-rate % at/above which state is degraded |
| `down_pct` | no | `5` | error-rate % at/above which state is down |
| `timeout` | no | `10s` | API call timeout |

State mapping (error rate = errors / requests over the window):

| Condition | State |
|---|---|
| rate `< degraded_pct` | **operational** |
| `degraded_pct ≤` rate `< down_pct` | **degraded** |
| rate `≥ down_pct` | **down** |
| Cloudflare API/network failure or GraphQL error | **down** |
| missing `account_id` / `worker` / token | **unknown** |
| zero invocations in the window (idle) | **unknown** |

```json
{
  "key": "my-api",
  "name": "My Worker",
  "provider": "cloudflare-workers",
  "config": { "account_id": "22b5…", "worker": "my-api", "window": "30m" }
}
```

## The push provider

A component with `provider: push` is never probed. A job reports its own state
with `POST /api/components/{key}/result`, and Console marks the component stale
when the reports stop.

| Config key | Required | Meaning |
|---|---|---|
| `stale_after` | yes | Go duration (`15m`, `26h`). Must be greater than zero. |
| `stale_state` | no | State shown while stale: `degraded` or `down` (default `down`, case-sensitive). |

```bash
curl -X POST localhost:8080/api/components \
  -d '{"key":"example.service","name":"Example service","provider":"push","config":{"stale_after":"1h","stale_state":"degraded"}}'
```

Creating or updating a push component without a valid `stale_after` returns `400`.

When more than `stale_after` has passed since the last pushed result (or since
the component was created, if it never pushed), the component is stale. The
server clock decides; the comparison is strictly greater than. A stale component
reports `state` equal to `stale_state`, `stale: true`, and `last_state`, the last
state it pushed. Its message becomes `stale: no result for <elapsed>`. A
component that has not yet pushed and is still inside its window is `unknown`
with `stale: false`. A new push clears the stale state.

`console status check` and the "Check now" API return the evaluated state for a
push component and record nothing, so they cannot overwrite a pushed result. The
dashboard hides "Check now" for push components and shows `stale (down)` or
`stale (degraded)` as text next to a hollow dot.

A stale push component also shows a neutral badge under its Last checked time,
`stale · 4m ago` (or `stale · 6m since added` when nothing was ever pushed; the
age then counts from the component's creation). The age is how long since the
last result, computed on the server from the same clock that decided staleness,
so the page and every auto-refresh update show it with no client script. It is
floored, never rounded up, and shows at most two units and no seconds: `<1m`,
`4m`, `1h 5m`, `3h`, `2d 3h`, `120d`. Screen readers skip the visible text (the
State column already says `stale`) and hear `last result 4 minutes ago`; hovering
shows the absolute last-result time. The age only changes at minute boundaries,
so a refreshed fragment for unchanged data renders the same badge. With
auto-refresh off the age is frozen at page load (see the `Updated` time above
the table). Non-stale components show no badge. It needs only the latest check,
so it works the same on the SQLite and Postgres stores.

### Stale notifications

`console serve` runs a sweeper that notifies when a push component goes stale
and when it comes back. It checks every `CONSOLE_STALE_SWEEP_INTERVAL` (default
`30s`; `0` turns it off; otherwise `1s` to `24h`).

- A component that goes from fresh to stale sends one event, `component_down`
  or `component_degraded` to match `stale_state`. The title is `<name> is stale
  (<state>)` and the message starts with `stale:`; the event's time is when
  staleness began (last result plus `stale_after`). Notifiers treat it like any
  other down or degraded event, so PagerDuty pages and ntfy sets its priority as
  usual. Match the `stale:` prefix to tell it from a pushed failure. A
  component whose last pushed state was already that state still sends it:
  silence is new information.
- When a stale component reports again (or you raise `stale_after` so it is no
  longer stale), the sweeper sends one `component_recovered` event if the new
  state is operational. It stays quiet when the push itself already announced
  the change (for example down, then a push of operational), and when the new
  state is degraded or down.
- Pull components are never read or changed by the sweeper.
- The first sweep after startup only records the current state, and nothing is
  sent for one interval after startup. A component that goes stale inside that
  window is announced on the first sweep after it.
- The sweeper keeps its state in memory and writes nothing to the database.

Restart gap: a component that went stale while Console was down is not
announced when it comes back up (the dashboard still shows it stale). A later
push still sends the recovery.

Several `serve` replicas: run the sweeper on exactly one. Set
`CONSOLE_STALE_SWEEP_INTERVAL=0` on the others. Only the replica with a nonzero
interval announces stale and recovery, and recovery is still detected when a
push is taken by any replica. If that replica stops, stale alerts stop until it
returns. Two replicas that both sweep would notify twice; that is unsupported.

A failed sweep (the store could not be read) is logged and counted in
`console_notify_sent_total{sink="stale_sweeper",outcome="error"}`; the next
sweep runs as normal.

## Attention rollup per machine

When agents report sessions (see [sessions](sessions.md)), Console keeps one
derived push component per machine, `claude.<machine>.attention`, that says
whether any session of that machine needs a person. It shows on the Status
page in the `Agent sessions` group like any other component, and in snapshots,
history and the API.

| Sessions of the machine | State | Message |
|---|---|---|
| none `needs_you`, none `failed` within 15 minutes | `operational` | `none need you` |
| `n` in `needs_you` | `degraded` | `2 need you` or `1 needs you` |
| `m` in `failed` with `last_event_at` within 15 minutes | `degraded` | `1 failed` |
| both | `degraded` | `2 need you, 1 failed` |

Exactly 15 minutes counts as recent; 15 minutes and one nanosecond does not.
`your_turn`, `working`, `stopped`, `gone` and older failures are ignored. The
state is never `down`. The message holds counts only, never a session name,
repo, worktree or id. The check also carries `values` (unit `sessions`):
`attention` (the sum, above zero exactly when the row is degraded),
`needs_you` and `failed`. The Trend column plots `attention`; the other two
are named in its text alternative.

- **When.** Console recomputes it after the records of an `POST /api/ingest`
  batch are stored, for each machine the batch names in a `session` record or
  in a `result` record keyed exactly `claude.<machine>.heartbeat`. A machine
  with no sessions still refreshes, so it does not go stale while its collector
  is alive. A duplicate or no-op record also refreshes it. It is not in the
  batch's database transaction: if the refresh fails the response is still
  `200`, the failure is logged as `class=attention` with the step (no values)
  and counted in `console_attention_errors_total`, and the next batch heals it.
  To keep history near one row a minute, an unchanged state and message are not
  rewritten within 60 seconds.
- **Component.** Created on the first refresh as a push component with
  `stale_after: 2m`, `stale_state: degraded`, group `Agent sessions`, name
  `<machine> attention` and labels `console.derived: attention` and `machine`.
  It is never rewritten, so an operator with `write` scope can change
  `stale_after` with `PUT /api/components/{key}` and it sticks. A component
  with that key but without the `console.derived` label is left alone
  (counted in `console_attention_skipped_total{reason="not_derived"}`).
- **Silence.** When the collector stops, nothing refreshes it and it goes stale
  after 2 minutes: `stale (degraded)` with the last state, plus the stale badge.
  It is `degraded`, not `down`, because the heartbeat component already goes
  down for the same cause.
- **Not writable by clients.** `POST /api/ingest` rejects a `result` record
  whose key matches `claude.<machine>.attention` with `400`
  `key is reserved for a derived component`, and stores nothing from the
  batch. An allow-list such as `claude.machine-a.*` therefore limits which
  machines a key can make appear. `POST /api/components/{key}/result` still
  needs `write` scope (a `write` key can already delete the component).
- **Cap.** At most 256 attention components exist. Above that no component is
  created for a new machine (its sessions are still stored), counted in
  `console_attention_skipped_total{reason="cap"}`, with one warning an hour
  that has counts and no names. Use ingest allow-lists to bound machines.
- **Notifications.** None by default. Derived checks emit no event, and the
  [stale sweeper](#stale-notifications) skips derived components. Set
  `CONSOLE_ATTENTION_NOTIFY=true` to let them notify on a transition and be
  swept for staleness like any other component.
- **No session support.** A store plugin (including `console-plugin-postgres`)
  has no session support, so nothing is created, read or logged, and the Status
  page has no `Agent sessions` group. A component left from a SQLite install
  goes stale on its own.
- **Clock.** The 15 minute window compares the server clock with the
  collector's `last_event_at`, so a skewed collector shifts the window.
- **Rollback.** There is no migration. Revert and delete the components with the
  components API; until then they go stale like any push component.

## Checks and health states

A **check** is one point-in-time observation:

```jsonc
{
  "component": "api",
  "state": 1,                  // see the states below
  "message": "status 200",
  "latency": 41200000,         // nanoseconds (Go time.Duration)
  "checked_at": "2026-06-15T12:00:00Z"
}
```

There are four health states. Their ordering matters for aggregation:

| State (JSON int) | Name | Meaning |
|---|---|---|
| `0` | `unknown` | not yet checked / no `url` / unknown provider |
| `1` | `operational` | healthy |
| `2` | `degraded` | working but impaired |
| `3` | `down` | not working |

The dashboard renders these as colored dots: green (operational), amber
(degraded), red (down), gray (unknown).

## Check history and retention

Every check is stored. `GET /api/components/{key}/checks` returns a component's
history newest first (see the [API reference](api.md#get-apicomponentskeychecks)),
and a check pushed through `POST /api/ingest` can carry a collector's
`observed_at` beside the server-clock `checked_at`.

> **Upgrade note.** Retention is on by default. After you upgrade, an existing
> install running the built-in SQLite store **deletes checks older than 30 days**.
> Deleted rows cannot be recovered; back up the database first if you want the
> old history. To keep everything, set `CONSOLE_CHECK_RETENTION_DAYS=0` before
> starting the new version. To preview, run `console checks prune --dry-run`.

| Setting | Default | Effect |
|---|---|---|
| `CONSOLE_CHECK_RETENTION_DAYS` | `30` | Checks with `checked_at` older than this are deleted. `0` keeps everything. Negative, non-numeric or above `36500` stops startup |
| `CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT` | `0` (off) | Also delete rows beyond the newest N per component. Non-numeric, negative or above `100000000` stops startup |

How pruning behaves:

- **Runs only in `serve`**, once a day. The first pass waits a full 24 hours
  after startup and never runs at boot, so a restart loop never prunes. Run
  `console checks prune` to prune sooner.
- **Never deletes a component's latest check**, however old, so the current
  state and push staleness are unaffected. Staleness reads `checked_at` only;
  `observed_at` plays no part.
- **Batched**: 1000 rows per delete with a short pause between batches, so a
  large first prune does not hold the database busy. A cancelled or failed
  pass leaves a consistent database and the next pass continues.
- **Logs counts only** (`checks pruned deleted=N batches=M`), never row content.
- **Time is the server clock.** Retention and ordering use `checked_at`, never a
  collector's `observed_at`.
- **Built-in SQLite store only.** It supports history and pruning.
  A store behind a plugin (including `console-plugin-postgres`) has none yet:
  nothing is pruned and the history route answers `501`.

```bash
console checks prune --dry-run            # count what the configured retention would delete
console checks prune                      # delete it
console checks prune --older-than 7d      # one-off, overrides the config (only the flags you pass apply)
console checks prune --max-rows 500       # keep the newest 500 per component
```

Agent sessions have their own retention and daily rollups, configured
separately (`CONSOLE_SESSION_RETENTION_DAYS`, default `30`, and
`CONSOLE_SESSION_ROLLUP_RETENTION_DAYS`, default `365`); see
[sessions](sessions.md#retention-and-daily-rollups).

## Snapshot aggregation

A **snapshot** reads the *latest* check per component and aggregates them into
one overall `core.Health`:

- The overall state is the **worst (highest-severity)** state across components —
  worst-wins.
- **Exception:** `unknown` is treated as *least*-severe, ranked below
  `operational`, so a single not-yet-checked component can never mask a real
  `down`.
- With **zero** components/checks, the overall state is `unknown`.

So a system with one `down` component and one `unknown` component reports
`down`; a system with everything `operational` and one `unknown` reports
`operational`.

```bash
console status snapshot
# overall: down
#   api      operational  status 200
#   worker   down         request failed: ...
#   cache    unknown      no url configured
```

## CLI

```text
console status list
console status add <key> -url <url> [-name -provider]
console status check [<key>]      # one component, or all when omitted
console status snapshot
console status delete <key>
console checks prune [--older-than 30d] [--max-rows N] [--dry-run]
console sessions prune [--older-than 30d] [--dry-run]
console sessions rollup [--day YYYY-MM-DD]
```

```bash
console status add web -url https://example.com -name "Web app"
console status add api -url https://example.com/health -name "Public API" -provider http
console status check                 # check every component
console status check api             # check just one
console status snapshot
console status delete web
```

## HTTP API

| Method | Path | Description |
|---|---|---|
| `GET` | `/api/health` | Aggregate health snapshot (needs a `read` token when auth is enabled; use `/healthz` for unauthenticated liveness) |
| `GET` | `/api/components` | List components |
| `POST` | `/api/components` | Create a component |
| `GET` | `/api/components/{key}` | Get a component |
| `PUT` | `/api/components/{key}` | Update a component |
| `DELETE` | `/api/components/{key}` | Delete a component |
| `POST` | `/api/components/{key}/check` | Run a check now |
| `POST` | `/api/components/{key}/result` | Push a result for a component |
| `GET` | `/api/components/{key}/checks` | Stored check history, newest first (`read`; see [API](api.md#get-apicomponentskeychecks)) |
| `POST` | `/api/ingest` | Push a batch of results with an `ingest` key (see [API](api.md#post-apiingest)) |

```bash
# Register a component
curl -X POST localhost:8080/api/components \
  -d '{"key":"api","name":"Public API","provider":"http","config":{"url":"https://example.com/health"}}'
```

See the full [API reference](api.md) for the request/response shapes and error
codes.
