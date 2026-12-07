# Research: delegated review (Spec 140)

This file records what the spec is built on: what the code does today, the channels that were compared, and every assumption made without asking the maintainer.

## 1. What exists today

All paths are relative to the repository root. Line numbers are from `main` at `61470d1e9`.

### Held states and the review surfaces

- Tool approval states `pending` and `changed`, and server-level quarantine, are decided in `internal/runtime/tool_quarantine.go` (Specs 032, 117, 119, 120). Skills are held by `decideSkill` in `internal/runtime/skills_quarantine.go` (Spec 125).
- The review queue is `Runtime.GetReviewQueueWithSkills` in `internal/runtime/review.go`. One `ReviewQueueRow` per quarantined server, per trusted server with pending or changed tools, or per server with held skills. Each row has `Pending`, `Changed`, `SkillsPending`, `SkillsChanged`, `Since` (the oldest owed review, from `reviewOwedSince`) and a `Kind`. REST: `GET /api/v1/review` (`internal/httpapi/review.go`, `handleGetReviewQueue`), which narrows rows with `canSeeServer` for a scoped caller and removes held skills for every non-administrator (`skillVisibleTo`, `withoutHeldSkills`).
- The needs-attention list is `runtime.Compute` in `internal/runtime/attention.go`. Review kinds: `server_review` (rank 50), `tool_review` (60 changed, 61 pending), `skill_review` (62, 63; administrators only). Each item has a stable id and a `fix.target` such as `/review/<server>`. `docs/features/needs-attention.md` states the rule "Fixes are never a one-click approve".
- Web UI: `/review` and `/review/:server` (`frontend/src/views/Review.vue`). The default selection on a review screen is `reviewDefaultAllowed` in `internal/runtime/review.go`: a pending or changed tool starts selected only when it is read-only, its scan is clean and nothing holds it.
- CLI: `mcpproxy review list|show|approve|reject` (`cmd/mcpproxy/review_cmd.go`), `mcpproxy attention`.

### What an agent learns today

- **Instructions.** `instructionsForCaller` in `internal/server/mcp_agent_access.go` runs on every `initialize` and `server/discover` (`installCallerInstructionsHooks`). It keeps operator-authored instructions verbatim, otherwise composes the default from the built-ins the caller sees (`composeDefaultInstructions`), then appends the per-caller block from `callerAccess.accessBlock`, which starts with `YOUR ACCESS (this connection):`. The block can be empty, and it lists reachable servers only when `advertise_upstream_servers` is on. The direct surface has its own instruction base. A single-server endpoint (`/mcp/s/<server>`) answers with the upstream server's own instructions after screening (`screenUpstreamInstructions`), which can withhold them, and nothing of MCPProxy's. Nothing in the instructions mentions held tools.
- **`retrieve_tools`.** `handleRetrieveTools` in `internal/server/mcp.go`. Held tools are not in the search index. `collectQuarantinedToolMatches` finds held tools whose **name** matches the query, within the caller's server reach, and `filterLockedMatchesByPolicy` removes those a profile's tool policy excludes. With `include_disabled: true` (Spec 049) the response lists them as name-only `contracts.LockedToolEntry` rows under `disabled`, capped at `min(limit, 10)`, plus a `remediation` map (`disabledToolRemediation`). Without the flag the agent gets nothing, except a `notice` when the result list is empty and at least one match was withheld: "N relevant tool(s) exist but are locked; retry with include_disabled:true for details and remediation." The telemetry counter `preflight.discovery_omission_24h` counts responses that withheld matches while `include_disabled` was off. Two details matter for a notice: a gated exact hit of the ranked search is marked as seen before the collector runs, so the collector alone does not see every held match; and the collector's cap is applied before the tool policy filter.
- **Refusals.** A call to a held tool is refused by `toolPendingApprovalResult` / `toolChangedApprovalResult` in `internal/server/mcp_tool_policy_result.go`, and a call to a tool of a quarantined server by `handleQuarantinedToolCall` in `internal/server/mcp.go`. Today these refusals:
  - carry `current_description` and `previous_description`, which is text written by the upstream server, and for a quarantined server the tool's description and schema with an "analysis" text;
  - carry an `action` that names the approve route: "Approve via: POST /api/v1/servers/<server>/tools/approve or mcpproxy upstream inspect <server>";
  - for a quarantined server, use other field names than the tool refusals, have no `reason`, and echo the call's arguments.
