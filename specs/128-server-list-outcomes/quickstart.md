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
