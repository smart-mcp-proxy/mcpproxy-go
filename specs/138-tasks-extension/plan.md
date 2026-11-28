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
| IV. Security by Default | PASS | Two-stage gates (D7), principal + surface binding with current reach (D4, FR-015), uniform not-found, 128-bit ids (FR-006), no upstream ids towards clients and refs in records (FR-022, FR-028), limits (D16), task input declined until its addendum (D17). |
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
- **`Decide(RouteInput) Route`**: the whole route rule as one pure function. `TaskRequested` means the client sent an explicit `params.task` **and** the session is task-capable (FR-002). The rows are in precedence order: disabled, then ineligible, then `forbidden`, then `required`, then the rest. "Enabled" is read twice: here, and again under the registry lock when a public task or an awaited call reserves its slot; a disable that wins there turns the route into `sync` (FR-004). Route refusals (`refuse`) are applied after admission, so the rate refusal comes first. `Tool` is the resolved target's stored value. The 2026 opt-in (per-request capability, which signals support, not a request) gets its own input and rows in the 2026 addendum (FR-027); PR-1 models only the 2025 rule.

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

`internal/mcptasks/registry.go`, still a leaf: the binding and server key are opaque strings, the work is a closure.

- **Create**: `Registry.Create(binding, principalKey, serverKey, ttl, run func(ctx) Outcome, record Record, exposed bool) (Pending, error)`. `binding` (principal + surface) authorises lookups; `principalKey` alone is the quota key, so one credential shares one allowance across surfaces. Under the lock: read the enabled flag (FR-001 ordering; disabled → `ErrDisabled`, the caller continues synchronously), reserve the per-principal and global slots (FR-008), store the entry, start the worker. `exposed` is false for an awaited call (no handle). `Outcome` = the final `CallToolResult` JSON or a JSON-RPC error plus the activity fields the worker computed. `Record` = attribution captured in the request (request id, work session, principal, server, tool, arguments summary) before the hand-off.
- **Publication**: `Pending` carries an immutable `working` snapshot for the create response and `Settle(written bool)`, which the response seam calls exactly once (written, write failed, or request ended; a deferred settle covers every path). The slot is released when both the worker has returned and the entry is settled (D16); an unsettled entry is never forgotten (by retention or TTL). A TTL that passes before settling cancels the work if it is still running (an ended task keeps its outcome); the response seam then writes the FR-005 expiry error instead of the handle, and the record is forgotten when it settles. An unexposed (awaited) entry is settled when its request returns.
- **Worker**: runs `run` with a context from `context.WithoutCancel(requestCtx)` plus the task's own cancel and TTL deadline; recovers panics into a `failed` outcome; on return it offers the outcome to the entry.
- **Terminal transition**: `finish(entry, status, outcome, endedBy)` is compare-and-set under the lock: the first of worker completion, cancel, TTL, `CancelServer` and `Close` wins, closes the done channel and calls `OnEnd(entry)` exactly once, outside the lock. `OnEnd` (server glue) writes the activity row from `Record` + outcome (FR-021). A later worker return is discarded except for releasing its share of the slot.
- **Reads**: `Resolve(binding, id) (Handle, error)` has no side effects: it looks up an exposed entry (or a tombstone) by id, compares the binding and returns its server key; a mismatch or malformed id is `ErrNotFound`. The glue then checks current reach (FR-015) and only after that calls `Get(h)`, `Wait(ctx, h)` (at most 4 waiters per task) or `Cancel(h)` on the same handle, so a caller without reach can neither cancel nor take a waiter slot. A waiter holds only the handle while it waits. When the task ends, `Deliver(h)` re-resolves the entry under the lock and reserves its outcome bytes against `max_retained_bytes` and one of the 64 delivery slots before handing out the payload; if the budget is full the waiter waits (holding nothing but the handle and its waiter slot, at most 30 s), re-resolves after waking, and a cancelled waiter releases its slot at once. The glue re-checks reach before serving.
- **Retention**: ended, settled entries in an LRU by end time, bounded by `max_retained` and `max_retained_bytes` (size of the stored outcome). An outcome handed to a `tasks/result` writer is reference-counted and stays charged to `max_retained_bytes` until the write ends, even if its entry is forgotten meanwhile; a delivery that would exceed the budget waits for one to finish; TTL sweeper (one goroutine, ticker); forgotten ids go to a tombstone set of 4096 `{id, binding, serverKey}` (FR-019).
- **`CancelServer(serverKey)`** (FR-020), **`Close(ctx)`** (shutdown).

