---
title: "Native Sandbox Isolation"
sidebar_label: "Sandbox Isolation"
description: "Isolate stdio MCP servers without Docker: Landlock plus resource limits on Linux, or opt-in MXC on Windows."
---

# Native Sandbox Isolation (Linux, no Docker)

MCPProxy can isolate a stdio MCP server **without Docker** using the Linux
[Landlock LSM](https://docs.kernel.org/userspace-api/landlock.html) plus resource
limits (`setrlimit`). This is the `sandbox` isolation mode (MCP-34), built for
hosts where Docker is unavailable or broken — notably Ubuntu 24.04 with
snap-installed Docker under AppArmor. Unlike bubblewrap / user-namespace
sandboxes, Landlock does **not** require unprivileged user namespaces, so it is
not blocked by `kernel.apparmor_restrict_unprivileged_userns=1` (default on
Ubuntu 23.10+).

:::caution The sandbox confines writes, not identity
A stdio server under `sandbox` (or `none`) still runs as the proxy's user. It can
read `mcp_config.json` and `config.db` (its OAuth tokens are encrypted only when `oauth_token_encryption_key` is set, and the same user can read that key too), and while `enable_socket` is on it can
connect to the admin socket **without a key and mint itself an agent token**, in
both modes. If you run stdio servers you do not fully trust outside `docker`
isolation, **`enable_socket: false` is the setting that matters**. Details and
the verified matrix: [What the sandbox does not hide](#what-the-sandbox-does-not-hide).
:::

On Windows, `sandbox` does nothing. There is a separate, opt-in mode instead:
[Windows with MXC](#windows-with-mxc).

## Enabling

Set the isolation **mode** to `sandbox`, globally or per server:

```json
{
  "docker_isolation": { "mode": "sandbox" },
  "mcpServers": [
    { "name": "obsidian", "command": "uvx", "args": ["obsidian-mcp"],
      "isolation": { "mode": "sandbox" } }
  ]
}
```

A per-server `isolation.mode` wins over the global mode. The legacy
`docker_isolation.enabled` boolean still maps to `docker`/`none` for
back-compat; `mode` supersedes it (see MCP-34.2).

## What it enforces

- **Filesystem write allowlist.** Reads stay broad (the runtime can load
  interpreters, `node_modules`, and `site-packages` from anywhere), but **writes**
  are denied outside a small allowlist: the server's `working_dir`, the OS temp
  dir, `/dev/null`, and the common package caches (`~/.npm`, `~/.cache`,
  `~/.local/share`). Tightening reads is deferred — a read allowlist breaks
  tool discovery. (`/dev/null` is on the list because the read-only `/` rule
  does not let a confined `sh -c '… 2>/dev/null'`, Node's `stdio: "ignore"`
  or Python's `subprocess.DEVNULL` open the device for writing.)
- **Resource limits.** Core dumps are disabled (`RLIMIT_CORE=0`, so in-memory
  secrets can't spill to disk) and the descriptor table is capped
  (`RLIMIT_NOFILE`).
- **Process-group cleanup.** Reuses the existing `Setpgid` group teardown, so a
  sandboxed server and its children are killed together on disconnect.

Confinement is applied by a tiny re-exec wrapper (`mcpproxy __sandbox_exec`) that
calls Landlock/`setrlimit` and then `exec`s the real command — so the server's
stdin/stdout pass straight through with no intervening multiplexer.

## Honest limits

- **No uid/gid separation by default.** The wrapper performs a *best-effort*
  privilege drop only when it is running as root with a non-root real user. In
  the personal edition mcpproxy runs as your user (not root), so this is a
  documented no-op — real uid/gid separation needs root or `CAP_SETUID`.
- **Reads are not confined** (write-allowlist only; see above).
- **Graceful degrade.** If the kernel lacks Landlock (pre-5.13, or LSM disabled),
  the server still starts but runs **unconfined**, and the host log records a
  `DEGRADED/unconfined` diagnostic. This favors availability; use `docker` mode
  when you need a hard guarantee.
- **The data directory and the admin socket stay reachable.** In `none` and
  `sandbox` mode a stdio server runs as the proxy's user and can read the data
  directory and, if `enable_socket` is on, use the admin socket. Set
  `enable_socket: false` for headless installs and use `docker` isolation for
  servers you do not trust. Details and the verification table are in
  [What the sandbox does not hide](#what-the-sandbox-does-not-hide).
- **Snap-packaged runtimes do not start.** Landlock requires `no_new_privs`,
  and `snap-confine` needs privileges that flag forbids, so a `uvx` or `node`
  installed from a snap fails with *snap-confine is packaged without necessary
  permissions*. Use a non-snap install of the runtime (the official `uv`
  installer, a distro package, `nvm`).

## What the sandbox does not hide

Landlock confines **writes**. It does not change who the server runs as, and
it does not hide files or sockets the proxy's user can reach. Two things in
the data directory matter here:

- `mcp_config.json` holds `api_key`; `config.db` holds the upstream OAuth
  tokens, in readable form unless `oauth_token_encryption_key` is set (and the same user can read that key too). On macOS and Linux the directory is created `0700` and the files `0600`
  (creation modes; tightening existing files is best-effort; on Windows protection is the ACL the data directory inherits from its parent), but the child runs as
  the same user, so that does not help.
- `mcpproxy.sock` (on by default, `enable_socket: true`) is the local admin
  endpoint. Connections to it are trusted **without an API key**, because the
  OS already authenticated the peer as the same user — which a stdio child is.

Verified by a contributor on `main` (Linux, Landlock ABI 8) with
`enable_socket` at its default and the key passed as `MCPPROXY_API_KEY`
([#1704](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/1704)); a stdio
child ran a probe script:

| | `none` | `sandbox` (Landlock) | `docker` (rootless Podman) |
|---|---|---|---|
| Read `mcp_config.json` (has `api_key`) | read | read | not visible (data dir not mounted) |
| Read `config.db` (OAuth tokens, readable JSON unless encrypted) | read | read | not visible |
| `api_key` in the child's environment | no | no | no |
| Connect to `<data-dir>/mcpproxy.sock` with no key | **yes**, `GET /api/v1/status` returns data | **yes**, same | the socket is not visible |
| Mint a token over the socket (`POST /api/v1/tokens`, read+write+destructive, all servers) | same socket | **201, `mcp_agt_…` returned** | n/a |
| `GET /api/v1/config` over the socket | same socket | returns the config, `api_key` masked | n/a |
| Read the proxy's `/proc/<pid>/environ` (has `MCPPROXY_API_KEY`) | **yes** | **no**, permission denied (a Landlock domain cannot reach processes outside it) | n/a |

So in `sandbox` mode the environment is protected, but the unauthenticated
socket gives the child admin on its own, and hiding the files would not help.
With `enable_socket: false` the socket row disappears; the files remain
readable in `none` and `sandbox`.

What to do:

- **Set `enable_socket: false`** unless you use the tray. This is the one
  setting that closes the token-minting path in both `none` and `sandbox`; the
  tray uses the socket, and the CLI also prefers it but falls back to
  authenticated TCP when an API key is available, so a headless service
  keeps working. The automatic fallback speaks plain HTTP: with `tls.enabled` it
  does not connect, so without the socket CLI commands that need the daemon
  fail unless `MCPPROXY_TRAY_ENDPOINT` names a reachable `https://` endpoint
  whose certificate the CLI trusts.
- **Servers you do not trust**: use `docker` isolation
  (`docker_isolation.mode: "docker"`, or per-server `isolation.mode`). The
  container does not mount the data directory, so neither the files nor the
  socket are visible.
- `mcpproxy doctor` reports every enabled stdio server that resolves to `none`
  or `sandbox` while `enable_socket` is on, so a config that drifts into this
  state is visible without re-reading this page.

The same exposure applies to a server-edition container that runs stdio
children next to its `/data` volume unless Docker isolation is turned on
there.

## Windows with MXC

[MXC](https://github.com/microsoft/mxc) is Microsoft's open-source sandbox. Set
the mode to `mxc`, globally or per server, to run stdio servers in it.

:::caution MXC sends telemetry to Microsoft that cannot be turned off
Official MXC builds send
[required telemetry](https://github.com/microsoft/mxc/blob/main/docs/telemetry.md)
to Microsoft. MCPProxy's own `telemetry.enabled: false` and
`MCPPROXY_TELEMETRY=false` do **not** change that. This is why `mxc` is a mode of
its own and off by default: `mode: sandbox` and `enabled: true` never start MXC.
:::

### Turning it on

1. Install the latest Windows 11 updates. MXC needs build 26100.9278 (24H2),
   26200.9278 (25H2), 26300.9550, 28000.2804 (26H1) or later.
2. Download `mxc-release-binaries.zip` from the
   [MXC releases](https://github.com/microsoft/mxc/releases), or take the `bin`
   folder of the npm package `@microsoft/mxc-sdk`.
3. Set the environment variable `MXC_BIN_DIR` to the full path of the folder that
   holds `x64` and `arm64`. MCPProxy does not look in `PATH`. Choose a folder that
   only you and programs you trust can change.
4. Set the mode, and give the server a `working_dir` if it must change your files:

```json
{
  "mcpServers": [
    { "name": "files", "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "C:\\work\\project"],
      "working_dir": "C:\\work\\project",
      "isolation": { "mode": "mxc" } }
  ]
}
```

A server that is already running keeps its isolation until it starts again. After a
change to the global `docker_isolation.mode`, or to where MCPProxy keeps its own
files, restart your servers. An automatic reconnect also uses the new settings.

**A server that MXC cannot protect does not start.** That includes a missing
`wxc-exec.exe` and an older Windows. Its `last_error` says what to do. MCPProxy
never falls back to running it unconfined.

### What a server can do

| | `mxc` on Windows | `sandbox` on Linux |
|---|---|---|
| Write | `working_dir`, a folder of its own, and a temporary folder that MXC makes for each start | `working_dir`, the temp folder and the shared package caches |
| Read | Everything you can read, **except** [MCPProxy's own files](#what-stays-hidden) | Everything you can read |
| Admin socket or pipe | Blocked | Reachable while `enable_socket` is on |
| Internet | Yes. `network_mode: none` [turns it off](#what-does-not-work) | Yes |
| Other devices on your local network | [Do not rely on it](#what-does-not-work), in either direction | Yes |
| Programs on this PC over `localhost` | No (`network_mode: host` allows it) | Yes |

- **Own folder.** Each server has one in `%LOCALAPPDATA%\mcpproxy\mxc`, and a second
  MCPProxy with its own data directory uses other ones. It is the current folder when
  there is no `working_dir`. MCPProxy does not delete it when you remove the server.
  Delete it yourself before you give the same name to another server.
- **`npx` and `uvx`** work. Their downloads go to the server's own folder, not to
  your shared caches, because you also run what is in those outside the sandbox.
  So the first start downloads again. A variable in the server's `env`, such as
  `npm_config_cache`, wins over this.
- **Arguments** reach a program unchanged, so `%NAME%` stays as it is. Use
  `${env:NAME}` in the config instead. Only `.cmd` and `.bat` files, such as `npx`,
  start through `cmd.exe`, as without MXC. It expands `%NAME%`, can change quotes, and
  allows 8,191 characters. To avoid that, start `node` with the path of the script.
- **`network_mode`** takes `bridge` (the default), `host` or `none`. Any other
  value is refused. The other container settings, such as `memory_limit`, `image`
  and `extra_args`, have no effect.
- **HTTP and SSE servers with a `command`** need `network_mode: host`, because
  MCPProxy connects to them over a local port. They can then reach other programs
  on this PC too. If the global mode changes to or from `mxc` while you sign in to such
  a server, MCPProxy starts it again after the sign-in. If the server itself handles the
  sign-in, you may have to sign in once more.

### What stays hidden

- The data directory, and the default one (`~/.mcpproxy`) if you use another.
- The folder of the config file. If that file is a link, also the folder it leads to.
- The logs, the folder of `audit_log.path`, and `tls.certs_dir`. After a change of
  `logging.log_dir`, the old folder stays hidden until MCPProxy restarts, because
  running loggers still write to it.
- The files for the API key, the OAuth token key, `tls.key_file`, `policy_file` and
  `security.tpa_bundle_path`.
- The file behind each link that lies directly in one of these folders, such as a
  `config.db` that you moved.

If you run a second MCPProxy with its own data directory, this one does not know its
folders and cannot hide them.

### What does not work

- **Other private files stay readable**, such as `~/.ssh` and your projects. With
  internet access, a server can send them away. Use `docker` for servers that you
  do not trust.
- **The network rules have gaps in MXC itself:**
  - MXC's documentation says that the default mode blocks private addresses. On a test
    PC, one in another subnet was still reachable. So do not count on the default mode
    to protect devices on your network, or to reach them.
  - With `network_mode: none`, a server can still send data out through the Windows
    `WebClient` service while that service runs
    ([microsoft/mxc#1930](https://github.com/microsoft/mxc/issues/1930)).
  - On some Windows builds, MCPProxy cannot connect to an HTTP or SSE server in MXC,
    even with `network_mode: host`, and its start times out
    ([microsoft/mxc#2055](https://github.com/microsoft/mxc/issues/2055)).
- **`docker` commands** are refused. Set `isolation.mode: none` for them if the
  global mode is `mxc`.
- **A `working_dir`** is refused if it holds your home folder, `wxc-exec.exe` or
  `mcpproxy.exe`, if it overlaps the hidden files above, if its path goes through a
  link, or if it is on a network share.
- **Programs on a network share** or a mapped network drive are refused as `command`,
  and the search for the program skips such folders in `PATH`. MCPProxy searches outside
  the sandbox, so it would contact the other machine even with `network_mode: none`.
  Two cases remain: a link on a local drive that leads to a share, and network folders
  in the `PATH` of Windows itself. MCPProxy checks that those exist when it sets up a
  server, in every isolation mode.
- **Security scans** of an `npx` or `uvx` server read your shared cache, its
  `working_dir` or the published package, not the copy in the server's own folder. The
  report says that the copy may differ.
- **uv can fail the first time it has to download Python** itself. Install Python
  first.
- **The command and `env` together** are limited to about 24,000 characters.
- **No memory or CPU limits.**
- **Only MCP servers run in MXC.** Commands in `services` and the package
  downloads of the security scanner do not.

## Platform support

| Platform | `mode: sandbox` behavior |
|----------|--------------------------|
| **Linux** (kernel 5.13+ with Landlock) | Enforced: write-allowlist + rlimits |
| **Linux** (no Landlock) | Degraded → runs unconfined, logged |
| **macOS / Windows** | Documented **no-op** → effective `none` (Landlock is Linux-only) |

The API says so too: where the sandbox cannot be enforced, a server with
`mode: sandbox` reports `isolation.enabled: false` and
`isolation_effective.source: "sandbox-unavailable"` (its `mode` stays `sandbox`,
because on Linux the wrapper still applies its rlimits). The read surface never
claims confinement the spawn path will not deliver.

On Windows, `mode: mxc` is enforced or the server does not start. `isolated` is
`true` only while that server runs in MXC. Otherwise it is `false` and the source is
`mxc-not-running`, also for a server that has run since before you changed the mode.

See also: [Docker Isolation](/features/docker-isolation) for the Docker mode, and
the [non-Docker sandbox spike](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/docs/development/sandbox-spike-mcp-34.md) for the
mechanism evaluation.
