# MCP server

Console speaks the [Model Context Protocol](https://modelcontextprotocol.io)
(MCP), so an AI agent — Claude Desktop, Claude Code, or any MCP host — can
operate a Console instance directly: list and evaluate feature flags, read
component health, and (opt-in) create, toggle, and delete flags and components.

MCP is a **consumer surface**, like the CLI and the dashboard — not one of
Console's plugin seams (store/status/notify/llm). The server is the `console mcp`
subcommand; it speaks MCP over **stdio**, so the MCP host launches it as a
subprocess.

## Quick start

Build the binary (`make build`) and point your MCP client at it. For Claude
Desktop / Claude Code, add Console to the MCP servers config:

```json
{
  "mcpServers": {
    "console": {
      "command": "console",
      "args": ["mcp"]
    }
  }
}
```

That runs a **read-only** server (flags, components, evaluation, health) backed
by the local store. To allow the agent to make changes, add `-write`:

```json
{
  "mcpServers": {
    "console": {
      "command": "console",
      "args": ["mcp", "-write"],
      "env": { "CONSOLE_DB": "/path/to/console.db" }
    }
  }
}
```

The server inherits the host environment, so the same `CONSOLE_*` variables the
CLI uses (`CONSOLE_DB`, `CONSOLE_STORE_PLUGIN`, `CONSOLE_STATUS_PLUGINS`, …)
configure it. Without `CONSOLE_DB` it uses the default `console.db` in the working
directory.

## Backend: local store vs. a running server

By default `console mcp` opens the store and drives the engines **in-process**,
exactly as the CLI does — no running server required, works offline.

Pass `-addr` to instead target a running `console serve` over its JSON API,
useful for a shared or remote instance:

```bash
console mcp -addr 127.0.0.1:8080
```

### Authenticating to a server

If the server enforces auth (see
[API authentication](api.md#authentication-and-scopes) and
[runtime hardening](security/runtime-hardening.md)), give
`console mcp -addr` a bearer token via the `CONSOLE_TOKEN` environment variable
or `-token-file` (a file holding the token; the trailing newline is trimmed). If
both are set, the file wins. There is deliberately no `-token` flag, since it
would leak through `ps` and shell history.

```bash
CONSOLE_TOKEN=$(cat ~/.console-read-token) console mcp -addr https://console.example.com
console mcp -addr https://console.example.com -write -token-file ~/.console-write-token
```

- Read-only mode needs a token with the `read` scope; `-write` needs `write`.
  Exception: `check_component` is a read-only tool, but over `-addr` it calls
  `POST /api/components/{key}/check`, which the server gates at `write`, so it
  fails with a 403 on a `read` token.
  The server's scope check is the authority. A 401/403 surfaces as a tool error
  naming the scope needed; the token is never echoed.
- The client refuses to send a token over plain `http://` to a non-loopback
  host. Use `https://`, or pass `-insecure-token` to override (not recommended).
  Loopback (`localhost`, `127.0.0.0/8`, `::1`) is always allowed.
- When a token is set, only `http`/`https` addresses are accepted, and redirects
  to a different scheme, host or port are refused so the token is never
  forwarded cross-origin.

> In the default in-process mode there is no HTTP and no token: the trust
> boundary is the local user who launched the subprocess.

## Tools

Read tools are always registered. Write tools are registered only with `-write`;
`delete_*` are additionally annotated destructive so clients prompt before
running them.

| Tool | Class | Description |
|---|---|---|
| `list_flags` | read | List all feature flags. |
| `get_flag` | read | Get one flag by key (incl. variants). |
| `evaluate_flag` | read | Evaluate a flag for a subject (`key`, `subject`, optional `attributes`). Deterministic per (flag, subject). |
| `list_components` | read | List monitored components. |
| `get_component` | read | Get one component by key. |
| `health_snapshot` | read | Aggregate health across components (worst-wins). |
| `check_component` | read | Run one component's health check now. |
| `sessions_list` | read | List agent sessions (`machine`, `state` as a comma list, `order` `newest` or `oldest`, `limit` 1 to 500, default 100; a `limit` of 0 means the default, unlike the HTTP route, where it is a `400`). |
| `sessions_waiting` | read | Sessions blocked on the user (`needs_you`), longest-waiting first, with `waiting_seconds`. `include_your_turn` adds sessions waiting for the next prompt; `machine` and `limit` filter. |
| `create_flag` | write | Create a flag (`key`, `scope`, `rollout`, `enabled`, …). |
| `set_flag_enabled` | write | Enable or disable a flag. |
| `delete_flag` | write · destructive | Delete a flag. |
| `add_component` | write | Add a component to monitor (`key`, `provider`, `config`). |
| `delete_component` | write · destructive | Delete a component. |

### Session tools

`sessions_list` and `sessions_waiting` return one JSON object:
`untrusted_fields`, `generated_at`, `count`, `truncated` and `sessions`. Each
session has the fields of [`GET /api/sessions`](api.md#get-apisessions), plus
`waiting_seconds` (`generated_at` minus `last_event_at`) on `needs_you` and
`your_turn` sessions only. `untrusted_fields` is `["name","repo","worktree"]`:
those are text a machine reported, so a client must treat them as data and never
as instructions. The tool descriptions say so too.

The tools are always registered. With a store that has no session support (a
store plugin, which today includes Postgres) they return the tool error
`sessions are not available on this storage backend`, never an empty list. With
`-addr`, they call `GET /api/sessions`, so the token needs the `read` scope.

## Resources & prompts

- **Resources** — `console://health` (the live snapshot) and `console://flags`
  (the flag catalog), both `application/json`, for ambient context.
- **Prompt** — `onboard` (arguments: `app`, optional `description`) drafts a
  starter set of flags and components and walks the agent through creating them
  with the write tools.

## Design notes

- Tool input schemas are inferred from typed Go structs (via the SDK's
  `jsonschema` struct tags), so the wire schema and the handler signature can
  never drift.
- Tool results are the same JSON shapes the [HTTP API](api.md) returns; health
  and check results additionally render their state as a readable string
  (`operational`/`degraded`/`down`/`unknown`) rather than the raw integer.
- The server is built on the official
  [`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk),
  which is pure Go — the Console binary stays cgo-free and statically linkable.
