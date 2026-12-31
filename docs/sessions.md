# Agent sessions

Console can keep one row per coding-agent session: where it runs, what state it
is in, and a few usage counters. This page covers the data model and the store
contract. Collectors write it through `POST /api/ingest`
(see [session records](api.md#session-records)) and clients read it through
`GET /api/sessions` and the MCP tools (see Reading below).

## Table

`agent_sessions` is keyed by `(machine, session_id)`, created with
`CREATE TABLE IF NOT EXISTS` on every open (SQLite and Postgres), and never
changes an existing table. An index on `(machine, last_event_at DESC)` serves
`ListSessions`.

| Column | Meaning |
|---|---|
| `machine`, `session_id` | Key. `machine` is `^[a-z0-9][a-z0-9_-]{0,62}$` (no dot, because a dot separates allow-list key segments); `session_id` is `^[A-Za-z0-9._:-]{1,128}$`. |
| `session_kind` | Optional, `^[a-z0-9_-]{1,32}$`. Named `session_kind` so it cannot clash with the ingest envelope's `kind`. |
| `state` | `working`, `your_turn`, `needs_you`, `failed`, `stopped` or `gone`. |
| `waiting_for` | `permission`, `input` or `other`, and only with `needs_you`. |
| `permission_mode`, `model`, `version` | Optional, `^[A-Za-z0-9._:-]{1,64}$`. |
| `name` | At most 80 characters, valid UTF-8, no control characters. |
| `repo`, `worktree` | A single basename: at most 100 bytes, no `/`, `\` or control characters. |
| `started_at`, `last_event_at` | Collector times, between 2000-01-01 and now plus 5 minutes. |
| `updated_at` | Server clock, set on every applied write. |
| `cost_usd_est`, `cost_source` | Estimated cost (0 to 1e9) and where it came from (`^[a-z0-9_-]{1,32}$`, for example `subscription` or `api`). |
| `tokens_in`, `tokens_out`, `tokens_cache_read`, `tokens_cache_creation`, `api_errors`, `retries_exhausted`, `tool_failures`, `permission_prompts`, `subagents_running`, `subagents_done`, `workflow_runs`, `compactions` | Counters, 0 to 1e12. |

Only these columns exist. There is no prompt text, transcript, path or email.
`name`, `repo` and `worktree` are the only user-influenced text, and all three
are length-capped. `core.ValidateSession` owns every limit above; error text
names the field and never echoes a value.

SQLite stores times in a fixed-width UTC layout (nine fractional digits) so the
upsert can compare them as text. Postgres uses `TIMESTAMPTZ`, which keeps
microseconds.

## Upsert rules

`UpsertSession` is one `INSERT ... ON CONFLICT DO UPDATE ... WHERE` statement and
reports whether it changed anything.

- A record with an older `last_event_at` than the stored row is ignored.
- At an equal `last_event_at`, a `gone` row stays `gone` (a late refresh cannot
  resurrect it); any other equal-time record applies. Only a strictly newer
  record revives a `gone` session.
- When a record applies, the live-state fields overwrite the stored ones, an
  empty `name` included (a collector with names turned off clears a stored
  name).
- `started_at` keeps the earliest value ever supplied.
- A counter or cost that is absent keeps the stored value (0 on first insert),
  and so does an absent `cost_source`; a present value, including 0, overwrites.
  A collector that reports no counters therefore cannot zero ones another
  source reported.

## Availability

The optional `store.SessionStore` is implemented by the built-in SQLite store
and by the Postgres store, and `App.Sessions` is set from it. Postgres runs only
behind `console-plugin-postgres`, and the plugin protocol has no session calls,
so on Postgres `App.Sessions` is nil until the protocol grows them. Check
history has the same limit.

## Reading

`GET /api/sessions` ([API](api.md#get-apisessions)) and the MCP tools
`sessions_list` and `sessions_waiting` ([MCP](mcp.md)) read through the same
`ListSessions` call and the same validation (`core.SessionFilter.Validate`), so
they cannot disagree.

- **Scope:** `read` (`ingest` keys get `403`). Ingest allow-lists are not applied
  to reads, so a `read` key sees every machine.
- **Filters:** `machine`, `state` (one or more), `order` (`newest` or `oldest`),
  `limit` (1 to 500, default 100). `truncated` says the cap cut the list.
- **waiting** means state `needs_you`. `your_turn` (the agent finished and waits
  for the next prompt) is separate and is included only on request.
- **Unsupported store:** a store plugin has no session support, so the route
  answers `501` and the tools return an error. It is never an empty list.
- **Privacy:** no session value or query value is logged, used as a metric label
  or echoed in an error. `name`, `repo` and `worktree` are text a machine
  reported and are marked as untrusted in the tool output.

## Attention rollup

Each machine that reports also gets a derived status component,
`claude.<machine>.attention`, that is `degraded` while a session needs you or
has failed in the last 15 minutes. See [status](status.md#attention-rollup-per-machine).
It needs `App.Sessions`, so a store plugin has none.

## Retention and growth

There is no retention yet. The table grows by one row of roughly 300 bytes per
session ever seen, and `gone` sessions stay as rows so a late replay cannot
resurrect them. At hundreds of sessions a day that is tens of megabytes a year.
A later change will prune by `updated_at`.

Until then, to erase one machine's sessions by hand:

```sql
DELETE FROM agent_sessions WHERE machine = 'machine-a';
```
