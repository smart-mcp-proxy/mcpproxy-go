# REST contract: upstream instructions (administrator only)

Agent tokens get 403 before any runtime call on every door below. A server outside the token's reach is answered 404 first, like an absent one, so the 403 does not tell whether a name exists.

## GET /api/v1/servers/{id}/instructions

200:
```json
{
  "server": "weather",
  "incarnation": 7,
  "status": "changed",
  "blocked": false,
  "approved": { "text": "…", "hash": "in1-…", "approved_at": "…", "approved_by": "baseline" },
  "previous_approved": { "text": "…", "hash": "in1-…", "approved_at": "…", "approved_by": "scan" },
  "approved_history": [ { "hash": "in1-…", "text": "…", "approved_at": "…", "approved_by": "scan" } ],
  "current":  { "text": "…", "hash": "in1-…", "bytes": 412 },
  "unusable_reason": null,
  "operator_review_required": false,
  "scan": { "hash": "in1-…", "bundle_digest": "…", "verdict": "clean", "complete": true, "signals": [], "findings": [] },
  "served_check": { "hash": "in1-…", "bundle_digest": "…", "verdict": "clean", "complete": true },
  "served": true
}
```
`served` says whether agents receive the approved copy now. 404 when the server does not exist; `status: "off"` whenever `upstream_instructions` is `off` (with the dormant record, if any); otherwise `status: "none"` only before the server's first handshake with capture enabled; a handshake without instructions creates an `absent` record. `previous_approved` is the copy the last approval replaced (the before-state of an automatic approval) and `approved_history` lists up to 11 recent approved copies with their hashes, approver and time.

## POST /api/v1/servers/{id}/instructions/approve

Body: `{"expected_hash": "in1-…", "expected_incarnation": 7}` (`expected_hash` required).
Checked in this order:
1. 409 `{"error_code": "server_replaced"}` on incarnation mismatch
2. 422 `{"error_code": "instructions_unusable"}` for `unusable` / `absent` / `none` / `off` (`checking` is approvable: a hash-bound operator decision does not wait for the scan)
3. 409 `{"error_code": "review_out_of_date", "stale": {"instructions": "changed"}}` when `expected_hash` ≠ current hash (the newest handshake text, FR-012)
4. 200 `{"success": true, "status": "approved"}`

## POST /api/v1/servers/{id}/instructions/block · /unblock

Body: `{"expected_incarnation": 7}` (optional). 200 / 409 `server_replaced`.

## POST /api/v1/servers/{id}/security/approve (extended)

New optional field `expected_instructions_hash`. Semantics: spec FR-009. Response adds `instructions_pending: bool` and `instructions_off: bool`; while `upstream_instructions` is `off` the field is ignored and the dormant record is never written. 409 `stale` gains `instructions: "changed"`.

## Server payloads

`GET /api/v1/servers` (the server list; there is no single-server GET) gains `instructions_status` (`none|checking|pending|approved|changed|unusable|absent|blocked|off`) for administrators only.

## SSE

`instructions.changed` `{ "server": "weather", "status": "changed" }` on any change of status, current hash, blocked, served state or evidence; not delivered to scoped callers. `instructions_review` attention items are filtered out of the attention list and `attention.changed` for scoped callers.
