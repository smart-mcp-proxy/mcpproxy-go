---
title: "Code Execution Overview"
sidebar_label: "Overview"
description: "How the sandboxed JavaScript/TypeScript runtime orchestrates multiple upstream MCP tools in one request."
---

# Code Execution - Overview

## What is Code Execution?

The `code_execution` tool enables LLM agents to orchestrate multiple upstream MCP tools in a single request using JavaScript or TypeScript. Instead of making multiple round-trips to the model, you can execute complex multi-step workflows with conditional logic, loops, and data transformations—all within a single execution context.

**TypeScript support**: Set `language: "typescript"` to write code with type annotations, interfaces, enums, and generics. Types are automatically stripped before execution with near-zero overhead (<5ms).

**Stored scripts**: Instead of sending the source inline on every call, keep the workflow in `<config-dir>/scripts/<name>.js` and invoke it with `script: "<name>"`. See [Stored Scripts](#stored-scripts).

## When to Use Code Execution

✅ **Use code_execution when:**
- You need to call 2+ tools and combine their results
- You need conditional logic based on tool responses
- You need to transform or aggregate data from multiple sources
- You need to iterate over data and call tools for each item
- You need to handle errors gracefully with fallbacks

❌ **Don't use code_execution when:**
- You're calling a single tool (use `call_tool` directly)
- The workflow is simple and linear (use sequential tool calls)
- You need long-running operations (>2 minutes)
- You need access to filesystem, network, or Node.js modules

## Key Benefits

### 1. Reduced Latency
Execute multiple tool calls in a single request, eliminating the network round-trips between agent and model.

**Before (3 round-trips):**
```
Agent → Model: "Get user data"
Model → Agent: call_tool(github, get_user, {username: "octocat"})
Agent → Model: "Here's the user data"
Model → Agent: call_tool(github, list_repos, {user: "octocat"})
Agent → Model: "Here are the repos"
Model → Agent: call_tool(github, get_repo, {repo: "Hello-World"})
```

**After (1 round-trip):**
```
Agent → Model: "Get user and their repos"
Model → Agent: code_execution({code: "...", input: {...}})
```

### 2. Complex Logic
Implement conditional branching, loops, and error handling that would require multiple model invocations.

```javascript
// Wrap the body in an IIFE so early-exit `return`s are legal — a bare
// top-level `return` is a SyntaxError. The IIFE's value is the result.
(() => {
  // Conditional logic
  const user = call_tool('github', 'get_user', {username: input.username});
  if (!user.ok) {
    return {error: 'User not found'};
  }

  // Loop with accumulation
  const results = [];
  for (const repoName of input.repos) {
    const repo = call_tool('github', 'get_repo', {name: repoName});
    if (repo.ok) {
      results.push(repo.result);
    }
  }
  return {repos: results, count: results.length};
})();
```

### 3. Data Transformation
Transform, filter, and aggregate data from multiple tool calls before returning results.

```javascript
(() => {
  const repos = call_tool('github', 'list_repos', {user: input.username});
  if (!repos.ok) return repos;

  // Filter and transform
  const activeRepos = repos.result
    .filter(r => !r.archived && r.pushed_at > input.since)
    .map(r => ({name: r.name, stars: r.stargazers_count, language: r.language}));

  return {repos: activeRepos, total: activeRepos.length};
})();
```

## How It Works

### Architecture

```
┌─────────────────────────────────────────────┐
│  LLM Agent                                   │
│  - Receives code_execution tool description │
│  - Writes JavaScript to orchestrate tools   │
└────────────┬────────────────────────────────┘
             │
             │ code_execution request
             │ {code, input, options}
             ▼
┌─────────────────────────────────────────────┐
│  MCPProxy Server                             │
│  - Validates request and options            │
│  - Checks if feature is enabled             │
└────────────┬────────────────────────────────┘
             │
             ▼
┌─────────────────────────────────────────────┐
│  JavaScript Runtime Pool                     │
│  - Acquires VM from pool (blocks if full)   │
│  - Creates isolated sandbox                 │
│  - Binds input, call_tool(), call_tools()   │
└────────────┬────────────────────────────────┘
             │
             ▼
┌─────────────────────────────────────────────┐
│  JavaScript Execution                        │
│  - Runs code with timeout watchdog          │
│  - Enforces max_tool_calls limit            │
│  - Restricts to allowed_servers             │
│  - Returns JSON-serializable result         │
└────────────┬────────────────────────────────┘
             │
             ▼
┌─────────────────────────────────────────────┐
│  Upstream Tool Calls                         │
│  - Forwards call_tool() to upstream servers │
│  - Respects quarantine and security rules   │
│  - Returns {ok, result} or {ok, error}      │
└─────────────────────────────────────────────┘
```

### Execution Flow

1. **Request Parsing**: Extract `code` (or `script`), `input`, and `options` from the request
2. **Source Resolution**: Enforce exactly-one-of `code` / `script`; for a `script`, read the stored file and derive its language (see [Stored Scripts](#stored-scripts))
3. **Validation**: Verify timeout (1-600000ms) and max_tool_calls (>= 0)
4. **Pool Acquisition**: Acquire a JavaScript VM from the pool (blocks if all VMs are in use)
5. **Sandbox Setup**: Create isolated environment with `input` global and the `call_tool()` / `call_tools()` functions
6. **Execution**: Run JavaScript with timeout enforcement and tool call tracking
7. **Result Extraction**: Validate result is JSON-serializable and return structured response
8. **Pool Release**: Return VM to pool for reuse
9. **Response**: Return `{ok: true, value: <result>}` or `{ok: false, error: {...}}`

## Security Model

### Sandbox Restrictions

The JavaScript execution environment is **heavily sandboxed** to prevent security issues:

❌ **Not Available:**
- `require()` - No module loading
- `setTimeout()` / `setInterval()` - No timers
- Filesystem access - No `fs` module
- Network access - No `http` or `fetch`
- Environment variables - No `process.env`
- Node.js built-ins - JavaScript standard library only

✅ **Available:**
- `input` - Global variable with request input data
- `call_tool(serverName, toolName, args)` - Function to call upstream MCP tools
- `call_tools(requests, options)` - Function to call independent upstream tools in parallel (see [Pattern 5](#pattern-5-parallel-fan-out-with-call_tools))
- Modern JavaScript (ES2020+) standard library including Array, Object, String, Math, Date, JSON, Map, Set, Symbol, Promise, Proxy, Reflect

### Configuration & Limits

```json
{
  "enable_code_execution": true,            // On by default since v0.66.0; set false to switch off
  "code_execution_timeout_ms": 120000,      // Default: 2 minutes, max: 10 minutes
  "code_execution_max_tool_calls": 0,       // Default: unlimited
  "code_execution_pool_size": 10,           // Default: 10 concurrent VMs
  "code_execution_max_parallel": 8          // Default: 8 concurrent calls per call_tools() batch (1-32)
}
```

Four built-in limits are not configurable:

- **Memory:** when the heap stays more than 256 MiB above where it was when the execution started, across two garbage collections, the script is stopped with `MEMORY_LIMIT` and any upstream call it is waiting on is cancelled. The check is a heuristic: it measures the whole process heap, so concurrent executions share the headroom, and a script that allocates very fast can trip it with short-lived values.
- **Regex matches:** a single regular-expression match is capped at 1 second, and a match that hits the cap counts as no match. This stops catastrophically backtracking patterns from outliving the execution timeout.
- **Recursion depth:** JavaScript calls may nest 4096 deep; past that the script stops with `RUNTIME_ERROR` ("Maximum call stack size exceeded"), which `try`/`catch` cannot intercept. Built-in functions may nest 2048 deep (for example `String()` / `join()` of nested arrays, which takes two levels per array, getters and `toString` methods that call back into built-ins) and `JSON.stringify` / `JSON.parse` accept values nested up to that depth (for `JSON.parse` with a reviver, that is the depth of the value as the reviver leaves it, so a reviver that builds a cycle gets the error rather than an endless walk); past it they throw a catchable `RangeError: Maximum call stack size exceeded`. `Array.prototype.flat` flattens up to the same depth (less when it runs inside other built-ins); a deeper or cyclic array throws the same `RangeError`. The value a script returns and the arguments it passes to `call_tool` / `call_tools` may also nest up to 2048 levels, counted along the longest path through them (an object that appears in several places counts with its full depth at each): a deeper result fails with `SERIALIZATION_ERROR`, deeper arguments throw the `RangeError`, circular arguments throw a `TypeError`, and a circular result fails with `SERIALIZATION_ERROR`. The result and the arguments are also limited to 64 MiB of JSON, counted with every reference to a shared value in full (as the JSON encoding repeats it): an object reused at every level, such as `x = {a: x, b: x}` repeated sixty times, is tiny in memory but 2^60 values once encoded. A larger result fails with `SERIALIZATION_ERROR` ("too large to serialize"), larger arguments throw a `RangeError`. Changing a prototype (`Object.setPrototypeOf`, `Reflect.setPrototypeOf`, `__proto__`) so that it forms a cycle through a `Proxy` (its target or handler) throws `TypeError: Cyclic __proto__ value` (`Reflect.setPrototypeOf` returns `false`), as it already does for a cycle of ordinary objects. A proxy whose handler has a `setPrototypeOf` trap runs that trap as usual (what the trap itself changes is checked the same way); when the trap is defined through a getter or on a proxy, or a proxy in front of it in the chain has such a trap (whose code could remove the inner trap first), the change is checked as if every proxy forwarded it to its target. The check is repeated once the change is made: if script code that ran during it (a trap getter, for example) linked part of a cycle that the change then completes, the change is undone (the object's previous prototype is restored, or `null` when that would close a cycle too) and refused the same way. A prototype change on a chain of more than 65,536 proxies, or one whose prototype graph is that large, throws `RangeError: Maximum prototype chain length exceeded`. A BigInt counts toward the 64 MiB with the length of its decimal text. An array's missing elements (holes, as in `new Array(n)` or after `a.length = n`) are limited to 1,048,576 per result or per tool-call arguments, since exporting each one costs memory the array itself does not hold: more fails the same way as a result or arguments that are too large. These limits keep a script from overflowing the process stack, which would end the whole proxy rather than the one execution.
- **Source size:** a script, and any string passed to `eval`, `Function` or the async/generator function constructors, may contain at most 100,000 operator tokens (ASCII punctuation characters, counted everywhere including inside strings and comments, plus the keywords `typeof`, `void`, `delete`, `await`, `yield`, `new`, `in`, `instanceof`, `else` and `do`). An ordinary script has a few thousand; the limit is reached at roughly 250-400 KB of source. TypeScript source is counted more strictly before it is transpiled: every word (identifier, keyword, number) counts as a token too, because TypeScript has operators that nest without punctuation (`keyof keyof T`, `a is a is ...`), so the same limit is reached at roughly half the source size. In TypeScript, every non-ASCII character other than a letter, digit or combining mark (a non-breaking space, U+2028/U+2029, U+FEFF, typographic punctuation, emoji, ...) also counts as a token of its own. A script over it fails with `SYNTAX_ERROR` before it is compiled; `eval` and the constructors throw a catchable `RangeError`. TypeScript source over 4,096 tokens is transpiled without whitespace (on one line), so line and column numbers in its errors refer to that single line. The parser and compiler recurse once per level of nesting, and this bounds that nesting. To enforce it on every `eval`, `eval` always runs as an indirect (global-scope) eval: code it runs cannot see the calling function's local variables. The `Function` constructors also require their parameters and body to form one function, as the language specification does: arguments that close the function early, such as a body `}); f(); (function(){`, throw a `SyntaxError` ("Function constructor arguments must form a single function") instead of running the code after the function.

`code_execution_max_parallel` is hot-reloaded and applies to executions that start after the change. It is not a request-level option: a script overrides it per batch with `call_tools(requests, {max_parallel})`, so precedence is per-batch override > `code_execution_max_parallel` > built-in 8.

**Per-Request Overrides:**
```javascript
{
  "code": "...",
  "input": {...},
  "options": {
    "timeout_ms": 60000,              // Override timeout for this request
    "max_tool_calls": 20,             // Limit tool calls for this request
    "allowed_servers": ["github"]     // Restrict to specific servers
  }
}
```

### Quarantine Integration

Code execution **respects existing MCPProxy security features**:
- Quarantined servers cannot be called via `call_tool()`
- Server enable/disable settings are enforced
- Authentication requirements are preserved
- Every upstream tool call a script makes that reaches authorization or dispatch is recorded as a first-class activity record, best-effort (a saturated event bus can drop one; a `call_tool()` refused with `MAX_TOOL_CALLS_EXCEEDED` writes none); a dispatched sub-call, or one a policy check refuses to send or to retry (status `blocked`, which can follow a first attempt that reached the upstream; after an expired upstream session was restored, a retry skipped because the tool is not read-only, or because an unpinned call's tool identity changed, is an `error` row, while a tool identity change found before the first send (pinned or not) or before a pinned call's retry is `blocked`, and a response blocked by output sanitisation is an `error` row next to a separate `blocked` policy decision), carries a `parent_id` linking it to the `code_execution` run — drill in with `mcpproxy activity list --parent-id <request_id>`. A sub-call shed at admission (`queue_full` or `queue_timeout` on an upstream or proxy-wide queue, or `rate_limited` by a per-token limit) is written directly (not through the event bus, so saturation cannot drop it) with status `rejected` and no `parent_id`; other admission failures, such as an unavailable server, are linked `error` rows, and a send or retry refused by an authorization, profile or policy check is a linked `blocked` row (session-restore outcomes as above; any refusal raised inside the send itself (the review-state re-check made as the request goes out, which does not re-evaluate profile rules, or the identity and pinned-generation checks) on a server connection instance retired while that send was in flight is an `error` row, while refusals from the checks right after the slot wait stay `blocked`); see [Activity Log](/features/activity-log) for tracing them

## Getting Started

### 1. Enable the Feature

Edit your configuration file (`~/.mcpproxy/mcp_config.json`):

```json
{
  "enable_code_execution": true,
  "mcpServers": [
    {
      "name": "github",
      "url": "https://api.github.com/mcp",
      "protocol": "http",
      "enabled": true
    }
  ]
}
```

### 2. Restart MCPProxy

```bash
pkill mcpproxy
mcpproxy serve
```

### 3. Test with CLI

```bash
# Simple JavaScript test
mcpproxy code exec --code="({ result: input.value * 2 })" --input='{"value": 21}'

# TypeScript test
mcpproxy code exec --language typescript --code="const x: number = 42; ({ result: x })"

# Call upstream tool
mcpproxy code exec --code="call_tool('github', 'get_user', {username: input.user})" --input='{"user":"octocat"}'
```

### 4. Use from LLM Agent

The `code_execution` tool will appear in the tools list when an LLM agent connects to MCPProxy:

```json
{
  "name": "code_execution",
  "description": "Execute JavaScript or TypeScript code that orchestrates multiple upstream MCP tools...",
  "inputSchema": {
    "type": "object",
    "properties": {
      "code": {"type": "string", "description": "JavaScript or TypeScript source code..."},
      "script": {"type": "string", "description": "Name of a STORED script to execute instead of sending code inline (Spec 097)..."},
      "language": {"type": "string", "enum": ["javascript", "typescript"], "description": "Source language; defaults to javascript. TypeScript types are stripped before execution (GA, Spec 033 FR-001)."},
      "input": {"type": "object", "description": "Input data accessible as global input variable..."},
      "options": {"type": "object", "description": "Execution options..."}
    }
  }
}
```

Neither `code` nor `script` is schema-`required`: JSON Schema cannot express
"exactly one of", so the tool enforces it and rejects a call that supplies both
or neither.

## Stored Scripts

Sending a long workflow inline costs its full token count on every run, retry,
and parameter tweak. A **stored script** is that workflow kept on the server —
a `<name>.js` / `<name>.ts` file in the `scripts/` directory next to the active
configuration file — invoked by name:

```json
{
  "name": "code_execution",
  "arguments": {
    "script": "fetch-prs",
    "input": {"owner": "acme", "repo": "api"}
  }
}
```

Everything else is identical to an inline call: same sandbox, same
`allowed_servers` / `max_tool_calls` / `timeout_ms` handling, same quarantine and
permission enforcement, same activity and history records (which store the
executed source exactly as they do for inline code, plus the script name).
`script` changes only where the source text comes from.

### 1. Author a script

```bash
mkdir -p ~/.mcpproxy/scripts
cat > ~/.mcpproxy/scripts/fetch-prs.js <<'JS'
var rs = call_tools([1, 2, 3].map(function (n) {
  return {server: "github", tool: "get_pull_request",
          args: {owner: input.owner, repo: input.repo, pullNumber: n}};
}));
({titles: rs.map(function (r) { return r.ok ? JSON.parse(r.result.content[0].text).title : "ERR"; })});
JS
```

The directory is derived from the **active config file**, not from `--data-dir`:
with the default `~/.mcpproxy/mcp_config.json` it is `~/.mcpproxy/scripts/`, and
with `--config /etc/mcpproxy/mcp_config.json` it is `/etc/mcpproxy/scripts/`.
mcpproxy never creates the directory itself — an absent one simply means "no
scripts".

### 2. Run it

```bash
mcpproxy code scripts list
mcpproxy code exec --script fetch-prs --input='{"owner":"acme","repo":"api"}'
```

`--script` is mutually exclusive with `--code` and `--file`. In both daemon and
standalone mode the CLI sends the **name**; the daemon (or the in-process
handler) is the only thing that resolves it, so every surface agrees on what a
name means.

### Naming and file rules

| Rule | Value |
|------|-------|
| Name | 1-64 characters of `A-Za-z0-9_-`, case-sensitive |
| Path | never — a name with a separator, `..`, or a dot is rejected before any filesystem access |
| Extension | lowercase `.js` or `.ts` only (`.JS`, `.mjs`, `.jsx` are not scripts) |
| Language | derived from the extension; an explicit `language` that contradicts it is an error |
| Size | 1 byte to 256 KB — empty and oversized files are rejected |
| File type | regular files only; a symlink at the script path is rejected |
| Ambiguity | `name.js` **and** `name.ts` both present → the call fails naming both |

Files that break the name or extension rules are ignored by listings and
unreachable by invocation — they are not scripts.

> **Confinement**: the name is validated *before* the filesystem is touched, so
> a valid name cannot traverse out of the scripts directory by construction. On
> top of that, the file is opened with symlink-following disabled (atomically on
> Unix via `O_NOFOLLOW`; a checked policy on Windows, where creating symlinks
> requires elevation). The scripts directory itself may be a symlink — it is
> operator-controlled.

### Editing without a restart

Each invocation performs exactly one open and one bounded read; there is no
cache and no file watcher, so there is nothing to invalidate. Edit by **atomic
replace** — write a temporary file and `rename` it over the script — and the
next invocation runs the new content:

```bash
tmp=$(mktemp ~/.mcpproxy/scripts/.fetch-prs.XXXXXX)
cat > "$tmp" <<'JS'
({updated: true});
JS
mv "$tmp" ~/.mcpproxy/scripts/fetch-prs.js   # atomic within the same filesystem
```

Adding or deleting a file is reflected on the next invocation or listing
(for an agent token on Linux, after the next index refresh — see
[Discovering script names](#discovering-script-names)).
Editing a script **in place** while it is being invoked is the one unsupported
case: the run gets whatever the read returned (validated, but unspecified).

### Discovering script names

```bash
mcpproxy code scripts list          # human-readable, always names the directory it read
mcpproxy code scripts list -o json  # {"dir": "...", "scripts": [{"name","paths","status"}]}
```

```bash
curl -H "X-API-Key: $KEY" http://127.0.0.1:8080/api/v1/code/scripts
```

Both are administrator views: the REST listing answers only the admin API key
(or the tray over the local socket) and refuses an agent token with `403`.

MCP clients do not get a listing tool — registrations are static, so an embedded
list would go stale. For **administrators** (the admin API key, the tray over the
local socket, an in-process caller — and, under the default
`require_mcp_auth: false`, an unauthenticated `/mcp` client, which the proxy
treats as an administrator for backward compatibility) discovery is
**error-driven** instead:
invoking a name that does not exist returns an error listing the first 20
available names alphabetically plus the total, so the current name set is
recovered from a single failed call.

```text
Cannot execute stored script: stored script "fetch-pr" not found in
/Users/me/.mcpproxy/scripts. Available scripts (3): daily-report, fetch-prs, triage
```

**Enumeration is administrator-only.** An
[agent token](https://docs.mcpproxy.app/features/agent-tokens/) — whatever its
server scope, even `--servers "*"` — must already know the script name. Its
not-found error names neither the other stored scripts, nor how many there are,
nor the directory, and it is byte-for-byte the same whether the directory is
empty or full, so a failed call cannot be used to probe what is stored — and
the proxy does not read the directory on its behalf at all — it probes the
requested name's two candidate files and nothing else — so the refusal's cost
does not grow with the number of stored scripts. (On Linux and the BSDs, which
have no single-entry call reporting how a name is spelled on disk, the scoped
resolver answers ONLY from an exact-name index of the directory that matches
its CURRENT state: built when the daemon starts, validated by one stat of
the directory per request, and refreshed by a background rebuild when that
stat finds the directory changed. No request lists the directory, cold or
warm. On Linux/BSD, every step of that per-request check — the stat, the
candidate probe, the open, and the re-check after the open — is bound to
the SAME retained directory descriptor rather than resolving the path
again for each one, so a symlink or bind mount retargeted mid-request
cannot make different steps see different directories. A call landing while
that rebuild is merely scheduled or in flight is
refused exactly like one against a directory the index has never seen —
never answered from what the index held before the change — so a rename
under a scoped caller's feet cannot have that caller's own probe fold onto
whatever now occupies the old name. Beyond that, the index only ever
*authorizes* from a stamp that is provably SETTLED — old enough (about two
seconds, the coarsest directory-timestamp granularity MCPProxy has to assume)
that no filesystem write could still land on it unseen — so a matching
generation is not, by itself, enough to trust a hit; a directory whose
timestamp is younger than that refuses every scoped call, hit or miss alike,
the same fail-closed way. A script added to, or renamed within, the
directory becomes callable by agent tokens once the index has both
refreshed AND settled — typically milliseconds for the refresh, up to about
two seconds to settle; retry a call refused in that window — while
administrators see the change immediately. Every platform — Linux, the
BSDs, darwin and Windows alike — answers from this same index, so a name
that is merely a case-variant of a stored one and a name that is not stored
at all cost the same: both are plain index misses. macOS/darwin adds one
extra, belt-and-suspenders check on top: after the winning candidate is
opened, MCPProxy re-reads its on-disk spelling from the open descriptor
itself (`F_GETPATH`) and compares it to what was requested, so a
case-rename racing the open is caught on the descriptor that would actually
have been read. On Windows every step — probing a candidate, opening it,
listing the directory to refresh the index — is performed relative to ONE
directory handle retained for the whole call (`NtCreateFile` with the
handle as the open's root), so a rename or a reparse point planted on the
directory itself or an ancestor cannot redirect where a "relative" open
actually lands; the post-open check then only needs to confirm the opened
descriptor's own base name (`GetFinalPathNameByHandle`), since the parent
is already structurally guaranteed by the handle-relative open itself. The
refusal itself:

```text
Cannot execute stored script: stored script "fetch-pr" not found (the stored-script
listing is available to administrators only; an agent-token caller must already
know the script name)
```

The same rule covers the other refusals: an ambiguous, empty, oversized or
unreadable script is reported to an agent token by name and reason only — no
host path, no raw OS error — while an administrator sees the full path.

Stored scripts are operator-published content: any caller allowed to run
`code_execution` can run a script it knows the name of and receive whatever the
script returns without an upstream call, while every `call_tool()` the script
makes is still checked against the caller's server scope and permission tier.
Do not put server names, credentials or other secrets in a script's source or
its constant return values — see the
[agent-token invariant](https://docs.mcpproxy.app/features/agent-tokens/#what-a-scoped-token-cannot-learn).

### No write path

Nothing in mcpproxy creates, edits, or deletes a stored script: no MCP tool, no
REST endpoint, no CLI verb. The filesystem is the sole authoring interface, so
sandboxed code that can *run* a stored workflow can never author one.

## Common Patterns

### Pattern 1: Sequential Tool Calls

```javascript
// Wrap the body in an IIFE so early-exit `return`s are legal — a bare
// top-level `return` is a SyntaxError. The IIFE's value is the result.
(() => {
  // Fetch user, then fetch their repos
  const userRes = call_tool('github', 'get_user', {username: input.username});
  if (!userRes.ok) {
    return {error: userRes.error.message};
  }

  const reposRes = call_tool('github', 'list_repos', {user: input.username});
  if (!reposRes.ok) {
    return {error: reposRes.error.message};
  }

  return {
    user: userRes.result,
    repos: reposRes.result,
    repo_count: reposRes.result.length
  };
})();
```

### Pattern 2: Conditional Logic

```javascript
(() => {
  // Try primary server, fallback to secondary
  let result = call_tool('primary-db', 'query', {sql: input.query});

  if (!result.ok) {
    // Primary failed, try backup
    result = call_tool('backup-db', 'query', {sql: input.query});
  }

  return result.ok ? result.result : {error: 'Both databases unavailable'};
})();
```

### Pattern 3: Loop with Aggregation

```javascript
(() => {
  // Fetch details for multiple items
  const results = [];
  const errors = [];

  for (const id of input.ids) {
    const res = call_tool('api-server', 'get_item', {id});

    if (res.ok) {
      results.push(res.result);
    } else {
      errors.push({id, error: res.error});
    }
  }

  return {
    success: results,
    failed: errors,
    success_count: results.length,
    error_count: errors.length
  };
})();
```

### Pattern 4: Data Transformation

```javascript
(() => {
  // Get repos and compute statistics
  const reposRes = call_tool('github', 'list_repos', {user: input.username});
  if (!reposRes.ok) return reposRes;

  const repos = reposRes.result;
  const totalStars = repos.reduce((sum, r) => sum + (r.stargazers_count ?? 0), 0);
  const languages = {};

  for (const repo of repos) {
    const lang = repo.language ?? 'Unknown';
    languages[lang] = (languages[lang] ?? 0) + 1;
  }

  return {
    total_repos: repos.length,
    total_stars: totalStars,
    avg_stars: Math.round(totalStars / repos.length),
    languages
  };
})();
```

### Pattern 5: Parallel Fan-out with call_tools

```javascript
// Independent calls — no element depends on another's result
var prs = call_tools(
  [1, 2, 3, 4, 5].map(function (n) {
    return {server: 'github', tool: 'get_pull_request',
            args: {owner: 'acme', repo: 'api', pullNumber: n}};
  }),
  {max_parallel: 5}
);

var titles = prs.map(function (r) {
  if (!r.ok) { return 'ERR: ' + r.error.code; }
  return JSON.parse(r.result.content[0].text).title;
});
({titles: titles});
```

`call_tools(requests, options)` dispatches up to `max_parallel` elements at a
time and returns one slot per request, in input order — so the batch takes about
as long as its slowest element instead of the sum of all of them. Rules:

- `requests`: array of `{server, tool, args?}`, at most 100 elements; `args`
  defaults to `{}`.
- `options.max_parallel`: integer 1-32. Defaults to `code_execution_max_parallel`
  (8). Only an own enumerable `max_parallel` is read; other option keys are
  ignored and never read.
- Each slot is the same envelope `call_tool()` returns, so a failing element
  never poisons its siblings.
- Malformed arguments (not an array, bad element shape, sparse hole, bad
  `max_parallel`, more than 100 elements) return a **single**
  `{ok: false, error: {code: "INVALID_ARGS", ...}}` envelope naming the first
  offending index, and nothing is dispatched.
- Every element costs one unit of `max_tool_calls`, checked in input order, and
  the whole batch runs inside the execution timeout.
- Use it only for **independent** calls — chained steps still belong in a
  sequential pipeline (Pattern 1).

> **Per-server limits still apply.** [Concurrency limits](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/docs/configuration.md#concurrency-limits--request-queueing)
> are enforced inside the call path, never bypassed by batching. A server with
> `max_concurrent_requests: 1` and `queue_size: 9` serializes a 10-element batch;
> the same server with **no** `queue_size` sheds the overflow as per-slot
> `queue_full` errors. Configure `queue_size` headroom (or lower `max_parallel`)
> before fanning out against a limited server.

## Error Handling

### JavaScript Errors

```javascript
// Syntax error - caught before execution
code_execution({code: "invalid javascript {"})
// Returns: {ok: false, error: {code: "SYNTAX_ERROR", message: "...", stack: "..."}}

// Runtime error - caught during execution
code_execution({code: "throw new Error('Something went wrong')"})
// Returns: {ok: false, error: {code: "RUNTIME_ERROR", message: "Something went wrong", stack: "..."}}
```

### Tool Call Errors

```javascript
(() => {
  // Tool returns error - handled in JavaScript
  var res = call_tool('github', 'get_user', {username: 'nonexistent-user-12345'});
  if (!res.ok) {
    return {error: 'User not found: ' + res.error.message};
  }
  return res.result;
})();
```

### Timeout Errors

```javascript
// Execution exceeds timeout (default: 2 minutes)
code_execution({
  code: "while(true) {}",  // Infinite loop
  options: {timeout_ms: 1000}
})
// Returns: {ok: false, error: {code: "TIMEOUT", message: "JavaScript execution timed out"}}
```

### Max Tool Calls Exceeded

```javascript
// Exceeds max_tool_calls limit
code_execution({
  code: "for (var i = 0; i < 100; i++) { call_tool('api', 'ping', {}); }",
  options: {max_tool_calls: 10}
})
// Returns: {ok: false, error: {code: "MAX_TOOL_CALLS_EXCEEDED", message: "..."}}
```

## TypeScript Support

You can write code execution scripts in TypeScript by setting the `language` parameter to `"typescript"`. TypeScript types are automatically stripped before execution using esbuild, with near-zero transpilation overhead.

### Supported TypeScript Features

- Type annotations: `const x: number = 42`
- Interfaces: `interface User { name: string; age: number; }`
- Type aliases: `type StringOrNumber = string | number`
- Generics: `function identity<T>(arg: T): T { return arg; }`
- Enums: `enum Direction { Up = "UP", Down = "DOWN" }`
- Namespaces: `namespace MyLib { export const value = 42; }`
- Type assertions: `const x = value as string`

### TypeScript via MCP Tool

```json
{
  "name": "code_execution",
  "arguments": {
    "code": "interface User { name: string; }\nconst user: User = { name: input.username };\n({ greeting: 'Hello ' + user.name })",
    "language": "typescript",
    "input": {"username": "Alice"}
  }
}
```

### TypeScript via REST API

```bash
curl -X POST http://127.0.0.1:8080/api/v1/code/exec \
  -H "Content-Type: application/json" \
  -H "X-API-Key: your-key" \
  -d '{
    "code": "const x: number = 42; ({ result: x })",
    "language": "typescript"
  }'
```

### TypeScript via CLI

```bash
mcpproxy code exec --language typescript \
  --code="const x: number = 42; ({ result: x })"
```

### Important Notes

- TypeScript support uses type-stripping only (no type checking or semantic validation)
- Valid JavaScript is also valid TypeScript, so you can always use `language: "typescript"` even for plain JS
- The transpiled output runs in the same ES2020+ goja sandbox with all existing capabilities
- Transpilation errors return the `TRANSPILE_ERROR` error code with line/column information

## Best Practices

### 1. Keep Code Simple
- Use modern JavaScript syntax (arrow functions, const/let, template literals, destructuring are all supported)
- Avoid deeply nested logic
- Prefer explicit error handling over implicit failures

### 2. Handle Errors Gracefully
```javascript
// Bad: Assumes success (and a bare top-level `return` is itself a SyntaxError)
(() => {
  var user = call_tool('github', 'get_user', {username: input.username});
  return user.result.name;  // Crashes if user.ok is false
})();

// Good: Checks response, early-exit returns kept legal inside the IIFE
(() => {
  var user = call_tool('github', 'get_user', {username: input.username});
  if (!user.ok) {
    return {error: user.error.message};
  }
  return {name: user.result.name};
})();
```

### 3. Set Appropriate Timeouts
```javascript
// Quick operations: 30 seconds
{options: {timeout_ms: 30000}}

// Multiple tool calls: 2 minutes (default)
{options: {timeout_ms: 120000}}

// Heavy processing: 5 minutes
{options: {timeout_ms: 300000}}
```

### 4. Limit Tool Calls
```javascript
// Protect against runaway loops
{
  code: "for (var i = 0; i < input.items.length; i++) { ... }",
  options: {max_tool_calls: 100}
}
```

### 5. Use Allowed Servers
```javascript
// Restrict to specific servers for sensitive operations
{
  code: "call_tool('production-db', 'delete', {id: input.id})",
  options: {allowed_servers: ["production-db"]}
}
```

## Next Steps

- **Cookbook**: See [cookbook.md](cookbook.md) for 10 TypeScript orchestration recipes (batch, fan-out, retry, pagination, rate-limit) with token/latency benchmarks
- **Examples**: See [examples.md](examples.md) for 10+ working code samples
- **API Reference**: See [api-reference.md](api-reference.md) for complete schema documentation
- **Troubleshooting**: See [troubleshooting.md](troubleshooting.md) for common issues and solutions
- **CLI Usage**: Run `mcpproxy code exec --help` for command-line testing
