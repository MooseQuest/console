# Agent sessions

Console can keep one row per coding-agent session: where it runs, what state it
is in, and a few usage counters. This page covers the data model and the store
contract. Collectors write it through `POST /api/ingest`
(see [session records](api.md#session-records)) and clients read it through
`GET /api/sessions` and the MCP tools (see Reading below).

## Table

`agent_sessions` is keyed by `(machine, session_id)`, created with
`CREATE TABLE IF NOT EXISTS` on every open (SQLite and Postgres), and never
changes an existing table. A second table, `agent_session_daily`, holds the
daily rollups (see Retention and daily rollups). An index on `(machine, last_event_at DESC)` serves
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

## Sessions page

`GET /sessions` (`read` scope) is the dashboard view of the same data. It reads
the newest 500 sessions through `ListSessions` (the call behind
`GET /api/sessions`) and the per-machine attention components, so the words on
the page match the Status page.

- **Needs you** comes first: every `needs_you` session of every machine, with
  the machine, what it waits for (`permission`, `input` or `other`) and how long
  it has waited (`generated_at - last_event_at`). Rows of live machines come
  first, oldest wait first, then the last-known rows of machines whose
  collector is silent. At most 50 rows; a note says how many exist. The same
  sessions also appear under their machine.
- **Machines** has a jump list and one section per machine, machines that need
  attention first, then alphabetical. The header shows the attention state and
  message (`Degraded` or `operational`, `2 need you, 1 failed`). A table lists
  the machine's sessions (name, `repo / worktree`, state, last event, model),
  most urgent first (`needs_you`, `failed`, `your_turn`, `working`, `stopped`,
  `gone`), then newest; at most 25 rows, with a note. A machine whose sessions
  have all ended says so.
- **Silent collectors.** When the attention component is stale, the header
  reads `stale (degraded)` with the last reported state and a `stale` badge
  with the age, every row is marked `stale (<state>)` with `last reported:
  <state>`, and waits are measured at the last report. A stale row is never
  shown as live, so a silent collector cannot hide a blocked agent. A machine
  with no attention component is shown live, with the message computed from its
  rows.
- **No filters, no cost, no tokens.** The page ignores query parameters (so no
  session text ever lands in a URL) and shows no cost or token counters; those
  stay on the API and the MCP tools. If more than 500 sessions exist, a note
  says only the 500 newest are read.
- **Refresh.** It refreshes every `CONSOLE_STATUS_REFRESH` (default `30s`; `off`
  disables it) from `GET /sessions/fragment`, which shares one render between
  signed-in viewers for 5 seconds (`ETag`, `304`) and is dropped after every
  write made through the process. Both routes sit behind the same sign-in as
  the Status page, answer `Cache-Control: no-store`, and are never served to an
  anonymous request. A failed refresh keeps the last rows and shows the same
  banner as Status. Without JavaScript the page renders and offers a `Reload`
  link.
- **Unsupported store.** A store plugin has no session support. The page answers
  `200` with an explanation and does not poll; `GET /sessions/fragment` answers
  `501`; the API keeps its `501`.
- **Privacy.** `name`, `repo`, `worktree` and the other session strings are
  untrusted text: they are HTML-escaped, shown only in the page body, and never
  put in an id, a link, a `<title>`, a log line or a metric label. The machine
  name and session id do appear in element ids and in-page `#` links, but only
  in the encoded form made by one injective encoder shared with the Status page
  (letters, digits and `-`, with every other byte escaped); each kind of id has
  its own prefix, so ids stay unique across machines and sessions. A read failure answers a
  fixed message (`500`) and logs only a request id and the class `store`.

## Attention rollup

Each machine that reports also gets a derived status component,
`claude.<machine>.attention`, that is `degraded` while a session needs you or
has failed in the last 15 minutes. See [status](status.md#attention-rollup-per-machine).
It needs `App.Sessions`, so a store plugin has none.

## Retention and daily rollups

Console keeps the per-session rows for a window, and keeps a daily summary
longer so cost trends survive the pruning. Retention is on by default: an
existing install running the built-in SQLite store **deletes sessions older
than 30 days** once it has summarized them (see the
[upgrade note](../CHANGELOG.md)). Deleted rows cannot be recovered, so back up
the database first if you want them.

| Setting | Default | Effect |
|---|---|---|
| `CONSOLE_SESSION_RETENTION_DAYS` | `30` | Whole days of per-session rows kept. `1` to `36500`. |
| `CONSOLE_SESSION_ROLLUP_RETENTION_DAYS` | `365` | Whole days of daily rollups kept. `1` to `36500`, and not less than the session window. |

`0`, a negative number, text and a fractional value are not accepted for
either variable: startup stops with an error that names the variable. Unlike
check retention there is no "keep forever" value, because a session is always
summarized into a daily rollup before it is deleted.

**Which day a session counts toward.** A session counts toward exactly one day:
the server-local calendar day of its `last_event_at`, with its cumulative cost
and tokens. It is not split across days. A session that started on Monday and
last spoke on Wednesday counts once, on Wednesday, with its full cumulative
numbers. If it speaks again on Thursday it moves to Thursday: Wednesday's open
rollup stops counting it at the next pass. This is the same local day the
Status page calls "today". A day is `[local midnight, next local midnight)`, so
a record exactly at midnight belongs to the later day, and a daylight saving
day of 23 or 25 hours is exact.

**Time zone.** The server's process time zone: the `TZ` environment variable,
UTC when unset (in a container, set `TZ` and make sure the image has zone
data). Changing `TZ` re-buckets the open days at the next pass and leaves
finalized days as they were. At the seam, a live session whose old-zone day
was already finalized can also land on an open day in the new zone, and is
then counted on both.

**The `agent_session_daily` table** holds one row per
`(machine, day, cost_source)`: the number of sessions, the summed
`cost_usd_est`, and the four token counters (`tokens_in`, `tokens_out`,
`tokens_cache_read`, `tokens_cache_creation`), plus `finalized` and
`computed_at`. It is split by `cost_source` so a subscription estimate and an
API bill are never summed into one trend line (an empty `cost_source` means
unknown). It stores no name, repo, worktree or session id; its only identifier
is `machine`.

**How a pass works** (`App.MaintainSessions`, the only way either job runs):

1. The cutoff is local midnight of today minus the window, built by calendar
   date so a daylight saving change cannot shift it by an hour.
2. **Open days** (the cutoff day through today) are recomputed on every pass by
   replacement in one transaction per day: delete that day's rollup rows, then
   insert the grouped totals. Running a pass twice gives identical rows
   (`computed_at` aside), so nothing is ever double counted. A day left with no
   sessions ends with no rollup rows.
3. **Days before the cutoff** that still have sessions and no finalized rollup
   are computed once, stored with `finalized` set, and never recomputed. A late
   or replayed old record therefore cannot shrink a finished day. The other
   side of that: a late or backdated record whose day is already finalized is
   never added to it, and it is pruned like any other old row, so that day
   undercounts it.
4. Only then are sessions deleted: rows whose `last_event_at` **and**
   `updated_at` are both before the cutoff, in batches of 1000 with a 100 ms
   pause. Requiring both keeps whole days together (a day's rows are all
   deleted or none) and spares a live session that a collector keeps reporting
   with an old `last_event_at`, such as an agent idle for 40 days. `gone`
   sessions follow the same window.
5. Rollup rows older than the rollup window are deleted and never created.

If the rollup step fails the pass stops before deleting anything. If the delete
step fails part-way, the batches already deleted stay deleted (their days were
summarized first) and the next pass resumes.

A pruned session simply disappears: `GET /api/sessions`, the MCP session tools
and the [attention rollup](status.md#attention-rollup-per-machine) read the
table and never see it. If a collector reports a pruned session again, the row
is re-created with its current state, and its already finalized day is not
touched. That also means a session revived after its day was finalized is
counted once on the finalized day and once on its new day; this is the price of
never rewriting a finished day.

**When it runs.** `console serve` runs the pass hourly; the first pass is one
hour after start, never at boot, so a restart loop never prunes. The interval
is not configurable. Run it on one replica, like the other sweepers. If the
server restarts more often than hourly, run the CLI from cron instead:

```bash
console sessions prune --dry-run            # count what would be rolled up and deleted; writes nothing
console sessions prune                      # roll up, then delete
console sessions prune --older-than 14d     # one-off window, whole days, at least 1d
console sessions rollup                     # recompute the open days, delete nothing
console sessions rollup --day 2026-06-01    # one open day; refuses a finalized day
```

**Logs** carry counts only: `sessions maintained days_rolled=N rows_deleted=N
batches=N rollup_rows_deleted=N`, and on failure the step that failed. No
machine, name, repo, worktree or session id is ever logged, used as a metric
label or put in an error, and a store error text is never logged.

**Availability.** Only stores that implement `store.SessionRetention` (the
built-in SQLite store and the in-tree Postgres store) run any of this. On a
store plugin there is no session support: the job does nothing and logs
nothing, and the CLI exits non-zero with `sessions retention is not available
on this storage backend`. There is no UI for rollups yet.

**Rollback.** The new table is additive and older binaries never reference it,
so rolling the binary back needs no data change. After a prune the daily
rollups are the only copy of old totals, so keep the table; a rolled-back
binary does not prune, and rolling forward resumes (open days are recomputed,
finalized days are kept).

Growth: one session row is roughly 300 bytes, and one rollup row per machine,
day and cost source is a few dozen bytes, so a year of rollups for a few
machines is well under a megabyte.

To erase one machine by hand, delete from both tables:

```sql
DELETE FROM agent_sessions WHERE machine = 'machine-a';
DELETE FROM agent_session_daily WHERE machine = 'machine-a';
```
