# Implementation Plan: Long-running tool calls through MCP tasks

**Branch**: `138-tasks-extension` | **Date**: 2026-11-28 | **Spec**: [spec.md](spec.md)

## Summary

mcpproxy becomes a task receiver for its clients and a task requestor towards its upstreams. A client's task is always a **proxy task** with an id minted by mcpproxy and bound to the caller's principal and surface. Behind it the work runs either as a background synchronous call (**proxy-run**, any upstream) or as an **upstream task** (upstream declared task support and the tool allows it). Admission gates run in the request before a task exists; send-time gates run unchanged inside the task. The registry's first terminal transition writes the one activity row. Both protocol eras are modelled in a leaf package so the 2026 extension is a translation once Spec 058 lifts each leg's pin.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: `github.com/mark3labs/mcp-go` v1.6.0 (2025 task types only; see spec "Ground truth"). No new dependencies.
**Storage**: none (in-memory registry, D14). Activity rows through the existing `SaveActivity`.
**Testing**: `go test -race`; fixture upstreams built with mcp-go `server.AddTaskTool` / `WithTaskCapabilities` (2025) for PR-3; raw JSON fixtures for the 2026 shapes.
**Target Platform**: personal and server editions.
**Constraints**: no change to the synchronous path's responses; one goroutine per running task; bounded memory and work (D16).
**Scale/Scope**: new `internal/mcptasks` (PR-1, PR-2 registry), new `internal/server/mcp_tasks_*.go` files (PR-2..4), `internal/upstream/{core,managed}` task calls (PR-3), `internal/config` (PR-2), docs.

## Constitution Check

| Principle | Status | Note |
|---|---|---|
| I. Performance at Scale | PASS | One goroutine per running task, bounded by `max_active`; retained results bounded by count and bytes; polls are map lookups; upstream polling ≥ 1 s. |
| II. Actor-Based Concurrency | PASS | The registry owns its state behind one mutex and per-task done channels; waiters select on the done channel and their request context, never holding the lock. Terminal transitions are compare-and-set under the lock. |
| III. Configuration-Driven | PASS | One `tasks` object, hot-reloaded, default off (D15). |
| IV. Security by Default | PASS | Two-stage gates (D7), principal + surface binding (D4), uniform not-found (FR-015), 128-bit ids (FR-006), no upstream ids and no proxy ids in records (FR-022, FR-028), limits (D16), input only to a waiter that holds the handle (D17). |
| V. TDD | PASS | Each PR starts with failing tests (see PR breakdown). |
| VI. Documentation Hygiene | PASS | New `docs/features/tasks.md` (PR-2), config reference, `docs/features/activity-log.md` (task metadata), CLAUDE.md Recent Changes per PR. |
| Core + Tray split | PASS | Tray untouched. |
| 3-layer upstream | PASS | Upstream task support is detected in `core` from the initialize result; task calls go through `managed` admission into `core` send gates; `cli` is untouched. |

Post-design re-check: PASS.

## Design

### D-A. Protocol model (`internal/mcptasks`, PR-1)

A leaf package with no mcpproxy imports (only mcp-go `mcp` types and the stdlib):

- **Constants**: `ExtensionID`, `RelatedTaskMetaKey`, `ClientCapabilitiesMetaKey`, the method names of both eras including `tasks/update` (missing from mcp-go), `NotificationStatusLegacy`, `NotificationTasks`, `CodeMissingRequiredClientCapability = -32021`, `ResultTypeTask`.
- **`Era`**: `EraNone`, `EraCore2025`, `EraExtension2026`. **`Status`**: the five statuses with `Valid()` and `IsTerminal()`.
- **`Task`**: era-neutral state: id, status, status message, created/updated times, TTL (`*time.Duration`, nil = unlimited), poll interval, and the terminal or input payload (`Result json.RawMessage`, `Error *RPCError`, `InputRequests map[string]json.RawMessage`), validated so a payload appears only on its own status.
- **Codec**: `EncodeCreateResult(era, Task)`, `EncodeGetResult(era, Task)`, `DecodeTask(era, raw)`, `FromLegacy` / `ToLegacy`. 2025: wrapped create, flat get without payload, `ttl` always present (null = unlimited). 2026: flat with `resultType`, `ttlMs` / `pollIntervalMs`, payload on the terminal get.
- **`ParseToolCallResponse(raw)`**: classifies a raw `tools/call` result as a plain result or a task handle of either era; a response that claims to be a task but does not decode is an error. FR-014 builds on it.
- **`DetectSupport(caps, protocolVersion) Support`**: `Support{Era, ToolCalls, Cancel, List}`; each era reads only its own declaration.
- **`ToolSupport`** and `ParseToolSupport`: the Spec 137 stored values.
- **`Decide(RouteInput) Route`**: the whole route rule as one pure function. `TaskRequested` means the client sent `params.task` **and** the session is task-capable (FR-002); `Tool` is the resolved target's stored value.

  | Enabled ∧ eligible | Tool support | Forwarding available | Upstream tool-call tasks | Task requested | Route |
  |---|---|---|---|---|---|
  | no | – | – | – | – | `sync` |
  | yes | `forbidden` | – | – | yes | `refuse` protocol `-32601` |
  | yes | `forbidden` | – | – | no | `sync` |
  | yes | `required` | no (before PR-3) | – | – | `sync` (Spec 137 FR-031; `params.task` ignored) |
  | yes | `required` | yes | yes | yes | `upstream_task` |
  | yes | `required` | yes | yes | no | `await_upstream_task` (D9) |
  | yes | `required` | yes | no | – | `refuse` tool error (FR-012) |
  | yes | `optional` | yes | yes | yes | `upstream_task` |
  | yes | `optional` | – | – | no | `sync` |
  | yes | `optional` (no upstream tasks or no forwarding), `absent`, `unknown` | – | – | yes | `proxy_task` |
  | yes | `absent`, `unknown` | – | – | no | `sync` |