- **`quarantine_security`.** `handleQuarantineSecurity` in `internal/server/mcp.go`. It refuses agent tokens ("Agent tokens cannot perform quarantine security operations"). `profileManagementToolHidden` in `internal/server/mcp_routing.go` hides it from client credentials and confined anonymous callers always, and from any caller whose profile sets `management_tools: false` or for an anonymous caller the binding guard denies (`BindingGuarded` is the anonymous deny-all state, not a credential with a guarded binding); with MCP authentication off, `mcpAuthMiddleware` gives a connection without a credential an administrator context without checking for loopback; an authenticated administrator that only selected a profile keeps it (legacy unset `management_tools` included). The `profiles` and `credentials` tools have their own, stricter administrator predicate (`docs/features/mcp-credential-lifecycle.md`). For an administrator-level MCP connection it offers `approve_tool`, `approve_all_tools`, `approve_prompt` and `approve_all_prompts`, and `inspect_tools` answers with "N tool(s) need approval. Use approve_tool or approve_all_tools operation." `docs/features/security-quarantine.md` documents this: "Treat any admin-level MCP client as able to approve tool changes." Held prompts (Spec 100) can be approved only here: there is no REST or CLI door for them. There is no server-level approve over MCP, but there are other MCP routes with the same effect:
  - `block_tool` / `block_all_tools` stamp the current definition approved and set it disabled (`blockToolsLocked` in `internal/runtime/tool_quarantine.go`); `enable_tool` then clears the disabled flag (`setToolEnabledNoEmit`), which leaves a never-reviewed definition approved and callable.
  - `upstream_servers` `add` honours an explicit `quarantined: false` whatever the trust mode (`handleAddUpstream`), and `add`/`update`/`patch` accept any `trust_mode`.
  - `patch` can change a server's address or command while the server keeps its incarnation (`computeGenerations` in `internal/runtime/configsvc/generations.go`), so approvals carry over.
  - `inspect_tools`, `inspect_quarantined` and `get_scan_report` return held definitions, diffs and finding text to an administrator-level MCP caller, and the direct surface keeps pending and changed definitions in `tools/list` and `describe_tool` for such a caller (`filterDirectToolsForAgentCallability` in `internal/server/mcp_direct_callability.go` filters only scope-restricted callers). The inspect handlers do not check the target server against the caller's reach.
- **Skills.** A held skill is invisible to every agent: `load_skill` answers `skill not found: <id>` for every unavailable reason (`docs/features/skills.md`, "What an agent can and cannot get"). Held-skill counts are administrator-only on every REST door.
- **Built-in prompts.** `setup-new-mcp-server` and `troubleshoot-mcp-server` are registered in `internal/server/mcp.go` (`setupServerPrompt`, `troubleshootServerPrompt`).

### Reach, identity and addresses

