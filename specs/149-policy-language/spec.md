# Feature Specification: Policy document (`mcpproxy.policy/v1`)

**Feature Branch**: `149-policy-language`
**Created**: 2026-12-14
**Status**: Implemented (2026-12-17). Open: SC-007 (needs a person who was not involved; T155) and the post-release blog post (T156). The success-criteria sweep is in the tracking issue (#2264). It replaces the profile storage of Spec 108 (profiles v3) and supersedes draft Spec 127 (argument rules in profiles), which has no code.
**Input**: Research report `docs/research/2026-12-14-policy-language/` (gateway survey, language comparison, standards review) and four maintainer decisions of 2026-12-14, listed below.

**Related**: Spec 057/105 (profiles, token ∩ profile scope), Spec 108 (profiles v3: tiers, rules, bindings, refusals, enforcement matrix), Spec 127 (argument rules, superseded here), Spec 018 (intent variants), Spec 032 (tool quarantine), Spec 085 (`describe_tool`, argument validation), Spec 145 (`allow_remote`).

---

## Why

Access rules in mcpproxy are spread over five places: `profiles` in `mcp_config.json`, pins and bindings on credential records in the database, tool approvals, per-server settings and global flags. Three things follow.

1. **No rule can look at an argument.** A profile admits or refuses a whole tool. `git_push` with `force: true`, `write_file` under `~/.ssh` and a refund above a limit cannot be refused without refusing the tool. Spec 127 designed a narrow fix and was never built.
2. **There is no one thing to submit.** An agent or a script that wants to tighten access must call several endpoints in the right order. There is no whole-policy validate, diff, history or rollback.
3. **The format has no version.** `mcp_config.json` has no schema version, so a new rule kind cannot be added without the risk that an older binary reads the file and silently enforces less.

This spec introduces one versioned policy document, kept in its own file, that holds profiles, rules and bindings. Rules are data with stable ids, so the Web UI, the CLI and agents read and write the same thing. A rule may carry typed argument matchers and, when those are not enough, one CEL condition.

## Maintainer decisions (2026-12-14, not reopened by this spec)

| # | Decision |
|---|---|
| D1 | The language is a structured document with optional CEL conditions. Cedar and Rego are not the core. A Cedar export is out of scope for v1. |
| D2 | The policy lives in a separate file next to `mcp_config.json`. That file is the source of truth. |
| D3 | Argument rules in v1 only check. No rule pins, injects, rewrites or removes an argument. |
| D4 | The `ask` effect uses MCP elicitation only, and ships only after a compatibility test in the main MCP clients. Tray and Web UI approval are a later fallback. |

## Scope Boundary

In scope:

- The document format `mcpproxy.policy/v1`: profiles, rules, bindings, a `requires` feature list.
- Five rule effects: `allow`, `deny`, `require`, `ask`, `limit`.
- Typed argument matchers and CEL `when` conditions, check only.
- One evaluation function used by every door that lists or dispatches a tool.
- Read, validate, diff, replace, per-rule patch, history, rollback and explain over REST, CLI and one MCP tool.
- Proposals: a change that widens access, submitted by a non-administrator, waits for an administrator.
- The Web UI profile editor reading and writing the document.
- Automatic migration of existing `profiles`, pins and bindings on first start, and fail-closed downgrade.

Out of scope:

- Changing an argument (D3), and changing a tool's tier by argument.
- Tray and Web UI approval for `ask` (D4), and remembering an approval ("always allow").
- Enforcing `user` and `group` subjects. The format reserves them; only the server edition will bind them, in a later spec.
- Cedar or Rego import and export.
- Moving token permissions (server scope, tier permissions on an agent token), tool quarantine, server `enabled` state or global gates into the document. They stay where they are and keep narrowing every decision.
- Rules on call sequences, on tool results, or on `code_execution` source text. Only the concrete calls a script dispatches are checked.
- Time-of-day conditions. The CEL environment has no clock in v1.

## Definitions

- **Policy document**: one YAML file (JSON is accepted, as a YAML subset) with `version`, optional `requires`, `profiles` and `bindings`.
- **Revision**: an accepted state of the document. It has a **revision id** (a sequence number that only grows, never reused) and a **content hash** of the canonical form. Every accepted write, hand edit and rollback makes a new revision id, also when the content equals an earlier revision. Base checks compare the revision id.
- **Rule**: an entry in a profile's `rules` list with `id` (unique in the profile, a slug), `effect`, a tool selector (`tools`: `server:tool` globs, or `match`: `{tier}`, which compares the tool's profile tier as Spec 108 defines it), optional `args`, optional `when`, optional `description`, and `limit` for the `limit` effect.
- **Conditions** of a rule: its `args` matchers and its `when` expression together. A rule with no conditions is **unconditional**.
- **Subject**: who a binding names: `{token: <name>}`, `{client: <id>}`, `{anonymous: true}`, and the reserved `{user: …}` and `{group: …}`.
- **Caller identity**: the authenticated credential of a request (token name, client id, `anonymous`, or administrator), whether or not a binding names it. CEL's `subject` and rate-limit budgets use the caller identity, so two unbound tokens that select the same profile by URL stay distinct. All anonymous callers share one identity.
- **Binding**: `(subject, profile, mode)` with mode `locked` or `switchable`, as in Spec 108.
- **Administrator**: a caller holding the admin API key, the local socket, or a server-edition admin session. Everyone else is a **scoped caller**.
- **Narrowing change**: a change the classifier of FR-031 can prove never admits a call the previous revision refused. Every other change is **widening**.
- **Feature**: a named capability of the format listed in `requires` (`args`, `cel`, `ask`, `limit`, `users`). A document must list every feature it uses.

### The document

```yaml
version: mcpproxy.policy/v1
requires: [args, cel, ask, limit]

profiles:
  work-readonly:
    title: "Work · Read-only"
    servers: [github, notion]
    max_tier: read
    unannotated: deny
    classify: {"github:search_code": read}
    capabilities: {code_execution: false, management_tools: false}
    switchable_to: [work-full]
    rules:
      - {id: no-secret-tools, effect: deny, tools: ["github:*secret*"]}
      - id: issues-in-one-repo
        effect: allow
        tools: ["github:create_issue"]
        args:
          repo:   {equals: "acme/web"}
          labels: {subset_of: [bug, docs]}
          body:   {max_length: 8000}

  ops:
    servers: [fs, github, stripe]
    max_tier: destructive
    rules:
      - id: fs-stays-in-workspace
        effect: require
        tools: ["fs:*"]
        args: {path: {path_prefix: ["/Users/me/work/"]}}
      - id: no-force-push
        effect: deny
        tools: ["github:push"]
        args: {force: {equals: true}}
      - id: large-refunds-need-a-human
        effect: ask
        tools: ["stripe:create_refund"]
        when: 'args.amount > 500 || !(args.currency in ["usd", "eur"])'
      - id: destructive-rate
        effect: limit
        match: {tier: destructive}
        limit: {per_minute: 5}

bindings:
  - {subject: {token: ci-bot}, profile: work-readonly, mode: locked}
  - {subject: {client: cursor}, profile: ops, mode: switchable}
  - {subject: {anonymous: true}, profile: work-readonly}
```

