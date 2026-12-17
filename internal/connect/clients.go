// Package connect provides functionality to register MCPProxy as an MCP server
// in various client configuration files (Claude Code, Cursor, VS Code, Windsurf, Codex, Gemini, ZCode).
package connect

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ClientDef describes a known MCP client and its configuration file format.
type ClientDef struct {
	ID     string // Unique identifier, e.g. "claude-code"
	Name   string // Human-readable name, e.g. "Claude Code"
	Format string // File format: "json" or "toml"
	// ServerKey is the human-readable label for the config section server
	// entries live under ("mcpServers", "servers", ...), and doubles as the
	// literal top-level key for every client except those special-cased in
	// serversMapPath (e.g. ZCode's "mcp.servers" is a nested path, not a
	// literal top-level key).
	ServerKey string
	Supported bool   // Whether this client can be connected (directly or via a bridge)
	Reason    string // Explanation when Supported is false
	Note      string // Optional caveat shown for supported clients (e.g. bridge requirement)
	Bridge    bool   // Connects via a stdio bridge; Connect can create the config when absent
	Icon      string // Icon identifier for frontend use

	// ClientInfoNames lists the aliases this client is known to send as its MCP
	// `initialize` request's `clientInfo.name` (Spec 109-b). Used to match a
	// live session/activation record back to this client id (e.g. presence's
	// "connected but never seen" detection). Best-effort: recorded from public
	// client documentation and observed behavior, NOT verified here against a
	// live `initialize` from every client (this environment has no way to spin
	// up Cursor/Windsurf/etc. and inspect their handshake) — a wrong or missing
	// alias only means a client is misclassified as "never seen" one release
	// longer, never a security issue, so this is a reasonable place to make an
	// informed assumption rather than block (see source comments below).
	ClientInfoNames []string
	// ReloadHint is the per-client, human-readable instruction for making a
	// freshly-written config take effect (FR-037/FR-042): most of these
	// clients only read their MCP config at startup or on an explicit
	// reload command, so a `connect` that succeeds is not yet a client that
	// has picked up the new server. Best-effort wording (not verified against
	// a live client in this environment); see the per-client comment for its
	// source.
	ReloadHint string
	// SupportsBrowserLogin marks a client that Connect may point at its
	// per-client browser login address (`/mcp/oauth/<client-id>`, Spec 132).
	// A client is added here only after a recorded real-client check of its
	// login flow (specs/132-client-oauth-login/verification/real-clients.md);
	// the MCP SDK passing is not enough. Every other client stays false.
	SupportsBrowserLogin bool
	// OAuthRegistrationNames lists extra names this client is known to report
	// as its OAuth dynamic-registration `client_name` (Spec 132 consent page).
	// They are separate from ClientInfoNames on purpose: the registration name
	// and the MCP `clientInfo.name` are different signals, and presence
	// matching must keep using only ClientInfoNames. The consent page matches a
	// reported name against both lists.
	OAuthRegistrationNames []string
	// PreferredForRegistration breaks a tie when one reported name matches
	// several clients and no other evidence separates them (the VS Code
	// default harness).
	PreferredForRegistration bool
}

