---
title: "Adding Servers from Registries"
sidebar_label: "Registry Add"
description: "Add an upstream server by registry and server id; the daemon derives the runnable config and quarantines it for review."
---

# Adding Servers from Registries

MCPProxy can discover MCP servers in known registries and add them as upstream
servers without you hand-constructing a `command`/`args`/`url`. You reference a
server by `(registryId, serverId)`; the daemon re-derives the runnable config
from the registry entry and adds it **quarantined** so you can review it before
it is exposed to agents.

The `serverId` is the entry's id as search returns it. When no entry has that
exact id, `<registryId>/<serverId>` is tried as well, so the built-in reference
servers, whose ids already start with `reference/`, can be added with
`mcpproxy catalog add reference/filesystem` or
`POST /api/v1/registries/reference/servers/filesystem/add`.

The same operation is available from the CLI, the REST API, and the MCP
`upstream_servers` tool. All three surfaces call one server-side core operation
(`AddServerFromRegistry`), so behaviour and error codes are identical everywhere
(spec 070, CN-001).

## Add to MCPProxy (the catalog)

The Web UI's **+ Add → Server** page, the macOS Add Server sheet and the CLI's
`mcpproxy catalog` commands are a **catalog** over every enabled registry
(each registry is a *catalog source*). One search merges the sources and ranks
the results first by how well the name matches the query (publisher match,
exact name, prefix, name token, substring or description, then namespace-only),
then official source, verified publisher, popularity, title and id. With an
empty query there is no ranked list; the catalog shows two sections instead:
Official (curated order) and Popular (sorted by popularity). Every surface
shows the same order and the same words:

- A result shows its title (the id as secondary text), publisher, a verified
  badge and the stars or installs when the source provides them.
- The button reads **Add to MCPProxy**. After the add it reads **Added ✓ · Open**
  and the server is quarantined. The CLI prints
  `Added <name> to MCPProxy (quarantined for review)`.
- Env values and headers whose names look like secrets (`*_TOKEN`, `*_KEY`,
  `*SECRET*`, `*PASSWORD*`) default to **Secret** and are stored in the OS
  keyring as `${keyring:<server>-env-<name>}`.

