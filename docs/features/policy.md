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

In this version a document may only use what profiles can already express: unconditional `allow` and `deny` rules selected by `tools`. The format also defines argument conditions, CEL conditions and the `require`, `ask` and `limit` effects. A document that uses them must name each such feature in a top-level `requires` list, and this version rejects every `requires` entry because it cannot enforce them yet.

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

The conversion changes no access decision. It runs once: later starts load the file. A configuration with no profiles and no bindings writes no file; the first profile you create (through any door) creates it. If the migration fails, the existing configuration stays in force and keeps working as before (profiles are still read from `mcp_config.json`), and `mcpproxy doctor` reports why.

## Editing the file by hand

Edit `policy.yaml` with any editor. MCPProxy watches the file and loads a saved edit within a moment, as a new revision with the source `file`; sessions whose tools change are told so. Every load is checked first:

- **A valid edit** is in force at once. An edit that only changes formatting or comments still makes a revision.
- **An invalid edit** (a syntax error, an unknown field, a rule this version cannot enforce, or a change the [binding guard](profiles.md#the-binding-guard) refuses) is not loaded. The previous revision stays in force, `/api/v1/status` and `mcpproxy doctor` report `invalid_file` with the error, and every policy write is refused until you fix or remove the edit, so your edit is never overwritten.
- **No revision yet and an invalid file** (for example a hand-written file on a fresh install): callers with a credential that a policy could bind are refused until the file is fixed; administrators connect as usual.
- **A deleted file**: the last revision stays in force and the next policy write recreates the file.

MCPProxy writes the file without ever overwriting an edit it has not read. On macOS and Linux the new file is swapped in atomically; if an editor saved the file at that instant, the editor's file is kept as `policy.yaml.conflict-<UTC time>` and the health state is `conflict_file` until you have looked at it. Elsewhere MCPProxy moves the current file aside first and creates the new one only if nothing appeared meanwhile.

Each revision keeps the document, its source and author. The last 50 are kept in `config.db`.

## Changing the policy from the CLI, REST and agents

Every change is a new revision made against a **base** revision; a write whose base is no longer current is refused and nothing changes. The same change through any door commits the same document and hash.

- **CLI**: `mcpproxy policy show | diff | apply | rule | history | rollback | proposals` ([Policy commands](../cli/policy-commands.md)).
- **REST**: `/api/v1/policy…` ([REST API](../api/rest-api.md#policy)).
- **MCP**: the `policy` tool (`read`, `schema`, `validate`, `diff`, `explain`, `submit`, `proposal_status`), listed for administrators and for agents whose profile has `capabilities.policy: propose`.

Each change is labelled **narrowing** (it can only take access away) or **widening** (anything else, including description and title changes, a changed classification, a removed profile and a moved binding). A widening change from an agent does not take effect: it becomes a **proposal** that an administrator approves (`mcpproxy policy proposals approve <id>`), which applies it on the revision it was made against. This holds for an administrator credential on MCP too, and for the `profiles` tool: its widening writes answer with the proposal instead of changing anything.

```yaml
profiles:
  work:
    capabilities:
      policy: propose   # agents bound to "work" may propose rule changes for "work"
```

A proposer sends per-rule operations on its own profile only, and sees only the effect of its own operations. Every write attempt, applied or not, is a `policy_change` [activity](activity-log.md) row visible to administrators only.

## What happens to mcp_config.json

`profiles` and `anonymous_profile` stay in `mcp_config.json` as a generated copy, marked by a `policy_mirror` block, so that an older MCPProxy binary still enforces them after a downgrade. Do not edit them there: an edit is reported (`mirror_edited`) and rewritten from the policy file. Where the policy holds something the old format cannot express, the copy is narrower, never wider, than the policy.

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
