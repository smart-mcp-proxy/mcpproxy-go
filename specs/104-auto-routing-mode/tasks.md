# Tasks: Auto Routing Mode

**Input**: [plan.md](plan.md), [spec.md](spec.md), [research.md](research.md), [data-model.md](data-model.md), [contracts/routing-api.md](contracts/routing-api.md)
**Tests**: included; the constitution requires them first.
**Order**: by slice, one PR each. Story labels point at spec.md.

## Phase 1: Setup (slice 1)

- [x] T001 Accept `routing_mode: "auto"` in validation and `ResolveRoutingMode`, tests first, in `internal/config/config.go`
- [x] T002 Add `context_budget_tokens` (default 12,000, positive integer) with `MCPPROXY_CONTEXT_BUDGET_TOKENS`, a malformed value being a validation error, in `internal/config/config.go`, `loader.go`, `process_overrides.go`
- [x] T003 Report a changed effective budget as hot-applied in `internal/runtime/config_hotreload.go`

## Phase 2: Foundational (slice 1)

- [x] T004 FR-007 eligibility and rung selection with exact boundaries in `internal/autoroute/decide.go`
- [x] T005 Verdict reuse, history expiry and reset, bounded recent list, snapshot in `internal/autoroute/tracker.go`
- [x] T006 [P] Admission windows in `internal/autoroute/settle.go`

## Phase 3: US1 to US4, preview (slice 1)

**Independent test**: with `auto` served, initialize on `/mcp` and read the verdict from `/api/v1/routing`; the chosen rung's tokens equal an independent count of the fixed surface's `tools/list`.

- [x] T010 [US1] Candidate measurement through `tools/list` on the caller's catalog in `internal/server/auto_routing.go` (SC-002, 45-tool corpus lands on `direct_full`)
- [x] T011 [US2] 527-tool snapshot lands on `retrieve_compact` in `internal/server/auto_routing_test.go`
- [x] T012 [US3] Budget change applies to the next session; tokenizer unavailable falls back, in `internal/server/auto_routing_test.go`
- [x] T013 [US4] Scoped token and profile measured on their own catalog; settlement per scope, in `internal/server/auto_routing.go`
- [x] T014 [US1] Initialize trigger on `/mcp` and its aliases only, in `internal/server/server.go`
- [x] T015 [US1] `auto_routing` for administrators on `GET /api/v1/routing` in `internal/httpapi/server.go`
- [x] T016 Preview documentation in `docs/features/routing-modes.md`, `docs/configuration.md`, `docs/api/rest-api.md`; regenerate OAS and config schema

## Phase 4: US1 to US5, serving (slice 2)

**Independent test**: US1 to US5 scenarios over HTTP; SC-001, SC-005, SC-009, SC-011.

- [x] T030 [US1] Serve the chosen rung per session on `/mcp`: dispatch by session id to one instance per rung, in `internal/server/auto_routing_serve.go`
- [x] T031 [US2] Compact `retrieve_tools` on the floor, per-call `detail` kept, global serialization settings ignored (FR-015), in `internal/server/mcp.go`
- [x] T032 [US3] Second direct registry so full and deferred are both published from one catalog, in `internal/server/auto_routing_serve.go`
- [x] T033a [US3] Live idle expiry for every HTTP session (FR-004), in `internal/server/session_idle.go`
- [x] T033 [US3] Session bindings, history expiry counted from session end (FR-008, FR-017), in `internal/server/auto_routing_serve.go`
- [x] T034 [US4] Per-recipient tool and prompt list notifications (FR-012, FR-016e) in `internal/server/auto_routing_notify.go`
- [x] T035 [US1] Per-session instructions with the rung line (FR-019) in `internal/server/mcp_agent_access.go`
- [x] T036 [US5] Startup-pin `disable_management` and `read_only_mode` (FR-004) in `internal/runtime/restart_gated.go`
- [x] T037 [US4] Visibility parity and stability suites (FR-029, FR-030) and per-rung listings compared with the fixed endpoints (FR-028) in `internal/server/auto_routing_serve_test.go`
- [x] T038 [US1] Report `applied: true` and measure connect latency (SC-004) in `internal/server/auto_routing_serve_test.go`

## Phase 5: US6, API and CLI (slice 3)

- [ ] T040 [US6] Agent-token projection with `no_current_authorized_verdict` (FR-021) in `internal/httpapi/server.go`
- [ ] T041 [US6] Historical last-bound record and the remaining no-decision states in `internal/autoroute/tracker.go`
- [ ] T042 [US6] `overridden_by_environment` on config writes (FR-002) in `internal/httpapi/server.go`
- [ ] T043 [US6] `/api/v1/status` and session listing in `internal/httpapi/server.go`
- [ ] T044 [US6] `doctor` and `status` state table, authorization failure told apart from no daemon (FR-022) in `cmd/mcpproxy/doctor_cmd.go`, `status_cmd.go`

## Phase 6: US6, user interfaces (slice 4)

- [ ] T050 [P] [US6] Web UI switcher and settings option in `frontend/src/utils/routingMode.ts`, `ModeSwitcher.vue`, `views/settings/fields.ts`
- [ ] T051 [P] [US6] macOS tray glance and settings in `native/macos/MCPProxy/MCPProxy/Settings/SettingsCatalog.swift`
- [ ] T052 [US6] List `auto` in `available_modes` once both can render it, in `internal/httpapi/server.go`, `clients.go`

## Phase 7: US6, telemetry (slice 5)

- [ ] T060 [US6] Report the served mode (FR-025) in `internal/runtime/runtime.go`
- [ ] T061 [US6] Aggregate record, schema bump, scanner rule (FR-026, FR-027) in `internal/telemetry/`

## Phase 8: Polish

- [ ] T070 Worked figures and the full state tables (FR-024) in `docs/features/routing-modes.md`

## Dependencies

Phase 1 → 2 → 3 → 4 → 5 → 6. Phase 7 needs Phase 4. T006 and the T050/T051 pair can run in parallel with their neighbours.
**MVP**: slices 1 and 2. `auto` leaves preview only when every phase is done.
