---
title: Structured Log Fields
sidebar_label: Structured Log Fields
description: Low-cardinality event, category and outcome fields for MCPProxy logs, with Loki queries and counting guidance.
keywords: [logging, structured logging, loki, observability, security, rate limit, stderr]
---

# Structured Log Fields

MCPProxy keeps its existing log messages and severities and adds a small set of
low-cardinality fields so operators can query log streams without parsing
message text:

- `event` — stable event name (snake case).
- `category` — broad taxonomy group.
- `outcome` — what happened for the event.
- `reason` — closed-set reason code where one exists.

The fields are emitted by both encoders, but a whole-line JSON parse of a file
record needs `logging.json_format: true`: the default is `false`, so file
records use the console encoder, and the stderr console encoder always keeps
its timestamp/level/caller prefix even when file JSON is enabled. For Loki,
parse the JSON line with `| json` before filtering. Replace the `job` selector
with the label your deployment uses.

## Categories

| `category` | Meaning |
|---|---|
| `discovery` | Periodic upstream `tools/list` sweep summaries. |
| `security_auth` | Remote request/sign-in refusals and upstream OAuth token refresh failures. |
| `security_rate_limit` | Concurrency or per-token rate-limit sheds (`queue_full`, `queue_timeout`, `rate_limited`). |
| `upstream_child_output` | Monitored child-process stderr lines carrying the event fields below. Other child output carries the `child_output` attribution field but not these event fields. |
| `proxy_operation` | Proxy-side monitoring or request-operation failures. Failed tool-call activity records carry `error_class` and `fault_domain` (both are omitted when a call succeeds); audit `tool_call` records carry `error_class` only when `outcome=error` and never carry `fault_domain`. |

Severity remains a separate dimension. Security refusals stay at `warn`
(because ban tools such as fail2ban match the message text), and a healthy
discovery sweep with nothing due is logged at `debug`.

## Events

### Discovery sweep

`event="discovery_sweep"`, `category="discovery"`, with `outcome`
(`healthy_no_due`, `no_eligible_servers`, `empty_inventory`, `completed`,
`partial_failed`, `failed`, `skipped_other`) and counters such as
`eligible_servers`, `due_servers`, `listed_success`, `failed_list` and
`skipped_not_due`.

### Remote refusals

The refusal log is bounded so an internet-facing endpoint cannot flood the
log. Refusals are grouped per client identity (the address from the configured
client-IP header when it is present and valid, otherwise the TCP peer) and
`reason`; the first five refusals of each group in a one-minute window are
written as individual `warn` lines while the global line budget and group
table capacity still have room. Once either is exhausted the event is
counted as suppressed or as overflow instead of being written:

- `event="remote_request_refused"`, `category="security_auth"`,
  `outcome="refused"`, with the existing `reason` and `signal` fields plus
  `status`, `method`, `path`, `client_ip`, `peer` and, where known,
  `client_id` and `oauth_error`.

The closed-set `reason` values are:

- ingress choke point: `not_allowed`, `mode_off`, `marker_unwritable`, `body`,
  `busy`, `remote_credential` (a remote credential presented on a local
  request; the name refers to the credential, not the request surface);
- remote sign-in routes: `unauthorized`, `forbidden`, `unavailable`,
  `register_failed`, `authorize_failed`, `wait_failed`, `token_failed`.

Repeated refusals in the same group are suppressed and counted. When the
minute window ends (or the server shuts down and flushes its logs), one
summary line is written per group that had suppressed events:

- `event="remote_request_refused_summary"`, `category="security_auth"`,
  `outcome="suppressed_summary"`, with `reason`, `suppressed` (the number of
  collapsed lines) and `since` (the window start). A TCP-peer group logs
  `client_ip="unknown"` and the peer in the `peer` field; a header-derived
  group logs `client_ip` and no `peer`.

If the global line budget is already used up when a window ends, the group's
suppressed count is folded into the overflow total instead of writing a
summary line. The shared line budget is 240 refusal lines per minute and at
most 1024 client/reason groups are tracked. Events the budget or group table
cannot hold are counted in a single global overflow line per window. It uses
the same event and outcome, with `suppressed` and `since`, but **no `reason` or
identity fields**. On shutdown the flush writes pending group summaries and
the overflow line immediately, even before the minute window ends (past the
normal budget as well). Counters (`mcpproxy oauth remote status`,
`mcpproxy doctor`) are never collapsed and remain the source of request
counts.