### D-C. Client-facing glue (PR-2)

`internal/server/mcp_tasks_*.go`.

- **Capability (FR-002)**: an `AddAfterInitialize` hook (the hooks at `mcp.go:785`) sets `result.Capabilities.Tasks` when tasks are enabled, the negotiated version is `2025-11-25` and the transport is Streamable HTTP. No wire rewrite of `initialize` and no per-session state: whether a later request is task-capable is read from its own `Mcp-Protocol-Version` header and transport (FR-002), so a valid session never loses task methods to a cache bound, and stateless session managers (`/mcp/s/<server>`, `mcp_single_server.go`) need nothing extra.
- **Stripping (FR-004)**: an `AddBeforeCallTool` hook, which mcp-go runs on every transport with the decoded request by pointer before `handleToolCall` routes it, sets `params.task` to nil. When the request is task-capable (Streamable HTTP and `server.RequestProtocolVersion(ctx) == 2025-11-25`) and tasks are enabled, it stores the opt-in and TTL in the request's **task cell** (below); everywhere else, stdio included, it only drops it. This uses the SDK's own decoding, so no spelling or size variant reaches the native engine. Listings carry `execution` only through the D-C projection.
- **Interceptor** in front of each client-facing Streamable HTTP transport (a test lists the mounted routes and requires it on each). For every POST it puts an empty task cell in the request context. A POST whose body (read within the transport's existing body limit) is a single JSON-RPC request with a non-null id and method `tasks/get|result|cancel|list` is a task method; anything else, including notifications with those names, batches and malformed bodies, passes through to mcp-go unchanged (mcp-go answers `-32601`, since no task capability is set, or ignores a notification). The interceptor also watches `notifications/cancelled`: one whose `requestId` names an intercepted `tasks/result` waiting on the same session and binding releases that waiter with `-32800` (the notification is still passed to mcp-go); a test checks that only that waiter is released, not the task and not a waiter with the same request id on another session. For a task method the interceptor first runs the transport's own checks by sending the request through the production transport with its method replaced by `ping` (the pattern of `skills_native.go`, with a recorder that accepts the JSON or the SSE framing and implements `http.Flusher`); a refusal is replayed unchanged, a success is discarded. It then requires a task-capable request (else `-32601`), resolves the binding and the current reach of the task's server (FR-015) and answers from the registry. Reach is a **fresh snapshot**: the credential re-resolved, the token's server scope, the URL profile as the configuration defines it now (not the scope injected when the POST entered, `server.go:3289-3301`), a `set_profile` selection held for the validated session id (`profile_resolver_v3.go`) and the Spec 118 pin. It is taken before any registry mutation (D-B `Resolve`) and again right before an outcome is released after a wait. Tests narrow the URL profile, change a `set_profile` selection, reduce a token's scope and revoke the token while a waiter is blocked. `tasks/list` → `-32601`. Tests cover a stateful session with each framing, a probe refusal (bad session, missing auth), and task-method notifications that change nothing.
- **Response seam**: the response writer wrapper looks at the task cell when the handler's response is written. An empty cell (every synchronous call, every admission refusal) passes the response through byte for byte with no buffering. A filled cell holds a typed **hand-off decision**: either a pending task (the response's `result` is replaced by the `CreateTaskResult` built from the `Pending` snapshot, then `Settle` is called with the write's outcome) or a protocol error (the response becomes that JSON-RPC error: `-32601` for `forbidden`, the limit error). Every task response write gets a 30 s write deadline (MCP routes clear the server's write deadline, so it is set per response), and the FR-005 TTL check runs when the response is committed. For `application/json` the single body is rewritten before headers are committed; for `text/event-stream` every event is forwarded as it arrives (flushing) and only the event carrying the JSON-RPC response with the request's id is rewritten. There is no in-band marker, so no upstream content can forge a handle. Tests run the production stateful transport with JSON and SSE framings and with notifications interleaved before the reply, assert the exact envelopes, and cover a blocked and a failed write under retention pressure.
- **Hand-off**: the seam exists once per eligible entry point: `handleCallToolVariant` and `makeDirectModeHandler` (which also serves `/mcp/s/<server>`); `handleCodeExecution` is not eligible (D6). Each handler runs admission unchanged up to its dispatch point; there `taskHandoff(ctx, prepared)` reads the cell and `Decide`. A `sync` route changes nothing: the rate charge stays where it is today, in managed admission, after the manager's own refusals. For a task route, an awaited call and a route-table refusal (`-32601`, the FR-012 error) the hand-off first takes the agent-token rate charge (D7; a refusal is the synchronous refusal, so an over-budget caller never sees `-32601` or the FR-012 error); for a task route it then captures `Record`, calls `Registry.Create` with a closure that dispatches with a "charged" marker so managed admission skips the charge for that one dispatch, writes the decision into the cell and returns a placeholder result. On `ErrDisabled` the handler continues synchronously with the same marker (charged once). Route selection uses the dispatch prepared by admission: `handleCallToolVariant` already pins the epoch certified by its identity check (`mcp.go:3719-3730`); the task-support snapshot (D-D) is read for that same client and epoch, and a snapshot of another tuple makes the route `sync`, which then fails or succeeds exactly as the synchronous call would. Test: a reconnect between identity admission and snapshot capture. A limit refusal is written to the cell as a protocol error. The closure is the remainder of the handler: the managed dispatch with its own send-time checks (D7), the incarnation check, response processing, and the computation of the activity fields, but not the activity write (D-B). Managed admission keeps charging every other dispatch, `code_execution` sub-calls included.
- **Task input before PR-4 (FR-024)**: `internal/clientrelay` classifies every upstream server-to-client request first, on the raw message before any decoding that can drop `_meta` (the GET-stream `roots/list` branch builds an empty request today, `relay.go:222-252`): related-task metadata present, mapped or not, or arrival on an exchange of an upstream task → declined before the ordinary resolver runs. Tests: elicitation, sampling and `roots/list` with an unmapped id on each ingress; two sessions of one principal.
- **Proxy-run relay (FR-025)**: the background context keeps the creating request's session object (`context.WithoutCancel`), which the relay would otherwise treat as a live caller (`clientrelay/relay.go:306-373`). The closure installs a liveness check: a relayed request is sent only while that session id is still registered with the transport's session store; otherwise it is declined, never redirected. Tests: relay to the live creating session; refusal after it disconnected; no delivery to a second session of the same principal.
- **Activity**: `OnEnd` writes through the same activity service entry point as the synchronous emit (not `SaveActivity` directly), so the post-call sensitive-data scan runs on the task's row; tests cover a completed task and one cancelled before its worker returned.
- **Queue sheds**: a queue shed inside a task becomes the task's outcome; the concurrency-rejection recorder (`runtime/concurrency_rejections.go`) is told the row belongs to the task, so only `OnEnd` writes it; the rejection metric is unchanged.
- **Guard tests**: an AST test that each eligible entry point calls `taskHandoff` exactly once before its dispatch; behaviour tests for a token-rate refusal (no handle), exhausted budgets on a synchronous path and on `code_execution` sub-calls (still charged), a queue shed inside a task (one row), and a review change between admission and send.
- **Listing (FR-003)**: eligible built-ins and upstream tools are registered with `Execution{TaskSupport: optional}` per D10. Toggling, and (from PR-3) a change of an upstream's declared task support, rebuild registrations and send `list_changed` once.
- **Binding**: task principal per D4: the Spec 124 principal key (`worksession_resolve.go`) for agent tokens, OAuth logins and server-edition users; `apikey:` + SHA-256 of the presented API key for the API key (the work-session principal is the bare auth type there, `workspace.go:152-191`); `anonymous` for a request with no credential, distinguished explicitly although its auth type is admin (`auth/context.go`). Tests: anonymous vs API key on one surface, key replacement; surface = a canonical key from a table of mounts (`default`, `all`, `code`, `call`, `profile:<slug>`, `server:<name>`), with aliases and the `/mcp/oauth/...` addresses mapped to the surface they serve.
- **Logging**: task refs only (FR-022/023); the request logger masks the client's `Mcp-Name` value and does not log task-method bodies.