- **Ids and clamps**: `NewTaskID()` = `mcp_tsk_` + 32 lowercase hex from `crypto/rand`; `ValidTaskID`; `TaskRef(id)` = first 16 hex of SHA-256 (FR-022); `ClampTTL`, `ClampPollInterval` (1 s – 30 s, default 5 s).

No caller in PR-1; the package is exercised by its tests only.

### D-B. Proxy task registry (PR-2)

`internal/mcptasks/registry.go`, still a leaf: the binding is opaque strings, the work is a closure.

- **Create**: `Registry.Create(binding, ServerKey, ttl, run func(ctx) Outcome, record Record) (Task, error)`. Under the lock: read the enabled flag (FR-001 ordering), reserve the per-principal and global slots (FR-008), store the entry, start the worker. `Outcome` = the final `CallToolResult` JSON or a JSON-RPC error plus the activity fields the worker computed. `Record` = attribution captured in the request (request id, work session, principal, server, tool, arguments summary) before the hand-off.
- **Worker**: runs `run` with a context from `context.WithoutCancel(requestCtx)` plus the task's own cancel and TTL deadline; recovers panics into a `failed` outcome; on return it offers the outcome to the entry and releases its slots. Slots are released only here (D16), so a cancelled task whose work is still unwinding keeps its slot.
- **Terminal transition**: `finish(entry, status, outcome, endedBy)` is compare-and-set under the lock: the first of worker completion, cancel, TTL, `CancelServer` and `Close` wins, closes the done channel and calls `OnEnd(entry)` exactly once, outside the lock. `OnEnd` (server glue) writes the activity row from `Record` + outcome (FR-021). A later worker return is discarded except for releasing slots.
- **Reads**: `Get`, `Wait(ctx, binding, id)` (at most 4 waiters per task), `Cancel(binding, id)`; each looks up by id and compares the binding; a mismatch or malformed id is `ErrNotFound` (FR-015).
- **Retention**: ended entries in an LRU by end time, bounded by `max_retained` and `max_retained_bytes` (size of the stored outcome); TTL sweeper (one goroutine, ticker); forgotten ids go to a tombstone set of 4096 `{id, binding}` (FR-019).
- **`CancelServer(serverKey)`** (FR-020), **`Close(ctx)`** (shutdown).

### D-C. Client-facing glue (PR-2)

`internal/server/mcp_tasks_*.go`.

