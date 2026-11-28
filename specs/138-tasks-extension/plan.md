# Implementation Plan: Long-running tool calls through MCP tasks

**Branch**: `138-tasks-extension` | **Date**: 2026-11-28 | **Spec**: [spec.md](spec.md)

## Summary

mcpproxy becomes a task receiver for its clients and a task requestor towards its upstreams. A client's task is always a **proxy task** with an id minted by mcpproxy and bound to the caller's principal and endpoint family. Behind it the work runs either as a background synchronous call (**proxy-run**, any upstream) or as an **upstream task** (upstream declared task support and the tool allows it). All pre-dispatch gates run in the request before a task exists. One activity row is written when a task ends. Both protocol eras are modelled in a leaf package so the 2026 extension is a translation once Spec 058 lifts the era pin.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: `github.com/mark3labs/mcp-go` v1.6.0 (2025 task types only; see spec "Ground truth"). No new dependencies.
**Storage**: none (in-memory registry, D14). Activity rows through the existing `SaveActivity`.
**Testing**: `go test -race`, fixture upstreams built with mcp-go `server.AddTaskTool` / `WithTaskCapabilities` (2025) for PR-3, raw JSON fixtures for the 2026 shapes.
**Target Platform**: personal and server editions.
**Constraints**: no change to the synchronous path's responses; no new goroutine per poll (one per running task); bounded memory (FR-008, FR-019).
**Scale/Scope**: new `internal/mcptasks` (PR-1), new `internal/server/mcp_tasks_*.go` files (PR-2..4), small hooks in `internal/upstream/core` and `managed` (PR-3), `internal/config` (PR-2), docs.

## Constitution Check

| Principle | Status | Note |
|---|---|---|
| I. Performance at Scale | PASS | One goroutine per running task, bounded by `max_active`. Polls are map lookups under a read lock. Upstream polling is clamped to ≥ 1 s. |
| II. Actor-Based Concurrency | PASS | The registry owns its state behind one mutex and per-task done channels; waiters select on the done channel and their request context, never holding the lock. |
| III. Configuration-Driven | PASS | One `tasks` object, hot-reloaded, default off (D15). |
| IV. Security by Default | PASS | Gates before creation (D7), principal + endpoint binding (D4), uniform not-found (FR-015), 128-bit ids (FR-006), no upstream ids exposed (D2), per-principal limits (FR-008). |
| V. TDD | PASS | Each PR starts with failing tests (see PR breakdown). |
| VI. Documentation Hygiene | PASS | New `docs/features/tasks.md` (PR-2), config reference, `docs/features/activity-log.md` (task metadata), CLAUDE.md Recent Changes per PR. |
| Core + Tray split | PASS | Tray untouched. |
| 3-layer upstream | PASS | Upstream task support is detected in `core` from the initialize result and carried through `managed`; `cli` is untouched. |

Post-design re-check: PASS.

## Design

### D-A. Protocol model (`internal/mcptasks`, PR-1)

A leaf package with no mcpproxy imports (only mcp-go `mcp` types and the stdlib):

- **Constants**: `ExtensionID = "io.modelcontextprotocol/tasks"`, `RelatedTaskMetaKey = "io.modelcontextprotocol/related-task"`, `ClientCapabilitiesMetaKey = "io.modelcontextprotocol/clientCapabilities"`, the method names of both eras including `tasks/update` (missing from mcp-go), `NotificationStatusLegacy = "notifications/tasks/status"`, `NotificationTasks = "notifications/tasks"`, `CodeMissingRequiredClientCapability = -32021`, `ResultTypeTask = "task"`.
- **`Era`**: `EraNone`, `EraCore2025`, `EraExtension2026`.
- **`Status`**: the five statuses with `Valid()` and `IsTerminal()`.
- **`Task`**: era-neutral state: id, status, status message, created/updated times, TTL (`*time.Duration`, nil = unlimited), poll interval, and the terminal or input payload (`Result json.RawMessage`, `Error *RPCError`, `InputRequests map[string]json.RawMessage`).
- **Codec**: `EncodeCreateResult(era, Task)`, `EncodeGetResult(era, Task)` and `DecodeTask(era, raw)`. 2025: wrapped `{"task": {...}}` for create, flat task for get, `ttl`/`pollInterval`, no payload on get. 2026: flat with `resultType`, `ttlMs`/`pollIntervalMs`, payload on get. `FromLegacy(mcp.Task)` / `ToLegacy(Task)` convert to mcp-go's type.
- **`ParseToolCallResponse(raw)`**: tells a `CallToolResult` from a `CreateTaskResult` in either shape (2025: a `task` object with a `taskId`; 2026: `resultType == "task"`), returning the decoded task and its era. FR-014 builds on it.
- **`DetectSupport(caps mcp.ServerCapabilities, protocolVersion string) Support`**: `Support{Era, ToolCalls, Cancel, List}`. `2025-11-25`: from `capabilities.tasks` (`requests.tools.call`, `cancel`, `list`). A modern version: `capabilities.extensions[ExtensionID]` present (tool calls and cancel are implied by the extension). Older versions and nil capabilities: `EraNone`.
- **`ToolSupport`** and `ParseToolSupport(string)`: `absent`, `forbidden`, `optional`, `required`, `unknown` (the Spec 137 stored values).
- **`Decide(RouteInput) Route`**: the whole route rule as one pure function (table-tested):

  | Enabled | Eligible | Tool support | Upstream tool-call tasks | Forwarding available | Task requested | Route |
  |---|---|---|---|---|---|---|
  | no | – | – | – | – | – | `sync` (the field is ignored, as today) |
  | yes | no | – | – | – | – | `sync` |
  | yes | yes | `forbidden` | – | – | yes | `refuse` protocol `-32601` |
  | yes | yes | `forbidden` | – | – | no | `sync` |
  | yes | yes | `optional`/`required` | yes | yes | yes | `upstream_task` |
  | yes | yes | `required` | yes | yes | no | `await_upstream_task` (D9) |
  | yes | yes | `optional` | yes | yes | no | `sync` |
  | yes | yes | `required` | no | yes | – | `refuse` tool error (FR-012) |
  | yes | yes | anything else | – | – | yes | `proxy_task` |
  | yes | yes | anything else | – | – | no | `sync` |

  "Forwarding available" is false until PR-3, so PR-2 never routes to an upstream task and a `required` tool on any upstream behaves as today (forwarded synchronously, FR-031 of Spec 137) or as a proxy-run task when the client asks for one.
