# Quickstart: verifying Spec 149 by hand

Use a scratch core so the real one is untouched (see `docs/development/` isolated-dev notes): a high port and a scratch data directory.

```bash
go build -o mcpproxy ./cmd/mcpproxy
./mcpproxy serve --config /tmp/p149/mcp_config.json --data-dir /tmp/p149 --listen 127.0.0.1:18149
```

**Every CLI command below must target the scratch core**, or it will find the socket of your normal installation and change that one. Define once and use it everywhere:

```bash
unset MCPPROXY_TRAY_ENDPOINT   # the CLI honours it before the data directory
P="./mcpproxy --config /tmp/p149/mcp_config.json --data-dir /tmp/p149"
$P policy show | head -1   # must print the scratch revision
```

## Slice 1–2: migration and equivalence

1. Start once with a config that has Spec 108 profiles, a pinned token and `anonymous_profile`.
2. `ls /tmp/p149` shows `policy.yaml` and a `mcp_config.json.pre-policy.<time>.bak`.
3. `$P policy show` lists the same profiles and bindings; `policy history` shows revision 1, source `migration`.
4. `go test ./internal/policy/... -run Equivalence` and the Spec 108 matrix tests pass unchanged.
5. Break the file by hand: `policy show` still works, `doctor` reports `invalid_file`, calls are decided by revision 1.

## Slice 3: submit and update

```bash
$P policy show > /tmp/p.yaml        # edit: add a deny rule
$P policy validate /tmp/p.yaml
$P policy diff /tmp/p.yaml          # label: narrowing
$P policy apply /tmp/p.yaml --yes   # revision 2
$P policy rollback 1 --yes          # revision 3, content of 1
$P activity list --type policy_change
```

With a scoped token whose profile has `capabilities.policy: propose`: a `deny` rule on its own profile through the MCP `policy` tool applies; an `allow` rule returns a proposal; adding a server is refused. `$P policy proposals approve <id>` applies the proposal.

## Slice 4: argument rules and fixes

1. Add `no-force-push` and `fs-stays-in-workspace` from the spec.
2. Call the fixture tools through `call_tool_write`, the direct surface, `/mcp/s/<server>`, `code_execution` and REST replay; each refuses the bad call with the same `rule.id` and `policy_revision`.
3. `$P policy explain --subject token:ci-bot --tool github:push --args '{"force":true}'` names the same rule.
4. `$P policy suggest --from <decision-id>` lists candidates; `--apply 1` makes the call pass.
5. Decision budget (FR-016, CI-independent): `MCPPROXY_POLICY_BUDGET=1 go test ./internal/policy -run TestDecideCall_LatencyBudget -v` checks the 200-rule percentile budget on this machine.

## Slice 5: Web UI

Run the Playwright sweep of `docs/development/web-ui-verification.md`. By hand: Profiles → a profile → Rules; add one rule of each effect this build accepts (`limit` and `ask` appear after slices 6 and 7); Save shows the diff; Activity → a blocked row shows the rule source and "Fix this".

## Slice 6–7

- `limit`: six destructive calls in a minute, the sixth is refused with `retry_after_seconds`.
- `ask`: run the compatibility tool against each client first and record the table in `elicitation-compat.md`; then the fixture-client end-to-end test.
