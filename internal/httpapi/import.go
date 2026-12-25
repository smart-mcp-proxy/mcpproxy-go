package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/configimport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// ImportRequest represents a request to import servers from JSON/TOML content
type ImportRequest struct {
	Content     string   `json:"content"`                // Raw JSON or TOML content
	Format      string   `json:"format,omitempty"`       // Optional format hint
	ServerNames []string `json:"server_names,omitempty"` // Optional: import only these servers

	// EnvOverride/HeaderOverride (Spec 109 FR-064/065, PR review round 4
	// F-A/F-D fix): the Paste tab's per-field Value/Secret edits — a plain
	// value the user typed, or a keyring ref path if they chose Secret —
	// keyed by field name. Applied to the matching imported server's
	// Env/Headers ONLY when preview=false, directly on the server this
	// request's own raw Content parses to server-side. This is what lets
	// the apply call carry the user's edited env/header values without
	// ever round-tripping the redacted preview: url/command/args on apply
	// always come from re-parsing Content here, never from a client-held
	// preview response, so a credential embedded in a URL query param or
	// argv flag (which the preview necessarily redacted for display) is
	// never overwritten with the masked placeholder.
	EnvOverride    map[string]string `json:"env_override,omitempty"`
	HeaderOverride map[string]string `json:"header_override,omitempty"`

	// EnvSecrets/HeaderSecrets name fields whose value in Content goes to the
	// OS keyring on apply, so that the server keeps only a ${keyring:<name>}
	// reference. The entry name is chosen here and never one already in use.
	// The Paste tab needs this for a field left in Secret mode without typing
	// a new value, since the preview never tells it the value. A field with no
	// value, or whose whole value is one reference, is left as it is; one that
	// mixes text and a reference is refused. A field cannot also be in the
	// override map. Nothing is stored in a preview; an apply must resolve to a
	// single server.
	EnvSecrets    []string `json:"env_secrets,omitempty"`
	HeaderSecrets []string `json:"header_secrets,omitempty"`

	// AllowPasteFallback opts into detecting a bare URL or a single command
	// line (FR-064) when Format/format detection would otherwise fail — see
	// configimport.ImportOptions.AllowPasteFallback for why this must stay
	// opt-in (review round 4 F-E). Only the interactive Paste tab sets this;
	// every other caller of this endpoint (the general "Import config"
	// panel, or a direct API call) leaves it false and gets a clear
	// "unable to detect configuration format" error for a plain one-liner
	// instead of it being silently guessed at and, on apply, added as a
	// real server with no confirmation step.
	AllowPasteFallback bool `json:"allow_paste_fallback,omitempty"`
}

// ImportFieldOverrides carries env/header values the caller wants applied to
// the imported server(s) on an apply (preview=false) call — see
// ImportRequest.EnvOverride/HeaderOverride for why this exists and how it is
// kept out of preview responses.
type ImportFieldOverrides struct {
	Env     map[string]string
	Headers map[string]string

	// See ImportRequest.EnvSecrets/HeaderSecrets.
	EnvSecrets    []string
	HeaderSecrets []string
}

// ImportResponse represents the response from an import operation
type ImportResponse struct {
	Format     string                       `json:"format"`
	FormatName string                       `json:"format_name"`
	Summary    configimport.ImportSummary   `json:"summary"`
	Imported   []ImportedServerResponse     `json:"imported"`
	Skipped    []configimport.SkippedServer `json:"skipped"`
	Failed     []configimport.FailedServer  `json:"failed"`
	Warnings   []string                     `json:"warnings"`
}

// ImportedServerResponse represents an imported server in the response
type ImportedServerResponse struct {
	Name          string   `json:"name"`
	Protocol      string   `json:"protocol"`
	URL           string   `json:"url,omitempty"`
	Command       string   `json:"command,omitempty"`
	Args          []string `json:"args,omitempty"`
	SourceFormat  string   `json:"source_format"`
	OriginalName  string   `json:"original_name"`
	FieldsSkipped []string `json:"fields_skipped,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`

	// Summary, Tags, Env and Headers are the Spec 109 FR-064 preview
	// enrichment (contracts/rest-api.md "Import preview"). Summary and Tags
	// are built from the already-redacted URL/Command/Args above, so a
	// secret embedded in argv or a URL query never reaches Summary either.
	// Env/Headers never carry the raw value — only its presence and two
	// booleans a surface uses to default the Value/Secret toggle (FR-065).
	Summary string               `json:"summary,omitempty"`
	Tags    []string             `json:"tags,omitempty"`
	Env     []EnvFieldPreview    `json:"env,omitempty"`
	Headers []HeaderFieldPreview `json:"headers,omitempty"`
}

