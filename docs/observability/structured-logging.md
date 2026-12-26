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

The fields are written by the JSON console/file encoder. For Loki, parse the
JSON line with `| json` before filtering. Replace the `job` selector with the
label your deployment uses.

## Categories

| `category` | Meaning |
|---|---|
| `discovery` | Periodic upstream `tools/list` sweep summaries. |
| `security_auth` | Remote request/sign-in refusals and upstream OAuth grant failures. |
| `security_rate_limit` | Concurrency or per-token rate-limit sheds (`queue_full`, `queue_timeout`, `rate_limited`). |
| `upstream_child_output` | Raw output (including stderr) emitted by a child process MCPProxy started. |
| `proxy_operation` | Proxy-side monitoring or request-operation failures. Tool-call outcomes also carry `error_class` and `fault_domain` in the [activity log](../features/activity-log.md) and audit records. |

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

Every refused remote request and failed remote sign-in is one structured
`warn` line:

- `event="remote_request_refused"`, `category="security_auth"`,
  `outcome="refused"`, with the existing `reason` (`not_allowed`,
  `local_credential`, `remote_credential`, `body`, `busy`, `unauthorized`,
  `forbidden`, `token_failed`, ...) and `signal` fields.

Repeated refusals from the same client IP and reason are collapsed. When the
minute window ends, one summary line is written:

- `event="remote_request_refused_summary"`, `category="security_auth"`,
  `outcome="suppressed_summary"`, with `reason` and `suppressed` (the number of
  collapsed lines). A global log-budget overflow uses the same event and
  outcome.

### OAuth refresh failures

When an upstream OAuth token refresh or exchange fails, the failure line carries:

- `event="oauth_refresh_failed"`, `category="security_auth"`,
  `outcome="refresh_rejected"`.
- `reason` is the structural refresh class from the existing error-code
  classifier: `invalid_grant`, `invalid_client`, `terminal_other`,
  `server_error`, `network`, `server_gone` or `other`. The class is derived
  from typed errors, HTTP status and RFC 6749 codes — never from the upstream
  error text.

The existing `error_type` metric label and HTTP status fields are unchanged.

### Rate-limit sheds

Tool calls shed by the concurrency limiter keep their existing message and
severity and gain `category="security_rate_limit"`. The existing `reason` is one
of the limiter's closed-set values:

- `queue_full` — no queue capacity;
- `queue_timeout` — the call waited past its queue timeout;
- `rate_limited` — an agent token exceeded its call budget.

### Child-process stderr

Each non-empty child stderr line is logged twice as today (the main log and the
per-server log) with:

- `event="upstream_stderr"`, `category="upstream_child_output"`,
  `outcome="stderr"`, and the `child_output=true` attribution field.

The line itself remains in the existing `message` field after secret scrubbing.
MCPProxy does **not** parse stderr to infer whether the child succeeded. A
literal `ERROR` token inside that message is the child process's own text and is
not an MCPProxy error. Proxy monitoring failures (for example a closed stderr
pipe or a scanner read error) are logged separately with
`category="proxy_operation"`.

## Loki queries

Proxy operational errors, excluding security refusals and child stderr text:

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

Child-process output, including lines that literally contain `ERROR`:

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

- remote refusals and sign-in outcomes are counted by reason and signal and
  shown by `mcpproxy oauth remote status` and `mcpproxy doctor`;
- limiter sheds are recorded as rejected activity rows and as the rejection
  metric counter, with `reason` (`queue_full` / `queue_timeout` /
  `rate_limited`) and scope.

## Cardinality

The `event`, `category`, `outcome` and `reason` fields are closed-set and safe
to index as labels. Server names, client IPs, paths, client ids and the
scrubbed child message remain structured **fields** but must not become metric
labels: they are high-cardinality and can carry identifying data. Never add
request bodies, tokens, tool arguments or arbitrary upstream text to these
fields.