// allClients defines all known MCP client applications.
var allClients = []ClientDef{
	{
		ID:        "claude-code",
		Name:      "Claude Code",
		Format:    "json",
		ServerKey: "mcpServers",
		Supported: true,
		Icon:      "claude-code",
		// clientInfo.name observed from Claude Code's own MCP client.
		ClientInfoNames: []string{"claude-code"},
		ReloadHint:      "Run /mcp in Claude Code (or restart it) to load MCPProxy",
		// Claude Code CLI 2.1.318 completed the login flow over plain HTTP
		// loopback (real-clients.md). The only client that has.
		SupportsBrowserLogin: true,
	},
	{
		ID:        "claude-desktop",
		Name:      "Claude Desktop",
		Format:    "json",
		ServerKey: "mcpServers",
		Supported: true,
		Note:      "Connects via an mcp-remote stdio bridge (npx -y mcp-remote). Requires Node.js.",
		Bridge:    true,
		Icon:      "claude-desktop",
		// "claude-ai" is Anthropic's published clientInfo.name for the Claude
		// Desktop app's MCP client. Through the mcp-remote bridge Connect
		// writes, it arrives as "claude-ai (via mcp-remote <version>)";
		// clientidentity.AliasCandidate strips that tag before matching.
		ClientInfoNames: []string{"claude-ai", "Claude"},
		ReloadHint:      "Restart Claude Desktop to load MCPProxy",
	},
	{
		ID:              "cursor",
		Name:            "Cursor",
		Format:          "json",
		ServerKey:       "mcpServers",
		Supported:       true,
		Icon:            "cursor",
		ClientInfoNames: []string{"cursor", "cursor-vscode"},
		ReloadHint:      "Reload the Cursor window (or restart Cursor) to load MCPProxy",
	},
	{
		ID:              "windsurf",
		Name:            "Windsurf",
		Format:          "json",
		ServerKey:       "mcpServers",
		Supported:       true,
		Icon:            "windsurf",
		ClientInfoNames: []string{"windsurf"},
		ReloadHint:      "Reload the Windsurf window (or restart Windsurf) to load MCPProxy",
	},
	{
		ID:              "vscode",
		Name:            "VS Code",
		Format:          "json",
		ServerKey:       "servers",
		Supported:       true,
		Icon:            "vscode",
		ClientInfoNames: []string{"Visual Studio Code", "Visual Studio Code - Insiders", "visual-studio-code", "vscode"},
		ReloadHint:      "Run \"MCP: List Servers\" → Restart (or reload the window) in VS Code to load MCPProxy",
	},
	{
		ID:        "copilot",
		Name:      "GitHub Copilot (VS Code, Copilot CLI)",
		Format:    "json",
		ServerKey: "mcpServers",
		Supported: true,
		Icon:      "vscode",
		// VS Code's Copilot agent harness reads its MCP servers from
		// ~/.copilot/mcp-config.json, the file the Copilot CLI reads as well,
		// and not from Code/User/mcp.json. That file belongs to the older
		// Local harness, which the "vscode" client above still serves (#1896).
		//
		// Presence is matched exactly against clientInfo.name: the Copilot CLI
		// sends "copilot-cli", VS Code's agent host "vscode-agent-host" (#1959),
		// other Copilot hosts "github-copilot-developer".
		ClientInfoNames: []string{"copilot-cli", "vscode-agent-host", "github-copilot-developer", "copilot"},
		// VS Code registers as "Visual Studio Code" over OAuth on this harness
		// too (reported in #1971; the Local harness's name is unverified), so
		// the name is shared with the "vscode" client above. The Copilot harness
		// is VS Code's default, hence the preferred tie-break.
		OAuthRegistrationNames:   []string{"Visual Studio Code"},
		PreferredForRegistration: true,
		ReloadHint:               "Reload the VS Code window (or restart Copilot CLI) to load MCPProxy",
	},
	{
		ID:        "codex",
		Name:      "Codex CLI",
		Format:    "toml",
		ServerKey: "mcp_servers",
		Supported: true,
		Icon:      "codex",
		// Codex CLI's rmcp client sends "codex-mcp-client" (GH #1786).
		ClientInfoNames: []string{"codex", "codex-cli", "codex-mcp-client"},
		ReloadHint:      "Restart Codex CLI to load MCPProxy",
	},
	{
		ID:              "gemini",
		Name:            "Gemini CLI",
		Format:          "json",
		ServerKey:       "mcpServers",
		Supported:       true,
		Icon:            "gemini",
		ClientInfoNames: []string{"gemini-cli", "gemini"},
		ReloadHint:      "Restart Gemini CLI to load MCPProxy",
	},
	{
		ID:              "opencode",
		Name:            "OpenCode",
		Format:          "json",
		ServerKey:       "mcp",
		Supported:       true,
		Icon:            "opencode",
		ClientInfoNames: []string{"opencode"},
		ReloadHint:      "Restart OpenCode to load MCPProxy",
	},
	{
		ID:     "zcode",
		Name:   "ZCode",
		Format: "json",
		// Display label only — the literal access path is nested; see
		// serversMapPath.
		ServerKey: "mcp.servers",
		Supported: true,
		// ZCode also reads ~/.agents/mcp.json (top-level mcpServers) as a
		// same-scope fallback, but ONLY while ~/.zcode/cli/config.json itself
		// defines no MCP servers — the moment it defines any (including ours),
		// the fallback is ignored entirely for that scope (ZCode's own
		// diagnosing-mcp skill doc, §2/pitfall 12). So a user whose servers
		// live in .agents/mcp.json would see them silently stop loading in
		// ZCode once mcpproxy connects. Nothing is deleted or corrupted, but
		// it's worth surfacing before the user clicks Connect.
		Note:            "If your MCP servers are defined in ~/.agents/mcp.json, they will stop loading in ZCode while this entry is present in ~/.zcode/cli/config.json.",
		Icon:            "zcode",
		ClientInfoNames: []string{"zcode"},
		ReloadHint:      "Restart ZCode to load MCPProxy",
	},
}

