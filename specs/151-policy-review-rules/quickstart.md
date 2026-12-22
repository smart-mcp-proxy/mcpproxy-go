# Quickstart: verifying review rules in the policy document

Use a scratch data directory and a high port; never the real `~/.mcpproxy` or port 8080.

```bash
D=$(mktemp -d); P=18151
go build -o ./mcpproxy ./cmd/mcpproxy
export MCPPROXY_LISTEN=127.0.0.1:$P
M() { ./mcpproxy "$@" --data-dir "$D"; }   # every command below goes to the scratch instance
```

Every `./mcpproxy …` command below is run as `M …`, so none can reach the regular instance.

## 1. Migration keeps behaviour

1. Write `$D/mcp_config.json` with three servers: `a` with `trust_mode: manual`, `b` with nothing, `c` with `auto_approve_tool_changes: true`.
2. `./mcpproxy serve --data-dir $D --listen 127.0.0.1:$P`
3. `./mcpproxy policy show` → `review.servers` has `a: {mode: manual}` and `c: {mode: auto}`; no entry for `b`; `requires` lists `review`.
4. `./mcpproxy policy history` → one revision with source `migration`.
5. `ls $D/*.pre-policy.*.bak` → the backup exists.
6. Restart: no new revision.
7. An install with no review field set: no `review` section, no revision.

## 2. Settings as policy

1. Edit `$D/policy.yaml`: set `b` to `{mode: manual}` and save. `policy history` shows a new revision by `file`, labelled stricter.
2. `./mcpproxy review settings set b --mode scan` → the diff is shown with the label "looser"; after confirming, a new revision.
3. `./mcpproxy policy rollback --to <previous>` → `b` is `manual` again.
4. Write `mode: sometimes` → the file is rejected, the last revision stays in force, `doctor` names the field.

## 3. An agent cannot loosen review

With the API key in an MCP client:

1. `upstream_servers patch {name: "a", trust_mode: "auto"}` → the result says a proposal was created; `review settings a` still shows `manual`.
2. `./mcpproxy policy proposals` lists it; `approve` applies it.
3. `upstream_servers patch {name: "c", trust_mode: "manual"}` → applied at once.
4. `upstream_servers add {name: "n", url: …, trust_mode: "auto"}` → added quarantined, with a proposal.
5. With a scoped agent token: any of the above → refused, no proposal.

## 4. Old doors

1. Web UI server page: change the trust mode; `policy show` has the entry.
2. Hand-edit `trust_mode` of `a` in `mcp_config.json` → no effect; `doctor` reports `mirror_edited`; the file is rewritten.
3. `./mcpproxy upstream rename a a2` → the entry is under `a2`.

## 5. Kind holds

1. `review settings set github --mode scan --hold changed_tools`.
2. Change one tool's description on the fixture server (clean scan) → held, reason `policy_hold`.
3. Add a new clean tool → admitted as today.
4. `review explain github --tool <changed>` → kind `changed_tools`, mode `scan` from the entry, held by the entry, revision *n*.

## 6. Downgrade

`go test ./internal/runtime -run TestReviewDowngrade` runs the previous release binaries against migrated data directories with Docker pointed at a dead socket, and compares every hold-or-admit decision.

## 7. Suites

```bash
go test -race ./internal/policy/... ./internal/runtime/... ./internal/config/...
go test -race -tags server -timeout 20m -skip "E2E|Binary|MCPProtocol|TestInfoEndpoint|TestGracefulShutdownNoPanic|TestSocketInfoEndpoint" ./internal/server/... ./internal/httpapi/... ./internal/storage/...
./scripts/test-api-e2e.sh
(cd frontend && npx vitest run)
```
