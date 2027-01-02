# Tasks: Upstream Resources

**Input**: Design documents from `/specs/139-upstream-resources/`
**Prerequisites**: plan.md, spec.md, research.md, data-model.md, contracts/

**Tests**: Required (constitution V, TDD). Every implementation task is preceded by a failing test.

**Organization**: PR-1 (US1–US4) is detailed; PR-2 (US5 list part, US6) and PR-3 (US5 subscriptions) are phase-level.

**Shipped in**:

| Tasks | Pull requests | Release |
|---|---|---|
| T001–T027 (PR-1) | #2104 | v0.76.0 |
| T019, the missing tests | #2575 | not released yet |
| T028, T029 (PR-2) | #2124 | v0.77.0 |
| T030 (PR-3, upstream half) | #2542 | not released yet |
| T031 (PR-3, client half) | #2557 | not released yet |
| T032, T034 (leftovers) | #2607 | not released yet |
| T033 (leftover) | #2610 | not released yet |

"Not released yet" means merged after v0.79.2.

All tasks are done. What is left are the points under [Not built](#not-built).

## Format: `[ID] [P?] [Story] Description`

---

## Phase 1: Setup (PR-1)

- [x] T001 Add `AggregateUpstreamResources bool` (`aggregate_upstream_resources`, default false) to `Config` and `ExposeResources *bool` (`expose_resources`) to `ServerConfig` in `internal/config/config.go`, with tests for JSON round trip and default in `internal/config/resources_config_test.go`
- [x] T002 Add `expose_resources` tri-state patch handling (diff entry, nil = unchanged) in `internal/config/merge.go`, test in `internal/config/resources_config_test.go`
- [x] T003 [P] Add `storage.ActivityTypeResourceRead = "resource_read"` in `internal/storage/activity_models.go`; test that `AttemptRoleOf` gives the zero role for it in `internal/storage/attempt_role_resource_test.go` (built in `internal/runtime/activity_resource_read_test.go`)

## Phase 2: Foundational (PR-1, blocks every story)

- [x] T004 [P] Write table and fuzz tests for the address codec (round trip, canonical-only decode, every refusal case in contracts/resource-address.md, template composition) in `internal/resourceaddr/resourceaddr_test.go`
- [x] T005 Implement `Encode`, `Decode`, `PrefixTemplate`, `IsSkillAddress`, `IsSkillTemplate` in `internal/resourceaddr/resourceaddr.go` (stdlib only)
- [x] T006 [P] Write tests for `core.Client.ListResources` / `ListResourceTemplates` (no capability → nil,nil; `expose_resources:false` → nil,nil; pagination followed; page cap 50; item caps 500/100) and `ReadResource` (result returned; over-cap response → `*ResourceTooLargeError`) against an in-process mcp-go fixture in `internal/upstream/core/resources_test.go`
- [x] T007 Implement `exposeResources` atomic + `SetExposeResources` in `internal/upstream/core/client.go` and the three methods in `internal/upstream/core/resources.go` (paged with `ListResourcesByPage`/`ListResourceTemplatesByPage`, SSE serialisation, `beginRequest`, `transport.WithResponseLimit(ctx, MaxResourceResponseBytes)` + post-read encoded-size check)
- [x] T008 Pass-through `ListResources`, `ListResourceTemplates`, `ReadResource` with connection checks in `internal/upstream/managed/resources.go`; push `ExposeResources` to the core client wherever `SetExposePrompts` is pushed
- [x] T009 [P] Write manager tests (disabled/quarantined/disconnected servers skipped; per-server and total caps logged; `ReadResource` refuses unknown/disabled/quarantined/opted-out/disconnected servers without reconnecting) in `internal/upstream/manager_resources_test.go`
- [x] T010 Implement `Manager.ListResources`, `Manager.ListResourceTemplates` (returning `[]ServerResource` / `[]ServerResourceTemplate`) and `Manager.ReadResource(ctx, server, uri)` in `internal/upstream/manager_resources.go`

**Checkpoint**: upstream layer lists and reads resources with every cap; nothing client-facing yet.

## Phase 3: User Story 1 - List and read from my client (P1) 🎯 MVP

**Goal**: `/mcp` (every routing mode) lists namespaced resources and templates and reads them.
**Independent Test**: two fixture servers with an identical URI → four distinct addresses, two templates, each read returns its own server's content; feature off → no capability, `resources/*` refused as today.

- [x] T011 [P] [US1] Write end-to-end tests over the MCP client (in-process `MCPProxyServer` with two fixture upstreams): list, templates list, read of listed and template-produced addresses, identical URI on two servers, content-item URI rewrite (FR-009), feature off golden handshake (SC-002), runtime on→off clears lists in `internal/server/mcp_resources_test.go` (the feature-off test checks the capability and the error code, not a golden handshake; T034 added it)
- [x] T012 [US1] Implement `RefreshResources` (live config, snapshot publish, `SetResources`/`SetResourceTemplates` on all four routing-mode servers, no registration when off and never on) and the read handlers for resources and templates in `internal/server/mcp_resources.go`
- [x] T013 [US1] Add `WithResourceCapabilities(false, false)` when the feature is on at construction in `internal/server/mcp.go` and `internal/server/mcp_routing.go` (routing-mode server options) (built as empty `SetResources`/`SetResourceTemplates` calls that register the capability, in `internal/server/mcp_resources.go`)
- [x] T014 [US1] Call `RefreshResources` next to each `RefreshPrompts` call in `internal/server/server.go` (servers changed, config reload) and on start

## Phase 4: User Story 2 - Quarantine, reach and profiles (P1)

**Goal**: callers see and read exactly the servers they may reach.
**Independent Test**: admin / scoped token / pinned token / profile-bound client × healthy / quarantined / disabled / out-of-scope server matrix; refusals byte-identical to an unknown address and nothing sent upstream (counting fixture).

- [x] T015 [P] [US2] Write the reach matrix tests, the "refusal equals unknown address" byte comparison for both protocol eras, the read-time re-check after a quarantine flip, and a test that no routing-mode server sets a pagination limit in `internal/server/mcp_resources_scope_test.go` (built for scoped tokens, an anonymous profile, quarantine and refusal parity; T034 added the pinned-token case and the pagination check)
- [x] T016 [US2] Implement after-list hooks for resources and templates (owner from snapshot, `promptServerAllowed` + `resolveActiveProfileForList`, fail closed on missing owner) and `authorizeResourceServer` + `resourceNotFound(ctx, uri)` in `internal/server/mcp_resources_scope.go`; register the hooks once on `p.hooks` in `internal/server/mcp.go`

## Phase 5: User Story 3 - Content checks and activity (P1)

**Goal**: output policy, size cap, metadata scan and one `resource_read` row per read.
**Independent Test**: fake AWS key + injection fixture under redact and block; oversize fixture; poisoned description fixture; row fields per contracts/activity-resource-read.md.

- [x] T017 [P] [US3] Write output-policy tests (redact, strip, spotlight on text; block on critical text and on textual blob; non-textual blob unchanged; policy-decision companion row with same request id) in `internal/server/mcp_resources_output_test.go`
- [x] T018 [US3] Implement `applyResourceResultSanitisation` in `internal/server/mcp_resources_output.go` reusing `p.sanitisationDetector`, `evaluateOutputSanitisation` and the prompt strip/spotlight helpers
- [x] T019 [P] [US3] Write activity tests (one row per handled read: success, upstream error, too large, blocked, refused-by-gate; fields; scoped SSE visibility) in `internal/server/mcp_resources_activity_test.go` and `internal/httpapi/activity_resource_read_test.go` (built in `internal/server/mcp_resources_test.go`, `internal/runtime/activity_resource_read_test.go` and `internal/httpapi/sse_scope_reveal_test.go`)
- [x] T020 [US3] Implement `Runtime.EmitActivityResourceReadAttributed` in `internal/runtime/event_bus_resources.go` (built in `internal/runtime/activity_resource_read.go`) and the emit in the read handler; accept the type in `internal/httpapi/activity.go` filters and `internal/httpapi/sse_scope.go` (as `prompt_get`)
- [x] T021 [US3] Implement the metadata scan (name + title + description through `scanner.ScanToolMetadataVerdict`, drop "dangerous", keep withheld set, template reads of withheld URIs refused) in `internal/server/mcp_resources.go`, tests in `internal/server/mcp_resources_test.go`
- [x] T022 [P] [US3] Add the type to CLI help in `cmd/mcpproxy/activity_cmd.go`, Web UI label/filter in `frontend/src/utils/activity.ts` and `frontend/src/types/api.ts`, OpenAPI enum in `oas/swagger.yaml` (`make swagger`) (the CLI accepts the type, and T032 added it to the help text)

## Phase 6: User Story 4 - Skills stay behind their gate (P1)

**Goal**: no skill file reachable through the plain resource path.
**Independent Test**: fixture with `skill://` resource, a skill-named `file://` resource and a `file:///{+path}` template, skills feature on and off.

- [x] T023 [P] [US4] Write exclusion tests (a server announcing the skills extension contributes nothing and receives no read, skills on or off; `skill://` entries and templates of other servers excluded; a result item that is withheld or a skill address refuses the read) in `internal/server/mcp_resources_test.go` and `internal/upstream/core/resources_test.go`
- [x] T024 [US4] Leave a server that announces the skills extension, or has skill history (`Runtime.HasSkillHistory`: the `skills_announced` marker written synchronously by every handshake that announces skills, before it is published, through `Manager.SetSkillsAnnouncedHook` wired in `runtime.New`, plus the connection's `skillsSeen` latch, whatever the skills switch, or stored skill records; checked before a listing's first request through `upstream.WithResourceAdmission`), out; the extension check in `core.Client.resourcesClient` (so lists, `ServerOffersResources` and the send check see it); apply `resourceaddr.IsSkillAddress/IsSkillTemplate` at list and read time in `internal/server/mcp_resources.go`

## Phase 7: Polish (PR-1)

- [x] T025 [P] Wire `expose_resources` into the `upstream_servers` tool schema/handlers (`internal/server/mcp.go`), the REST server payload and `contracts` types, with tests (config "5 wiring points")
- [x] T026 [P] Write `docs/features/upstream-resources.md`, add both settings to `docs/configuration.md`, add a "Recent Changes" line to `CLAUDE.md` by hand
- [x] T027 Run both golangci-lint v2 commands, `go test -race` for `internal/resourceaddr`, `internal/upstream/...`, `internal/config/...`, `internal/storage/...`, `internal/server/...` (skip regex), `internal/httpapi/...`, and `./scripts/test-api-e2e.sh` (recorded as passed in the descriptions of #2104 and #2124; CI was green on both and on the PR-3 pull requests)

## Phase 8: PR-2 — list changes and single-server endpoint (US5 list part, US6)

- [x] T028 [US5] Handle `notifications/resources/list_changed` in `internal/upstream/core/connection_lifecycle.go` → callback chain core → managed → manager → server, debounced per server; rebuild with fingerprint, notify only on change; advertise `listChanged:true` (built with one debounce window for all servers and a rebuild of the whole set, FR-011)
- [x] T029 [US6] Register a server's resources with original URIs on `/mcp/s/<server>` in `internal/server/mcp_single_server.go` (new file for the resource part), merged capability with `nativeSkillsServerOptions`, native interceptor unchanged; tests for coexistence with Spec 125

## Phase 9: PR-3 — subscriptions (US5)

- [x] T030 [US5] Core `Subscribe`/`Unsubscribe`, `notifications/resources/updated` dispatch in `internal/upstream/core/`
- [x] T031 [US5] Session subscription registry in `internal/server/mcp_resources_subs.go` (mcpproxy's own, not mcp-go's `SessionWithResourceSubscriptionsErr` as planned), refcounted upstream subscriptions, reach re-check on delivery, reconnect re-subscribe, release on session unregister, for the 2025-11-25 era (the only one the MCP endpoints accept; `subscriptions/listen` of 2026-07-28 comes with lifting that pin); `subscribe:true`; `closes #1969` on this PR

---

## Phase 10: Small leftovers

- [x] T032 [P] [US3] Name `resource_read` in the `--type` help of `activity list`, `watch` and `export` in `cmd/mcpproxy/activity_cmd.go` (FR-024; `--type resource_read` already works)
- [x] T033 [P] In `listResourcePages` (`internal/upstream/core/resources.go`), wait for the legacy SSE lock with the listing's own deadline (`acquireResourceSend`, as reads do since #2565), and log listings abandoned at the rebuild deadline, with counts, in `listEach` (`internal/upstream/manager_resources.go`) (FR-011)
- [x] T034 [P] Add the missing tests: a pinned agent token in the list and read matrix (SC-003), no pagination limit on a routing-mode server, a golden comparison of the handshake and the `resources/*` answers of every endpoint with the feature off from start (SC-002), and memory use of a read 10 times over the cap (SC-006)

## Not built

These points are open or differ from the spec on purpose:

- **FR-027 and FR-030, subscriptions for 2026-07-28 clients** (`subscriptions/listen`). MCPProxy's MCP endpoints do not accept that protocol version yet (`clientFacingProtocolVersions`), so no client can ask for it. It has to be built when that pin is lifted (#532).
- **Server names with a `/` on `/mcp/s/<server>`.** The route cuts the name at the first slash, so `team/docs` cannot be reached there. This is older than this spec and affects tools too.
- **FR-013, scan of exact `skill://` entries.** They are skipped. They are never listed or read, and a verdict on an exact entry covers only its own address, so nothing else depends on it.
- **FR-022 and SC-005, exactly one row per read.** Every read that was sent upstream emits one event, but the activity log drops events of every type when its queue is full, so the row can be missing under load.
- **SC-007, `list_changed` within one second.** A session whose notification queue is full is tried again one second later.
- **FR-029, streams opened before the feature was switched on.** A stream that another credential opened on a session before that is not cut (#2557, "Known limits").
- **Not offered, documented in `docs/features/upstream-resources.md`:** subscriptions on `mcpproxy serve` used directly over stdio and on the remote MCP address; subscriptions and change notifications for server-edition user sessions.

Added after the plan: completion of template arguments on the aggregated endpoints (#2565, not released yet). `/mcp/s/<server>` and the remote address do not offer it.

## Dependencies & Execution Order

- Phase 1 → Phase 2 → Phase 3 (MVP) → Phases 4, 5, 6 (independent of each other, all need Phase 3's refresh/handler skeleton) → Phase 7. PR-1 ships Phases 1–7 together, since US2–US4 are the safety half of US1.
- PR-2 (Phase 8) needs PR-1 merged; PR-3 (Phase 9) needs PR-2.

## Parallel Opportunities

- T003, T004, T006, T009 (different packages) in parallel.
- T015, T017, T019, T023 test writing in parallel once T012 exists.
- T022, T025, T026 in parallel.

## Implementation Strategy

MVP = Phases 1–3 locally, but nothing ships until Phases 4–6 are in: the feature is off by default and PR-1 is reviewed as one safety unit.
