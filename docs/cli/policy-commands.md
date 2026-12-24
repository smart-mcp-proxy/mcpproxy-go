---
id: policy-commands
title: Policy Commands
sidebar_label: Policy Commands
sidebar_position: 5
description: CLI commands to read, check, change and roll back the policy document, and to review proposals agents make
keywords: [policy, policy.yaml, revision, proposal, rollback, rule, cli]
---

# Policy Commands

`mcpproxy policy` reads and changes the [policy document](../features/policy.md) (`policy.yaml`), the source of truth for profiles, rules and bindings.

```
mcpproxy policy
├── validate <file|->            offline check (exit 4 when invalid)
├── migrate [--dry-run]          preview or run the conversion of profiles to a policy
├── show [--effective] [--revision N]
├── diff <file|->
├── apply <file|-> [--base N|head] [--yes]
├── rule add|set|rm|show
├── explain --tool <server:tool> [--subject <kind:name>] [--candidate <file|->]
├── history [-n N]
├── rollback <revision> [--yes]
└── proposals [list|show|approve|reject|rebase]
```

`validate` and `migrate --dry-run` work without a running core. Every other command talks to the running core over the [REST API](../api/rest-api.md#policy), honours `-o json|yaml`, and `--help-json`.

## Revisions and the base

Every change is a new **revision**. A write names the revision it was made against (its **base**); when the policy changed in the meantime the write is refused and nothing changes.

```bash
mcpproxy policy show > draft.yaml    # first line: "# revision: 12"
$EDITOR draft.yaml
mcpproxy policy diff draft.yaml       # narrowing or widening, rule by rule
mcpproxy policy apply draft.yaml      # base = 12, from the first line
```

`apply` takes the base from the `# revision: N` first line that `show` writes, or from `--base N`; `--base head` applies to whatever is current. `apply` prints the diff and asks before writing unless `--yes`; without a terminal `--yes` is required.

`rule add|set|rm` and `rollback` change one thing on the revision in force.

```bash
mcpproxy policy rule add work --id no-delete --effect deny --tools 'github:delete_*'
mcpproxy policy rule set work fs-path rule.yaml
mcpproxy policy rule rm work no-delete
mcpproxy policy rule show work fs-path          # the rule's lines in policy.yaml
mcpproxy policy history
mcpproxy policy rollback 11
```

`--arg path=kind:value` adds an argument matcher to `rule add|set` (`kind` is a matcher name such as `prefix`, `one_of`, `max`; lists are comma-separated). For `equals`, `not_equals`, `one_of`, `not_one_of` and `subset_of`, a value of `true`, `false`, `null` or a number is stored as that type; quote it to keep a string, for example `--arg 'flag=equals:"true"'`. A quoted list item may contain a comma, as in `--arg 'tag=one_of:"red,blue",green'`. A quote counts only at the start of an item, and text after a number or boolean keeps the whole value a string (`123]` is the string `123]`). `present` and `forbid` take only `true`.

## Proposals

A change that **widens** access and comes from an agent (the MCP `policy` or `profiles` tool) is not applied: it becomes a **proposal** an administrator reviews.

```bash
mcpproxy policy proposals                   # pending, stale, approved, rejected
mcpproxy policy proposals show p-1a2b3c
mcpproxy policy proposals approve p-1a2b3c  # applies it on the revision it was made on
mcpproxy policy proposals reject p-1a2b3c --reason "too broad"
mcpproxy policy proposals rebase p-1a2b3c   # re-apply a per-rule proposal to the current revision
```

A proposal applies only on the revision it was made against: once the policy changes it is **stale**, and `rebase` makes a per-rule proposal pending again on the current revision. At most 200 proposals can be pending; closed ones are kept for 90 days.

## Explain

```bash
mcpproxy policy explain --tool github:create_issue --subject token:ci
mcpproxy policy explain --tool github:create_issue --subject token:ci --candidate draft.yaml
mcpproxy policy explain --tool fs:write_file --subject profile:ops --args '{"path": "/etc/passwd"}'
mcpproxy policy explain --tool fs:write_file --subject profile:ops --args @call.json
```

`--args <json|@file>` decides the call on those sample arguments: the answer is `allowed` or `refused` with the gate or rule that decided (`rule.id`, `rule.argument`, `rule.matcher`) and the other rules that select the tool. Without `--args`, a tool with a conditional rule answers `depends_on_arguments`; `--args '{}'` is a call with no arguments. The values are never echoed or recorded. REST: `POST /api/v1/policy/explain` with `arguments`; the answer carries `decision`, `step`, `reason`, `rule`, `other_matching_rules` and `revision` beside the access-chain `steps`.

`--subject` is `token:<name>`, `client:<id>`, `profile:<name>` or `anonymous`. `--candidate <file|->` explains as if that document were in force (its profiles and bindings; the tool catalog, approvals and quarantine are the live ones, and so are the credential pins the anonymous binding guard compares against). Nothing is written.

A scoped caller's explain answers for its own credential and for the profile in force for its request (a session selection or `/mcp/p/<profile>`); a tool it cannot see, one held for approval, or one on a server that is not usable answers as not found. Its effective view leaves out rules about servers it cannot see, including server or tool globs other than `*:*`.

## Rule show

```bash
mcpproxy policy rule show ops fs-stays-in-workspace
mcpproxy policy rule show ops fs-stays-in-workspace --revision 41
```

Prints the rule as it was at that revision (default: the current one) and whether it is unchanged at the current revision, so a rule id from an old refusal can be checked.

## Suggest

```bash
mcpproxy policy suggest --from act_01JF…           # candidates for a refusal
mcpproxy policy suggest --from act_01JF… --apply 1 # submit candidate 1
```

Lists the changes that would let a refused call through, each already checked against the policy in force: remove or narrow the rule, or add an `allow` for the call. A call refused by something other than a rule (approval, quarantine, permissions) has no candidate. `--apply N` submits candidate N on the revision the suggestion was made on (a conflict exits 1 and names the current revision); from an agent, a widening candidate becomes a proposal.

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | Done (also: no change) |
| 1 | Conflict (the message names the current revision), refusal, or no running core |
| 4 | The document is invalid |

Every policy write, applied or refused, is recorded as a `policy_change` activity row for administrators: `mcpproxy activity list --type policy_change`.
