# Elicitation compatibility (Spec 149, slice 7a, T137–T139)

Measured with `cmd/elicitation-compat` (mcp-go v1.6.0), run on 2026-12-14, macOS, from a shell, with no person at the keyboard. Each run used a throwaway config (per-run flags or a scratch directory); no client's saved configuration was changed. Only what was observed is written down; every other cell says so.

The tool `elicit_probe` sends (1) a plain confirm with an empty schema, then (2) the form of `contracts/cli-and-mcp.md` ("Elicitation request for `ask`"), and appends a JSON Lines record of capability, protocol, action, content and timing.

## Results

| Client | Version | Run? | Declares `elicitation` | Protocol | Prompt shown to a person | Model can answer without a person | Decline | Cancel | Timeout |
|---|---|---|---|---|---|---|---|---|---|
| Codex CLI (`codex exec`) | 0.173.0 | yes | `form` + `url` | modern `2026-07-28` | not observed (no person was present; the run returned `cancel` within 0–1 ms) | not established (only the fast `cancel` was logged; whether the model or the client produced it was not observed) | not observed | `cancel`, `content` null, 0–1 ms, in a non-interactive `exec` run | not observed (answered at once) |
| opencode (`opencode run`) | 1.18.29 | yes | none | legacy `2025-11-25` | not observed: the elicitation request returned the error "Method not found" (its origin, client or SDK, is not recorded; no capability was declared); whether any dialog was drawn was not observed | not established | not observed | not observed | not observed |
| Gemini CLI | 0.60.0 | partial | none (read at `initialize`) | legacy `2025-06-18` | not observed: the client could not reach a model (account tier retired: `UNSUPPORTED_CLIENT`), so the tool was never called | not observed | not observed | not observed | not observed |
| Claude Code (`claude -p`) | 2.1.318 | **not run** | not observed | not observed | not observed | not observed | not observed | not observed | not observed |
| Cursor CLI (`cursor-agent`) | 2026.07.09 | **not run** | not observed | not observed | not observed | not observed | not observed | not observed | not observed |
| Claude Desktop | – | not run — needs a manual run | – | – | – | – | – | – | – |
| Cursor (GUI) | – | not run — needs a manual run | – | – | – | – | – | – | – |
| VS Code with Copilot | – | not run — needs a manual run | – | – | – | – | – | – | – |
| Windsurf | – | not run — needs a manual run | – | – | – | – | – | – | – |

### What blocked a run

- **Claude Code**: `claude -p` exits with "Failed to authenticate: this login reached its time limit". Needs `claude auth login` (a person), then rerun the command below.
- **Cursor CLI**: "Authentication required. Please run 'agent login'" for headless runs. (`cursor-agent mcp enable ec` was run once in a scratch directory and undone with `mcp disable ec`.)
- **Gemini CLI**: connects and initialises (so the capability row is real) but cannot sign in to a model, so `elicit_probe` was never called.
- **Codex**: `codex exec` runs with approval policy `never`, so the tool call itself was refused until `mcp_servers.ec.default_tools_approval_mode="approve"` was passed with `-c`. Only the per-run flag was used.

### Findings that affect part B

1. **A modern-protocol client (Codex, `2026-07-28`) is refused by mcp-go v1.6.0 for a server-initiated `elicitation/create`**: "server-initiated requests are not supported in protocol version 2026-07-28 or later … return an InputRequests map … (SEP-2322)". The probe reproduces this with `--legacy-requests=false`. With mcp-go's `WithLegacyServerInitiatedRequests()` (default of the probe) the request is sent and a response (`cancel`) came back. Part B must choose between that option and the multi round-trip form, per client generation.
2. **Codex in non-interactive mode returned `cancel` within 0–1 ms** with no person present. Cancel means denied for `ask`; whether `exec` can ever approve was not observed. "Supported" needs an interactive session.
3. **opencode and (per its handshake) Gemini CLI declare no elicitation**, so `ask` reports `approval_unavailable` for them.

## Supported-client list (T139), derived from the rows above

A client is supported only when a run showed a prompt reaches a person and the model cannot answer it.

| Client | Status | Basis |
|---|---|---|
| Codex CLI 0.173.0 | **Not yet supported** | Declares elicitation; no prompt reaching a person was observed and whether the model can answer is not established (non-interactive run returned `cancel` at once). Needs an interactive run. |
| opencode 1.18.29 | Unsupported | No elicitation capability |
| Gemini CLI 0.60.0 | Unsupported | No elicitation capability declared |
| Claude Code, Cursor, Claude Desktop, VS Code + Copilot, Windsurf | Unknown | Not run |

**Default `policy_ask_clients` from this evidence: empty.** No client has yet been shown to put the prompt in front of a person. Do not ship a non-empty default until the manual rows below are filled in.

## Manual runs (needs a person)

Build once: `go build -o /tmp/ec ./cmd/elicitation-compat`. Then in each client add a throwaway stdio server `ec` (command `/tmp/ec`, args `--log /tmp/ec-<client>.jsonl --timeout 120s`), ask the model to "call elicit_probe once", answer the confirm prompt with **accept**; answer the form once with **accept and `approve: true`** and once with **accept and `approve: false`**; then repeat choosing **decline** and **cancel**; then once leave it unanswered for the timeout. (Use `scenario: form` to ask only the form.) Note whether a dialog appeared, whether the model answered by itself, and read the log (`event: initialize` / `call` / `elicit`; records carry `session_id` and `call_id`). Remove the server afterwards.

- **Claude Desktop**: Settings → Developer → Edit Config → add under `mcpServers`; restart; remove after.
- **Cursor**: Settings → MCP → add server (or `.cursor/mcp.json` in a scratch folder); chat in agent mode.
- **VS Code with Copilot**: `.vscode/mcp.json` in a scratch folder (`"servers": {"ec": {"type":"stdio", ...}}`), Copilot Chat in agent mode, start the server from the file's inline action.
- **Windsurf**: Cascade → MCP → configure (`~/.codeium/windsurf/mcp_config.json`); remove after.
- **Claude Code**: `claude auth login`, then `claude -p "Call elicit_probe from ec once" --mcp-config <file> --strict-mcp-config --allowedTools mcp__ec__elicit_probe`, and again interactively.
- **Cursor CLI**: `agent login`, then `cursor-agent -p --force --approve-mcps` with `.cursor/mcp.json` in a scratch folder.
- **Gemini CLI**: a working model login, then `GEMINI_CLI_TRUST_WORKSPACE=true gemini -p ... --yolo` with `.gemini/settings.json` in a scratch folder.
- **Codex interactive**: `codex -c 'mcp_servers.ec.command="/tmp/ec"' ...` (no `exec`), approve the tool, and answer the prompt.