### Argument matchers (check only)

A matcher is bound to an argument path and holds exactly one kind:

| Kind | Holds when the value … |
|---|---|
| `equals`, `not_equals` | equals / does not equal one scalar |
| `one_of`, `not_one_of` | is / is not in a list of scalars (at most 64) |
| `subset_of` | is an array whose every element is in the list |
| `prefix`, `suffix`, `glob` | is a string with that prefix, suffix or `*` glob |
| `matches`, `not_matches` | is a string that an RE2 pattern matches **in full** (the pattern is anchored at both ends) |
| `path_prefix` | is a POSIX absolute path that, after lexical cleaning, lies under one listed prefix on whole segments |
| `min`, `max` | is a number inside the bound |
| `max_length`, `min_length` | is a string or array of that length |
| `present`, `forbid` | is present / is absent |

Each matcher gives one of three results for a call: **holds**, **fails** or **unevaluable**. These rules are the same for every effect:

- **Path**: a top-level argument name or a dotted path into nested objects, at most 8 segments. A path that meets an array or a scalar before its last segment is unevaluable. Conditions over array elements are written in CEL.
- **Absent argument** (a missing key, or `null` on the way): `forbid` holds, `present` fails, and every other kind fails, unless the matcher sets `optional: true`, in which case it holds. So `require path: {path_prefix: […]}` refuses a call that omits `path`, and `deny force: {equals: true}` does not match a call that omits `force`.
- **Whole-value kinds**: `subset_of`, `max_length` and `min_length` take the value as a whole (an array, or a string for the length kinds).
- **Scalar kinds** (all others except `present` and `forbid`): the value must be a scalar of the expected type. An array, an object or a wrong type is unevaluable.
- A rule's conditions **hold** when every matcher holds and `when` is true. They are **unevaluable** when any part is unevaluable. Otherwise they **fail**.

The POSIX path dialect, lexical path cleaning and the per-call evaluation budget are taken unchanged from Spec 127 §Definitions. Spec 127's `when_absent` and its branch table for paths through arrays are **not** adopted; the rules above replace them. The plan writes one shared case table (`argument_matcher_cases.json`) that every door is tested against.

### CEL conditions

`when` is one CEL expression that returns a boolean. It sees:

- `args`: the call's arguments as sent by the caller.
- `tool`: `server`, `name`, `tier`, and the reviewed annotation hints.
- `subject`: `kind` and `name` of the caller identity (see Definitions). It is set for every caller, bound or not.
- `profile`: the slug of the effective profile.

It has no clock, no network, no file access and no custom functions in v1. Every expression is type-checked and cost-estimated when the document is validated, and runs under a fixed cost limit.

## How a call is decided

One function decides every listing and every call. For a call it runs these steps and stops at the first refusal:

1. **Profile**: resolve the effective profile as in Spec 108 FR-020 (pin, binding, URL, session, anonymous). Bindings now come from the document.
2. **Server**: the tool's server is not in the profile → refuse (`server_not_in_profile`).
3. **Deny**: any matching `deny` rule whose conditions hold → refuse (`denied_by_rule`).
4. **Require**: any matching `require` rule whose conditions do not hold → refuse (`requirement_failed`).
5. **Admission**: the call is admitted when a matching `allow` rule's conditions hold, or when the tool's profile tier is within `max_tier` under the Spec 108 unannotated handling. Otherwise refuse with the Spec 108 reason, or `allow_conditions_failed` when an `allow` rule matched the tool and its conditions did not hold.
6. **Limit**: for every matching `limit` rule, take one unit from the caller's budget in a single atomic step. A spent budget → refuse (`rate_limited`). A unit taken for a call that is then not dispatched is given back, and so is the unit of a call that goes on to wait for approval in step 7.
7. **Ask**: any matching `ask` rule whose conditions hold → request approval (FR-050). No approval → refuse (`approval_denied` or `approval_unavailable`). After an acceptance, the credential check and steps 1 to 6 run again against the revision then in force, step 6 charging the budget at that moment, and a refusal wins.

Properties the function must keep:

- **Order-independent.** The result does not depend on the order of rules in the file. When several rules refuse, the reported rule is the first by (step, rule id).
- **Unevaluable means refuse.** When a condition cannot be evaluated (a type mismatch, a missing field read by CEL, the cost limit, the evaluation budget), a `deny`, `require`, `limit` or `ask` rule refuses the call (`rule_unevaluable`), and an `allow` rule does not admit it.
- **Never wider than before.** The document is one more narrowing step. It cannot admit what any existing gate refuses: token permissions, tool quarantine and approval, a disabled or quarantined server, per-server `enabled_tools` / `disabled_tools`, and global gates. An `allow` rule lifts only the profile's tier cap and unannotated handling, as in Spec 108.
- **Ask is last.** A person is asked only about a call that every other step would dispatch.

For a listing (`retrieve_tools`, `tools/list`, `describe_tool`, REST discovery), steps 2 to 5 are evaluated without arguments: a conditional `deny` or `require` rule is ignored and a conditional `allow` rule counts as admitting. A tool is hidden only when it is refused whatever the arguments, for example by an unconditional `deny`, as today. A listed tool is therefore not a promise that some call passes: two `require` rules that contradict each other leave a listed tool that every call fails. Validation warns about the cases it can detect.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Existing profiles keep working after the upgrade (Priority: P1)

A user with Spec 108 profiles, pinned tokens and bound clients installs the new version. On first start mcpproxy writes `policy.yaml` from what it had, backs up the config, and every client sees and can call exactly the tools it could before.

**Why this priority**: nothing else may ship if an upgrade changes what any agent can do.

**Independent Test**: for every fixture of the Spec 108 enforcement matrix (`specs/108-profiles-v3/contracts/enforcement-matrix.md`) and every legacy-profile fixture of Specs 057/105, convert the configuration, then compare the decision and refusal reason of the old predicate and the new function for every (subject, tool, door) cell.

**Acceptance Scenarios**:

1. **Given** a config with legacy and v3 profiles, token pins, client bindings and `anonymous_profile`, **When** the new version starts for the first time, **Then** `policy.yaml` exists, a timestamped backup of `mcp_config.json` exists, and `mcpproxy policy show` lists every profile and binding.
2. **Given** the converted document, **When** the equivalence test runs, **Then** every cell has the same decision and the same block reason as before.
3. **Given** the migration already ran, **When** the core restarts, **Then** nothing is converted again and no new backup is written.
4. **Given** a config with no profiles, **When** the new version starts, **Then** no file is written and behaviour is unchanged.
5. **Given** the upgraded install, **When** the user starts the previous version, **Then** every subject is held to the same or a narrower scope than under the new version (FR-064).

---

### User Story 2 - Keep a tool, refuse the dangerous call (Priority: P1)

An operator keeps `github:push` and adds one rule that refuses `force: true`, and one rule that keeps filesystem writes under the project directory.