// GetAllClients returns the definitions of all known clients.
func GetAllClients() []ClientDef {
	result := make([]ClientDef, len(allClients))
	for i := range allClients {
		result[i] = cloneClientDef(allClients[i])
	}
	return result
}

// cloneClientDef copies a ClientDef including its slice fields, so callers can
// never mutate the package-global registry through a returned value.
func cloneClientDef(c ClientDef) ClientDef {
	if c.ClientInfoNames != nil {
		c.ClientInfoNames = append([]string(nil), c.ClientInfoNames...)
	}
	if c.OAuthRegistrationNames != nil {
		c.OAuthRegistrationNames = append([]string(nil), c.OAuthRegistrationNames...)
	}
	return c
}

// FindClient looks up a client definition by ID. Returns nil if not found.
func FindClient(clientID string) *ClientDef {
	for i := range allClients {
		if allClients[i].ID == clientID {
			c := cloneClientDef(allClients[i])
			return &c
		}
	}
	return nil
}

// copilotHomeOverride returns the directory COPILOT_HOME names, or "" when the
// default ~/.copilot applies. Copilot CLI and VS Code read their user config
// from $COPILOT_HOME/mcp-config.json when the variable is set and do not also
// check ~/.copilot, so an entry written to the default would be ignored.
//
// A relative value is not followed: it resolves against the working directory
// of the process reading it, and the core does not share the client's.
func copilotHomeOverride() string {
	dir := strings.TrimSpace(os.Getenv("COPILOT_HOME"))
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Clean(dir)
}

// connectGOOS is the OS the Claude Desktop path is resolved for; a variable so
// tests can exercise the Windows branch of ConfigPath on any host.
var connectGOOS = runtime.GOOS

// claudeDesktopWindowsConfigPath resolves the Claude Desktop config on Windows.
// Classic installs use %APPDATA%\Claude; installs such as the WinGet one in
// issue #1957 keep it at %LOCALAPPDATA%\Claude-Data\claude_<id>\ and the app
// ignores the roaming file. An existing Claude-Data config wins (the newest
// when several exist), then the roaming one; with neither present the roaming
// path is returned. Precedence is deliberately NOT cross-location mtime:
// earlier MCPProxy versions wrote the roaming file the WinGet app ignores, so a
// newer roaming file is exactly the broken state of issue #1957. Known
// tradeoff: someone who moved from a WinGet to a classic install and kept the
// old Claude-Data dir gets the stale path. Not windows-tagged so it is
// testable on any OS.
func claudeDesktopWindowsConfigPath(homeDir, appData, localAppData string) string {
	if appData == "" {
		appData = filepath.Join(homeDir, "AppData", "Roaming")
	}
	if localAppData == "" {
		localAppData = filepath.Join(homeDir, "AppData", "Local")
	}
	const file = "claude_desktop_config.json"
	// ReadDir, not Glob: LOCALAPPDATA is env-derived and may contain glob
	// metacharacters ('[' is legal in a Windows user name).
	entries, _ := os.ReadDir(filepath.Join(localAppData, "Claude-Data"))
	best, bestMod := "", int64(0)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(strings.ToLower(e.Name()), "claude_") {
			continue
		}
		m := filepath.Join(localAppData, "Claude-Data", e.Name(), file)
		fi, err := os.Stat(m)
		if err != nil || fi.IsDir() {
			continue
		}
		if mod := fi.ModTime().UnixNano(); best == "" || mod > bestMod || (mod == bestMod && m < best) {
			best, bestMod = m, mod
		}
	}
	if best != "" {
		return best
	}
	return filepath.Join(appData, "Claude", file)
}

