---
id: agent-instructions
title: Agent Instructions (CLAUDE.md / AGENTS.md)
sidebar_label: Agent Instructions
sidebar_position: 13
description: Help Claude Code, Codex and other agents find the tools behind mcpproxy instead of falling back to shell CLIs — what the proxy tells each client automatically, and a snippet for CLAUDE.md / AGENTS.md
keywords: [agents, claude code, codex, AGENTS.md, CLAUDE.md, retrieve_tools, instructions, tool search]
---

# Agent Instructions

With the default `retrieve_tools` [routing mode](/features/routing-modes), an agent
connected to mcpproxy sees only a few built-in tools (`retrieve_tools`,
`call_tool_read`/`write`/`destructive`, …). It does **not** see `github:create_issue`
or `jira:search` in its tool list. This keeps the context small, but an agent that
doesn't know where the tools are may decide that GitHub is unavailable and reach
for the `gh` CLI, `curl` or a raw API.

This is more likely in clients that defer MCP tools behind their own keyword
search, like Claude Code's tool search. There the model sees only
`mcp__mcpproxy__retrieve_tools` and searches for "github". If nothing mentions
GitHub, it gives up.

## What mcpproxy tells every client automatically

Each connection gets guidance built for **that caller**:

- **Initialize instructions** (also on the 2026 `server/discover` handshake).
  - They state that upstream tools are reachable only through the proxy.
  - They say to search with `retrieve_tools` before using a shell CLI or HTTP API.
  - They end with a **YOUR ACCESS** block that lists:
    - the active profile;
    - the connected upstream servers this caller can use;
    - the operations it may perform;
    - the built-ins its profile hides.
- **`retrieve_tools` description.** It ends with
  `CONNECTED SERVERS searchable here: github, jira, …`, so a client-side tool
  search for "github" lands on `retrieve_tools`.
- **Upstream servers' own instructions.** See below.

Example for an agent token limited to `github` with `read` + `write` permissions:

```text
YOUR ACCESS (this connection): Connected upstream servers you can use: github.
Their tools are found with 'retrieve_tools' (e.g. query '<server> <task>').
Allowed operations: read, write — destructive tool calls will be refused (individual tools may also be restricted).
```

Everything in this block is derived from the same checks the proxy applies when
a tool is called, so it stays in sync with what the caller can actually do:

| Source | Effect on the text |
|--------|--------------------|
| [Profile](/features/profiles) (URL, pin, binding, `set_profile`) | Only the profile's servers are listed. Its `max_tier` caps "Allowed operations"; when the profile has `tools.allow` rules the text notes that explicitly allowed tools are exempt. The `anonymous_profile` name is never shown. `code_execution` and management tools are reported as unavailable when the profile hides them. |
| [Agent token](/features/agent-tokens) | Only the token's `allowed_servers` are listed. Its permission set (`read`/`write`/`destructive`) sets "Allowed operations". |
| Server state | Only enabled, non-quarantined, **connected** servers are listed. The list is capped at 30 names. |

A caller never sees the name of a server outside its scope. When the set of
connected servers changes, mcpproxy sends `notifications/tools/list_changed` so
clients re-list and pick up the new `retrieve_tools` description.

:::note
Initialize instructions are read once per connection, and `set_profile` does not
push `tools/list_changed`, so after a mid-session switch the client keeps the text
it already holds until it re-lists or reconnects. `retrieve_tools` results and
tool calls always follow the new profile.
:::

### Which servers are not usable now

When a server the caller can reach is not usable, every `retrieve_tools` answer
says so, before the tools it found:

```json
{
  "unavailable_servers": [
    {
      "server": "jira",
      "status": "sign_in_required",
      "message": "Ask the user to sign in to this server in MCPProxy."
    }
  ]
}
```

| Status | Meaning |
|---|---|
| `connecting` | Still connecting, or its tools are not searchable yet. Worth a retry in a few seconds |
| `sign_in_required` | The user has to sign in |
| `needs_review` | The server is quarantined until the user approves it |
| `needs_secret` | A secret the server needs is missing |
| `needs_config` | The server's configuration has to be fixed |
| `error` | The server does not work |
| `disabled` | The user turned the server off |

- The list covers only servers in the caller's profile and agent-token scope.
  With the `server` argument it covers only that server.
- Servers the user can fix come first. At most 20 are listed;
  `unavailable_servers_more` counts the rest.
- The messages are fixed text. An upstream's own error is never passed on.
- When nothing was found, `usage_instructions` starts by telling the agent to
  report the status instead of rephrasing the query.
- When every server is ready, the answer is the same as without this feature.

Where a client lists the upstream tools themselves (`/mcp/all`,
`routing_mode: direct`, the direct surfaces of `auto`, and `/mcp/s/<server>`),
the first page of `tools/list` carries the same entries in the result's `_meta`,
as `app.mcpproxy/unavailable_servers` and
`app.mcpproxy/unavailable_servers_more`. The `tools` array does not change.
There a `set_profile` choice does not change which servers are covered, as it
does not change the listing. Clients that ignore `_meta` do not see the entries.
`auto` routing reserves room for them instead of counting the list as it is.
While both switches above are on, each direct surface is judged against
`context_budget_tokens` minus 40 tokens for every server in the caller's
reach, up to 20. The reserve depends on how many servers there are, not on how
many are down, so an outage does not change the surface. The search surface has
no such list, so it keeps the full budget. With either switch off, nothing is
reserved.