**Why this priority**: it is the capability no surface has today, and the reason for the language.

**Independent Test**: a fixture server that counts calls and records the arguments it received. Run the argument case table through every dispatching door.

**Acceptance Scenarios**:

1. **Given** `no-force-push`, **When** an agent calls `github:push` with `force: false` or without `force`, **Then** the call is dispatched.
2. **Given** `no-force-push`, **When** it calls with `force: true` through `call_tool_write`, the direct surface, the single-server surface, a nested call from `code_execution` or REST replay, **Then** every door refuses with the same reason and rule id, and the upstream is never called.
3. **Given** `fs-stays-in-workspace`, **When** the path is `/Users/me/work/a.txt`, **Then** the call is dispatched; **When** it is `/Users/me/.ssh/x`, `/Users/me/work/../.ssh/x`, `~/work/x` or `/Users/me/work-evil/x`, **Then** it is refused.
4. **Given** a `when` condition that reads `args.amount` and a call where `amount` is a string, **Then** the call is refused with `rule_unevaluable` and the rule id.
5. **Given** any refusal by a rule, **Then** the refusal names the rule id and the revision id, and one `policy_decision` activity row records the same rule id, effect, reason and revision id.
6. **Given** a rule applies to a tool the caller can see, **When** the caller calls `describe_tool`, **Then** the response lists that rule's id, effect and conditions.

---

### User Story 3 - Submit and update the policy (Priority: P1)

An operator, a script or an agent reads the policy, validates a change, looks at the diff, applies it, and can undo it.

**Why this priority**: the maintainer's requirement is one thing to submit and update, on every door.

**Independent Test**: drive the same change (add a rule, edit it, remove it, roll back) through REST, CLI and the MCP tool against a scratch core, and compare the resulting revisions.

**Acceptance Scenarios**:

1. **Given** revision R, **When** a caller sends a whole document with the precondition "base is R", **Then** it is validated, applied, hot-reloaded and a new revision is returned.
2. **Given** revision R has been replaced by R2, **When** a caller writes with base R, **Then** the write is refused as a conflict and names R2.
3. **Given** a document with an unknown field, an unknown effect, a duplicate rule id, an invalid CEL expression or a feature missing from `requires`, **When** it is validated or written on any door, **Then** it is rejected whole with the same error list, each error carrying a path into the document.
4. **Given** a per-rule patch (add, replace or remove one rule by profile and id), **Then** it has the same checks and the same result as the equivalent whole-document write.
5. **Given** three accepted revisions, **When** the operator rolls back to the first, **Then** a fourth revision with the first's content is in force and the history shows all four.
6. **Given** a sample call (subject, tool, arguments), **When** the operator runs explain, **Then** the answer names the decision, the step and the deciding rule id, for the live policy or for a candidate document that is not applied.

---

### User Story 4 - An agent tightens the policy; widening waits for a person (Priority: P2)

An agent working under a scoped credential notices a risky tool and adds a `deny` rule. It applies at once. Later it asks for access to another server. That change is stored as a proposal, and an administrator approves or rejects it.

**Why this priority**: agents writing policy is a stated goal; it is safe only if they cannot widen their own access.

**Independent Test**: with a scoped credential that has the policy capability, submit one narrowing and one widening change through the MCP tool and through REST; check the revision list and the proposal list.

**Acceptance Scenarios**:

1. **Given** a scoped caller whose profile grants the policy capability, **When** it submits a narrowing change, **Then** a new revision is in force and the activity log names the caller.
2. **Given** the same caller, **When** it submits a widening change, **Then** no revision is made, a proposal is stored with the diff and a reason, and the response says so.
3. **Given** a pending proposal, **When** an administrator approves it and its base revision id is still the one in force, **Then** it is applied as a new revision. **When** any revision was made since, even one with the same content, **Then** approval is refused until the proposal is rebased.
4. **Given** a scoped caller without the policy capability, **When** it calls any write operation, **Then** it is refused; **When** it reads the policy, **Then** it sees only its own effective profile.
5. **Given** any change submitted through the `policy` tool or the `profiles` tool, whatever the credential, **Then** the narrowing/widening rule applies to it (FR-032).
6. **Given** a scoped proposer that tries to change a binding, a `classify` entry, a server list or another profile, **Then** each is refused (it may submit only rule operations on its own profile). **Given** a rule operation of its own that lifts the binding guard for anonymous callers, **Then** it is stored as a proposal. **Given** an administrator credential submitting any of these through an MCP tool, **Then** each is stored as a proposal. None takes effect without an administrator's approval.

---

### User Story 5 - Edit the policy in the Web UI (Priority: P2)

The Profiles page stays the editor. A profile's rules are a list with a form per rule: effect, tools, argument matchers, an optional condition. A source view shows the document. Saving shows a diff first.

**Why this priority**: the maintainer wants the Web UI to remain the editor; without it, argument rules are CLI-only.

**Independent Test**: Playwright sweep per `docs/development/web-ui-verification.md`: create a profile with one rule of each effect, edit an argument matcher, save, reload, compare with `mcpproxy policy show`.

**Acceptance Scenarios**:

1. **Given** the document, **When** the user opens a profile, **Then** every rule is shown with its id, effect, tools and conditions, and can be added, edited and removed.
2. **Given** an edit, **When** the user clicks Save, **Then** a diff and the backup notice are shown before the change is sent, and the write carries the base revision.
3. **Given** another writer changed the policy meanwhile, **Then** the save reports the conflict and offers to reload.
4. **Given** a rule that uses a feature this build's form does not know, **Then** it is shown read-only as source, and a save leaves it unchanged in meaning (the canonical form may reorder keys).
5. **Given** pending proposals, **Then** the page shows them with their diffs and Approve / Reject.
6. **Given** live validation errors, **Then** they appear next to the field, with the same text as the CLI.
7. **Given** every function of the Profiles page and profile editor before this change, **Then** each is still reachable (function inventory in the plan).

---

### User Story 6 - Hand-edit the file safely (Priority: P2)

An operator edits `policy.yaml` in an editor or keeps it in git. A valid edit takes effect without a restart. An invalid edit changes nothing and is reported.

**Independent Test**: write valid and invalid edits to the file of a running scratch core and read the revision and health.

**Acceptance Scenarios**:

1. **Given** a valid hand edit, **Then** it is in force within a few seconds, a new revision is recorded with source `file`, and live sessions are told their tool list changed.
2. **Given** an invalid hand edit, **Then** the previous revision stays in force, health is degraded with the error and its path, and `mcpproxy doctor` reports it.
3. **Given** the core starts with an invalid file and a stored last revision, **Then** the stored revision is in force and health is degraded. **Given** no stored revision, **Then** every scoped caller is refused and only an administrator can connect.
4. **Given** a document whose `version` is newer than the build knows, or whose `requires` names an unknown feature, **Then** it is treated as invalid by the same rules.

---

### User Story 7 - From a refusal to a rule change (Priority: P2)

