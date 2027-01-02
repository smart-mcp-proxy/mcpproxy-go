---
id: docker-isolation
title: Security Isolation (Docker · Sandbox · None)
sidebar_label: Security Isolation
sidebar_position: 1
description: Confine MCP servers with Docker containers, native Landlock sandboxing, or no isolation
keywords: [docker, isolation, sandbox, landlock, security, containers]
---

# Security Isolation (Docker · Sandbox · None)

MCPProxy can confine stdio MCP servers so a malicious or buggy server cannot freely touch the host. There are **four isolation modes** — `docker`, `sandbox`, `mxc` (Windows, opt-in), and `none` — selected by `docker_isolation.mode` (global) or `isolation.mode` (per-server). Most of this page describes **Docker** mode (the default and most capable); see [Isolation Modes](#isolation-modes) for the native **Sandbox** mode and the scanner behaviour under each mode.

:::note
The global config key is still `docker_isolation` for backward compatibility, but its `mode` field selects any of the three modes — it is not Docker-only.
:::

## Overview

Docker isolation automatically wraps stdio-based MCP servers in Docker containers, providing:

- **Process Isolation**: Each server runs in a separate container
- **File System Isolation**: Servers cannot access host file system
- **Network Isolation**: Configurable network modes for security
- **Resource Limits**: Memory and CPU limits prevent resource exhaustion
- **Automatic Runtime Detection**: Maps commands to appropriate Docker images

## Isolation Modes

MCPProxy resolves an **isolation mode** for every stdio server. Set it globally with `docker_isolation.mode` and override per-server with `isolation.mode`:

| Mode | What it does | Where it works | uid/gid drop |
|------|--------------|----------------|--------------|
| `docker` | Wraps the server in a Docker container (process/FS/network isolation, resource limits). The default and most capable mode. | Any host with a working Docker daemon. | Yes (container user) |
| `sandbox` | Runs the server **natively** under a Linux [Landlock](https://docs.kernel.org/userspace-api/landlock.html) filesystem allowlist + `setrlimit` resource caps — **no Docker required**. For hosts where Docker isolation is unavailable or broken (e.g. snap-docker + AppArmor). Confines **writes** only: the server still runs as the proxy's user and can read the data directory and use the admin socket (see [Honest limitations](#honest-limitations)). | Linux 5.13+ only. macOS/Windows: documented no-op ⇒ behaves like `none`. | **No** — see [Honest limitations](#honest-limitations) |
| `mxc` | Runs the server in Microsoft's [MXC](https://github.com/microsoft/mxc) sandbox. Limits writes, hides the data directory and the admin pipe, and blocks `localhost`. A separate opt-in, because **MXC sends telemetry to Microsoft that cannot be turned off**. See [Windows with MXC](/features/sandbox-isolation#windows-with-mxc). | Recent Windows 11 updates only. Anywhere else the server does not start. | No |
| `none` | No confinement; the server runs directly on the host as the proxy's user, with the data directory and the admin socket reachable. | Everywhere. | n/a |

```json
{
  "docker_isolation": { "mode": "sandbox" },
  "mcpServers": [
    { "name": "trusted-local", "command": "uvx", "args": ["x"], "isolation": { "mode": "none" } }
  ]
}
```

### Back-compat with the legacy `enabled` flag

The older boolean `docker_isolation.enabled` (and per-server `isolation.enabled`) still works and is mapped to a mode:

- an explicit `mode` always wins;
- otherwise `enabled: true` ⇒ `docker`, `enabled: false` ⇒ `none`;
- a missing isolation config ⇒ `none`.

Per-server precedence: explicit per-server `mode` → per-server legacy `enabled` → global `mode` → global legacy `enabled`.

### Sandbox mode (Landlock)

`sandbox` mode confines a stdio server **without Docker** by applying a Linux Landlock LSM ruleset (a writable-path allowlist) plus `setrlimit` resource caps to the process before it `exec`s, then preserving the raw stdin/stdout JSON-RPC pipes. It needs no user namespaces, so it is unaffected by `kernel.apparmor_restrict_unprivileged_userns=1` — which is exactly why it works where bubblewrap/userns-based sandboxes are blocked (e.g. Ubuntu 24.04 with snap-docker).

### Scanner behaviour under each mode (MCP-34.4)

The security **scanner plugins** are Docker-based and, since Spec 077, belong to the **opt-in deep-scan layer** (they run only when `security.deep_scan.enabled: true`). Under a non-Docker isolation mode they cannot run at all, so MCPProxy **skips them and surfaces the skip informationally** rather than failing silently:

| Mode | Docker scanner plugins | In-process scanner (`tpa-descriptions`) | Scan result for a server with only Docker scanners |
|------|------------------------|------------------------------------------|----------------------------------------------------|
| `docker` | Run normally (when deep scan is on) | Runs | As scanned |
| `sandbox` / `mxc` / `none` | **Skipped** with an honest, mode-specific reason pointing at [`MCPX_DOCKER_SNAP_APPARMOR`](/errors/MCPX_DOCKER_SNAP_APPARMOR) | **Still runs** | The baseline verdict is unchanged; the skip surfaces via the informational `deep_scan` descriptor |

Since Spec 077 (FR-008) a skipped or failed deep scanner **never downgrades the baseline verdict to `degraded`** — the old `security_scan.status: "degraded"` behaviour was removed. The always-emitted `deep_scan` descriptor carries the skip instead: `{ "enabled": <bool>, "ran": <bool>, "available": <bool>, "scanners_failed": [...], "skipped_scanners": [...] }`. The deterministic in-process `tpa-descriptions` baseline scanner is the sole source of the verdict, so a low/zero risk score from a baseline-only scan is a trustworthy result, and the incomplete Docker coverage is reported as an informational note. To run the full Docker-based scanner fleet, enable deep scan and use `mode: docker` on a host with a working Docker daemon, or replace snap-docker with a distro Docker package (see the error doc). The skip is also logged at startup:

```
WARN  Isolation mode runs no Docker for scanner plugins; Docker-based scanners will be skipped …  {"isolation_mode": "sandbox"}
```

## Configuration

### Global Docker Isolation

Add to your `~/.mcpproxy/mcp_config.json`:

```json
{
  "docker_isolation": {
    "enabled": true,
    "memory_limit": "512m",
    "cpu_limit": "1.0",
    "timeout": "60s",
    "network_mode": "bridge",
    "registry": "docker.io",
    "default_images": {
      "python": "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
      "python3": "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
      "uvx": "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
      "pip": "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
      "pipx": "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
      "node": "node:22",
      "npm": "node:22",
      "npx": "node:22",
      "yarn": "node:22",
      "go": "golang:1.21-alpine",
      "cargo": "rust:1.75-slim",
      "rustc": "rust:1.75-slim",
      "ruby": "ruby:3.2-alpine",
      "gem": "ruby:3.2-alpine",
      "php": "php:8.2-cli-alpine",
      "composer": "php:8.2-cli-alpine",
      "binary": "alpine:3.18",
      "sh": "alpine:3.18",
      "bash": "alpine:3.18"
    },
    "extra_args": []
  }
}
```

### Configuration Options

| Field | Description | Default |
|-------|-------------|---------|
| `enabled` | Enable Docker isolation globally | `false` |
| `memory_limit` | Memory limit per container | `"512m"` |
| `cpu_limit` | CPU limit per container | `"1.0"` |
| `timeout` | Container startup timeout | `"30s"` |
| `network_mode` | Docker network mode | `"bridge"` |
| `registry` | Docker registry to use | `"docker.io"` |
| `default_images` | Runtime to image mappings. The optional `uvx-git` key (not shipped in the defaults) overrides the git-capable image used when a Python runner installs from a `git+` URL | See above |
| `extra_args` | Additional docker run arguments. They override mcpproxy's own, such as [`--init`](#init-process-and-stop-timeout) | `[]` |

### Init process and stop timeout

mcpproxy starts every isolated container with these defaults:

| Flag | When | Why |
|------|------|-----|
| `--init` | The Docker daemon reports a working `docker-init`. Never on Podman. | Runs a small init as PID 1, so the MCP server does not have to be one |
| `--stop-timeout 3` | Always | Seconds `docker stop` waits before it kills the container: the same as for a server that does not run in a container. Docker's own default is 10 |
| `--sig-proxy=false` | Unless one of these can point `docker run` at another daemon than our own `docker stop`: your login profile changes `DOCKER_HOST`, `DOCKER_CONTEXT` or `DOCKER_CONFIG`; the server's `env` sets one of them while `docker run` goes through your login shell (Linux, when mcpproxy's own environment has neither `DOCKER_HOST` nor `DOCKER_CONTEXT`), since the profile may change or unset it; or the server has a relative `DOCKER_CONFIG` and a `working_dir`. | Keeps the docker client from passing its own `SIGTERM` on, so the server gets one and not two |

An MCP server is arbitrary third-party software, and few programs are written to run as PID 1. Without an init:

- **Signals are ignored.** Linux drops a signal sent to PID 1 unless the program handles it, so `SIGTERM` does nothing and a server that ignores its closed stdin takes the whole timeout to stop.
- **Zombies pile up.** Orphaned child processes are re-parented to PID 1. A server that does not reap them keeps each one as a zombie, holding a process ID until the container ends.

The defaults come before `extra_args` on the command line and Docker uses the last occurrence of a flag, so a server can override them:

```json
{
  "mcpServers": [
    {
      "name": "s6-based-server",
      "command": "my-server",
      "isolation": {
        "image": "example/s6-overlay-image",
        "extra_args": ["--init=false", "--stop-timeout", "10"]
      }
    }
  ]
}
```

- Use `--init=false` for images whose own init must be PID 1, such as those built on **s6-overlay** or **systemd**. They refuse to start otherwise (for example `s6-overlay-suexec: fatal: can only run as pid 1`). Their own shutdown can take longer than 3 seconds, so consider a higher `--stop-timeout` as well.
- Raise `--stop-timeout` for a server that needs longer to clean up. When mcpproxy itself shuts down, it stops waiting for its servers after 10 seconds and kills the containers that are still running a few seconds later, so higher values mainly help when a single server is stopped or restarted.

Containers you define yourself (`"command": "docker", "args": ["run", …]`) are not changed: add the flags to `args` if you want them.

### Git dependencies (`uvx-git`)

The Python default image is Astral's **slim** `uv` image, which does not contain
`git`. A server installed straight from a repository —

```json
{ "name": "my-server", "command": "uvx", "args": ["--from", "my-server@git+https://github.com/o/r", "my-server"] }
```

— cannot resolve without it, and fails with `Git executable not found` /
`Git operation failed` ([`MCPX_DOCKER_MISSING_TOOLCHAIN`](../errors/MCPX_DOCKER_MISSING_TOOLCHAIN.md)).

MCPProxy detects the `git+` URL in a Python package runner's arguments and runs
that server only on a git-capable image — everyone else keeps the small slim
image. By default that is `ghcr.io/astral-sh/uv:python3.13-bookworm`, which
ships git. Set the **`uvx-git`** key to use your own mirror or a custom build:

```json
{ "docker_isolation": { "default_images": { "uvx-git": "my-registry.example/uv-git:1" } } }
```

`default_images` from your config file is merged **over** the built-in map, so a
partial map like the one above only changes the keys it lists — every other
runtime keeps its built-in image.

**Mirrored / air-gapped registries.** `uvx-git` is deliberately *not* part of
the built-in map, so its presence in your config means exactly one thing: you
chose that image, and it is used — even if you set it to the same public value
MCPProxy ships. Two things follow:

- If you set `registry`, the built-in git-capable image is pulled from **your**
  registry (`<registry>/astral-sh/uv:python3.13-bookworm`) rather than from
  `ghcr.io`.
- If you retargeted `uvx`/`python` at your own registry and never set
  `uvx-git`, the server runs on **your** image instead of MCPProxy reaching
  outside your registry for a public one, and a warning naming this key is
  logged. Point `uvx-git` at a git-capable image to get the substitution back:

```json
{ "docker_isolation": { "default_images": { "uvx-git": "mirror.internal/astral/uv:python3.13-bookworm" } } }
```

To turn the substitution off entirely, set the key to an empty string; those
servers then keep whatever `uvx`/`python` image you configured:

```json
{ "docker_isolation": { "default_images": { "uvx-git": "" } } }
```

A per-server `isolation.image` override always wins over this selection, so a
pinned image must ship git itself. `node`/`npx` need no equivalent: `node:22`
already includes git, and the substitution never applies to them.

### Per-Server Configuration

You can override isolation settings per server:

```json
{
  "mcpServers": [
    {
      "name": "custom-python-server",
      "command": "python",
      "args": ["-m", "my_server"],
      "isolation": {
        "enabled": true,
        "image": "my-custom-python:latest",
        "network_mode": "none",
        "working_dir": "/app",
        "extra_args": ["--cap-drop=ALL"]
      },
      "enabled": true
    },
    {
      "name": "no-isolation-server",
      "command": "python",
      "args": ["-m", "trusted_server"],
      "isolation": {
        "enabled": false
      },
      "enabled": true
    }
  ]
}
```

## Runtime Detection

MCPProxy automatically detects the runtime type based on the command:

### Python Environments
- `python`, `python3` → `python:3.11`
- `uvx` → `python:3.11` (includes uv package manager)
- `pip`, `pipx` → `python:3.11`

### Node.js Environments
- `node` → `node:20`
- `npm`, `npx` → `node:20`
- `yarn` → `node:20`

### Other Languages
- `go` → `golang:1.21-alpine`
- `cargo`, `rustc` → `rust:1.75-slim`
- `ruby`, `gem` → `ruby:3.2-alpine`
- `php`, `composer` → `php:8.2-cli-alpine`

### Shell/Binary
- `sh`, `bash` → `alpine:3.18`
- Unknown commands → `alpine:3.18`

## Why Full Images Instead of Slim/Alpine?

MCPProxy uses full Docker images (`python:3.11` instead of `python:3.11-slim`) because:

1. **Git Support**: Many MCP servers install packages from Git repositories using `git+https://` URLs
2. **Build Tools**: Some packages require compilation during installation
3. **System Dependencies**: Full images include common libraries needed by MCP servers

This trade-off prioritizes compatibility over image size.

## Environment Variables

Environment variables from server configuration are automatically passed to containers:

```json
{
  "mcpServers": [
    {
      "name": "api-server",
      "command": "uvx",
      "args": ["some-package"],
      "env": {
        "API_KEY": "your-secret-key",
        "DEBUG": "true"
      },
      "enabled": true
    }
  ]
}
```

These become key-only Docker arguments: `-e API_KEY -e DEBUG`. The values are passed through the Docker CLI process environment, not argv, so they do not appear in the process list. (`PATH` is the one exception and is inlined as `-e PATH=<value>`.)

## Docker-in-Docker Prevention

MCPProxy automatically skips isolation for servers that are already Docker commands:

```json
{
  "mcpServers": [
    {
      "name": "existing-docker-server",
      "command": "docker",
      "args": ["run", "-i", "--rm", "mcp/some-server"],
      "enabled": true
    }
  ]
}
```

This prevents Docker-in-Docker complications.

## Debugging

### Check Docker Isolation Status

```bash
# Run with debug logging
mcpproxy serve --log-level=debug

# Filter for isolation messages
mcpproxy serve --log-level=debug 2>&1 | grep -i "docker isolation"
```

### Monitor Docker Containers

```bash
# List MCPProxy containers
docker ps --format "table {{.Names}}\t{{.Image}}\t{{.Status}}"

# View logs from a specific container
docker logs <container-id>

# Watch container resource usage
docker stats
```

### Common Issues

**Container startup timeouts:**
- Increase `timeout` in docker_isolation config
- Check if Docker images need to be pulled
- Verify network connectivity for package installations

**Environment variables not working:**
- Check that variables are defined in server `env` section
- Use debug logging to see Docker command arguments
- Verify container has access to required environment

**Git/package installation failures:**
- Ensure using full images (`python:3.11` not `python:3.11-slim`)
- Check container logs for specific error messages
- Verify network access for package repositories

## Container Lifecycle

### Startup

When a Docker-isolated server starts:
1. MCPProxy detects runtime type (npm, uvx, python, etc.)
2. Selects appropriate Docker image
3. Runs container with stdio transport (`docker run -i`)
4. Establishes MCP connection via stdin/stdout

### Shutdown

When MCPProxy stops, containers are cleaned up with a 30-second timeout:

1. **Close stdin**: the server gets 2 seconds to exit on its own, as the MCP specification asks
2. **Graceful Stop**: `docker stop` (sends SIGTERM to the container, then SIGKILL after its [stop timeout](#init-process-and-stop-timeout), 3 seconds by default)
3. **Force Kill**: `docker kill` if `docker stop` fails

Containers are labeled with `com.mcpproxy.managed=true` for identification
and `com.mcpproxy.server=<server name>` (the raw, unsanitised name) for
ownership.

### Container ownership

Every container mcpproxy creates is named
`mcpproxy-<sanitised server name>-<4 random chars>`. The name alone does not
identify the server — `a/b` and `a-b` both sanitise to `a-b` — so every
cleanup path (the pre-start sweep for stale containers, the container
captured from `--cidfile`, the disconnect fallbacks by exact name, by name
pattern and by image name) inspects the container and stops or removes it
only when its `com.mcpproxy.server` label **and** canonical name both match
the server being cleaned up — and it re-inspects the container immediately
before every `docker stop`, `kill` or `rm -f` (the kill after a failed stop
included), never acting on an earlier listing, so a container renamed,
relabelled or replaced in between is left alone. The one exception, a
`docker run` launched for an HTTP `url`, is described below. Containers you started yourself with
`docker run --name …`, or that pre-date the label, are never touched by any
of these paths, and a container that merely shares an image with a server's
is never stopped on that server's behalf. Housekeeping records in the
per-server log carry `container_owner` (the label value read back from
Docker) so [`tail_log`](/features/agent-tokens) can attribute them to the
right server; the pre-start "Docker isolation configured" record names the
generated container name before Docker has created anything and carries no
owner. The child process's own output lines (the docker CLI's stderr
included) are written to the per-server log as the `message` field of a
`stderr` or `launcher` record marked `child_output`, never as the record
text.

Three things about the ownership rule are worth knowing:

- **Stdio servers you configure as `docker run …` yourself** (no isolation)
  get no `com.mcpproxy.server` label — MCPProxy only labels the containers
  it builds for isolation — so MCPProxy never stops or removes their
  container, not even through the `--cidfile` it injects into your command.
  Use `--rm` (and let the container exit when its stdin closes) or stop it
  by hand; earlier versions would stop it via the cidfile and, if that
  capture failed, every container on the same image, yours or not.
- **The one exception: a `docker run …` that MCPProxy launches for an HTTP
  `url`** ([locally launched servers](/configuration#locally-launched-http--sse-servers)).
  Its container has no stdin to close, and stopping the docker client does
  not stop it, so MCPProxy stops it (`docker stop`, 3 seconds) and removes
  it whenever it stops the command: on disable, removal, restart, shutdown,
  a failed start, and on the next start after a crash (Linux and macOS). It
  goes by the `--cidfile` of that launch, a new file with a random name in
  the private `<data_dir>/launcher/` directory (the system temp directory
  when there is no data directory or it cannot be created). Before touching
  the container it checks that Docker reports that file as the one the
  container was created with (by name, since a docker wrapper such as WSL's
  reports the path translated). A container whose code rewrote the file to
  name another container is therefore never acted on: the id must belong to
  the container this launch's own `docker run` created, whatever its name or
  labels. If Docker cannot be asked (the daemon is down), the file stays and
  the next start tries again. That sweep after a crash runs docker with
  MCPProxy's own environment, not the server's: a `DOCKER_HOST` or
  `DOCKER_CONTEXT` set only in the server's `env` is not honoured there, so
  remove such a container yourself.
- **Renaming a server** changes the label value a container must carry. A
  container created under the old name is no longer owned by the new one,
  so it is left alone by the pre-start sweep and must be removed manually
  (`docker rm -f`).
- **The shutdown and emergency sweeps** (every `com.mcpproxy.managed`
  container on shutdown; every one carrying this instance's id when
  shutdown fails) apply the same rule: only containers canonically owned by
  a server in the current configuration are stopped or removed — each one
  re-inspected immediately before its stop, kill or removal through the
  same check every per-server cleanup uses, so a container renamed or
  relabelled after the sweep listed it is left alone — and the
  disconnect-timeout path re-checks the ownership of the id it tracked
  before `docker rm -f`. A container that merely carries the mcpproxy
  labels — one you labelled yourself, or an orphan of a server that is no
  longer configured — is left alone and only counted in a warning, never
  named. Remove such orphans by hand (see below).

### Manual Cleanup

If a container needs manual cleanup after MCPProxy stops, inspect candidates one at a time:

```bash
# List candidate container IDs
docker ps -aq --filter "label=com.mcpproxy.managed=true"

# Check one candidate's exact labels before deciding whether it is safe to remove
docker inspect --format '{{.Id}} {{json .Config.Labels}}' <candidate-container-id>

# Only after confirming the exact orphan you intend to remove
docker rm -f <confirmed-container-id>
```

The `com.mcpproxy.managed=true` label is shared and copyable; the filter can also
match user-created, other-instance, or orphaned containers. Do not pipe all
matches to `docker rm -f` or treat that label alone as ownership proof. Remove
only an exact container ID you have confirmed is safe to delete.

See [Shutdown Behavior](/operations/shutdown-behavior) for detailed subprocess lifecycle documentation.

## Honest limitations

`sandbox` mode is deliberately scoped. Known limitations:

- **No uid/gid drop.** Dropping to an unprivileged uid/gid requires `CAP_SETUID`/`CAP_SETGID` (i.e. running as root). When mcpproxy runs unprivileged, the uid/gid drop is **best-effort and typically a no-op** — the sandboxed process keeps the launching user's identity. Landlock (filesystem) and `setrlimit` (resource caps) still apply. Docker mode does drop to a container user. This is an honest trade-off, not a bug.
- **Linux-only.** Landlock is a Linux 5.13+ feature. On older kernels the launcher degrades best-effort (fewer access-right bits enforced). On macOS/Windows `sandbox` is a documented **no-op** and behaves like `none`. Windows has the separate `mxc` mode.
- **Filesystem + resources only.** Landlock confines the filesystem write-allowlist; it does not provide network namespacing. For network-sensitive servers, use `docker` mode with `network_mode: none`.
- **`none` and `sandbox` do not hide the data directory or the Unix socket.** A stdio server runs as the proxy's user, so it can read `mcp_config.json` (holds `api_key`) and `config.db` (holds the upstream OAuth tokens, in readable form unless `oauth_token_encryption_key` is set, and even then the same user can read the key from wherever mcpproxy does), and while `enable_socket` is on it can connect to `<data-dir>/mcpproxy.sock` without a key — a sandboxed child minted an agent token over it ([#1704](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/1704)). Under an enforced Landlock `sandbox`, `/proc/<pid>/environ` is blocked, so the key is protected in the environment there, but never in `none` mode or when the sandbox degrades to unconfined (Landlock unavailable), and not on disk or over the socket in any of them. **`enable_socket: false` is the setting that matters** when a stdio server you do not fully trust runs outside `docker` isolation (headless installs lose little: the tray uses the socket, and the CLI falls back to authenticated TCP when an API key is available and the listener is plain HTTP; with `tls.enabled` the automatic fallback does not connect and the CLI needs an explicit `https://` `MCPPROXY_TRAY_ENDPOINT`); use `docker` isolation for such servers where you can; `mcpproxy doctor` warns when an enabled stdio server resolves to `none` or `sandbox` with the socket on. Verification table: [What the sandbox does not hide](/features/sandbox-isolation#what-the-sandbox-does-not-hide).
- **Docker-based scanners do not run under `sandbox`/`mxc`/`none`.** They are skipped and the skip is surfaced via the informational `deep_scan` descriptor — it never downgrades the baseline verdict (Spec 077 FR-008). A native scanner runtime is a future enhancement.

## Platform support matrix

| Platform | `docker` | `sandbox` | `none` | Docker scanner plugins |
|----------|----------|-----------|--------|------------------------|
| Linux (kernel ≥ 5.13) | ✅ (needs Docker daemon) | ✅ Landlock + rlimits (no uid/gid drop) | ✅ | ✅ under `docker` (deep scan on); skipped (informational, no verdict change) under `sandbox`/`none` |
| Linux (kernel &lt; 5.13) | ✅ (needs Docker daemon) | ⚠️ best-effort: rlimits apply, Landlock partial/unavailable | ✅ | same as above |
| macOS | ✅ (Docker Desktop) | ⚠️ no-op ⇒ effectively `none` | ✅ | ✅ under `docker`; n/a otherwise |
| Windows | ✅ (Docker Desktop) | ⚠️ no-op ⇒ effectively `none`; use [`mxc`](/features/sandbox-isolation#windows-with-mxc) | ✅ | ✅ under `docker`; n/a otherwise |

## Security Considerations

Docker isolation provides strong security boundaries but consider:

1. **Network Access**: Containers can still access the network by default
2. **Resource Limits**: Set appropriate memory/CPU limits
3. **Image Trust**: Use trusted base images from official repositories
4. **Secrets**: Environment variables are visible in container inspect output

For maximum security, consider:
- Using `"network_mode": "none"` for servers that don't need network access
- Adding `--cap-drop=ALL` to extra_args to remove Linux capabilities
- Using custom minimal images for specific use cases
