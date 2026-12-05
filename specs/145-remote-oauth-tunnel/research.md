# Research: Spec 145 remote browser login

Checked 2026-12-05 against public pages. The OpenAI pages carry no dates. Confidence: **VERIFIED** = read on an official page; **INFERRED** = follows from an official page but is not stated; **UNVERIFIED** = not found.

Sources:
- A — OpenAI Apps SDK, authentication: https://developers.openai.com/apps-sdk/build/auth
- B — OpenAI developer mode guide: https://developers.openai.com/api/docs/guides/developer-mode
- C — OpenAI help center, developer mode and full MCP connectors (beta): https://help.openai.com/en/articles/12584461-developer-mode-apps-and-full-mcp-connectors-in-chatgpt-beta
- D — OpenAI Apps SDK, connect to ChatGPT: https://developers.openai.com/apps-sdk/deploy/connect-chatgpt
- E — OpenAI IP ranges: https://developers.openai.com/api/docs/guides/ip-addresses.md
- F — repository research for Spec 089: `docs/research/remote-access-tunnel-research-2026-07-29.html`

## ChatGPT custom MCP connector

| # | Finding | Source | Confidence | Used in |
|---|---|---|---|---|
| R1 | Authorization code with PKCE; S256 must be listed in `code_challenge_methods_supported`, otherwise ChatGPT treats the server as unsupported. OAuth 2.1 per the MCP authorization spec. | A | VERIFIED | FR-011, FR-014 (already Spec 132) |
| R2 | Three registration options: Client ID Metadata Documents (preferred when the server advertises `client_id_metadata_document_supported: true`; ChatGPT's client id is `https://chatgpt.com/oauth/client.json` or `https://chatgpt.com/oauth/{callback_id}/client.json`), Dynamic Client Registration (when `registration_endpoint` is advertised; one registration per connection), or static credentials entered by the user. Token endpoint auth `none` or `private_key_jwt`. | A, B | VERIFIED; the UI for static credentials UNVERIFIED; try order beyond "CIMD preferred" UNVERIFIED | FR-026, FR-030, OQ-6 |
| R3 | Stable redirect URI `https://chatgpt.com/connector_platform_oauth_redirect` is used when the server advertises `authorization_response_iss_parameter_supported: true` and returns `iss` equal to the issuer in every authorization response; otherwise a per-connector `https://chatgpt.com/connector/oauth/{callback_id}`, copied from the connector's management page. | A | VERIFIED | FR-011, OQ-6 |
| R4 | ChatGPT reads RFC 9728 protected-resource metadata (well-known path or `WWW-Authenticate: Bearer resource_metadata=…`), sends the RFC 8707 `resource` on authorize and token requests (to be used as audience). It requests `openid`/`email`/`profile` by default if advertised. | A | VERIFIED; use of RFC 8414 metadata INFERRED | FR-010, FR-013, FR-028 |
| R5 | Transports: Streamable HTTP (and SSE). The URL must be public HTTPS. Egress ranges are published at `https://openai.com/chatgpt-connectors.json` ("ChatGPT integrations"). | B, D, E | VERIFIED | FR-001 (`allowed_peers` cannot use them: the peer is the tunnel), docs |
| R6 | Tokens "can still expire or rotate normally"; providers should issue refresh tokens, typically with `offline_access`. How ChatGPT handles a rotated refresh token is not documented. | A, C | VERIFIED; rotation handling UNVERIFIED (checked by FR-041) | FR-013, FR-024 |
| R7 | Full custom MCP connectors are for Business and Enterprise/Edu (admins/owners create; Enterprise RBAC can delegate); Pro gets read/fetch only. Help center says mobile: "No - web only". | C, B, D | VERIFIED for the quoted claims; Plus and Free UNVERIFIED (third-party guides disagree); mobile behaviour of an added connector UNVERIFIED (C may be stale); "Dots" (named in the issue) not found, UNVERIFIED | FR-041, Assumptions, docs |
| R8 | Write actions need user confirmation by default; ChatGPT honours `readOnlyHint` and treats tools without it as writes. | B | VERIFIED | Threat model |

## Claude custom connectors (for the default allow-list)

- `https://claude.ai/api/mcp/auth_callback` is the documented callback (F, 2026-07-29, VERIFIED there). A `claude.com` callback is mentioned in F without the full path; `https://claude.com/api/mcp/auth_callback` is INFERRED and must be checked before it is shipped as a default (OQ-6).

## Codebase facts this spec relies on

- `internal/server/oauth_login_routes.go`: the Spec 132 gate serves OAuth routes only for a loopback peer, a loopback `Host`, the personal edition and no `Forwarded`/`X-Forwarded-For`/`X-Forwarded-Host`/`X-Real-IP` header; otherwise 404. Off and never used, each pattern falls back to the handler that answered before.
- `internal/mcplogin/resource.go` `Origin(r)`: issuer and resource come from `r.Host` and `r.TLS` — correct on loopback, wrong behind a TLS-terminating tunnel. Remote mode must use the configured origin instead (FR-010).
- `internal/server/oauth_login_http.go`: rate-limit key is `r.RemoteAddr` (every tunnel request would share one key); authorize redirects to `<origin>/ui/authorize` — the Web UI, which must not be served remotely (FR-014 replaces it with `/oauth/wait`).
- `internal/server/host_validation.go` + `trusted_hosts`: DNS-rebinding guard for loopback listeners. A public host in `trusted_hosts` makes the main listener accept it — the doctor warns (FR-035).
- `trusted_proxies` (Spec 107 FR-027) is the one place forwarded headers are believed; FR-031 reuses it.
- The core has one HTTP listener today (`listen`); the remote listener is new.
- `internal/audit/admin.go` caller kinds are a closed enum with no `oauth` value (OQ-12).