- Scoped callers: agent tokens (`AuthContext.AllowedServers`), profiles and client bindings (Spec 108), pinned profiles (Spec 118: the pin is a visibility boundary on every read door). `retrieve_tools` already computes a per-caller server predicate (`serverDiscoverable`) and a tool policy.
- Profiles (Spec 108, `config.ProfileConfig` in `internal/config/profiles.go`): `servers`, `max_tier`, `unannotated`, `tools` (allow, deny, classify), `code_execution`, `management_tools`, `switchable_to`, `tool_response_limit`. `management_tools` decides whether `upstream_servers` and `quarantine_security` are visible (`profileManagementToolHidden` in `internal/server/mcp_routing.go`), and it never widens a credential: for a client credential or agent token `upstream_servers` is limited to `list` and `tail_log`, and `quarantine_security` stays administrator-only (`docs/features/profiles.md`). No profile field lists which of MCPProxy's own tools are offered, and no profile can grant any approval. The Web UI and macOS profile editors build their save body from their own draft, so a profile field they do not know is dropped on save.
- The administrator-only `profiles` and `credentials` MCP tools can create profiles, client credentials and profile-pinned agent tokens (`docs/features/mcp-credential-lifecycle.md`).
- Work sessions (Spec 124): every recorded attempt is resolved to a work session in `internal/server/worksession_resolve.go` from the credential (with its generation), the client name and the optional `X-MCPProxy-Run` label. Concurrent conversations of one client can collapse into one work session (`TestWorkSession_ConcurrentConversationsCollapse_KnownLimitation`), so a work session is usable for throttling and not as proof of what one conversation saw.
- Web UI address: `buildWebUIURL` in `internal/httpapi/server.go`. `buildWebUIURLWithAPIKey` adds `?apikey=` only for an authenticated administrator on `GET /api/v1/info`. The Web UI keeps the key in browser storage after the first visit (`frontend/src/services/api.ts`); storage is per origin, so a visit under `localhost` does not help a link to `127.0.0.1`. Without a stored key it shows `AuthErrorModal.vue`.

### Approval records, hold evidence and audit

- `storage.ToolApprovalRecord` (`internal/storage/models.go`) has `ApprovedAt` and `ApprovedBy`. Skill approval records have the same two fields.
- Review-bound approvals exist: `Runtime.ApproveToolsReviewedAt` (`internal/runtime/tool_approval_review.go`) and `Runtime.ApproveSkillsReviewedAt` (`internal/runtime/skills_approval.go`) take an expected hash per item and a server incarnation, and refuse the whole request when the review is out of date (Spec 117). They do not give "one winner": the review fingerprint leaves out status, the disabled flag and scan evidence, an already-approved tool record can have its attribution rewritten, and an already-approved skill is a no-op. The spec therefore adds a hold revision and an approval revision.
- Hold reasons on a tool record: `scan_findings`, `scan_coverage`, `awaiting_review` (`ToolHeldReason*` in `internal/storage/models.go`). Structural hold signals (Spec 120, `internal/contracts/terminology.go`): `GATE-HINT-SAFER-FLIP`, `GATE-HINT-CHANGE`, `GATE-SCHEMA-SHAPE`, `GATE-OUTPUT-SCHEMA`; a signal may carry a reason and a schema path after the family name. A hash-equal dispatch-tier move is recorded as `GATE-HINT-CHANGE:dispatch`. The `GATE-SCHEMA-SHAPE` reasons include `new-required`, `default`, `const`, `type`, `enum-added`, `enum-dropped`, `bound`, `additional-properties`, `combinator`, `new-property`, `approved-unknown` and `unparsable` (`internal/runtime/tool_contract_delta.go`). A structural hold with a clean scan is stored with reason `scan_findings` and verdict `clean` (`withGateSignals`), so the stored reason alone does not say whether the scanner found anything. The scanner's baseline verdict can be `clean` while informational findings exist (`deriveBaselineVerdict` in `internal/security/scanner/service.go`). The structural comparison runs in the scan branch of the approval check and not in the manual one.
- The declared tier comes from the upstream server's hints (`internal/contracts/tier.go`); it is not evidence of what the tool does.
- Skill garbage collection keeps the current and the approved content only (`internal/storage/skills.go`).
- Tiers on the review screen: read, write, destructive, unannotated, unknown (`reviewTier` in `internal/runtime/review.go`).
- Activity types for approval changes: `quarantine_change`, `tool_quarantine_change`, `skill_quarantine_change` (`internal/storage/activity_models.go`). The last is administrator-only on every read door.
- Caller identities: a client credential (`AuthContext.IsClientCredential`, Spec 108), an agent token, a client browser login (Spec 132), or a local connection with no credential.
- What a trust mode holds, by population:
  - New servers: quarantined on add. A clean admission scan releases a server only when the operator explicitly set `trust_mode: scan` (`AdmitsOnCleanScan` in `internal/config/config.go`); the default tier does not. `auto` adds unquarantined. Switching a quarantined server to `auto`, or turning tool quarantine off, does not clear its quarantine flag.
  - First baseline of an admitted server: approved after a clean scan under `scan`; held under `manual`.
  - Later tool changes and additions: under `scan`, approved when the scan is clean and the structural gate raises nothing; a tool already pending can stay pending after clean evidence. Under `manual`, held.
  - Skills (`decideSkill`): under `scan` a new skill is approved on a clean, complete scan and a changed skill is always held.

