# Implementation Plan: Upstream Resources

**Branch**: `139-upstream-resources` | **Date**: 2026-11-28 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `/specs/139-upstream-resources/spec.md`

## Summary

Aggregate upstream MCP resources and resource templates into mcpproxy's client-facing MCP servers, under server-namespaced addresses `mcpproxy://upstream/<encoded-server>/<original-uri>`, and proxy `resources/read` with the same reach gates, output policy, size bound and activity record tool responses get. The design copies the aggregated-prompts path (Spec 100 / F-series findings): a refresh builds one snapshot from the upstream manager, registers it on every routing-mode server with handlers that know their server by construction, an after-list hook filters the list per caller, and every handler re-checks reach at read time. Skill files are excluded so Spec 125's approval stays the only way to them. PR-2 adds `list_changed` forwarding and `/mcp/s/<server>`; PR-3 adds subscriptions.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: mark3labs/mcp-go v1.6.0 (resources, templates, hooks), zap, existing `internal/security/scanner`, `internal/transport` response limit. **No new dependencies.**
**Storage**: BBolt activity log only (new activity type `resource_read`); no new buckets.
**Testing**: `go test -race` unit tests in `internal/upstream/...`, `internal/server/...`, `internal/config/...`; an in-process mcp-go fixture upstream serving resources/templates (the pattern of `mcp_prompt_scope_test.go`); `./scripts/test-api-e2e.sh`.
**Target Platform**: personal and server editions (shared code; no `//go:build server` part).
**Project Type**: single Go backend + small Web UI filter constant.
**Performance Goals**: refresh off the request path; read adds one map lookup + one gate check before dispatch.
**Constraints**: feature off by default; byte-identical behaviour when off (SC-002); bounded memory per read (8 MiB + margin).
**Scale/Scope**: caps 500 resources / 100 templates per server, 2,000 / 500 total.

## Constitution Check