// ConfigPath returns the expected configuration file path for the given client
// on the current operating system. homeDir overrides os.UserHomeDir when non-empty
// (useful for testing).
func ConfigPath(clientID, homeDir string) string {
	if clientID == "copilot" && homeDir == "" {
		if dir := copilotHomeOverride(); dir != "" {
			return filepath.Join(dir, "mcp-config.json")
		}
	}
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return ""
		}
	}

	switch clientID {
	case "claude-code":
		return filepath.Join(homeDir, ".claude.json")

	case "claude-desktop":
		switch connectGOOS {
		case "darwin":
			return filepath.Join(homeDir, "Library", "Application Support", "Claude", "claude_desktop_config.json")
		case "windows":
			return claudeDesktopWindowsConfigPath(homeDir, os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA"))
		default: // linux
			return filepath.Join(homeDir, ".config", "Claude", "claude_desktop_config.json")
		}

	case "cursor":
		return filepath.Join(homeDir, ".cursor", "mcp.json")

	case "windsurf":
		return filepath.Join(homeDir, ".codeium", "windsurf", "mcp_config.json")

	case "vscode":
		switch runtime.GOOS {
		case "darwin":
			return filepath.Join(homeDir, "Library", "Application Support", "Code", "User", "mcp.json")
		case "windows":
			appData := os.Getenv("APPDATA")
			if appData == "" {
				appData = filepath.Join(homeDir, "AppData", "Roaming")
			}
			return filepath.Join(appData, "Code", "User", "mcp.json")
		default: // linux
			return filepath.Join(homeDir, ".config", "Code", "User", "mcp.json")
		}

	case "copilot":
		// The Copilot user config, read by VS Code's Copilot harness and by the
		// Copilot CLI: a dotfile under $HOME on every OS, unless COPILOT_HOME
		// moves it (handled above, before the home directory is resolved).
		return filepath.Join(homeDir, ".copilot", "mcp-config.json")

	case "codex":
		return filepath.Join(homeDir, ".codex", "config.toml")

	case "gemini":
		return filepath.Join(homeDir, ".gemini", "settings.json")

	case "opencode":
		return filepath.Join(opencodeConfigDir(homeDir), "opencode.json")

	case "zcode":
		// Same fixed-dotfile-under-$HOME pattern as Cursor/Windsurf: ZCode's own
		// "diagnosing-mcp" skill documents this as the one user-level config file
		// (`mcp.servers` field) on every OS — no platform app-data branching.
		return filepath.Join(homeDir, ".zcode", "cli", "config.json")

	default:
		return ""
	}
}

// DisplayPath returns path with a leading match of homeDir (or, when homeDir
// is empty, os.UserHomeDir() — %USERPROFILE% on Windows, since that is what
// os.UserHomeDir resolves through there) replaced by "~", for compact display
// in tables and UI rows (FR-037). The full path remains available via
// ConfigPath/config_path; this is cosmetic only and never changes what is
// written to disk. Returns path unchanged when it does not live under the
// home directory, or when the home directory cannot be resolved.
func DisplayPath(path, homeDir string) string {
	if path == "" {
		return path
	}
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil || homeDir == "" {
			return path
		}
	}
	homeDir = strings.TrimRight(homeDir, string(filepath.Separator))
	if homeDir == "" {
		// homeDir was exactly the filesystem root (e.g. HOME=/ in a minimal
		// container, or root's own home). TrimRight collapsed it to "", which
		// would otherwise make every absolute path match the "under home"
		// prefix below. There is no meaningful non-degenerate shortening for
		// a root home, so leave the path as-is.
		return path
	}
	if matched, rest := homePrefixMatch(path, homeDir, caseInsensitiveHomeMatch()); matched {
		if rest == "" {
			return "~"
		}
		return "~" + string(filepath.Separator) + rest
	}
	return path
}