### Scanner and telemetry rules

- `docs/features/tool-scanner.md`: text in a tool description that steers an agent is treated as an attack (`phrase.injection`, `refusal.directive`, and others). The scanner is applied to upstream text, not to MCPProxy's own messages.
- `docs/features/telemetry.md`: never server names, tool names or descriptions. The fields this spec adds are counts and fixed enums; the heartbeat as a whole also has other shapes. Current `SchemaVersion` is 17 (`internal/telemetry/telemetry.go`). No field today measures how long a held change waits for a decision.

## 2. Channels for telling the agent

"Surfaced" means the text reaches the model's context in common clients. Token costs are estimates for the texts in the spec.

| Channel | Reach | Token cost | Safety | Surfaced by clients | Verdict |
|---|---|---|---|---|---|
| (a) A line in `instructions` at initialize | Every session, including the direct surface where `retrieve_tools` may never be called | About 40 tokens, in context for the whole session | Fixed text. Stale: computed once per session | Yes in clients that pass server instructions to the model (Claude Code does); some clients drop them | **Used, secondary.** A count-free sentence, present only while something in the caller's reach waits |
| (b1) A notice on `retrieve_tools` when the query matched a held tool | Only when the agent looked for that capability | 60 to 100 tokens, only on those responses | Fixed text, numbers, ids and vetted server names | Always: it is a tool result | **Used, primary.** The best moment: the agent needs the thing that is waiting |
| (b2) A notice on every `retrieve_tools` response | Every search | 60 to 100 tokens times every search | Same | Always | **Rejected as "always".** Kept only as a rate-limited reminder |
| (c) The refusal for a held or quarantined tool | Only when the agent called it | Replaces text that is larger today | Today it echoes upstream descriptions and names the approve route; both are removed | Always | **Used, primary** |
| (d1) A review tool listed for every caller | Agents that choose to call it | 150 to 250 tokens in every `tools/list`, for every user | — | Always | **Rejected for everyone; used for delegates only.** A caller with no delegation never sees the tool |
| (d2) A built-in prompt | Users who invoke it | None until invoked | Fixed vocabulary, no upstream text | Clients that list MCP prompts | **Used, optional** |
| (e1) `notifications/message` or another server notification | Sessions with an open stream | None for the model | Fixed text | Rarely shown to the model or the user | **Rejected.** Does not reach anyone in most clients |
| (e2) Elicitation | Clients that declare the capability | None for the model | The answer may come from an auto-accepting client | A minority of clients; needs the server-to-client stream | **Rejected for now.** It would be the natural way for the user to answer a dangerous case inside the client, but support is uneven and an auto-accepting client would turn it into approval without a person |
| (f) Nothing in-band; improve the Web UI and tray only | Users who open the Web UI | None | No new channel | Not applicable | **Not enough alone.** The backlog exists because the user is in the agent, not in the Web UI |

## 3. Delegation levels compared