An agent's call is refused. The refusal names the rule and the policy revision. The operator opens the blocked row in the Web UI, sees the rule's source, and fixes it in a few clicks. An agent does the same with two calls, and its change waits for approval when it widens access. Every change is in the activity log.

**Why this priority**: a refusal nobody can trace to a rule, or fix quickly, is what makes people switch a policy off.

**Independent Test**: on a scratch core, trigger one refusal per reason, then for each: read the refusal, open the activity row and follow the rule link. For the cases with a fix (one deciding rule, and two rules refusing the same call), apply a suggestion through the Web UI, the CLI and the MCP tool and repeat the call. Read the activity log.

**Acceptance Scenarios**:

1. **Given** a call refused by `issues-in-one-repo`, **Then** the refusal and the activity row both carry the rule id, the revision id and a decision id.
2. **Given** that row in the Web UI, **When** the user clicks the rule link, **Then** the profile editor opens at that rule with its source lines highlighted.
3. **Given** the rule was edited after the refusal, **Then** the row shows the rule as it was in the refusal's revision and says the current policy differs.
4. **Given** the decision id, **When** an administrator runs `mcpproxy policy suggest --from <id>`, **Then** the candidates include "add `acme/api` to the allowed repos" as a ready patch labelled widening, and applying it makes the same call pass.
5. **Given** a scoped agent with the policy capability and its own refusal, **When** it calls `suggest` and then `submit` with a widening candidate, **Then** a proposal is stored; **When** it asks about another caller's refusal, **Then** it gets the uniform not-found response.
6. **Given** a refused call whose argument holds a value the activity log masks, **Then** no candidate contains that value.
7. **Given** two `require` rules refuse the same call, **Then** every returned candidate changes both, and the call passes after applying one.
8. **Given** any applied write, loaded hand edit, rollback, proposal event or rejected write, **Then** the Activity page and `mcpproxy activity list --type policy_change` show one row for it with actor, door, outcome, revisions and a summary.

---

### User Story 8 - Rate-limit a class of calls (Priority: P3)

An operator caps destructive calls at five a minute for a profile.

**Acceptance Scenarios**:

1. **Given** `destructive-rate`, **When** a subject makes a sixth destructive call inside a minute, **Then** it is refused with `rate_limited`, the rule id and the seconds to wait.
2. **Given** two tokens on the same profile, one bound and one that selected the profile by URL, **Then** each has its own budget.
4. **Given** one unit left and two concurrent calls, **Then** exactly one is dispatched.
3. **Given** a core restart, **Then** budgets start full.

---

### User Story 9 - Ask a person before a risky call (Priority: P3, gated by D4)

A refund above 500 pauses. The MCP client shows the person the tool, the arguments and the rule, and the call goes ahead only if they accept.

**Why this priority**: valuable, but it depends on how clients implement elicitation, which is not yet known.

**Independent Test**: the compatibility test of FR-051, then an end-to-end test with a fixture client that supports elicitation and one that does not.

**Acceptance Scenarios**:

1. **Given** a session authenticated with the client credential of a client on the supported list, **When** a call matches an `ask` rule, **Then** the person is shown the tool, the argument values and the rule id; **When** they accept, **Then** that one call is dispatched.
2. **Given** they decline, cancel or do not answer in 120 seconds, **Then** the call is refused with `approval_denied`.
3. **Given** a session that does not declare elicitation, or is not authenticated with a supported client's credential (for example a regular agent token that reports a supported client's name), or a door with no session (REST replay), **Then** the call is refused with `approval_unavailable` and the rule id, and nothing is sent to the client.
6. **Given** an open prompt, **When** the token is revoked or a `deny` rule for the call is added before the person accepts, **Then** the accepted call is refused.
4. **Given** a nested call from `code_execution` matches an `ask` rule, **Then** the request goes to the session that started the script, and the script waits. On a 2026-07-28 session, where the prompt is returned as an `input_required` result and the call is retried, the script cannot be paused and resumed, so the nested call is refused with `approval_unavailable` (call the tool directly).
5. **Given** a document that uses `ask` on a build where the gate of FR-051 is not open, **Then** validation rejects it.

### Edge Cases

- **A rule names a tool or server that does not exist**: a validation warning, never an error; the rule matches nothing.
- **An `allow` rule with conditions on a tool the tier cap already admits**: it restricts nothing. Validation warns and suggests `require`.
- **A `deny` rule and an `allow` rule match the same call**: deny wins (step 3 before step 5).
- **A binding names a subject that does not exist**: a warning. **A binding names a missing profile**: the subject resolves to deny-all, as in Spec 108.
- **Two bindings for one subject**: a validation error.
- **The last administrator-reachable path**: the policy cannot lock out an administrator, because administrators are not subjects.
- **A hand edit and an API write at the same moment**: before any API write, and under the same lock as the write, the core reads the file again and compares it with the revision in force. A valid unloaded edit is loaded first as its own revision, so the API write then fails its base check. An invalid unloaded edit makes the API write fail with that file's error. The core cannot lock an external editor, so a save can still land between that read and the rename. Such an edit MUST NOT be lost silently: the core keeps the content it replaced, and when that content is not the revision it expected, it saves it beside the policy as a conflict file and reports it in health and `doctor`. The file is written atomically (temporary file, then rename).
- **Comments in the file**: an API write rewrites the file in canonical form and does not keep comments. Rule and profile `description` fields are the durable place for notes. The docs say so, and the CLI warns before the first API write that would drop comments.
- **Secrets in arguments**: refusals, explain output and elicitation records never carry argument values; the elicitation prompt shows them to the person only. A `policy_decision` row stores the refused call's arguments exactly as an ordinary tool-call row would (same cap, same sensitive-data detection and redaction), because a fix cannot be suggested without them.
- **A refusal by a rule that has since changed or been removed**: the row keeps the rule id and revision id, so the Web UI shows the rule as it was in that revision and says that the current policy differs. When the revision is older than the 50 kept, the row still shows the rule id and reason and says the rule text is no longer stored.
- **A change that is refused** (invalid, conflict, gate closed): logged as a policy change with outcome `rejected` and the error, and no revision.
- **Very large documents**: at most 1 MiB, 200 profiles, 2,000 rules, 64 values per list, 2,048 characters per CEL expression. Beyond that the document is invalid.
- **A cache entry produced under another revision or another profile**: refused by the Spec 105 cache rule. The stamp keeps everything Spec 108 FR-027 puts in it (effective profile, pin, fingerprint) and the fingerprint now also covers the revision id.
- **A session on a profile that a new revision removes or narrows**: the next request is decided under the new revision; the session is told its tool list changed.
- **A proposal whose proposer's credential is revoked**: the proposal stays, marked as such; approval is still an administrator's choice.
- **A token minted with a profile, or a client connected with a profile**: the mint and the binding are one operation; if the policy write fails, no credential is created.

## Requirements *(mandatory)*

### Functional Requirements

**Document and validation**