// caseInsensitiveHomeMatch reports whether DisplayPath's home-prefix
// comparison should ignore case. Windows filesystem paths are
// case-insensitive, and the home directory (os.UserHomeDir -> %USERPROFILE%)
// and per-client config roots (%APPDATA%/%LOCALAPPDATA%, read directly via
// os.Getenv in ConfigPath above) are independent env vars that can
// legitimately differ in casing — e.g. after a profile migration or with
// roaming profiles. An exact byte comparison then fails to recognize a path
// that IS under home, leaving the raw, un-shortened path displayed, which is
// exactly the inconsistency DisplayPath exists to remove. A package
// variable (rather than an inline runtime.GOOS check) so tests can exercise
// the Windows behavior on any host platform.
var caseInsensitiveHomeMatch = func() bool {
	return runtime.GOOS == "windows"
}

// homePrefixMatch reports whether path equals home or lives directly under
// it, optionally ignoring case, and returns the remainder path segment
// (using path's own original casing, since that reflects what is actually
// on disk) when it does.
func homePrefixMatch(path, home string, caseInsensitive bool) (matched bool, rest string) {
	equal := path == home
	if caseInsensitive {
		equal = strings.EqualFold(path, home)
	}
	if equal {
		return true, ""
	}
	prefix := home + string(filepath.Separator)
	if caseInsensitive {
		if len(path) >= len(prefix) && strings.EqualFold(path[:len(prefix)], prefix) {
			return true, path[len(prefix):]
		}
		return false, ""
	}
	if strings.HasPrefix(path, prefix) {
		return true, strings.TrimPrefix(path, prefix)
	}
	return false, ""
}

// disconnectReloadHint adapts a client's connect-oriented ReloadHint text
// (every entry in clientRegistry is worded "...to load MCPProxy") for a
// disconnect/undo outcome, where the entry was just removed rather than
// added — "reload ... to load MCPProxy" right after removing it reads as
// though the removal did not happen (review round 3 finding). The reload
// ACTION (restart/reload the client) is unchanged; only the reason is
// reworded.
func disconnectReloadHint(connectHint string) string {
	const suffix = "to load MCPProxy"
	if trimmed, ok := strings.CutSuffix(connectHint, suffix); ok {
		return trimmed + "for this change to take effect"
	}
	return connectHint
}

// serversMapPath returns the sequence of nested JSON/TOML keys leading to a
// client's servers map, for the one client whose ServerKey is not a literal
// top-level key. Returns nil for every other client, telling
// getServersMap/setServersMap to fall back to the plain client.ServerKey
// lookup they used before this existed.
//
// ZCode's config schema is strict (an unknown top-level-adjacent key drops a
// server entry silently), and its documented shape nests server entries two
// levels deep — {"mcp": {"servers": {...}}} — unlike every other supported
// client's single flat key.
func serversMapPath(clientID string) []string {
	if clientID == "zcode" {
		return []string{"mcp", "servers"}
	}
	return nil
}

// resolveServersMapState classifies a client's servers-map location within
// parsed config data (following serversMapPath, or the flat client.ServerKey
// lookup for every client that doesn't need one), distinguishing three
// outcomes that getServersMap's plain (map, bool) collapses into two:
//
//   - found=true: the full path resolved to an object; serversMap is it.
//   - found=false, malformed=false: some key along the path is simply
//     ABSENT — a legitimate "nothing here yet, safe to create" case.
//   - found=false, malformed=true: a key along the path is PRESENT but its
//     value is not an object (a hand-edited string/number/array/bool, or —
//     for a nested path like ZCode's mcp.servers — an intermediate level
//     that isn't a table either). This must never be treated the same as
//     "absent": collapsing the two let a non-object value be silently
//     replaced by a fresh empty map on write, with drift detection never
//     getting a chance to refuse (Spec 091 FR-005 gap, PR #1340).
//
// This is the single place that distinction is computed, so both flat-key
// clients and any future nested-path client (see serversMapPath) get it for
// free — callers that only need the old two-way "found or not" question can
// still use getServersMap, which is defined in terms of this.
func resolveServersMapState(client *ClientDef, data map[string]interface{}) (serversMap map[string]interface{}, found, malformed bool) {
	path := serversMapPath(client.ID)
	if path == nil {
		path = []string{client.ServerKey}
	}
	cur := data
	for i, key := range path {
		raw, present := cur[key]
		if !present {
			return nil, false, false
		}
		m, ok := raw.(map[string]interface{})
		if !ok {
			return nil, false, true
		}
		if i == len(path)-1 {
			return m, true, false
		}
		cur = m
	}
	return nil, false, false
}