From the CLI see [Catalog Commands](../cli/catalog-commands.md); the
`registry search` and `registry add` commands below are deprecated aliases of
`catalog search` and `catalog add`. The REST route is
`GET /api/v1/catalog/search` ([REST API](../api/rest-api.md#catalog)) and the MCP
tool is `search_servers`.

## Recipes: servers that bring their services

Some built-in entries are recipes: a server plus the [services](services.md)
it needs. Adding `reference/searxng` adds a server named `searxng` that runs
`npx -y mcp-searxng`, with `SEARXNG_URL` set and `depends_on: ["searxng"]`,
and adds a `searxng` service that runs a private SearXNG instance in Docker on
`127.0.0.1:18888`. The Web UI card, `catalog show`, and the `services` field
of a REST catalog result or a `search_servers` item name each service before
you add.

- A service that already exists with the same command, args, env, working
  directory and `ready_url` is reused, and its other settings (such as
  `enabled`) are left as you set them.
- A different service with the same name refuses the add with
  `service_conflict` (HTTP 409) and writes nothing. Rename or remove that
  service, then add again. The services and the server are saved in one
  commit, so an add that fails writes neither. A release that pins a newer
  image counts as different from the copy an older release added, so a second
  add after an upgrade needs the old service renamed or removed first.
- A recipe's fixed env keys (`SEARXNG_URL`) cannot be overridden on the add
  (`recipe_env_fixed`, HTTP 400), since the service is started to match them.
  The recipe uses port 18888. To use another port, change it in three places
  after adding: the service's `-p` argument, its `ready_url` and the server's
  `SEARXNG_URL`.
- The server is quarantined as usual. Its services stay idle until the server
  is approved, and then start. Until then the server waits for them, so its
  tools cannot be inspected before approval. A service runs for any approved
  server that depends on its name, so a server you approved earlier with
  `depends_on: ["searxng"]` and no such service starts it as soon as the
  recipe adds it.
- A recipe counts as added only for a server that depends on its services:
  your own `npx -y mcp-searxng` server pointing at another instance does not
  stop the card from offering the recipe.
- `mcpproxy catalog search` says under its table when an entry also runs a
  service.
- Recipes cannot be added through the MCP `upstream_servers` tool
  (`recipe_not_allowed`): an agent must not start a service. Use the Web UI,
  `mcpproxy catalog add` or the REST API.
- With [Docker isolation](docker-isolation.md) on, the server runs in a
  container where `127.0.0.1` is the container itself, so it can't reach the
  service. Turn isolation off for that server with
  `"isolation": {"mode": "none"}`.

Only the built-in reference source has recipes. A service runs a command on
your machine, so a catalog source fetched over the network can never supply
one: the services and env of a recipe are not part of the registry JSON
format.

## Security model

- **The client never sends a config blob.** Only the registry reference plus
  optional overrides (`name`, `env`, `enabled`) cross the wire. The daemon
  re-derives `command`/`args`/`url` from the registry entry, so a caller cannot
  smuggle a different command or pre-approve the server (CN-001 / security
  decision D1).
- **Quarantined by default.** A freshly added server is quarantined until you
  approve it:
  ```bash
  mcpproxy review show <name>            # inspect the captured tools and scan
  mcpproxy review approve <name> --yes   # admit the server
  ```
  (`mcpproxy upstream approve` approves pending tools only; it does not admit a
  quarantined server.)
- **Required inputs are explicit.** If a registry entry declares required inputs
  (e.g. `${GITHUB_TOKEN}`) and you don't supply them, the add fails with the
  stable code `missing_required_input` and the exact input names — no partially
  configured server is persisted (FR-003).

## Discovering servers

Before adding, find the registry id and server id:

```bash
mcpproxy registry list                      # list configured registries + ids
mcpproxy registry search <query> -r <id>    # search one registry
mcpproxy registry search sqlite -r official --limit 5
```

`registry search` flags: `--registry/-r <id>`, `--tag/-t <tag>`,
`--limit/-l <n>` (default 10).

## CLI: `mcpproxy registry add`

```bash
mcpproxy registry add <registryId> <serverId> [flags]
```

Flags:

| Flag | Description |
|------|-------------|
| `--name <name>` | Override the server name |
| `--env KEY=VALUE` | Set an environment variable / required input (repeatable) |
| `--enabled` | Whether the added server is enabled (default `true`) |

Example:

```bash
mcpproxy secrets set github-token
mcpproxy registry add official io.github.example/github-mcp --env 'GITHUB_TOKEN=${keyring:github-token}'
# ✅ Added github-mcp to MCPProxy (quarantined for review — inspect with: mcpproxy review show github-mcp, then approve with: mcpproxy review approve github-mcp --yes)
```

For credentials, avoid putting a literal value in `--env`: it is a command-line argument and may be retained in shell history or exposed in process listings. Store the value with `mcpproxy secrets set github-token`, then use a quoted keyring reference such as `--env 'GITHUB_TOKEN=${keyring:github-token}'`. When stdin is a terminal, typed characters are not echoed. When stdin is not a terminal, the CLI reads the secret from stdin; use `--from-stdin` to make that mode explicit with a trusted secret source.

Notes:

- `registry add` **requires a running daemon** — the keystone op is server-side.
  If the daemon isn't running you get a `connection_failed` error telling you to
  `mcpproxy serve`.
- Use `-o json` / `-o yaml` for machine-readable output of the added server.

## REST API

Base path: `/api/v1`. Authenticate with `X-API-Key` (see
[REST API](../api/rest-api.md)).

### Add a server from a registry

```
POST /api/v1/registries/{id}/servers/{serverId}/add
```

The registry id and server id come from the URL path. The optional JSON body
carries only overrides — never a config blob:

```json
{
  "name": "github-mcp",          // optional name override
  "env": { "GITHUB_TOKEN": "…" },  // overrides + required-input values
  "enabled": true                  // optional, defaults to true
}
```

Success (`200`):

```json
{
  "success": true,
  "data": {
    "server": {
      "name": "github-mcp",
      "protocol": "stdio",
      "command": "npx",
      "args": ["github-mcp"],
      "enabled": true,
      "quarantined": true
    }
  }
}
```

Failure carries the cross-surface error code:

```json
{
  "success": false,
  "code": "missing_required_input",
  "message": "…",
  "missing_inputs": ["GITHUB_TOKEN"]
}
```

`missing_inputs` is present only for `code == "missing_required_input"`.
A recipe whose service name is taken by a different service fails with
`409` and `code: "service_conflict"`.

### Refresh a registry's cache

Drop a registry's cached server lists so the next discovery re-fetches them
(FR-007):

```
POST /api/v1/registries/{id}/refresh
```

Response:

```json
{ "registry_id": "official", "cleared": 3 }
```

`cleared` is the number of cached entries dropped.

### Browsing endpoints

- `GET /api/v1/registries` — list registries.
- `GET /api/v1/registries/{id}/servers` — search a registry's servers.

## MCP tool

Use the built-in `upstream_servers` tool with `operation: "add_from_registry"`:

| Parameter | Required | Description |
|-----------|----------|-------------|
| `registry` | yes | Registry id (e.g. `official`). Discover via the `list_registries` / `search_servers` tools |
| `id` | yes | Server id within the registry |
| `name` | no | Name override |
| `env_json` | no | JSON object of env / required-input values, e.g. `{"GITHUB_TOKEN":"…"}` |
| `enabled` | no | Defaults to `true`; pass `false` to add disabled |

The server re-derives the runnable config and quarantines it. On a missing
required input the tool returns a structured error result with the same `code`
and `missing_inputs` as the REST and CLI surfaces (CN-001).

## See also

- [CLI management commands](../cli/management-commands.md)
- [Catalog commands](../cli/catalog-commands.md)
- [Security & quarantine](security-quarantine.md)
- [Search & discovery](search-discovery.md)
- [REST API reference](../api/rest-api.md)
