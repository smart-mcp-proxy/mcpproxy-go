# Data model

Nothing is stored.

## Server outcome

| Field | Type | Rule |
|---|---|---|
| `server` | string | configured name of a server in the caller's reach |
| `status` | string | any `health.StatusOrder` value except `ready` |
| `message` | string | the sentence below for that status |

At most 20, ordered by first action (`health.ActionPriority`, no action last), then name.
`unavailable_servers_more` (integer, only when above 0) counts in-reach servers not listed.

## Messages

| Status | Sentence |
|---|---|
| `connecting` | This server is still connecting. Try again in a few seconds. |
| `sign_in_required` | Ask the user to sign in to this server in MCPProxy. |
| `needs_review` | Ask the user to review this server in MCPProxy. |
| `needs_secret` | Ask the user to add this server's missing secret in MCPProxy. |
| `needs_config` | Ask the user to fix this server's configuration in MCPProxy. |
| `error` | This server is not working. Ask the user to check it in MCPProxy. |
| `disabled` | This server is turned off in MCPProxy. |

Zero-result sentence (FR-006), at the front of `usage_instructions`:

> The tool may belong to a server listed in unavailable_servers: report its status to the user instead of
> rephrasing the query.

## Discovery readiness (runtime, in memory)

| State | Reported as |
|---|---|
| connected, no stamp for this connection | `connecting` |
| stamped, first index update still running | `connecting` |
| stamped and indexed, zero tools or all held | not listed |

The mark is set and cleared inside one discovery pass and is lost on restart.

## Configuration

| Field | Default | Reload | Env |
|---|---|---|---|
| `agent_server_outcomes` | `true` | live | `MCPPROXY_AGENT_SERVER_OUTCOMES` |

No outcomes when this or `advertise_upstream_servers` is `false`.