// getServersMap resolves a client's servers map from parsed config data,
// following serversMapPath when the client needs one and falling back to the
// flat client.ServerKey lookup otherwise. Callers that need to distinguish
// "absent" from "present but not an object" should use
// resolveServersMapState instead.
func getServersMap(client *ClientDef, data map[string]interface{}) (map[string]interface{}, bool) {
	m, found, _ := resolveServersMapState(client, data)
	return m, found
}

// setServersMap writes serversMap back into data at a client's servers
// location, creating any missing intermediate objects along the way (without
// disturbing sibling keys already there) when the client needs a nested path.
func setServersMap(client *ClientDef, data map[string]interface{}, serversMap map[string]interface{}) {
	path := serversMapPath(client.ID)
	if path == nil {
		data[client.ServerKey] = serversMap
		return
	}
	cur := data
	for i, key := range path {
		if i == len(path)-1 {
			cur[key] = serversMap
			return
		}
		next, ok := cur[key].(map[string]interface{})
		if !ok {
			next = make(map[string]interface{})
			cur[key] = next
		}
		cur = next
	}
}

// opencodeConfigDir returns OpenCode's global config directory.
func opencodeConfigDir(homeDir string) string {
	if runtime.GOOS == "windows" {
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			localAppData = filepath.Join(homeDir, "AppData", "Local")
		}
		return filepath.Join(localAppData, "opencode")
	}
	return filepath.Join(homeDir, ".config", "opencode")
}

// opencodeConfigCandidates lists the global config files OpenCode itself loads,
// highest precedence first: opencode.jsonc shadows opencode.json for the same
// keys, and recent OpenCode versions bootstrap the .jsonc variant (#922).
//
// An empty homeDir resolves through os.UserHomeDir, exactly like ConfigPath —
// production Services are built without one (NewService), and joining "" would
// yield CWD-relative candidates that stat against the wrong directory.
func opencodeConfigCandidates(homeDir string) []string {
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return nil
		}
	}
	dir := opencodeConfigDir(homeDir)
	return []string{
		filepath.Join(dir, "opencode.jsonc"),
		filepath.Join(dir, "opencode.json"),
	}
}

// configPath resolves the config file a client operation should target. For
// OpenCode it prefers the candidate that actually exists — writing next to an
// existing .jsonc would be silently shadowed by it — falling back to the static
// ConfigPath default (opencode.json) for the create-new case. Stat-only: no
// config content is read (Spec 075 FR-001).
func (s *Service) configPath(clientID string) string {
	if clientID == "opencode" {
		for _, p := range opencodeConfigCandidates(s.homeDir) {
			// A candidate we cannot stat counts as PRESENT: the only reason to
			// prefer .jsonc is that it shadows .json, and skipping an
			// unstattable one would silently target the shadowed file, where
			// the write has no effect. Targeting it instead surfaces the real
			// permission error on the read that follows.
			if _, err := s.stat(p); err == nil || !os.IsNotExist(err) {
				return p
			}
		}
	}
	return ConfigPath(clientID, s.homeDir)
}

// checkedPaths lists the config files the existence check consults for a
// client, highest precedence first — the paths a "no config found" UI should
// name. Static: no stat calls, so it is safe on the content-read-free path.
func (s *Service) checkedPaths(clientID string) []string {
	if clientID == "opencode" {
		return opencodeConfigCandidates(s.homeDir)
	}
	if p := ConfigPath(clientID, s.homeDir); p != "" {
		return []string{p}
	}
	return nil
}