| Principle | Status | Notes |
|-----------|--------|-------|
| I. Performance at Scale | Pass | Listing is a snapshot rebuilt off the request path, bounded by page and item caps; reads are bounded. |
| II. Actor-Based Concurrency | Pass | Refresh is serialised by one mutex like `RefreshPrompts`; no new goroutines in PR-1 (PR-2's debounce uses the existing prompts debounce pattern). |
| III. Configuration-Driven | Pass | `aggregate_upstream_resources` (global, hot-reload) and `expose_resources` (per server), both in the config file, REST config and `upstream_servers` tool schema. |
| IV. Security by Default | Pass | Off by default; quarantine, reach, pin, profile gates at list and read; metadata TPA scan; output policy; size bound; activity row; skill exclusion. |
| V. TDD | Pass | Each task below starts with a failing test. |
| VI. Documentation Hygiene | Pass | `docs/features/upstream-resources.md`, `docs/configuration.md`, CLAUDE.md "Recent Changes" line (by hand, not by the agent-context script). |
| Upstream 3-layer design | Pass | core (`ListResources`/`ListResourceTemplates`/`ReadResource`), managed (pass-through + state), manager (aggregation + caps + gates). |
| Event-driven updates | Pass | Rebuild hooks onto the same `servers.changed` / config-reload events that already call `RefreshPrompts`. |

No violations; Complexity Tracking is empty.

## Project Structure

### Documentation (this feature)

```text
specs/139-upstream-resources/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── contracts/
│   ├── resource-address.md
│   └── activity-resource-read.md
├── checklists/requirements.md
└── tasks.md
```

### Source Code (PR-1; new files where possible, to stay clear of sibling work in `internal/server` and `internal/upstream`)

```text
internal/config/config.go                         # AggregateUpstreamResources, ExposeResources (+ merge.go patch, defaults)
internal/upstream/core/resources.go               # NEW: ListResources / ListResourceTemplates (paged, capped) / ReadResource (response-limited)
internal/upstream/core/client.go                  # exposeResources atomic + setter (beside exposePrompts)
internal/upstream/managed/resources.go            # NEW: pass-through + connection-state checks
internal/upstream/manager_resources.go            # NEW: aggregation snapshot, per-server/total caps, ReadResource gate (enabled, quarantined, opted out, connected; no reconnect-on-use)
internal/resourceaddr/resourceaddr.go             # NEW leaf: Encode/Decode/PrefixTemplate/IsSkillAddress (pure, fuzzed)
internal/server/mcp_resources.go                  # NEW: RefreshResources, registration on every routing-mode server, handlers, read path
internal/server/mcp_resources_scope.go            # NEW: after-list hooks (resources + templates), handler-side gate
internal/server/mcp_resources_output.go           # NEW: output policy over ReadResourceResult (text + textual-blob block check)
internal/server/mcp.go / mcp_routing.go           # capability option + hook registration + RefreshResources call sites (small edits)
internal/server/server.go                         # call RefreshResources next to the three RefreshPrompts call sites
internal/storage/activity_models.go               # ActivityTypeResourceRead
internal/runtime/event_bus.go (+ new file)        # EmitActivityResourceReadAttributed
internal/httpapi/activity.go, sse_scope.go        # accept the new type in filters/scoping
cmd/mcpproxy/activity_cmd*.go                     # --type help text
frontend/src/utils/activity.ts, types/api.ts      # type label + filter option
oas/swagger.yaml, oas/docs.go                     # activity type enum (make swagger)
docs/features/upstream-resources.md               # NEW
docs/configuration.md                             # two settings
```

**Structure Decision**: follow the prompts path file for file, but in new `*_resources*.go` files; the address codec is a pure leaf package so it can be fuzzed and reused by PR-2/PR-3 without importing `internal/server`.

## Design

### D1. Address codec (`internal/resourceaddr`)

`Prefix = "mcpproxy://upstream/"`. `Encode(server, uri) = Prefix + escape(server) + "/" + uri`, where `escape` percent-encodes every byte outside `A-Z a-z 0-9 - . _ ~` as `%XX` (uppercase). `Decode(addr)` requires the prefix, splits at the first `/` after it, unescapes the segment strictly (a `%` not followed by two hex digits fails; lowercase hex fails because re-encoding differs), checks `escape(decoded) == segment`, requires a non-empty remainder, and returns `(server, uri)`. `PrefixTemplate(server, pattern) = Prefix + escape(server) + "/" + pattern`. The prefix and the escaped segment contain no `{`, `}` so RFC 6570 expansion of the prefixed template equals prefix + expansion of the original. `IsSkillAddress(uri)` = `strings.HasPrefix(uri, "skill://")`. Fuzz: `Decode(Encode(s,u)) == (s,u)` for every `s` and non-empty `u`; `Decode` never panics.

### D2. Upstream layer

`core.Client.ListResources` and `ListResourceTemplates` share one pager (`listResourcePages`) and return `(items, complete, err)`: nil, true, nil when the server lacks `Capabilities.Resources`, is opted out with `expose_resources:false`, or announces the skills extension on its current session (`resourcesClient`, FR-017); driven page by page through `ListResourcesByPage` / `ListResourceTemplatesByPage` with 50 pages, the per-server item cap, a 4 MiB retained-metadata budget (each item measured as JSON) and a 4 MiB response limit per page (streamable HTTP); `complete` is false when any limit stopped the listing; a "method not found" answer to the first template page is a whole, empty template listing (`templatesUnsupported`). Serialised on SSE; `beginRequest` accounting, with eligibility re-checked after the waits. `core.Client.ReadResource(ctx, uri)` wraps `ctx` with `transport.WithResponseLimit(ctx, MaxResourceResponseBytes)` (8 MiB) so streamable HTTP stops at the cap; after the read, the result's encoded size is re-checked (stdio and legacy SSE share one stream and cannot be cut per request, the exposure tool results already have) and a typed `*ResourceTooLargeError` is returned over the cap. Right before sending (after the SSE lock and the session gate, and again on the retry after a session re-initialize, since the retry calls it again) it re-checks eligibility and runs the send check the context carries (`core.WithResourceSendCheck`: the proxy's whole gate); a refusal there returns `core.ErrResourceReadRefused` with nothing sent. The read is marked sent (`core.WithResourceSentRecorder`) once the SDK call returns, unless the error carries `dialgate.ErrNotSent` (joined to `ErrRetired` only where the gate refused before anything reached the network: a gated transport's `SendRequest`, a dial refused or cancelled by retirement), which is a refusal too; mid-write or mid-response retirement and every undecidable outcome count as sent. `managed.Client` asks nothing of a server that does not offer resources (so a refresh never starts session recovery on it), runs the send check before session recovery too, and marks the server unhealthy only on an error the transport raised (`*transport.Error` or dead-transport evidence): a JSON-RPC error the server answered with never counts, caller cancellations and deadlines never, ambiguous cancellations are probed. `upstream.Manager.ListResources/ListResourceTemplates` return a `ResourceInventory{Resources|Templates, Complete, Listed}` from enabled, non-quarantined servers that offer resources, with the total item caps and a 16 MiB metadata budget per method that each server's result reserves as it arrives (a result that does not fit is dropped whole, its server incomplete); a listing still running when the rebuild's deadline passes is abandoned. `Manager.ReadResource(ctx, server, uri)` refuses an unknown, disabled, quarantined, opted-out or disconnected server (all wrapping `ErrResourceServerUnavailable`) and never reconnects on use; `Manager.ServerOffersResources(name)` is the same check plus the announced capability and the skills exclusion, for the live gate. Each server's listing gets its own 10 s deadline.

### D3. Aggregation and registration (`internal/server/mcp_resources.go`)

`RefreshResources()` reads the live config; when `aggregate_upstream_resources` is off it `SetResources()`/`SetResourceTemplates()` with nothing on every routing-mode server (only if anything was registered before, so an off-from-start instance never gains the capability implicitly). When on: list both methods from the manager; scan every kept entry and template with `scanner.ScanToolMetadataVerdict` over name+title+description first, recording "dangerous" ones as withheld (logged with rule ids) whether or not they are then registered; drop `skill://` addresses and templates (D5) and every entry a withheld URI or template covers; encode addresses; build `mcpserver.ServerResource` / `ServerResourceTemplate` entries whose handler closes over `(server, originalURI)` (resources) or `server` (templates); a server contributes anything (exact entries, templates, the whole-listing exception) only when both of its listings are complete and from one stamp (`covered` in `RefreshResources`; otherwise it is logged and left out of the generation); publish the generation (`exact` per server, `templates`, `prefixedTemplates`, the list `entries`/`templateEntries` by namespaced address, `stamp`, `withheld`, `withheldTemplates`) and only then `SetResources` / `SetResourceTemplates` on `p.server`, `p.directServer`, `p.codeExecServer`, `p.callToolServer`. Every list and read is checked against the published generation when it runs (`resourceAggregation.offers`), so a handler the SDK selected from the previous generation serves only what the current one still offers, and deny wins without a union across the swap. Upstream URIs and templates whose literal text holds bytes not allowed in a URI path (`resourceaddr.ValidOriginal` / `ValidTemplate`: e.g. `[`, `]`, space, non-ASCII) are not published.

The capability: when the feature is on at construction, an empty `SetResources()`/`SetResourceTemplates()` on each routing-mode server registers the capability implicitly (the SDK does so on the first set) before any client connects; when it is switched on at runtime, the first refresh does the same. The capability option is not added to the shared routing-mode options, because the single-server surfaces copy those. When off from construction and never on, nothing is registered and the handshake is unchanged (SC-002).

### D4. Per-caller filter and handler gate (`mcp_resources_scope.go`)

`p.hooks.AddAfterListResources` and `AddAfterListResourceTemplates` filter `result.Resources` / `result.ResourceTemplates` in place: decode each address (a template's owner decodes from its prefix), keep it iff `resourceServerAllowed(ctx, list)` holds and the published generation offers it for the server's current stamp (`listedResource` / `listedTemplate`), and answer with the generation's own entry, not the one the SDK registry returned. That predicate is reach — `promptServerAllowed(authCtx, scope)` with `scope` from `resourceProfileScope`, which resolves like tool discovery (`resolveActiveProfileWithIndex` overlaid by `ResolveProfileV3`, whose dangling/guarded results are deny-all; the list form passes `listOnlyProfileResolution`) — and live eligibility (`resourceServerLive`: live config switch, server configured, enabled, not quarantined, `expose_resources` not false, `ServerOffersResources`). Entries without an owner are dropped for every caller (fail closed). mcpproxy sets no pagination limit on these servers, so the filtered page is the whole list (if one is ever set, the filter must move before pagination). Every handler starts with the same predicate in read form plus `resourceAdmissible`; a failure returns `resourceNotFound(ctx, uri)`: a `server.NewHandlerError` whose JSON-RPC error has the code the SDK itself uses for an unknown URI (`-32602` for a modern-era request, `-32002` otherwise, via `mcp.IsModernProtocol(server.RequestProtocolVersion(ctx))`) and the SDK's own message `handler not found for resource URI '<uri>': resource not found`, so a refused read is indistinguishable from an address that does not exist (a plain error would become `-32603`). A test compares the two answers in both eras. The hooks are shared with the single-server instances, which register no resources in PR-1.

### D5. Skill exclusion

Skill history is recorded by the handshake itself: `core.Client.latchSkillsAnnounced` runs on the connect and re-initialize answers before they are published, sets the connection's in-memory `skillsSeen` latch and calls the manager's skills-announced hook (`Manager.SetSkillsAnnouncedHook`, wired in `runtime.New` before any server connects) to write the bbolt marker; a failed write fails the handshake (connect error, or a re-initialize that leaves the capabilities unknown), so no session is published before its history is durable. The managed layer reads the hook without its own mutex (`runSkillsAnnouncedHook`, atomic pointer): Connect runs it under the core mutex, and Disconnect takes the managed mutex before the core one. `RefreshResources` re-asks for history at every admission and remembers only positive answers. A server that announces the skills extension on its current session, or whose connection latched it, offers no resources (`core.Client.resourcesClient`, so lists, the live gate, `ServerOffersResources` and the send check all see it, and a session re-initialize that starts announcing it takes effect at once). Reviews of earlier drafts showed that serving such a server's other resources safely needs one snapshot of its skills catalog and its resource inventory bound to the same session (dynamic skills, file limits, a catalog read before or after the inventory); that is left to the PR that serves `/mcp/s/<server>` resources beside the native skills surface. For every server, a URI is excluded when `resourceaddr.IsSkillAddress(uri)` (case-insensitive scheme), and a template is dropped when `resourceaddr.IsSkillTemplate(pattern)` (literal head starts with `skill://`, or is a case-insensitive prefix of it followed by an expression). The read path applies the URI rule to the final original URI and to every item URI of the result.

### D6. Read path

Handler: for templates, `Decode(request.URI)` and check the server matches the closure's server → gate (D4, which installs the profile resolution as activity attribution) and `resourceAdmissible` — a refusal so far records nothing → `manager.ReadResource(readCtx, server, originalURI)` under a 60 s deadline, with the same gate carried as the send check (a refusal at the send boundary, `core.ErrResourceReadRefused`, or a manager refusal wrapping `ErrResourceServerUnavailable`, records nothing either) → size error → the gate once more for the requested address, and every other returned item's original URI admitted (`skill://` and withheld refused), or the whole result is refused, before anything is derived from the content → output policy (D7, decision rows collected, not emitted) → rewrite each content item's URI (FR-009) → the gate a last time (a refusal records the body-free row and drops the decision rows) → decision rows → activity row (D8). The first gate pins the stamp the generation listed the server from; every later gate also requires the server to be on that stamp. A gate that finds the generation stale asks for a rebuild (`RequestResourcesRefresh`), so a dropped `upstream.resources_changed` event does not leave the server out for good. The correlation id is minted once so the policy-decision companion and the `resource_read` row correlate. Rebuilds run on a background worker (`RequestResourcesRefresh`, one running, at most one queued); each method has its own 30 s budget and the manager lists at most 4 servers at once, each under a 10 s deadline.

### D7. Output policy (`mcp_resources_output.go`)

`applyResourceResultSanitisationDeferred(ctx, server, uri, requestID, result, record)` (with `applyResourceResultSanitisation` the same with immediate emission, for unit tests) mirrors `applyPromptResultSanitisation` with these differences: the detector is built from the live detection settings and rebuilt when the live config snapshot changes; the block decision scans each text item and each text blob (`blobText`: base64 decodes to valid UTF-8 without NUL; the declared MIME type is ignored) separately, and refuses the read when their total exceeds the detector's scan limit (the detector costs seconds per MiB); policy decisions are companions of the `resource_read` row, handed to `record` as closures and emitted by the read path only after its final gate (dropped when it refuses); spotlight fences name the server and URI through `spotlightLabel` (one line, bounded: 200 bytes for the URI); the rewritten output is measured as it is built and refused with `*core.ResourceTooLargeError` past twice the response cap. Redact / strip / spotlight apply to text items and text blobs (encoded again); binary blobs pass unchanged. Returns `(result, blocked, err)`.

### D8. Activity

New `storage.ActivityTypeResourceRead = "resource_read"`, not counted as an attempt by `AttemptRoleOf` (same class as `prompt_get`; a test pins it). The event's response is `resourceActivityView(result)`: decoded maps and strings (text items as text, text blobs decoded, binary blobs as size), so SSE masking and detection see text, never base64 or a typed struct. `Runtime.EmitActivityResourceReadAttributed(server, uri, proxiedURI, sessionID, requestID, status, errMsg, durationMs, bytes, count, mimeTypes, response, attr)` stores metadata fields `uri`, `proxied_uri`, `content_bytes`, `content_count`, `mime_types`; the response body goes through the same truncation and sensitive-data detection the tool-call path uses. Type added to REST filters, SSE scoping (`sse_scope.go`: scoped callers see rows of their servers, as for `prompt_get`), CLI help, Web UI label, OpenAPI enum.

### D9. Config

`Config.AggregateUpstreamResources bool` (`aggregate_upstream_resources`, default false, hot-reload) and `ServerConfig.ExposeResources *bool` (`expose_resources`, tri-state, merge patch like `ExposePrompts`, wired into `upstream_servers` add/update/patch and REST server payload — the "5 wiring points" for a new server field). Hot reload calls `RefreshResources`; `ExposeResources` changes are pushed to the live core client like `SetExposePrompts`.

## PR-2 / PR-3 (outline)

- **PR-2**: the upstream GET listener (`list_changed_stream.go`) opens for `resources.listChanged`/`resources.subscribe` too and admits resource notifications, each stamped at ingress with the connection epoch and the upstream session generation (`core.Client.SessionGeneration`; an in-place re-initialize advances it, the epoch does not); list changes coalesced per server; `resources/updated` keyed by URI and both stamps, retired ones dropped; `dispatchNotification` routes them → debounced per-server rebuild. The capability is advertised by mcpproxy itself (`listChanged:true`, later `subscribe:true`) and the aggregated set is served from mcpproxy's own registry instead of SDK set replacement, so the SDK's every-session broadcast never fires; after a rebuild, each listener's authorized resource+template view (full FR-013/FR-017 admission) is compared with the last one sent and one `list_changed` goes only to listeners whose view changed. A listener is identified by route (surface and URL profile), authenticated principal and SDK session together, not by the SDK session id alone (`/mcp/call` and `/mcp/p/<slug>` share one SDK server); PR-2 delivers through a listener registry keyed by that identity, so the same session id on another route or under another credential is another listener. The registry owns the delivery path itself (each listener's stream writer or queue, attached when the listener's GET stream or session is set up), not only the authorization lookup: a frame is written to the listener the check was made for, never re-addressed by session id. At delivery the listener's credential is re-validated (still active, same generation) and its reach recomputed; a listener whose credential is gone is dropped. `/mcp/s/<server>`: plain resources served from the same proxy registry (no SDK `SetResources`, so no broadcast to every session of the instance), entries with original URIs taken from the routed server's generation; ownership comes from the endpoint (`singleServerNameFor`), not from decoding; the aggregate codec and the aggregate after-list filters do not apply there (they would drop original URIs); capability merged with `nativeSkillsServerOptions`; the native interceptor stays in front, and reads it does not claim pass every plain-path gate. Servers excluded by FR-017 stay native-only there; serving a skills server's non-skill resources needs one snapshot of its skills catalog and resource inventory bound to the same session (D5) and is not part of PR-2. Notification stamps come from the stream a frame arrived on, not from the client state at dispatch: each GET attempt and POST response stream captures its connection epoch and session generation when it opens, the stamp rides through queueing and dispatch, and delivery re-checks it (an old-stream frame that arrives after a same-URI re-subscription is dropped). Rebuilds run per server under a concurrency bound, so a notification for one server does not wait behind another's full rebuild (SC-007).
- **PR-3**: subscription methods intercepted by mcpproxy on every surface (the SDK's streamable-HTTP sessions keep no subscription state), state in a registry (`internal/server/mcp_resources_subs.go`) keyed by surface and authenticated legacy session or modern listener, a closed GET stream told apart from a session's end; modern-era support depends on lifting the endpoint's protocol pin; refcounted upstream `resources/subscribe`/`unsubscribe` through new core methods keyed by (server, URI, epoch, session generation); `notifications/resources/updated` dispatch through `dispatchNotification` → registry → the listener's own writer in PR-2's registry (never `SendNotificationToSpecificClient` by session id) after the full FR-015 admission (not only reach), with each recipient bound to the route, authenticated principal and session its subscription was authorized under, the same listener identity PR-2 uses (two credentials or two routes sharing one legacy session id are two recipients; a stream attaching with another credential is refused), delivered through PR-2's listener registry rather than by session id alone and that principal's current reach re-checked at delivery, re-subscribe on reconnect or re-initialize under the same admission, deferred until the generation for the new stamp is published (intent stays pending and asks for a coalesced rebuild itself; old-session updates dropped; reach, quarantine, disable or opt-out retire at once), release on session unregister; `subscribe:true` added to the capability mcpproxy advertises itself (never by enabling the SDK's broadcasting set replacement); both eras via the SDK's `subscriptions/listen` handling.

## Complexity Tracking

None.