// EnvFieldPreview is one env var entry in the import preview.
type EnvFieldPreview struct {
	Name               string `json:"name"`
	ValuePresent       bool   `json:"value_present"`
	SecretLike         bool   `json:"secret_like"`
	EmptyOrPlaceholder bool   `json:"empty_or_placeholder"`
}

// HeaderFieldPreview is one header entry in the import preview. Like env
// previews, it reports whether the source supplied a value without exposing it.
type HeaderFieldPreview struct {
	Name               string `json:"name"`
	ValuePresent       bool   `json:"value_present"`
	SecretLike         bool   `json:"secret_like"`
	EmptyOrPlaceholder bool   `json:"empty_or_placeholder"`
}

// CanonicalConfigPath represents a well-known config file path
type CanonicalConfigPath struct {
	Name        string `json:"name"`        // Display name (e.g., "Claude Desktop")
	Format      string `json:"format"`      // Format identifier (e.g., "claude_desktop")
	Path        string `json:"path"`        // Full path to the config file
	Exists      bool   `json:"exists"`      // Whether the file exists
	OS          string `json:"os"`          // Operating system (darwin, windows, linux)
	Description string `json:"description"` // Brief description
}

// CanonicalConfigPathsResponse represents the response for canonical config paths
type CanonicalConfigPathsResponse struct {
	OS    string                `json:"os"`    // Current operating system
	Paths []CanonicalConfigPath `json:"paths"` // List of canonical config paths
}

// getCanonicalConfigPaths returns well-known config file paths for all supported formats
func getCanonicalConfigPaths() []CanonicalConfigPath {
	homeDir, _ := os.UserHomeDir()
	currentOS := runtime.GOOS

	// Define all canonical paths per OS
	allPaths := []CanonicalConfigPath{
		// Claude Desktop
		{Name: "Claude Desktop", Format: "claude-desktop", OS: "darwin",
			Path:        filepath.Join(homeDir, "Library", "Application Support", "Claude", "claude_desktop_config.json"),
			Description: "Claude Desktop app configuration"},
		{Name: "Claude Desktop", Format: "claude-desktop", OS: "windows",
			Path:        filepath.Join(os.Getenv("APPDATA"), "Claude", "claude_desktop_config.json"),
			Description: "Claude Desktop app configuration"},
		{Name: "Claude Desktop", Format: "claude-desktop", OS: "linux",
			Path:        filepath.Join(homeDir, ".config", "Claude", "claude_desktop_config.json"),
			Description: "Claude Desktop app configuration"},

		// Claude Code
		{Name: "Claude Code (User)", Format: "claude-code", OS: "darwin",
			Path:        filepath.Join(homeDir, ".claude.json"),
			Description: "Claude Code user-level MCP servers"},
		{Name: "Claude Code (User)", Format: "claude-code", OS: "windows",
			Path:        filepath.Join(homeDir, ".claude.json"),
			Description: "Claude Code user-level MCP servers"},
		{Name: "Claude Code (User)", Format: "claude-code", OS: "linux",
			Path:        filepath.Join(homeDir, ".claude.json"),
			Description: "Claude Code user-level MCP servers"},

		// Cursor IDE
		{Name: "Cursor IDE", Format: "cursor", OS: "darwin",
			Path:        filepath.Join(homeDir, ".cursor", "mcp.json"),
			Description: "Cursor IDE global MCP configuration"},
		{Name: "Cursor IDE", Format: "cursor", OS: "windows",
			Path:        filepath.Join(homeDir, ".cursor", "mcp.json"),
			Description: "Cursor IDE global MCP configuration"},
		{Name: "Cursor IDE", Format: "cursor", OS: "linux",
			Path:        filepath.Join(homeDir, ".cursor", "mcp.json"),
			Description: "Cursor IDE global MCP configuration"},

		// Codex CLI
		{Name: "Codex CLI", Format: "codex", OS: "darwin",
			Path:        filepath.Join(homeDir, ".codex", "config.toml"),
			Description: "OpenAI Codex CLI configuration (TOML)"},
		{Name: "Codex CLI", Format: "codex", OS: "windows",
			Path:        filepath.Join(homeDir, ".codex", "config.toml"),
			Description: "OpenAI Codex CLI configuration (TOML)"},
		{Name: "Codex CLI", Format: "codex", OS: "linux",
			Path:        filepath.Join(homeDir, ".codex", "config.toml"),
			Description: "OpenAI Codex CLI configuration (TOML)"},

		// Gemini CLI
		{Name: "Gemini CLI", Format: "gemini", OS: "darwin",
			Path:        filepath.Join(homeDir, ".gemini", "settings.json"),
			Description: "Google Gemini CLI settings"},
		{Name: "Gemini CLI", Format: "gemini", OS: "windows",
			Path:        filepath.Join(homeDir, ".gemini", "settings.json"),
			Description: "Google Gemini CLI settings"},
		{Name: "Gemini CLI", Format: "gemini", OS: "linux",
			Path:        filepath.Join(homeDir, ".gemini", "settings.json"),
			Description: "Google Gemini CLI settings"},
	}

	// Filter to current OS and check existence
	var result []CanonicalConfigPath
	for _, p := range allPaths {
		if p.OS == currentOS {
			// Check if file exists
			if _, err := os.Stat(p.Path); err == nil {
				p.Exists = true
			}
			result = append(result, p)
		}
	}

	return result
}

