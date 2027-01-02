---
id: search-discovery
title: Tool Search & Discovery
sidebar_label: Search & Discovery
sidebar_position: 5
description: Intelligent tool discovery using BM25 search across all MCP servers
keywords: [search, discovery, bm25, tools, index]
---

# Tool Search & Discovery

MCPProxy provides intelligent tool discovery using BM25 full-text search across all connected MCP servers.

## Overview

When you have multiple MCP servers with dozens or hundreds of tools, finding the right tool becomes challenging. MCPProxy indexes all tools and provides fast, relevant search results.

## How It Works

### Indexing

1. MCPProxy connects to upstream servers
2. Retrieves tool metadata (name, description, parameters)
3. Indexes tools using Bleve full-text search engine
4. Updates index when servers reconnect or tools change

### Search Algorithm

MCPProxy uses **BM25** (Best Matching 25) ranking:

- Considers term frequency in tool descriptions
- Accounts for document length
- Ranks results by relevance score
- Matches underscore-delimited tool-name segments: a bare query like `issue` finds `create_issue` (3+ letters/digits, added only when no exact tool-name match exists)

## Using Search

### Via MCP Protocol

Use the `retrieve_tools` built-in tool:

```json
{
  "query": "create github issue",
  "limit": 5
}
```

Response:

```json
{
  "tools": [
    {
      "name": "github:create_issue",
      "server": "github-server",
      "description": "Create a new issue in a GitHub repository",
      "score": 0.89
    },
    {
      "name": "gitlab:create_issue",
      "server": "gitlab-server",
      "description": "Create an issue in GitLab",
      "score": 0.72
    }
  ]
}
```

