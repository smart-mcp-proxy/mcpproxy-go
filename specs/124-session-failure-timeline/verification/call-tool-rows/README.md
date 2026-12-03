# One row per call: call_tool_* rows on the session timeline

Live check on a scratch core (port 18763, scratch data dir and HOME), with
`cmd/mcpfixture` upstreams: `tickets` (stdio), `reports` (streamable HTTP,
stopped and started during the run), `search-api` (never reachable) and `crm`
(quarantined). Every call goes through `call_tool_read` / `call_tool_write`
over REST with `X-MCPProxy-Run`:

1. `tickets:echo` with good arguments (success)
2. `tickets:echo` with a number for a string (invalid arguments)
3. `crm:echo` (server quarantined: blocked)
4. `search-api:echo` (server not connected)
5. `reports:echo` (success)
6. `reports:echo` through `call_tool_write` right after its server stopped (transport error)
7. `reports:echo` while it is down (not connected)
8. `reports:echo` after it came back (success)

| File | What it shows |
|------|---------------|
| `before-*.png` | `main` (v0.76.0 code): each dispatched call is two rows, the second one `call_tool_* · built-in tool · <server>` |
| `after-old-*.png` | The same session (written by `main`) after the new build started on the same data dir: the start pass paired its 4 `call_tool_*` rows; one row per call, counts unchanged (8 calls, 5 failures, 1 blocked) |
| `after-new-*.png` | The same scenario recorded by the new build |
| `after-new-details-*.png` | The failed `reports:echo` call expanded: "Called through: call_tool_write", "End to end: 37ms" next to the upstream "Duration: 1ms" |
| `cli-before.txt`, `cli-after.txt` | `mcpproxy activity session <id> --at end` before and after; after, the detail column starts with `via call_tool_x <time>` |

Widths 1440 px and 390 px, light and dark themes (`prefers-color-scheme`).