// handleGetCanonicalConfigPaths godoc
// @Summary Get canonical config file paths
// @Description Returns well-known configuration file paths for supported formats with existence check
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} CanonicalConfigPathsResponse "Canonical config paths"
// @Router /api/v1/servers/import/paths [get]
func (s *Server) handleGetCanonicalConfigPaths(w http.ResponseWriter, r *http.Request) {
	paths := getCanonicalConfigPaths()

	response := CanonicalConfigPathsResponse{
		OS:    runtime.GOOS,
		Paths: paths,
	}

	s.writeSuccess(w, response)
}

// ImportFromPathRequest represents a request to import from a file path
type ImportFromPathRequest struct {
	Path        string   `json:"path"`                   // File path to import from
	Format      string   `json:"format,omitempty"`       // Optional format hint
	ServerNames []string `json:"server_names,omitempty"` // Optional: import only these servers
	// Rename maps a server name → new name. Applied after parsing so the
	// caller can disambiguate cross-source name collisions (Spec 046 v2 —
	// e.g. "mcpproxy" → "mcpproxy_claude_code"). Keys are matched against
	// either the raw source name (OriginalName) or the sanitized name shown
	// in the preview (Server.Name); these differ for names that need
	// sanitizing (e.g. "Figma Desktop" → "Figma_Desktop"). Keys not present
	// in the imported set are ignored.
	Rename map[string]string `json:"rename,omitempty"`
}

// handleImportFromPath godoc
// @Summary Import servers from a file path
// @Description Import MCP server configurations by reading a file from the server's filesystem. A preview (preview=true) of a file with no MCP servers (empty, {}, or no/empty server map) answers 200 with an empty imported list; an apply of such a file and a malformed file still answer 400.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param request body ImportFromPathRequest true "Import request with file path"
// @Param preview query bool false "If true, return preview without importing"
// @Success 200 {object} ImportResponse "Import result"
// @Failure 400 {object} contracts.ErrorResponse "Bad request - invalid path or format"
// @Failure 404 {object} contracts.ErrorResponse "File not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/import/path [post]
func (s *Server) handleImportFromPath(w http.ResponseWriter, r *http.Request) {
	logger := s.getRequestLogger(r)

	// Parse request body
	var req ImportFromPathRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}

	if req.Path == "" {
		s.writeError(w, r, http.StatusBadRequest, "path is required")
		return
	}

	// Expand home directory if needed
	path := req.Path
	if strings.HasPrefix(path, "~/") {
		homeDir, err := os.UserHomeDir()
		if err == nil {
			path = filepath.Join(homeDir, path[2:])
		}
	}

	// Read the file
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("File not found: %s", path))
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to read file: %v", err))
		return
	}

	// Preview mode?
	preview := r.URL.Query().Get("preview") == "true"

	// A client config that exists but holds nothing (0 bytes, whitespace) is a
	// legitimate "nothing to import" answer when auto-previewing detected
	// clients, not a failure. Apply still reports it.
	if preview && len(bytes.TrimSpace(content)) == 0 {
		logger.Debug("Import preview of empty client config", "path", path)
		s.writeSuccess(w, emptyImportPreview(req.Format))
		return
	}

	// Use the common runImport function
	result, err := s.runImport(r, content, req.Format, req.ServerNames, preview, req.Rename, nil, false)
	if err != nil {
		if preview && configimport.IsNoServers(err) {
			logger.Debug("Import preview of client config with no servers", "path", path)
			s.writeSuccess(w, emptyImportPreview(req.Format))
			return
		}
		logger.Error("Import from path failed", "path", path, "error", err)
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	s.writeSuccess(w, result)
}

