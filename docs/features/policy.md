---
title: "Policy document"
sidebar_label: "Policy document"
description: "The mcpproxy.policy/v1 document: profiles, rules and bindings in one YAML file. Not yet active: this version can validate a document and preview the migration."
---

# Policy document

:::caution Not yet active
This version does **not** read a policy file. Profiles, tool rules and bindings still come from `mcp_config.json` and the credential records, exactly as described in [Profiles](profiles.md). What you can do today is check a policy document with `mcpproxy policy validate` and preview the document your current configuration converts to with `mcpproxy policy migrate --dry-run`. Neither command writes anything.
:::

The policy document (`mcpproxy.policy/v1`) will hold your [profiles](profiles.md), their tool rules and the bindings that attach a profile to a client, an agent token or anonymous callers, in one YAML file beside `mcp_config.json`. Rules are data with stable ids, so the Web UI, the CLI and agents read and write the same thing.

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

When MCPProxy writes the policy file itself (a later version), it writes it in a canonical form and does not keep comments. Use the `description` field of a profile or a rule for notes that should last.