| Option | What an agent may do | What it clears on a default (`scan`) install | Risk | Verdict |
|---|---|---|---|---|
| Notices only | Tell the user what waits and pass the link | Nothing by itself; it shortens the time to a human decision | No new approval path | **What every caller gets** |
| Administrator-level `approve_tool` (today) | Approve anything | Everything | Unbounded; today also unrecorded as an agent's act | **Kept, by the maintainer's decision.** The spec adds the record, undo and advice on what needs the user |
| Reviewer profile, `read_only` | Approve new and changed tools of declared read tier whose scan is clean and complete and whose contract did not change, in the profile's servers | Everything clean on `manual` servers at read tier; clean tools left pending; clean skill changes when skills are in `kinds` | A change that scans clean and persuades the agent is admitted, at declared read tier only. This is the risk `scan` mode already accepts for clean changes | **Recommended** for an agent that should not hold the administrator key |
| Reviewer profile, `read_write` | The same, also for write-tier tools | The same at write tier | The same residual risk, at write tier | Available, opt-in |
| Reviewer profile that may approve anything in its servers | — | Most of the rest | A scoped credential would read flagged text and admit destructive tools | **Rejected for now** (open question 4) |
| Blind policy (approve the class without the agent reading anything) | — | Same as `read_only` | Same admission risk; no chance for the agent to say "this looks wrong" | **Rejected** |
| A global list of delegates beside profiles (second draft) | — | — | A second scoping mechanism next to profiles | **Rejected** after the maintainer asked for profiles |

Why the agent may read the held text at all: the text of an item in the delegable class would reach the agent anyway the moment it is approved, through `retrieve_tools`. Showing it at review time adds no exposure that approval would not add. Text outside the class (flagged, unscanned, structurally changed, on a quarantined server) is never shown to a delegate. The label `untrusted` is not a control: a clean-scanning text can still persuade the reviewer. The spec states this as the accepted residual risk and bounds it with rules MCPProxy enforces.

Making the review itself faster for the person:

| Idea | Verdict |
|---|---|
| "Approve all clean read-only" across servers in one click, by the user | **Rejected.** `docs/features/needs-attention.md` rules out approving from a summary. Delegation covers the same ground with a reviewer that at least reads each item |
| Order the queue by demand: reviews an agent asked for come first | **Used** |
| A summary the agent can relay | **Used**, as the optional built-in prompt |

## 4. Assumptions made without asking

1. "The user" is the person at the agent. In the personal edition that person is also the administrator. Delegation is personal edition only.
2. A work session (Spec 124) is the right unit for "once per session", because some transports give no stable MCP session id.
3. Notice state and demand counters may live in memory and reset when the core restarts. Delegated decisions and their undo data are stored.
4. A reviewer must be an identified caller (a client credential, an agent token, or a client browser login) whose own profile gives the right. A local connection with no credential cannot be told apart from any other local process, and a profile reached with `set_profile` was chosen by the agent, so neither is a reviewer. Profiles and credentials can be created by an administrator-level MCP connection; that connection can approve anything anyway, so this adds no power.
5. Every structural change is a dangerous case, as the peer brief said. An earlier draft delegated schema changes; review showed that the schema-shape family includes changed defaults and constants, new required arguments, unknown and unparsable schemas, and that dropping an output schema turns off output validation. The cost is that a delegate clears little on an install that runs every server on the default `scan` mode. This is open question 2.
6. A server name is safe to show when it matches a strict character rule and the caller could already see it.
7. The agent is given a link without a credential. A browser that has opened the Web UI before has the key stored; otherwise the user goes through the existing key prompt. Whether the prompt returns to the linked page afterwards is not verified and is a requirement in the spec.
8. An agent that can read the user's files and run shell commands can read the API key from the config file, call the REST API and edit the configuration that `restart` reloads. That is the local trust boundary and is out of scope.
9. A user's "yes, approve it" typed in the chat cannot be verified by MCPProxy, so it does not let an agent approve a dangerous case.
10. The directory number is 140. Branches `136-tool-labels`, `137-tool-listing-fields` and `139-upstream-resources` exist on the remote; a local branch `138-tasks-extension` and pull request refs 137 to 139 exist, so 138 is allocated too.
11. The speckit branch script was not run: this work was done in an assigned worktree branch, and the script has been seen to truncate `CLAUDE.md`. The spec follows the structure of `specs/134-webui-simplify/spec.md`.
12. The first draft of this spec was a nudge-only design under the constraint "an agent must never approve". The maintainer withdrew that constraint on 2026-11-28 and asked for delegated approval that the user is aware of and controls, with dangerous cases put to the user.
13. Held prompts can be approved only over MCP today. The spec leaves that route as it is, records such approvals, and does not offer undo for them.
14. Server names are operator-chosen configuration; tool, skill and prompt names are upstream text.
15. The maintainer decided on 2026-11-28, after the second draft: keep `approve_tool` for administrator-level connections, and make MCPProxy's own tools manageable through profiles, so that a user can create a profile and key for an agent that only approves. The spec therefore drops the second draft's refusal of the MCP approve operations and its global delegate list, adds `builtin_tools` and `agent_review` to profiles, and records administrator-level approvals over MCP instead of refusing them.
16. `builtin_tools` only narrows. Letting it grant management tools to a scoped credential would change Spec 108's rule that a profile never widens a credential; that is open question 5.
17. For an administrator-level connection "dangerous cases go to the user" cannot be enforced without taking `approve_tool` away, so it is advice in `inspect_tools` and the notices, plus a marked decision record.
18. Findings of review round 3 taken into the spec: the trust-mode scan does not cover hint titles or both versions, so delegation uses its own manifest scan; `handleGetToolDiff` and `handleExportToolDescriptions` (`internal/httpapi/server.go`) serve held definitions to scoped callers and are closed for them; `collectQuarantinedToolMatches` caps at 50 before the tool policy is applied; `absentApprovedRemovable` removes the approval record of an absent approved tool, so undo must work without it; `bindingBypassable` does not compare built-in tools.