// handleImportServers godoc
// @Summary Import servers from uploaded configuration file
// @Description Import MCP server configurations from a Claude Desktop, Claude Code, Cursor IDE, Codex CLI, or Gemini CLI configuration file
// @Tags servers
// @Accept multipart/form-data
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param file formData file true "Configuration file to import"
// @Param preview query bool false "If true, return preview without importing"
// @Param format query string false "Force format (claude-desktop, claude-code, cursor, codex, gemini, mcpproxy)"
// @Param server_names query string false "Comma-separated list of server names to import"
// @Success 200 {object} ImportResponse "Import result"
// @Failure 400 {object} contracts.ErrorResponse "Bad request - invalid file or format"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/import [post]
func (s *Server) handleImportServers(w http.ResponseWriter, r *http.Request) {
	logger := s.getRequestLogger(r)

	// Parse multipart form (max 10MB)
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Failed to parse form: %v", err))
		return
	}

	// Get the uploaded file
	file, _, err := r.FormFile("file")
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("File is required: %v", err))
		return
	}
	defer file.Close()

	// Read file content
	content, err := io.ReadAll(file)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Failed to read file: %v", err))
		return
	}

	// Parse query parameters
	preview := r.URL.Query().Get("preview") == "true"
	formatHint := r.URL.Query().Get("format")
	serverNamesStr := r.URL.Query().Get("server_names")

	var serverNames []string
	if serverNamesStr != "" {
		serverNames = strings.Split(serverNamesStr, ",")
		for i := range serverNames {
			serverNames[i] = strings.TrimSpace(serverNames[i])
		}
	}

	// An empty "{}" file previews as "nothing to import" (as handleImportFromPath
	// does), not as a 400 about an undetectable format.
	if preview && isEmptyJSONObject(content) {
		s.writeSuccess(w, emptyImportPreview(formatHint))
		return
	}

	// Run import (rename not supported via multipart upload — leave nil)
	result, err := s.runImport(r, content, formatHint, serverNames, preview, nil, nil, false)
	if err != nil {
		if preview && configimport.IsNoServers(err) {
			s.writeSuccess(w, emptyImportPreview(formatHint))
			return
		}
		logger.Error("Import failed", "error", err)
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	s.writeSuccess(w, result)
}

// handleImportServersJSON godoc
// @Summary Import servers from JSON/TOML content
// @Description Import MCP server configurations from raw JSON or TOML content (useful for pasting configurations)
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param request body ImportRequest true "Import request with content"
// @Param preview query bool false "If true, return preview without importing"
// @Success 200 {object} ImportResponse "Import result"
// @Failure 400 {object} contracts.ErrorResponse "Bad request - invalid content or format"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/import/json [post]
func (s *Server) handleImportServersJSON(w http.ResponseWriter, r *http.Request) {
	logger := s.getRequestLogger(r)

	var req ImportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}

	if req.Content == "" {
		s.writeError(w, r, http.StatusBadRequest, "Content is required")
		return
	}

	// Parse query parameter for preview
	preview := r.URL.Query().Get("preview") == "true"

	hasSecrets := len(req.EnvSecrets) > 0 || len(req.HeaderSecrets) > 0
	// Same gate as POST /secrets: these write keyring entries.
	if hasSecrets && !auth.AuthorizeServerOp(auth.AuthContextFromContext(r.Context()), auth.ServerOpSecretWrite) {
		s.writeError(w, r, http.StatusForbidden, "operation requires admin access")
		return
	}
	if field, ok := overriddenSecret(&req); ok {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("%s has both a new value and a request to store the pasted one: send one of them", field))
		return
	}

	var fieldOverrides *ImportFieldOverrides
	if len(req.EnvOverride) > 0 || len(req.HeaderOverride) > 0 || hasSecrets {
		fieldOverrides = &ImportFieldOverrides{
			Env: req.EnvOverride, Headers: req.HeaderOverride,
			EnvSecrets: req.EnvSecrets, HeaderSecrets: req.HeaderSecrets,
		}
	}

	// A pasted empty "{}" previews as "nothing to import", not a 400 about an
	// undetectable format. Other empty configs (e.g. {"mcpServers":{}}) keep
	// telling the user they hold no servers.
	if preview && isEmptyJSONObject([]byte(req.Content)) {
		s.writeSuccess(w, emptyImportPreview(req.Format))
		return
	}

	// Run import
	result, err := s.runImport(r, []byte(req.Content), req.Format, req.ServerNames, preview, nil, fieldOverrides, req.AllowPasteFallback)
	if err != nil {
		logger.Error("Import failed", "error", err)
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	s.writeSuccess(w, result)
}

