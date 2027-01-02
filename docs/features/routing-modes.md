---
id: routing-modes
title: Routing Modes
sidebar_label: Routing Modes
sidebar_position: 2
description: Configure how MCPProxy exposes upstream tools to AI agents
keywords: [routing, modes, auto, direct, code_execution, retrieve_tools, mcp]
---

# Routing Modes

MCPProxy supports three routing modes that control how upstream MCP tools are exposed to AI agents. Each mode offers different tradeoffs between token efficiency, flexibility, and simplicity. A fourth setting, [`auto`](#auto), picks a tool surface for each session.

## Overview

| Mode | Tool Exposure | Best For |
|------|---------------|----------|
| `retrieve_tools` | BM25 search via `retrieve_tools` + `call_tool_read/write/destructive` | Large tool sets (50+ tools), token-sensitive workloads |
| `direct` | All tools exposed as `serverName__toolName` | Small tool sets, simple setups, maximum compatibility |
| `code_execution` | `code_execution` + `retrieve_tools` for discovery | Multi-step orchestration, reduced round-trips |
| [`auto`](#auto) | The largest tool list that fits a token budget, chosen per session | Tool sets that grow, clients with different scopes |

To serve **one** upstream server at its own URL, under its own tool names and with its own instructions, use [`/mcp/s/<server>`](./single-server-endpoints.md).

> The configured mode is served on the default `/mcp` endpoint. Each mode also has a dedicated endpoint (`/mcp/call`, `/mcp/all`, `/mcp/code`) — see [Dedicated Endpoints](#dedicated-endpoints) below.

> Clients that defer MCP tools behind their own search can hide `retrieve_tools`; see [Clients that defer MCP tools](/features/clients-that-defer-tools) for the per-client pin.

## Configuration

Set the routing mode in your config file (`~/.mcpproxy/mcp_config.json`):

```json
{
  "routing_mode": "retrieve_tools"
}
```

| Field | Type | Default | Values |
|-------|------|---------|--------|
| `routing_mode` | string | `"retrieve_tools"` | `retrieve_tools`, `direct`, `code_execution`, [`auto`](#auto) |
| `context_budget_tokens` | integer | `12000` | Any positive number; used by `auto` only |

The configured routing mode determines which tools are served on the default `/mcp` endpoint. All three modes are always available on dedicated endpoints regardless of the config setting.

## Auto

`"routing_mode": "auto"` gives each client session on `/mcp` the largest tool
surface that fits a token budget, measured on the tools that session can see. A
small setup gets every tool listed directly; a large one gets search.

### How the surface is chosen

When a client initializes on `/mcp`, MCPProxy measures three surfaces for that
session and serves the first that fits `context_budget_tokens`:

| Order | Surface | Same as |
|-------|---------|---------|
| 1 | `direct_full` | `/mcp/all` with full schemas |
| 2 | `direct_deferred` | `/mcp/all` with `direct_tool_response_mode: "deferred"` |
| 3 | `retrieve_compact` | `/mcp/call` with `tool_response_mode: "compact"`; also served when nothing fits |

What is measured is the complete `tools/list` result the session would get:
names, descriptions, schemas and MCPProxy's own tools, counted with the
configured tokenizer. The order is a preference, not a size order: with few tools
`retrieve_compact` can be larger than `direct_deferred`.

- **`code_execution`**, when enabled, is listed and counted on all three.
- **`tool_response_mode` and `direct_tool_response_mode` do not apply to `/mcp`**
  under `auto`, and `mcpproxy doctor` says so when one is not `full`. On
  `retrieve_compact` a call can still ask for `detail: "full"`.
- **Permissions do not depend on the surface.** Token scopes, profiles and
  quarantine are checked on every request, as on the dedicated endpoints.
- **Remote connections** through the tunnel always get the fixed surface of
  `/mcp/call`, with the configured `tool_response_mode`.

- **Room for the list of unavailable servers.** The two direct surfaces have to
  fit the budget minus 40 tokens for each server in the session's reach, 20 at
  most. So a direct surface just under the budget may not be served. The room is
  kept only while `agent_server_outcomes` and `advertise_upstream_servers` are
  both on, as they are by default. See
  [unavailable servers](agent-instructions.md#which-servers-are-not-usable-now).

The session's instructions end with a line that names the surface and the budget.

### Worked figures

Two fixed tool sets that MCPProxy is tested with
([45 tools](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/specs/083-discovery-profiler/datasets/corpus_v2.tools.json),
[527 tools](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/specs/083-discovery-profiler/datasets/livemcptool_snapshot/tools.json)),
for a new administrator session with `code_execution` off, the management tools on,
all signatures computed and the `cl100k_base` encoding. Token counts are rounded.

| Tools | Servers | Budget | `direct_full` | `direct_deferred` | `retrieve_compact` | Served | Reason |
|-------|---------|--------|---------------|-------------------|--------------------|--------|--------|
| 45 | 7 | 12,000 | 7,500 | 5,600 | 6,400 | `direct_full` | `fitted` |
| 45 | 7 | 7,000 | 7,500 | 5,600 | 6,400 | `direct_deferred` | `fitted` |
| 45 | 7 | 5,000 | 7,500 | 5,600 | 6,400 | `retrieve_compact` | `budget_below_all` |
| 527 | 70 | 12,000 | 107,700 | 72,300 | 6,400 | `retrieve_compact` | `fitted` |
| 527 | 70 | 80,000 | 107,700 | 72,300 | 6,400 | `direct_deferred` | `fitted` |
| 527 | 70 | 120,000 | 107,700 | 72,300 | 6,400 | `direct_full` | `fitted` |

Your own numbers depend on how long your tools' descriptions and schemas are, so
45 tools of yours can cost more or less. `retrieve_compact` barely grows with the
number of tools. It also names up to 30 connected servers, which these figures
leave out. Read the real counts with `mcpproxy status`.

### When the choice changes

**A session keeps its surface until it ends.** Servers that connect or disconnect,
a new budget and a changed serialization setting affect only the sessions that
start later. The tools listed on the surface still follow your servers, and a
client is notified only when its own list changed.

For the next session, a 10% band around the budget keeps the choice stable. Each
surface is checked by itself against the last decision that measured it. Sessions
that could not be measured, such as `catalog_pending`, do not count:

| Surface in the last measured decision | Fits now when it measures | At 12,000 tokens |
|---------------------------------------|---------------------------|------------------|
| None yet | at most the budget | up to 12,000 |
| Fitted | at most 110% of the budget | up to 13,200 |
| Did not fit | less than 90% of the budget | below 10,800 |

For the two direct surfaces, "the budget" here is what is left after the room for
the [list of unavailable servers](#how-the-surface-is-chosen). The figures above
and the example below leave that room out.

Example at the default budget, one session after another while the tools change:

| Session | `direct_full` | `direct_deferred` | `retrieve_compact` | Served | Reason |
|---------|---------------|-------------------|--------------------|--------|--------|
| 1 | 11,400 | 8,600 | 6,400 | `direct_full` | `fitted` |
| 2 | 12,400 | 9,300 | 6,400 | `direct_full` | `held_by_hysteresis` |
| 3 | 13,800 | 10,300 | 6,400 | `direct_deferred` | `fitted` |
| 4 | 11,400 | 8,600 | 6,400 | `direct_deferred` | `held_by_hysteresis` |
| 5 | 10,700 | 8,000 | 6,400 | `direct_full` | `fitted` |

The band applies to all three, so `retrieve_compact` can be served although
`direct_deferred` is just under the budget, if it did not fit before.

The previous decision is forgotten, and the plain budget applies again, after:

- a change of the budget
- a change of the token's servers or permissions, or of the profile's servers or rules
- 24 hours without an open session of that scope
- a restart. Clients then have to initialize again: a request with a session id
  that MCPProxy does not know gets a 404, which MCP clients answer with a new
  `initialize`.

### Servers that are still starting

MCPProxy decides only when every enabled server the session can reach is settled.
Until then the session gets `retrieve_compact` with the reason `catalog_pending`,
and keeps it; the next session is decided again. A server is settled when one of
these is true:

- its tools are published, or it connected and has none
- MCPProxy stopped trying to connect to it
- 15 seconds passed since it was added, enabled, approved or reconfigured, or
  since MCPProxy started
- it waits for a service that cannot start until its configuration is changed

A server that waits for a service it depends on starts its 15 seconds when the
service is ready. Disabled and quarantined servers are not waited for.

### Reading the decision

**Each scope has its own decision**: administrators, each agent-token scope and
each profile are measured on their own tools. Read them with the API key:

```bash
curl -H "X-API-Key: your-key" http://127.0.0.1:8080/api/v1/routing
```

Each record has the chosen surface, the reason, the three token counts, the
budget, tool and server counts, the scope and the time
([all fields](../api/rest-api.md#auto-routing-records)). No record names a tool or
a server. Who sees what:

| Where | Administrator | Agent token |
|-------|---------------|-------------|
| `GET /api/v1/routing` | The main decision, the latest of each scope (`latest`) and the last 20 new ones (`recent`) | The decision for its own current scope |
| `GET /api/v1/status` | State, surface and reason of the main decision; with `no_unscoped_verdict` the full record | The same for its own scope |
| `GET /api/v1/sessions` | Surface, reason and, when it was measured, revision of each live session on `/mcp`; none for the dedicated endpoints | Not available |
| `mcpproxy status`, `mcpproxy doctor` | The main decision in full | Its own, or "no decision for this credential" |
| Web UI, macOS app | The main decision with its token counts | Not available |
| [Telemetry](./telemetry.md#schema-v18--auto-routing-spec-104) | Session counts over all scopes, and the size range of the full tool list (`direct_full`) in the main decision | Not available |

The main decision is that of the latest session without a token or profile scope.
`state` says what is shown in its place when there is none:

| State | When | Decision shown |
|-------|------|----------------|
| `decided` | A session was measured | The latest one |
| `catalog_pending`, `tokenizer_unavailable`, `measurement_error` | The latest session could not be measured | `retrieve_compact`, without token counts |
| `no_session_evaluated` | No session has connected to `/mcp` since the start. The dedicated endpoints do not count | None |
| `no_unscoped_verdict` | Only sessions with a token or a profile connected | The latest of theirs, with its scope |
| `no_retained_verdict` | The last session without a token or profile scope ended 24 hours ago or more | Its decision, marked `historical` |
| `no_current_authorized_verdict` | Agent tokens only: no session with its current servers, permissions and profile | None, whoever else is connected |

The reasons:

| Reason | Meaning |
|--------|---------|
| `fitted` | The first surface that fits |
| `held_by_hysteresis` | Kept from the previous decision by the 10% band |
| `budget_below_all` | No surface fits the budget |
| `catalog_pending` | A server in scope has not published its tools yet |
| `tokenizer_unavailable` | Token counting is off (`tokenizer.enabled: false`) or failed |
| `measurement_error` | Measuring failed; the core log has the details |

Decisions are kept in memory and end with the process.

### In the Web UI and the macOS app

While `auto` is served, the **Mode** control under **Clients → Endpoint & mode** in
the Web UI, the page of the same name in the macOS app and the **Routing** line of
the tray menu show the latest decision of a session without a token or profile scope: the list it
got, its tokens against the budget, the reason, and the size of all three lists
(none if nothing could be measured).
They use these names:

| Name | Surface |
|------|---------|
| All tools, full schemas | `direct_full` |
| All tools, signatures | `direct_deferred` |
| Search first | `retrieve_compact` |

If only clients with a token or profile have connected, they show the latest of
those decisions and say so. The budget is **Token budget for Auto** in
**Settings → General**. If `MCPPROXY_CONTEXT_BUDGET_TOKENS` is set, the saved
value has no effect and the save message says so.

### In the command line

`mcpproxy status` and `mcpproxy doctor` print the decision:

```text title="decided"
Auto routing: latest decision
  Surface:          direct_deferred (fitted)
  Scope:            unscoped
  Budget:           12000 tokens, band 10%
  direct_full:      28400 tokens, not eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  direct_deferred:  9100 tokens, eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  retrieve_compact: 3200 tokens, eligible; lists 0 tools (0 servers), reaches 96 (6 servers)
  Previous:         no history
  Decided:          2026-12-24T09:30:00Z
  Measured with:    cl100k_base
  Revision:         4f1c2a90
  Other scopes:     2 (GET /api/v1/routing lists them)
```

After 24 hours without a session the last decision stays on display, but takes no
part in the next one:

```text title="no_retained_verdict"
Auto routing: last decision expired; historical:
  Surface:          direct_deferred (fitted)
  Scope:            unscoped
  Budget:           12000 tokens, band 10%
  direct_full:      28400 tokens, not eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  direct_deferred:  9100 tokens, eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  retrieve_compact: 3200 tokens, eligible; lists 0 tools (0 servers), reaches 96 (6 servers)
  Previous:         no history
  Decided:          2026-12-24T09:30:00Z (historical)
  Measured with:    cl100k_base
  Revision:         4f1c2a90
```

When only sessions with a token or a profile connected:

```text title="no_unscoped_verdict"
Auto routing: no unscoped session has connected; latest scoped decision:
  Surface:          direct_deferred (fitted)
  Scope:            profile work
  Budget:           12000 tokens, band 10%
  direct_full:      28400 tokens, not eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  direct_deferred:  9100 tokens, eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  retrieve_compact: 3200 tokens, eligible; lists 0 tools (0 servers), reaches 96 (6 servers)
  Previous:         no history
  Decided:          2026-12-24T09:30:00Z
  Measured with:    cl100k_base
  Revision:         4f1c2a90
```

A fallback names its reason:

```text title="catalog_pending"
Auto routing: latest decision
  Surface:          retrieve_compact (catalog_pending)
  Scope:            unscoped
  Budget:           12000 tokens, band 10%
  direct_full:      not measured (catalog_pending)
  direct_deferred:  not measured (catalog_pending)
  retrieve_compact: not measured (catalog_pending)
  Previous:         no history
  Decided:          2026-12-24T09:30:00Z
```

`doctor` warns when nothing fits the budget:

```text title="budget_below_all"
Auto routing: latest decision
  Surface:          retrieve_compact (budget_below_all)
  Scope:            unscoped
  Budget:           3000 tokens, band 10%
  direct_full:      28400 tokens, not eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  direct_deferred:  9100 tokens, not eligible; lists 96 tools (6 servers), reaches 96 (6 servers)
  retrieve_compact: 3200 tokens, not eligible; lists 0 tools (0 servers), reaches 96 (6 servers)
  Previous:         no history
  Decided:          2026-12-24T09:30:00Z
  Measured with:    cl100k_base
  Revision:         4f1c2a90
  Warning: no tool surface fits context_budget_tokens; retrieve_compact is served anyway. Raise the budget or enable fewer tools
```

Before the first session on `/mcp`, and with a daemon older than this feature:

```text title="no_session_evaluated"
Auto routing: no decision yet: no auto-routed session has connected
```

```text title="not_reported"
Auto routing: decision not reported by this daemon version
```

| Situation | Text | Exit code |
|-----------|------|-----------|
| A decision, a fallback or one of the states above | as shown | 0 |
| The daemon refused the credential | "unauthorized" and where the credential came from | 5 |
| The daemon answered with something else | "daemon responded but the decision could not be read" | 1 |
| No daemon is running | "no live decision available" | `status` 0, `doctor` 1 |

If the configuration file is invalid while the daemon runs on an earlier version
of it, both commands show the live state and the configuration error.
`status --reset-key` refuses to touch such a file.

## Dedicated Endpoints

Each routing mode has a dedicated MCP endpoint that is always available:

| Endpoint | Mode | Description |
|----------|------|-------------|
| `/mcp/call` | `retrieve_tools` | BM25 search via `retrieve_tools` + `call_tool` variants |
| `/mcp/all` | `direct` | All upstream tools with `serverName__toolName` naming |
| `/mcp/code` | `code_execution` | JavaScript orchestration via `code_execution` tool |
| `/mcp` | *(configured)* | Serves whichever mode is set in `routing_mode` (`auto` chooses per session) |

This means you can point different AI clients at different endpoints. For example, Claude Desktop at `/mcp` (retrieve_tools mode for token savings) and a CI/CD agent at `/mcp/all` (direct mode for simplicity).

## Mode Details

### retrieve_tools (Default)

The default mode uses BM25 full-text search to help AI agents discover relevant tools without exposing the entire tool catalog. This approach — sometimes called "lazy tool loading" or "tool search" — is used by Anthropic's own MCP implementation and is the recommended pattern for large tool sets.

**Endpoint:** `/mcp/call`

**Tools exposed:**
- `retrieve_tools` — Search for tools by natural language query
- `call_tool_read` — Execute read-only tool calls
- `call_tool_write` — Execute write tool calls
- `call_tool_destructive` — Execute destructive tool calls
- `read_cache` — Access paginated responses. Each cached page is stamped with the authorization that produced it (agent-token server scope, permission tier, profile pin, effective profile, caller kind); a request whose own authorization could not have produced the entry is refused on every page — with the same `cache key not found` body a missing key produces, for scoped callers — so a narrower token sharing an MCP session cannot read a broader token's response or probe for its existence. Administrators read any entry (caller kind first); entries written by any release before this one and mcpproxy's own registry/repository-metadata cache entries are readable by no one (the former are invalidated on first read). See [Agent Tokens](./agent-tokens.md).

**How it works:**
1. AI agent calls `retrieve_tools` with a natural language query
2. MCPProxy returns matching tools ranked by BM25 relevance, with `call_with` recommendations
3. AI agent calls the appropriate `call_tool_*` variant with the exact tool name from results

**Pros:**
- Massive token savings: only matched tools are sent to the model, not the full catalog
- Scales to hundreds of tools across many servers without context window bloat
- Intent-based permission control (read/write/destructive variants) enables granular IDE approval flows
- Activity logging captures operation type and intent metadata for auditing

**Cons:**
- Two-step workflow (search then call) adds one round-trip compared to direct mode
- BM25 search quality depends on tool descriptions — poorly described tools may not surface
- The AI agent must learn the retrieve-then-call pattern (most modern models handle this well)

**When to use:**
- You have many upstream servers with dozens or hundreds of tools
- Token usage is a concern (common with paid API usage)
- You want intent-based permission control in IDE auto-approve settings
- Production deployments where audit trails matter

### direct

Direct mode exposes every upstream tool directly to the AI agent. Each tool appears in the standard MCP `tools/list` with a `serverName__toolName` name. This is the simplest mode and the closest to how individual MCP servers work natively.

**Endpoint:** `/mcp/all`

**Tools exposed:**
- Every tool from every connected, enabled, non-quarantined upstream server
- Named as `serverName__toolName` (e.g., `github__create_issue`, `filesystem__read_file`)

**How it works:**
1. AI agent sees all available tools in `tools/list`
2. AI agent calls tools directly by their `serverName__toolName` name
3. MCPProxy routes the call to the correct upstream server

**Tool naming:**
- Separator is `__` (double underscore) to avoid conflicts with single underscores in tool names
- The split happens on the FIRST `__` only, so tool names containing `__` are preserved
- Descriptions are prefixed with `[serverName]` for clarity

**Auth enforcement:**
- Agent tokens with server restrictions are enforced (access denied if token lacks server access)
- Permission levels are derived from tool annotations (read-only, destructive, etc.)

**Pros:**
- Zero learning curve: tools work exactly like native MCP tools
- Single round-trip: no search step needed, call any tool directly
- Maximum compatibility: works with any MCP client without special handling
- Tool annotations (readOnlyHint, destructiveHint) are preserved from upstream, and so are titles, icons, `_meta` and `defer_loading` ([details](search-discovery.md#tool-listing-fields))

**Cons:**
- High token cost: all tool definitions are sent in every request context
- Does not scale well beyond ~50 tools (context window fills up, model accuracy degrades)
- No intent-based permission tiers (the model just calls tools)
- All tools visible upfront increases attack surface for prompt injection

**When to use:**
- Small setups with fewer than 50 total tools
- Quick prototyping and testing
- AI clients that don't support the retrieve-then-call pattern
- CI/CD agents that know exactly which tools they need

### code_execution

Code execution mode is designed for multi-step orchestration workflows. Instead of making separate tool calls for each step, the AI agent writes JavaScript or TypeScript code that chains multiple tool calls together in a single request. This is inspired by patterns from OpenAI's code interpreter and similar "tool-as-code" approaches.

**Endpoint:** `/mcp/code`

**Tools exposed:**
- `code_execution` — Execute JavaScript/TypeScript that orchestrates upstream tools (includes a catalog of all available tools in the description)
- `retrieve_tools` — Search for tools (instructs to use `code_execution`, not `call_tool_*`)

**How it works:**
1. AI agent sees the `code_execution` tool with a listing of all available upstream tools
2. AI agent writes JavaScript/TypeScript code that calls `call_tool(serverName, toolName, args)`
3. MCPProxy executes the code in a sandboxed ES2020+ VM, routing tool calls to upstream servers
4. Results are returned as a single response

**Pros:**
- Minimal round-trips: complex multi-step workflows execute in one request
- Full programming power: conditionals, loops, error handling, data transformation
- TypeScript support with type safety (auto-transpiled via esbuild)
- Sandboxed execution: no filesystem or network access, timeout enforcement
- Tool catalog in description means no separate search step needed

**Cons:**
- Requires the AI model to write correct JavaScript/TypeScript code
- Debugging is harder: errors come from inside the sandbox, not from MCP tool calls
- Higher latency per request (VM startup + multiple sequential tool calls)
- Can be disabled with `"enable_code_execution": false`; it is enabled by default since v0.66.0
- Not all AI models are equally good at writing code for tool orchestration

**When to use:**
- Workflows that chain 2+ tool calls with data dependencies between them
- Batch operations (e.g., "for each repo, check CI status and create issue if failing")
- Complex conditional logic that would require many round-trips in other modes
- Data transformation pipelines (fetch from one tool, transform, send to another)

**Note:** Code execution is on by default since v0.66.0 (`"enable_code_execution": true`); set it to `false` to switch it off. While it is disabled, the `code_execution` tool is not listed in `tools/list` on any endpoint, so clients that pick tools from the list never attempt it. An MCP `tools/call` for the name is refused as an unknown tool; a call that reaches the handler through the REST API or the CLI is refused with an error directing the user to enable it. The flag is hot-reloadable: flipping it adds or removes the tool on the live surfaces and sends `notifications/tools/list_changed` to connected sessions, no restart required.

## Choosing the Right Mode

In `retrieve_tools` and `code_execution` modes the agent does not see upstream tools
in its tool list. mcpproxy names the caller's reachable servers in its instructions
and in the `retrieve_tools` description; see [Agent Instructions](/features/agent-instructions)
for a `CLAUDE.md` / `AGENTS.md` snippet that makes agents use them reliably.

| Factor | retrieve_tools | direct | code_execution |
|--------|---------------|--------|----------------|
| **Token cost** | Low (only matched tools) | High (all tools) | Medium (catalog in description) |
| **Round-trips per task** | 2 (search + call) | 1 (direct call) | 1 (code handles all) |
| **Max practical tools** | 500+ | ~50 | 500+ |
| **Setup complexity** | None (default) | None | Requires enablement |
| **Model requirements** | Any modern LLM | Any LLM | Code-capable LLM |
| **Audit granularity** | High (intent metadata) | Medium (annotations) | Medium (code logged) |
| **IDE auto-approve** | Per-variant rules | Per-tool rules | Single rule |

## Viewing Current Routing Mode

### CLI

```bash
# Status command shows routing mode
mcpproxy status

# Doctor command shows routing mode in Security Features section
mcpproxy doctor
```

### REST API

```bash
# Get routing mode info
curl -H "X-API-Key: your-key" http://127.0.0.1:8080/api/v1/routing

# Response:
{
  "routing_mode": "retrieve_tools",
  "description": "BM25 search via retrieve_tools + call_tool variants (default)",
  "endpoints": {
    "default": "/mcp",
    "direct": "/mcp/all",
    "code_execution": "/mcp/code",
    "retrieve_tools": "/mcp/call"
  },
  "available_modes": ["retrieve_tools", "direct", "code_execution", "auto"],
  "tool_response_mode": "full",
  "direct_tool_response_mode": "full",
  "pending_routing_mode": "",
  "restart_required": false
}
```

`routing_mode` is the mode `/mcp` is **actually serving**. When a routing-mode
change has been saved but not yet applied, `pending_routing_mode` names the mode
the next start will adopt and `restart_required` is `true` — see
[Changing Routing Mode](#changing-routing-mode). `tool_response_mode` and
`direct_tool_response_mode` report the two serialization axes, resolved (an unset
value reads as `"full"`).

```bash
# Status endpoint also includes routing_mode
curl -H "X-API-Key: your-key" http://127.0.0.1:8080/api/v1/status
```

## Changing Routing Mode

### From the Web UI

The **Mode** control under **Clients → Endpoint & mode** is a switcher. Its
**Surface** tab lists the routing modes with what each costs an agent and which
dedicated endpoint always serves it (`auto` has none). While `auto` is served, the
tab also shows the [latest decision](#in-the-web-ui-and-the-macos-app). Its
**Schema detail** tab holds the two serialization axes (`tool_response_mode` and
`direct_tool_response_mode`), which apply immediately.

Picking a routing mode saves it and marks it **pending**: the control keeps naming
the mode `/mcp` is still serving, and the panel says which mode the next start will
adopt — plus the dedicated endpoint that already serves it, if you would
rather point your client there than restart. **Cancel — keep &lt;mode&gt;** reverts a
pending choice.

The same three fields and `context_budget_tokens` also live in **Settings → General**.

### From the config file

1. Edit `~/.mcpproxy/mcp_config.json`:
   ```json
   {
     "routing_mode": "direct"
   }
   ```

2. Restart MCPProxy:
   ```bash
   pkill mcpproxy
   mcpproxy serve
   ```

The routing mode is applied at startup and determines which MCP server instance handles the default `/mcp` endpoint. Dedicated endpoints (`/mcp/all`, `/mcp/code`, `/mcp/call`) are always available regardless of the configured mode.

While the change is pending, the rest of the configuration keeps working
normally: settings that hot-reload — including both serialization axes — apply
immediately and leave the pending routing mode intact on disk. `mcpproxy status`
and `/api/v1/routing` keep reporting the mode `/mcp` is really serving.

## Tool Refresh

When upstream servers connect, disconnect, or update their tools:

- **Direct mode**: Tool list is automatically rebuilt. The AI client receives a `notifications/tools/list_changed` notification.
- **Code execution mode**: The tool catalog in the `code_execution` description is refreshed.
- **Retrieve tools mode**: The BM25 search index is updated.

## Idle Sessions

In every routing mode, an MCP session over HTTP ends 30 minutes after its last request completed. A session that sends nothing after `initialize` ends 30 minutes after it.

- A running tool call keeps its session open, however long it takes.
- An open `GET` stream does not keep a session open. It is closed when the session ends.
- A request that names a session ended this way gets HTTP `404`, and the client initializes again, as the MCP specification asks. `mcpproxy stdio` does this by itself, [with a few exceptions](../cli/stdio-command.md#output-shutdown-and-restarts).

Anything tied to the session, such as a profile chosen with `set_profile`, ends with it. The record of the session in the activity log stays.

## Security Considerations

- **Direct mode** exposes all tools upfront, which increases the initial token cost but simplifies the interaction. Use agent tokens with server restrictions to limit exposure.
- **Retrieve tools mode** is the most secure by default because AI agents only see tools matching their search query.
- **Code execution mode** is enabled by default since v0.66.0 and can be disabled with `enable_code_execution: false`. It runs code in a sandboxed JavaScript VM with no filesystem or network access.
- All modes respect server quarantine, tool-level quarantine, and agent token permissions.
