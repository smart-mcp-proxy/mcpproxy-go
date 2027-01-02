---
id: audit-log
title: Audit Log
sidebar_label: Audit Log
sidebar_position: 7.5
description: Attributable, redacted JSONL audit lines for every tool-call authorization decision, tool call, login attempt and administrative change.
keywords: [audit, audit-log, jsonl, compliance, siem, server edition]
---

# Audit Log

The audit log is an edition-neutral, append-only JSONL stream: one JSON object per
line, written **synchronously** at the funnel that made the decision — never through
the (droppable, 256-slot) activity event bus. It is a separate, narrower record than
the [Activity Log](activity-log.md): where the activity log is a rich, queryable
history read back through REST/CLI, the audit log exists only to answer "who called
what, and what happened" from an external file or stream, with a stable schema a
security reviewer signs off once. Since Spec 133 it also answers "who changed the
rules" with `admin_action` lines. They ship slice by slice: today they cover
agent tokens, the API keys and profile bindings of clients, Connect, browser logins and
remote sign-in. [Administrative changes](#administrative-changes-admin_action) lists
each recorded action and what is still missing, so the absence of a line for any other
change means "not audited yet", not a logging failure.

There is **no** REST, SSE, MCP, CLI or Web UI surface that reads or lists audit
lines. The file or stdout stream is the only reader's surface — point a log shipper
at it.

## What gets audited

Four event kinds, one schema:

| Event | Written | Count |
|---|---|---|
| `authz` | Once per pre-dispatch authorization decision (`decision: allow` after the last gate passes and before the upstream call, or `decision: deny` at the refusing gate) | one per decision |
| `tool_call` | Once per completed dispatch whose `authz` line said `allow` — success, upstream error, a post-dispatch output-sanitisation/schema block, or a limiter shed | one per `authz allow` |
| `auth_event` | Once per terminal login attempt and once per logout (server edition only) | one per attempt |
| `admin_action` | Once per **committed** administrative effect — an agent token or client key created, rotated, revoked or deleted, a client bound to a profile, a browser login approved, issued or revoked; approvals and config changes follow in later slices. See [Administrative changes](#administrative-changes-admin_action) | one per committed effect |

Audited surfaces: `call_tool_read`/`call_tool_write`/`call_tool_destructive`,
direct-name dispatch, nested `code_execution` sub-calls, and the REST
`/tools/call` / `/code/exec` / replay paths when they reach a `(server, tool)`
pair. **Not audited in v1**: invocations of built-in tools as such —
`retrieve_tools`, `describe_tool`, `read_cache`, `set_profile`,
`upstream_servers`, `quarantine_security`, `list_registries`, `search_servers`,
`doctor`, and the `code_execution` wrapper call itself. Those have no canonical
`(server, tool)` pair and keep their existing [activity log](activity-log.md) rows
unchanged. (The administrative **effects** a built-in such as `credentials` commits
are recorded as `admin_action` lines; the invocation itself writes no `authz` line.)

A limiter shed is **not** a second authorization decision: admission runs after
every gate, so the `authz allow` line already exists; the shed is recorded on the
`tool_call` line (`outcome: rejected`, `reason: limiter_queue_full|limiter_queue_timeout`).
An agent token over its call budget ([rate limits](agent-tokens.md#call-rate-limit))
is the same: `outcome: rejected`, `reason: rate_limited`.
A post-dispatch output-sanitisation or output-schema block is likewise a
`tool_call` line (`outcome: blocked`), never a second `authz` line — the call was
authorized.

### Count invariants

`#authz == #pre-dispatch decisions`; `#tool_call == #authz(decision=allow)`; no
line for a built-in invocation as such; no `authz`/`tool_call` line ever carries
`caller.kind: session_user` (tenant sessions cannot reach dispatch — see
[server-edition SSO hardening](/features/oauth-authentication)); no `authz` line
carries `outcome` or an `output_*` reason; `#auth_event(surface=login) ==` the
number of terminal login attempts. These hold even when the activity event bus is
saturated (2,000 dispatches with the bus at its 256-slot cap still produce 2,000
`authz` lines and the matching `tool_call` lines) — the audit sink never shares
the bus's drop-on-full behaviour.

## Configuration

See [Configuration File → `audit_log`](/configuration/config-file#audit_log-edition-neutral-jsonl-audit-record)
for the full key reference (`enabled`, `path`, `stdout`, `max_size_mb`,
`max_backups`, `max_age_days`, `compress`) and environment overrides.

Defaults differ by edition, the code does not:

- **Personal edition**: `enabled: false`. A single-operator proxy already keeps
  the activity log; a second copy of every call by default doubles the PII
  surface with no consumer.
- **Server edition, block absent**: `enabled: true, stdout: true, path: ""` —
  container-native, one startup line states it.
- **Server edition, `enabled: false` explicit**: nothing is written; a startup
  warning says attribution is off.

### Docker / stdout

`audit_log.stdout` writes raw JSON lines straight to `os.Stdout`, bypassing the
coloured console log encoder — the two streams never interleave malformed JSON.
In the distroless server image, `mcpproxy version`/`doctor` need `--entrypoint`
(the image has no shell); stdio upstreams remain unavailable there as today.

```bash
# Tail the audit stream out of a running container
docker logs -f my-mcpproxy | jq -R -c 'fromjson? // empty | objects | select(.schema_version == 1)'
```

### Native stdio transport exception

Under `mcpproxy serve` with no listener, standard output **is** the MCP
JSON-RPC transport, so the stdout sink can never be used there:

- Block **absent** → the server-edition default resolves to `{enabled: false}`
  with one `WARN` naming `audit_log.path` as the stdio-compatible sink (only the
  default is suppressed — an explicit value always wins).
- Explicit `enabled: true, stdout: true` with **no `path`** → a sink-construction
  failure: the process exits with code `4` and
  `audit_log.stdout cannot be used under the stdio transport (stdout carries JSON-RPC); set audit_log.path`.
- Explicit `path` (with or without `stdout: true` alongside it) → the file sink is
  used; a redundant `stdout: true` is dropped with the same `WARN`.

The HTTP transport is unaffected by any of this.

### Sink failure policy

An unwritable `audit_log.path` at boot fails startup with exit code `4` and an
actionable message (`audit_log.path %q cannot be opened for append: %v`). A
**runtime** write failure (disk full, permissions revoked, …) never fails the
call it would have recorded: it increments the `mcpproxy_audit_write_failures_total`
counter (when metrics are enabled), is surfaced as a `mcpproxy doctor` finding,
and is logged at most once per minute. There is no `audit_log.strict` mode.

After a short write the sink resumes at a record boundary: before the next record
it writes a lone newline, so a torn tail is never glued onto the next line; while
that repair fails it appends nothing. On open it checks that the file ends in a
newline and repairs it the same way, in that file, before anything can rotate it,
and checks again, once the writer holds it, that the path still names that file and
that its tail still ends in a newline (a file
replaced and put back within the instant the writer opens it is not detected: the
sink cannot see the writer's own handle; a write-only file, which the daemon cannot read, gets one newline at open instead:
an empty line on a clean file, which shippers skip). The stdout sink has no file to inspect: a
process that exits mid-line leaves that line torn for the next reader, so stdout
delivery is best-effort per line — skip malformed lines in the shipper. A line the builder rejects is not written;
rejections are counted apart from write failures and reported by `mcpproxy
doctor`. Counters count attempts, not records: verify records by reading the file,
and have the shipper skip a malformed line independently (below).

### Crash window

The `authz` line is written **before** the upstream call, so a process killed
mid-call still leaves the record that a (possibly destructive) call was
authorized — but the matching `tool_call` line for that one in-flight call is
lost. This is the one documented gap in the "every decision has a line"
guarantee: it affects at most the calls in flight at the moment of a crash, never
completed or subsequent calls.

## Schema (`schema_version: 1`)

The wire format is a JSON Schema (draft 2020-12) checked in at
[`docs/schemas/audit-line-v1.schema.json`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/docs/schemas/audit-line-v1.schema.json) —
validate against it directly; the tables below are a human-readable summary of
the same contract. (Publishing it as a static, versioned URL under
`docs.mcpproxy.app` is tracked as a docs-site follow-up alongside the sidebar
entry for this page — see `verification.md`.)

### Common keys (every event)

| Key | Required | Notes |
|---|---|---|
| `schema_version` | ✔ | Always `1` |
| `ts` | ✔ | RFC 3339, UTC (`Z`), fixed nine fractional digits: `2006-01-02T15:04:05.000000000Z` — not `RFC3339Nano`, which trims trailing zeros |
| `event` | ✔ | `authz` \| `tool_call` \| `auth_event` \| `admin_action` |
| `request_id` | ✔ (optional on `admin_action`) | Activity request id — the join key to `mcpproxy activity list --request-id <id>` when a matching activity row exists and the value was not masked (a completed REST replay writes this line but no activity row; a `code_execution` sub-call the sandbox refuses on authorization (for example an out-of-scope server, a profile tool-policy refusal, an unresolved tool or a missing token permission) before it reaches the tool bridge gets its own id on each record, so its `authz` line does not join; other refusals before the bridge, such as `MAX_TOOL_CALLS_EXCEEDED`, write no such records) (`activity show` takes the activity record's own id, not this one). On `admin_action` it is present iff a request caused the effect |
| `transport_request_id` | optional | REST only: the request's `X-Request-Id`, subject to the same credential mask as `request_id` (a masked value is no longer a join key). A tool call's `request_id` is the attempt id MCPProxy mints, so the two differ. `mcpproxy activity list --request-id` takes either value as its filter, and finds a row only where that value was stored in a field the reader can see (a completed REST replay has no activity row) |
| `parent_id` | optional | Nested `code_execution` children only — the wrapper's activity request id (a correlation key; the wrapper writes no line of its own) |
| `session_id`, `work_session_id` | optional | Activity resolver values |
| `origin` | ✔ | `local` (TCP) \| `socket` (tray) \| `remote` (reserved, not yet emitted) |
| `source` | ✔ | Mount point: `mcp` (`/mcp*`), `api` (every REST-originated line), `internal` (proxy-originated) — **never** derived from the caller-asserted `X-MCPProxy-Client` header |
| `caller` | ✔ | `{kind, user_id, user_email, email_hash, role, provider, token_name, token_prefix, profile_pin}` — see [Caller identity](#caller-identity) |
| `client` | optional | `{name, version}` caller-asserted (MCP `clientInfo` / `X-MCPProxy-Client`) — untrusted; `{ip}` via `trusted_proxies` |
| `profile` | optional | |

### `authz` — one per pre-dispatch decision

| Key | Required | Notes |
|---|---|---|
| `surface` | ✔ | `call_tool_read`\|`call_tool_write`\|`call_tool_destructive`\|`direct`\|`code_execution`\|`rest` |
| `server`, `tool`, `operation` | ✔ | Canonical `(server, tool)` pair, recorded even on a non-disclosing refusal |
| `decision` | ✔ | `allow`\|`deny` |
| `reason` | ✔ | `none` iff `allow`; else one closed pre-dispatch gate — see [Reason vocabulary](#authz-reason-vocabulary) |
| `disclosed` | required when `deny` | `false` for a non-disclosing refusal (the caller's own response is unchanged) |
| `args_sha256`, `args_bytes` | ✔ | See [Argument hashing](#argument-hashing-and-redaction) |
| `parent_id` | optional | Nested children only |
| Forbidden | — | `outcome`, `error_class`, `duration_ms`, `request_bytes`, `response_bytes`, `flags` — those belong to `tool_call` lines; the `authz` line is written before the call exists |

#### `authz` reason vocabulary

`intent_invalid` · `intent_rejected` · `profile_scope` · `profile_tier` ·
`profile_rule` · `profile_unannotated` · `token_scope` · `token_permission` · `server_quarantined` · `tool_pending_approval` ·
`tool_changed_approval` · `tool_not_callable` · `other`

`profile_scope` is a profile refusing a server outside its scope (non-disclosing,
`disclosed: false`). `profile_tier`, `profile_rule` and `profile_unannotated` are
a profile's tool policy refusing a tool inside its scope: the tier cap, a deny
rule, or an unannotated tool under a fail-closed policy. They are disclosed
refusals (`disclosed: true`) and match the `block_reason` of the same call in the
activity log. The same reasons are written for a refusal inside a
`code_execution` script. `profile_code_execution` and `profile_management` are
not audit reasons: those built-in tools are not audited per call.

### `tool_call` — one per `authz allow`, at completion

| Key | Required | Notes |
|---|---|---|
| `surface`, `server`, `tool`, `operation`, `args_sha256`, `args_bytes` | ✔ | Same values as the paired `authz` line |
| `outcome` | ✔ | `success`\|`error`\|`blocked` (post-dispatch output sanitisation/schema)\|`rejected` (limiter shed or token rate limit) |
| `reason` | required iff `blocked`/`rejected`; forbidden on `success`/`error` | `output_sanitisation`\|`output_schema`\|`limiter_queue_full`\|`limiter_queue_timeout`\|`rate_limited` |
| `error_class` | required iff `error`; forbidden otherwise | `upstream_error`\|`upstream_timeout`\|`upstream_unavailable`\|`validation`\|`sanitisation`\|`internal`\|`cancelled` — a bounded class, never message text |
| `duration_ms` | ✔ | |
| `request_bytes`, `response_bytes` | optional | As measured by the completion path (pre-truncation) |
| `parent_id` | optional | Nested children |
| Forbidden | — | `decision`, `disclosed`, `flags` |

### `auth_event` — one per terminal login attempt, one per logout (server edition)

| Key | Required | Notes |
|---|---|---|
| `surface` | ✔ | `login`\|`logout` |
| `reason` | ✔ | The singular terminal result — see [Reason vocabulary](#auth_event-reason-vocabulary) |
| `flags` | optional | Closed array of non-terminal facts of the same attempt: `provider_rebound`\|`redirect_rejected`\|`groups_claim_missing`; omitted when empty |
| `caller.user_id` | when the store was reached and a record exists (`ok`, `logout`, `subject_mismatch`, `user_disabled`, `internal_error`) | forbidden on `provider_error` |
| `caller.email_hash` | only when a verified email is known and the store was **not** yet consulted (`domain_not_allowed`, `userinfo_subject_mismatch`, `provider_error` raised by the userinfo fetch after a verified ID token) | forbidden beside `user_id`/`user_email` — SHA-256 of the normalised email |
| `caller.kind` | ✔ | `session_user`\|`session_admin`\|`anonymous` (refused before identity) |
| `client.ip` | optional | Via `trusted_proxies` |
| Forbidden | — | `server`, `tool`, `operation`, `decision`, `disclosed`, `outcome`, `error_class`, `duration_ms`, `request_bytes`, `response_bytes`, `args_sha256`, `args_bytes`, `parent_id`, `profile` |

Identity is **stage-dependent, not reason-dependent**: pre-identity refusals
(`state_invalid`, `authorization_denied`, `discovery_failed`, `provider_error`
from discovery/JWKS/token-exchange, `id_token_invalid`, `nonce_mismatch`,
`audience_mismatch`, `issuer_mismatch`, `token_expired`, `email_missing`,
`email_unverified`) carry neither `user_id` nor `email_hash` — an unverified
claim is never hashed. `provider_error` is the one reason that occurs at two
stages: before the user store is consulted, or raised by the userinfo fetch
*after* a verified ID token, in which case it carries `email_hash` of the
verified email and never `user_id`. An abandoned redirect (pending state that
never returns) writes no line.

#### `auth_event` reason vocabulary

`ok` · `logout` · `authorization_denied` · `id_token_invalid` · `nonce_mismatch`
· `audience_mismatch` · `issuer_mismatch` · `token_expired` · `email_missing` ·
`email_unverified` · `domain_not_allowed` · `subject_mismatch` ·
`userinfo_subject_mismatch` · `user_disabled` · `state_invalid` ·
`provider_error` · `discovery_failed` · `internal_error`

## Administrative changes (`admin_action`)

One line per **committed** administrative effect, written synchronously where the
effect persisted, from what the storage transaction reported — not from the request
or the response. A request that commits nothing (a refusal, a no-op such as revoking
an already-revoked token) writes nothing; a request that fails after part of it
committed writes the lines for what persisted. Lines never go through the event
bus, so their count is unaffected when the bus is saturated. A failed write never
refuses or undoes the change (the [sink failure policy](#sink-failure-policy)
applies). The binding contract is
[`specs/133-admin-action-audit/contracts/admin-action-line.md`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/specs/133-admin-action-audit/contracts/admin-action-line.md).

**Recorded today** (Spec 133): the operator's agent tokens, clients (their API keys,
profile bindings and browser logins), Connect and remote sign-in. What is
[not recorded yet](#not-recorded-yet) is listed after the tables.

Agent tokens:

| `action` | Doors | `changes` |
|---|---|---|
| `token.create` | `POST /api/v1/tokens`, `mcpproxy token create`, MCP `credentials create_token` | `/token_prefix` (after); `/created_at` (after); `/revoked` (`false`, after); `/expires_at` (after, or `withheld` for a token that never expires); `/allowed_servers` (the `*` sentinel shown, a list of server names withheld); `/permissions` (withheld); and, when set, `/profile_pin` (withheld), `/purpose` (withheld), `/guard_bound` (`true`), `/issuer` (who issued it: withheld), `/rate_limit/per_minute` and `/rate_limit/burst` (integers) |
| `token.rotate` | `POST /api/v1/tokens/{name}/regenerate`, `mcpproxy token regenerate` | `/token_prefix` before and after, from the rotating transaction; `/rotated_at` (the stored rotation time: before when the token was rotated earlier, and after) |
| `token.revoke` | `DELETE /api/v1/tokens/{name}`, `mcpproxy token revoke`, MCP `credentials revoke` with `token` | `/token_prefix` (before), `/revoked` (`false` → `true`) and `/revoked_at` (after, the stored revocation time) — only when the token was not already revoked |
| `token.delete` | `DELETE /api/v1/tokens/{name}/permanent`, `mcpproxy token delete` | `/token_prefix` (before). Its activity row is a `profile_change` with `change: credential_delete` |

Clients: their API keys, profile bindings and browser logins. The `target` of a
`client.*` line is `{kind: client, name, ref}`; the table says what a `login.*` line
names:

| `action` | Doors | `changes` |
|---|---|---|
| `client.create` | `POST /api/v1/clients`, `mcpproxy client add`, MCP `credentials create_client`, and a connect that gives the client its first key or replaces a dead one (below) | `/token_prefix`, `/created_at`, `/revoked` (`false`) and `/expires_at` (after); `/allowed_servers` (the `*` sentinel); `/permissions` and `/profile_mode` (withheld); and, when set, `/profile_pin`, `/display_name`, `/purpose` and `/issuer` (withheld) |
| `client.rotate_stage` | `POST /api/v1/clients/{client}/rotate` and `mcpproxy client rotate`, and a connect of a client whose key is active (below) | `/pending_token_prefix` (after; also before when an earlier staged key was replaced) and `/rotation_started_at` (after; also before when it replaced an earlier staged rotation). Both keys work from this moment |
| `client.rotate_finalize` | `POST /api/v1/clients/{client}/rotate/finalize`, `mcpproxy client rotate --finalize`, and a connect once the client's config file holds the staged key | `/token_prefix` before and after |
| `client.rotate_rollback` | the proxy itself (below), and a connect whose config write failed | `/pending_token_prefix` and `/rotation_started_at` (before): the staged key was dropped, the active one keeps working |
| `client.key_revoke` | `DELETE /api/v1/clients/{client}/api-key`, MCP `credentials revoke` with `client`, and `DELETE /api/v1/tokens/client-<id>`; a connect that made a new key and then could not write the config file; and undoing a connect | `/token_prefix` (before), `/revoked` (`false` → `true`), `/revoked_at` (after), and `/pending_token_prefix` (before) when a staged key stopped working too |
| `login.register` | a client registers itself at `POST /oauth/register`, before anyone has signed in, so `caller.kind` is `anonymous`. A refused registration writes nothing | none. The target is `{kind: login_registration, name}`: `name` is the `client_id` the proxy assigned. The name and return addresses the client sent are not recorded. No activity row exists for it |
| `login.issue` | a client exchanges an approved sign-in for its login at `POST /oauth/token` (`internal`, `policy: login_exchange`: the administrator's decision is the `login.approve` line). Refreshing a login writes nothing | none. The target carries both `grant_id` and the `authorization_id` of its approval. A login that creates the client adds one `client.bind` line with the same `request_id` |
| `login.revoke` | `DELETE /api/v1/clients/{client}/logins/{grant_id}`, `mcpproxy client revoke-login`, MCP `credentials revoke` with `client` and `grant`; one line per login that a client-wide revoke cut off, with the same `request_id` as its `client.key_revoke` (a client without an API key gets only the login lines); a login that a new one replaced (`internal`, `policy: login_replaced`); and a login revoked because its code or an old refresh token was presented again (`internal`, `policy: login_replay`) | `/revoked`, `/revoked_at`. The target carries `grant_id`, `client_ref` and `client_id` (or `client_id_withheld`) |
| `login.approve`, `login.deny` | the decision on a waiting browser sign-in (Web UI, macOS app, `POST /api/v1/oauth/authorizations/{id}/approve\|deny`) | none. The target carries `authorization_id` instead of `grant_id`: no login is stored yet. Approve names its client as `login.revoke` does; deny only when the sign-in came to a client's own address |
| `login.cancel` | a client-wide revoke, or a forget, a disconnect or an undone connect that cuts the client off, made before the approved sign-in was completed; or an exchange that failed, which uses up the approved code (`internal`, `policy: login_exchange`) | none; the same target as its `login.approve`. One line per cancelled approval, also when nothing else changed or the request then failed. A sign-in that was still waiting for a decision gets no line |
| `client.bind` | `PUT /api/v1/clients/{client}/binding`, `POST /api/v1/clients/bulk-assign` (one line per client that moved), `mcpproxy client set-profile\|lock\|unlock`; and next to `client.create` when a new key changes the binding a client's browser logins already used; a reconnect with another profile or mode; and a failed or undone connect that puts the earlier binding back | `/profile_pin` and `/profile_mode`, each only when it changed (withheld) |
| `client.forget` | `DELETE /api/v1/clients/{client}`, `mcpproxy client forget`, and `DELETE /api/v1/connect/{client}` when it cuts the client off | the same entries as `client.key_revoke` when a live key was revoked, and `/logins` (`n` → `0`) when browser logins were deleted; the deleted logins get no line of their own |
| `token.delete` | `DELETE /api/v1/tokens/client-<id>/permanent` | `/token_prefix` (before), and `/pending_token_prefix` (before) when a key was staged |

The `ref` belongs to the client, not to one key, so it stays the same when the key
is rotated, revoked or issued again. The client id is shown only when the proxy
recorded that an administrator typed it (or that it is a built-in client such as
`cursor`). A client that existed before this record, or whose id came from a browser
login, has `name_withheld: true`.

The proxy also resolves a staged rotation by itself: a supported client's from the
key its config file holds, a custom client's once both keys have worked for 24
hours. It does this when a client is read (`GET /api/v1/clients/{client}`,
`GET /api/v1/connect/{client}…`), before a connect or a rotation, and at startup.
Listing clients (`GET /api/v1/clients`, MCP `profiles list_clients`) opens no config
file, so it resolves custom clients only. The line is `client.rotate_finalize` or
`client.rotate_rollback` with `caller: {kind: internal}`. In a request it has
`trigger: policy`, `policy: rotation_reconcile` and the `request_id` of the request
that led to it; at startup it has `trigger: startup` and no `request_id`.

Connect works in steps, and each step that is stored writes its own line, all with the
`request_id` of the one request: `POST /api/v1/connect/{client}`, its undo,
`POST /api/v1/clients/{client}/rotate` for a supported client, and
`POST /api/v1/clients/upgrade-admin-key-holders`. A first connect is one
`client.create`, plus `client.bind` when it changes the binding of the client's browser
logins. A reconnect is `client.rotate_stage`, `client.bind` if the profile or
mode changed, and `client.rotate_finalize`. When a step fails, the lines of the steps
that were stored stay, and the cleanup adds its own. If the client's config file cannot be written, a first
connect is `client.create` followed by `client.key_revoke`, and a reconnect is
`client.rotate_stage` followed by `client.rotate_rollback`. Changes to the
client's own config file, and a connect without a key, write no line.

While the core is stopped, `mcpproxy connect` and `mcpproxy disconnect` change the
stored keys themselves and append the same lines to the file at `audit_log.path`, with
`caller: {kind: cli_offline}` and no `request_id`. A staged rotation they resolve first
is still the proxy's decision (`internal`, `policy: rotation_reconcile`). They write
nothing when `audit_log` is off or goes only to stdout, they never rotate the file, and
they create it only when there is a line to write. If the file cannot be written, the
command prints one warning on stderr and its exit code does not change. That includes a
relative `audit_log.path`: it is relative to the directory the core runs in, which the
command cannot know, so set an absolute path. Do not share one audit file between two
data directories.

The administrator's changes to [remote sign-in](remote-oauth.md) write the same
actions, from the Web UI, the macOS app, `/api/v1/oauth/remote/…` and
`mcpproxy oauth …`:

| Change | Lines |
|---|---|
| add a client | `client.bind` with `/created_at`, `/native`, and `/profile_pin`, `/profile_mode` and, when set, `/display_name` (withheld). It is not `client.create`, because no key is issued |
| bind it to another profile | `client.bind` with `/profile_pin` (withheld) |
| mark or unmark it as a desktop app | `client.bind` with `/native` (`true` or `false`) |
| approve or deny a request | `login.approve` or `login.deny`. A wrong code writes nothing |
| revoke its logins | one `login.revoke` per login |
| remove it | `client.forget`, with `/logins` (`n` → `0`) when it had any |
| `mcpproxy oauth remote reset` | one `client.forget` per client |

Binding, unmarking, revoking and removing also end a sign-in that was approved but not
completed; each one adds a `login.cancel`.

What a remote client does itself, at the public addresses, writes the lines of a local
browser login: `login.register` when it registers (`caller.kind` is `anonymous`),
`login.issue` when it exchanges an approved sign-in, `login.cancel` when that exchange
fails and uses up the code, and `login.revoke` with `policy: login_replay` when it
presents an old refresh token again. A used code presented again is refused and changes
nothing. The `origin` of these lines is `local`, as for every request that arrives
through the tunnel.

Not recorded yet: that `mcpproxy oauth remote reset` removed the remote-mode marker (a
reset with no remote client writes no line); and a binding that renaming or deleting a
profile rewrites.

A configuration change can end sign-ins too:

| Configuration change | Lines |
|---|---|
| browser login switched off | one `login.cancel` per sign-in that was approved but not completed, local and remote |
| remote mode switched off | one `login.cancel` per approved remote sign-in |
| another `remote_oauth.public_origin` | the same, and one `login.revoke` per remote login of the previous origin |
| a redirect URI removed from `remote_oauth.redirect_uris` | one `login.cancel` per approved remote sign-in that used it |

After `PATCH /api/v1/config` or `POST /api/v1/config/apply` (and the Web UI and apps that
use them) the line carries the caller and `request_id` of that request. After an edit of
the config file it carries `caller: {kind: internal}` and `trigger: config_file`, without
a `request_id`. A sign-in that was still waiting for a decision writes nothing. Stored
logins stop working while browser login or remote mode is off, but they are kept, so that
writes nothing either. The configuration change itself has no line yet.

A policy write that changes a binding, an approved proposal included, is recorded in
the activity log as `policy_change`, not here.

A stored client-credential record (kind `client`) reached through
the token doors — `DELETE /api/v1/tokens/client-<id>` and
`DELETE /api/v1/tokens/client-<id>/permanent` (and `mcpproxy token revoke|delete
client-<id>`) — is recorded with a `client` target (above). What decides this is the stored kind, not the name: an agent token that
happens to be named `client-…` (one created before the prefix was reserved) is
revoked and deleted with ordinary `token.revoke` / `token.delete` lines.

### Not recorded yet

These follow in later slices. The schema's closed `action` enum already holds the full
action list, so an action in the enum is not proof that it is written.

- Secrets stored in or deleted from the keyring.
- A sign-in that is cancelled because browser login was switched off.
- The few remote sign-in changes that the paragraph starting "Not recorded yet" above
  names. Every other remote sign-in change of the administrator is recorded.
- Approvals: quarantine, tool, prompt and skill reviews, scanners and signature bundles.
- Config changes: servers, registries, profiles and global settings.
- The server edition's own changes: tenant-owned tokens (`/api/v1/user/tokens…`), users
  and shared servers.

### Line format

Example (the CLI over the tray socket rotating a token):

```json
{"schema_version":1,"ts":"2026-11-24T10:15:02.123456789Z","event":"admin_action","origin":"socket","source":"api","request_id":"01JD5QX7","caller":{"kind":"socket"},"client":{"name":"cli/0.77.0","surface":"cli"},"action":"token.rotate","target":{"kind":"agent_token","name":"ci-bot","ref":"tok_7q2m9x4k"},"outcome":"success","changes":[{"field":"/token_prefix","before":"mcp_agt_a1b2","after":"mcp_agt_9f8e"}]}
```

| Key | Required | Notes |
|---|---|---|
| `action` | ✔ | One value of a closed `<area>.<verb>` vocabulary |
| `target` | ✔ | What changed. An agent token is `{kind: agent_token, name, ref}` (`owner_user_id` for a tenant token); `ref` is an opaque identifier stored on the token at create and kept across rotation, so two names that look alike once capped stay distinguishable. A name carrying a private-key block is never written: `name_withheld: true` beside the `ref` |
| `outcome` | ✔ | `success` — the effect committed |
| `changes` | optional | `[{field, before?, after?}]`, `[{field, withheld: "secret"\|"value"}]`, or a name-list diff `[{field, added?, removed?, added_count, removed_count, truncated?}]` (today only `/allowed_servers`, whose `*` sentinel is shown). `field` is a JSON Pointer. A value appears only for typed, non-free-text fields (booleans, closed enums, bounded integers, timestamps, display prefixes, counts, name lists); every other value is withheld, with **no** value and **no** hash. Capped at 128 entries (`changes_truncated`, `changes_count`) |
| `request_id_masked` | optional | `true` when the `request_id` on the line differs from the one the request carried: a credential-shaped id was masked, or one over 256 characters was cut (that line's join is lost). An unmarked `request_id` is the join key itself, at most 256 characters; a marked one is at most 270 (256 plus `...(truncated)`) |
| `trigger`, `policy` | iff the proxy decided or observed | `trigger` iff `caller.kind` is `none` or `internal`: `none` (an observed external edit) takes `config_file` only; `internal` takes `config_file`, `admission`, `policy`, `startup` or `schedule`; `policy` iff `trigger: policy` |
| `client.surface` | optional | `web`\|`macos`\|`cli`\|`mcp`\|`api` — classified at the ingress. On REST it is caller-asserted (`X-MCPProxy-Surface` / `X-MCPProxy-Client`) and untrusted, like `client.name`; a native MCP call (the built-in admin tools) is `mcp` from its ingress, whatever headers were sent |

An `admin_action` line never carries `surface`, `operation`, `decision`, `disclosed`,
`reason`, `server`, `tool`, `args_sha256`, `args_bytes`, `error_class`, `duration_ms`,
`request_bytes`, `response_bytes`, `flags`, `parent_id` or `transport_request_id`.
A line is at most 16 KiB.

`caller` is derived exactly as for `authz` lines (the AuthContext, then the
connection source): `api_key` over TCP, `socket` for the CLI or tray over the
socket, `stdio` for native stdio administration, `agent_token`, `session_admin` /
`session_user` in the server edition. Two kinds are new and legal only here:
`none` (the proxy observed a change it did not make, e.g. a config file edit) and
`cli_offline` (an offline CLI command with the core stopped). Neither carries
`request_id`.

**Residual exposure.** Values never enter a line — they have no path in. Labels
(names an administrator chose, a caller's `X-Request-Id`, `client.name`) are
recorded as chosen, through the per-field credential mask. The mask matches fixed
shapes only — the proxy's own `mcp_agt_` / `mcp_cli_` / `mcp_oat_` / `mcp_ort_`
tokens, GitHub `ghp_…` and `github_pat_…`, `sk-…`, `AKIA…`, JWTs, `Bearer …` — so a
secret with no recognisable shape (a 64-hex API key pasted into a token name, or
another service's key sent as an `X-Request-Id` label that passes the ingress
checks below) can reach the audit file when the request writes a line, as it
already reaches the activity log and `authz` lines. A REST `X-Request-Id` that
contains a credential the same request presents (any non-empty `Authorization`
token, `X-API-Key` or `?apikey=` value whatever its length, or a cookie value of 16
bytes or more; more than 32 such
values, or a raw query string plus every `Authorization`, `X-API-Key` and
`Cookie` header field (each field counted at its raw length plus 64 bytes, and every `;` in a
`Cookie` field at another 62, so HTTP/2's `; `-joined `Cookie` field costs
exactly what separate fields do) over 16 KiB,
always get a fresh id), contains the proxy's own admin API key on a socket connection
(TCP has no separate admin-key check; see the [REST reference](/api/rest-api) for the full rule) or matches one of the masked shapes is
replaced by a fresh UUID when the request arrives, so no id taken from the
header carries it: the `X-Request-Id` response header, the `request_id` log field
and the activity rows' `transport_request_id` hold the fresh UUID. Other request
data that repeats the value is recorded as usual: a `User-Agent` in the HTTP log,
and a tool or server name in a tool call's `request_id`, which is the attempt id
the core builds from the time, the target names and a counter; records written before this release may still hold such a value. Per-field mask hits are counted and surfaced by `mcpproxy doctor`.
A masked span keeps its first four and last two characters only when the whole
matched span is at least 16 characters long and, for a bearer credential, the part
after the scheme and its whitespace is too; anything shorter is written as `***`.
So a 12-character `AKIA…` key (16 with its prefix) keeps its last two characters,
while `Bearer` plus padding and a short value keeps none.
One narrow rewrite: a label holding a control character that JSON writes as a
`\u00XX` escape keeps it, unless that escape would join the label into a
credential shape when the line is read as text (`\u000e` followed by `yJ…` reads
as `eyJ…`); only then are those characters written as `?`.

**Crash window.** An `admin_action` line is written right after its effect
commits. A process killed between the commit and the write keeps the change and
loses its line — the same window as the `tool_call` line of a dispatched call
(the `authz` line is written before dispatch, so it is not exposed to it). The audit file therefore
proves that a change happened; the absence of a line does not prove that it did
not — check the activity log or the stored state as well.

**File order is not commit order.** `ts` is the commit time of the effect; order
by `ts`, not by position in the file.

## Caller identity

The table below is the rule for `authz`, `tool_call` and `auth_event`.
`admin_action` differs in three ways (its schema block states them): an agent
token may be named by `token_name_withheld: true` plus `ref` instead of
`token_name`; an owned caller's `user_email` is omitted when it is not a valid
address (`user_id` still requires `role` and `provider`); and `session_user`,
`none` and `cli_offline` are legal.

`caller.kind` is derived from `auth.AuthContextFromContext(ctx)` +
`transport.GetConnectionSource(ctx)` — never from arguments, a caller-supplied
header, or `_auth_*` request metadata, so it cannot be forged by a caller and
cannot be dropped under load.

| `caller.kind` | Meaning | Carries | Never carries |
|---|---|---|---|
| `api_key` | `X-API-Key` / `?apikey=` administrator | — | `user_id`, `user_email`, `email_hash`, `role`, `provider`, `token_name`, `token_prefix` |
| `socket` | Tray, over the Unix socket / named pipe | — | same as `api_key` |
| `stdio` | Native `stdio` transport (administrator context, no listener) | — | same as `api_key` |
| `anonymous` | `require_mcp_auth: false`, no credential presented | — (except `email_hash` on the three `auth_event` reasons above) | `user_id`, `user_email`, `role`, `provider`, `token_name`, `token_prefix` |
| `agent_token` | `mcp_agt_…` | `token_name`, `token_prefix`; when owned, all of `user_id`/`user_email`/`role`/`provider` together | `email_hash`; an ownerless token also carries none of `user_id`/`user_email`/`role`/`provider` |
| `oauth` | A remote browser-login token (`mcp_rat_…`) used through your own tunnel ([remote sign-in](remote-oauth.md)); audit lines caused by a remote token carry this kind | `grant_id`, `token_prefix`, `token_name`; `profile_pin` when bound | `user_id`, `user_email`, `email_hash`, `role`, `provider`. `grant_id` appears on no other kind |
| `session_user` | Tenant browser/API session | `user_id`, `role: user` — **`auth_event` only**, unreachable for dispatch (FR-002/FR-003) | `email_hash`, `token_name`, `token_prefix` |
| `session_admin` | Administrator browser/API session | `user_id`, `role: admin` | `email_hash`, `token_name`, `token_prefix` |
| `internal` | Proxy-originated (on `admin_action`: the proxy decided, with a `trigger`) | — | same as `api_key` |
| `none` | `admin_action` only: a change the proxy observed and did not make | — | every identity key; never `request_id` |
| `cli_offline` | `admin_action` only: an offline CLI command, core stopped | — | every identity key; never `request_id` |

## Argument hashing and redaction

`args_sha256` is SHA-256 over the RFC 8785 (JSON Canonicalization Scheme)
serialisation of `security.StripInternalArgs(args)` — members sorted by UTF-16
code unit, ES6 number serialisation (`1`, `1.0` and `1e0` hash alike, `-0`
serialises as `0`), minimal escaping, no whitespace, UTF-8 — computed **before**
any masking or truncation, so it is stable. The implementation is stdlib-only.
`args_bytes` is the length of that canonical serialisation.

A line never contains: an argument value, a response fragment, a raw token,
cookie, JWT, API key, `Authorization` header, prose reason text, error message
text, or any `_auth_*` key. This is a **structural** guarantee — the line is
built only from the closed key set above, and no key is ever populated from an
argument, a response, or an error message — not a best-effort filter.

The one documented exception: on a **refused** dispatch, `server` and `tool` are
caller-supplied strings (the caller may name any `server:tool` pair), so — like
`client.name`/`client.version`, `token_name` and `profile` — they are sanitised
per field at build time against the fixed-prefix credential patterns (`AKIA…`,
`ghp_…`, `Bearer …`, …) plus a length cap, never the generic high-entropy rule
(which would also mask every legitimate `args_sha256`/`email_hash`). A
credential-shaped name is recorded masked; a configured name that is not
credential-shaped is always recorded verbatim. Every serialised line
additionally passes through the same fixed-prefix sanitizer as defence in
depth — on a well-formed line this pass is the identity; a hit there means a
builder bug, is counted (`Sink.SanitizerHits()`, mirrored to
`mcpproxy_audit_sanitizer_hits_total`, surfaced by `mcpproxy doctor`) and
logged at most once per minute, and the (masked) line is still written.

Hidden-server names are **recorded, not echoed**: a non-disclosing refusal
writes the real `server`/`tool` to the line with `disclosed: false`, but the
caller's own response is unchanged — the audit sink is for the operator, never
an oracle the caller can query.

## Versioning

`schema_version` is bumped only for a **removed or renamed key, or a narrowed
vocabulary**. A bump advances three things together: the `schema_version`
constant, the schema's `$id`, and the published filename
(`docs/schemas/audit-line-v<N>.schema.json`) — the previous version's file stays
published for old consumers.

**Adding a key or an enum value is a minor change**: it ships as an updated copy
of the *same* schema file (`$id` unchanged, `docs/schemas/audit-line-v1.schema.json`)
with a change-log entry on this page. The published schema is
consumer-tolerant (`additionalProperties: true`), so a consumer holding an older
copy keeps validating after a minor change **that adds keys**. A new enum value is
different, case by case:

- an old shipped line validates under the new schema unchanged — including an old
  line that carries a shipper-added extension key with the same name as a key
  Spec 133 introduced (`target`, `changes`, `client.surface`, …): every
  constraint on those keys lives inside the `admin_action` block;
- a shipper filtering on `schema_version == 1` receives `admin_action` lines with
  no change on its side;
- a consumer **must route or filter on `event` before validating**, and ignore
  values it does not know — a shipper that validates every v1 line with one
  cached validator rejects the first `admin_action` line even though
  `schema_version` is unchanged;
- a consumer that validates against a **cached copy** of the v1 schema must refresh
  it: `event` and `caller.kind` are closed enums, so the old copy rejects
  `admin_action` lines (and `caller.kind: none` / `cli_offline`).

The extended credential mask (the proxy's own token shapes and `github_pat_`) also
applies to `authz`, `tool_call` and `auth_event` lines. A line that matched none of the new
patterns is byte-identical; a legacy `request_id` or `transport_request_id` that
does match is now masked on the audit line while its activity row keeps the
original, so that one join is lost (legacy kinds get no `request_id_masked`
marker). From this release a REST `X-Request-Id` that contains a credential the same
request presents, or the current admin API key on a socket
connection, or matches a masked shape, is replaced at ingress (the [REST reference](/api/rest-api) has the full rule), so this concerns ids
recorded earlier and ids from other sources. On such a line a mask never starts inside a JSON escape (`\u000e…`), so
the line stays valid JSON.

### Change log

| Version | Change |
|---|---|
| 1 | Initial schema (Spec 107 PR-D) |
| 1 (additive, Spec 133) | New event kind `admin_action` with its own block (`action`, `target`, `changes`, `changes_truncated`, `changes_count`, `request_id_masked`, `trigger`, `policy`, `client.surface`, `caller.token_name_withheld`, `caller.ref`); `event` gains `admin_action`, `caller.kind` gains `none` and `cli_offline`; the agent-token `token_name` and owned-token all-or-none rules are scoped to `authz`/`tool_call`/`auth_event`; credential mask gains `mcp_agt_`/`mcp_cli_`/`mcp_oat_`/`mcp_ort_` and `github_pat_` |
| 1 (additive, Spec 145) | `caller.kind` gains `oauth` (a remote browser-login token) with `caller.grant_id`; credential mask gains `mcp_rac_`/`mcp_rat_`/`mcp_rrt_` |

## Log-shipper example

The audit sink has no built-in connector — point any file/stdout log shipper at
it, skip any malformed or non-object line on its own (`jq -R 'fromjson? // empty | objects'`), and filter
on `schema_version`, then route on `event`. A minimal, vendor-neutral tail-and-forward
example (works with Filebeat, Promtail, Vector, Fluent Bit, or a shell pipe
alike — substitute your shipper's own input stage):

```bash
# File sink: forward every well-formed audit line as it's appended
tail -F -n0 /var/log/mcpproxy/audit.jsonl \
  | jq -R -c --unbuffered 'fromjson? // empty | objects | select(.schema_version == 1)' \
  | your-log-forwarder --input -

# stdout sink (e.g. inside Docker/Kubernetes): the container runtime already
# captures stdout — point your log collector's normal container-log input at
# it, or pipe a local run the same way:
docker logs -f my-mcpproxy \
  | jq -R -c 'fromjson? // empty | objects | select(.schema_version == 1)' \
  | your-log-forwarder --input -
```

Because the schema is closed and versioned, a SIEM/log pipeline can index on
`event`, `caller.kind`, `decision`/`outcome`, `reason` and `server`/`tool`
without a proxy-side connector or a vendor-specific export format. The
[Sensitive Data Detection SIEM recipe](sensitive-data-detection.md#integration-with-siem)
exports the richer, queryable activity log for the same kind of downstream
ingestion — the audit log is the narrower, schema-pinned line for attribution.

## Related

- [Configuration File → `audit_log`](/configuration/config-file#audit_log-edition-neutral-jsonl-audit-record) — config keys, defaults and validation
- [Activity Log](activity-log.md) — the queryable REST/CLI history the audit log intentionally does not duplicate
- [Sensitive Data Detection](sensitive-data-detection.md) — the separate, asynchronous detector; its verdicts are never carried on an audit line (joined only by `request_id`)
- [OAuth Authentication](oauth-authentication.md) — the login flow `auth_event` lines record
