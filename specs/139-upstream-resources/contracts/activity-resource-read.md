# Contract: `resource_read` activity row

- Type string: `resource_read` (REST `?type=resource_read`, CLI `mcpproxy activity list --type resource_read`, SSE `activity` events, Web UI filter "Resource read").
- One row per read that passes the read gate, on every surface. A read the gate refuses records none (as an unknown address records none). On a failure, `content_bytes`, `content_count` and `mime_types` are absent: nothing was measured.
- The response is recorded as decoded values: text items as text, text blobs as their decoded text, binary blobs as their size only.
- Fields: see [data-model.md](../data-model.md#activity-row-resource_read).
- Visibility: as `prompt_get` — administrators see all; scoped callers see rows of servers in their reach.
- Not an attempt for work-session counters (`storage.AttemptRoleOf` returns the zero role).
- A blocked read also emits one `policy_decision` row with the same `request_id`.
