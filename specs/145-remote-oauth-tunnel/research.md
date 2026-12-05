# Research: Spec 145 remote browser login

Checked 2026-12-05 against public pages. The OpenAI pages carry no dates. Confidence: **VERIFIED** = read on an official page; **INFERRED** = follows from an official page but is not stated; **UNVERIFIED** = not found.

Sources:
- A — OpenAI Apps SDK, authentication: https://developers.openai.com/apps-sdk/build/auth
- B — OpenAI developer mode guide: https://developers.openai.com/api/docs/guides/developer-mode
- C — OpenAI help center, developer mode and full MCP connectors (beta): https://help.openai.com/en/articles/12584461-developer-mode-apps-and-full-mcp-connectors-in-chatgpt-beta
- D — OpenAI Apps SDK, connect to ChatGPT: https://developers.openai.com/apps-sdk/deploy/connect-chatgpt
- E — OpenAI IP ranges: https://developers.openai.com/api/docs/guides/ip-addresses.md
- F — repository research for Spec 089: `docs/research/remote-access-tunnel-research-2026-07-29.html`
- G — Cloudflare HTTP request headers: https://developers.cloudflare.com/fundamentals/reference/http-headers/
- H — Cloudflare request header transform rules: https://developers.cloudflare.com/rules/transform/request-header-modification/
- I — Cloudflare managed transforms: https://developers.cloudflare.com/rules/transform/managed-transforms/reference/
- J — Cloudflare Tunnel origin parameters: https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/origin-parameters/

## ChatGPT custom MCP connector

