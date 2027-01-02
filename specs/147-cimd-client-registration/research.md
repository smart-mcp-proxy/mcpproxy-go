# Research: Client ID Metadata Documents (Spec 147)

All pages and documents were read or fetched on **2026-12-06**. "Verified" means read on a primary page or fetched live; everything else is marked.

## R1 — The IETF draft

`draft-ietf-oauth-client-id-metadata-document-03`, dated 2 November 2026, expires 6 May 2027 (Parecki, Smith). <https://www.ietf.org/archive/id/draft-ietf-oauth-client-id-metadata-document-03.txt>. It is the latest revision on the datatracker (-04 does not exist). Verified.

Rules this spec relies on:

| § | Rule |
|---|---|
| 3 | The identifier URL: `https`; no userinfo; a path other than `/`; no dot segments; no fragment; SHOULD NOT have a query; MAY have a port. Compared as simple strings; the server MUST NOT normalise. |
| 4 | The document MUST contain `client_id` equal to the URL it was fetched from (simple string comparison). Served with `200`. |
| 4.1 | No `client_secret`, no shared-secret authentication method. |
| 4.2 | Return addresses are those in the document; exact match, with the loopback port exception of RFC 9700. |
| 4.4 | `client_uri`, `logo_uri`, `policy_uri`, `tos_uri` are informative; `redirect_uris`, `jwks_uri` are functional. A server may restrict functional URIs. |
| 5 | Neither auth property present → method `none`; the RFC 7591 default MUST NOT be applied. Server picks a method it supports from `token_endpoint_auth_methods_supported`; none in common → `invalid_client`. A public client that sends client authentication → `invalid_client`. |
| 6 | Server MUST NOT follow redirects when fetching; SHOULD send `Accept: application/json`; filters `grant_types` / `response_types` to what it supports, empty → `invalid_client`. |
| 6.1 | On a fetch or validation failure the server MUST NOT redirect the browser to the client. Transient failures should not invalidate earlier trust. |
| 6.2 | SHOULD respect cache headers, with a maximum and a minimum of the server's own; MUST NOT cache errors or invalid documents; MAY rate-limit fetches below what the headers ask. |
| 7 | The authorization response MUST include `iss` (RFC 9207). |
| 8 | Metadata member `client_id_metadata_document_supported` (boolean) signals support. |
| 9.1 | A server that also issues its own ids should not issue ids that start with `https://`. |
| 10.1 | SHOULD refuse an identifier equal to its own issuer or a trusted resource identifier. |
| 10.2, 10.8 | The server may tie return addresses to the identifier and may keep an allow-list of trusted domains. |
| 10.6, 10.10 | Show the identifier's host; name and logo are claims a malicious client can copy. |
| 10.7 | MUST NOT fetch a URL that resolves to a special-use address (RFC 6890). A loopback exception is allowed only for development and MUST NOT be used in production. |
| 10.9 | A logo may be shown only after the server has fetched and re-served it. (This spec shows none.) |
| 10.11 | Limit the bytes read; 5 kilobytes recommended. |
| 10.12 | Remembered decisions are scoped to the pair of identifier and resource. |
| 11.1 | Do not send cookies or user-specific headers with the fetch; the fetch itself tells the host that a sign-in is happening. |

## R2 — The MCP authorization specification

Source: `docs/specification/<revision>/basic/authorization…` in <https://github.com/modelcontextprotocol/modelcontextprotocol> (main). Verified.

- **2025-11-25**: CIMD introduced. Clients and authorization servers SHOULD support it. Client priority: pre-registered → CIMD when the server advertises `client_id_metadata_document_supported` → DCR when there is a `registration_endpoint` → ask the user.
- **2026-07-28** (`basic/authorization/client-registration.mdx`): same priority and the same MUST/SHOULD list for servers (fetch for URL ids; `client_id` must equal the URL; validate the presented return address against the document; valid JSON with the required fields; SHOULD cache per HTTP headers). New: **DCR is deprecated** "as of protocol version `2026-07-28`", kept "for at least twelve months" before it may be removed. Both revisions still cite draft -00; the `draft` revision cites -03.
- `security-considerations.mdx` (2026-07-28): servers SHOULD consider SSRF; "Client ID Metadata Documents cannot prevent `localhost` URL impersonation by themselves"; servers SHOULD show extra warnings for localhost-only return addresses and MUST clearly display the return address host; MAY apply domain trust policies.

## R3 — ChatGPT, and why its dialog shows CIMD as "(Unavailable)"

Source: OpenAI "Authentication" guide, <https://developers.openai.com/apps-sdk/build/auth.md> (redirects to `/plugins/build/auth.md`; undated). Verified.

