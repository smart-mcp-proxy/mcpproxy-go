# Data Model: Upstream Resources

No new persistent buckets. In-memory state lives in `MCPProxyServer`; one new activity type is stored in the existing activity bucket.

## Config

| Field | Where | Type | Default | Notes |
|-------|-------|------|---------|-------|
| `aggregate_upstream_resources` | `Config` | bool | `false` | Hot-reloadable. |
| `expose_resources` | `ServerConfig` | `*bool` | absent | Absent = include when the server announces `resources`; `false` = exclude. Patch semantics as `expose_prompts`. |

## ServerResource (upstream manager output)

| Field | Type | Notes |
|-------|------|-------|
| `Server` | string | Canonical server name. |
| `Resource` | `mcp.Resource` | As the upstream sent it (URI original). |

`ServerResourceTemplate` is the same with `mcp.ResourceTemplate`.

## Aggregated snapshot (server side, one generation)

| Field | Type | Notes |
|-------|------|-------|
| `exact` | `map[server]set[originalURI]` | Registered exact resources. A server contributes anything only when both of its listings are whole and from one stamp. |
| `complete` | `set[server]` | Those servers (an extra result item need not be listed). |
| `templates` | `map[server]map[upstreamPattern]URITemplate` | Published templates. |
| `prefixedTemplates` | `map[namespacedPattern]server` | The same, as listed, with the owner. |
| `entries` / `templateEntries` | `map[namespacedAddress]Resource` / `map[namespacedPattern]ResourceTemplate` | The generation's own list entries; a list result is answered with these. |
| `stamp` | `map[server]ResourceStamp` | Client, connection epoch and session generation the listings were read from; nothing is offered once the server is on another, and a read that finds it so asks for a rebuild. |
| `withheld` | `map[server]set[originalURI]` | Dropped by the metadata scan; any read of one of these is refused. |
| `withheldTemplates` | `map[server][]URITemplate` | Templates dropped by the scan; any address one matches is refused. |
| `fingerprint` | string | PR-2: hash of the sorted proxied set, to notify only on change. |

Published under one mutex before the SDK `SetResources` / `SetResourceTemplates` calls; every list and read (a handler of an earlier generation included) is checked against the generation published when it runs.

## ResourceInventory (manager output, one method)

| Field | Type | Notes |
|-------|------|-------|
| `Resources` / `Templates` | `[]ServerResource` / `[]ServerResourceTemplate` | Kept entries. |
| `Complete` | `set[server]` | Listing whole: no failure, no page/item/byte limit, no total cap. |
| `Listed` | `set[server]` | Listing succeeded, complete or not. |
| `Stamp` | `map[server]ResourceStamp` | What each listing was read from (client, epoch, session generation). |

## Activity row `resource_read`

| Field | Source |
|-------|--------|
| `type` | `resource_read` |
| `server_name` | owning server |
| `tool_name` | empty (not a tool) |
| `status` | `success` / `error` / `blocked` |
| `error_message` | on error |
| `duration_ms` | upstream round trip + policy |
| `request_id` | correlation id shared with a companion `policy_decision` |
| `session_id`, attribution | as tool calls (caller, profile, work session) |
| `metadata.uri` | original upstream URI |
| `metadata.proxied_uri` | address the client used |
| `metadata.content_bytes` | sum of text bytes + blob encoded bytes |
| `metadata.content_count` | number of content items |
| `metadata.mime_types` | distinct MIME types |
| `response` | result body under the tool-call truncation and detection rules |

Validation: exactly one row per read that was sent to the upstream (body-free when a check after the send refused it; none for a read refused before it was sent); not counted by `AttemptRoleOf`; a blocking policy decision of the same read is its companion and not counted either.

## Upstream subscription (PR-3)

| Field | Type | Notes |
|-------|------|-------|
| key | `(server, originalURI)` | One upstream subscription. |
| listeners | set of listener identities (route, principal, session) → proxied address | Refcount; release on last unsubscribe or session end. The same session id on another route or under another credential is another listener. |
| state | `pending` / `active` / `failed` | Re-established on upstream reconnect. |
