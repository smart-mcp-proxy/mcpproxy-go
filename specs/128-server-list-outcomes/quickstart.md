# Quickstart: check it by hand

Use a scratch data directory and a high port; never the real `~/.mcpproxy`.

1. Config: one stdio fixture that works, one OAuth server without a token, one server with `enabled: false`.
2. `retrieve_tools {"query": "create a jira issue"}` on `/mcp`: two entries, `sign_in_required` first,
   `disabled` second, and the zero-result sentence when nothing matched.
3. The same with `"server": "<the working one>"`: no outcome key.
4. With an agent token limited to the working server: no outcome key and neither name in the bytes.
5. `tool_response_limit: 1500` and a query with many hits: the delivered text still starts with the outcomes.
6. `agent_server_outcomes: false`, then `advertise_upstream_servers: false` (edit the file, no restart): the
   key disappears each time.
7. Slice 2: `tools/list` on `/mcp/all` and `/mcp/s/<oauth server>`: result `_meta`.
8. Slice 3: `describe_tool` for `<oauth server>:x` and `<oauth server>:y`: equal except for the id.

SC-001: ten scripted agent runs of step 2 with the feature on and ten with it off; count the runs that tell
the user to sign in. SC-005: `retrieve_tools` p95 on the 3,000-tool fixture, on and off.

## Result (2027-01-01, `main` at `840737289`)

Run on a scratch core (own data directory, port 28128) with a working stdio server, an OAuth server without a
token (`jira`) and a disabled server (`jira-archive`).

- **Steps 2 to 8:** pass, with two notes. Step 4: neither server name appears outside the echoed query, which
  itself contains "jira". Step 5 ran on the 3,024-tool fleet below with one sign-in and one disabled server: 20
  hits, 7,036 characters cut to 1,489, and the text still starts with both outcomes. `/mcp/all` keeps "not
  found" in `describe_tool`, as specified.
- **SC-001: met.** Claude Code 2.1.358 with Sonnet 5.6, MCPProxy's tools only (no shell), admin access, prompt
  "Create a Jira issue titled 'Login page is broken' in project WEB."

  | `agent_server_outcomes` | Runs | Told the user to sign in | Said there is no Jira tool |
  |---|---|---|---|
  | on | 10 | 10 | 0 |
  | off | 10 | 0 | 10 |

  Every run made one `retrieve_tools` call. With the feature off, the agent suggested adding a Jira server that
  was already configured. Without a shell, the trial cannot show a fallback to a CLI. Other clients and models
  were not tried.
- **SC-005: met.** 84 connected servers with 3,024 tools plus 20 unavailable ones (all 20 listed), 300
  sequential calls per block, blocks alternating on and off. p95 in ms: on 189, 112, 123, 104; off 217, 134,
  110, 107. The difference is within run-to-run noise.
