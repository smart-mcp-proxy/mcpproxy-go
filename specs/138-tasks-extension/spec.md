# Feature Specification: Long-running tool calls through MCP tasks

**Feature Branch**: `138-tasks-extension`
**Created**: 2026-11-28
**Status**: Draft
**Input**: GitHub issue [#2043](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/2043). A long tool call that is interrupted mid-flight is lost today. MCP tasks are the protocol answer: the server hands back a task id, the client polls, and the result can be fetched or the call cancelled later. Many tools declare `execution.taskSupport`. mcpproxy drops that declaration (fixed by Spec 137, #2042) and has no routing for any `tasks/*` method.

**Related**: Spec 058 (MCP 2026-07-28 upgrade, the protocol era pin FR-028 / T041), Spec 137 (tool listing fields: `execution.taskSupport` captured, FR-029/FR-031), Spec 032/117/120 (tool quarantine and admission), Spec 124 (work sessions, one activity row per attempt), Spec 118 (pin visibility), `internal/clientrelay` (#1964-#1966 elicitation/sampling/roots relay), stale Spec 114 PR #1536 and issue #1321 (typed pending-call outcome after a timeout: tasks are the protocol-level answer to the same problem), tracker #532.

## Ground truth (checked, not assumed)

- **Protocol eras.** Both legs of mcpproxy speak the legacy era today. The client-facing surfaces serve `mcp.LegacyProtocolVersions()` (`internal/server/server.go`, `clientFacingProtocolVersions`, Spec 058 FR-028). The upstream client sends `initialize` with `LATEST_LEGACY_PROTOCOL_VERSION` = `2025-11-25` and refuses a modern answer (`internal/upstream/core/connection_lifecycle.go`).
- **Two task protocols exist.**
  - `2025-11-25` core tasks: capability `capabilities.tasks {list, cancel, requests.tools.call}`; the client opts in per request with `params.task {ttl}`; `CreateTaskResult` is `{"task": {taskId, status, statusMessage, createdAt, lastUpdatedAt, ttl, pollInterval}}`; methods `tasks/get`, `tasks/result` (blocks until terminal and returns exactly what the call would have returned), `tasks/list`, `tasks/cancel` (returns the task), notification `notifications/tasks/status`; `_meta["io.modelcontextprotocol/related-task"]`; receivers with an auth context MUST bind tasks to it.
  - `2026-07-28` Tasks extension `io.modelcontextprotocol/tasks` ([ext-tasks spec](https://github.com/modelcontextprotocol/ext-tasks/blob/main/specification/2026-07-28/tasks.md)): negotiated through `capabilities.extensions` and per-request `_meta["io.modelcontextprotocol/clientCapabilities"]`; the server alone decides to return a task; flat `CreateTaskResult` with `resultType: "task"`, `ttlMs`, `pollIntervalMs`; methods `tasks/get` (carries `result`, `error` or `inputRequests`), `tasks/update` (`inputResponses`), `tasks/cancel` (empty ack, cooperative); notification `notifications/tasks` over `subscriptions/listen`; no `tasks/list`, no `tasks/result`; error `-32021` Missing Required Client Capability; `Mcp-Name` header = task id; ids MUST be unguessable and every task request MUST be authorised.
- **mcp-go v1.6.0** (`go.mod`) implements the 2025 shapes only: `mcp.Task`, `CreateTaskResult` (wrapped), `GetTask`/`TaskResult`/`ListTasks`/`CancelTask` on the client, `WithTaskCapabilities` plus an in-memory task engine on the server (`handleTaskAugmentedToolCall`, bound to the MCP session id only, and the check is skipped when either side has no session id). It has `capabilities.extensions` maps but no `tasks/update`, no `notifications/tasks` and no parsing of a flat `resultType: "task"` result: `Client.CallTool` would read one as an empty `CallToolResult`.
- **Tool declarations.** `mcp.Tool.Execution.TaskSupport` is `forbidden|optional|required`. Spec 137 PR-1 stores it as `task_support` (`forbidden|optional|required|unknown|absent`) and, until this feature, forwards no `execution` member (Spec 137 FR-029) and forwards a call to a `required` tool as a normal call (FR-031).

## Decisions

| # | Question | Decision | Why |
|---|---|---|---|
| D1 | Which era first? | The `2025-11-25` core tasks on both legs now. The `2026-07-28` extension shapes are modelled and translated from day one, and served on a leg only when Spec 058 lifts the era pin for it. | Both legs are pinned to `2025-11-25`. Modelling both eras in one place makes the 2026 switch a translation, not a feature project (the issue's judgement call). |
| D2 | Whose task ids does a client see? | Always mcpproxy's own. A **proxy task** has an id minted by mcpproxy. When the work runs as an upstream task, the upstream id is kept internally and never shown. | Upstream ids from different servers can collide, are bound to the upstream's own session, and would let a client address an upstream directly. |
| D3 | mcp-go's built-in server task engine? | Not used. mcpproxy keeps its own task registry and answers `tasks/*` itself. | The engine binds tasks to the MCP session only (and skips the check when a session id is missing), has no principal binding, no per-principal limits, no `tasks/update`, no hook to write the activity row, and loses the upstream mapping D2 needs. |
| D4 | What is a task bound to? | The caller's principal (the credential identity the work-session resolver already computes, Spec 124: API key, agent token incl. its generation, OAuth login, server-edition user; or the anonymous principal) **and** the endpoint family it was created on (`/mcp`, `/mcp/all`, `/mcp/code`, `/mcp/call`, `/mcp/p/<slug>`, `/mcp/s/<server>`). Not the MCP session. | The point of a task is to survive a dropped connection, and a reconnect is a new session. The 2025 spec requires binding to the auth context; the 2026 era has no sessions at all. |
| D5 | Anonymous callers? | Allowed (local default without `require_mcp_auth`). The task id is then the only secret: 128 bits from a CSPRNG. | The 2025 spec requires cryptographically secure ids when there is no auth context. Local anonymous clients already share one principal for everything else. |
| D6 | What may run as a task? | `call_tool_read`, `call_tool_write`, `call_tool_destructive`, `code_execution`, every upstream tool on the direct surfaces and on `/mcp/s/<server>`. No other built-in (`retrieve_tools`, `describe_tool`, `upstream_servers`, `quarantine_security`, `profiles`, skills tools, …). | Those are the calls that can be long. Management tools are short and must not be detached from their request. |
| D7 | Where do the gates run? | Every check a synchronous call makes before dispatch (authentication, profile reach and pin, server and tool quarantine, Spec 120 structural gate, intent variant, argument validation, rate limits, sensitive-data detection on the arguments) runs **before** the task is created, in the request. A refusal is returned exactly as today, and no task exists. | A task must never be a way around a gate, and a client must not have to poll to learn it was refused. |
| D8 | How does the work run? | **Upstream task** when the upstream declared task support for `tools/call` and the tool's stored `task_support` is `optional` or `required`. Otherwise a **proxy-run task**: mcpproxy runs the same synchronous upstream call in the background, with the same `call_tool_timeout`. | A proxy-run task already fixes the downstream half of the problem (a dropped client connection) for every upstream. Only an upstream task fixes the upstream half. |
| D9 | A `required` tool and a client that does not use tasks | While tasks are enabled and once upstream tasks are carried (PR-3), mcpproxy runs the call as an upstream task and waits for it inside the request (bounded by `call_tool_timeout`), returning the plain result. If the upstream did not declare task support, the call is refused with a tool error naming the inconsistency. | The 2026 spec's own backwards-compatibility note: a client can drive the polling internally. This makes `required` tools callable by every client instead of hiding them. |
| D10 | Listing | With tasks enabled, eligible tools (D6) are listed with `execution.taskSupport: "optional"`; upstream tools whose stored value is `forbidden` keep no `execution` member. This supersedes Spec 137 FR-029 while tasks are enabled. | A proxy-run task makes every eligible tool optional. Listing the upstream's `required` would force task-only clients on a call mcpproxy can also serve synchronously (D9). |
| D11 | `tasks/list` | Not offered on any era. | The 2026 extension removed it to stop cross-caller leaks; the 2025 rule "retrievable by get ⇒ listed" adds nothing for a client that keeps its ids. |
| D12 | Quarantine change after creation | A call is judged when it is created, as a synchronous call is judged when it is dispatched. A later quarantine or tool change does not withhold the result of work already dispatched. Disabling or removing the server, or replacing it (new incarnation), cancels its running tasks. | Same rule as a synchronous call in flight today; withholding a finished result would not undo the side effect. |
| D13 | Activity log | One `tool_call` row per task, written when the task ends (completed, failed, cancelled, expired), with the duration from creation to end and a `task` object in its metadata. Polls (`tasks/get`, `tasks/result`) write nothing. A refusal before creation is logged as today. | Spec 124 counts one row per attempt; polls are not attempts. |
| D14 | Durability | Tasks live in memory. A restart ends them: running work is cancelled at shutdown (an upstream task gets a best-effort `tasks/cancel`) and its row is written with `cancelled` / `shutdown`. After a restart every old id answers "task not found". | Both specs allow a receiver to forget a task. A durable store is a later, separate decision (Out of scope). |
| D15 | Default | Off: `tasks.enabled` defaults to `false` until upstream forwarding (PR-3) has shipped; the default is revisited then. | Declaring the capability changes what clients send. |

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A long call survives a dropped client connection (Priority: P1)

A developer's agent starts a slow tool through mcpproxy and gets a task id back at once. The agent's connection drops (laptop sleep, client restart, an intermediary timeout). The agent reconnects with the same credential, asks for the task, and gets the result.

**Why this priority**: this is the failure the issue names, and it works for every upstream, with or without task support.

**Independent Test**: enable tasks, call a fixture tool that sleeps 3 s with `params.task`, close the client, open a new client with the same API key, call `tasks/result` with the id, receive the tool's result.

**Acceptance Scenarios**:

1. **Given** tasks are enabled and an approved tool on an upstream without task support, **When** a client calls it through `call_tool_read` with `params.task`, **Then** it receives a `CreateTaskResult` with status `working` immediately, and `tasks/get` later reports `completed`.
2. **Given** that task, **When** the client reconnects in a new MCP session with the same credential and calls `tasks/result`, **Then** it receives exactly what the synchronous call would have returned, with `_meta["io.modelcontextprotocol/related-task"].taskId` set to the proxy task id.
3. **Given** that task, **When** a different credential (another agent token, or the API key when the task belongs to an agent token) asks for it on any method, **Then** the answer is the same "task not found" error as for an unknown id.
4. **Given** that task, **When** the client calls `tasks/cancel` before it ends, **Then** the background call's context is cancelled, the task reports `cancelled`, and one activity row records `cancelled` / `client`.
5. **Given** tasks are disabled, **When** a client sends `params.task`, **Then** the call runs synchronously as today (the capability was never declared, so the field is ignored).

---

### User Story 2 - Tools that need tasks work through mcpproxy (Priority: P2)

A tool declares `execution.taskSupport: "required"` (a batch job, a render). Today mcpproxy forwards it as a normal call and the upstream refuses. With this feature the call runs as an upstream task: mcpproxy polls the upstream, and the client sees either its own proxy task or, if it did not ask for one, a plain result.

**Why this priority**: it unlocks a class of tools that do not work at all today, and it is the only way to survive an upstream-side timeout.

**Independent Test**: fixture upstream that declares `capabilities.tasks.requests.tools.call` and a `required` tool that takes 5 s. Call it with and without `params.task`; both succeed; with a `call_tool_timeout` of 2 s the task-augmented call still succeeds.

**Acceptance Scenarios**:

1. **Given** an upstream that declares task support and a `required` tool, **When** a client calls it with `params.task`, **Then** mcpproxy sends a task-augmented `tools/call` upstream, returns its own `CreateTaskResult`, polls the upstream, and serves the upstream's final result through `tasks/result`.
2. **Given** the same tool, **When** a client calls it without `params.task`, **Then** mcpproxy runs the upstream task, waits for it within `call_tool_timeout`, and returns the plain result (D9).
3. **Given** an upstream that does **not** declare task support but lists a `required` tool, **When** the tool is called, **Then** the call is refused with a tool error saying the upstream declared a task-only tool without the tasks capability; nothing is sent upstream.
4. **Given** an upstream task is running, **When** the client cancels the proxy task, **Then** mcpproxy sends `tasks/cancel` upstream, and the proxy task ends `cancelled` even if the upstream ignores it.
5. **Given** an upstream task is running, **When** the upstream connection is reset, **Then** (2025 era: upstream tasks are bound to the upstream session) the proxy task ends `failed` with an error that says the call may have completed upstream, and nothing is retried automatically.
6. **Given** an `optional` tool on an upstream with task support and a call with `call_tool_timeout` of 2 s that takes 5 s, **When** it runs as a task, **Then** it completes (an upstream task is not cut by `call_tool_timeout`; it is bounded by the task TTL instead).

---

### User Story 3 - The rules stay the same (Priority: P1)

An administrator relies on quarantine, profiles, agent-token scopes and the activity log. A task must not be a side door around any of them.

**Why this priority**: security model; equal to P1.

**Independent Test**: for each gate, a task-augmented call that a synchronous call would refuse is refused synchronously with the same error, and no task id is issued.

**Acceptance Scenarios**:

1. **Given** a quarantined server, a pending or changed tool, a tool outside the token's servers or the pinned profile, a write tool through `call_tool_read`, or invalid arguments, **When** it is called with `params.task`, **Then** the response equals the synchronous refusal byte for byte and no task exists.
2. **Given** a completed task, **When** its result is served, **Then** the same output processing as a synchronous call has already been applied (response limits, output policy, sensitive-data detection on the response).
3. **Given** a task ends, **When** the activity log is read, **Then** there is exactly one `tool_call` row for it, carrying the request id of the creating request, its work session, and `task {id, mode, final_status, ended_by}`; polls add no rows.
4. **Given** a running task, **When** the server is disabled, removed or replaced, **Then** the task ends `cancelled` with `ended_by: server_change`.
5. **Given** a principal at its active-task limit, **When** it creates another task, **Then** the call is refused synchronously with a JSON-RPC error that names the limit, and no work starts.

---

### User Story 4 - A task that needs input (Priority: P3)

An upstream task stops for an elicitation or a sampling request. The client that created the task is asked, its answer goes back to the upstream, and the task continues.

**Why this priority**: needed for tools that confirm with a human mid-way; builds on the existing relay.

**Independent Test**: fixture upstream task that elicits a name, a client that answers; the task completes with the answer in its result.

**Acceptance Scenarios**:

1. **Given** an upstream task moves to `input_required` and sends an elicitation that names its task, **When** a client session of the task's principal on the task's endpoint is connected and declared elicitation, **Then** mcpproxy relays the request with the related-task id rewritten to the proxy id, and relays the answer back.
2. **Given** no such session is connected, **When** the request arrives, **Then** it is declined (the same rule as an elicitation without a client today), and the proxy task shows `input_required` until the upstream decides.
3. **Given** the relayed payload, **When** it reaches the client, **Then** it is subject to the same checks as any relayed elicitation or sampling request (a task is not a higher-trust channel).

---

### User Story 5 - The 2026 era is a switch, not a project (Priority: P3)

When Spec 058 lifts the era pin, a 2026 client gets the `io.modelcontextprotocol/tasks` extension, and a 2026 upstream's tasks are carried, with no change to the registry, the gates or the activity log.

**Independent Test**: translation table tests between the two shapes; after the pin lift, the same User Story 1 and 2 tests pass against 2026 fixtures.

**Acceptance Scenarios**:

1. **Given** a 2026 client that declares the extension on its request, **When** it calls an eligible tool, **Then** mcpproxy may answer with a flat `CreateTaskResult` (`resultType: "task"`), and `tasks/get` carries `result` / `error` when the task ends.
2. **Given** a 2026 client that did not declare the extension, **When** it calls a tool that can only run as a task, **Then** the answer is `-32021` with `requiredCapabilities.extensions["io.modelcontextprotocol/tasks"]`.
3. **Given** a 2026 client, **When** it calls `tasks/result` or `tasks/list`, **Then** the answer is method not found; `tasks/update` is accepted and forwarded to an upstream task in `input_required`.

### Edge Cases

- `params.task` on a non-eligible built-in (D6): ignored, the call runs synchronously (2025: the tool is not listed with task support; the spec says the server SHOULD refuse with `-32601`; mcpproxy follows that SHOULD only for tools listed `forbidden`, see FR-007).
- `params.task.ttl` absent, zero, negative or above the maximum: clamped to the configured default / maximum; the actual value is reported in every task answer.
- A task that reaches its TTL while running: cancelled (`ended_by: ttl`), then forgotten; later requests answer "task has expired" until the expired-id memory is swept, then "task not found".
- `tasks/result` while running: blocks until the task ends, the caller's request ends, or the server shuts down; a blocked waiter never holds a lock other waiters need.
- `tasks/cancel` on an ended task: `-32602` (2025 rule), the task is unchanged.
- An upstream that returns a `CreateTaskResult` to a call that did not ask for one: treated as an invalid response (an error result), never as an empty success.
- An upstream task id reused by the upstream for a different call: impossible to observe, because mcpproxy keys its mapping by proxy id and never looks tasks up by upstream id except in a relayed request's related-task meta, which is checked against the server (FR-024).
- `code_execution` as a task whose script calls tools: its sub-calls stay synchronous inside the script; only the outer call is a task.
- The same agent token rotated (Spec 124 staged rotation): the new secret of the same token resolves to the same principal and can read its tasks; a revoked token reads nothing.
- Server edition: a user's tasks are visible only to that user.

## Requirements *(mandatory)*

### Functional Requirements

**Configuration and capability**

- **FR-001**: A `tasks` config object MUST exist with `enabled` (default `false`, env `MCPPROXY_TASKS_ENABLED`), `max_active_per_principal` (default 16), `max_active` (default 256), `default_ttl` (default 1h) and `max_ttl` (default 24h). It MUST hot-reload: turning it off refuses new tasks and stops declaring the capability on new sessions, and leaves running tasks to finish.
- **FR-002**: While enabled, every client-facing Streamable HTTP surface MUST declare `capabilities.tasks` with `cancel` and `requests.tools.call` and without `list` in the `initialize` result of a session that negotiated `2025-11-25`. It MUST NOT declare it while disabled, on a session that negotiated an older version (tasks did not exist there), on the legacy SSE transport, or on stdio (Out of scope).
- **FR-003**: While enabled, eligible tools (D6) MUST be listed with `execution.taskSupport: "optional"`, except upstream tools whose stored `task_support` is `forbidden`, which carry no `execution` member. While disabled, Spec 137 FR-029 applies unchanged.

**Creating a task**

- **FR-004**: A `tools/call` that carries `params.task` on an eligible tool while tasks are enabled MUST run every pre-dispatch check of the synchronous path first (D7). A refusal MUST be the synchronous response, unchanged, and MUST NOT create a task.
- **FR-005**: After the checks pass, mcpproxy MUST create the proxy task and record it before answering, so that a `tasks/get` for the returned id resolves at once. The answer MUST be a `CreateTaskResult` with status `working`, the actual TTL and a poll interval.
- **FR-006**: The proxy task id MUST carry at least 128 bits from a CSPRNG and a fixed prefix, and MUST NOT encode the principal, the server, the tool or the upstream id.
- **FR-007**: A `tools/call` with `params.task` on a tool listed `forbidden` MUST be refused with `-32601`. On a non-eligible built-in it MUST run synchronously.
- **FR-008**: Creation MUST be refused with a JSON-RPC error naming the limit when the principal has `max_active_per_principal` non-terminal tasks or the process has `max_active`. No work starts.

**Running a task**

- **FR-009**: A proxy-run task MUST execute the same upstream call path as a synchronous call (dispatch, `call_tool_timeout`, retries, response processing, output policy, response limits, sensitive-data detection), in the background, with a context detached from the creating request that keeps its request-scoped values (principal, request id, work session, profile, forwarded headers).
- **FR-010**: An upstream task MUST be used when the upstream declared task support for `tools/call` on its current connection and the tool's stored `task_support` is `optional` or `required`. mcpproxy MUST send the task-augmented call with a TTL no larger than the proxy task's remaining TTL, keep the upstream id internally, poll the upstream at its poll interval clamped to 1 s – 30 s, and fetch the final result once the upstream reports a terminal status.
- **FR-011**: The final result of an upstream task MUST go through the same response processing as a synchronous result before it is stored.
- **FR-012**: A `required` tool called without `params.task` (D9) MUST run as an upstream task awaited within the request, bounded by `call_tool_timeout`; on timeout the upstream task MUST be cancelled and the synchronous timeout error returned. On an upstream that did not declare task support, the call MUST be refused with a tool error before anything is sent.
- **FR-013**: A loss of the upstream connection while an upstream task of the `2025-11-25` era runs MUST end the proxy task `failed`, with an error that states the call may have completed upstream. mcpproxy MUST NOT resend the call.
- **FR-014**: An upstream response that is a `CreateTaskResult` (either era's shape) to a call that did not ask for a task MUST be treated as an error, never as an empty `CallToolResult`.

**Serving task methods**

- **FR-015**: `tasks/get`, `tasks/result` and `tasks/cancel` MUST be answered by mcpproxy from its registry on the surface family the task was created on. Any id that is unknown, expired, of another principal or of another endpoint family MUST get the same `-32602` "task not found" (or "task has expired" for an expired id of the same principal and family) and MUST NOT reveal which case applied.
- **FR-016**: `tasks/result` MUST return exactly the synchronous outcome (the `CallToolResult`, or the JSON-RPC error) with `_meta["io.modelcontextprotocol/related-task"]` set to the proxy id. While the task runs it MUST wait, and MUST stop waiting when the caller's request ends.
- **FR-017**: `tasks/cancel` on a running task MUST cancel its work (a proxy-run task: its context; an upstream task: a best-effort upstream `tasks/cancel`) and end the proxy task `cancelled`. On an ended task it MUST answer `-32602` and change nothing.
- **FR-018**: `tasks/list` MUST answer method not found.
- **FR-019**: A task MUST be forgotten after its TTL from creation, whatever its status; a running task reaching its TTL MUST first be cancelled. The ids of forgotten tasks MUST be remembered (bounded) long enough to answer "task has expired".
- **FR-020**: Disabling, removing or replacing a server MUST cancel its running tasks (`ended_by: server_change`); shutdown MUST cancel every running task (`ended_by: shutdown`) within the existing shutdown deadline.

**Activity log and observability**

- **FR-021**: Each task MUST produce exactly one `tool_call` activity row when it ends, in the creating request's work session and with its request id, with the duration from creation to end, the usual status, error and response fields, and metadata `task: {id, mode: "proxy"|"upstream", final_status, ended_by: "result"|"client"|"ttl"|"server_change"|"shutdown"|"upstream_reset"}`. The upstream task id MUST NOT be stored.
- **FR-022**: `tasks/get`, `tasks/result` and `tasks/cancel` MUST NOT add activity rows. Refusals before creation MUST be logged exactly as the synchronous refusal is today.
- **FR-023**: Debug logs MUST name the proxy id, server, tool, mode and status transitions, and MUST NOT log task ids at info level or above.

**Input during a task**

- **FR-024**: A server-to-client request from an upstream that names one of its upstream tasks MUST be matched to the proxy task of that server and connection; it MUST be relayed only to a connected session of the task's principal on the task's endpoint family that declared the needed client capability, with the related-task id rewritten to the proxy id; otherwise it MUST be declined as the relay declines a request without a client today. A request naming an upstream task id mcpproxy does not hold for that server MUST be declined.
- **FR-025**: A relayed input request MUST pass the same checks as any relayed elicitation or sampling request.

**2026 era**

- **FR-026**: The shapes, method names, error codes and meta keys of both eras MUST be modelled in one place with a lossless translation of task state between them (`ttl` ↔ `ttlMs`, `pollInterval` ↔ `pollIntervalMs`, wrapped ↔ flat `CreateTaskResult`, `tasks/result` ↔ the terminal `tasks/get`).
- **FR-027**: When a leg is moved to the `2026-07-28` era (Spec 058), that leg MUST use the extension: declare and detect it through `extensions`, honour the per-request client capability, answer `-32021` where the extension requires it, accept `tasks/update` and forward it to an upstream task, answer `tasks/result` and `tasks/list` with method not found, and require `Mcp-Name` = task id on Streamable HTTP.

### Key Entities

- **Proxy task**: id, principal key, endpoint family, server and tool (raw identity and incarnation), mode (`proxy`/`upstream`), status, status message, created/updated times, TTL, poll interval, the stored outcome when ended, `ended_by`, and for an upstream task the upstream id and connection epoch (never exposed).
- **Upstream task support**: per connection, which era's tasks the upstream declared and whether it covers `tools/call` and `tasks/cancel`.
- **Task route**: the decision for one call: synchronous, proxy-run task, upstream task, awaited upstream task, or refusal with its code and message.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A task-augmented call to a tool that takes 30 s returns its task handle in under 1 s, and its result is retrievable from a new connection with the same credential.
- **SC-002**: For every gate in the security matrix (at least 10 cases), a task-augmented call that the synchronous path refuses is refused with the identical response and creates no task.
- **SC-003**: 0 task ids of one principal resolve for another principal or endpoint family, across get, result and cancel.
- **SC-004**: Exactly one activity row per task, for every way a task ends (6 cases).
- **SC-005**: A `required` tool on a task-capable upstream succeeds both with and without `params.task`.
- **SC-006**: After 1,000 tasks complete and expire, the registry holds no entries beyond the bounded expired-id memory.

## Out of scope

- A durable task store that survives restart (D14).
- `tasks/list` (D11) and task status notifications to clients (`notifications/tasks/status`, `notifications/tasks`): clients poll.
- REST, CLI and Web UI views of running tasks; the activity row is the record.
- Tasks for requests other than `tools/call` (sampling or elicitation as tasks).
- Lifting the era pin itself (Spec 058 T041).
- Tasks on the stdio client surface and on the legacy HTTP+SSE transport (stdio is not reachable by default; the SSE transport predates tasks).
- Spec 114's retry gate for timed-out synchronous calls (#1321). Tasks give a correlated, retrievable outcome to clients that use them; #1321 stays open for clients that do not.

## Assumptions

- Spec 137 PR-1 (stored `task_support`) lands before this feature's PR-3; earlier PRs do not need it.
- The work-session principal key (Spec 124) is stable across MCP sessions for one credential and differs between credentials.
- mcp-go keeps the 2025 task types; if a later version adds the 2026 shapes, the translation layer (FR-026) adopts them without changing behaviour.

## Delivery

See `plan.md` "PR breakdown". In short: PR-1 protocol model (no behaviour change), PR-2 proxy-run tasks for clients, PR-3 upstream tasks and `required` tools, PR-4 input during a task, PR-5 the 2026 era once Spec 058 lifts the pin. Only the PR that completes the issue's scope (PR-4) closes #2043.

## Commit Message Conventions *(mandatory)*

### Issue References

- Use `Related #2043` in PR-1 to PR-3; `closes #2043` only on the PR that completes the scope.
- Do not use `Fixes` / `Closes` on intermediate PRs.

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
