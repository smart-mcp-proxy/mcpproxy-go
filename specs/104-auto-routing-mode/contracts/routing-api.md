# Contract: `auto_routing` on the REST API (slices 1 to 3)

Present only when `/mcp` serves `routing_mode: "auto"`.

`GET /api/v1/routing`:

```json
{
  "routing_mode": "auto",
  "auto_routing": {
    "applied": true,
    "budget_tokens": 12000,
    "state": "decided",
    "decision": { "rung": "direct_full", "reason": "fitted", "...": "see data-model.md" },
    "other_scopes": 1,
    "latest": [ ],
    "recent": [ ]
  }
}
```

| State | `decision` |
|---|---|
| `no_session_evaluated` | none |
| `decided` | the unscoped record |
| a fallback reason | the unscoped record, which is that fallback |
| `no_unscoped_verdict` | the most recent scoped record |
| `no_retained_verdict` | the expired unscoped record, `historical: true` |
| `no_current_authorized_verdict` | none (agent tokens only) |

- `latest`, `recent`, `other_scopes` and `overridden_by_environment` are for
  administrators. An agent token gets the record of its present authorization
  or `no_current_authorized_verdict`, whatever other sessions exist.
- `latest`: one record per scope, most recently bound first.
- `recent`: fresh verdicts, newest first, at most 20.
- `available_modes` does not list `auto` until the UIs can render it (slice 4).

`GET /api/v1/status` has `{state, rung, reason, historical?}` by the same rules,
and the whole `decision` in `no_unscoped_verdict`. `GET /api/v1/sessions{,/{id}}`
has `{rung, reason, revision}` on live bound sessions. Config writes answer with
`overridden_by_environment: {"context_budget_tokens": <effective>}`.

No record contains a tool name, a server name, a description or a schema.