- **Ids and clamps**: `NewTaskID()` = `mcp_tsk_` + 32 lowercase hex characters from `crypto/rand` (128 bits). `ClampTTL(requestedMs *int64, def, max)`: nil or ≤ 0 → default, above max → max. `ClampPollInterval(ms *int64)`: 1 s – 30 s, default 5 s.

No caller in PR-1; the package is exercised by its tests only.

### D-B. Proxy task registry (PR-2)

`internal/mcptasks/registry.go` (still a leaf: principal and endpoint are opaque strings, the work is a closure):

- `Registry.Create(key Binding{Principal, Endpoint}, ttl, run func(ctx) Outcome) (Task, error)`: checks limits (FR-008) under the lock, stores the entry, starts the goroutine, returns the seed `working` task. `Outcome` = the final `CallToolResult` JSON or a JSON-RPC error, plus `EndedBy`.
- `Get`, `Wait(ctx, binding, id)` (for `tasks/result`), `Cancel(binding, id)`: all look up by id **and** compare the binding; any mismatch returns the same `ErrNotFound` (FR-015).
- TTL sweeper (one goroutine, ticker), bounded expired-id ring (default 4,096 ids), `CancelServer(serverKey)` (FR-020), `Close(ctx)` (shutdown).
- `OnEnd func(entry)` callback: the server glue writes the activity row there (exactly once, guarded by the entry's end state).

### D-C. Client-facing glue (PR-2)

`internal/server/mcp_tasks_*.go`:

- **Interception.** mcp-go dispatches `tasks/*` into its own engine whenever `WithTaskCapabilities` is set, so mcpproxy does **not** set it. A JSON-RPC interceptor (the pattern of `skills_native.go`, including its `ping` probe so the transport's own checks are reused, not copied) sits in front of each Streamable HTTP transport: it answers `tasks/get|result|cancel` from the registry, answers `tasks/list` with method not found, adds `capabilities.tasks` to the `initialize` result of a `2025-11-25` session (FR-002), and for a `tools/call` with `params.task` on an eligible tool removes `params.task` and marks the request context with the task request (TTL).
- **Dispatch hand-off.** The synchronous handler runs unchanged up to its single dispatch seam (after every gate, D7). There `taskHandoff(ctx)` reads the mark: when set, the remainder of the handler (dispatch, response processing, the activity emit) becomes the registry's `run` closure, and the handler returns a hand-off result with a private marker. The interceptor rewrites only that marked response into the `CreateTaskResult`; every other response (a refusal) passes unchanged, which makes FR-004 byte-for-byte by construction. The seam exists once per entry point: `handleCallToolVariant`, the direct-surface handler, the `/mcp/s/<server>` handler and `handleCodeExecution`. A guard test walks the handlers (AST, as the Spec 126 outcome guard does) to prove each has exactly one hand-off before its upstream dispatch.
- **Activity.** The existing emit inside the hand-off closure writes the row at the end; the closure adds the `task` metadata and the creation-to-end duration (FR-021). Polls never reach a handler, so FR-022 holds.
- **Listing.** With tasks enabled, eligible built-ins and upstream tools are registered with `execution.taskSupport: "optional"` (forbidden ones without `execution`); toggling `tasks.enabled` rebuilds the registrations and sends `list_changed` once.
- **Principal key**: the work-session resolver's principal key (Spec 124, `worksession_resolve.go`), the anonymous principal when there is none. Endpoint family: the route the transport was mounted for.

### D-D. Upstream tasks (PR-3)

- `core.Client` records `mcptasks.DetectSupport` from the initialize result of each connection and exposes it with the connection epoch; `managed.Client` passes it on.
- `core.Client.CallToolAsTask(ctx, req, ttl)` sends `tools/call` with `params.task` through the raw request path (mcp-go's `CallTool` cannot return a task) and parses with `ParseToolCallResponse`. `GetTask`, `TaskResult`, `CancelTask` use mcp-go's client methods for the 2025 era.
- The registry closure for an upstream task: create upstream, then loop `tasks/get` at the clamped interval until terminal, then `tasks/result`; context cancellation sends `tasks/cancel`. The epoch is checked on each poll: a changed epoch ends the task `failed` / `upstream_reset` (FR-013).
- FR-014: the synchronous path parses upstream results with `ParseToolCallResponse` and turns an unsolicited task into an error result.
- `await_upstream_task` (D9) runs the same loop inside the request bounded by `call_tool_timeout`.
- Needs Spec 137 PR-1's stored `task_support` on `ToolMetadata`.

### D-E. Input during a task (PR-4)

The client relay (`internal/clientrelay`) gets a task resolver: an upstream request whose `_meta[RelatedTaskMetaKey].taskId` names an upstream task of that server is mapped to its proxy task, and routed to a connected session of the task's binding that declared the capability, with the meta rewritten; otherwise declined (FR-024). The task's status shows `input_required` while the relay waits.

### D-F. 2026 era (PR-5, after Spec 058 T041)

Per leg: on the upstream leg `DetectSupport` already reads `extensions`; the poll loop reads `result`/`error` from the terminal `tasks/get` instead of calling `tasks/result`; `tasks/update` forwards `inputResponses`. On the client leg the interceptor answers the flat shapes, `-32021`, method not found for `tasks/result`/`tasks/list`, and checks `Mcp-Name`. No registry or gate change.

## PR breakdown

| PR | Scope | Tests first |
|---|---|---|
| PR-1 | D-A: `internal/mcptasks` (constants, `Era`, `Status`, `Task`, codec, `ParseToolCallResponse`, `DetectSupport`, `ToolSupport`, `Decide`, `NewTaskID`, clamps). No behaviour change, no caller. | table tests: every row of the route table; codec round trips 2025 ↔ neutral ↔ 2026 incl. nil TTL, terminal payloads and `input_required`; spec examples decoded verbatim; `ParseToolCallResponse` on plain results, both task shapes, `isError` results, malformed input; `DetectSupport` for 2025 caps (with/without `requests.tools.call`, `cancel`), modern extension map, older versions, nil; id length/charset/uniqueness; clamp bounds. |
| PR-2 | D-B, D-C, config `tasks.*` (5 wiring points), `docs/features/tasks.md`, activity-log docs | registry: binding mismatch = unknown id, limits, TTL expiry and expired-id answer, cancel running vs ended, `Wait` returns on caller cancel, exactly one `OnEnd`; e2e over Streamable HTTP: User Story 1 (reconnect with a new session), the US3 gate matrix byte-for-byte, listing with and without tasks, capability only on `2025-11-25` sessions, `tasks/list` not found, one activity row per ending (6 cases), shutdown cancel; AST hand-off guard. |
| PR-3 | D-D | fixture upstream with mcp-go task tools: US2 1–6; unsolicited task handle → error; epoch change → `failed`/`upstream_reset`; `await_upstream_task` timeout cancels upstream. |
| PR-4 | D-E, `closes #2043` | relay of an elicitation naming the task to the right session; decline without a session; decline for an unknown upstream task id; trust checks unchanged. |
| PR-5 | D-F (blocked on Spec 058 T041) | 2026 fixtures for US5. |

PR-2 and PR-3 may be developed in parallel after PR-1; PR-3 also waits for Spec 137 PR-1. PR-4 needs PR-3.

## Risks

- **Interception drift**: a new client-facing endpoint without the interceptor would not offer tasks (safe: the capability is not declared there). A test lists the mounted Streamable HTTP routes and requires the interceptor on each.
- **Hand-off seam drift**: a new call entry point without a hand-off would ignore the task mark and run synchronously (safe, but invisible). The AST guard catches it.
- **Upstream 2025 tasks are session-bound**: a reconnect loses them; FR-013 makes the ambiguity explicit instead of retrying.
- **mcp-go upgrade**: if mcp-go adds the 2026 shapes, PR-1's codec keeps its tests and switches to them.

## Project Structure

```text
specs/138-tasks-extension/
├── spec.md
├── plan.md
├── tasks.md
└── checklists/requirements.md

internal/mcptasks/            # PR-1 (model), PR-2 (registry)
├── doc.go
├── protocol.go               # constants, Era, Status
├── task.go                   # Task, codec, legacy conversion
├── parse.go                  # ParseToolCallResponse
├── support.go                # DetectSupport, ToolSupport
├── route.go                  # Decide
├── ids.go                    # NewTaskID, clamps
└── registry.go               # PR-2

internal/server/mcp_tasks_intercept.go   # PR-2
internal/server/mcp_tasks_handoff.go     # PR-2
internal/server/mcp_tasks_upstream.go    # PR-3
internal/upstream/core/tasks.go          # PR-3
docs/features/tasks.md                   # PR-2
```

## Complexity Tracking

None beyond the constitution.