## 5. Follow-ups found, not part of this spec

These are properties of an administrator-level MCP connection today. The spec leaves them, and lists them so that they are not lost.

- `block_tool` followed by `enable_tool` leaves a never-reviewed definition approved; `upstream_servers` `add` accepts `quarantined: false`; `patch` of the address or command keeps approvals. With `approve_tool` kept, these give no power the connection lacks, but they produce no decision record.
- Held prompts have no REST, CLI or Web UI review door.
- The direct surface rebuilds its tool set from global fingerprints and notifies every initialized client on that surface (`refreshDirectModeToolsLocked` in `internal/server/mcp_routing.go`), so a change to a tool a caller cannot see can still reach it as `tools/list_changed`.
- The structural comparison lets a new optional property and a removed property pass without a signal (`walkKeyedSchemas`); the spec adds its own equality check for delegation.
- The scanner compares a tool with the tools of other servers (`collectPeerToolMetadata`), so a finding on one tool can depend on a server another caller cannot see.
- The inspect operations do not check the target server against a profile-confined administrator's reach.

- `upstream_servers` `add` with a local command starts the process for inspection before any review. Quarantine is not a process-launch boundary where Docker isolation is off.
- `upstream_servers` `list` and `tail_log` can relay a held server's error text or child output after credential scrubbing.
- Existing `tool_quarantine_change` activity rows store old and new descriptions and schemas (`emitToolQuarantineEventWith`), and are not administrator-only. The spec strips those fields for callers that are not administrators (FR-078 c); administrators keep them.
- `restart` reloads the server's entry from disk and enables a disabled server.
- Aggregated `prompts/get` checks server reach and does not re-check the prompt's approval behind a stale registration. The spec adds the check for reviewers (FR-074 f); other callers are a follow-up.
- Round 4 code findings the spec now covers: REST replay (`handleReplayToolCall`) dispatches outside `callToolDirect`; a profile address (`/mcp/p/<slug>`) selects a profile ahead of `set_profile` in `resolveProfileV3`; `ActiveGuardedBinding` leaves out agent tokens without `GuardBound`; `upstreamInstructions` forwards a server's instructions on single-server endpoints while it has held items; REST `handleGetServerLogs` serves logs to in-scope callers; `refreshDirectModeToolsLocked` notifies every initialised client.
