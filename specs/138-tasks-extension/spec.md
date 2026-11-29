# Feature Specification: Long-running tool calls through MCP tasks

**Feature Branch**: `138-tasks-extension`
**Created**: 2026-11-28
**Status**: Draft
**Input**: GitHub issue [#2043](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/2043). A long tool call that is interrupted mid-flight is lost today. MCP tasks are the protocol answer: the server hands back a task id, the client polls, and the result can be fetched or the call cancelled later. Many tools declare `execution.taskSupport`. mcpproxy drops that declaration (fixed by Spec 137, #2042) and has no routing for any `tasks/*` method.

**Related**: Spec 058 (MCP 2026-07-28 upgrade: client-facing era pin FR-028 / T041, upstream-facing pin T044), Spec 137 (tool listing fields: `execution.taskSupport` captured, FR-029/FR-031), Spec 032/117/120 (tool quarantine and admission), Spec 124 (work sessions, one activity row per attempt), Spec 118 (pin visibility), `internal/clientrelay` (#1964-#1966 elicitation/sampling/roots relay), stale Spec 114 PR #1536 and issue #1321 (typed pending-call outcome after a timeout: tasks are the protocol-level answer to the same problem), tracker #532.

## Ground truth (checked, not assumed)

- **Protocol eras.** Both legs of mcpproxy speak the legacy era today. The client-facing surfaces serve `mcp.LegacyProtocolVersions()` (`internal/server/server.go`, `clientFacingProtocolVersions`, Spec 058 FR-028). The upstream client sends `initialize` with `LATEST_LEGACY_PROTOCOL_VERSION` = `2025-11-25` and refuses a modern answer (`internal/upstream/core/connection_lifecycle.go`).
- **Two task protocols exist.**
  - `2025-11-25` core tasks: capability `capabilities.tasks {list, cancel, requests.tools.call}`; the client opts in per request with `params.task {ttl}`; `CreateTaskResult` is `{"task": {taskId, status, statusMessage, createdAt, lastUpdatedAt, ttl, pollInterval}}`; methods `tasks/get`, `tasks/result` (blocks until terminal and returns exactly what the call would have returned; input requests of an `input_required` task are delivered on its stream), `tasks/list`, `tasks/cancel` (returns the task), notification `notifications/tasks/status`; `_meta["io.modelcontextprotocol/related-task"]`; receivers with an auth context MUST bind tasks to it.
  - `2026-07-28` Tasks extension `io.modelcontextprotocol/tasks` ([ext-tasks spec](https://github.com/modelcontextprotocol/ext-tasks/blob/main/specification/2026-07-28/tasks.md)): negotiated through `capabilities.extensions` and per-request `_meta["io.modelcontextprotocol/clientCapabilities"]`; the server alone decides to return a task; flat `CreateTaskResult` with `resultType: "task"`, `ttlMs`, `pollIntervalMs`; methods `tasks/get` (`resultType: "complete"`, carries `result`, `error` or `inputRequests`), `tasks/update` (`inputResponses`), `tasks/cancel` (empty ack, cooperative); notification `notifications/tasks` over `subscriptions/listen`; no `tasks/list`, no `tasks/result`; error `-32021` Missing Required Client Capability; `Mcp-Name` header = task id; ids MUST be unguessable and every task request MUST be authorised.
- **mcp-go v1.6.0** (`go.mod`) implements the 2025 shapes only: `mcp.Task`, `CreateTaskResult` (wrapped), `GetTask`/`TaskResult`/`ListTasks`/`CancelTask` on the client, `WithTaskCapabilities` plus an in-memory task engine on the server. Its request handler sends `tasks/*` to that engine when the capability is set, and its `handleToolCall` sends **any** `tools/call` carrying `params.task` to the engine when the registered tool's `Execution.TaskSupport` is `optional` or `required`, whether or not the capability is set; it refuses a `required` tool called without `params.task` with `-32601`. The engine binds tasks to the MCP session only, and skips the check when either side has no session id. A cancelled task's `tasks/result` there is a JSON-RPC error `-32800`. `AddBeforePing` hooks run with the validated session in their context, and `WithToolHandlerMiddleware` wraps every registered tool handler. `GetTaskResult` and `CancelTaskResult` are flat: the task's fields sit at the top level of `result`. The legacy Streamable HTTP transport does not check the `Mcp-Protocol-Version` header against the session; `server.RequestProtocolVersion(ctx)` returns the version the session negotiated, for handlers and hooks that run inside mcp-go. `AddAfterInitialize` hooks receive the `InitializeResult` by pointer, and `AddBeforeCallTool` hooks receive the decoded `CallToolRequest` by pointer on every transport before `handleToolCall` reads it (`server/request_handler.go`). There is no `tasks/update`, no `notifications/tasks` and no parsing of a flat `resultType: "task"` result: `Client.CallTool` would read one as an empty `CallToolResult`.
- **Tool declarations.** `mcp.Tool.Execution.TaskSupport` is `forbidden|optional|required`. Spec 137 PR-1 (not yet landed) stores it as `task_support` (`forbidden|optional|required|unknown|absent`) and, until this feature, forwards no `execution` member (Spec 137 FR-029); a call to a `required` tool is forwarded as a normal call and REST / Web UI mark it "not callable through mcpproxy yet" (FR-031).
- **Credentials.** The Spec 124 principal key includes the matched secret generation of an agent token, so the two secrets of a staged rotation are different principals.

## Decisions

| # | Question | Decision | Why |
|---|---|---|---|
| D1 | Which era first? | The `2025-11-25` core tasks on both legs now. The `2026-07-28` extension shapes are modelled from day one and served on a leg only when Spec 058 lifts the era pin for that leg (client leg T041, upstream leg T044). | Both legs are pinned to `2025-11-25`. |
| D2 | Whose task ids does a client see? | Always mcpproxy's own (**proxy task**). mcpproxy never accepts an upstream task id from a client, and the upstream binds its ids to mcpproxy's own upstream session, so an upstream id authorises nothing. It is removed from or replaced in the task-protocol fields mcpproxy serves (related-task metadata, task objects). The upstream's payload (content, structured content, error messages) is served and recorded unchanged, like any tool output, even if the upstream repeats its id there. Fields that mcpproxy's task code writes itself (log fields, the `task` metadata of a row) carry only the task ref. Raw upstream traffic (the upstream HTTP trace, which includes mcpproxy's own requests to the upstream, captured stderr and `tail_log`) is not rewritten. A stored outcome never contains the proxy id (the related-task metadata is added when it is served), so logs, rows, history and the response cache cannot carry a bearer id. | Upstream ids from different servers can collide and are meaningless outside mcpproxy's upstream session. Rewriting payload text would corrupt valid output. |
| D3 | mcp-go's built-in server task engine? | Not used. mcpproxy never sets `WithTaskCapabilities`, keeps its own registry and answers `tasks/*` in front of mcp-go. Because mcp-go routes `params.task` by the tool's `Execution` alone, a before-call-tool hook removes `params.task` from every decoded `tools/call` on every transport (stdio included) before mcp-go routes it. | The engine is session-bound with no principal binding, limits, `tasks/update`, activity hook or upstream mapping. |
| D4 | What is a task bound to? | The caller's **task principal** and the **surface** it was created on. The task principal is the Spec 124 principal for an agent token (with its matched secret generation), an OAuth login and a server-edition user; for the API key it is `apikey:` plus a hash of the key, so a replaced key does not inherit old handles; an unauthenticated caller is the separate `anonymous` principal, never the API-key principal. The surface is one of `default`, `all`, `code`, `call`, `profile:<slug>`, `server:<name>`; path aliases and the `/mcp/oauth/...` addresses map to the surface they serve. Not the MCP session. Every task method re-checks, with a fresh snapshot (credential, token server scope, the URL profile as configured now, a `set_profile` selection, Spec 118 pin), that the caller can still reach the task's server, and repeats that check immediately before it releases an outcome; a caller that lost reach gets "task not found". | A task must survive a reconnect, which is a new session. The 2025 spec requires binding to the auth context; the 2026 era has no sessions. |
| D5 | Anonymous callers? | Allowed (local default without `require_mcp_auth`). The task id is then a bearer secret: 128 bits from a CSPRNG, never written to logs or activity rows, which carry a non-authorising `task_ref` instead (FR-022). | The 2025 spec requires cryptographically secure ids when there is no auth context. |
| D6 | What may run as a task? | `call_tool_read`, `call_tool_write`, `call_tool_destructive`, every upstream tool on the direct surfaces and on `/mcp/s/<server>`: calls that reach exactly one upstream tool, known at admission. Not `code_execution` (a script reaches servers chosen at run time; a follow-up) and no other built-in. For the `call_tool_*` wrappers the rules of the **resolved target tool** apply (its stored `task_support`). | Those are the calls that can be long, and each has one server whose reach and lifecycle govern the task. |
| D7 | Where do the gates run? | In two stages, each exactly as the synchronous call runs it. **Admission** (in the request): authentication, profile reach and pin, server and tool quarantine, Spec 120 structural gate, intent variant, argument validation, rate limits, and the task limits. (Sensitive-data detection is not a gate today: it scans the activity row after the call; a task's single row goes through the same activity path, so it is scanned the same way.) The agent-token rate charge has exactly one point per route: a synchronous call is charged in managed admission, as today; a public task, an awaited call and a route-table refusal (`-32601`, the FR-012 error) are charged once at the hand-off, before the task or the refusal, and any later dispatch of that call (inside the task, or synchronously after a hot-disable fallback) carries a marker so managed admission does not charge it again. A refusal here is the synchronous response and no task exists. **Send** (inside the task): the dispatch pipeline's own send-time checks (managed queue, connection state, review-verdict re-check in core) run unchanged; a refusal there becomes the task's outcome in the shape the synchronous call would have returned at that point: a JSON-RPC error ends it `failed`, a `CallToolResult` with `isError` ends it `completed`; a queue shed is recorded once, as the task's row. Before sending, the task checks that the server incarnation it was admitted for is still current. | A task must never be a way around a gate. State that changes between admission and send is judged at send, as it is for a queued synchronous call today. |
| D8 | How does the work run? | **Upstream task** when the upstream declared task support for `tools/call` on its current connection and the tool's stored `task_support` is `optional` or `required`. **Proxy-run task** (the synchronous upstream call run in the background) for `absent`, `unknown`, and `optional` on an upstream without task support. A `required` tool never runs as a proxy-run task. | A proxy-run task fixes the downstream half (a dropped client) for every upstream; only an upstream task fixes the upstream half. A plain call to a `required` tool is what the tool disallows. |
| D9 | `required` tools | From PR-3, while tasks are enabled: with `params.task` → upstream task; without → **awaited call**: an upstream task run under an internal registry entry that has no handle but the same slots, terminal transition, server-change cancellation and single activity row as a task. The request waits at most `call_tool_timeout`; at the timeout it returns the synchronous timeout error and the worker cancels the upstream task (late handles included) within its bounded cleanup. On an upstream that did not declare task support, both forms are refused with a tool error naming the inconsistency, and nothing is sent. Until PR-3 (and whenever tasks are disabled) a `required` tool behaves as Spec 137 FR-031 says, and a `params.task` on it is ignored. | The 2026 spec's backwards-compatibility note: a client can drive the polling internally. |
| D10 | Listing | While enabled, eligible tools (D6) are listed with `execution.taskSupport: "optional"`, except tools stored `forbidden` (no `execution` member) and tools stored `required`, which are listed `optional` only from PR-3 and only while the upstream's current connection declares task-augmented `tools/call`; otherwise they keep Spec 137 behaviour. Listings are refreshed when that declaration changes on reconnect. The REST and Web UI "not callable" marker (Spec 137 FR-031) is owned by Spec 137 and is not changed here (follow-up there once PR-3 ships). Listings are per surface, not per session: a session that cannot use tasks may see the member and ignore it. | A proxy-run task makes every eligible tool optional; D9 makes `required` tools callable both ways. |
| D11 | `tasks/list` | Not offered on any era. | The 2026 extension removed it to stop cross-caller leaks. |
| D12 | Server change | Disabling, removing or replacing a server (new incarnation) cancels its non-terminal tasks. A later quarantine or tool change does not withhold the result of work already sent: the upstream task's control requests (`tasks/get`, `tasks/result`, `tasks/cancel`) are not tool dispatches and do not pass the tool-dispatch checks again; they are bound to the exact upstream session and handle (FR-010). A change that retires the upstream client (a quarantine commit does, `manager_generation.go`) ends its upstream tasks `failed` / `upstream_reset`; nothing is sent on the replacement client. Downstream access still passes FR-015. | Same rule as a synchronous call in flight today. |
| D13 | Activity log | One `tool_call` row per task, written by the registry when the task's terminal state is decided (first terminal transition wins), with the duration from creation to end and a `task` object in its metadata. Polls write nothing. An admission refusal is logged as today. | Spec 124 counts one row per attempt; polls are not attempts. |
| D14 | Durability | Tasks live in memory. A restart ends them; after a restart every old id answers "task not found". | Both specs allow a receiver to forget a task. |
| D15 | Default and hot toggle | Off: `tasks.enabled` defaults to `false` until PR-3 has shipped. The capability is declared in the `initialize` of sessions opened while enabled. Creation follows the live flag (FR-002): from the moment it is off, a task-capable request that carries `params.task` is refused with `-32601` before anything runs (a 2025 client that asked for a task must get a `CreateTaskResult` or an error, never a plain result); requests that are not task-capable keep ignoring `params.task`. Existing tasks keep running and stay retrievable and cancellable until their retention ends, from any task-capable request, including sessions opened after the disable. | Declaring the capability changes what clients send; a handle already issued must stay usable. |
| D16 | Resource bounds | `max_active` / `max_active_per_principal` count tasks and awaited calls that still hold a slot. A slot is held until the worker (with its bounded cleanup) has returned **and** the create response has been settled (its final write and an error-reporting flush succeeded or definitively failed, or its request ended), so a task whose handle is not yet published counts as active and is never forgotten. `max_retained` counts records: a public task reserves its record slot at admission and holds it until it is forgotten; when none is free and none can be reclaimed (an ended task that is published, past its 60 s window and has no delivery), creation is refused with the limit error before any work starts. A published task stays retrievable for at least 60 s after publication (its record is kept until `max(created + TTL, published + 60 s)`; the wire TTL is the work deadline, and keeping a record past it is allowed by both protocol eras). `max_retained_bytes` is charged for an outcome from the moment it is stored until its last reference is released; when a new outcome does not fit after reclaiming, the task ends in a fixed-size `failed` state ("result could not be retained") whose error is synthesised when served or logged. `max_retained_bytes` must be at least the largest response limit. Deliveries are bounded before anything is pinned: at most 64 writing at once and 64 more queued globally, at most 4 waiting or queued per task; an excess request, or a waiter that wakes with neither a writer nor a queue slot free, is refused with `-32603` "busy". Every task response write has a 30 s write deadline and a queued delivery waits at most 30 s (an awaited call: at most until its own `call_tool_timeout`); a timeout releases everything the request held. | Fast completions, slow writers and slow-to-stop cancellations must not grow memory or work without bound. |
| D17 | Input during a task | Specified in a separate addendum reviewed before PR-4 (`addendum-input.md`), under these era-neutral invariants: an input request is accepted from an upstream only on an exchange proven to belong to that task; delivering it to a client and accepting an answer each require possession of the handle and current task authorization (FR-015), or, for an awaited call, the live creating request; an answer must match an outstanding input request of that task and is delivered once. On the 2025 era delivery is on a waiting `tasks/result` and answers are bound to that waiter's principal, surface, session and request; the 2026 exchange (`tasks/get` / `tasks/update`) is bound in the 2026 addendum. From PR-2 until PR-4 ships, every upstream server-to-client request that carries related-task metadata, or that arrives on an exchange of an upstream task, is declined on every ingress before the ordinary caller rule runs. On a shared ingress an untagged request is relayed only when it is positively attributed to one live ordinary call; a call running inside a task counts towards ambiguity, so with a task call in flight an unattributed request is declined, and the `roots/list` `LastCaller` fallback is not used. | A principal is not a client: a shared key or the anonymous principal can cover many independent clients. |

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A long call survives a dropped client connection (Priority: P1)

A developer's agent starts a slow tool through mcpproxy and gets a task id back at once. The agent's connection drops (laptop sleep, client restart, an intermediary timeout). The agent reconnects with the same credential, asks for the task, and gets the result.

**Why this priority**: this is the failure the issue names, and it works for every upstream, with or without task support.

**Independent Test**: enable tasks, call a fixture tool that sleeps 3 s with `params.task`, close the client, open a new client with the same API key on the same surface, call `tasks/result` with the id, receive the tool's result.

**Acceptance Scenarios**:

1. **Given** tasks are enabled and an approved tool on an upstream without task support, **When** a client of a `2025-11-25` Streamable HTTP session calls it through `call_tool_read` with `params.task`, **Then** it receives a `CreateTaskResult` with status `working` immediately, and `tasks/get` later reports `completed`.
2. **Given** that task, **When** the client reconnects in a new MCP session with the same credential and calls `tasks/result`, **Then** it receives exactly what the synchronous call would have returned, with `_meta["io.modelcontextprotocol/related-task"].taskId` set to the proxy task id.
3. **Given** that task, **When** a different credential, the same credential on another surface, or the new secret of a staged rotation asks for it on any task method, **Then** the answer is the same "task not found" error as for an unknown id.
4. **Given** that task, **When** the client calls `tasks/cancel` before it ends, **Then** the background call's context is cancelled, the task reports `cancelled`, and one activity row records `cancelled` / `client`.
5. **Given** the session negotiated a version older than `2025-11-25` (or the transport is not Streamable HTTP), **When** a client sends `params.task`, **Then** the call runs synchronously as today; on a `2025-11-25` session while tasks are disabled it is refused with `-32601` and nothing runs.

---

### User Story 2 - Tools that need tasks work through mcpproxy (Priority: P2)

A tool declares `execution.taskSupport: "required"` (a batch job, a render). Today mcpproxy forwards it as a normal call and the upstream refuses. With this feature the call runs as an upstream task: mcpproxy polls the upstream, and the client sees either its own proxy task or, if it did not ask for one, a plain result.

**Why this priority**: it unlocks a class of tools that do not work at all today, and it is the only way to survive an upstream-side timeout.

**Independent Test**: fixture upstream that declares `capabilities.tasks.requests.tools.call` and a `required` tool that takes 5 s. With `params.task {ttl: 60000}` and `call_tool_timeout` 2 s the call succeeds through `tasks/result`. Without `params.task` it succeeds with `call_tool_timeout` 10 s, and with `call_tool_timeout` 2 s it returns the synchronous timeout error and the upstream task is cancelled.

**Acceptance Scenarios**:

1. **Given** an upstream that declares task support and a `required` tool, **When** a client calls it with `params.task`, **Then** mcpproxy sends a task-augmented `tools/call` upstream, returns its own `CreateTaskResult`, and serves the upstream's final result through `tasks/result`.
2. **Given** the same tool, **When** a client calls it without `params.task`, **Then** mcpproxy runs the upstream task, waits for it within `call_tool_timeout`, and returns the plain result (D9).
3. **Given** an upstream that does **not** declare task support but lists a `required` tool, **When** the tool is called with or without `params.task`, **Then** the call is refused with a tool error saying the upstream declared a task-only tool without the tasks capability; nothing is sent upstream.
4. **Given** an upstream task is running, **When** the client cancels the proxy task, **Then** mcpproxy sends `tasks/cancel` upstream when the upstream declared it, and the proxy task ends `cancelled` even if the upstream ignores it.
5. **Given** an upstream task is running, **When** the upstream connection or its MCP session is reset, **Then** the proxy task ends `failed` with an error that says the call may have completed upstream, and nothing is retried.
6. **Given** an `optional` tool on an upstream with task support and a call with `call_tool_timeout` 2 s that takes 5 s, **When** it runs as a task with a TTL of 60 s, **Then** it completes (an upstream task is bounded by the task TTL, not by `call_tool_timeout`).

---

### User Story 3 - The rules stay the same (Priority: P1)

An administrator relies on quarantine, profiles, agent-token scopes and the activity log. A task must not be a side door around any of them.

**Why this priority**: security model; equal to P1.

**Independent Test**: for each admission gate, a task-augmented call that a synchronous call would refuse is refused synchronously with the same error, no task is allocated and nothing is dispatched.

**Acceptance Scenarios**:

1. **Given** a quarantined server, a pending or changed tool, a tool outside the token's servers or the pinned profile, a write tool through `call_tool_read`, or invalid arguments, **When** it is called with `params.task`, **Then** the response has the same error code, message and data as the synchronous refusal (after replacing the JSON-RPC id), no task exists and the upstream receives nothing.
2. **Given** a task was admitted, **When** its server is quarantined or replaced before the send, **Then** nothing is sent; the task ends `failed` with the synchronous send-time refusal, or `cancelled` / `server_change` for a replacement.
3. **Given** a completed task, **When** its result is served, **Then** the same output processing as a synchronous call has already been applied (response limits, output policy, sensitive-data detection on the response).
4. **Given** a task ends, **When** the activity log is read, **Then** there is exactly one `tool_call` row for it, carrying the request id of the creating request, its work session, and `task {ref, mode, final_status, ended_by}`; polls add no rows.
5. **Given** a running task, **When** the server is disabled, removed or replaced, **Then** the task ends `cancelled` with `ended_by: server_change`.
6. **Given** a principal at its active-task limit, **When** it creates another task, **Then** the call is refused synchronously with a JSON-RPC error that names the limit, and no work starts.

---

### User Story 4 - A task that needs input (Priority: P3)

An upstream task stops for an elicitation or a sampling request. The client that is waiting on the task is asked, its answer goes back to the upstream, and the task continues.

**Why this priority**: needed for tools that confirm with a human mid-way; builds on the existing relay.

Details are in the input addendum (D17, FR-024); the scenarios below are its acceptance targets.

**Independent Test**: fixture upstream task that sends its elicitation only on its `tasks/result` stream; a client that waits in `tasks/result` and answers; the task completes with the answer in its result.

**Acceptance Scenarios**:

1. **Given** an upstream task moves to `input_required` and sends an elicitation that names its task on the stream mcpproxy holds open, **When** a downstream `tasks/result` request of the task's binding is waiting on the proxy task and its session declared elicitation, **Then** mcpproxy relays the request on that stream with the related-task id rewritten to the proxy id, and relays the answer back.
2. **Given** no such waiter, **When** the request arrives, **Then** the proxy task shows `input_required` and the request is held until a waiter arrives or the relay timeout passes, then declined.
3. **Given** two clients of the same principal, **When** only one waits on the task, **Then** only that one receives the input request.
4. **Given** the relayed payload, **When** it reaches the client, **Then** it is subject to the same checks as any relayed elicitation or sampling request.

---

### User Story 5 - The 2026 era is a switch, not a project (Priority: P3)

When Spec 058 lifts the era pin for a leg, that leg speaks the `io.modelcontextprotocol/tasks` extension with no change to the registry, the gates or the activity log.

Details are in the 2026 addendum (FR-027); the scenarios below are its acceptance targets.

**Independent Test**: wire fixtures for both eras; after each pin lift, the User Story 1 and 2 tests pass against 2026 fixtures for that leg, and each supported mixed-era pair passes.

**Acceptance Scenarios**:

1. **Given** a 2026 client that declares the extension on its request, **When** it calls an eligible tool, **Then** mcpproxy may answer with a flat `CreateTaskResult`, and `tasks/get` carries `result` / `error` (`resultType: "complete"`) when the task ends.
2. **Given** a 2026 client that did not declare the extension, **When** it calls a `required` tool, **Then** the answer is `-32021` with `requiredCapabilities.extensions["io.modelcontextprotocol/tasks"]`; any other tool runs synchronously.
3. **Given** a 2026 client, **When** it calls `tasks/result` or `tasks/list`, **Then** the answer is method not found; `tasks/update` is accepted under the same binding check as every task method.

### Edge Cases

- `params.task` on a non-eligible built-in (D6) on a task-capable request while enabled: `-32601`, nothing runs (FR-007).
- `params.task` on a session that is not task-capable (FR-002): removed and the call runs synchronously.
- `params.task.ttl` absent, zero, negative or above the maximum: clamped to the configured default / maximum; the actual value is reported in every answer that carries a task object.
- A task that reaches its TTL while running: cancelled (`ended_by: ttl`), then forgotten; later requests of the owner answer "task has expired" until the expired-id memory is swept, then "task not found". Other callers always get "task not found".
- A task that completes before its create response is written: it keeps its slot and is not evicted until the response is settled (D16).
- `tasks/result` while running: waits until the task ends, the caller's request ends, or the server shuts down; a waiter never holds a lock other waiters need; a fifth concurrent waiter is refused.
- `tasks/cancel` on an ended task: `-32602`, the task is unchanged.
- Cancel racing completion, TTL or a server change: the first terminal transition wins; exactly one outcome and one activity row.
- Cancel or TTL before the upstream returned its task handle: when the handle arrives later on the same upstream session, mcpproxy sends a best-effort `tasks/cancel` (if declared) and discards it.
- The upstream's create response is lost (timeout, reset): the task ends `failed` / `upstream_reset` ("may have started"); no resend.
- An upstream that returns a `CreateTaskResult` to a call that did not ask for one: an error result, never an empty success.
- An upstream that returns a task id that is still claimed on the same upstream session: the new proxy task ends `failed` (invalid upstream response) and the earlier one is unaffected; no cancel is sent for it. A claim lasts until the upstream task is confirmed terminal **and** every result retrieval and cleanup exchange for it has finished, or until the session tuple is invalidated (FR-013).
- `params.task` on `code_execution`: as any non-eligible built-in (FR-007).
- An agent token in staged rotation: tasks created with the old secret are not readable with the new secret (different principal); they keep running and are logged. A revoked or deleted token reads nothing.
- A `/mcp/s/<server>` endpoint retired by server removal: its tasks end `server_change`, and the route itself no longer exists, so their handles cannot be read; the activity row is the record.
- Server edition: a user's tasks are visible only to that user.

## Requirements *(mandatory)*

### Functional Requirements

**Configuration and capability**

- **FR-001**: A `tasks` config object MUST exist with `enabled` (default `false`, env `MCPPROXY_TASKS_ENABLED`), `max_active_per_principal` (16), `max_active` (256), `max_retained` (1024, at least `max_active`; it counts every record, running or ended), `max_retained_bytes` (64 MiB), `default_ttl` (1h) and `max_ttl` (24h). It MUST hot-reload with the D15 boundary: the enabled flag is read under the registry lock at creation, so a creation and a disable are ordered.
- **FR-002**: On the 2025 era a request is **task-capable** when it arrives on client-facing Streamable HTTP and its session negotiated `2025-11-25`. The `initialize` result of such a session opened while tasks are enabled MUST carry `capabilities.tasks {cancel, requests.tools.call}` (no `list`). Creation MUST require a task-capable request, judged by the negotiated version (`server.RequestProtocolVersion`), and the live enabled flag. Task methods MUST be answered only after the transport has validated the session, and judged by that session's negotiated version (captured inside mcp-go by the probe, plan D-C): they MUST be served on every task-capable request whatever the enabled flag is (so handles survive a disable and a reconnect, also for sessions that never received the capability) and MUST answer `-32601` otherwise. The 2026 era has its own rules (FR-027).
- **FR-003**: While enabled, eligible tools MUST be listed as D10 says. While disabled, Spec 137 FR-029 applies unchanged. Toggling, a change of an upstream's declared support and a change of a tool's own stored `task_support` MUST rebuild the affected listings and send `list_changed` once when the listed form changes (this feature owns the `execution` projection; Spec 137's describe-only rule for `task_support` changes does not apply while tasks are enabled).

**Creating a task**

- **FR-004**: Every client `tools/call` MUST be decided in this order: (1) capture and remove `params.task` from the decoded request on every transport before mcp-go routes it (D3); the call has an **opt-in** when `params.task` was present on a task-capable request (FR-002); elsewhere `params.task` has no effect; (2) run admission (D7); a refusal is the synchronous response and allocates nothing; (3) take the route from the one route table in `plan.md` D-A, whose inputs are the opt-in, the tool's stored support, the upstream's declared support on the connection snapshot used for the send, and whether this build carries upstream tasks (PR-3); the table yields synchronous, public task (FR-005), awaited call (D9, an internal entry), `-32601` (FR-007) or the FR-012 tool error; (4) every task-dependent disposition (public task, awaited call, `-32601`, the FR-012 error) is taken at one final decision point under the registry lock, which re-reads the live enabled flag; when it is off, a call with an opt-in is refused with `-32601` before anything runs, and a call without one runs synchronously (already charged, D7), a `required` target then behaving as Spec 137 FR-031 says.
- **FR-005**: After admission, mcpproxy MUST record the proxy task before answering, so a `tasks/get` for the returned id resolves from the moment the response is written. The answer MUST be a `CreateTaskResult` with status `working`, the actual TTL and a poll interval. A record MUST NOT be forgotten before its create response is settled, nor within 60 s after a successful publication (D16). If the task's TTL has passed when the response is committed (before its first byte), the response MUST instead be a JSON-RPC error `-32603` "task expired before its handle was delivered" (the work may have run; its activity row records it), and the record is forgotten when that response settles.
- **FR-006**: The proxy task id MUST be `mcp_tsk_` plus 128 bits from a CSPRNG and MUST NOT encode anything else.
- **FR-007**: A call with an opt-in (FR-004) whose target cannot run as a task (a non-eligible built-in, D6, or a target stored `forbidden`) MUST be refused with `-32601` after admission (for a built-in: after its own existing checks) and before anything is dispatched or has a side effect, so an over-budget or otherwise refused caller gets that refusal first.
- **FR-008**: Admission MUST reserve the task's active slots and its record slot (D16) atomically and refuse with a JSON-RPC error naming the limit when `max_active_per_principal` or `max_active` (D16) is reached. No work starts. A slot MUST be released only when both the worker (with its bounded cleanup) has returned and the create response has been settled (D16). An awaited call (D9) MUST reserve and release slots the same way.

**Running a task** (FR-010–FR-013 are PR-3 invariants; their detailed design is the upstream addendum, `addendum-upstream.md`, reviewed before PR-3's code)

- **FR-009**: A proxy-run task MUST execute the same upstream call path as a synchronous call (send-time checks, `call_tool_timeout`, retries, response processing, output policy, response limits, sensitive-data detection), in the background, with a context detached from the creating request's cancellation that keeps its request-scoped values (principal, request id, work session, profile, forwarded headers). A panic in the work MUST end the task `failed`.
- **FR-010**: An upstream task (D8) MUST be created through the same managed admission and send gates as a synchronous call. `params.task.ttl` MUST be computed at the send, after admission, as the proxy task's remaining TTL; a task that has already ended MUST NOT be sent. mcpproxy MUST keep the upstream id internally, bound to the exact upstream client, connection epoch and MCP session generation; MUST poll `tasks/get` at the upstream's poll interval clamped to 1 s – 30 s; and, until PR-4 (whose addendum may open a task-bound result exchange earlier), MUST call `tasks/result` once, after `tasks/get` reports `completed` or `failed`, so every upstream call is short. An upstream `cancelled` status is authoritative: the proxy task ends `cancelled` / `upstream` without fetching a result. An error retrieving the outcome (transport error, deadline) MUST end the task `failed` / `upstream_reset` and MUST NOT be confused with the tool's own JSON-RPC error. Control requests (get, result, cancel) MUST hold the session gate that orders sends against reinitialisation, and MUST NOT run the tool-dispatch checks (D12). Route selection MUST take one snapshot of the upstream's support and its (client, epoch, generation), bound to the target admission certified, and pass it to the send; a snapshot that no longer matches at the send MUST refuse the call before anything is sent (the error a synchronous call gets for a stale connection), never fall back to a plain call; a failed in-place reinitialisation invalidates the snapshot. Every upstream request of a task, the create included, MUST check at the point it is sent that the client, epoch and session generation are the ones expected (those of the snapshot), MUST NOT be retried or sent on another tuple, and a response that arrives for a superseded tuple MUST be discarded. Each create, get, result and cancel request MUST have its own deadline (30 s), independent of the task's cancellation, so a create already sent is always read and a late handle can be cancelled. `tasks/cancel` MUST be sent upstream only when the snapshot declared it. The control requests MUST carry the same upstream authorization context as the create (the forwarded request-scoped headers captured with the task), never a downstream poller's. Every upstream task response (create, get, result, cancel, error envelopes included) MUST be read under the per-request response limit before it is decoded; an oversized response becomes a bounded local error. After a `completed` `tasks/get`, `tasks/result` MUST return a `CallToolResult`; a JSON-RPC error then is a retrieval failure (`failed` / `upstream_reset`, "result unavailable"), not the tool's outcome. After a `failed` `tasks/get`, a JSON-RPC error is taken as the tool's error. The task's outcome MUST be typed at the RPC boundary from the raw response: a tool's JSON-RPC error keeps its code, message and data and ends the task `failed`; it is never rendered as an `isError` tool result. An upstream's declared task support MUST be captured under the same session-generation transition as the session it belongs to, including an in-place reinitialisation. The proxy task's deadline is its own TTL, independent of the upstream's TTL.
- **FR-011**: The final result of an upstream task MUST go through the same response processing as a synchronous result before it is stored.
- **FR-012**: A `required` tool called without `params.task` MUST run as an awaited call (D9) bounded by `call_tool_timeout`; at the timeout the request MUST return the synchronous timeout error and the upstream task MUST be cancelled (when declared) by the worker, which keeps its slot until that cleanup returns. On an upstream that did not declare task support, a call to a `required` tool MUST be refused with a tool error before anything is sent, with or without `params.task`.
- **FR-013**: A change of the upstream client, connection epoch or MCP session generation while an upstream task runs (detected when it happens, not at the next poll: the invalidation ends the task at once, before a TTL that falls due later), or a lost create response, MUST end the proxy task `failed` / `upstream_reset` with an error that states the call may have completed upstream; when the invalidation is caused by an administrative server change, the registry MUST first end the server's tasks `cancelled` / `server_change` (FR-020), so `upstream_reset` is only for independent upstream loss. mcpproxy MUST NOT resend the call. Claim capacity (1024 per upstream session) MUST be reserved atomically before a create is sent, counting creates in flight; with no capacity the call MUST be refused before sending with a busy error (`-32603` "upstream task capacity exhausted"). The reservation becomes the claim when a unique handle arrives and is released on a failed create, a duplicate handle or an invalidation. A handle already claimed MUST fail the new task and MUST NOT be cancelled. A claim MUST last until the upstream task is confirmed terminal **and** every result retrieval and cleanup exchange for it has finished, or until the session tuple is invalidated.
- **FR-014**: From PR-2, mcpproxy MUST classify every upstream `tools/call` response before decoding it as a `CallToolResult`. A `CreateTaskResult` (either era's shape) to a call that did not ask for a task MUST be an error result. Only an unsolicited handle is invalid on both eras. On the 2025 era (an explicit `params.task`), the response to a task-augmented call MUST be: a valid wrapped handle → the upstream task proceeds; a JSON-RPC error → the call's own error (`failed`, nothing polled); any other successful response, a plain `CallToolResult` included → `failed` as an invalid upstream response, nothing polled or resent. On the 2026 era a request that declares the extension may get an immediate result or a handle, and both are valid (FR-027). On the 2026 upstream leg mcpproxy MUST declare the extension per request only on calls routed to an upstream task, so this rule holds on both eras.

**Serving task methods**

- **FR-015**: Every task method (`tasks/get`, `tasks/result`, `tasks/cancel`, and on the 2026 era `tasks/update`) MUST be answered by mcpproxy from its registry after the transport's own checks (authentication, session) and only for the binding (D4) of the current request, re-resolved on each request (a revoked credential resolves to no principal), and only while the caller can still reach the task's server (D4). An unknown id, an id of another principal or surface, an id whose server the caller can no longer reach, and a malformed id MUST all get the same `-32602` "task not found"; the owner of an expired id who can still reach its server gets "task has expired" (tombstones keep the binding and the server).
- **FR-016**: The 2025 wire answers MUST be exactly (a cancelled task includes one cancelled upstream):
  - `tasks/get`: the task's fields at the top level of `result` (mcp-go `GetTaskResult`), no payload.
  - `tasks/result` of a completed task: the stored `CallToolResult` (including one with `isError: true`) with `_meta["io.modelcontextprotocol/related-task"] = {taskId: <proxy id>}` merged into its `_meta`; of a failed task (its outcome was a JSON-RPC error, D7): the stored JSON-RPC error (code, message, data) under the poll request's id, without `_meta`; of a cancelled or TTL-cancelled task: JSON-RPC error `-32800` "task was cancelled".
  - While the task runs, `tasks/result` MUST wait; when the caller's request ends it MUST stop waiting and release its waiter slot at once, answering `-32800` when the response channel is still open (a `notifications/cancelled` for that request on the same session and binding releases only that waiter, never the task) and writing nothing after a disconnect. Before releasing an outcome it MUST re-check the caller's reach (D4).
  - `tasks/cancel`: the task's fields at the top level of `result` (mcp-go `CancelTaskResult`), status `cancelled`.
- **FR-017**: `tasks/cancel` on a non-terminal task MUST cancel its work (a proxy-run task: its context; an upstream task: a best-effort upstream `tasks/cancel` when declared and the handle is known, sent on the same upstream session with a bounded cleanup deadline) and end the proxy task `cancelled`. On an ended task it MUST answer `-32602` and change nothing.
- **FR-018**: `tasks/list` MUST answer method not found.
- **FR-019**: A running task reaching its TTL MUST be cancelled; a task's record MUST be forgotten at `max(created + TTL, published + 60 s)`, and not before its create response is settled (D16, FR-005) (a task that already ended keeps its outcome: the first terminal transition wins). Ended, published tasks beyond `max_retained` or `max_retained_bytes` (D16) MUST be forgotten oldest first. Forgotten ids MUST be remembered with their binding and server in a bounded tombstone set (4096) to answer "task has expired".
- **FR-020**: Disabling, removing or replacing a server MUST cancel its non-terminal tasks (`ended_by: server_change`); shutdown MUST cancel every non-terminal task (`ended_by: shutdown`) within the existing shutdown deadline.

**Activity log and observability**

- **FR-021**: Each task MUST produce exactly one `tool_call` activity row, written by the first terminal transition, in the creating request's work session and with its request id, with the duration from creation to end, the usual status, error and response fields, and metadata `task: {ref, mode: "proxy"|"upstream"|"awaited", final_status, ended_by: "result"|"client"|"ttl"|"timeout"|"server_change"|"shutdown"|"upstream"|"upstream_reset"}`. A worker that returns after the terminal transition MUST NOT write or change a row. The row MUST be written through the same activity path as a synchronous call (so sensitive-data detection scans it), from the stored outcome (FR-028).
- **FR-022**: The fields mcpproxy's task code writes (the row's `task` metadata, log fields) MUST carry `task_ref` (the first 16 hex characters of SHA-256 of the proxy id), never the proxy id or an upstream id; protocol fields follow FR-028, and recorded payloads and raw upstream traffic follow D2. Task methods MUST NOT add activity rows. Admission refusals MUST be logged exactly as the synchronous refusal is today.
- **FR-023**: Debug logs MUST name the task ref, server, tool, mode and status transitions. No log line written by mcpproxy MUST contain a proxy id or the client's `Mcp-Name` value (masked by the request logger), and no field written by the task code itself (log fields, the row's `task` metadata) MUST contain an upstream id; recorded payloads follow D2. Task-method bodies on the client leg are not logged.

**Input during a task (PR-4)**

- **FR-024**: From PR-2 until PR-4, every upstream server-to-client request that carries related-task metadata (whether or not its id is mapped yet, inspected before any decoding that could drop it, `roots/list` included) or that arrives on an exchange of an upstream task MUST be declined on every ingress (SDK callbacks, the upstream GET stream, stdio) before any registry lookup or ordinary relay resolution. PR-4 MUST implement the input addendum (D17), which defines exchange ownership per upstream transport, the downstream sender, answer binding, the awaited-call path and the input budgets (per task 8 / 1 MiB, global 256 / 16 MiB).
- **FR-025**: A relayed input request MUST pass the same checks as any relayed elicitation or sampling request. During a proxy-run task (no upstream task, so no related-task metadata), a server-to-client request MUST be relayed only to the creating request's MCP session and only while that session is still registered with the transport; it MUST NOT be redirected to a reconnect or to another session of the same principal, and MUST be declined when the session is gone.

**Egress**

- **FR-028**: Related-task metadata and task objects that name an upstream task MUST be rewritten to the proxy id (a detached task) or removed (an awaited call) before a result, error or relayed request is served; the upstream's payload is not rewritten (D2). On every task route, from PR-2 on, related-task metadata in an upstream result MUST be removed before the result is recorded, cached or stored. A task's outcome MUST be stored without related-task metadata, and the proxy id MUST be added to `_meta` only when the outcome is served, so no stored or recorded form (registry, history, response cache, activity, logs) contains a proxy id.

**2026 era**

- **FR-026**: The shapes, method names, error codes and meta keys of both eras MUST be modelled in one place with a translation of task state between them (`ttl` ↔ `ttlMs`, `pollInterval` ↔ `pollIntervalMs`, wrapped ↔ flat `CreateTaskResult`, the `tasks/result` outcome ↔ the terminal `tasks/get` payload).
- **FR-027**: Each leg moves to `2026-07-28` (client leg after Spec 058 T041 = PR-5a, upstream leg after T044 = PR-5b) only with a second addendum reviewed before PR-5a (`addendum-2026.md`). It MUST keep the registry, binding (FR-015), gates (D7) and activity rules, and MUST define: discovery advertisement gated by the live enabled flag; per-request capability as the opt-in (distinct from an explicit 2025 `params.task`) and the precedence of disabled, ineligible, `forbidden` and `required` cases; `-32021` for missing declarations on `tools/call`, the task methods and `subscriptions/listen` task ids; the 2026 answer shapes and `Mcp-Name` parity; pre-task `InputRequiredResult` responses from a modern upstream; stable input keys across polls; and each mixed-era pair, tested in the PR that lands second.
  - Client leg, negotiation: declare the extension in `capabilities.extensions` of `server/discover` and of `initialize` where a modern client still sends it; there is no session bit: each request's own `_meta["io.modelcontextprotocol/clientCapabilities"].extensions` decides. A `tools/call` without the declaration MUST NOT get a task, and a `required` tool called without it MUST be refused with `-32021` carrying `requiredCapabilities.extensions["io.modelcontextprotocol/tasks"]`. `tasks/get`, `tasks/update` and `tasks/cancel` without the declaration MUST be refused with the same `-32021`; `tasks/result` and `tasks/list` MUST answer `-32601`.
  - Client leg, answers: `tasks/get` with `resultType: "complete"` and `result` (a completed task, including `isError` results), `error` (a failed task) or `inputRequests`; `tasks/update` and `tasks/cancel` with an empty `resultType: "complete"` acknowledgement; `Mcp-Name` MUST equal the proxy id on Streamable HTTP. Every task method passes FR-015.
  - Client leg, input: `inputRequests` MUST hold every outstanding input request of the task that passed the relay checks, under keys minted by mcpproxy and never reused within the task. Each `inputResponses` entry for an outstanding key MUST be claimed atomically (delivered once); entries for unknown or already answered keys MUST be ignored, as the extension recommends; a partial update delivers the valid entries.
  - Upstream leg: declare the extension per request only on calls routed to an upstream task, accept either an immediate result or a task handle, consume the terminal outcome from `tasks/get` instead of `tasks/result`, answer its `inputRequests` with `tasks/update`, and send `Mcp-Name` with the upstream id on that leg.
  - Mixed eras: a legacy input request becomes an `inputRequests` entry under a minted key and the matching `tasks/update` answer is sent back as its response; `inputRequests` of a modern upstream are relayed to a legacy waiter as requests on its `tasks/result` stream and their answers sent as one `tasks/update`.

### Key Entities

- **Proxy task**: id, binding (principal key, surface), server and tool (raw identity and incarnation), mode, status, status message, created/updated times, TTL, poll interval, the stored outcome when ended, `ended_by`, and for an upstream task the upstream id, client, connection epoch and session generation (never exposed).
- **Upstream task support**: per connection, which era's tasks the upstream declared and whether it covers `tools/call` and `tasks/cancel`.
- **Task route**: the decision for one call: synchronous, proxy-run task, upstream task, awaited upstream task, or refusal with its code and message.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A task-augmented call to a tool that takes 30 s returns its task handle in under 1 s, and its result is retrievable from a new connection with the same credential.
- **SC-002**: For every admission gate in the security matrix (at least 10 cases), a task-augmented call that the synchronous path refuses gets the same error code, message and data, allocates no task and dispatches nothing.
- **SC-003**: 0 task ids of one binding resolve for another principal or surface, across every task method.
- **SC-004**: Exactly one activity row per task, for every way a task ends (6 cases) and for each race of cancel against completion, TTL and server change.
- **SC-005**: A `required` tool on a task-capable upstream succeeds both with and without `params.task`.
- **SC-006**: After 10,000 tasks complete with no reader, retained memory stays within `max_retained` / `max_retained_bytes`; after all TTLs pass, the registry holds nothing beyond the tombstone set.

## Out of scope

- A durable task store that survives restart (D14).
- `tasks/list` (D11) and task status notifications to clients: clients poll.
- REST, CLI and Web UI views of running tasks; the activity row is the record.
- Tasks for requests other than `tools/call`.
- Lifting the era pins themselves (Spec 058 T041, T044).
- Tasks on the stdio client surface and on the legacy HTTP+SSE transport.
- `code_execution` as a task (D6).
- Spec 114's retry gate for timed-out synchronous calls (#1321); it stays open for clients that do not use tasks.

## Assumptions

- Spec 137 PR-1 (stored `task_support`) lands before this feature's PR-2.
- The work-session principal key (Spec 124) is stable across MCP sessions for one credential secret and differs between credentials and secrets.
- mcp-go keeps the 2025 task types; if a later version adds the 2026 shapes, the translation layer (FR-026) adopts them without changing behaviour.

## Delivery

See `plan.md` "PR breakdown": PR-1 protocol model (no behaviour change), PR-2 proxy-run tasks for clients, PR-3 upstream tasks and `required` tools, PR-4 input during a task, PR-5a / PR-5b the 2026 era per leg. Only PR-4, which completes the issue's scope, closes #2043.

## Commit Message Conventions *(mandatory)*

### Issue References

- Use `Related #2043` on every PR except PR-4, which uses `closes #2043`.

### Co-Authorship

- Commits end with the attribution lines the session supplies.

### Example Commit Message

```
feat(tasks): model MCP task shapes of both protocol eras

Related #2043

Adds internal/mcptasks: wire types and constants for 2025-11-25 core
tasks and the 2026-07-28 io.modelcontextprotocol/tasks extension, the
translation between them, upstream task-support detection and the task
route decision table. No behaviour change.
```
