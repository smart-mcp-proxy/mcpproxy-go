---
id: catalog-commands
title: Catalog Commands
sidebar_label: Catalog Commands
sidebar_position: 8
description: "mcpproxy catalog search, show and add: find a server across every catalog source, ranked the same way as the Web UI and macOS Add Server, and add it quarantined"
keywords: [catalog, registry, search, add, quarantine, secret, cli]
---

# Catalog Commands

`mcpproxy catalog` is the CLI side of **Add Server → Catalog** in the Web UI and macOS app. It searches every enabled catalog source at once, ranks the results the same way, and adds the server you pick **quarantined** so you can review it before agents see it.

```
mcpproxy catalog
├── search [query]        Search every enabled source (no query: browse Official and Popular)
├── show <source>/<id>    Details of one entry
└── add <source>/<id>     Add the entry as a quarantined upstream server
```

All subcommands accept the global `-o table|json|yaml` flag. With `-o json` the output is the `data` object of `GET /api/v1/catalog/search`.

## catalog search

```bash
mcpproxy catalog search github
mcpproxy catalog search github --source official
mcpproxy catalog search                    # browse the Official and Popular sections
```

| Flag | Description |
|---|---|
| `--source <id>` | Narrow to one catalog source (`mcpproxy registry list` shows the ids). The filter applies before ranking and the limit |
| `--limit`, `-l <n>` | Maximum results (default 20, maximum 50) |
| `--tag`, `-t` | Not supported: catalog entries carry no tags, so a non-empty value is rejected |

Results from every source are merged and ranked: by how well the name matches the query first (the publisher equals the query, an exact name, a name prefix, a name word, then a substring or description, with a match through the namespace alone last), then official source, verified publisher (the publisher owns the source repository; generic labels such as labs, tools, mcp, dev, app and ai verify only when they exactly equal the repository owner, or the entry comes from a trusted Docker or reference source), popularity (stars or installs when the source provides them; a missing value counts as zero) and title. A source that times out is reported as unavailable and the other sources' results still print. The order is identical on REST, the Web UI, macOS and the MCP `search_servers` tool.

```
SOURCE     ID                                 TITLE                    TRANSPORT  ADDED
official   io.github.github/github-mcp-server  GitHub                   http
official   io.github.example/github-notes     GitHub Notes             stdio
community  acme/github-fork                   GitHub (community fork)  http
Found 3 results. Add one with: mcpproxy catalog add official/io.github.github/github-mcp-server
```

With no query the output has two blocks, `Popular:` first when any server has a popularity signal, then `Official:` (the curated reference servers first); an empty block is not printed. A source that did not answer prints `⚠ <source> unavailable: <reason>` after the table. When the daemon holds a recent listing of that source, its matches are shown instead, their SOURCE reads `<source> (cached)` and the line ends `; showing matches from its cached list`. The listing cache lives in the daemon, so `catalog search` without a running daemon has none. `-o json` adds `official`, `verified`, `publisher`, `popularity` and `from_cache` to every result, and `fallback` and `cached_at` to the `unavailable` entry.

## catalog show

```bash
mcpproxy catalog show official/io.github.github/github-mcp-server
```

The reference is `<source>/<id>`. It splits on the **first** slash only, because an official-registry id is itself reverse-DNS shaped and contains further slashes. The built-in reference servers' ids already start with `reference/`, so their id is the whole reference: `reference/filesystem` (the doubled `reference/reference/filesystem` also works). The output names the title, the reference, publisher, official and verified flags, transport, install URL or command, description, each required input (marked `(secret)` when its name looks like a secret) and whether the server is already added. A recipe also prints one `service:` line per service it adds, with its command. `catalog search` adds a line under its table naming the entries that also run a service, and `added` is true for a recipe only when a server depends on its services.

## catalog add

```bash
mcpproxy catalog add official/io.github.github/github-mcp-server
mcpproxy secrets set github-token
mcpproxy catalog add official/io.github.github/github-mcp-server --name gh --env 'GITHUB_TOKEN=${keyring:github-token}'
```

| Flag | Description |
|---|---|
| `--name <name>` | Override the server name |
| `--env KEY=VALUE` | Set an environment variable (repeatable) |
| `--enabled` | Whether the added server is enabled (default true) |

The command prints `Added <name> to MCPProxy (quarantined for review)`, the same wording as the Web UI's "Add to MCPProxy → Added" button. It needs a running daemon, because the add is the same server-side operation as `registry add`; the daemon re-derives the runnable config from the catalog entry and never accepts a config blob from the client. Review the server before use:

```bash
mcpproxy review show <name>
mcpproxy review approve <name>
```

### Keeping secrets out of the config

`catalog add --env` stores the value in the config file. To keep a value in the OS keyring instead, add the server by hand with `upstream add`:

```bash
mcpproxy secrets set github-token
mcpproxy upstream add github https://api.githubcopilot.com/mcp/ --header 'Authorization: Bearer ${keyring:github-token}'

mcpproxy secrets set weather-api-key
mcpproxy upstream add weather --env 'WEATHER_API_KEY=${keyring:weather-api-key}' -- npx -y weather-mcp
```

For manual setup, `mcpproxy secrets set <name>` prompts for the value without echoing typed characters when stdin is a terminal. You can also use `--from-stdin` with a trusted secret source to read the value from piped input. Reference a stored value with `${keyring:<name>}` in `--header` or `--env`; quote the reference so the shell passes it literally. The `--secret-env` and `--secret-header` flags also write values to the keyring, but take the secret as a command-line argument, which may be retained in shell history or exposed in process listings. The Web UI and macOS Add Server forms offer the same choice as a **Value · Secret** toggle that defaults to Secret for names like `*_TOKEN`, `*_KEY`, `*SECRET*` and `*PASSWORD*`. The value is masked while you type it (Show reveals it). See [Keyring Integration](/features/keyring-integration).

## Catalog sources and the older commands

`mcpproxy registry list`, `add-source`, `edit` and `remove` still manage the catalog **sources**. `registry search` and `registry add` are deprecated aliases of `catalog search` and `catalog add`: they keep working and print a one-line notice. See [Registry Add](/features/registry-add) for the REST and MCP routes and the security model.
