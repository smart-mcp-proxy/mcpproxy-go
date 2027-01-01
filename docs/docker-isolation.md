# Security Isolation (Docker · Sandbox · None)

MCPProxy can confine stdio MCP servers so a malicious or buggy server cannot freely touch the host. There are **four isolation modes** — `docker`, `sandbox`, `mxc` (Windows, opt-in), and `none` — selected by `docker_isolation.mode` (global) or `isolation.mode` (per-server). This document covers them; most of it describes the **Docker** mode (the default and most capable), with the **Sandbox** mode and the **scanner behaviour under each mode** in [Isolation Modes](#isolation-modes) below.

> **Naming note:** the global config key is still `docker_isolation` for backward compatibility, but its `mode` field selects any of the three modes — it is not Docker-only.

> **New installs:** Docker isolation is turned on automatically when mcpproxy creates its initial `mcp_config.json` and a Docker daemon is reachable (`docker info` responds within 2 seconds). If Docker isn't available at first run, isolation stays off so stdio servers still work — you can enable it later from the **Security** page in the Web UI or by editing the config below.
>
> **Existing installs:** Your current `docker_isolation.enabled` value is preserved on upgrade. To turn isolation on manually, set the top-level flag in `~/.mcpproxy/mcp_config.json` (or use the Web UI toggle):
>
> ```json
> {
>   "docker_isolation": {
>     "enabled": true
>   }
> }
> ```
>
> Existing connections will re-wrap themselves in containers after the next server restart; new connections pick up isolation immediately.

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
| `sandbox` | Runs the server **natively** under a Linux [Landlock](https://docs.kernel.org/userspace-api/landlock.html) filesystem allowlist + `setrlimit` resource caps — **no Docker required**. For hosts where Docker isolation is unavailable or broken (e.g. snap-docker + AppArmor). Confines **writes** only: the server still runs as the proxy's user and can read the data directory and use the admin socket (see [Honest limitations](#honest-limitations)). | Linux 5.13+ only (Landlock). Best-effort downgrade across ABI 1–5. macOS/Windows: documented no-op ⇒ behaves like `none`. | **No** — see [Honest limitations](#honest-limitations) |
| `mxc` | Runs the server in Microsoft's [MXC](https://github.com/microsoft/mxc) sandbox. Limits writes, hides the data directory and the admin pipe, and blocks `localhost`. A separate opt-in, because **MXC sends telemetry to Microsoft that cannot be turned off**. See [Windows with MXC](features/sandbox-isolation.md#windows-with-mxc). | Recent Windows 11 updates only. Anywhere else the server does not start. | No |
| `none` | No confinement; the server runs directly on the host as the proxy's user, with the data directory and the admin socket reachable. | Everywhere. | n/a |

```json
{
  "docker_isolation": {
    "mode": "sandbox"
  },
  "mcpServers": [
    { "name": "trusted-local", "command": "uvx", "args": ["x"], "isolation": { "mode": "none" } }
  ]
}
```

### Back-compat with the legacy `enabled` flag

The older boolean `docker_isolation.enabled` (and per-server `isolation.enabled`) still works and is mapped to a mode:

- an explicit `mode` always wins;
- otherwise `enabled: true` ⇒ `docker`, `enabled: false` ⇒ `none`;
- a missing/`nil` isolation config ⇒ `none`.

Per-server precedence: explicit per-server `mode` → per-server legacy `enabled` → global `mode` → global legacy `enabled`. A per-server `mode` (e.g. `none` for a trusted server) overrides the global gate.

### Sandbox mode (Landlock)

`sandbox` mode confines a stdio server **without Docker** by applying a Linux Landlock LSM ruleset (a writable-path allowlist) plus `setrlimit` resource caps to the process before it `exec`s, then preserving the raw stdin/stdout JSON-RPC pipes. It is unaffected by `kernel.apparmor_restrict_unprivileged_userns=1` (it needs no user namespaces), which is exactly why it works where bubblewrap/userns-based sandboxes are blocked. See the spike write-up in [docs/development/sandbox-spike-mcp-34.md](development/sandbox-spike-mcp-34.md) for the mechanism comparison and PoC.

### Scanner behaviour under each mode (MCP-34.4)

The security **scanner plugins** (Spec 039) are Docker-based and, since Spec 077, belong to the **opt-in deep-scan layer** (they run only when `security.deep_scan.enabled: true`). Under a non-Docker isolation mode they cannot run at all, so MCPProxy **skips them and surfaces the skip informationally** rather than failing silently:

| Mode | Docker scanner plugins | In-process scanner (`tpa-descriptions`) | Scan result for a server with only Docker scanners |
|------|------------------------|------------------------------------------|----------------------------------------------------|
| `docker` | Run normally (when deep scan is on) | Runs | As scanned |
| `sandbox` / `mxc` / `none` | **Skipped** with an honest, mode-specific reason pointing at [`MCPX_DOCKER_SNAP_APPARMOR`](errors/MCPX_DOCKER_SNAP_APPARMOR.md) | **Still runs** | The baseline verdict is unchanged; the skip surfaces via the informational `deep_scan` descriptor |

Since Spec 077 (FR-008) a skipped or failed deep scanner **never downgrades the baseline verdict to `degraded`** — the old `security_scan.status: "degraded"` behaviour was removed. The always-emitted `deep_scan` descriptor carries the skip instead (`enabled`, `ran`, `available`, `scanners_failed[]`, `skipped_scanners[]`). The deterministic in-process `tpa-descriptions` baseline scanner is the sole source of the verdict, so a low/zero risk score from a baseline-only scan is a trustworthy result. To run the full Docker-based scanner fleet, enable deep scan and use `mode: docker` on a host with a working Docker daemon, or replace snap-docker with a distro Docker package (see the error doc).

The skip is also logged at startup:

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
`Git operation failed` ([`MCPX_DOCKER_MISSING_TOOLCHAIN`](errors/MCPX_DOCKER_MISSING_TOOLCHAIN.md)).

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

## Gotcha: global flag gates per-server opt-ins

Per-server `isolation.enabled: true` only takes effect when the global `docker_isolation.enabled` flag is also `true`. If the global flag is `false`, MCPProxy runs the server on the host even if you explicitly opted it into isolation in its per-server config.

Starting in this release, MCPProxy emits a one-time warning in the main log when it detects this configuration (look for `per-server docker isolation opt-in ignored` in `~/.mcpproxy/logs/main.log`). To actually isolate those servers, flip the global flag on.

## Reading isolation state over the API

Per-server `isolation.enabled` is a **tri-state** in the config file: `true`, `false`, or **absent** — and absent means *inherit the global setting*, not *off*.

The API surfaces both halves of that, so a client never has to guess:

| Field | Meaning |
|-------|---------|
| `isolation.enabled` | The **effective** state — is this server actually CONFINED right now, after the global setting, the per-server override, the structural gates and the host's capabilities. Always present for stdio servers. **Read-only** — see below. |
| `isolation.enabled_override` | The **raw** per-server override, exactly as persisted. **Absent = inherit.** |
| `isolation.mode_override` | The raw per-server `isolation.mode` override. Absent = inherit. |
| `isolation_effective` | `{mode, isolated, global_mode, inherited, source}` — the resolved state plus *why*. |

`isolation_effective.source` is a small, extensible vocabulary: `global`, `server-mode`, `server-opt-out`, `server-opt-in-ignored`, `not-stdio`, `already-docker`, `sandbox-unavailable`, `mxc-not-running`, `unsupported-mode`. **Treat an unrecognized value as `global`.**

`isolated` is deliberately NOT just `mode != none`. The `sandbox` mode is enforced by Landlock, which is Linux-only and absent from some kernels; where it cannot be enforced the launcher runs the server **unconfined**, so `isolated` is `false` and `source` is `sandbox-unavailable` even though `mode` stays `sandbox` (the wrapper still applies its rlimits on Linux). An `mxc` server never starts unconfined. `isolated` is `true` only while it runs in MXC; otherwise `source` is `mxc-not-running`. A mode no version implements reports `unsupported-mode`. The read surface never claims isolation the spawn path will not deliver.

> **Changed in this release (GH #1142):** `isolation.enabled` previously carried the raw override flattened to a bool, so a server that inherited global isolation — and was genuinely running in a container — was reported as `enabled: false` and displayed as unisolated everywhere. It now reports the effective state; read `enabled_override` for the raw value.

### Writing the override

Reads and writes use **different key names on purpose**. `isolation.enabled` is a derived, read-only value; the writable key is `isolation.enabled_override`, the same key reads return the raw override under. `POST /api/v1/servers` and `PATCH /api/v1/servers/{id}` accept the tri-state there:

- **omit the key** → leave the persisted override alone;
- **`null`** → clear the override, back to inheriting the global setting;
- **`true` / `false`** → set an explicit opt-in / opt-out.

Sending `isolation.enabled` on either verb returns **400**. That is deliberate: it is the effective state on the way out, so a read-modify-write client that echoed the whole isolation object back would silently convert "inherits the global setting" into a permanent explicit override — the same corruption the effective-state reporting exists to prevent. An unrecognized `mode_override` is likewise rejected with a 400 naming the accepted vocabulary, instead of being persisted and failing the next daemon start's config validation.

Only send `enabled_override` when the user actually changed it. Fields the request omits (including `log_driver`, `log_max_size`, `log_max_files`) are preserved.

> The MCP `upstream_servers` tool's `isolation_json` argument is the raw config object, so its `enabled` field is the raw tri-state there, matching the config file. Its `mode` is validated the same way.

## Telemetry

When anonymous telemetry is enabled, MCPProxy reports two Docker-related counters at daily cadence:

- `server_docker_available_bool` — whether Docker is actually invocable. Reported `true` only when the `docker` CLI is **resolvable to an absolute path** *and* `docker info --format {{.ServerVersion}}` succeeds (it does **not** fall back to a bare `docker` PATH probe, which could misreport availability when the binary is only inside the macOS app bundle — see issue #696). Cached for up to 15 minutes (5 minutes when the previous probe failed, so a late Docker-Desktop launch is picked up promptly).
- `server_docker_isolated_count` — how many of your configured stdio servers are **configured** for isolation, i.e. servers for which `ShouldIsolate()` returns true. This is a configuration metric, not a count of running containers; it goes to zero whenever the global flag is off regardless of per-server opt-ins.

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

These become key-only Docker arguments, `-e API_KEY -e DEBUG`, and the values are set in the
environment of the `docker` process, which reads them from there. The same applies to a server
whose `command` is `docker run …` itself. A value never appears in the `docker` command line, so
`ps aux` and `/proc/<pid>/cmdline`, which every local user can read, do not show it
([#1809](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/1809)). It is still visible to the
process owner and root in `/proc/<pid>/environ` of the `docker` client, and inside the container
(`docker inspect`), as any container environment variable is. `PATH` is the one value still passed
inline (`-e PATH=…`), so a configured container `PATH` is exact; it is not a secret. Whenever
`docker` is started through your login shell (it could not be resolved to an absolute path, or on
Linux with neither `DOCKER_HOST` nor `DOCKER_CONTEXT` exported), a profile that exports or unsets
one of these names before `docker` runs wins over the configured value.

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
      // Isolation automatically skipped
    }
  ]
}
```

This prevents Docker-in-Docker complications.

## Rootless Podman

`docker` isolation only needs a daemon that answers the Docker API through the `docker` CLI, and mcpproxy only shells out to that CLI. A **rootless Podman API socket** therefore works as the backend with no code change, and it is an alternative to mounting the host Docker socket (which is root-equivalent control of the host). With rootless Podman the blast radius of a compromised proxy is one unprivileged Linux user: the socket belongs to that user, not to root, so the proxy can start containers as that user and nothing else.

> **Community-verified, not CI-tested.** Both routes below were tested by [@james-crowley](https://github.com/james-crowley) ([#1705](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/1705)) on Ubuntu with Podman 5.7.0 and the stock `docker` CLI 29.9.1. There is no CI job for Podman; if a newer Podman or CLI changes the behaviour, please open an issue. The `podman-docker` shim (which makes `docker` an alias for `podman`) was not tested.

### Host-run mcpproxy

```bash
systemctl --user enable --now podman.socket      # or: podman system service --time=0 unix:///path/podman.sock
export DOCKER_HOST=unix://$XDG_RUNTIME_DIR/podman/podman.sock
mcpproxy serve
```

```json
{
  "docker_isolation": { "mode": "docker" }
}
```

- `DOCKER_HOST` has to be in **mcpproxy's own environment**: an `Environment=DOCKER_HOST=unix:///run/user/<uid>/podman/podman.sock` line in the systemd unit, or `environment:` in Compose. A value that lives only in a login-shell profile is picked up by the login-shell fallback described under [Common Issues](#common-issues), not by a direct exec.
- The availability probe (`docker info --format '{{.ServerVersion}}'`) returns the Podman version (for example `5.7.0`), so isolation reports as available.
- The isolated server runs in a container Podman creates from the usual image (for example `ghcr.io/astral-sh/uv:python3.13-bookworm-slim` for `python`). It does not see the proxy's data directory, its loopback is not the host's, only the image's own environment is present, and uid 0 inside the container maps to the unprivileged host user.
- Podman does not report a `docker-init`, so its containers start without [`--init`](#init-process-and-stop-timeout). Add it through `extra_args` if your Podman has an init binary (catatonit).
- If the Podman service is not running, the spawn fails with `Cannot connect to the Docker daemon at unix:///...`; start `podman.socket`.

### mcpproxy in a container with the Podman socket mounted

This is the case the Spec 111 host-socket warning is about (mounting a Docker socket into the proxy container), with a user-owned socket instead of a root-owned one. The proxy ran as a rootless Podman container from `docker.io/library/docker:cli` (static `docker` CLI and `sh`) with the user socket bind-mounted and `DOCKER_HOST=unix:///run/podman.sock` set. The host socket is `/run/user/<uid>/podman/podman.sock` (from `systemctl --user start podman.socket`), mode `660`, owned by the host user.

Whether the proxy can use the socket depends on the user mapping of the proxy container:

| Proxy container user | Result |
|---|---|
| default (root in the container is the host user) | works; `docker info` returns the Podman version |
| `--user 65532:65532` | **fails**: the socket appears as `0:0` mode `660` inside the container and 65532 has no access |
| `--userns=keep-id --user <host uid>:<host uid>` | works |
| `--user 65532:65532 --group-add keep-groups` | works; passes the host's supplementary groups through to the container (crun) |

The `group_add: [<gid>]` advice for the host Docker socket (a `docker` group GID, see [Spec 111](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/specs/111-personal-docker-image/research.md)) **does not carry over** to rootless Podman: the usable fixes are `keep-id`, `keep-groups`, or running the proxy container as its (mapped) root.

With the `keep-id` variant the proxy started a `python` isolation container as a **sibling** through the socket. The child ran as uid 0 in its own container, saw no `/data` and no socket, and its environment held only the image's own variables.

Notes:

- **`-v` paths resolve on the host.** The daemon is on the host, so a `-v` in `docker_isolation.extra_args` names a host path, not a path inside the proxy container.
- **Non-root needs a writable `HOME`.** With a non-root user and no `$HOME`, the proxy logs `mkdir /.local: permission denied` for its HTTP log; set `HOME` to a writable path.
- **The socket is the user's, not root's.** A compromised proxy can start containers as that one user and nothing else, unlike the root-equivalent host Docker socket.

## Debugging

### Check Docker Isolation Status

```bash
# Run with debug logging
mcpproxy serve --log-level=debug --tray=false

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

**`command not found: docker` on macOS (Docker Desktop installed):**
- Docker Desktop installed the default way leaves the `docker` CLI only inside
  the app bundle at `/Applications/Docker.app/Contents/Resources/bin/docker` —
  it is **not** on a standard `PATH` dir unless you ran the optional,
  admin-gated "install CLI tools" step. When mcpproxy is launched from a
  LaunchAgent / tray, the captured login-shell `PATH` may omit this directory.
- mcpproxy resolves the `docker` binary to its **absolute path** and then
  **exec's it directly** (no login-shell wrap) when spawning a Docker upstream —
  both servers that mcpproxy *isolates* into `docker run` (uvx/npx) and upstreams
  whose config `command` **is** `docker` (a user-supplied `docker run …`) — so
  the spawn bypasses `PATH` entirely and works even without the CLI-tools step.
  (The enhanced spawn `PATH` still includes the bundle bin dir as a
  belt-and-suspenders measure.) Earlier builds resolved the absolute path but
  still routed the spawn through `$SHELL -l -c "<docker> run …"`, where the
  login shell re-derived `PATH` from rc files and could drop the bundle dir —
  so the error persisted; direct exec fixes that. Direct exec is used only when
  (a) the resolved value is a verified absolute executable and (b) the docker
  daemon-config env is guaranteed without the login shell — on macOS via the
  startup login-shell hydration, or on any platform when `DOCKER_HOST` /
  `DOCKER_CONTEXT` are already exported into mcpproxy's environment. A
  non-absolute result (e.g. a shell function/alias from `command -v docker`), or
  a rootless/remote daemon on Linux whose `DOCKER_HOST` lives only in the
  login-shell rc, falls back to the `$SHELL -l` wrap (still using the resolved
  absolute path when one was found) so `docker run` keeps inheriting the daemon
  config. If you still see this error, confirm the binary exists at the bundle
  path above, or run Docker Desktop's "install CLI tools".
- `upstream_servers list` reports `docker_status.docker_path` (the resolved
  binary) and reports `docker_status.available` / per-server `docker_available`
  as `true` **only** when the CLI is actually resolvable *and* `docker info`
  succeeds. A `false` value with `docker_path: ""` means the CLI could not be
  resolved on the spawn path.

**`error getting credentials … docker-credential-desktop … not found in $PATH` on macOS (image not yet cached):**
- Docker Desktop's default `~/.docker/config.json` sets `"credsStore": "desktop"`,
  so `docker` shells out to `docker-credential-desktop` for **every** registry
  operation — even an anonymous pull of a public image. That helper lives in the
  **same bundle dir** as the docker CLI
  (`/Applications/Docker.app/Contents/Resources/bin/`), which mcpproxy's
  sanitized spawn `PATH` omits. When the isolation image isn't cached locally,
  the pull invokes the helper and fails; a pre-pulled image sidesteps it because
  `docker run` then performs no registry op (which is why direct-exec alone
  looked complete on cached images — issue #715 / MCP-2877).
- mcpproxy now **prepends the resolved docker binary's bundle dir to the child
  `PATH`** whenever `docker` resolves to an absolute path, so the spawned docker
  can exec its sibling tooling (`docker-credential-*`, `docker-compose`,
  `docker-buildx`) exactly as it would from a normal Docker Desktop shell. This
  is applied on every docker spawn path (isolated uvx/npx servers and
  user-supplied `docker run …` upstreams) and is a no-op when `docker` did not
  resolve to an absolute path. If you still see this error, confirm the helper
  exists at the bundle path above, or pre-pull the image with
  `docker pull <image>`.

## Snap-docker (AppArmor) failure mode

On Ubuntu hosts where Docker is installed via **snap**, AppArmor's profile transition fights the security flags the scanner sandbox requires (`--security-opt no-new-privileges` + a pinned AppArmor profile), so in-container commands fail with *operation not permitted*. This is the original driver for non-Docker `sandbox` mode. Symptoms, root cause, and fixes are documented in [`docs/errors/MCPX_DOCKER_SNAP_APPARMOR.md`](errors/MCPX_DOCKER_SNAP_APPARMOR.md). The related systemd/snap-confine variant for *upstream* docker servers is detected by `mcpproxy doctor` (issue #457).

Your options on such a host:

1. Replace snap Docker with a distro/upstream Docker package (full Docker mode works).
2. Set `docker_isolation.mode: "sandbox"` — stdio servers are confined natively with Landlock; Docker-based scanners are skipped and surfaced via the informational `deep_scan` descriptor without changing the baseline verdict (see [Scanner behaviour](#scanner-behaviour-under-each-mode-mcp-344)).
3. Set `security.deep_scan.disable_no_new_privileges: true` to drop the `no-new-privileges` flag from scanner containers (weakens scanner hardening; prefer 1 or 2). The deprecated top-level `security.scanner_disable_no_new_privileges` key still parses and is migrated into `security.deep_scan.disable_no_new_privileges` on load.

## Honest limitations

`sandbox` mode is deliberately scoped. Known limitations:

- **No uid/gid drop.** Dropping to an unprivileged uid/gid requires `CAP_SETUID`/`CAP_SETGID` (i.e. running as root). When mcpproxy runs unprivileged, the uid/gid drop is **best-effort and typically a no-op** — the sandboxed process keeps the launching user's identity. Landlock (filesystem) and `setrlimit` (resource caps) still apply. Docker mode does drop to a container user. This is an honest trade-off, not a bug.
- **Linux-only.** Landlock is a Linux 5.13+ feature. On older kernels the launcher degrades best-effort (fewer access-right bits enforced on ABI 1). On macOS/Windows `sandbox` is a documented **no-op** and behaves like `none`. Windows has the separate `mxc` mode.
- **Filesystem + resources only.** Landlock confines the filesystem write-allowlist; it does not provide network namespacing. Pair with care for network-sensitive servers, or use `docker` mode with `network_mode: none`.
- **`none` and `sandbox` do not hide the data directory or the Unix socket.** A stdio server runs as the proxy's user, so it can read `mcp_config.json` (holds `api_key`) and `config.db` (holds the upstream OAuth tokens, in readable form unless `oauth_token_encryption_key` is set, and even then the same user can read the key from wherever mcpproxy does), and while `enable_socket` is on it can connect to `<data-dir>/mcpproxy.sock` without a key — a sandboxed child minted an agent token over it ([#1704](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/1704)). Under an enforced Landlock `sandbox`, `/proc/<pid>/environ` is blocked, so the key is protected in the environment there, but never in `none` mode or when the sandbox degrades to unconfined (Landlock unavailable), and not on disk or over the socket in any of them. **`enable_socket: false` is the setting that matters** when a stdio server you do not fully trust runs outside `docker` isolation (headless installs lose little: the tray uses the socket, and the CLI falls back to authenticated TCP when an API key is available and the listener is plain HTTP; with `tls.enabled` the automatic fallback does not connect and the CLI needs an explicit `https://` `MCPPROXY_TRAY_ENDPOINT`); use `docker` isolation for such servers where you can; `mcpproxy doctor` warns when an enabled stdio server resolves to `none` or `sandbox` with the socket on. Verification table: [What the sandbox does not hide](features/sandbox-isolation.md#what-the-sandbox-does-not-hide).
- **Docker-based scanners do not run under `sandbox`/`mxc`/`none`.** They are skipped and the skip is surfaced via the informational `deep_scan` descriptor — it never downgrades the baseline verdict (Spec 077 FR-008). A native scanner runtime is a future enhancement (D3 option a).

## Platform support matrix

| Platform | `docker` | `sandbox` | `none` | Docker scanner plugins |
|----------|----------|-----------|--------|------------------------|
| Linux (kernel ≥ 5.13) | ✅ (needs Docker daemon) | ✅ Landlock + rlimits (no uid/gid drop) | ✅ | ✅ under `docker` (deep scan on); skipped (informational, no verdict change) under `sandbox`/`none` |
| Linux (kernel < 5.13) | ✅ (needs Docker daemon) | ⚠️ best-effort: rlimits apply, Landlock partial/unavailable | ✅ | same as above |
| macOS | ✅ (Docker Desktop) | ⚠️ no-op ⇒ effectively `none` | ✅ | ✅ under `docker`; n/a otherwise |
| Windows | ✅ (Docker Desktop) | ⚠️ no-op ⇒ effectively `none`; use [`mxc`](features/sandbox-isolation.md#windows-with-mxc) | ✅ | ✅ under `docker`; n/a otherwise |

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
