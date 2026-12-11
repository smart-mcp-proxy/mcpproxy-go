---
id: services
title: Services
sidebar_label: Services
sidebar_position: 15.5
description: Let MCPProxy keep helper processes running for your MCP servers, such as a SearXNG container or a kubectl port-forward to a database. A server that uses a service waits for it to be ready, connects once it is, and disconnects when it stops.
keywords: [services, long-running process, docker container, kubectl port-forward, searxng, depends_on, ready_url, dependencies]
---

# Services

Some MCP servers only work while something else is running. `mcp-searxng` needs a SearXNG instance, a Postgres MCP server needs a `kubectl port-forward` to the database, and several servers may share one local container. A **service** is such a helper process. MCPProxy starts it when a server needs it, keeps it running, restarts it when it exits, and stops it when no enabled server depends on it anymore. A service marked `always_on` runs whenever it is enabled, with or without servers.

A server names the services it needs in its own `depends_on`, so the dependency stays with the server when you rename it or edit it through the `upstream_servers` tool. The server waits for them: it does not connect until all of them are ready, it shows **Waiting for service &lt;name&gt;** meanwhile, and it disconnects when one stops. Once the service is ready again the server reconnects on its own.

:::tip When the process is the MCP server itself
If the command you want to run *is* the MCP endpoint (an HTTP MCP server, or a port-forward straight to one), you don't need a service: give the server a `command` and an HTTP `url`, and MCPProxy launches it for you. Services are for what a server talks to, not for the server.
:::

## Example: SearXNG for mcp-searxng