// buildServerEntry returns the JSON/TOML-serializable map inserted into the
// client's config for the mcpproxy endpoint. When p.credential is set (only when
// require_mcp_auth is on), it is written via the carrier each client actually
// supports — an X-API-Key header where the config schema allows one, the
// mcp-remote --header bridge arg for Claude Desktop, and Codex's http_headers
// TOML table. No client gets the credential in the URL: the proxy can refuse a
// ?apikey= query outright (mcp_reject_query_apikey). When p.credential is empty
// (the default), a clean, keyless entry is written.
func buildServerEntry(clientID string, p serverEntryParams) map[string]interface{} {
	switch clientID {
	case "claude-code", "vscode", "copilot", "zcode":
		// Claude Code (~/.claude.json), VS Code (mcp.json), its Copilot config
		// (~/.copilot/mcp-config.json) and ZCode (~/.zcode/cli/config.json,
		// mcp.servers) "type":"http" entries all support a "headers" object.
		return withAPIKeyHeader(map[string]interface{}{
			"type": "http",
			"url":  p.baseURL,
		}, p.credential)
	case "claude-desktop":
		// Claude Desktop only speaks stdio, so bridge to mcpproxy's HTTP
		// endpoint with mcp-remote via npx. mcp-remote forwards the credential
		// with --header. The value carries NO space after the colon: Claude
		// Desktop / Cursor don't escape spaces in args and mangle the header
		// (geelen/mcp-remote README) — mcpproxy's hex/token keys are space-free.
		args := []string{"-y", "mcp-remote", p.baseURL}
		if p.credential != "" {
			args = append(args, "--header", "X-API-Key:"+p.credential)
		}
		return map[string]interface{}{
			"command": "npx",
			"args":    args,
		}
	case "cursor":
		// Cursor mcp.json remote entries support a "headers" object. mcpproxy
		// serves Streamable HTTP on /mcp (no legacy SSE endpoint): "type":"sse"
		// made Cursor open a GET /mcp and wait 40-80 s for an `endpoint` event
		// that never comes, stalling `cursor-agent mcp list` and every other
		// server behind it. A bare url entry lists in about a second; no
		// "type" is written because "http" makes the config importer take
		// the file for Claude Code (configimport/detector.go).
		return withAPIKeyHeader(map[string]interface{}{
			"url": p.baseURL,
		}, p.credential)
	case "windsurf":
		// Windsurf mcp_config.json serverUrl entries support a "headers" object.
		return withAPIKeyHeader(map[string]interface{}{
			"serverUrl": p.baseURL,
			"type":      "sse",
		}, p.credential)
	case "gemini":
		// Gemini CLI settings.json httpUrl entries support a "headers" object.
		return withAPIKeyHeader(map[string]interface{}{
			"httpUrl": p.baseURL,
		}, p.credential)
	case "opencode":
		// OpenCode opencode.json "type":"remote" entries support a "headers" object.
		return withAPIKeyHeader(map[string]interface{}{
			"type": "remote",
			"url":  p.baseURL,
		}, p.credential)
	case "codex":
		// Codex speaks TOML: a url key plus an http_headers table of literal
		// header values under [mcp_servers.<name>] (documented Codex MCP
		// config; env_http_headers is the env-var-indirected variant, which
		// would need an exported variable the wizard cannot set). Constructed
		// here (not inline in connectTOML) so preview and write share one
		// source of truth (FR-002).
		entry := map[string]interface{}{"url": p.baseURL}
		if p.credential != "" {
			entry["http_headers"] = map[string]interface{}{"X-API-Key": p.credential}
		}
		return entry
	default:
		// Fallback: generic HTTP entry with the header carrier (no known schema).
		return withAPIKeyHeader(map[string]interface{}{
			"type": "http",
			"url":  p.baseURL,
		}, p.credential)
	}
}

// withAPIKeyHeader adds an X-API-Key header object to a JSON client entry when a
// credential is present, and returns the entry unchanged otherwise.
func withAPIKeyHeader(entry map[string]interface{}, credential string) map[string]interface{} {
	if credential != "" {
		entry["headers"] = map[string]interface{}{"X-API-Key": credential}
	}
	return entry
}