### D-D. Upstream tasks (PR-3)

- **Support**: `core.Client` records `mcptasks.DetectSupport` from each initialize result inside the same session-generation transition that installs the session (connect and in-place `ReinitializeSession`), so support and generation always change together; `managed.Client` exposes them.
- **Snapshot**: route selection reads one `TaskSupportSnapshot{Support, Client, Epoch, Generation}` from `managed.Client`; it is passed through managed admission to the send gate and stored with the task. A failed in-place reinitialisation advances the generation, so the snapshot no longer matches. Cleanup sends `tasks/cancel` only when `Support.Cancel` is true.
- **Calls**: `managed.Client.CallToolTask(ctx, req, snapshot, ttlFn)` goes through the same managed admission and identity checks as `CallTool`, then `core.Client.CallToolTask`, which under the send gate checks that the live tuple equals the snapshot's, computes the TTL with `ttlFn` (the proxy task's remaining TTL), refuses to send when the task has already ended, sends `tools/call` with `params.task` through the raw request path, and decodes with `ParseToolCallResponse` before any typed decode. The create has its own 30 s response lifetime, detached from the task's cancellation, so a handle that arrives after a cancel is still read and then cancelled. `core.Client.CallTool` also decodes raw first, so an unsolicited handle becomes an error (FR-014). `GetTask`, `TaskResult` (called once, after a `completed` or `failed` `tasks/get`, so it returns at once) and `CancelTask` use mcp-go's client methods under the session gate (the lock that orders sends against reinitialisation) but not the tool-dispatch checks (D12), with a 30 s deadline; each checks, inside the gate at the send, that the client, epoch and generation still match the task's (mismatch → `upstream_reset`, FR-013), and is never retried. A response that arrives for a superseded generation is discarded. An upstream `cancelled` ends the task `cancelled` / `upstream` without a result fetch. Tests: reinitialise between enqueue and send of a create, and between the terminal poll and the result send, with the id reused on the new session. No upstream call is long-lived, so no task call holds the gate against polling, cancellation or reinitialisation for longer than one request.
- **Mapping**: upstream ids are claimed atomically per (client, epoch, generation) in one operation used for every returned handle, late handles included; the claim is held through polling and cleanup. A handle already claimed by another live task fails the new task and is never cancelled; a race test has a cancelled create return a live task's id.
- **Closure** (in `internal/server/mcp_tasks_upstream.go`, so the final result runs the same server-side processing function as a synchronous result, FR-011): create; if the proxy task ended before the handle arrived, cancel the late handle (best effort) and stop; poll at the clamped interval; on terminal fetch the result once; on cancel send `tasks/cancel` with a 5 s cleanup deadline on the same session.
- **Awaited** (D9): the same closure under a registry entry created with `exposed: false`; the request waits on the entry's done channel, `call_tool_timeout` or its own end, whichever is first. On timeout or request end it calls the entry's internal cancel (terminal transition `cancelled` / `timeout`, which cancels the worker's context, so a queued create is not sent, a pending create's late handle is cancelled and a running upstream task gets `tasks/cancel`), returns the synchronous timeout error and settles the entry. The slot is released when the worker's bounded cleanup returns. The single row comes from `OnEnd` with `task.mode: awaited`. Tests: timeout while queued, before the handle and after it, each releasing the slot.
- **Typed outcome**: `core` returns task outcomes as `mcptasks` values decoded from the raw response (`Result json.RawMessage` or `*RPCError` with code, message and data), separately from transport errors and deadlines; the server's synchronous Go-error rendering into `isError` results (`mcp.go:3930-3964`) is not used for them. Tests: a failed upstream task with structured error data vs a transport failure and a deadline during the result fetch.
- **Egress (FR-028)**: the closure removes related-task metadata and rewrites task objects naming the upstream task in the outcome before it runs the existing response processing; the payload is untouched (D2). The stored outcome carries no proxy id; the response seam adds `_meta[related-task] = {taskId: <proxy id>}` when it serves `tasks/result`, so history, the response cache (`content_forward.go`, `read_cache`) and activity never see it. Test: force truncation of a task result, redeem the cache page, and find no proxy id; a fixture whose upstream id equals `text` passes through unchanged payload.
- **Quarantine retirement (D12)**: a config commit that retires the client (`manager_generation.go`) ends its upstream tasks `upstream_reset`; nothing is sent on the replacement client. Test through the real quarantine commit path.
- Needs Spec 137 PR-1's stored `task_support` (already needed by PR-2). REST / Web UI projections are not changed here (D10).

