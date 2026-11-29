# Contract: `mcpproxy stdio`

```text
mcpproxy stdio [flags]

Bridge an MCP client's stdin/stdout to the running MCPProxy core.

Endpoint (at most one; default /mcp):
      --server <name>       /mcp/s/<name>   (one upstream server)
      --profile <slug>      /mcp/p/<slug>   (a profile)
      --routing <mode>      all | code | call  → /mcp/all, /mcp/code, /mcp/call
      --url <http(s) URL>   explicit MCP URL over TCP (excludes the selectors above)

Credential (optional; at most one of --key / --key-file):
      --key <value>         API key, agent token (mcp_agt_…) or client credential (mcp_cli_…)
      --key-file <path>     read the credential from a file
      env MCPPROXY_STDIO_KEY  used when neither flag is given

Connection:
      --wait <duration>     how long to wait for a core (default 15s; 0 = one sweep of the candidates)
      --tcp-fallback        also try the config's loopback listen address (unauthenticated; only with
                            enable_socket:false or the packaged service; carries no credential)

Inherited: --config, --data-dir, --log-level (default warn; logs go to stderr), --system. Refused (exit 4) and hidden: --log-to-file, --log-dir, --output/-o, --json
```

| Exit code | Meaning |
|---|---|
| 0 | stdin closed or SIGINT/SIGTERM; session ended |
| 1 | no core within `--wait`; core refused `initialize` (401/403/404/…, or a JSON-RPC error) or answered it without a valid initialize result, or refused `notifications/initialized`; handshake timeout; connection lost beyond recovery (incl. a session with a recorded profile when no trusted core is available to restore it); no core found because the only TCP `listen` is not loopback (not discovered, FR-008 message points to `--url`); message over 32 MiB; stdout write error |
| 4 | invalid flag combination, unreadable/empty `--key-file`, `mcp_oat_` credential, with discovery a credential that is not `mcp_agt_…` / `mcp_cli_…`, a `--url` (or http(s) tray endpoint) with userinfo / `apikey` or containing the credential, a `--server` / `--profile` containing the credential, a data dir without its own config while a legacy config exists, a config `data_dir` reference without `--data-dir` / `MCPPROXY_DATA_DIR`, a credential over `http` to a non-loopback host, an explicitly selected config that cannot be read or parsed, a credential with whitespace, control characters, `"` or `\` / a credential made only of digits / (with discovery) a prefixed credential shorter than 16 characters / occurring in the bridge's fixed protocol text, a `--server` name containing `/`, a flag that cannot be parsed |
| 130 / 143 | second SIGINT / SIGTERM during shutdown |

## Wire behaviour

- stdin: one JSON-RPC message per line (`\n` or `\r\n`), ≤32 MiB; blank or whitespace-only lines are ignored.
- stdout: one compact JSON-RPC message per line, `\n`-terminated; nothing else. A frame containing the credential is never rewritten: a response is replaced by the withheld error, a notification is dropped, a server request is answered toward the core with the withheld error and not written. A forced shutdown or a broken stdout may leave the last frame truncated.
- No redirect is followed. Probes by candidate kind: IPC and discovered TCP (`listen`) candidates are probed with `GET /ready` (no credential, 200 = ready); explicit targets (`--url`, http(s) `MCPPROXY_TRAY_ENDPOINT`), loopback or not, are not probed. Discovered TCP carries no credential; the API key is never read. Plain `http` and IPC never use a proxy. Server→client request ids (and core cancellations naming them) are rewritten to `mcpproxy-stdio-s<gen>-<n>` on stdout and restored on the reply; their progress tokens are rewritten to `mcpproxy-stdio-p<gen>-<n>` and restored on the client's progress notifications, which are dropped for an expired or unknown token (FR-001, FR-009). The credential is redacted from every frame and stderr line (FR-005). `server/discover` is answered by the bridge with `-32601`.
- HTTP: `POST <endpoint>` per client message with `Accept: application/json, text/event-stream`, `Content-Type: application/json`, `X-API-Key` (if any), `User-Agent: mcpproxy-stdio/<version>`; after `initialize` also `Mcp-Session-Id`, `MCP-Protocol-Version` and `X-MCPProxy-Instance` (when the core sent one, FR-009c); `GET <endpoint>` (standalone stream, `Accept: text/event-stream`, never `Last-Event-ID`) and `DELETE <endpoint>` at shutdown carry the same session headers.

## Synthesised JSON-RPC errors

| Case | code | message |
|---|---|---|
| the core selected an unsupported protocol version (exit 1) | -32603 | `mcpproxy stdio: the core selected an unsupported protocol version` |
| scoped credential, `initialize` answer without `X-MCPProxy-Instance` (exit 1) | -32603 | `mcpproxy stdio: this MCPProxy cannot enforce a scoped credential; upgrade it` |
| server request with a progress token over 1 KiB (sent to the core) | -32602 | `mcpproxy stdio: progress token too large` |
| client request id starting with `mcpproxy-stdio-` | -32600 | `mcpproxy stdio: request ids starting with mcpproxy-stdio- are reserved` |
| no core within `--wait` | -32603 | `MCPProxy is not running (waited <d>). Open the MCPProxy app or run 'mcpproxy serve'.` |
| status-only 3xx/4xx (not 404/408) from a trusted core, or a non-2xx to the first `initialize` without a matching JSON-RPC error (a matching error is relayed, then exit 1) | -32603 | `MCPProxy refused the request (HTTP <status>): <core text, ≤1 KiB; `(refusal text withheld)` when it contains the credential or a backslash>` |
| the second send after a successful re-open is undelivered too (dial failure, peer/instance check before any byte was written, or a 404 from a trusted core) | -32603 | `MCPProxy restarted while the request was being sent; it was not delivered.` |
| response withheld by redaction (FR-005) | -32603 | `mcpproxy stdio: the response was withheld because it contained the credential` |
| re-open after restart refused | -32603 | the core's refusal, then exit 1 |
| `notifications/initialized` refused or timed out | -32603 | `MCPProxy did not complete the session start: <reason>` (held requests), then exit 1 |
| state change queued behind an uncertain one (FR-009) | -32603 | `MCPProxy may still be applying an earlier change; this change was not sent.` |
| client message containing the credential (FR-005) | -32600 | `mcpproxy stdio: the request contained the credential and was not sent` |
| server→client request beyond 1,024 outstanding (sent to the core, not stdout) | -32603 | `mcpproxy stdio: too many outstanding server requests` |
| ordinary request beyond the held/queued limit (FR-007) | -32603 | `mcpproxy stdio: too many pending requests; retry later` |
| client reply that does not fit the control budget (sent to the core) | -32603 | `mcpproxy stdio: the reply was too large to queue` |
| request reusing an id cancelled after it was sent (this generation) | -32603 | `mcpproxy stdio: this request id was cancelled earlier in this session; use another id` |
| second client `initialize` | -32600 | `mcpproxy stdio: already initialized` |
| request before `initialize` | -32600 | `mcpproxy stdio: send initialize first` |
| `server/discover` | -32601 | `Method not found` |
| connection lost after delivery; any status-only answer from an untrusted target, 408, 5xx, empty / non-matching 2xx (status and text in `data`) | -32603 | `Connection to MCPProxy lost; the request may have been processed.` |
| invalid JSON line | -32700 | `Parse error` (`id: null`) |
| invalid envelope (request id not string/number, ambiguous shape, duplicate member name at any depth, `jsonrpc` ≠ `2.0`) | -32600 | `Invalid Request` (`id: null`) |
| batch array | -32600 | `Batches are not supported` (`id: null`) |
