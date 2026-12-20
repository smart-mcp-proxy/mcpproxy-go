# REST contract: review settings

All routes are under `/api/v1`. Shapes not listed are unchanged.

## Changed behaviour, same shape

| Route | Change |
|---|---|
| `POST /servers` | The name is checked first (an existing server is refused before anything is written). Then `trust_mode` and `auto_approve_tool_changes` are written to the policy (`review.servers.<name>`) and the server is committed, under one lock; if the commit fails the policy change is reverted. `quarantined` defaults from the mode in force for that name. Response unchanged. |
| `PATCH /servers/{id}` | Same. An empty `trust_mode` still means "unchanged". New: `"trust_mode": null` removes the entry (back to the default). |
| `POST /config/apply`, `PATCH /config` | `quarantine_enabled` and every server's review fields in the body become one policy revision. `changed_fields` lists `review`. |
| `GET /servers`, `GET /servers/{id}` | `trust_mode` is the entry's mode, absent when the server has no entry (never the default). `auto_approve_tool_changes` is no longer returned set once the policy holds review settings. |
| `GET /config` | Unchanged: the desired config. Its review fields are the overlay of the policy in force, so a servers's `trust_mode` there may be the default. Saving it back unchanged changes nothing (the write path takes only differences from the overlay). |
| `GET /servers/{id}/review`, `GET /review` | `trust_mode` is the entry's mode, or `scan` without an entry (today's answer for an unset server). New `settings` object with the real effective setting, filled for administrators only (below). |
| `POST /servers/{id}/rename` | Moves the review entry. `409` with code `review_entry_exists` when the new name has a different entry. |
| `GET /policy`, `PUT /policy`, `/policy/validate`, `/policy/diff`, `/policy/revisions`, `/policy/proposals` | Carry the `review` section; `summary.review` lists the changed cells; labels include review reasons. |

All of the above accept `If-Match` with a policy revision as in Spec 149; a stale base is `409 policy_conflict`.

## New

### `GET /servers/{id}/review/settings` (administrator)

```json
{
  "server": "github",
  "enabled": true,
  "mode": "scan",
  "mode_source": "entry",
  "state": "document",
  "policy_revision": 14,
  "kinds": {
    "changed_tools": {"level": "held", "hold_source": "entry"},
    "new_tools":     {"level": "scan"},
    "new_servers":   {"level": "scan"}
  }
}
```

`404` for an unknown or hidden server; `403` for a caller that is not an administrator.

### `GET /review/settings` (administrator)

The section as stored plus the effective row for servers added later:
`{"enabled", "default_mode", "hold", "servers", "new_server": {...}, "policy_revision", "state"}`.

### `PUT /review/settings/servers/{name}` and `DELETE …` (administrator)

Body `{"mode": "scan", "hold": ["changed_tools"]}`. Answers as `PUT /policy` does: `{"revision", "label", "warnings"}`. `DELETE` removes the entry. These are convenience forms of a policy write; every rule of the policy write path applies.

### `PUT /review/settings` (administrator)

Body `{"enabled", "default_mode", "hold"}`; fields left out are unchanged.

### Item explanation

Review items in `GET /servers/{id}/review` (the server's own admission included), `GET /servers/{id}/tools` approval blocks and activity rows gain, for administrators:

```json
"decided_by": {"kind": "changed_tools", "mode": "scan", "mode_source": "entry",
               "hold_source": "entry", "verdict": "clean", "policy_revision": 14}
```

Absent on records written before this feature.

### `POST /policy/notices/review_migration/dismiss` (administrator)

Clears the one-time migration notice. `GET /policy` `health.notices` lists `{"id": "review_migration", "revision", "backup"}` until then.

## Errors

| Code | HTTP | When |
|---|---|---|
| `review_entry_exists` | 409 | rename onto a name with a different entry |
| `policy_invalid` | 422 | invalid section (path and message as Spec 149) |
| `policy_conflict` | 409 | stale base |
| `forbidden` | 403 | a caller that is not an administrator writes or reads settings |