// runImport executes the import logic and optionally applies the servers.
// rename is an optional map of OriginalName → new name applied after parsing,
// before adding the servers — used by the wizard to disambiguate cross-source
// name collisions. May be nil. fieldOverrides carries the Paste tab's
// user-edited env/header values (see ImportRequest.EnvOverride/HeaderOverride)
// and is applied only when preview is false; may be nil. allowPasteFallback
// is ImportRequest.AllowPasteFallback — only the Paste tab call site passes
// true.
func (s *Server) runImport(r *http.Request, content []byte, formatHint string, serverNames []string, preview bool, rename map[string]string, fieldOverrides *ImportFieldOverrides, allowPasteFallback bool) (*ImportResponse, error) {
	logger := s.getRequestLogger(r)

	// Spec 046 v2: opt-in trust path. Default behaviour is unchanged
	// (servers enter quarantine). The wizard's "Import active" path passes
	// `skip_quarantine=true` to import them as already-trusted.
	skipQuarantine := r.URL.Query().Get("skip_quarantine") == "true"

	// Build import options
	opts := &configimport.ImportOptions{
		Preview:            preview,
		SkipQuarantine:     skipQuarantine,
		Now:                time.Now(),
		AllowPasteFallback: allowPasteFallback,
		// Skip entries that point back at this instance (e.g. the `mcpproxy`
		// entry Connect wrote into ~/.claude.json) so no import surface — the
		// onboarding wizard, Add Server > Import, or a direct REST call —
		// offers mcpproxy as its own upstream.
		SelfListenAddrs: s.selfListenAddrs(),
	}

	// Parse format hint
	if formatHint != "" {
		format := parseFormat(formatHint)
		if format == configimport.FormatUnknown {
			return nil, fmt.Errorf("unknown format: %s. Valid formats: claude-desktop, claude-code, cursor, codex, gemini, mcpproxy", formatHint)
		}
		opts.FormatHint = format
	}

	// Set server name filter
	if len(serverNames) > 0 {
		opts.ServerNames = serverNames
	}

	// Get existing servers to detect duplicates
	existingServers, err := s.controller.GetAllServers()
	if err == nil {
		existingNames := make([]string, 0, len(existingServers))
		for _, srv := range existingServers {
			if name, ok := srv["name"].(string); ok {
				existingNames = append(existingNames, name)
			}
		}
		opts.ExistingServers = existingNames
	}

	// Run import
	result, err := configimport.Import(content, opts)
	if err != nil {
		return nil, err
	}

	// Spec 046 v2: apply caller-supplied renames before persisting. The CLI and
	// the documented contract key the map by OriginalName (the raw source name),
	// while the Web UI wizard keys it by the sanitized preview name it shows the
	// user (Server.Name). After #729 those diverge for names that need
	// sanitizing (e.g. "Figma Desktop" -> "Figma_Desktop"), so match either key
	// to keep the conflict rename resolving on both paths (MCP-3003). Server.Name
	// is rewritten in place; OriginalName is preserved on the response so the
	// caller can reconcile the mapping.
	if len(rename) > 0 {
		for i := range result.Imported {
			newName, ok := rename[result.Imported[i].OriginalName]
			if !ok {
				newName, ok = rename[result.Imported[i].Server.Name]
			}
			if ok && newName != "" {
				result.Imported[i].Server.Name = newName
			}
		}
		// configimport validated the pre-rename name; re-check the renamed
		// servers with the same boot-path validation so a rename cannot
		// persist an entry the next startup refuses (RC4-IMPORT-001).
		kept := result.Imported[:0]
		for _, imported := range result.Imported {
			if errs := config.ValidateServerForLoad(imported.Server); len(errs) > 0 {
				msgs := make([]string, 0, len(errs))
				for _, e := range errs {
					msgs = append(msgs, e.Error())
				}
				result.Failed = append(result.Failed, configimport.FailedServer{
					Name:    imported.Server.Name,
					Error:   "invalid_server",
					Details: strings.Join(msgs, "; "),
				})
				continue
			}
			kept = append(kept, imported)
		}
		result.Imported = kept
		result.Summary.Imported = len(result.Imported)
		result.Summary.Failed = len(result.Failed)
	}

	// A caller-supplied rename can land on a name that is already configured
	// (configimport only screened the pre-rename name). Report it as skipped
	// already_exists instead of letting it fail silently at add time.
	if len(rename) > 0 && len(opts.ExistingServers) > 0 {
		existing := make(map[string]struct{}, len(opts.ExistingServers))
		for _, n := range opts.ExistingServers {
			existing[n] = struct{}{}
		}
		kept := result.Imported[:0]
		for _, imported := range result.Imported {
			if _, taken := existing[imported.Server.Name]; taken {
				result.Skipped = append(result.Skipped, configimport.SkippedServer{
					Name:   imported.Server.Name,
					Reason: "already_exists",
				})
				continue
			}
			kept = append(kept, imported)
		}
		result.Imported = kept
		result.Summary.Imported = len(result.Imported)
		result.Summary.Skipped = len(result.Skipped)
	}

	// Apply the caller's field overrides (Paste tab env/header edits)
	// directly to the server(s) this call's own raw Content parsed to,
	// never to a value carried over from an earlier preview response. This
	// runs BEFORE the response is built so the enrichment (env/headers
	// classification, summary, tags) describes the values actually persisted
	// instead of the pre-override source values.
	var storedSecrets []secret.Ref
	if !preview && fieldOverrides != nil {
		storedSecrets, err = s.storeImportedSecrets(r.Context(), result.Imported, fieldOverrides)
		if err != nil {
			return nil, err
		}
		for _, imported := range result.Imported {
			if len(fieldOverrides.Env) > 0 {
				if imported.Server.Env == nil {
					imported.Server.Env = make(map[string]string, len(fieldOverrides.Env))
				}
				for k, v := range fieldOverrides.Env {
					imported.Server.Env[k] = v
				}
			}
			if len(fieldOverrides.Headers) > 0 {
				if imported.Server.Headers == nil {
					imported.Server.Headers = make(map[string]string, len(fieldOverrides.Headers))
				}
				for k, v := range fieldOverrides.Headers {
					imported.Server.Headers[k] = v
				}
			}
		}
		for _, imported := range result.Imported {
			configimport.Reclassify(imported)
		}
	}

	// Persist before building the response so the response reports what really
	// happened: a server whose add fails (a concurrent create of the same name,
	// a storage error) moves from Imported to Skipped/Failed instead of being
	// claimed as imported.
	if !preview && len(result.Imported) > 0 {
		kept := result.Imported[:0]
		for _, imported := range result.Imported {
			err := s.controller.AddServer(r.Context(), imported.Server)
			if err == nil {
				logger.Info("Imported server", "server", imported.Server.Name, "format", result.Format)
				kept = append(kept, imported)
				continue
			}
			logger.Warn("Failed to add imported server", "server", imported.Server.Name, "error", err)
			if strings.Contains(err.Error(), "already exists") {
				result.Skipped = append(result.Skipped, configimport.SkippedServer{Name: imported.Server.Name, Reason: "already_exists"})
			} else {
				result.Failed = append(result.Failed, configimport.FailedServer{
					Name:    imported.Server.Name,
					Error:   "add_failed",
					Details: err.Error(),
				})
			}
		}
		if len(kept) == 0 {
			s.deleteImportedSecrets(r.Context(), storedSecrets)
		}
		result.Imported = kept
		result.Summary.Imported = len(result.Imported)
		result.Summary.Skipped = len(result.Skipped)
		result.Summary.Failed = len(result.Failed)
	}

	// Build response
	response := &ImportResponse{
		Format:     string(result.Format),
		FormatName: result.FormatDisplayName,
		Summary:    result.Summary,
		Imported:   make([]ImportedServerResponse, len(result.Imported)),
		Skipped:    result.Skipped,
		Failed:     result.Failed,
		Warnings:   result.Warnings,
	}

	for i, imported := range result.Imported {
		// Issue #1148, round 9: this preview echoes the operator's SOURCE FILE
		// back — an agent pipes it as readily as a human reads it — and it did
		// so with `url`, `command` and `args` raw, while its CLI twin
		// (`upstream import`, buildImportedServersOutput) was routed through
		// the shared LIVE rule in round 8. Same data, two doors, one redacted.
		//
		// The shared rule leaves an ordinary command, path or flag
		// byte-identical and renders a credential as `••••<last2> (<N> chars)`,
		// so the operator can still verify that a secret imported and how long
		// it is without the value itself reaching the wire.
		view := oauth.RedactedConfigView("", imported.Server)
		redactedURL := viewString(view, "url", imported.Server.URL)
		redactedCommand := viewString(view, "command", imported.Server.Command)
		redactedArgs := oauth.LiveRedaction.Argv(imported.Server.Args)

		// FR-040 preview enrichment comes from configimport.Import, the same
		// canonical classifier used by the CLI. Its summary is already
		// redacted; the fields below intentionally omit raw values.
		env, headers := importFieldPreviews(imported.EnvFields, imported.HeaderFields)

		response.Imported[i] = ImportedServerResponse{
			Name:          imported.Server.Name,
			Protocol:      imported.Server.Protocol,
			URL:           redactedURL,
			Command:       redactedCommand,
			Args:          redactedArgs,
			SourceFormat:  string(imported.SourceFormat),
			OriginalName:  imported.OriginalName,
			FieldsSkipped: imported.FieldsSkipped,
			Warnings:      imported.Warnings,
			Summary:       imported.Summary,
			Tags:          imported.Tags,
			Env:           env,
			Headers:       headers,
		}
	}

	return response, nil
}

