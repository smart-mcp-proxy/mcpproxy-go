# Elicitation compatibility (Spec 149, slice 7a, T137–T139; updated for slice 7b)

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

## Runs of 2026-12-16 and 2026-12-17 (interactive, a person at the keyboard)

Probe: a raw stdio MCP server that answers in one of two forms, `legacy` (protocol 2025-06-18 / 2025-11-25: the server sends `elicitation/create`) or `mrtr` (protocol 2026-07-28: the tool returns `resultType: input_required` with `inputRequests`, and the client retries `tools/call` with `inputResponses`). `cmd/elicitation-compat --form input_required` now serves the second form too. The terminal was driven through a private tmux server with real key presses; only per-run flags were used and no client's saved configuration was changed.

| Client | Version | Mode | Form | Prompt shown to a person | Answered without a person | Decline / cancel / timeout |
|---|---|---|---|---|---|---|
| Codex CLI | 0.178.0 | interactive, `-a on-request` | both | yes: server, message, tool, arguments, rule; `approve` starts false | no | decline (F6) and cancel (Esc) arrive as such; left alone, still waiting after 2.5 min |
| Codex CLI | 0.178.0 | interactive, `approvals_reviewer="auto_review"` | mrtr | yes, still shown to the person | no | – |
| Codex CLI | 0.178.0 | interactive, `-a never` | mrtr | no | declined at once (never approved) | – |
| Codex CLI | 0.178.0 | `codex exec` | both | no | cancelled at once (never approved) | – |
| Claude Code | 2.1.318 | interactive | both | yes: server, message, tool, arguments, rule; the box starts unticked | no | Decline and Esc (cancel) arrive as such; left alone, still waiting after 2.5 min |
| Claude Code | 2.1.318 | interactive, auto permission mode | mrtr | yes, still shown to the person | no | – |
| Claude Code | 2.1.318 | `claude -p` | mrtr | no | cancelled at once (never approved) | – |
| Cursor CLI | 2026.12.15 | interactive and `-p --force` | legacy | **no**: declined in 8 ms | no (declines) | declares `elicitation.form`, speaks 2025-11-25, reports itself as `Cursor` 1.0.0 |

Why the 2026-12-14 run saw only `cancel`: Codex answers a server-initiated `elicitation/create` on a 2026-07-28 session with `cancel` at once, interactive too. `WithLegacyServerInitiatedRequests()` therefore does not work for Codex; slice 7b returns `input_required` to 2026-07-28 sessions and sends `elicitation/create` to older ones.

Not run (T138): Claude Desktop 19.28495.1, VS Code 1.150.0 with Copilot, Grok Build (the renamed Cursor app) 3.35.4 — each needs a person in a GUI; Windsurf — not installed; Gemini CLI 0.60.0 — no working model login (declares no elicitation at `initialize`); opencode 1.18.29 — declares no elicitation.

## Supported-client list (T139), derived from the rows above

A client is supported only when a run showed a prompt reaches a person and the model cannot answer it. Maintainer decision 2026-12-17: ship `ask` with the clients that passed; every other client is unsupported until a run shows otherwise.

| Client | Status | Basis |
|---|---|---|
| Claude Code 2.1.318 (`claude-code`) | **Supported** (default list) | Prompt reaches a person in both forms; never approved without one; `-p` cancels (refused, never approved) |
| Codex CLI 0.178.0 (`codex`) | **Supported** (default list) | Prompt reaches a person in both forms; never approved without one; `exec` and `-a never` cancel or decline |
| Cursor CLI 2026.12.15 | Unsupported | Declares elicitation but declines without a prompt |
| opencode 1.18.29, Gemini CLI 0.60.0 | Unsupported | No elicitation capability |
| Claude Desktop, Cursor / Grok Build app, VS Code + Copilot, Windsurf | Unsupported (not run) | Not tested |

**Default `policy_ask_clients`: `["claude-code", "codex"]`.** The list matches the connect client id of the credential the session signed in with (Spec 108 client credential or Spec 132 browser login), never the client's self-reported name. An operator may add a client with `policy_ask_clients` after their own run.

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
