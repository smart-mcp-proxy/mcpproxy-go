package registries

import (
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/experiments"
)

// RegistryEntry represents a registry in the embedded registry list
type RegistryEntry struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	URL         string      `json:"url"`
	ServersURL  string      `json:"servers_url,omitempty"`
	Tags        []string    `json:"tags,omitempty"`
	Protocol    string      `json:"protocol,omitempty"`
	Count       interface{} `json:"count,omitempty"` // number or string
	// RequiresKey marks a registry that needs an API key to be queried. When
	// true and no key is configured, SearchServers skips it with
	// ErrRegistryKeyMissing so the calling surface can mark it unavailable
	// instead of failing the whole search (FR-008).
	RequiresKey bool `json:"requires_key,omitempty"`
	// Provenance is the trust tag (MCP-866): config.RegistryProvenanceOfficial
	// for built-in defaults, config.RegistryProvenanceCustom for user-added
	// registries. Computed authoritatively by SetRegistriesFromConfig — never
	// trusted by self-assertion.
	Provenance string `json:"provenance,omitempty"`
}

// ServerEntry represents an MCP server discovered via a registry
type ServerEntry struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	URL           string `json:"url"`                       // MCP endpoint for remote server connections only
	SourceCodeURL string `json:"source_code_url,omitempty"` // URL to source code repository
	InstallCmd    string `json:"installCmd,omitempty"`      // Command to install the server locally
	ConnectURL    string `json:"connectUrl,omitempty"`      // Alternative connection URL for remote servers
	UpdatedAt     string `json:"updatedAt,omitempty"`
	CreatedAt     string `json:"createdAt,omitempty"`
	Registry      string `json:"registry,omitempty"` // Which registry this came from

	// Repository detection information
	RepositoryInfo *experiments.GuessResult `json:"repository_info,omitempty"` // Detected npm/pypi package info

	// RequiredInputs are env vars / keys the user must supply before the server
	// can run (FR-003 plumbing). Best-effort: populated either from explicit
	// registry payload fields or via a heuristic scan of the install command for
	// ${VAR} / $VAR placeholders (see DetectRequiredInputs). Empty for most
	// servers in this spec — no rich per-registry schema yet (decision O1).
	RequiredInputs []RequiredInput `json:"required_inputs,omitempty"`

	// Env is fixed environment for the added server, such as the address of a
	// service it uses. Services are the helper processes (config "services")
	// the added server depends on; adding the entry adds them too. Only the
	// built-in reference source sets them. Both are `json:"-"` because several
	// sources decode registry JSON straight into ServerEntry: a service runs a
	// command on the user's machine, so no network source may supply one.
	Env      map[string]string      `json:"-"`
	Services []config.ServiceConfig `json:"-"`

	// Popularity carries a source-NATIVE popularity signal discovered while
	// parsing this entry (Spec 110 FR-001) — currently only parseDocker's
	// pull_count → Installs. Deliberately `json:"-"`: it must never appear in
	// ServerEntry's own JSON (GET /registries/{id}/servers, search_servers),
	// which stays unchanged. BuildCatalogHit copies it into CatalogHit and
	// layers in GitHub stars from the popularity provider's cache.
	Popularity *Popularity `json:"-"`

	// Title is the source's own display title (server.json "title" for the
	// official protocol), and Version the entry's published version. Both are
	// `json:"-"` like Popularity: ServerEntry's wire JSON is unchanged. The
	// catalog reads Title for display and matching (Spec 109 D37.10) and
	// collapseOfficialVersions reads Version.
	Title   string `json:"-"`
	Version string `json:"-"`

	// isLatest records an explicit isLatest:true from the official registry's
	// publication metadata, so collapseOfficialVersions can prefer it.
	isLatest bool
}

// RequiredInput declares a single env var / key a server needs before it will
// work. Surfaces use this to prompt the user (FR-003).
type RequiredInput struct {
	Name        string `json:"name"`                  // Env var name (e.g. GITHUB_TOKEN)
	Description string `json:"description,omitempty"` // Optional human hint
	Secret      bool   `json:"secret,omitempty"`      // Mask in UI/logs when true
}
