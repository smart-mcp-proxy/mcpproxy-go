---
id: MCPX_OAUTH_ISSUER_CHANGED
title: MCPX_OAUTH_ISSUER_CHANGED
sidebar_label: ISSUER_CHANGED
description: The server names another authorization server than the one the stored sign-in was issued by.
---

# `MCPX_OAUTH_ISSUER_CHANGED`

**Severity:** error
**Domain:** OAuth

## What happened

mcpproxy stores each sign-in with the authorization server that issued it. When
it was about to use the stored sign-in, the MCP server named another
authorization server. mcpproxy sent nothing to it: a refresh token or client
secret of one server must not reach another. The stored access token is not used
either, even if it has not expired.

The message shows both servers as origins, old first. If both are on the same
host, it says that the issuer or its metadata address changed there.

## Common causes

- The provider moved to another authorization server, tenant or region.
- The provider started, or stopped, publishing metadata, so the issuer is found
  another way than before.
- The MCP server, or the address it runs at, was taken over and now points at
  an authorization server that collects credentials.

## How to fix

### Check that the change is expected

Look at the new origin in the message. If you do not recognise it, ask the
provider before you sign in.

### Sign in again

```bash
mcpproxy auth login --server=<server-name>
```

mcpproxy registers a new client with the new server. The old sign-in is kept
until the new one completes.

### If you configured client credentials

`oauth.client_secret`, or a secret in `oauth.extra_params`, belongs to the
server it was first used with. Signing in again does not send it to another one,
and logging out does not change that. Get credentials from the new server and
update the configuration, then sign in.

If you changed the address yourself and the same secret is right for the new
server, remove the server from mcpproxy and add it again. That also resets its
tool approvals.

### If the old server comes back

Nothing to do. The stored sign-in is checked again at the next connect and works
when the server is the same one.

## Related

- [OAuth authentication](../features/oauth-authentication.md)
- [`MCPX_OAUTH_ISSUER_MISMATCH`](MCPX_OAUTH_ISSUER_MISMATCH.md)
- [`MCPX_OAUTH_METADATA_ISSUER_MISMATCH`](MCPX_OAUTH_METADATA_ISSUER_MISMATCH.md)