- **Capability (FR-002)**: an `AddAfterInitialize` hook (the hooks at `mcp.go:785`) sets `result.Capabilities.Tasks` when tasks are enabled, the negotiated version is `2025-11-25` and the session is a Streamable HTTP session, and records the session id in a task-capable set; `AddOnUnregisterSession` removes it. No wire rewrite of `initialize`.
- **Interceptor** in front of each client-facing Streamable HTTP transport (a test lists the mounted routes and requires it on each). It parses each POST body with mcp-go's envelope types (single message; a malformed body or a batch passes through unchanged so mcp-go answers as today) and:
  - `tasks/get|result|cancel`: first runs the transport's own checks with the `ping` probe used by `skills_native.go` (a refusal is replayed unchanged), then requires the session to be task-capable (else `-32601`), resolves the binding (principal from the request's auth, surface from the mount) and answers from the registry. `tasks/list` → `-32601`.
  - `tools/call`: removes `params.task` always (D3: mcp-go would route by the tool's `Execution`); when the session is task-capable, it puts a **task request cell** `{ttl, binding}` in the request context. The body is re-encoded with only that member removed.
  - Everything else passes through untouched.
- **Response seam**: the interceptor wraps the response writer only for a `tools/call` that carried a cell. The wrapper is framing-aware: for `application/json` it buffers the single response; for `text/event-stream` it forwards every event as it arrives (flushing), and holds only the event that carries the JSON-RPC response with the request's id. If, when that response is written, the cell holds a created task, the response's `result` is replaced by the `CreateTaskResult`; otherwise it is forwarded byte for byte. There is no in-band marker, so no upstream content can forge a handle; refusals are untouched, which gives FR-004 by construction. Tests run the production stateful transport with JSON and SSE framings and with notifications interleaved before the reply.
- **Two-stage hand-off**: the seam exists once per call entry point: `handleCallToolVariant`, `makeDirectModeHandler` (which also serves `/mcp/s/<server>`) and `handleCodeExecution`. Each handler runs admission unchanged up to its dispatch point; there `taskHandoff(ctx, prepared)` reads the cell and `Decide`. For a task route it captures `Record`, transfers ownership of request-held resources (the `code_execution` pool permit) to the closure, calls `Registry.Create`, writes the created task into the cell and returns a placeholder result (replaced by the response seam). The closure is the remainder of the handler: the managed dispatch with its own send-time checks (D7), the incarnation check, response processing, and the computation of the activity fields, but not the activity write (D-B). The synchronous emit path is unchanged for sync routes. Guard tests: an AST test that each entry point calls `taskHandoff` exactly once before its dispatch, and behaviour tests for queueing at managed admission, a review change between admission and send, and pool exhaustion.
- **Listing (FR-003)**: eligible built-ins and upstream tools are registered with `Execution{TaskSupport: optional}` per D10. Toggling rebuilds registrations and sends `list_changed` once.
- **Binding**: principal = the Spec 124 principal key (`worksession_resolve.go`) or the anonymous principal; surface = a canonical key from a table of mounts (`default`, `all`, `code`, `call`, `profile:<slug>`, `server:<name>`), with aliases and the `/mcp/oauth/...` addresses mapped to the surface they serve.
- **Logging**: task refs only (FR-022/023); the request logger drops the `Mcp-Name` header value.

### D-D. Upstream tasks (PR-3)

- **Support**: `core.Client` records `mcptasks.DetectSupport` from each initialize result with the connection epoch and session generation; `managed.Client` exposes it.
- **Calls**: `managed.Client.CallToolTask(ctx, req, ttl)` goes through the same managed admission and identity checks as `CallTool`, then `core.Client.CallToolTask`, which runs the same send gate, sends `tools/call` with `params.task` through the raw request path, and decodes with `ParseToolCallResponse` before any typed decode. `core.Client.CallTool` also switches to a raw decode first, so an unsolicited handle becomes an error (FR-014). `GetTask`, `TaskResult`, `CancelTask` use mcp-go's client methods under the send gate, each with a 30 s deadline, and each first checks that the client, epoch and session generation still match the task's; a mismatch ends the task `upstream_reset` (FR-013).
- **Closure** (in `internal/server/mcp_tasks_upstream.go`, so the final result runs the same server-side processing function as a synchronous result, FR-011): create with TTL = remaining proxy TTL; if the proxy task ended before the handle arrived, cancel the late handle (best effort) and stop; open one `tasks/result` (it returns at the terminal state and carries input requests, D17); poll `tasks/get` at the clamped interval for status and status message; on cancel send `tasks/cancel` with a 5 s cleanup deadline on the same session. Egress rewriting (FR-028) is one function applied to the stored outcome and to relayed messages.
- **Awaited** (D9): the same closure run inside the request under `call_tool_timeout`, mode `awaited`, with no registry entry exposed to the client; the activity row is the synchronous one with `task.mode: awaited`.
- Needs Spec 137 PR-1's stored `task_support` (already needed by PR-2).

### D-E. Input during a task (PR-4)

- The upstream side: the open `tasks/result` stream of an upstream task receives the upstream's related requests. A reverse index keyed by (server, client, epoch, session generation, upstream id) maps them to the proxy task; an unknown or duplicate key is declined.
- The client side: each waiting downstream `tasks/result` registers itself on its proxy task with its session's declared client capabilities. The relay (`internal/clientrelay`) gets a task resolver: a matched request is sent as a server-to-client request on the waiter's stream (the related-task meta rewritten to the proxy id), its answer goes back to the upstream. With no waiter, the request is held until one registers or the relay timeout passes, then declined; the proxy task status shows `input_required` meanwhile.
- Proxy-run tasks keep today's relay rule (the creating request's session; declined when gone).