- **FR-001**: The policy MUST be one document with `version: mcpproxy.policy/v1`, optional `requires`, `profiles` (keyed by slug) and `bindings`. A profile MUST carry every Spec 108 FR-001 field with unchanged meaning and defaults (`servers`, `title`, `description`, `max_tier`, `unannotated`, `classify`, `capabilities.code_execution`, `capabilities.management_tools`, `switchable_to`), the delivery settings `tool_response_limit` and `allow_remote`, and `rules`.
- **FR-002**: A rule MUST have an `id` unique in its profile, one `effect` of `allow`, `deny`, `require`, `ask`, `limit`, and a tool selector. `require`, and `ask` and `allow` when conditional, MUST accept `args` and `when`; `limit` MUST carry a `limit` block; `require` MUST have at least one condition. Every `allow` rule and every unconditional `deny` rule MUST select by `tools` globs; a tier selector (`match`) is accepted only on `require`, `ask`, `limit` and conditional `deny` (a tier-wide grant or refusal is what `max_tier` expresses), so no rule that can show or hide a tool is selected by tier.
- **FR-003**: Validation MUST be one function used by file load, REST, CLI, the MCP tool and the Web UI, returning the same errors (with a document path) and warnings. Unknown fields, unknown effects, unknown matcher kinds and unknown subject kinds are errors, never ignored.
- **FR-004**: A document MUST list in `requires` every feature it uses. A build MUST reject a document whose `version` or any `requires` entry it does not implement. No build may accept a rule it cannot enforce on every dispatching door.
- **FR-005**: A JSON Schema for the document MUST be published with the docs and served by the core, so editors and agents can validate before submitting.
- **FR-006**: The limits in Edge Cases MUST be enforced by validation.

**Evaluation**

- **FR-010**: One function MUST compute the decision of §"How a call is decided" for (subject, tool, arguments, door), and the listing decision without arguments. No door may reimplement any step.
- **FR-011**: The function MUST run on every door of the Spec 108 enforcement matrix: `retrieve_tools`, `describe_tool`, `call_tool_read|write|destructive`, the direct surface, the single-server surface, nested calls from `code_execution`, REST discovery and REST replay.
- **FR-012**: The decision MUST NOT depend on rule order, and the reported rule MUST be chosen as §"How a call is decided" states.
- **FR-013**: A condition that cannot be evaluated MUST refuse the call for `deny`, `require`, `limit` and `ask` rules and MUST NOT admit it for `allow` rules.
- **FR-014**: Argument matchers MUST follow the table and the holds / fails / unevaluable rules in Definitions, and the Spec 127 path-dialect, path-cleaning and budget rules. Rules are evaluated on the arguments as the caller sent them, before any forwarding, and the dispatched arguments MUST be exactly those that were checked.
- **FR-015**: CEL expressions MUST be type-checked at validation, run under a fixed cost limit, and see only the variables in Definitions.
- **FR-016**: Decisions MUST add at most 1 ms at the median and 5 ms at the 99th percentile to a call, for a document of 200 rules on the reference laptop, measured by a benchmark in the repo.
- **FR-017**: The document MUST never widen a decision beyond any existing gate: token permissions, tool quarantine and approval, server state, per-server `enabled_tools` / `disabled_tools`, and global gates. A test MUST pair an `allow` rule with each of these gates and expect a refusal.
- **FR-018** (binding guard): the Spec 108 FR-008a guard MUST stay in force and its "wider" comparison MUST cover rules. The Spec 108 comparison is unchanged for everything it covers today (servers, tier cap, unannotated handling, the tools admitted after unconditional `allow` and `deny` rules, `switchable_to`, capabilities), so a migrated configuration has the same guard state as before. In addition, A is not wider than B only when all three hold for every tool on A's servers, whether or not the Spec 108 comparison admits it: (i) every conditional `deny`, every `require`, every `ask` and every `limit` rule of B that can match the tool is present in A with the same conditions and limit; (ii) every conditional `allow` rule of A that can match the tool is present in B with the same conditions; (iii) no rule counted under (i) or (ii), in either profile, has a `when` that reads `subject` or `profile`, because such a rule can decide differently for an anonymous caller. "Can match the tool" is decided in each profile with that profile's own tier for the tool: a rule of B that matches the tool in B must also match the same tool in A, and a tier-selected rule that matches it in only one of the two does not count as present. In every other case A counts as wider. This added comparison is structural (equal rule content), never an attempt to prove one condition implies another.
- **FR-019**: CEL's `subject` and every rate-limit budget MUST use the caller identity of Definitions, for bound and unbound callers alike.

**Refusals, activity, discovery**