When a server in the results has approved instructions (the text it sent in its
`initialize` response, reviewed like its tools), the first response in an MCP
session that includes its tools also carries them in `server_instructions`,
keyed by server name.
See [Agent Instructions](./agent-instructions.md#upstream-servers-instructions).

### Via REST API

```bash
curl -H "X-API-Key: your-key" \
  "http://127.0.0.1:8080/api/v1/tools?q=create%20file&limit=10"
```

### Via Web UI

1. Open the dashboard
2. Use the search box in the header
3. Type keywords to find tools
4. Click a tool to see details

## Configuration

### Search Settings

```json
{
  "tools_limit": 15
}
```

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `tools_limit` | integer | `15` | Maximum results per query |

### Response detail — `tool_response_mode` {#tool-response-mode}

Controls only how each `retrieve_tools` result is *serialized*. It never changes
the query, the ranking, or which tools are found.

```json
{
  "tool_response_mode": "compact"
}
```

| Option | Type | Default | Values | Description |
|--------|------|---------|--------|-------------|
| `tool_response_mode` | string | `"full"` | `full`, `compact` | `full` returns each result with its complete `inputSchema` (pre-Spec-085 behaviour). `compact` returns a one-line signature instead: per entry `id`, `score`, `sig`, a first-sentence `desc`, a `lossy` flag and the same `call_with` route as full mode, plus one top-level `hint`. An empty value means `full`. |

- **Compact signatures**: `*` marks a required parameter (never elided), `~`
  marks a lossy collapse (nested objects, long enums), and short enums/defaults
  are inlined — e.g. `(origin*:str, ttl:int=3600)`.
- **Recovering a full schema**: in compact mode agents call `describe_tool` with
  a batch of 1–5 `server:tool` ids. Same visibility rules as search.
- **Per-call override**: the `detail` parameter on `retrieve_tools`
  (`compact` | `full`) overrides the configured mode for that one call.
- **Where to set it**: Settings → General → "Detail in tool-search results", in
  both the Web UI and the macOS tray. Also `MCPPROXY_TOOL_RESPONSE_MODE`, the
  `--tool-response-mode` serve flag, or the config key directly.
- **Hot-reload**: applies on the next call — no restart.

This axis governs the `retrieve_tools` surface only. The **direct** enumeration
surface has its own, separate axis, `direct_tool_response_mode` — see
[Schema-Deferred Direct Mode](schema-deferred-direct-mode.md). Setting one never
moves the other, and combining them is legal.

### Tool listing fields {#tool-listing-fields}

Newer MCP servers list tools with more than a name, a description and schemas.
MCPProxy keeps these fields and passes them on:

| Field | Direct surface, `/mcp/s/<server>` | `retrieve_tools` (full), code execution | `describe_tool` | REST |
|-------|------|------|------|------|
| `title` | yes | yes | yes | yes |
| `annotations.title` | yes | yes | yes | yes |
| `icons` | yes | no | no | yes |
| `defer_loading` | yes | no | yes | yes |
| `_meta` | yes | no | no | administrators (`meta`) |
| `execution.taskSupport` | no | no | `task_support` | `task_support` |

Compact `retrieve_tools` results are unchanged: they carry none of these.

- **Titles are reviewed.** Only an approved title is sent. An unreviewed or
  changed one is left out and the tool stays callable. See
  [Tool titles are reviewed](security-quarantine.md#tool-titles). In
  `retrieve_tools` and `describe_tool`, `title` is the top-level title, or
  `annotations.title` when the server sets no top-level one.
- **Icons are not reviewed and never fetched by MCPProxy.** It checks their
  form and passes the address on. A client that loads an `https` icon contacts
  that host itself, as it would when connected to the server directly.
- **`_meta` is not reviewed.** MCP defines it as data for the client, not for
  the model. MCPProxy removes the keys it writes itself, such as
  `anthropic/maxResultSizeChars`, and keeps the rest.
- **`defer_loading` is a hint to the client.** A client that honours it loads
  those tools only when needed. It changes nothing in MCPProxy: search, ranking,
  profiles and tool limits treat such a tool like any other. It is separate from
  the deferral a client does by itself, see
  [Clients that defer MCP tools](clients-that-defer-tools.md).
- **`task_support: required`** means the tool must run as an MCP task, which
  MCPProxy does not support yet. A call is still forwarded as a normal call, and
  the server's error is returned.

**Limits.** A title has at most 256 characters. A tool keeps up to 8 icons, 32
KiB for each embedded image and 64 KiB in total, and up to 16 KiB of `_meta`.
Icons and `_meta` of one server together are limited to 2 MiB. What is over a
limit is left out, and administrators see the reason in the
[REST API](../api/rest-api.md).

A change to any of these fields never holds a tool for review. Clients of the
direct surface are told to list the tools again when something in their list
changed.

### Index Location

The search index is stored at:

```
~/.mcpproxy/index.bleve/
```

## Search Tips

### Effective Queries

| Query | Finds |
|-------|-------|
| `create file` | Tools for creating files |
| `github issue` | GitHub-specific issue tools |
| `read json` | Tools that read JSON data |
| `sql query database` | Database query tools |

### Query Syntax

- **Multiple words**: Matched as AND (all words must appear)
- **Quoted phrases**: Exact phrase match (`"create issue"`)
- **Server prefix**: Filter by server (`github:create`)

## Index Management

### Manual Rebuild

If the search index becomes corrupted or out of sync:

```bash
# Stop MCPProxy
pkill mcpproxy

# Remove index
rm -rf ~/.mcpproxy/index.bleve

# Restart - index rebuilds automatically
mcpproxy serve
```

### Index Statistics

Check index status:

```bash
mcpproxy doctor
# Shows indexed tool count
```

## Automatic Tool Discovery

### Real-Time Updates via Notifications

MCPProxy supports the MCP `notifications/tools/list_changed` notification protocol. When an upstream MCP server updates its available tools (adds, removes, or modifies), it can send a notification to trigger automatic re-indexing:

1. **Server Support**: Servers that advertise `capabilities.tools.listChanged: true` send notifications when their tools change
2. **Automatic Re-indexing**: MCPProxy receives the notification and triggers `DiscoverAndIndexToolsForServer()` within seconds
3. **No Polling Delay**: A notification-triggered refresh does not have to wait for the periodic discovery sweep

For a streamable HTTP upstream that advertises `tools.listChanged`, MCPProxy keeps
one `GET` stream open, which is the only channel such a server has for a
notification sent outside a request. An upstream that does not advertise
`tools.listChanged`, or that refuses the `GET`, gets no held connection and falls
back to polling. See [Tool Change Notifications](../api/mcp-protocol.md#tool-change-notifications).

### Fallback Behavior

For servers that don't support tool change notifications:
- MCPProxy polls for tool changes every 5 minutes by default. The global or per-server `tool_discovery_interval` setting changes this cadence; `0s` disables the periodic sweep. Connection-time discovery and supported `notifications/tools/list_changed` refreshes still run.
- Manual refresh available via Web UI or `mcpproxy upstream restart`

### Logs

When notifications are received:
- `INFO`: "Received tools/list_changed notification from server: {name}"
- `DEBUG`: "Server supports tool change notifications - registered handler"
- `DEBUG`: "Tool discovery triggered by notification"

## Performance

### Index Updates

- **Incremental**: Only changed tools are re-indexed
- **Hash-based**: Tool content hash determines changes
- **Non-blocking**: Indexing runs in background
- **Reactive**: Servers with notification support trigger immediate updates

### Search Speed

- Typical queries: < 10ms
- Large indexes (1000+ tools): < 50ms
- Results are cached for repeated queries

## Troubleshooting

### No Results

1. Verify servers are connected:
   ```bash
   mcpproxy upstream list
   ```

2. Check tool count:
   ```bash
   mcpproxy tools list
   ```

3. Rebuild index if needed

### Stale Results

If search results don't reflect current tools:

1. Restart the problematic server:
   ```bash
   mcpproxy upstream restart server-name
   ```

2. Wait for re-indexing (check logs)

### Index Corruption

```bash
# Remove and rebuild
rm -rf ~/.mcpproxy/index.bleve
mcpproxy serve
```

## Integration with AI Clients

AI clients typically use MCPProxy's search in two ways:

1. **Direct Tool Call**: AI calls `retrieve_tools` to find relevant tools
2. **Automatic Discovery**: MCPProxy returns matching tools based on the task context

The `tools_limit` setting controls how many tools are suggested to the AI, balancing between:
- More tools = better coverage but higher token usage
- Fewer tools = faster responses but may miss relevant tools
