---
id: MCPX_OAUTH_METADATA_ISSUER_MISMATCH
title: MCPX_OAUTH_METADATA_ISSUER_MISMATCH
sidebar_label: METADATA_ISSUER_MISMATCH
description: The authorization server metadata could not be confirmed as belonging to the authorization server it was looked up for.
---

# `MCPX_OAUTH_METADATA_ISSUER_MISMATCH`

**Severity:** error
**Domain:** OAuth

## What happened

mcpproxy looked up the authorization server of an MCP server and refused the
metadata document it found, because:

- its `issuer` names another authorization server, or
- it has no `issuer`, or
- the authorization server URL is ambiguous (it has a query, a fragment, an
  encoded slash, a dot segment or a `.well-known` segment), or
- the request for it was redirected to another origin.

Such a document could send your sign-in and tokens to someone else's server.
mcpproxy stopped before registering a client, starting a sign-in or sending a
token. The message shows the expected authorization server as an origin only,
and never the issuer the document named.

## Common causes

- The provider's metadata names an internal or old address (a provider bug).
- The server's Protected Resource Metadata points at `https://auth.example.com`
  while the metadata names a tenant such as `https://auth.example.com/tenant`,
  or the other way round.
- A proxy or CDN redirects `/.well-known/` to another host.
- The MCP server or its metadata has been tampered with.

## How to fix

Compare the two documents. `authorization_servers` in the first and `issuer` in
the second must be the same URL:

```bash
curl -s https://mcp.example.com/.well-known/oauth-protected-resource
```

```bash
curl -s https://auth.example.com/.well-known/oauth-authorization-server
```

If they differ, report it to the provider.

### If you trust the provider

When the message says the metadata **names another issuer**, you can allow it
for that one server:

```json
{
  "name": "legacy-provider",
  "url": "https://mcp.legacy.example/mcp",
  "oauth": { "skip_issuer_validation": true }
}
```

mcpproxy then logs a warning, and sign-ins on that server are not protected
against an OAuth mix-up attack. The other refusals cannot be turned off. If
only the lookup is wrong, set `oauth.auth_server_metadata_url` to the
provider's real metadata document instead.

## Related

- [OAuth Authentication](../features/oauth-authentication.md)
- [RFC 8414 — OAuth 2.0 Authorization Server Metadata](https://www.rfc-editor.org/rfc/rfc8414)