| # | Finding | Source | Confidence | Used in |
|---|---|---|---|---|
| R1 | Authorization code with PKCE; S256 must be listed in `code_challenge_methods_supported`, otherwise ChatGPT treats the server as unsupported. OAuth 2.1 per the MCP authorization spec. | A | VERIFIED | FR-011, FR-014 (already Spec 132) |
| R2 | Three registration options: Client ID Metadata Documents (preferred when the server advertises `client_id_metadata_document_supported: true`; ChatGPT's client id is `https://chatgpt.com/oauth/client.json` or `https://chatgpt.com/oauth/{callback_id}/client.json`), Dynamic Client Registration (when `registration_endpoint` is advertised; one registration per connection), or static credentials entered by the user. Token endpoint auth `none` or `private_key_jwt`. | A, B | VERIFIED; the UI for static credentials UNVERIFIED; try order beyond "CIMD preferred" UNVERIFIED | FR-026, FR-030, OQ-6 |
| R3 | Stable redirect URI `https://chatgpt.com/connector_platform_oauth_redirect` is used when the server advertises `authorization_response_iss_parameter_supported: true` and returns `iss` equal to the issuer in every authorization response; otherwise a per-connector `https://chatgpt.com/connector/oauth/{callback_id}`, copied from the connector's management page. | A | VERIFIED | FR-011, OQ-6 |
| R4 | ChatGPT reads RFC 9728 protected-resource metadata (well-known path or `WWW-Authenticate: Bearer resource_metadata=…`), sends the RFC 8707 `resource` on authorize and token requests (to be used as audience). It requests `openid`/`email`/`profile` by default if advertised. | A | VERIFIED; use of RFC 8414 metadata INFERRED | FR-010, FR-013, FR-028 |
| R5 | Transports: Streamable HTTP (and SSE). The URL must be public HTTPS. Egress ranges are published at `https://openai.com/chatgpt-connectors.json` ("ChatGPT integrations"). | B, D, E | VERIFIED | FR-001, docs (an IP allow-list cannot use them: the peer is the tunnel) |
| R6 | Tokens "can still expire or rotate normally"; providers should issue refresh tokens, typically with `offline_access`. How ChatGPT handles a rotated refresh token is not documented. | A, C | VERIFIED; rotation handling UNVERIFIED (checked by FR-041) | FR-013, FR-024 |
| R7 | Full custom MCP connectors are for Business and Enterprise/Edu (admins/owners create; Enterprise RBAC can delegate); Pro gets read/fetch only. Help center says mobile: "No - web only". | C, B, D | VERIFIED for the quoted claims; Plus and Free UNVERIFIED (third-party guides disagree); mobile behaviour of an added connector UNVERIFIED (C may be stale); "Dots" (named in the issue) not found, UNVERIFIED | FR-041, Assumptions, docs |
| R8 | Write actions need user confirmation by default; ChatGPT honours `readOnlyHint` and treats tools without it as writes. | B | VERIFIED | Threat model |

## Cloudflare headers (for the classification rule, FR-005)

| # | Finding | Source | Confidence | Used in |
|---|---|---|---|---|
| R9 | Cloudflare passes all request headers to the origin and adds `CF-Connecting-IP`, `CF-Ray` ("also sent to upstream origins"), `CF-Visitor`, `CDN-Loop`, `X-Forwarded-For` and `X-Forwarded-Proto` to proxied requests; `CF-IPCountry` only with a managed transform or IP geolocation. | G | VERIFIED (stated); that the same headers reach an origin behind `cloudflared` is INFERRED from "passes all HTTP request headers to your origin" — checked by FR-041 | FR-005 (c), threat model |
| R10 | Customers "cannot modify or remove" request headers starting with `cf-` or `x-cf-`, except that `cf-connecting-ip` may be removed. `X-Forwarded-For` removed by a rule is re-added before the origin. The "Remove visitor IP headers" managed transform removes `cf-connecting-ip`, `true-client-ip` and (only behind another CDN) the visitor entry of `x-forwarded-for`; it does not touch `CF-Ray`. | H, I | VERIFIED (stated) | FR-005 (c), threat model ("Cloudflare Tunnel cannot produce header-less traffic") |
| R11 | `cloudflared` `httpHostHeader` "sets the HTTP `Host` header on requests sent to the local service" (default empty). What `Host` is sent when it is empty is not stated. | J | VERIFIED for the option; default `Host` UNVERIFIED (recorded by FR-041) | Edge cases, FR-005 (a) |

## Claude custom connectors (for the default allow-list)

- `https://claude.ai/api/mcp/auth_callback` is the documented callback (F, 2026-07-29, VERIFIED there). A `claude.com` callback is mentioned in F without the full path; `https://claude.com/api/mcp/auth_callback` is INFERRED and must be checked before it is shipped as a default (OQ-6).

## Codebase facts this spec relies on

- `internal/server/oauth_login_routes.go`: the Spec 132 gate serves OAuth routes only for a loopback peer, a loopback `Host`, the personal edition and no `Forwarded`/`X-Forwarded-For`/`X-Forwarded-Host`/`X-Real-IP` header; otherwise 404. Off and never used, each pattern falls back to the handler that answered before.
- `internal/mcplogin/resource.go` `Origin(r)`: issuer and resource come from `r.Host` and `r.TLS` — correct on loopback, wrong behind a TLS-terminating tunnel. Remote mode must use the configured origin instead (FR-010).
- `internal/server/oauth_login_http.go`: rate-limit key is `r.RemoteAddr` (every tunnel request would share one key); authorize redirects to `<origin>/ui/authorize` — the Web UI, which must not be served remotely (FR-014 replaces it with `/oauth/wait`).
- `internal/server/host_validation.go` + `trusted_hosts`: DNS-rebinding guard for loopback listeners. While remote mode is on, a non-loopback `Host` is remote whatever `trusted_hosts` says (FR-005 (a)); the doctor warns that such entries now lead to the remote surface (FR-035 (1)).
- `trusted_proxies` (Spec 107 FR-027) is the one place forwarded headers are believed today. Remote mode does not use it: no header makes a request local (FR-005).
- `host_validation.go` runs inside the handler chain; the remote choke point must sit outside it so that remote requests with a public `Host` are classified and routed before the DNS-rebinding guard can answer 403 (FR-005, FR-006).
- The core has one HTTP listener (`listen`) plus the Unix socket / named pipe, whose connections bypass the API key; remote mode adds no listener and classifies on all of them.
- `internal/audit/admin.go` caller kinds are a closed enum with no `oauth` value (OQ-12).