- "`client_id_metadata_document_supported`: set to `true` when you want ChatGPT to use CIMD for client registration. ChatGPT prioritizes CIMD when it is available, but the plugin builder can choose DCR when both CIMD and DCR are available."
- Static credentials, when the connector author entered them, win over both (developer-mode guide, <https://developers.openai.com/api/docs/guides/developer-mode.md>).
- **Answer.** MCPProxy's authorization-server metadata (`internal/mcplogin/metadata.go`) has `registration_endpoint` and no `client_id_metadata_document_supported`, so for ChatGPT CIMD "is not available" and only DCR and the user-defined client can be chosen. **Not verified:** no OpenAI page explains the "(Unavailable)" label itself, and whether ChatGPT applies any further condition before offering CIMD; the guide documents only this member. FR-042 confirms it against the real dialog.
- Identifier: `https://chatgpt.com/oauth/client.json` for servers that advertise `authorization_response_iss_parameter_supported: true` and return `iss` (MCPProxy's remote mode does); otherwise `https://chatgpt.com/oauth/{callback_id}/client.json`.
- Live document (HTTP 200, `application/json; charset=utf-8`, 590 bytes, `cache-control: public, max-age=300`): `client_name` "ChatGPT"; `redirect_uris` `["https://chatgpt.com/connector_platform_oauth_redirect"]`; `token_endpoint_auth_method` `private_key_jwt`; `token_endpoint_auth_methods_supported` `["none","private_key_jwt"]`; `jwks_uri` `https://chatgpt.com/oauth/jwks.json`; `logo_uri` on `persistent.oaistatic.com`.
- Method choice: ChatGPT "selects a method from the intersection" of its document's methods and the server's `token_endpoint_auth_methods_supported`. A server that offers only `none` gets `none`.

## R4 — Other clients

| Client | CIMD today | Identifier (fetched live, status 200) | Return addresses in the document | Size, cache | How it chooses |
|---|---|---|---|---|---|
| claude.ai / Claude Desktop connectors | yes | `https://claude.ai/oauth/mcp-oauth-client-metadata` | `https://claude.ai/api/mcp/auth_callback` | 342 B, `max-age=300` | Entered client id → Anthropic-held credentials → CIMD → DCR. CIMD only when the metadata has `client_id_metadata_document_supported: true` **and** `none` in `token_endpoint_auth_methods_supported` (<https://claude.com/docs/connectors/building/authentication.md>, undated) |
| Claude Code CLI | yes, since 2.1.81 (2026-03-20, CHANGELOG) | `https://claude.ai/oauth/claude-code-client-metadata` | `http://localhost/callback`, `http://127.0.0.1/callback` (random port at run time, or `--callback-port`) | 317 B, `max-age=300` | "discovers these automatically" (<https://code.claude.com/docs/en/mcp.md>); order not documented |
| Codex (CLI; app and IDE share the client — inferred) | yes | `https://chatgpt.com/oauth/codex/client.json` (or `/oauth/codex/{callback_id}/client.json` without `iss`) | `http://127.0.0.1/callback`, `http://localhost/callback` (run-time port) | 461 B, `max-age=300` | Auto mode uses CIMD only if the server advertises it, offers `none`, and the return address is loopback; else DCR (`codex-rs/rmcp-client/src/oauth_client_registration.rs`, <https://developers.openai.com/codex/mcp.md>) |
| VS Code / GitHub Copilot | yes | `https://vscode.dev/oauth/client-metadata.json` | `http://127.0.0.1:33418/`, `https://vscode.dev/redirect` | 477 B, `no-store,no-cache,max-age=0` | Configured client id → saved registration → CIMD when advertised → DCR (<https://code.visualstudio.com/api/extension-guides/ai/mcp.md>) |
| Cursor | no (staff, forum, 2026-01-06 and 2026-05-13: DCR and static credentials; no timeline) | none found | desktop `http://localhost:8787/callback` (docs) | — | DCR or static credentials |
| MCP TypeScript SDK | yes (`clientMetadataUrl`) | set by the application | set by the application | — | Saved client info → CIMD when `client_id_metadata_document_supported === true` → DCR |

None of the documents carries `client_secret`. Only ChatGPT's has `jwks_uri`. Three list a grant type MCPProxy does not support next to `authorization_code` (`jwt-bearer`, `device_code`); the draft's rule is the intersection, so they are accepted.

Consequences for this spec: two hosts (`chatgpt.com`, `claude.ai`) cover both web clients and two desktop clients; a host therefore identifies a vendor, not an app. Every known client works as a public client. Cursor keeps needing DCR, so DCR stays.

## R5 — What exists in MCPProxy

- Authorization-server metadata: `internal/mcplogin/metadata.go`; remote mode adds `authorization_response_iss_parameter_supported` and sends `iss`; the local flow sends no `iss` today.
- DCR records: `oauth_registrations` (local, Spec 132) and `remote_oauth_registrations` (remote; capped at 50 without a login, least recently used dropped). A login refers to its registration by id.
- Remote authorize (`RemoteOAuthService.BeginAuthorization`): the remote client comes from `resource`, not from the registration; the return address must be registered and in `remote_oauth.redirect_uris`; re-checked at delivery (`RemoteCallback`) and exchange.
- Return-address matching: `mcplogin.MatchRedirect` — `https` exact, loopback `http` with the port ignored.
- Outbound fetch hardening: `internal/security/scanner/tpa_fetch.go` — address classes (`alwaysRefused`, private, CGNAT), `net.Dialer.Control` check at connect time, application-layer check per hop for the proxy case, host-only logging, bounded reads. It allows loopback or private targets when the configured host is one, follows up to five redirects and allows `http` on loopback; Spec 147 uses the same building blocks with all three closed.

## R6 — Not verified

- Any explanation of ChatGPT's "(Unavailable)" label, and whether ChatGPT checks more than the metadata member before offering CIMD.
- `https://claude.com/api/mcp/auth_callback` (not in Claude's document) and the second Claude document used with `private_key_jwt`.
- Claude Code's exact choice order between a saved registration, CIMD and DCR.
- A real Codex or ChatGPT `{callback_id}` document.
- Whether Cursor shipped CIMD after 2026-06-01; MCP Inspector's behaviour.
- No real client has signed in to MCPProxy with CIMD; nothing here is implemented.
