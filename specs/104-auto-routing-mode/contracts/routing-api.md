# Contract: `auto_routing` on `GET /api/v1/routing` (slice 1)

Present only when `/mcp` serves `routing_mode: "auto"` **and** the caller is an
administrator. Absent for agent tokens and in every fixed mode.

```json
{
  "routing_mode": "auto",
  "auto_routing": {
    "applied": false,
    "budget_tokens": 12000,
    "state": "decided",
    "latest": [ { "rung": "direct_full", "reason": "fitted", "...": "see data-model.md" } ],
    "recent": [ ]
  }
}
```

- `applied`: whether sessions are served the chosen rung. `false` in slice 1.
- `state`: `no_session_evaluated` until a session initializes on `/mcp`, then `decided`.
- `latest`: one record per scope, most recently bound first.
- `recent`: fresh verdicts, newest first, at most 20.
- `available_modes` does not list `auto` until the UIs can render it (slice 4).

No record contains a tool name, a server name, a description or a schema.