- **FR-020**: A refusal by a rule MUST carry a machine-readable reason (`denied_by_rule`, `requirement_failed`, `allow_conditions_failed`, `rate_limited`, `approval_denied`, `approval_unavailable`, `rule_unevaluable`), the rule id, the effect, the revision id, the id of its activity row (the **decision id**) and, for an argument matcher, the argument path and matcher kind. It MUST NOT carry the profile title or slug (Spec 108 FR-013) or any argument value. The shape follows the structured-denial draft (SEP-2643) where that does not conflict.
- **FR-021**: Each refusal MUST produce one `policy_decision` activity row with reason, step, rule id, effect, revision id, caller identity, tool and, for an argument matcher, the argument path and matcher kind. The row stores the arguments as they would have been sent upstream, masked by sensitive-data detection as on a tool-call row and capped in size, and records whether they are complete. It is readable through every activity read door, and filterable by rule id and by revision id. A scoped caller sees the rule id, revision id, argument path and matcher kind of a row only when the row is its own under the existing activity ownership check and FR-022 lets it see that tool's rules; otherwise those fields, the step and the effect are left out, the reason is the single generic value `blocked_by_policy`, and the rule filters do not match the row.
- **FR-021b** (allowed calls; added 2026-12-23): the `tool_call` row of a call the policy admitted and MCPProxy sent MUST record what admitted it, in `policy_admission`: profile, revision id, step, door, the tool's tier and the profile's cap when it has one, a reason and, when a rule decided, the rule id, effect and, for an argument matcher, the argument path and matcher kind; never an argument value. The reason is `allowed_by_rule` (an `allow` rule), `within_max_tier` (no `allow` rule decided; the tool's tier is within what the profile allows) or `approved` (a person approved a call an `ask` rule held; the `ask` rule is named, because it decided last). The field is absent when no profile was in effect, when the call was not sent, and on rows written before it existed. It is readable through every activity read door, and the rule id and revision id filters of FR-021 match it. A scoped caller sees it under the same two conditions as FR-021; otherwise only this field is left out, the call's own result stays as it is, and the rule filters do not match the row.
- **FR-021a** (rule reference): a rule is addressed everywhere as (profile, rule id, revision id). REST and the CLI (`mcpproxy policy rule show <profile> <id> [--revision N]`) MUST return the rule's source text and its line range in the canonical document of that revision, for any kept revision. A scoped caller gets this only for rules FR-022 lets it see.
- **FR-022**: `describe_tool` and the effective-tools view MUST list the rules that apply to a tool the caller can see: id, effect, matchers and `when` text. A scoped caller MUST NOT learn of rules on tools it cannot see.
- **FR-023**: Explain MUST accept a subject, a tool and optional sample arguments, and an optional candidate document, and return the decision, the step, the deciding rule and every other matching rule. It has no side effects: it takes no rate-limit unit, sends no elicitation and writes no activity row for the sample call. Omitted sample arguments mean a listing decision; an explicit `{}` means a call with no arguments. Sample arguments travel in the request body and are kept out of request logs. A scoped caller MAY explain only for its own identity and only tools it can see; any other subject or tool gets the uniform not-found response, and a candidate document is refused.

**Storage and reload**

- **FR-025**: The document MUST live in `policy.yaml` in the directory of the active config file, overridable by one config key and one flag. It is the source of truth for profiles, rules and bindings.
- **FR-026**: A valid change to the file MUST be loaded without a restart, recorded as a revision with source `file`, and announced to live sessions as a tool-list change. Any change to the file's bytes makes a new revision id, also when the meaning is unchanged (a reordering), so a writer holding the older id gets a conflict.
- **FR-027**: An invalid file MUST never widen access: the last accepted revision stays in force, or, when none is stored, scoped callers are refused. The state MUST be visible in health, `doctor`, the Web UI and the tray.
- **FR-028**: The last 50 revisions MUST be kept with time, source (`file`, `rest`, `cli`, `mcp`, `ui`, `migration`, `rollback`), actor and a diff summary. Rollback MUST create a new revision.
- **FR-028a**: The policy fingerprint used by the Spec 105 cache rule and by Spec 108 FR-027 MUST keep its current inputs (effective profile and pin included) and add the revision id.
- **FR-029**: Credential records (API-key clients, agent tokens and browser-login client bindings alike) MUST keep the secret, expiry and token permissions. The pin and mode on a record become a mirror of the document's binding, written in the same operation as the policy write, and are never read as the source of truth by this build.

**Submitting and updating**

- **FR-024** (policy changes in the activity log): every attempt to change the policy MUST produce one activity row of a new type `policy_change`, through the same emitters and read doors as other activity: an applied write (whole document, per-rule patch, a write through an existing door, rollback), a loaded hand edit, the migration, a proposal created, approved, rejected or gone stale, a rejected write, and an invalid file. The row carries the actor (caller identity, or `file`), the door, the outcome, the base and the new revision id, the narrowing or widening label, a summary (profiles and rule ids added, changed, removed; bindings changed) and, for a proposal, its id. The full diff is read from the revision history by revision id, or, for a proposal that made no revision, from the proposal by its id. Rows appear in the Web UI Activity page, `mcpproxy activity list --type policy_change`, export and SSE.
- **FR-030**: Every write on the new doors (whole document, per-rule patch, rollback, proposal approval) MUST carry a base revision id and be refused as a conflict when it is not the revision in force. Every write is all-or-nothing. A per-rule patch is a list of one or more rule operations (add, replace, remove, each naming a profile and a rule id) applied together in one write and one revision, or as one proposal. Before a write the core MUST reconcile the file as described in Edge Cases, and an API write MUST never silently discard a hand edit: it is loaded first, or kept as a reported conflict file.
- **FR-031**: One classifier MUST label a change narrowing only when both hold. (a) Every part of it is one of: adding a `deny`, `require`, `ask` or `limit` rule; removing an `allow` rule; removing a server; lowering `max_tier` on a profile that sets `unannotated` explicitly (when it is unset, the cap changes its default, FR-003 of Spec 108, so the change is widening); turning a capability or `allow_remote` off; removing a `switchable_to` entry; lowering a limit. (b) The binding-guard state of FR-018 is the same for every binding and for the anonymous profile before and after the change. Any other change is widening, including any change to `bindings`, any change to `classify`, any change to `unannotated` (it moves tools between tiers or out of them, which can switch a tier-selected rule off), and any edit to an existing rule's selector or conditions.
- **FR-032**: A widening change submitted by a scoped caller on any door, or by any caller through any MCP tool (the new `policy` tool and the mutating operations of the existing `profiles` tool alike), MUST become a proposal and MUST NOT change the policy in force. A narrowing change from a caller allowed to write MUST apply at once. This changes the `profiles` MCP tool's contract for widening mutations: they return a proposal instead of applying.
- **FR-033**: A scoped caller MUST be allowed to write or propose only when its effective profile sets `capabilities.policy: propose`, and then only per-rule operations on its own effective profile. Whole-document replace, operations on other profiles and any change to `bindings` are administrator-only, and no response to a scoped caller (validate, diff, proposal) may show more than the effect of its own operations. The default is off. Without it, a scoped caller MUST be able to read only its own effective profile and rules.
- **FR-034**: Proposals MUST be stored with base revision, diff, proposer, reason and state (`pending`, `approved`, `rejected`, `stale`). Only an administrator may approve or reject. Approval of a stale proposal MUST be refused.
- **FR-035**: REST MUST offer: read (document, revision, effective view), validate, diff, replace, per-rule patch, revisions, rollback, explain, proposals (list, read, approve, reject). The exact routes are fixed in the plan's contract and added to `oas/swagger.yaml`.
- **FR-036**: The CLI MUST offer `mcpproxy policy show | validate | diff | apply | rule add|set|rm | explain | history | rollback | proposals | migrate`, each calling REST, with `-o json|yaml` and `--help-json`.
- **FR-037**: One MCP tool `policy` MUST offer read, validate, diff, submit (per rule; whole document for administrators only), explain and proposal status. Its visibility follows FR-033 for scoped callers. Its mutating operations MUST be behind the global gates that guard the `profiles` tool's mutations today (`disable_management`, `read_only_mode`): when one of them blocks `profiles` writes it blocks `policy` submissions, proposals included. Which credential may submit is decided by FR-033 alone, not by the administrator-only rule of the `profiles` tool.
- **FR-037a** (fix from a refusal): given a decision id, REST, the CLI (`mcpproxy policy suggest --from <decision-id>`) and the `policy` MCP tool MUST return a short list of candidate changes that would let that call pass, each as a ready per-rule patch with its base revision id, its narrowing or widening label and a one-line description. The candidates are computed from the deciding rule and the refused call: add the refused value to the rule's list (`one_of`, `subset_of`, `path_prefix`), raise a bound (`max`, `max_length`, a limit), add a conditional `allow` for this tool with the call's arguments as `equals` matchers, or remove the rule. A candidate is one per-rule patch in the sense of FR-030, so it may hold operations on more than one rule when several rules refuse the call, and it is submitted in one call without the caller reading the whole document. Each candidate MUST be checked before it is returned, by explaining the same call against the candidate document with every other gate included, and is returned only when the call would pass. When the stored arguments are not complete the list is empty and says so. A change after which an `ask` rule would still apply to the call is not offered as a fix; the answer names that rule instead. The list may be empty, with the reason (for example another gate than the policy refuses the call). A decision id of a row that no rule refused gets the uniform not-found response. Candidates use argument values only as the activity read door would show them to this caller: a value that sensitive-data detection flagged or masked is never put in a patch, and a candidate that would need it is left out with a note. A suggestion applies nothing. Submitting one goes through the normal write path, so FR-030 to FR-034 hold: from a scoped caller or through MCP a widening candidate becomes a proposal. A scoped caller may ask only about a refusal that is its own under the existing activity ownership check (the credential itself, never a matching name) and whose rules FR-022 lets it see, and only with `capabilities.policy: propose`; everything else gets the uniform not-found response. This replaces nothing in the administrator-only `/access/suggest`.
- **FR-038**: The existing doors (`/api/v1/profiles*`, `mcpproxy profile …`, `mcpproxy token`/`client` profile options, the MCP `profiles` tool, `/access/explain`) MUST become views that read and write the document through the one write path, each write making one revision. The REST and CLI doors keep their request and response contracts, including their current concurrency behaviour: a request without a base revision is applied as a patch to that one profile or binding against the revision in force (last write wins for that object, as today), and a request MAY carry a base revision to get the FR-030 check. The only contract change is the one in FR-032 for the `profiles` MCP tool.

**Web UI**

- **FR-040**: The Profiles page and profile editor MUST read and write the document, with a rule list and a form per rule for every v1 effect and matcher kind, and a text field for `when` with live validation.
- **FR-041**: Save MUST show the diff and the backup notice before sending, and send the base revision. A conflict MUST be reported with a reload action.
- **FR-042**: A construct the form cannot render MUST be shown read-only as source and preserved unchanged.
- **FR-043**: The page MUST show pending proposals with diff, proposer and Approve / Reject, the revision history with rollback, and "Try it" with sample arguments.
- **FR-044**: No function of the current Profiles page or profile editor may be lost.
- **FR-045**: A row in the Activity page for a call that a policy rule refused (a row with a rule id; other blocked rows are unchanged) MUST show the reason in words, the rule id, the revision id and the rule's source text, with a link that opens the profile editor at that rule (form and source view, the rule's lines highlighted). When the rule differs in the current policy, or is gone, the page shows the rule as it was and says so.
- **FR-045a** (allowed calls; added 2026-12-23): the Activity detail of a `tool_call` row MUST show, under "Policy", what let the call through (FR-021b) in the same form as FR-045: the reason in words, the rule id, effect and revision id, the rule's source text and the link to it. When no `allow` rule decided, it says so with the tool's tier and the profile's cap, and links to the profile. When the row carries no decision it says why there may be none, without claiming that a rule exists. "Fix this" (FR-046) is offered for refusals only. Calls let through by different rules are not folded into one repeated row.
- **FR-046**: The same row MUST offer "Fix this": it lists the FR-037a candidates, or says why there are none, opens the chosen one in the rule form already filled in, and saves through the normal diff-then-save path of FR-041. A `policy_change` row for an applied change MUST link to the diff of its new revision; for a proposal, to the proposal's own diff and Approve / Reject; for a rejected write it shows the error and has no diff link.