### OAuth refresh failures

The fields below are emitted by the refresh failure handler's
`OAuth token refresh failed` warning, reached by both proactive and reactive
refresh attempts. The warning is skipped when no schedule exists for the
server, when the schedule no longer matches the attempt (for example a login
created after the attempt started), or when the schedule has already been
given up (`RefreshStateFailed`). Other OAuth paths, such as the initial
sign-in authorization-code exchange, do not carry these event fields.

- `event="oauth_refresh_failed"`, `category="security_auth"`,
  `outcome="refresh_rejected"`.
- `reason` is the structural refresh class from the existing error-code
  classifier: `invalid_grant`, `invalid_client`, `terminal_other`,
  `server_error`, `network`, `server_gone` or `other`. The class is derived,
  in order, from a typed failure class, the refresh-specific sentinel errors
  (`ErrTokenRefreshTransient`, `ErrServerNotOAuth`,
  `ErrNoClientCredentials`), an RFC 6749 code, the HTTP status (429 or 5xx),
  network-error sentinels and, as a last resort, known substrings of the error
  text. The text fallback only matches fixed patterns and returns one of the
  closed classes; the upstream text itself is never copied into `reason`.

The existing `error_type` metric label and `http_status` field are unchanged.

### Rate-limit sheds

Tool calls shed by the concurrency limiter keep their existing message and
severity and gain `category="security_rate_limit"`. The existing `reason` is one
of the limiter's closed-set values:

- `queue_full` — no queue capacity;
- `queue_timeout` — the call waited past its queue timeout;
- `rate_limited` — an agent token exceeded its call budget.

### Monitored child-process stderr

The monitored stderr reader writes each non-empty child stderr line to the
main log and, when a per-server logger exists, to that server's log as well.
Blank and whitespace-only lines are skipped before logging:

- `event="upstream_stderr"`, `category="upstream_child_output"`,
  `outcome="stderr"`.

The `child_output=true` attribution field is added only to the per-server
record; the main-log record carries the event fields without it. Other child
output paths — launcher-pumped stdout/stderr and connect failures that
re-emit buffered stderr — carry `child_output=true` on the per-server record
but do not carry these event fields.

The line itself remains in the existing `message` field after secret scrubbing.
MCPProxy does **not** parse stderr to infer whether the child succeeded. A
literal `ERROR` token inside that message is the child process's own text and is
not an MCPProxy error. Proxy monitoring failures (for example a closed stderr
pipe or a scanner read error) are logged separately with
`category="proxy_operation"`.

## Loki queries

These `| json` queries assume file JSON output (`logging.json_format: true`);
console output has a text prefix and is not whole-line JSON.

Proxy-side monitoring and request-operation records (the filter is
category-only, so both `warn` and `error` records are returned), excluding
security refusals and child stderr text:

```logql
{job="mcpproxy"} | json | category="proxy_operation"
```

Security/authentication events:

```logql
{job="mcpproxy"} | json | category="security_auth"
```

Healthy discovery no-ops (logged at `debug`; enable debug logging to retain
them):

```logql
{job="mcpproxy"} | json | event="discovery_sweep" and outcome="healthy_no_due"
```

Monitored child-process stderr, including lines that literally contain `ERROR`:

```logql
{job="mcpproxy"} | json | category="upstream_child_output"
```

Rate-limit sheds by reason:

```logql
{job="mcpproxy"} | json | category="security_rate_limit" | reason="queue_full"
```

## Counting refusals and sheds

Refusal log lines are bounded and collapsed by design: a flood produces the
first bursts plus `suppressed_summary` lines, so **log-line counts are not
request counts**. Use the structured counters instead:

- remote refusals and failed remote sign-ins are counted by reason and signal
  and shown by `mcpproxy oauth remote status` and `mcpproxy doctor`;
  successful sign-ins are not refusal events and are not counted;
- limiter sheds are recorded as rejected activity rows and as the rejection
  metric counter, with `reason` (`queue_full` / `queue_timeout` /
  `rate_limited`) and scope.

## Cardinality

For the events on this page, the `event`, `category`, `outcome` and `reason`
values are closed sets and safe to index as labels. Server names, client IPs,
paths, client ids and the scrubbed child message remain structured **fields**
but must not become metric labels: they are high-cardinality and can carry
identifying data. Never add request bodies, tokens, tool arguments or
arbitrary upstream text to these fields.