// selfListenAddrs returns the addresses this instance answers on, for the
// import self-reference filter. The bound address is authoritative for the
// port, but GetListenAddress normalizes a wildcard bind to a display address
// (127.0.0.1:<port>), so the configured listen is added too: with 0.0.0.0 it
// makes URLs on the machine's LAN addresses recognizable as self.
func (s *Server) selfListenAddrs() []string {
	addrs := []string{s.controller.GetListenAddress()}
	if cfg := s.controller.GetCurrentConfig(); cfg != nil && cfg.Listen != "" {
		addrs = append(addrs, cfg.Listen)
	}
	return addrs
}

// isEmptyJSONObject reports whether content is exactly an empty JSON object.
func isEmptyJSONObject(content []byte) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal(bytes.TrimSpace(content), &m) == nil && m != nil && len(m) == 0
}

// emptyImportPreview is the preview answer for a client config that holds no
// MCP servers: a successful, empty ImportResponse (all lists non-nil so the
// JSON carries [] rather than null) whose format comes from the caller's hint.
func emptyImportPreview(formatHint string) *ImportResponse {
	resp := &ImportResponse{
		Imported: []ImportedServerResponse{},
		Skipped:  []configimport.SkippedServer{},
		Failed:   []configimport.FailedServer{},
		Warnings: []string{},
	}
	if f := parseFormat(formatHint); f != configimport.FormatUnknown {
		resp.Format = string(f)
		resp.FormatName = f.String()
	}
	return resp
}

