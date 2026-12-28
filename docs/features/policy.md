---
title: "Policy document"
sidebar_label: "Policy document"
description: "The mcpproxy.policy/v1 document: profiles, rules and bindings in one YAML file beside mcp_config.json, the source of truth for who may use which tools."
---

# Policy document

:::note Policy file in force
From this version the policy file is the source of truth for profiles and bindings. The first start converts your configuration to it once (see [First start: the migration](#first-start-the-migration)). The Spec 108 doors you already use (the Web UI **Profiles** pages, `mcpproxy profile ...`, the MCP `profiles` tool, the REST `/profiles` and client binding routes) keep working and write the policy file for you; the MCP `profiles` tool turns a widening change into a [proposal](#changing-the-policy-from-the-cli-rest-and-agents).
:::

The policy document (`mcpproxy.policy/v1`) holds your [profiles](profiles.md), their tool rules and the bindings that attach a profile to a client, an agent token or anonymous callers, in one YAML file beside `mcp_config.json`. Rules are data with stable ids, so the Web UI, the CLI and agents read and write the same thing.

## Format

```yaml
version: mcpproxy.policy/v1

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
      - {id: alert-reader, effect: allow, tools: ["github:get_secret_scanning_alert"]}

  work-full:
    servers: [github, notion, filesystem]
    max_tier: destructive
    unannotated: as_write

bindings:
  - {subject: {token: ci-bot}, profile: work-readonly}
  - {subject: {client: cursor}, profile: work-full, mode: switchable}
  - {subject: {anonymous: true}, profile: work-readonly}
```

- **`version`** must be `mcpproxy.policy/v1`. A document with any other version is rejected.
- **`profiles`** are keyed by the profile name (the same slug rules as today: lowercase letters, digits, `-` and `_`, at most 63 characters; `all`, `code`, `call` and `p` are reserved). Each profile carries every field a profile has today with the same meaning and defaults: `title`, `description`, `servers`, `max_tier`, `unannotated`, `classify`, `capabilities.code_execution`, `capabilities.management_tools`, `switchable_to`, `tool_response_limit` and `allow_remote`.
- **`rules`** replace `tools.allow` and `tools.deny`. Each rule has an `id` (unique in its profile, at most 64 characters), an `effect` and a tool selector `tools` (`"server:tool"` patterns with `*` as the only wildcard). A profile with no `rules` key behaves like a profile with no `tools` block today; `rules: []` behaves like `tools: {}`.
- **`bindings`** attach a profile to one subject: `{token: <name>}`, `{client: <id>}` (an API-key client and a browser-login client alike) or `{anonymous: true}`. `mode` is `locked` or `switchable`; the anonymous binding takes no mode.

YAML and JSON are both accepted. Unknown fields are errors, never ignored.

### What this version accepts

A document may use unconditional `allow` and `deny` rules selected by `tools` (what profiles could already express), argument and CEL conditions on `allow`, `deny` and `require` rules, `limit` rules and `ask` rules. A document that uses them must name each such feature in a top-level `requires` list: `args` for argument matchers, `cel` for `when`, `limit` for `limit` rules, `ask` for `ask` rules (see [Ask a person](#ask-a-person-ask-rules)), and `all_servers` for a profile whose `servers` is `["*"]` (see [Every server](#every-server-servers-)). This version rejects `users` in `requires`, because it cannot enforce it yet.

### Every server: `servers: ["*"]`

A profile whose `servers` list is exactly `["*"]` reaches every server, including servers added after the policy was loaded. The document must list `all_servers` in `requires`. A read-only profile for every server:

```yaml
version: mcpproxy.policy/v1
requires: [all_servers]

profiles:
  read-only:
    title: "Read-only, every server"
    servers: ["*"]
    max_tier: read
    unannotated: deny
```

- `"*"` must be the only entry. `["*", github]` is an error (`all_servers_mixed`). There are no other patterns: an entry such as `git*` is a server name, and `validate` warns about it (`server_pattern`). There is no way to exclude a server; list the servers instead.
- The scope only decides which servers are in reach. Quarantined and disabled servers stay unreachable, tools still need approval, and `max_tier`, `unannotated`, `capabilities` and the rules apply as in any profile.
- A token's own server allowlist still narrows: a token allowed only `github`, pinned to an all-servers profile, reaches `github` alone.
- Changing a list to `["*"]` widens access, so an agent's change becomes a proposal. Changing `["*"]` back to a list narrows access while `all_servers` stays in `requires` (any change to `requires` counts as widening).
- `mcpproxy policy explain` says when a server matched through the all-servers scope, and a refusal by a rule carries `server_scope: "all_servers"` in its machine-readable body (the MCP result's structured content and the REST `policy` object). Refusals by the tier cap or the unannotated handling keep their usual text.
- A profile created or edited through the Spec 108 doors (`/api/v1/profiles`, `mcpproxy profile …`, the Web UI) with `servers: ["*"]` gets `all_servers` added to `requires` for you.
- An older build refuses a document that lists `all_servers` (`unsupported_feature`), so it never runs the profile with a different meaning.
- A server literally named `*` cannot be listed on its own: `*` in `servers` is the all-servers scope.
- Before this scope existed, `"*"` was a server name that matched nothing, and that meaning is kept wherever it came from: the first-start migration drops the entry (see below), a policy revision stored by an older build is read with the entry dropped, and while a failed migration leaves the `profiles` of `mcp_config.json` in force, a `"*"` there matches no server, also after a reload of the file.

### Rule conditions

Every door that sends a call upstream decides it with these rules: `call_tool_read`, `call_tool_write` and `call_tool_destructive`, the direct tool surface, `/mcp/s/<server>`, calls made from `code_execution`, and REST replay. The arguments checked are the arguments sent.

```yaml
version: mcpproxy.policy/v1
requires: [args, cel]
profiles:
  ops:
    servers: [fs, github, stripe]
    max_tier: write
    rules:
      - id: no-force-push
        effect: deny
        tools: ["github:push"]
        args: {force: {equals: true}}
      - id: fs-stays-in-workspace
        effect: require
        tools: ["fs:*"]
        args: {path: {path_prefix: ["/Users/me/work/"]}}
      - id: sandbox-deletes
        effect: allow
        tools: ["github:delete_repo"]
        args: {repo: {equals: "acme/sandbox"}}
      - id: large-refunds
        effect: deny
        tools: ["stripe:create_refund"]
        when: 'has(args.amount) && args.amount > 500'
```

- **Effects.** `deny` refuses a call when its conditions hold. `require` refuses a call when its conditions do not hold, and must have at least one condition. `allow` with conditions admits a call above `max_tier` only when its conditions hold.
- **Selectors.** `tools` takes `"server:tool"` patterns. `require` and a conditional `deny` may instead select by tier with `match: {tier: write}`. This selects every tool whose profile tier is that tier or higher, and every unannotated tool the profile does not classify. `allow` rules and unconditional `deny` rules always use `tools`.
- **Argument matchers** (`args`) only check arguments; they never change them. Each entry maps an argument path (a name, or a dotted path into nested objects, at most 8 segments) to exactly one kind: `equals`, `not_equals`, `one_of`, `not_one_of`, `subset_of`, `prefix`, `suffix`, `glob` (`*` only), `matches` / `not_matches` (RE2, matched against the whole value), `path_prefix` (absolute POSIX paths, compared after removing `.`, `..` and repeated `/`, on whole segments; a value whose `..` climbs above `/` cannot be checked), `min`, `max`, `max_length`, `min_length`, `present`, `forbid`. Lists hold 1 to 64 values. Numbers compare exactly as written: `0.1` equals `0.1`, `1` equals `1.0`. A number in a rule must be below 2^53 in magnitude; write larger ids as strings.
- **Missing arguments.** A missing argument (or `null` on the way to it) makes `forbid` hold, `present` fail and every other kind fail, unless the matcher sets `optional: true`, in which case it holds. So `require` with `path_prefix` refuses a call that omits `path`, and `deny force: {equals: true}` does not match a call that omits `force`.
- **Wrong types refuse.** A value of the wrong type (an array where a string is expected, `"true"` where `true` is expected, `null` where the listed values are strings, numbers or booleans; list `null` to accept it), a path through an array or a scalar, a path that is not absolute, has a backslash or a control character, or is longer than 4 KiB, cannot be checked. A `deny` or `require` rule that cannot be checked refuses the call; an `allow` rule that cannot be checked does not admit it. The same holds when the arguments are too large to check: the argument values read by the `deny` and `require` rules that apply to the tool are counted once, before any of them is evaluated, then those read by the `allow` rules (the whole arguments when such a rule has a `when`), all within one budget per call, so an `allow` never uses up the budget of a `deny` or `require`; more than 10,000 values or 1 MiB of text refuses.
- **CEL** (`when`) is one boolean expression over `args`, `tool` (`server`, `name`, `tier`, `annotations` with the reviewed `read_only_hint`, `destructive_hint`, `idempotent_hint`, `open_world_hint`), `subject` (`kind`, `name` of the caller) and `profile` (the profile name). There is no clock, no network and no custom function. A condition that reads a missing field, divides by zero or runs past the cost limit cannot be evaluated and refuses like a matcher; use `has(args.x)` to test for a field. A whole argument number is a CEL `int` and any other number a `double`, however the client encoded it; a number that cannot be read exactly (more digits than a double holds) cannot be evaluated, and so cannot arithmetic that leaves the finite range (`args.x / 0.0`, overflow). Number literals and argument numbers must be below 2^53 in magnitude, and so must integer arithmetic results; send larger ids as strings. A number in the arguments that cannot be read exactly makes every `when` condition of the call unevaluable. A number in a rule is read as a double, so write at most 15 significant digits. `matches()` takes only a literal pattern.
- **Order.** A call is decided in steps: the server must be in the profile; any `deny` rule refuses; any `require` rule refuses; then an `allow` rule whose conditions hold, or the tier cap, admits. The order of rules in the file never matters. Within a step, when several rules refuse, the one reported is the first by rule id; a `deny` always comes before a `require`.
- **Paths are checked as text.** `path_prefix` compares the path the agent sends; it does not resolve symlinks. A symlink inside the workspace that points outside it is not caught, so keep such links out of the directory or confine the server itself.
- **Lists of tools.** Without arguments a conditional `deny` or `require` hides nothing, so a listed tool may still refuse some calls. A conditional `allow` does not list the tools it admits beyond the profile's own reach in this version: they are callable by name through `call_tool_read|write|destructive` and `code_execution` when the condition holds, but `tools/list`, `retrieve_tools` and the direct surface do not show them. `describe_tool` and `GET /api/v1/profiles/{name}/effective-tools` list the rules that apply to each tool (`policy_rules` / `rules`), so an agent can see a condition before it calls.
- **A rule never widens another gate.** Token permissions, quarantine, tool approval, a disabled server, `disabled_tools` / `enabled_tools` and the global gates refuse a call whatever the rules say. A conditional `allow` only lifts the tier cap.
- **What not to use `matches` for.** A regular expression is a poor way to confine paths or URLs: `^/work/.*` admits `/work/../etc/passwd`. Use `path_prefix` for paths and `one_of` or `prefix` for fixed sets; keep `matches` for shapes such as ticket ids.

#### Examples

```yaml
rules:
  # Never force-push.
  - {id: no-force-push, effect: deny, tools: ["github:push"], args: {force: {equals: true}}}
  # Every file tool stays inside the workspace; a call without a path refuses.
  - {id: fs-stays-in-workspace, effect: require, tools: ["fs:*"], args: {path: {path_prefix: ["/Users/me/work/"]}}}
  # Refunds above 500 are refused; smaller ones pass the tier cap as before.
  - {id: large-refunds, effect: deny, tools: ["stripe:create_refund"], when: 'has(args.amount) && args.amount > 500'}
```

### Refusals

A call refused by a rule never reaches the upstream server. The agent gets one text, and REST replay and the tool result's structured content get one shape:

```json
{"error": "blocked_by_policy", "reason": "requirement_failed",
 "rule": {"id": "fs-stays-in-workspace", "effect": "require", "argument": "path", "matcher": "path_prefix"},
 "policy_revision": 42, "decision_id": "act_01JF…"}
```

`reason` is `denied_by_rule`, `requirement_failed`, `allow_conditions_failed`, `rate_limited`, `approval_denied`, `approval_unavailable` or `rule_unevaluable`. The refusal never names the profile or an argument value. `decision_id` is the id of the `policy_decision` activity row, written before the refusal is returned: `mcpproxy activity show <decision_id>`.

### Fixes from a refusal

`mcpproxy policy suggest --from <decision_id>` (REST `POST /api/v1/policy/suggest`, MCP `policy` operation `suggest`) turns a refusal into candidate changes: removing or narrowing the rule, or an `allow` for the refused call. Each candidate is checked against the policy in force before it is offered: a candidate that would not let the call through is not shown, and when another gate (approval, quarantine, permissions) refused the call there is no candidate. `--apply N` submits candidate N against the revision the suggestion was made on; a widening change from an agent becomes a proposal. Administrators can suggest from any refusal; a proposer agent from its own.

In the Web UI, a refused row in Activity names its rule and offers **Fix this**: see [Policy rule editor](../web-ui/policy-editor.md#from-a-refused-call-to-a-fix).

### Explaining with arguments

`mcpproxy policy explain --tool <server:tool> --subject <subject> --args '<json>'` decides a call on sample arguments without sending it and without writing anything. Without `--args`, the answer is `depends_on_arguments` when a conditional rule applies; `--args '{}'` decides a call with no arguments. The answer names the deciding rule and the other rules that select the tool.

### Activity and the binding guard

A refused call's row carries the rule (`policy_rule`: rule id, effect, step, reason, revision, argument path and matcher kind, never the value) and a block reason: `policy_deny`, `policy_require`, `policy_allow_conditions` or `policy_unevaluable`. Filter with `mcpproxy activity list --rule <id>` or `--policy-revision <n>`. A scoped caller sees the rule only on its own rows under its own profile; otherwise the row reads `blocked_by_policy`, and the rule filters never match it. See [Activity log](activity-log.md).

The row of a call that ran says what let it through (`policy_admission`): the `allow` rule, the `ask` rule a person approved, or the profile's tier when no `allow` rule decided. The same filters and the same visibility apply. See [What let a call through](activity-log.md#what-let-a-call-through).

The binding guard compares rules too: a profile reachable without a credential counts as wider than the bound one when the bound one has a conditional `deny` or `require` the anonymous side lacks, when the anonymous side has a conditional `allow` the bound one lacks, or when a rule reads `subject`.

### Rate limits (`limit` rules)

A `limit` rule caps how many matching calls one caller may make in a sliding window. List `limit` in `requires` to use it. Every door that sends a call upstream charges the same budget: `call_tool_read`, `call_tool_write` and `call_tool_destructive` (and REST `/tools/call` through them), the direct tools, `/mcp/s/<server>`, calls made inside `code_execution` (each `call_tool` and each `call_tools` element), and REST replay. Switching door does not give a caller fresh units.

```yaml
requires: [limit]
profiles:
  ops:
    servers: [github]
    rules:
      - id: destructive-rate
        effect: limit
        match: {tier: destructive}
        limit: {per_minute: 5}
```

- **One window.** A `limit` block sets exactly one of `per_minute` or `per_hour`, from 1 to 10,000. A `limit` rule may select tools by `tools` globs or by `match: {tier}`, and may carry `args` and `when` conditions: a call whose conditions do not hold is not counted; a call whose conditions cannot be evaluated is refused (`rule_unevaluable`).
- **When it is checked.** After the server, `deny`, `require` and admission steps have let the call through. A call refused earlier takes nothing from the budget. When several `limit` rules match, the call takes one unit from each or from none; the rule reported is the first spent one by id.
- **Sliding window.** Never more than N calls in any window of that length: under `per_minute: 5`, five calls followed by a sixth 12 seconds later refuse the sixth with `rate_limited`, the rule id and the seconds to wait (48 here: until the first call leaves the window).
- **Per caller.** Each budget belongs to one caller identity (token, client, signed-in user, or anonymous), one profile and one rule id. Two tokens that select the same profile have separate budgets; all anonymous callers share one, and so do all administrators.
- **Calls that do not go out.** A call that is admitted but then refused by a later gate (token permission, tool approval or quarantine, a disabled tool, argument-schema validation) or never handed to the upstream connection (not connected, shed by the concurrency limit, a replay whose stored arguments were cut) gets its unit back, and so will a call that waits for approval. A call handed to the upstream keeps its unit even when the upstream fails it, and its unit counts from the moment it was handed to the upstream connection, so a `call_tools` element that waits for a worker, or a call that waits in the server's admission queue, counts from then.
- **The refusal.** The call is refused before anything is sent upstream. The MCP result and the REST replay body carry `reason: rate_limited`, the rule (`rule.id`, `rule.effect`), `retry_after_seconds` (whole seconds, at least 1) and the decision id of its `policy_decision` activity row; the text says `rule "<id>" allows no more calls now; retry in <n> s`. Inside `code_execution` the script gets that text (with the rule id, the wait and the decision id) as the call's error.
- **Changing a limit.** Lowering or raising a limit within the same unit keeps the calls already counted: going from 5 to 2 and back to 5 within a minute admits no extra call. Changing the unit (`per_minute` to `per_hour` or back) starts every caller's budget for that rule spent for one window of the new length, because the history the new window needs was not kept. Removing a rule drops its budgets. A call admitted before a change still goes out under the revision it was decided on; the change applies to the calls decided after it.
- **Best effort.** Budgets live in memory in one core process and start empty after a restart.
- **Explain and suggestions charge nothing.** `policy explain` with sample arguments and the verification of `policy suggest` candidates read the live budgets (a spent budget explains as `rate_limited`) without taking a unit. A caller that explains its own call sees its own budget.
- **Binding guard.** A profile reachable without a credential counts as wider than the bound one unless it has every `limit` rule of the bound profile with the same conditions and the same limit; a lower limit is not the same limit.
- **Fix this.** A call refused by a spent limit gets a candidate that doubles the limit (same unit, up to 10,000), checked against the calls already counted, besides removing the rule.

### Ask a person (`ask` rules)

An `ask` rule lets a matching call through only after a person approves it in the MCP client, through MCP elicitation. List `ask` in `requires` to use it.

```yaml
requires: [ask]
profiles:
  dev:
    servers: [github]
    rules:
      - id: merge-needs-a-human
        effect: ask
        tools: ["github:merge_pull_request"]
```

- **When it is asked.** Last, after every other step (server, `deny`, `require`, admission, `limit`) has let the call through. A call refused earlier is never asked about. When several `ask` rules match, one prompt is shown and names the first by id. An `ask` rule may carry `args` and `when` conditions; a call whose conditions do not hold is not asked about, and a call whose conditions cannot be evaluated is refused (`rule_unevaluable`).
- **The prompt.** The client shows `mcpproxy policy: approve this call?` with the tool, the arguments as JSON and the rule id, and one field, **Approve this call** (a boolean that starts unchecked). Only an answer that accepts with the box checked approves. Declining, cancelling, accepting with the box unchecked, no answer within 120 seconds, or a client error refuses the call with `approval_denied`.
- **Which sessions can be asked.** A session that signed in with a client's own credential (a Spec 108 client credential, or a browser sign-in of Spec 132) of a client on `policy_ask_clients`, and that declares form elicitation. The default list is `claude-code` and `codex`, the two clients whose prompts were seen to work (see the table below); a `policy_ask_clients` list replaces it. Every other caller is refused with `approval_unavailable` and the reason: an administrator API key, an agent token, an anonymous caller, REST replay, a client not on the list, or a client that does not declare form elicitation. An approval never comes from anywhere but the client's prompt: there is no approval in the tray or the Web UI.
- **Protocol forms.** mcpproxy's client-facing surfaces serve protocol 2025-06-18 and 2025-11-25 today, so every client gets the first form; the second engages when 2026-07-28 is served. On a 2025-06-18 or 2025-11-25 session the proxy sends `elicitation/create` while the call waits. On a 2026-07-28 session the call returns a result with `resultType: input_required`; the client shows the prompt and calls the tool again with the answer in `inputResponses`. That answer counts only for the prompt this proxy issued for the same credential, door, tool, exact arguments, rule and policy revision, once, within 120 seconds; the client's `requestState` is only a lookup key. Anything else (unknown, used, forged, expired, other arguments, no answer) refuses with `approval_denied` and sends nothing upstream.
- **Inside `code_execution`.** On a 2025-06-18 or 2025-11-25 session a call made inside a script is asked about like a direct call while the script waits. On a 2026-07-28 session it is refused with `approval_unavailable` (the script cannot be paused and resumed); call the tool directly instead.
- **After the approval.** The credential is checked again and the call is decided again against the policy in force. A call that is now refused (a revoked credential, a new `deny`, a spent `limit`) is refused with that reason; when the policy changed in a way that names another `ask` rule or revision the call is refused with `approval_denied` ("the policy changed while the prompt was open; call again"). A `limit` unit is taken only when the call is sent upstream, so a call waiting for a person holds no unit.
- **How many at a time.** One prompt per session is shown at a time; up to four more calls wait for it, and a further call is refused with `approval_unavailable`. On 2026-07-28 sessions at most five prompts may be open per credential (one plus four, as on a session).
- **Arguments.** Arguments are shown whole. A call whose arguments are longer than 4 KiB as JSON is refused with `approval_unavailable`, because the person could not read them.
- **Activity.** Each prompt writes a `policy_decision` row with status `approval_requested`, an approval writes one with `approved`, and a refusal writes the usual `blocked` row with `approval_denied` or `approval_unavailable`. These rows carry the rule but never the arguments. Only the `blocked` rows count as refused attempts; the Web UI offers **Fix this** only on them.
- **What it does not protect against.** `ask` puts a person in front of a model working through a supported client. A program that holds the client's credential can answer the prompt itself, so `ask` is not a control against a hostile client or a stolen credential; use `deny` and `require` for that.
- **Upstream elicitation.** An upstream server's own elicitation (relayed when the server's `client_features` lists `elicitation`) still reaches the client, with the server's name in brackets before its message; its answers go to that server and never count as an approval, and an approval answer is never sent to an upstream.

Clients tested on 2026-12-16 and 2026-12-17 (see `specs/149-policy-language/elicitation-compat.md`):

| Client | Result |
|--------|--------|
| Claude Code 2.1.318, interactive | Prompt shown in both protocol forms; approves only with a person's answer. `claude -p` cancels without a prompt |
| Codex CLI 0.178.0, interactive | Prompt shown in both protocol forms; approves only with a person's answer. `codex exec` cancels without a prompt |
| Cursor CLI 2026.12.15 | Declares elicitation but declines without showing a prompt: not on the default list |
| VS Code with Copilot, Grok Build, Claude Desktop, Windsurf, Gemini CLI, opencode | Not tested, or no elicitation: not on the default list |

### Limits

A document is at most 1 MiB, with at most 200 profiles and 2,000 rules. The `servers`, `switchable_to`, `requires` and rule `tools` lists, and the value lists of argument matchers, hold at most 64 entries each. YAML anchors and aliases (`&name`, `*name`) are not accepted: write every rule and binding out.

## Checking a document

```bash
mcpproxy policy validate policy.yaml
cat policy.yaml | mcpproxy policy validate - -o json
```

`validate` works without a running core. Every error and warning names its place in the document as a JSON pointer (for example `/profiles/work-readonly/rules/0/tools/0`). When a configuration file is found, warnings also name servers that are not configured. The exit code is `0` for a valid document (warnings allowed) and `4` for an invalid one. A valid document also prints its **content hash** (`pr1-…`), which does not change when you only reorder profiles, rules, bindings or list entries.

The JSON Schema of the format is published at [`docs/schemas/policy-v1.schema.json`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/docs/schemas/policy-v1.schema.json), for editors and agents. It checks structure only; `mcpproxy policy validate` runs the full checks.

## Previewing the migration

```bash
mcpproxy policy migrate --dry-run
mcpproxy policy migrate --dry-run -o json
```

This prints the document your current configuration converts to: the `profiles` and `anonymous_profile` of `mcp_config.json`, the profile pins of agent tokens and client credentials, and the browser-login client bindings. It writes no policy, configuration or credential: the credential records are read from `config.db` opened read-only, or, when a running core holds the database (or the database belongs to the service account), from that core over its REST API. Listing clients through the core has the same effect as `mcpproxy doctor`: a staged key rotation whose overlap has ended is finalized. A core without the client list (server edition) gives the token pins alone. Every `tools.allow` and `tools.deny` entry becomes one rule with the id `allow-<n>` or `deny-<n>` (`n` counts from 1 in the order of the file), so the preview is the same every time.

The conversion changes no access decision: every converted profile decides every tool exactly as the original profile does. A test in the repository checks this for every profile fixture of the profile test suites.

## Comments in the file

When MCPProxy writes the policy file itself, it writes it in a canonical form and does not keep comments. Use the `description` field of a profile or a rule for notes that should last.

## Where the file lives

The policy file is `policy.yaml` in the directory of `mcp_config.json` (by default `~/.mcpproxy/policy.yaml`). Set `policy_file` in the config, or pass `--policy-file` to `mcpproxy serve`, to use another path; a relative path is resolved against the config file's directory. Changing the path needs a restart.

## First start: the migration

On the first start of this version, when your configuration has `profiles`, an `anonymous_profile`, or a client credential, agent token or browser-login client with a profile, MCPProxy:

1. copies `mcp_config.json` to `mcp_config.json.pre-policy.<UTC time>.bak`;
2. writes the converted document to `policy.yaml` (the same document `mcpproxy policy migrate --dry-run` prints);
3. records it as revision 1 with the source `migration`.

The conversion changes no access decision. Builds before the all-servers scope read `"*"` in a profile's `servers` as a server named `*`, which matched nothing, so the migration drops that entry (a profile with only `"*"` gets `servers: []`) and warns (`all_servers_not_migrated`); add `servers: ["*"]` and `requires: [all_servers]` to `policy.yaml` to opt in. It runs once: later starts load the file. A configuration with no profiles and no bindings writes no file; the first profile you create (through any door) creates it. If the migration fails, the existing configuration stays in force and keeps working as before (profiles are still read from `mcp_config.json`), and `mcpproxy doctor` reports why.

### The notice you get

The migration is automatic: there is no Migrate button and no step to run. When it writes a revision, MCPProxy leaves a one-time notice, until you dismiss it:

> Your profiles now live in policy.yaml. Access is unchanged. A backup of the previous configuration is at `<path>`.

- **Web UI**: an info block on **Profiles** and on the dashboard, with **View policy file**, **See the revision** (the revision history) and **Dismiss**.
- **`mcpproxy doctor`**: the same text as an informational finding (`policy.notice.policy_migration`) until you dismiss it or it is 30 days old.
- **macOS tray**: one notification on the first start after the migration.
- **Dismiss from a terminal**: `mcpproxy policy notices dismiss policy_migration`.

Nothing is shown when the migration wrote nothing (no profiles and no bindings), nor on an install that migrated before this notice existed. Only administrators see it; agent tokens never do. Until the notice is dismissed, hand edits to `profiles` in `mcp_config.json` are reverted (the copy there is generated from the policy file); edit `policy.yaml` instead.

## Editing the file by hand

Edit `policy.yaml` with any editor. MCPProxy watches the file and loads a saved edit within a moment, as a new revision with the source `file`; sessions whose tools change are told so. Every load is checked first:

- **A valid edit** is in force at once. An edit that only changes formatting or comments still makes a revision.
- **An invalid edit** (a syntax error, an unknown field, a rule this version cannot enforce, or a change the [binding guard](profiles.md#the-binding-guard) refuses) is not loaded. The previous revision stays in force, `/api/v1/status` and `mcpproxy doctor` report `invalid_file` with the error, and every policy write is refused until you fix or remove the edit, so your edit is never overwritten.
- **No revision yet and an invalid file** (for example a hand-written file on a fresh install): callers with a credential that a policy could bind are refused until the file is fixed; administrators connect as usual.
- **A deleted file**: the last revision stays in force and the next policy write recreates the file.

MCPProxy writes the file without ever overwriting an edit it has not read. On macOS and Linux the new file is swapped in atomically; if an editor saved the file at that instant, the editor's file is kept as `policy.yaml.conflict-<UTC time>` and the health state is `conflict_file` until you have looked at it. Elsewhere MCPProxy moves the current file aside first and creates the new one only if nothing appeared meanwhile.

### Keeping the file in a repository

`policy.yaml` can be a link, for example into a dotfiles repository, next to a linked [`mcp_config.json`](../configuration/config-file.md). MCPProxy writes the file the link points to and leaves the link; an edit or a `git pull` of that file is loaded as fast as an edit of a regular file, and a conflict file is kept beside it.

- **Only your own links are followed.** On Linux and macOS, when a link on the way belongs to another user, a write replaces the link with a regular file and leaves the other file alone. This is the rule of the main config file.
- **A link to a file that does not exist yet**: the next policy write creates the file. When its directory is missing too (the repository is not cloned), the write is refused with a message that names the directory.
- **Two machines on the same files** do not rewrite them in turn: what MCPProxy writes about the policy into `mcp_config.json` depends on the policy only. Revision numbers stay in each machine's `config.db`. A machine still on v0.78 or older writes its own revision number into the `policy_mirror` block.
- **Pulling both files at once** is not reported as a hand edit of the copy in `mcp_config.json`. If the pulled `policy.yaml` is refused, that copy goes back to the policy in force.

Bindings of clients and agent tokens are part of `policy.yaml`, so they are shared too. A binding for a credential that does not exist on a machine is kept and has no effect there.

Each revision keeps the document, its source and author. The last 50 are kept in `config.db`.

## Changing the policy from the CLI, REST and agents

Every change is a new revision made against a **base** revision; a write whose base is no longer current is refused and nothing changes. The same change through any door commits the same document and hash.

- **CLI**: `mcpproxy policy show | diff | apply | rule | history | rollback | proposals` ([Policy commands](../cli/policy-commands.md)).
- **REST**: `/api/v1/policy…` ([REST API](../api/rest-api.md#policy)).
- **MCP**: the `policy` tool (`read`, `schema`, `validate`, `diff`, `explain`, `suggest`, `submit`, `proposal_status`), listed for administrators and for agents whose profile has `capabilities.policy: propose`.

Each change is labelled **narrowing** (it can only take access away) or **widening** (anything else, including description and title changes, a changed classification, a removed profile and a moved binding). A widening change from an agent does not take effect: it becomes a **proposal** that an administrator approves (`mcpproxy policy proposals approve <id>`), which applies it on the revision it was made against. This holds for an administrator credential on MCP too, and for the `profiles` tool: its widening writes answer with the proposal instead of changing anything.

```yaml
profiles:
  work:
    capabilities:
      policy: propose   # agents bound to "work" may propose rule changes for "work"
```

A proposer sends per-rule operations on its own profile only, and sees only the effect of its own operations. For the whole flow with a setup agent and working agents, see [Let an agent set up access for other agents](../guides/agent-managed-access.md). Every write attempt, applied or not, is a `policy_change` [activity](activity-log.md) row visible to administrators only.

## What happens to mcp_config.json

`profiles` and `anonymous_profile` stay in `mcp_config.json` as a generated copy, marked by a `policy_mirror` block (a note, no revision number), so that an older MCPProxy binary still enforces them after a downgrade. Do not edit them there: an edit is reported (`mirror_edited`) and rewritten from the policy file. Where the policy holds something the old format cannot express, the copy is narrower, never wider, than the policy.

## Credentials and bindings

Minting an agent token with a profile, connecting a client with a profile, `client set-profile`, lock and unlock and forgetting a browser login keep their commands and responses; each also writes the binding into the policy file as a revision with the source `credential`. A credential is admitted with the profile and mode its binding in the policy file names. If its own record says otherwise (for example after a downgrade and upgrade), it is denied everything until the two agree again, never given the wider of the two.

Forgetting a credential leaves its binding in the file, so a client that connects again under the same id is bound again. Remove the binding from the file to drop it.

## Health

`GET /api/v1/status` carries a `policy` block, and `mcpproxy doctor` a `policy.file` check:

| State | Meaning |
|-------|---------|
| `ok` | The file is in force. |
| `no_policy` | No profiles or bindings are configured; there is no file. |
| `invalid_file` | The file (or its absence) could not be loaded; `revision` is the one in force. |
| `conflict_file` | An editor's save was kept as a conflict file (`conflict_file`). |
| `mirror_edited` | `profiles` or `anonymous_profile` were edited in `mcp_config.json` and were rewritten. |

## Downgrading

An older binary ignores `policy_file`, `policy_mirror` and `policy.yaml`, and enforces the generated `profiles` and `anonymous_profile` copy in `mcp_config.json`. On the next upgrade the policy file is in force again: profile edits made with the older binary in `mcp_config.json` are discarded and reported as `mirror_edited` (copy them into `policy.yaml` if you want them), and profile bindings of credentials the older binary created or changed are taken into the policy file at that start.

An all-servers profile is copied to `mcp_config.json` as `servers: ["*"]`; an older binary reads that as a server named `*` and reaches no server through the profile, so the copy is closed.

Conditional rules have no equivalent in the older format, so the copy is closed, never wider: a conditional `deny` or `require` becomes an outright deny of the tools it selects, a conditional `allow` grants nothing, and when the anonymous profile carries a conditional rule anonymous callers are held to `mcpproxy-policy-closed`, a profile that reaches nothing.
