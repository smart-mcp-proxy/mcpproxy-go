---
id: upstream-resources
title: Upstream Resources
sidebar_label: Upstream Resources
sidebar_position: 15
description: Let MCP clients list and read the resources and resource templates of your upstream MCP servers through MCPProxy, under server-namespaced addresses, with quarantine, agent-token and profile reach, output policy, a size limit and an activity record. Off by default.
keywords: [resources, resource templates, resources/list, resources/read, resources/templates/list, notifications/resources/list_changed, aggregate_upstream_resources, expose_resources, resource_read, mcpproxy://upstream, /mcp/s]
---

# Upstream Resources

MCP servers can offer **resources**: data a client reads by address, such as a file, a document or a database row. A server lists concrete resources and **resource templates** (address patterns such as `file:///{+path}`), and serves the content of one address on request. Clients show resources in an "attach" picker.

With this feature on, MCPProxy lists the resources and templates of your upstream servers on its own MCP endpoint and reads them for the client.

## Turn it on

```json
{
  "aggregate_upstream_resources": true
}
```

The setting is off by default and takes effect without a restart. With it off, MCPProxy's handshake and every `resources/*` answer are exactly as before.

To leave one server out, set `expose_resources: false` on it:

```json
{ "name": "big-files", "url": "https://example.com/mcp", "expose_resources": false }
```

A server contributes only while it is enabled, not quarantined, connected, and announces the resources capability.

## Addresses

On `/mcp` (every routing mode: `/mcp`, `/mcp/all`, `/mcp/call`, `/mcp/code`), each upstream address is shown as

```text
mcpproxy://upstream/<server>/<original-uri>
```

| Server | Upstream URI | Address in MCPProxy |
|--------|--------------|---------------------|
| `docs` | `file:///guide.md` | `mcpproxy://upstream/docs/file:///guide.md` |
| `my server` | `db://t/1` | `mcpproxy://upstream/my%20server/db://t/1` |
| `docs` | template `file:///{+path}` | `mcpproxy://upstream/docs/file:///{+path}` |

The server name is percent-encoded (every byte other than letters, digits, `-`, `.`, `_`, `~`); the upstream URI follows unchanged. Two servers that use the same URI therefore get two different addresses. A template keeps working: filling the MCPProxy template gives the prefix followed by what the upstream template gives, and MCPProxy reads exactly that upstream address.

The contents of a read carry the address the client used.

### On a single-server endpoint

On `/mcp/s/<server>` (one upstream server, as if the client were connected to it directly) the server's resources and templates keep their original URIs, for example `file:///guide.md`, and only that server's resources are listed and read. The same checks apply as on `/mcp`. A server that serves skills stays as it is there: its approved skill files are answered by the [native skills surface](skills.md#native-skills) and none of its other resources are listed or read.

## Who sees what

A caller sees and reads a server's resources only when it may reach that server's tools:

- quarantined and disabled servers contribute nothing, and a read of one of their addresses is refused;
- an [agent token](agent-tokens.md) sees only the servers it is scoped to (and, when pinned, the servers of its profile);
- a request with a [profile](profiles.md) sees only the servers in that profile.

The check runs on every read, not only on the list. A refused read gets the same "resource not found" answer as an address that does not exist, and nothing is sent upstream.

## Skills stay behind their approval

Skill files ([Skills over MCP](skills.md)) are also resources on many servers. They are never listed or read through this feature. A server that announces the skills extension contributes no resources and no templates at all, whether or not [`enable_skills`](skills.md) is on: its skills reach agents only through their own approval, and its other resources are not aggregated in this release. The same holds for a server that announced skills before and has stopped: mcpproxy records it during the handshake in which the server announced the extension, whether or not skills are on, and asks such a server for no listing at all. Removing the server clears that memory. On every other server, addresses in the `skill://` namespace and templates that could produce one are left out.

## Checks on the content

- **Metadata scan**: a resource or template whose name, title or description trips the tool-poisoning scanner at the "dangerous" level is withheld and cannot be read.
- **Output policy**: resource text goes through [output sanitisation](output-sanitisation.md) as untrusted upstream output (redact, strip, spotlight, block), as tool responses do. A binary item whose bytes are text is treated as text, whatever MIME type it declares; real binary content is passed unchanged.
- **Size limit**: a read larger than 8 MiB (the upstream JSON response) is refused. On streamable HTTP MCPProxy stops reading at the limit; on stdio and SSE the result is measured after it arrives. Listing is bounded too: 50 pages, 500 resources and 100 templates per server, 4 MiB per page on streamable HTTP. A server whose resource or template listing hits one of these limits (or fails) contributes nothing until a later listing is whole, because a withheld entry past the cut could otherwise leave its address readable; MCPProxy logs a warning naming the server. A server that has no `resources/templates/list` method simply has no templates.
- **Addresses that cannot be namespaced** (an upstream URI with an IPv6 authority such as `https://[::1]/doc`, spaces or non-ASCII bytes) are not shown.
- **Sensitive-data detection** runs on the recorded response, as for tool calls.

## Template argument completion

MCP clients can ask for suggestions while a user fills in a template (`completion/complete`). MCPProxy passes the request to the server that owns the template, under the template's own pattern.

- Template arguments are completed only if `aggregate_upstream_resources` was on when MCPProxy started. If you turn it on while MCPProxy is running, templates appear at once, but their completion needs a restart. Turning it off works at once.
- The caller must be able to read through the template. A hidden, withheld or unknown template gives one "not found" error, and the server is not asked. A disconnected server counts as not found, as for a read.
- The answer is an empty list when the server does not support completion or the template has no such argument.
- [Output sanitisation](output-sanitisation.md) applies. A suggestion that the policy would redact or strip is left out instead of changed, and `block` refuses the whole answer. Suggestions are not wrapped in the untrusted-content markers.
- One answer carries at most 100 suggestions of up to 4 KiB each. A server has 10 seconds to answer.
- Clients may ask on every keystroke, so MCPProxy writes an activity row only when the policy withheld something.

A suggestion is only a value: the read of the filled-in address is checked as usual, so a server can suggest a value whose address is then refused. The `/mcp/s/<server>` endpoints and the remote address do not offer completion.

## Change notifications

MCPProxy announces `listChanged` in the resources capability. When the resources an MCP client sees change, the client gets one `notifications/resources/list_changed` and can list again. This happens when:

- an upstream server sends `notifications/resources/list_changed` (MCPProxy waits one second for more, then lists again);
- a server connects, disconnects, is quarantined, approved, enabled or disabled, its session is re-established, or the configuration is reloaded (switching the feature off included).

Only a client that has listed resources or templates is told, and only when what that client may see changed: a change on a server outside an agent token's reach sends that token's client nothing. Before each notification MCPProxy checks that the credential the client listed with is still valid (for example that an agent token was not revoked or regenerated); a client whose credential is gone is not told any more. A client signed in with a server-edition user session is not sent change notifications; it can still list.

For a streamable HTTP upstream to deliver its notifications, MCPProxy keeps its notification stream (`GET`) open when the server announces `resources.listChanged` or `resources.subscribe`, also with the feature off, so switching the feature on needs no reconnect.

## Subscriptions

A client can subscribe to one resource and be told when it changes (`resources/subscribe`, `resources/unsubscribe`, `notifications/resources/updated`). The client uses the address it lists: the `mcpproxy://upstream/…` form, or the original URI on `/mcp/s/<server>`. MCPProxy announces `resources.subscribe` while the feature is on.

**Who may subscribe.** Exactly the callers who may read that resource. A subscription passes the same checks as a read, and a refusal gives the same "not found" answer. The server must also announce `resources.subscribe` itself; otherwise the request is refused as not supported.

**When an update arrives.** The checks run again for each subscriber before it is told, with its credential validated afresh. A client that may no longer read the resource is unsubscribed and told nothing.

**One session, one credential.** While the feature is on, a session belongs to the credential that initialized it. A request that names the session under another credential gets `404 Session not found`, because the session's stream carries its owner's resource addresses. A client whose key changed initializes again.

**When a subscription ends.**

- The client unsubscribes, or its session ends. A closed notification stream does not end the session: the client can open it again. A session with no requests for 30 minutes ends, and its subscriptions with it, even while its stream is open.
- The server is quarantined, disabled, removed or opted out, or the feature is switched off.
- The credential is revoked or loses reach. The client is told nothing from that moment; the subscription itself is removed at the next update or within 30 seconds.

**When the server reconnects.** Subscriptions are kept. MCPProxy lists the server's resources again, repeats the checks for each subscriber, and then subscribes on the new connection. Updates the server would have sent in between are lost, so a client that must not miss a change should read the resource again after a `list_changed` or after a gap.

All clients share one upstream subscription per resource. A session can hold up to 256 subscriptions, and an address can be up to 8 KiB long.

Subscriptions are not available over stdio (`mcpproxy serve` used directly as a stdio server) or on the remote MCP address; neither announces them. A client signed in with a server-edition user session cannot subscribe, because its credential cannot be checked again later.

## Activity log

Every read records one `resource_read` row with the server, the upstream URI, the address the client used, the outcome, the duration, the content size, the number of items and their MIME types:

```bash
mcpproxy activity list --type resource_read
```

A read blocked by the output policy also records a `policy_decision` row with the same request id. Listing resources records nothing.

## Not yet

- Subscriptions in the `2026-07-28` protocol era (`subscriptions/listen`). MCPProxy's MCP endpoints do not accept that era yet.
- Rewriting resource links inside tool results.