// parseFormat converts a format string to ConfigFormat
func parseFormat(format string) configimport.ConfigFormat {
	switch strings.ToLower(format) {
	case "claude-desktop", "claudedesktop":
		return configimport.FormatClaudeDesktop
	case "claude-code", "claudecode":
		return configimport.FormatClaudeCode
	case "cursor":
		return configimport.FormatCursor
	case "codex":
		return configimport.FormatCodex
	case "gemini":
		return configimport.FormatGemini
	case "mcpproxy":
		return configimport.FormatMCPProxy
	case "url":
		return configimport.FormatURL
	case "command":
		return configimport.FormatCommand
	default:
		return configimport.FormatUnknown
	}
}

// overriddenSecret returns a field that is both in a secrets list and in the
// matching override map of the request.
func overriddenSecret(req *ImportRequest) (string, bool) {
	for _, name := range req.EnvSecrets {
		if _, ok := req.EnvOverride[name]; ok {
			return "env " + name, true
		}
	}
	for _, name := range req.HeaderSecrets {
		for override := range req.HeaderOverride {
			if strings.EqualFold(name, override) { // HTTP header names ignore case
				return "header " + name, true
			}
		}
	}
	return "", false
}

// importedSecret is one field of an imported server whose value moves to the
// OS keyring. values is the server's own env or header map.
type importedSecret struct {
	kind, field string
	values      map[string]string
}