The reserve is an estimate, not a limit. An entry takes about 40 tokens with a
typical server name and more with a long one, so a page with the list can still
be over the budget. The [10% band](routing-modes.md#when-the-choice-changes)
applies to the reduced budget too: a surface that fitted before is kept until it
is more than 10% over it, which can also be slightly over the full budget.

`describe_tool` gives the same reason for a tool on such a server, instead of
"not found":

```json
{
  "id": "jira:create_issue",
  "error": "server_unavailable",
  "status": "error",
  "remediation": "This server is not working. Ask the user to check it in MCPProxy."
}
```

Every other tool name on that server that the caller's profile allows gets the
same answer, so it does not say whether the tool exists. A server that is
connected but not fully usable (one tool asked for a sign-in, for example) still
returns the definitions it can. A tool that the caller's profile excludes stays
"not found". Under a profile with an operation limit (`max_tier`) or with
`unannotated: deny`, this includes every tool that MCPProxy does not know yet,
such as all tools of a server that has not connected since the start. This applies to the default endpoint and to
`/mcp/s/<server>`, not to `/mcp/all` and not to `check: true`.

A disabled server stays on the list. If you keep many of them, each search costs
a few hundred extra tokens: give the client a profile without those servers, or
set `"agent_server_outcomes": false`
([Configuration](/configuration/config-file#tool-discovery-settings)).

### Turning server names off

Set `"advertise_upstream_servers": false` to keep server names out of client
context. You might want this if your LLM provider must not see your internal
server names. `unavailable_servers` is then left out as well. The operation limits and the "use `retrieve_tools` first"
guidance stay. See [Configuration](/configuration/config-file#tool-discovery-settings).

Custom [`instructions`](/configuration/config-file#tool-discovery-settings) replace the built-in
guidance and are sent verbatim to every caller. The per-caller **YOUR ACCESS**
block is still appended.

## Upstream servers' instructions

Many MCP servers send `instructions` in their `initialize` response: which tool
to use for what, how slow they are, how to read their errors. Every endpoint
except [`/mcp/s/<server>`](./single-server-endpoints.md) gives the client
mcpproxy's instructions instead, so mcpproxy passes the upstreams' text along
next to their tools. A `retrieve_tools` or `describe_tool` result that includes
tools from a server with approved instructions carries them in
`server_instructions`, keyed by server name:

```json
{
  "tools": [{ "name": "ssoxy:search_products", "...": "..." }],
  "server_instructions": {
    "ssoxy": "Web tools that load pages in a real browser... compare products across stores with `search_products`..."
  }
}
```

Only the **approved copy** is passed on, the same one
[`/mcp/s/<server>`](./single-server-endpoints.md#security) sends: instructions are
reviewed like tools (see [Server instructions are reviewed](./security-quarantine.md#server-instructions)).
A held, blocked or withheld text, a disabled or quarantined server, and a server
with `upstream_instructions: "off"` add nothing. An agent token gets the text
only for servers it may reach.

To save tokens, `retrieve_tools` sends each server's approved copy once per MCP
session; a newly approved copy is sent again. A client without a session
(stateless HTTP, no `Mcp-Session-Id`) gets it in every result. `describe_tool`
always includes it. When a `retrieve_tools` response would go over
[`tool_response_limit`](/configuration/config-file), the instructions are left
out so the tools fit, and the next result in the session offers them again.
`/mcp/code` applies no response limit to `retrieve_tools`, so there they are
always included.

`/mcp/all` lists upstream tools directly, so there the text arrives only when
the agent calls `describe_tool`.

They are not added to the `initialize` instructions: clients cap that text
(Claude Code cuts each server's instructions at 4,096 characters), and the
YOUR ACCESS block at its end would be cut first.

## Add a snippet to CLAUDE.md / AGENTS.md

Clients don't always weigh MCP server instructions heavily. A line in the
agent's own memory file is the most reliable nudge. Paste this into:

| Client | File |
|--------|------|
| Claude Code | `~/.claude/CLAUDE.md` (all projects) or `CLAUDE.md` in the repo |
| Codex, opencode, ZCode, Gemini CLI and other AGENTS.md readers | `~/.codex/AGENTS.md` (Codex, global) or `AGENTS.md` in the repo |
| Cursor | `.cursor/rules/mcpproxy.mdc` |

```markdown
## MCP tools via mcpproxy

External services (GitHub, Jira, Slack, databases, cloud APIs, …) are available
as MCP tools through the `mcpproxy` MCP server. Its tools are NOT listed
individually.

- Before using a shell CLI (`gh`, `aws`, `kubectl`, `curl`, …) or a raw HTTP API
  for an external service, call `mcpproxy` `retrieve_tools` with the task and
  the service name (e.g. "create github issue").
- Call the tool it returns via the `call_tool_*` variant named in `call_with`.
- If nothing relevant comes back, retry with different wording or just the
  service name before concluding the tool does not exist.
- Use `upstream_servers` (operation `list`) to see which servers are connected.
- For a task that needs know-how (a workflow, a file format, a service's
  conventions), call `retrieve_skills` with the task; load the best match with
  `load_skill`. Only offered when skills are turned on in mcpproxy.
```

The CLI prints the same snippet, with the workflow adjusted to your configured
`routing_mode` (direct and code_execution modes expose different built-ins) and
optionally your currently connected servers. Use `>>` to append to the file, not overwrite it:

```bash
mcpproxy agent-instructions >> AGENTS.md
```

```bash
mcpproxy agent-instructions --with-servers >> ~/.claude/CLAUDE.md
```

## Alternatives

- **List every tool directly.** Point the client at `/mcp/all`, or set
  `routing_mode: direct`. Each upstream tool then appears under its own
  `server__tool` name. Clients with their own tool search (Claude Code) handle
  large lists well this way. Others pay the context cost. See
  [Routing Modes](/features/routing-modes) and
  [Schema-Deferred Direct Mode](/features/schema-deferred-direct-mode).
- **Narrow the scope.** A [profile](/features/profiles) URL such as
  `/mcp/p/work` gives the agent a shorter, more relevant server list.
