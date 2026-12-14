package registries

import (
	"maps"
	"slices"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// protocolReference is the built-in curated "reference" source. Its servers are
// shipped in-binary (no network) because the canonical @modelcontextprotocol
// reference servers currently 404 on the official registry
// (modelcontextprotocol/servers#3047). Shipping them built-in guarantees the
// basics are always discoverable, even fully offline.
//
// Its config entry uses the sentinel ServersURL "builtin://reference" purely to
// pass the "has a servers endpoint" guard; fetchServers short-circuits on the
// protocol and never performs a network request for it.
const protocolReference = "builtin/reference"

// referenceServer describes one curated reference entry. An entry with
// services is a recipe: adding it also adds the services, and the server gets
// env (usually the services' address) and depends on them.
type referenceServer struct {
	id          string
	name        string
	description string
	installCmd  string
	sourceURL   string
	env         map[string]string
	services    []config.ServiceConfig
}

// curatedReferenceServers is the static set of @modelcontextprotocol reference
// servers. All are local/stdio: InstallCmd is set and URL is left empty so the
// add-from-registry path builds a stdio transport (never a bogus http one).
var curatedReferenceServers = []referenceServer{
	{
		id:          "reference/filesystem",
		name:        "filesystem",
		description: "Secure file operations with configurable access controls.",
		installCmd:  "npx -y @modelcontextprotocol/server-filesystem",
		sourceURL:   "https://github.com/modelcontextprotocol/servers/tree/main/src/filesystem",
	},
	{
		id:          "reference/memory",
		name:        "memory",
		description: "Knowledge-graph-based persistent memory system.",
		installCmd:  "npx -y @modelcontextprotocol/server-memory",
		sourceURL:   "https://github.com/modelcontextprotocol/servers/tree/main/src/memory",
	},
	{
		id:          "reference/everything",
		name:        "everything",
		description: "Reference/test server exercising all MCP protocol features.",
		installCmd:  "npx -y @modelcontextprotocol/server-everything",
		sourceURL:   "https://github.com/modelcontextprotocol/servers/tree/main/src/everything",
	},
	{
		id:          "reference/sequentialthinking",
		name:        "sequentialthinking",
		description: "Dynamic and reflective problem-solving through thought sequences.",
		installCmd:  "npx -y @modelcontextprotocol/server-sequential-thinking",
		sourceURL:   "https://github.com/modelcontextprotocol/servers/tree/main/src/sequentialthinking",
	},
	{
		id:          "reference/fetch",
		name:        "fetch",
		description: "Web content fetching and conversion for efficient LLM usage.",
		installCmd:  "uvx mcp-server-fetch",
		sourceURL:   "https://github.com/modelcontextprotocol/servers/tree/main/src/fetch",
	},
	{
		id:          "reference/git",
		name:        "git",
		description: "Tools to read, search, and manipulate Git repositories.",
		installCmd:  "uvx mcp-server-git",
		sourceURL:   "https://github.com/modelcontextprotocol/servers/tree/main/src/git",
	},
	{
		id:          "reference/searxng",
		name:        "searxng",
		description: "Private web search through a SearXNG instance that MCPProxy runs for it in Docker.",
		installCmd:  "npx -y mcp-searxng",
		sourceURL:   "https://github.com/ihor-sokoliuk/mcp-searxng",
		env:         map[string]string{"SEARXNG_URL": "http://127.0.0.1:18888"},
		services: []config.ServiceConfig{{
			Name:    "searxng",
			Command: "docker",
			// Pinned (tag and digest) so what runs is reviewable and repeatable;
			// bump both together after checking the entrypoint path below.
			// SearXNG answers JSON only when search.formats lists it, and only
			// settings.yml can say so. The image's entrypoint keeps an existing
			// settings.yml, so this writes one first and sets a random secret.
			// On Windows the args go through the user's login shell: no
			// argument may start with "/" (Git Bash rewrites it into a Windows
			// path) or hold a '"' (cmd.exe quoting would end there).
			Args: []string{
				"run", "--rm", "-p", "127.0.0.1:18888:8080", "--entrypoint", "sh",
				"docker.io/searxng/searxng:2026.12.6-410179429@sha256:649ac027b32c7175cd21f7dfb52d2aac208a4366d8fdb5df9861320b8c377581", "-c", searxngStart,
			},
			ReadyURL: "http://127.0.0.1:18888/healthz",
		}},
	},
	{
		id:          "reference/time",
		name:        "time",
		description: "Time and timezone conversion capabilities.",
		installCmd:  "uvx mcp-server-time",
		sourceURL:   "https://github.com/modelcontextprotocol/servers/tree/main/src/time",
	},
}

// searxngStart is the shell script the searxng service runs in the
// container: a settings.yml with JSON results on and the limiter off (it is a
// private instance), a random secret, then the image's own entrypoint.
const searxngStart = `printf 'use_default_settings: true\nserver:\n  limiter: false\nsearch:\n  formats: [html, json]\n' > /etc/searxng/settings.yml && ` +
	`export SEARXNG_SECRET=$(head -c 24 /dev/urandom | base64 | tr -dc a-zA-Z0-9) && exec /usr/local/searxng/entrypoint.sh`

// referenceServers returns a fresh copy of the curated reference set as
// ServerEntry values (local/stdio, URL empty).
func referenceServers() []ServerEntry {
	servers := make([]ServerEntry, 0, len(curatedReferenceServers))
	for i := range curatedReferenceServers {
		r := &curatedReferenceServers[i]
		e := ServerEntry{
			ID:            r.id,
			Name:          r.name,
			Description:   r.description,
			InstallCmd:    r.installCmd,
			SourceCodeURL: r.sourceURL,
			Env:           maps.Clone(r.env),
		}
		for _, svc := range r.services {
			svc.Args, svc.Env, svc.DependsOn = slices.Clone(svc.Args), maps.Clone(svc.Env), slices.Clone(svc.DependsOn)
			svc.Ports, svc.Volumes = slices.Clone(svc.Ports), slices.Clone(svc.Volumes)
			e.Services = append(e.Services, svc)
		}
		servers = append(servers, e)
	}
	return servers
}