// importedSecrets lists the fields of the server that have a value to move. It
// fails, before anything is stored, on a value that would leave literal text in
// the config next to a reference.
func importedSecrets(server *config.ServerConfig, overrides *ImportFieldOverrides) ([]importedSecret, error) {
	var all, moves []importedSecret
	for _, name := range overrides.EnvSecrets {
		all = append(all, importedSecret{"env", name, server.Env})
	}
	for _, name := range overrides.HeaderSecrets {
		all = append(all, importedSecret{"header", name, server.Headers})
	}
	for _, m := range all {
		value := m.values[m.field]
		if value == "" || secret.IsWholeSecretRef(value) {
			continue
		}
		if secret.IsSecretRef(value) {
			return nil, fmt.Errorf("%s %s mixes text with a secret reference, so it cannot be stored as a secret: enter its whole value, or keep it as a plain value", m.kind, m.field)
		}
		moves = append(moves, m)
	}
	return moves, nil
}

// storeImportedSecrets moves the values named in overrides.EnvSecrets and
// HeaderSecrets from the imported server to the OS keyring and leaves their
// references in their place. It returns the entries it created. On an error it
// has already deleted them, so a failed import leaves nothing behind.
func (s *Server) storeImportedSecrets(ctx context.Context, imported []*configimport.ImportedServer, overrides *ImportFieldOverrides) ([]secret.Ref, error) {
	if len(imported) == 0 || len(overrides.EnvSecrets)+len(overrides.HeaderSecrets) == 0 {
		return nil, nil
	}
	if len(imported) > 1 {
		return nil, fmt.Errorf("env_secrets and header_secrets need exactly one server, got %d: select it with server_names", len(imported))
	}
	server := imported[0].Server
	moves, err := importedSecrets(server, overrides)
	if err != nil {
		return nil, err
	}
	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		return nil, errors.New("secret resolver not available")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Two imports must not both find the same name free.
	s.importSecretsMu.Lock()
	defer s.importSecretsMu.Unlock()

	var stored []secret.Ref
	for _, m := range moves {
		value := m.values[m.field]
		if secret.IsWholeSecretRef(value) {
			continue // the same field was listed twice
		}
		ref, err := freeKeyringRef(ctx, resolver, server.Name, m)
		if err == nil {
			// Even a failed Store can have written the entry, and the name was free.
			stored = append(stored, ref)
			err = resolver.Store(ctx, ref, value)
		}
		if err != nil {
			s.deleteImportedSecrets(ctx, stored)
			return nil, fmt.Errorf("failed to store secret for %s %s: %w", m.kind, m.field, err)
		}
		m.values[m.field] = fmt.Sprintf("${%s:%s}", ref.Type, ref.Name)
	}
	return stored, nil
}

// freeKeyringRef picks the entry name for one field, never one that is in use.
func freeKeyringRef(ctx context.Context, resolver *secret.Resolver, serverName string, m importedSecret) (secret.Ref, error) {
	var err error
	name := secret.RefName(serverName, m.kind, m.field, func(candidate string) bool {
		var taken bool
		if err = ctx.Err(); err == nil {
			taken, err = resolver.KeyringNameTaken(ctx, candidate)
		}
		return taken && err == nil
	})
	return secret.Ref{Type: secretTypeKeyring, Name: name}, err
}

// deleteImportedSecrets takes back what storeImportedSecrets created. Best
// effort: the import has already failed with an error of its own.
func (s *Server) deleteImportedSecrets(ctx context.Context, refs []secret.Ref) {
	if len(refs) == 0 {
		return
	}
	// Also when the failure was the request being cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for _, ref := range refs {
		if err := s.controller.GetSecretResolver().Delete(ctx, ref); err != nil {
			s.logger.Warnw("Failed to delete the secret of a failed import", "name", ref.Name, "error", err)
		}
	}
}

// importFieldPreviews maps the shared import classifier into the stable REST
// contract without exposing field values.
func importFieldPreviews(envFields, headerFields []configimport.ImportedField) (env []EnvFieldPreview, headers []HeaderFieldPreview) {
	for _, field := range envFields {
		env = append(env, EnvFieldPreview{
			Name: field.Name, ValuePresent: field.ValuePresent,
			SecretLike: field.SecretLike, EmptyOrPlaceholder: field.EmptyOrPlaceholder,
		})
	}
	for _, field := range headerFields {
		headers = append(headers, HeaderFieldPreview{
			Name: field.Name, ValuePresent: field.ValuePresent, SecretLike: field.SecretLike,
			EmptyOrPlaceholder: field.EmptyOrPlaceholder,
		})
	}
	return env, headers
}