### D-F. 2026 era (PR-5a client leg after Spec 058 T041; PR-5b upstream leg after T044)

- **PR-5a**: the capability hook declares `extensions[ExtensionID]` on a modern session (and on `server/discover`); the interceptor reads the per-request capability on `tools/call` and on every task method, checks `Mcp-Name`, answers `tasks/get` / `tasks/update` / `tasks/cancel` with the 2026 shapes and `tasks/result` / `tasks/list` with method not found, and `-32021` for a `required` tool without the capability. `tasks/update` passes FR-015 like any task method.
- **PR-5b**: the upstream calls declare the extension per request only on task routes, accept an immediate result or a handle, take the terminal outcome from `tasks/get`, and send `Mcp-Name`.
- **Mixed eras** (FR-027): a translation table between legacy related requests and `inputRequests` entries keyed by proxy-minted keys, with outstanding-key validation and duplicate-answer refusal. Tests cover each supported pair.

## PR breakdown

| PR | Scope | Tests first |
|---|---|---|
| PR-1 | D-A. No behaviour change, no caller. | every row of the route table plus `absent`/`unknown`; codec round trips 2025 ↔ neutral ↔ 2026 incl. nil TTL, terminal payloads and `input_required`; spec examples decoded verbatim; `ParseToolCallResponse` on plain results, both task shapes, `isError`, malformed input; `DetectSupport` per era; id shape, `TaskRef`, clamps. |
| PR-2 | D-B, D-C, config `tasks.*` (5 wiring points), `docs/features/tasks.md`, activity-log docs. Needs Spec 137 PR-1. | registry: binding mismatch = unknown id, limits and slot release only at worker exit, retention bounds, TTL expiry and owner-only expired answer, cancel running vs ended, races (cancel vs completion/TTL/server change: one `OnEnd`), `Wait` limit and caller cancel, panic; e2e over Streamable HTTP: US1, US3 matrix, listing with and without tasks, capability only on task-capable sessions, task methods `-32601` elsewhere, `tasks/list` not found, FR-016 wire fixtures, hot disable keeps handles usable, one activity row per ending, shutdown cancel, logs carry refs only; response seam with JSON and SSE framings; AST hand-off guard and route-list test. |
| PR-3 | D-D. Needs PR-2. | fixture upstream with mcp-go task tools: US2 1–6; unsolicited handle → error on an ordinary call; client / epoch / session-generation change → `failed` / `upstream_reset`; cancel before the handle arrives; lost create response; awaited timeout cancels upstream; egress: upstream id absent from results, errors, logs and rows for detached and awaited calls; output policy and response limits applied to upstream-task results. |
| PR-4 | D-E, `closes #2043`. Needs PR-3. | US4 1–4 with an upstream that elicits only on the `tasks/result` stream; two clients of one principal; duplicate upstream ids on one connection; stale session generation; trust checks unchanged. |
| PR-5a / PR-5b | D-F, blocked on Spec 058 T041 / T044. | 2026 fixtures for US5 on that leg; mixed-era pairs; missing per-request capability; `Mcp-Name` mismatch. |

## Risks

- **Interception drift**: a new client-facing endpoint without the interceptor would not offer tasks; worse, mcp-go would route a `params.task` there to its own engine if a tool on it listed `execution`. The route-list test requires the interceptor on every mounted Streamable HTTP route, and listings add `execution` only through the D-C projection.
- **Hand-off seam drift**: a new call entry point without a hand-off would ignore the task cell and run synchronously (safe, but invisible). The AST guard catches it.
- **Upstream 2025 tasks are session-bound**: a reconnect loses them; FR-013 makes the ambiguity explicit instead of retrying.
- **mcp-go upgrade**: if mcp-go adds the 2026 shapes or changes how `handleToolCall` routes `params.task`, PR-1's codec and the D3 stripping keep their tests.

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
├── ids.go                    # NewTaskID, TaskRef, clamps
└── registry.go               # PR-2

internal/server/mcp_tasks_intercept.go   # PR-2
internal/server/mcp_tasks_handoff.go     # PR-2
internal/server/mcp_tasks_upstream.go    # PR-3
internal/upstream/core/tasks.go          # PR-3
internal/upstream/managed/tasks.go       # PR-3
docs/features/tasks.md                   # PR-2
```

## Complexity Tracking

None beyond the constitution.