The quickest way is the catalog: add `reference/searxng` (**+ Add → Server** in the Web UI, or `mcpproxy catalog add reference/searxng`). It adds the server and a `searxng` service that writes its own settings file in the container, so there is nothing to prepare. See [Recipes](registry-add.md#recipes-servers-that-bring-their-services).

To set it up by hand instead, SearXNG answers the JSON API only when `json` is in `search.formats`, so put a small settings file next to your config, for example `~/searxng/settings.yml`:

```yaml
use_default_settings: true
search:
  formats: [html, json]
server:
  secret_key: "generate-your-own"
  limiter: false
```

Then add the service and the server that uses it to `mcp_config.json`:

```json
{
  "services": [
    {
      "name": "searxng",
      "command": "docker",
      "args": ["run", "--rm", "-p", "127.0.0.1:8888:8080",
               "-v", "/home/me/searxng:/etc/searxng", "docker.io/searxng/searxng"],
      "ready_url": "http://127.0.0.1:8888/healthz"
    }
  ],
  "mcpServers": [
    {
      "name": "searxng-search",
      "command": "npx",
      "args": ["-y", "mcp-searxng"],
      "env": { "SEARXNG_URL": "http://127.0.0.1:8888" },
      "depends_on": ["searxng"],
      "enabled": true
    }
  ]
}
```

The container starts with MCPProxy, `searxng-search` connects once `/healthz` answers, and disabling `searxng-search` stops the container.

This example needs Docker isolation off for `searxng-search`: with isolation on, `npx` runs in a container where `127.0.0.1:8888` is not the host.

A `ready_url` with a user name, password, query string or fragment is refused: the address shows in the services list and in server health. An `https://` `ready_url` on this machine (`127.0.0.1`, `::1`, `localhost`) is probed without verifying its certificate, so a self-signed service works and the status code decides. Anywhere else the certificate must verify; otherwise use `tcp://host:port`.

## Example: a port-forward to a database

```json
{
  "name": "orders-db",
  "command": "kubectl",
  "args": ["port-forward", "-n", "shop", "svc/orders-postgres", "15432:5432"],
  "env": { "KUBECONFIG": "${env:KUBECONFIG}" },
  "ready_url": "tcp://127.0.0.1:15432"
}
```

and `"depends_on": ["orders-db"]` on the `orders-postgres-mcp` server.

When `kubectl` exits, for example after it loses the pod, MCPProxy starts it again and the server reconnects once the port answers. MCPProxy only watches the process: it does not probe `ready_url` again after the service is ready, so a port-forward that stays up but stops forwarding goes unnoticed.

## Services that need other services

A service can list other services in its own `depends_on`. It starts only once each of them is running (its `ready_url` answers), and whatever needs it needs them too: a server that depends on `memory-api` also starts `qdrant` when `memory-api` depends on `qdrant`. That is the shape of many Docker Compose stacks, such as [OpenMemory](https://github.com/mem0ai/mem0/blob/main/openmemory/docker-compose.yml) (its MCP server needs a Qdrant store) or self-hosted [Firecrawl](https://github.com/firecrawl/firecrawl/blob/main/docker-compose.yaml) (its API needs Redis and a Playwright service).

```json
"services": [
  {
    "name": "qdrant",
    "command": "docker",
    "args": ["run", "--rm", "-p", "127.0.0.1:6333:6333", "docker.io/qdrant/qdrant"],
    "ready_url": "http://127.0.0.1:6333/healthz"
  },
  {
    "name": "memory-api",
    "command": "…",
    "depends_on": ["qdrant"],
    "ready_url": "http://127.0.0.1:8765/"
  }
]
```

- While it waits, the service shows **Waiting for the service qdrant to run first** and runs nothing. A server that waits on it says why down the chain, for example `waiting for the service qdrant: the service is disabled`.
- Give a service that others depend on a `ready_url` (a database: its `tcp://` port). Without one it counts as running as soon as its process starts, before it accepts connections.
- The order only applies when the service starts. If `qdrant` stops later, `memory-api` keeps running (as in Docker Compose); if it exits, its restart waits for `qdrant` again.
- A name no service has, a service naming itself, and a cycle are refused when the config is saved. Deleting a service another one depends on is refused too: remove it from that service's `depends_on` first.
- A server that MCPProxy starts itself (a `command` with an HTTP `url`) waits for its services the same way: the command runs only once they are ready.

## Fields

| Field | Meaning |
|---|---|
| `name` | Required. Letters, digits, `.`, `_` and `-`, up to 64 characters. |
| `command`, `args` | Required command and its arguments. It must stay in the foreground: MCPProxy treats an exit as a failure and restarts it. For Docker use `docker run --rm`, never `-d`. |
| `env` | Extra environment variables. Values may use `${env:NAME}` and `${keyring:NAME}`. The service gets the same filtered environment as stdio servers, plus these. |
| `working_dir` | Directory the command runs in. |
| `ready_url` | When the service counts as ready: `http://` or `https://` (any answer below 500), or `tcp://host:port` (the port accepts a connection and keeps it open, so a port Docker publishes before the program in the container listens doesn't count). Without it, the service is ready as soon as the process starts. It may not contain a user name or password, because server status shows it. |
| `enabled` | `false` stops the service and keeps its servers waiting. Default `true`. |
| `always_on` | `true` keeps the service running while it is enabled, even when no enabled server depends on it. Default `false`. |
| `depends_on` | Services that must be running before this one starts ([above](#services-that-need-other-services)). Editing it does not restart a running service. |

On a server, `depends_on` lists service names. It is set like any other server field: in the file, on the server's page in the Web UI, with `PATCH /api/v1/servers/{name}` (`"depends_on": []` clears it). The `upstream_servers` tool does not set it: an agent must not choose which of your services a server starts. Changing it reconnects the server.

## When a service runs

- A service runs while it is enabled and at least one enabled server depends on it, or a service that runs depends on it. A quarantined server never counts: nothing runs on behalf of a server until it is approved, so an unapproved server cannot start a service. It stays held at the connect gate until then, which also means its tools cannot be inspected before approval; approving it starts the service. When the last such server is disabled, deleted or stops depending on it, the service stops, and the Services page shows it as **Not needed**. Set `always_on` to keep it running anyway.
- A server whose `depends_on` names no service (a typo, or a service you deleted) does not connect, and its status says so. Add the service or remove the name.
- A service that exits is restarted after 1 second, then 2, 4 and so on up to a minute. The wait goes back to 1 second once it has stayed up for a minute.
- A service that takes more than a minute to become ready is reported as a problem on the servers that wait for it, with how long it has been waiting. It keeps trying: a first image pull can take that long. A wrong `ready_url` is the usual cause.
- `ready_url` only checks that something answers, not that it is this service. If another program already holds the port (a copy you started by hand, or one left running after mcpproxy was killed), the service looks ready, then fails to bind and restarts, and its servers connect and drop each time. Stop the other program.
- Editing how a service starts (`command`, `args`, `env`, `working_dir`, `ready_url`) restarts it. Changing a server's `depends_on` or the service's `always_on` does not.

Like stdio servers, a service runs through your login shell and stops with its process tree on mcpproxy shutdown and when no server needs it. If mcpproxy is killed outright, Windows takes the service down with it (a Job Object); on macOS and Linux the process keeps running, so stop it yourself, except for a Docker container, which the next start removes (below).

### Docker containers

For `docker run` and `podman run`, MCPProxy also adds `--cidfile` and stops the container with `docker stop` (with the service's `env`, so `DOCKER_HOST` and `DOCKER_CONTEXT` apply) rather than by killing the CLI, so the container gets a clean shutdown. If mcpproxy was killed and left a container running, the next start removes it before running a new one, so its name and ports are free.

## Web UI

**Services** in the sidebar lists every service with its state, process id, uptime, restart count, the last error and the servers that use it. From there you can add, edit, enable, disable, restart and delete a service, and read the last 200 lines it wrote (mcpproxy keeps 500). A server's detail page shows the services it depends on, and you pick them under Configuration, Services. Its status says when it is waiting for one.

## REST API

All routes are administrator-only: services run commands on this machine. Agent tokens get `403`.

Credentials in `env` and `args` are masked in every answer, as they are for servers, unless `reveal_secret_headers` is on. A `PUT` that sends a masked `env` value back keeps the stored one; a masked argument is refused, so send the real value.

| Method and path | Does |
|---|---|
| `GET /api/v1/services` | List services with their status (`waiting_for` names the dependency a service waits for), `used_by`, the servers whose `depends_on` names each one, and `needed_by`, the services that do (both read-only). |
| `POST /api/v1/services` | Add a service. `409` if the name is taken. |
| `GET /api/v1/services/{name}` | One service. |
| `PUT /api/v1/services/{name}` | Replace a service. A service cannot be renamed. |
| `DELETE /api/v1/services/{name}` | Stop and remove a service. Servers that depend on it wait until a service of that name exists again. `409` while another service depends on it. |
| `POST /api/v1/services/{name}/restart` | Restart now, skipping any backoff. `409` while the service is not started. |
| `GET /api/v1/services/{name}/logs?tail=200` | The last lines of output (up to 500), with credentials masked. |

Each change of state, and each config edit to services or to a server's `depends_on`, is published on `/events` as `services.changed`, which scoped callers don't receive.
