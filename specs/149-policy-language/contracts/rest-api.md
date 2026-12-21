# REST contract: `/api/v1/policy`

All routes are under `/api/v1`, authenticated as today. "Admin" = admin API key, socket or server-edition admin (`requireServerOp(auth.ServerOpConfigWrite)`). "Proposer" = a scoped caller whose effective profile sets `capabilities.policy: propose`. A proposer may send only per-rule `ops` on its own effective profile, and every response to it is limited to those ops: it never receives a document-wide diff, another profile's rules or bindings. Every route not marked otherwise is admin-only. Routes are added to `oas/swagger.yaml` with `make swagger`.

Common:

- A write carries the base revision id in `If-Match: "<id>"`. Missing → `428 precondition_required`. Not the head → `409 revision_conflict` with `{"current_revision": N}`.
- Validation failure → `422 policy_invalid` with `{"errors":[{path,code,message}],"warnings":[…]}`.
- A closed gate (`read_only_mode`, `disable_management`) → `403` with the existing messages.
- A write that becomes a proposal → `202` with `{"proposal": {...}}`. An applied write → `200` with `{"revision": {...}, "label": "narrowing|widening"}`.
- Bodies accept `application/json` (`{"document": {...}}`) or `application/yaml` (the raw document). Sample arguments are only ever in a body.

| Method and path | Who | Purpose |
|---|---|---|
| `GET /policy` | admin; proposer and other scoped callers get `view=effective` only | `{revision, document, yaml, health}`. `?view=effective` returns the caller's own profile and the rules FR-022 lets it see. `?revision=N` (admin) returns a kept revision. |
| `GET /policy/schema` | any authenticated caller | JSON Schema of `mcpproxy.policy/v1`. |
| `POST /policy/validate` | admin (document or ops), proposer (ops only) | `{valid, errors, warnings, requires}`. Applies nothing. |
| `POST /policy/diff` | admin (document or ops), proposer (ops only) | Diff of a candidate against the head: `{base_revision, summary, changes, label, guard_changed}`. For a proposer, `changes` lists only the rules named in its ops. |
| `PUT /policy` | admin | Replace the document. |
| `PATCH /policy/rules` | admin; proposer (own profile; narrowing applies, widening → 202) | `{ops:[{op,profile,id,rule}], reason?, decision_id?}`. All ops apply in one revision or one proposal. |
| `GET /policy/rules/{profile}/{id}` | admin; scoped per FR-022 | `{rule, yaml, lines:{start,end}, revision, current: bool}`. `?revision=N`. `404` when the revision is no longer kept (`code: revision_not_kept`). |
| `GET /policy/revisions` | admin | Newest first, without bodies. |
| `GET /policy/revisions/{id}` | admin | One revision with document. |
| `GET /policy/revisions/{id}/diff` | admin | Diff against its base. When the base is no longer kept: `{base_kept: false}` and the summary stored with the revision. |
| `POST /policy/rollback` | admin | `{to: N}` with `If-Match`. Makes a new revision with source `rollback`. |
| `POST /policy/explain` | admin; scoped callers for their own identity and visible tools, no candidate | `{subject, tool, arguments?, document?}` → `{decision, step, reason, rule, other_matching_rules, revision}`. No side effects. |
| `POST /policy/suggest` | admin; proposer for its own refusals | `{decision_id}` → `Suggestion` (data-model §7). Uniform `404` for a row that is not the caller's, not visible, or not refused by a rule. |
| `GET /policy/proposals` | admin; proposer sees its own | `?state=`. |
| `GET /policy/proposals/{id}` | admin; proposer its own | With diff. |
| `POST /policy/proposals/{id}/approve` | admin | `If-Match` = current head; must equal the proposal's base, else `409 proposal_stale`. |
| `POST /policy/proposals/{id}/reject` | admin | `{reason?}`. |
| `POST /policy/proposals/{id}/rebase` | admin | Per-rule proposals only; re-applies the ops to the head and re-validates. |
| `POST /policy/migrate` | admin | `{dry_run: true}` returns the document the migration would write. Without `dry_run` it runs the first-start migration when it has not run. |

## Existing routes (FR-038)

`/profiles*`, `/clients/{client}/binding`, `/clients/bulk-assign`, `POST /tokens` with a profile, `POST /connect/{client}` with a profile, the `anonymous_profile` config patch, `/access/explain`, `/access/suggest`: request and response shapes unchanged. Each write goes through the policy funnel as a patch of that profile or binding against the head and makes one revision. They accept an optional `If-Match` and then behave as above. Their responses gain a `policy_revision` field.

## Activity

- `GET /activity` gains filters `rule_id`, `policy_revision`, and type `policy_change`.
- A `policy_decision` row has `policy_rule` (data-model §5) and `decision_id` = the row id. For a scoped caller that may not see the rule, `policy_rule` is absent, `block_reason` and the reason metadata are `blocked_by_policy`, and the `rule_id` / `policy_revision` filters never match the row (so counts and SSE reveal nothing).
- Export (JSON Lines and CSV) gets columns `rule_id`, `rule_effect`, `decision_step`, `policy_revision`.
- SSE: `policy.changed` (`{revision, source, label}`) and `policy.proposal` (`{id, state}`), admin sessions only.

## Refusal shape (MCP tool result and REST replay)

```json
{
  "error": "blocked_by_policy",
  "reason": "requirement_failed",
  "rule": {"id": "fs-stays-in-workspace", "effect": "require", "argument": "path", "matcher": "path_prefix"},
  "policy_revision": 42,
  "decision_id": "act_01JF…",
  "retry_after_seconds": 12
}
```

`retry_after_seconds` only for `rate_limited`. `server_scope: "all_servers"` only when the server was in reach through the profile's all-servers scope (`servers: ["*"]`, #2315). The human-readable text follows `specs/108-profiles-v3/contracts/refusals.md` and never names the profile.

## Health

`GET /status` and `mcpproxy doctor` gain `policy: {state: ok|invalid_file|conflict_file|mirror_edited|no_policy, revision, error?, path?}`.