### D-E. Input during a task (PR-4)

`specs/138-tasks-extension/addendum-input.md`, written and reviewed before PR-4's code, under the D17 invariants. It must settle: how each upstream transport proves an input request belongs to a task's exchange (Streamable HTTP request stream; stdio has no per-request exchange, so task input there stays declined unless the addendum finds an equivalent); when the single upstream `tasks/result` per task is opened (on `input_required`) and that a terminal poll never opens a second; the proxy-owned downstream sender on a waiting `tasks/result` (SSE response, server-minted ids); answer binding to the waiter's principal, surface, session and request id, validated before an atomic claim; the awaited-call path through the live creating request; budgets and cleanup.

### D-F. 2026 era (PR-5a, PR-5b)

`specs/138-tasks-extension/addendum-2026.md`, written and reviewed before PR-5a's code, covering the FR-027 list, the modern probe (`server/discover`, original-method header validation, HTTP status mapping before headers are committed), and separate tasks for each mixed-era pair.

## PR breakdown

| PR | Scope | Tests first |
|---|---|---|
| PR-1 | D-A. No behaviour change, no caller. | every row of the route table plus `absent`/`unknown`; codec round trips 2025 ↔ neutral ↔ 2026 incl. nil TTL, terminal payloads and `input_required`; spec examples decoded verbatim; `ParseToolCallResponse` on plain results, both task shapes, `isError`, malformed input; `DetectSupport` per era; id shape, `TaskRef`, clamps. |
| PR-2 | D-B, D-C, config `tasks.*` (5 wiring points), `docs/features/tasks.md`, activity-log docs. Needs Spec 137 PR-1. | registry: binding mismatch and lost reach = unknown id (also for tombstones), limits, slot release only when worker returned and entry settled, unsettled entries not evicted, retention bounds, TTL expiry and owner-only expired answer, cancel running vs ended, races (cancel vs completion/TTL/server change: one `OnEnd`), `Wait` limit and caller cancel, panic, `ErrDisabled`; e2e over Streamable HTTP: US1, US3 matrix, listing with and without tasks, capability only on task-capable sessions, task-capable requests by header and `-32601` elsewhere, fresh reach after a blocked wait, task principal cases, `params.task` stripped on stdio and on `code_execution`, FR-016 wire fixtures, hot disable keeps handles usable from a session opened after the disable, send-time refusals of both shapes, token-rate refusal, queue shed, one activity row per ending, shutdown cancel, logs carry refs only; probe and response seam with JSON and SSE framings, blocked and failed writes, write deadlines, `notifications/cancelled` for a waiter; task-input guard on every ingress; AST hand-off guard and route-list test. |
| PR-3 | D-D. Needs PR-2. | fixture upstream with mcp-go task tools: US2 1–6; unsolicited handle → error on an ordinary call; client / epoch / generation change (incl. in-place reinitialisation racing a send and a poll) → `failed` / `upstream_reset`; support captured with the generation; a queued create near expiry (TTL recomputed at send, ended task not sent); cancel after send before the handle arrives; lost create response; a create returning an id mapped to a live task; awaited timeout before and after the handle arrives, server change during an awaited call, awaited calls at the slot limit, one row each; listing of a `required` tool follows the live declaration across reconnects; related-task metadata rewritten (detached) or removed (awaited) while the payload is untouched; no proxy id in history, cache, rows or logs; quarantine commit retiring the client → `upstream_reset`; output policy and response limits on upstream-task results; task-related upstream input declined on SDK callbacks, the GET stream and stdio. |
| PR-4 | D-E: the input addendum first, then its tests and code. `closes #2043`. Needs PR-3. | as the addendum lists; at least US4 1–4, two clients of one principal, a second credential answering on the same session, wrong exchange or metadata, waiter disconnect, budgets by count and bytes, an awaited call that needs input. |
| PR-5a / PR-5b | D-F: the 2026 addendum first. Blocked on Spec 058 T041 / T044. | as the addendum lists, per leg; each mixed-era pair in the PR that lands second. |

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

specs/138-tasks-extension/addendum-input.md   # before PR-4
specs/138-tasks-extension/addendum-2026.md    # before PR-5a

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