**Ask (gated, D4)**

- **FR-050**: For a matching `ask` rule the proxy MUST send an elicitation request on the calling session with the tool, the argument values and the rule id, wait at most 120 seconds, dispatch only on acceptance, and record request and answer (without argument values) in the activity log. One acceptance covers one call with exactly the arguments shown. After an acceptance and before dispatch, the proxy MUST check the credential again and run steps 1 to 6 against the revision then in force; a refusal there wins over the acceptance. The rate-limit unit of such a call is charged in this second run, at the time of dispatch, not when the prompt opened.
- **FR-051**: `ask` MUST NOT be accepted by validation until a compatibility test is recorded in this spec directory for Claude Code, Claude Desktop, Cursor, VS Code with Copilot, Codex CLI, Windsurf and Gemini CLI. For each client it records: whether elicitation is declared, whether the prompt is shown to a person, whether the model can answer it without a person, and what the user sees on decline and on timeout. A client where the model can answer is unsupported. *Amended 2026-12-17 (maintainer decision)*: `ask` opens with the clients whose test passed (Claude Code and Codex CLI, interactive, both protocol forms). A client that was not tested, or whose prompt never reaches a person, is treated as unsupported (`approval_unavailable`); the table in `elicitation-compat.md` names which clients were not run.
- **FR-052**: The proxy MUST keep a supported-client list derived from FR-051, overridable in config. A session counts as a supported client only when it authenticated with a client credential (Spec 108, minted by connect for that client) whose client id is on the list, and declared the elicitation capability. The client's self-reported name is never used. For every other session (a regular agent token, an anonymous caller, an administrator key, no session at all) an `ask` rule MUST refuse with `approval_unavailable`.
- **FR-053**: The docs MUST state what `ask` does and does not protect against: it puts a person in front of a model working through a supported client. A program that holds the client's credential can answer the prompt itself, so `ask` is not a control against a hostile client; `deny` and `require` are.

**Limit**

- **FR-055**: A `limit` rule MUST refuse a call when the caller's budget for that rule is spent. Budgets are per (caller identity, profile, rule id), kept in memory and reset on restart. Check and charge MUST be one atomic step, so concurrent calls cannot both take the last unit; a unit is given back when the call is not dispatched or waits for approval (FR-050 charges it again at dispatch). v1 supports `per_minute` and `per_hour`, counted over a sliding window (never more than N dispatched calls in any window of that length). Changing a rule's limit within the same unit keeps the calls already counted; changing the unit starts the budget spent for one new window.

**Migration and compatibility**

