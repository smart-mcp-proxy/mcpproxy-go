# CLI and MCP contracts

## CLI: `mcpproxy policy`

Every command calls REST (socket first, as other commands) except `policy validate <file>` and `policy migrate --dry-run`, which also work offline with no core running. All support `-o table|json|yaml` and `--help-json`.

**Base revision**: `policy show` prints `# revision: N` as the first line of its YAML. `policy apply` and `policy diff` use that line as the base; without it they need `--base N`, or `--base head` to say explicitly "whatever is current". `rule add|set|rm` read the head and send it (the change is one rule, made now). `suggest --apply` sends the base the suggestion was verified against.

| Command | Does |
|---|---|
| `policy show [--effective] [--revision N]` | Prints the document (YAML by default). |
| `policy validate <file\|->` | Exit 0 valid, 4 invalid; prints errors with paths. |
| `policy diff <file\|->` | Diff against the head, with the narrowing / widening label. |
| `policy apply <file\|-> [--base N\|head] [--yes]` | Shows the diff, asks unless `--yes`, replaces the document. Prints the revision, or the proposal id. |
| `policy rule add <profile> <file\|-->` / `rule set <profile> <id> <file\|->` / `rule rm <profile> <id>` | Per-rule patch. Flags for the common case: `--effect`, `--tools`, `--arg 'path=kind:value'` (repeatable), `--when`, `--limit-per-minute`. |
| `policy rule show <profile> <id> [--revision N]` | Rule source with line numbers. |
| `policy explain --subject <kind:name> --tool <server:tool> [--args <json\|@file>] [--candidate <file>]` | Decision, step, rule. |
| `policy suggest --from <decision-id> [--apply N]` | Lists candidates; `--apply N` submits candidate N. |
| `policy history [-n 20]` / `policy rollback <revision> [--yes]` | Revisions. |
| `policy proposals [list\|show <id>\|approve <id>\|reject <id>\|rebase <id>]` | Proposals. |
| `policy migrate [--dry-run]` | Prints or runs the migration. |

`mcpproxy profile …`, `token create --profile`, `client set-profile|lock|unlock`, `connect --profile`: unchanged; each prints the new policy revision. `mcpproxy activity list` gains `--type policy_change`, `--rule <id>`, `--policy-revision N`. `mcpproxy doctor` reports the policy health state.

Exit codes follow the project table: 4 for an invalid document, 1 for a conflict (message names the current revision).

## MCP tool: `policy`

One tool, `operation` argument. Visible to administrators and to sessions whose effective profile sets `capabilities.policy: propose`; other sessions do not see it. Mutating operations are refused when `read_only_mode` or `disable_management` is set, with the messages the `profiles` tool uses.

| Operation | Arguments | Result |
|---|---|---|
| `read` | `view?: effective\|full` (`full` admin only) | document, revision |
| `schema` | — | JSON Schema |
| `validate` | `ops`; `document` (admin only) | errors, warnings |
| `diff` | `ops`; `document` (admin only) | diff limited to the caller's ops, label |
| `explain` | `tool`, `arguments?`, `subject?` (admin only), `document?` (admin only) | decision |
| `suggest` | `decision_id` | candidates |
| `submit` | `base_revision`, and `ops` (scoped callers: own effective profile only) or `document` (admin only); `reason?`, `decision_id?` | `{applied: revision}` or `{proposal: id}` |
| `proposal_status` | `id?` | own proposals |

**Every `submit` through MCP is classified**: narrowing applies, widening becomes a proposal, also for an administrator credential (FR-032). The tool description says so, so an agent tells its user to approve in the Web UI or with `mcpproxy policy proposals approve`.

## MCP tool: `profiles` (changed)

Mutating operations (`create`, `update`, `delete`, `rename`, `assign`, `classify`) are classified the same way. A widening one returns `{proposal: id}` and changes nothing. This is the one contract change to an existing door; `specs/108-profiles-v3/contracts/mcp-tools.md` gets a note pointing here.

## Elicitation request for `ask` (slice 7)

```json
{
  "message": "mcpproxy policy: approve this call?\nTool: stripe:create_refund\nArguments: {\"amount\": 900, \"currency\": \"usd\"}\nRule: large-refunds-need-a-human",
  "requestedSchema": {
    "type": "object",
    "properties": {"approve": {"type": "boolean", "title": "Approve this call", "default": false}},
    "required": ["approve"]
  }
}
```

Dispatch only when the action is `accept` and `approve` is `true`. The person must see the whole call: when the rendered arguments are longer than 4 KiB the prompt is not sent and the call is refused with `approval_unavailable`.