- **FR-060**: On first start with no policy file and existing `profiles`, pins, bindings or `anonymous_profile`, the core MUST back up the config, write the document and record a revision with source `migration`. The step MUST be idempotent, and a failure MUST leave the previous state in force and block nothing but policy writes.
- **FR-061**: The converter MUST be lossless: for every fixture of the Spec 108 enforcement matrix and of Specs 057/105, the old predicate and the new function MUST return the same decision and block reason in every cell. This equivalence test MUST stay in the suite.
- **FR-062**: `mcpproxy policy migrate --dry-run` MUST print the document the migration would write, without writing it.
- **FR-063**: After migration the `profiles` and `anonymous_profile` keys in `mcp_config.json` MUST be kept as a generated mirror for older binaries. The mirror MUST never be wider than the document: a profile whose rules the old format cannot express is written with those rules' tools denied when the rule narrows, and without the rule's grant when it widens. The mirror MUST also keep the older binary's binding guard closed: whenever this build's guard (FR-018) holds anonymous callers to deny-all, or any bound profile lost a rule in the projection, the mirror's `anonymous_profile` names a generated profile with no servers, `max_tier: read`, `unannotated: deny`, `code_execution: false`, `management_tools: false` and an empty `switchable_to`. A hand edit of the mirror is ignored and reported.
- **FR-064**: Starting an older binary on an upgraded install MUST hold every subject to the same or a narrower scope. The supported downgrade target is the last release before slice 2 ships. This is pinned by a test that runs that release against migrated data directories, including one where the binding guard is active and one with argument rules on both a bound and the anonymous profile.
- **FR-065**: The Spec 108 FR-009 rule (the profile object has no user or team field) MUST hold: subjects appear only in `bindings`.
- **FR-066**: Spec 127 is superseded. Its status line is changed to say so, and no `tools.arguments` field is added. Its requirements on sample arguments (request body only, kept out of logs) and on redacting rules from scoped callers carry over through FR-022 and FR-023.
- **FR-067** (#2315, added after slice 5): A profile MAY set `servers: ["*"]`, alone, to reach every server, present and future. The document MUST list `all_servers` in `requires` (an older build then refuses it); `"*"` mixed with server names is an error. The scope widens reach only: quarantine, disabled state, tool approval, `max_tier`, `unannotated`, `capabilities`, rules and a credential's own server allowlist still apply. A list → `["*"]` change is widening; `["*"]` → a list is narrowing. `policy explain` names the all-servers scope, and a refusal by a rule carries `server_scope: "all_servers"`. The first-start migration never reads a pre-existing `"*"` entry as this scope.

### Key Entities

- **Policy document**: version, required features, profiles, bindings. One per install.
- **Profile**: a named scope: servers, tier cap, unannotated handling, classifications, capabilities, delivery settings, rules.
- **Rule**: id, effect, tool selector, conditions (argument matchers, CEL), description, limit.
- **Binding**: subject, profile, mode.
- **Revision**: hash, time, source, actor, diff summary, document.
- **Proposal**: base revision, diff, proposer, reason, state.
- **Decision**: outcome, step, reason, deciding rule, revision id, decision id.
- **Policy change record**: actor, door, outcome, base and new revision id, label, summary, proposal id.
- **Suggestion**: decision id, candidate patches with base revision id, label and description.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: After upgrade, 100% of cells in the Spec 108 enforcement matrix and the legacy-profile fixtures give the same decision and reason as before.
- **SC-002**: An operator can keep a tool and refuse one argument value with a single rule, and the refused call never reaches the upstream on any of the dispatching doors (0 upstream calls in the door-by-door test).
- **SC-003**: The same change submitted through REST, CLI and the MCP tool produces the same content hash.
- **SC-004**: A scoped caller cannot widen any subject's access: in a test of at least 30 widening changes across every field of the format, 0 take effect without an administrator's approval.
- **SC-005**: An invalid policy file never widens access: across a fuzzed set of at least 200 broken files, every scoped decision equals the decision under the last accepted revision, or is a refusal.
- **SC-006**: Starting the previous release on a migrated install admits no call the new release refuses, for every matrix cell.
- **SC-007**: A person can write the force-push rule and the workspace rule from the docs alone in under five minutes, checked with `policy validate` and `policy explain`.
- **SC-008**: Every refusal by a rule names the rule id and the revision id, and `policy explain` names the same rule for the same call.
- **SC-012**: Every change to the policy in force, on every door including a hand edit, has exactly one `policy_change` activity row, and every rejected attempt has one with outcome `rejected` (door-by-door test, 0 missing rows).
- **SC-013**: From a row refused by a rule in the Web UI an administrator reaches the deciding rule's source in one click, and applies a suggested fix in at most three more (choose, review diff, save). An agent goes from a refusal to a submitted change in two calls (`suggest`, `submit`).
- **SC-009**: Decision overhead stays within FR-016.
- **SC-010**: The Web UI editor loses no function of the current Profiles page (function inventory, checked item by item).
- **SC-011**: `ask` ships only with a recorded result for all seven clients of FR-051. *Amended 2026-12-17*: it ships with the clients whose result passed; the untested ones are recorded as not run and get `approval_unavailable`.

## Delivery order

Each slice is one PR and leaves main releasable. Slices 1 and 2 change no behaviour.

1. Document model, validator, JSON Schema, converter, equivalence test (FR-001–006, FR-061, FR-062).
2. File as source of truth, first-start migration, mirror, downgrade test, revisions, reload (FR-025–029, FR-060, FR-063–065).
3. REST, CLI, MCP tool, existing doors as views, classifier, proposals and policy-change activity rows (FR-024, FR-030–038).
4. Argument matchers, CEL, `require`, refusals, activity, rule references, `describe_tool`, explain, suggestions from a refusal (FR-010–023, FR-037a).
5. Web UI editor, rule links and "Fix this" on blocked rows (FR-040–046).
6. `limit` (FR-055).
7. Elicitation compatibility test, then `ask` (FR-050–052).

## Assumptions

- **File format**: YAML, because it is the form operators hand-edit and the report's examples use; the repo already depends on a YAML library. JSON input is accepted.
- **One new dependency**: `cel.dev/cel-go`. The plan confirms its version, direct dependencies and binary-size cost before slice 4.
- **Bindings move into the document** (D2 read as "profiles, rules and bindings"). Credential secrets, expiry and token permissions stay in the database.
- **Administrators are trusted.** A process that holds the admin key or reaches the local socket can already edit the file, so the proposal rule protects against scoped credentials and against the MCP door, not against an agent with a shell and the admin key. A setting that sends administrator CLI and REST widenings through proposals too is a possible later addition.
- **Regex is offered as a matcher** (`matches`, full match). It is convenient and easy to misuse for security checks; the docs say so and show `one_of`, `prefix` and `path_prefix` first.
- **Rule ids are shown to agents** in refusals. They are operator-chosen labels; the docs advise against putting secrets in them.
- **No approval memory**: every matching `ask` call asks again.
- **Rate limits are best effort**: in memory, per core process.
- **Personal edition first.** The server edition loads the same document; `user` and `group` subjects fail validation until its own spec enables the `users` feature.

## Open Questions for the Plan

1. Where revisions and proposals are stored (the database or files beside the policy), and how they follow the file when it is kept in git.
2. The exact canonical form used for the revision hash, and whether key order in the file is preserved on API writes.
3. Whether `capabilities.policy: propose` should also exist as a token permission, so a token can propose without its profile allowing it for every bound subject.
4. How the mirror of FR-063 is kept from confusing users who read `mcp_config.json` (a comment is not possible in JSON; a marker key is).
5. Which elicitation form (plain confirm or a schema with a reason field) the compatibility test should use.

## Commit Message Conventions *(mandatory)*

When committing changes for this feature, follow these guidelines:

### Issue References
- ✅ **Use**: `Related #[issue-number]` - Links the commit to the issue without auto-closing
- ❌ **Do NOT use**: `Fixes #[issue-number]`, `Closes #[issue-number]`, `Resolves #[issue-number]` - These auto-close issues on merge

**Rationale**: Issues should only be closed manually after verification and testing in production, not automatically on merge.

### Co-Authorship
- ❌ **Do NOT include**: `Co-Authored-By: Claude <noreply@anthropic.com>`
- ❌ **Do NOT include**: "🤖 Generated with [Claude Code](https://claude.com/claude-code)"

**Rationale**: Commit authorship should reflect the human contributors, not the AI tools used.

### Example Commit Message
```
feat(policy): [brief description of change]

Related #[issue-number]

[Detailed description of what was changed and why]

## Changes
- [Bulleted list of key changes]

## Testing
- [Test results summary]
```
