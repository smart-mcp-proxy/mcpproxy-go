// Package management provides unified server lifecycle and diagnostic operations.
// It consolidates duplicate logic from CLI, REST, and MCP interfaces into a single service layer.
package management

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stringutil"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// BulkOperationResult holds the results of a bulk operation across multiple servers.
type BulkOperationResult struct {
	Total      int               `json:"total"`      // Total servers processed
	Successful int               `json:"successful"` // Number of successful operations
	Failed     int               `json:"failed"`     // Number of failed operations
	Errors     map[string]string `json:"errors"`     // Map of server name to error message
	// Revocations is set by LogoutAllOAuth only (issue #2281): per signed-out
	// server, the upstream token revocation outcome.
	Revocations map[string]*contracts.TokenRevocation `json:"revocations,omitempty"`
}

// Service defines the management interface for all server lifecycle and diagnostic operations.
// All CLI commands, REST endpoints, and MCP tools delegate to this service.
type Service interface {
	// Server Lifecycle Operations

	// ListServers returns all configured servers with their current status and aggregate statistics.
	// This method respects configuration gates but never blocks read operations.
	ListServers(ctx context.Context) ([]*contracts.Server, *contracts.ServerStats, error)

	// GetServerLogs retrieves recent log entries for a specific server.
	// The tail parameter controls how many recent entries to return.
	// Returns empty slice if server doesn't exist or has no logs.
	GetServerLogs(ctx context.Context, name string, tail int) ([]contracts.LogEntry, error)

	// EnableServer enables or disables a specific upstream server.
	// This operation respects disable_management and read_only configuration gates.
	// Emits "servers.changed" event on successful state change.
	EnableServer(ctx context.Context, name string, enabled bool) error

	// RestartServer stops and restarts the connection to a specific upstream server.
	// This operation respects disable_management and read_only configuration gates.
	// Emits "servers.changed" event on successful restart.
	RestartServer(ctx context.Context, name string) error

	// Bulk Operations

	// RestartAll restarts all configured servers sequentially.
	// Returns detailed results including success/failure counts and per-server errors.
	// Continues on partial failures, collecting all errors in the result.
	// This operation respects disable_management and read_only configuration gates.
	RestartAll(ctx context.Context) (*BulkOperationResult, error)

	// EnableAll enables all configured servers.
	// Returns detailed results including success/failure counts and per-server errors.
	// This operation respects disable_management and read_only configuration gates.
	EnableAll(ctx context.Context) (*BulkOperationResult, error)

	// DisableAll disables all configured servers.
	// Returns detailed results including success/failure counts and per-server errors.
	// This operation respects disable_management and read_only configuration gates.
	DisableAll(ctx context.Context) (*BulkOperationResult, error)

	// Diagnostics Operations

	// Doctor aggregates health diagnostics from all system components.
	// Returns comprehensive health information including:
	// - Upstream server connection errors
	// - OAuth authentication requirements
	// - Missing secrets referenced in configuration
	// - Docker daemon status (if isolation is enabled)
	// - General runtime warnings
	// Target completion time: <3 seconds for 20 servers.
	Doctor(ctx context.Context) (*contracts.Diagnostics, error)

	// AuthStatus returns detailed OAuth authentication status for a specific server.
	// Returns nil if server doesn't use OAuth or doesn't exist.
	AuthStatus(ctx context.Context, name string) (*contracts.AuthStatus, error)

	// Server Tool Operations

	// GetServerTools retrieves all available tools for a specific upstream MCP server.
	// Delegates to runtime's GetServerTools() which reads from StateView cache.
	// This is a read-only operation that completes in <10ms (in-memory cache read).
	// Returns empty array if server has no tools.
	// Returns error if server name is empty, server not found, or server not connected.
	GetServerTools(ctx context.Context, name string) ([]map[string]interface{}, error)

	// TriggerOAuthLogin initiates an OAuth 2.x authentication flow for a specific server.
	// Delegates to upstream manager's StartManualOAuth() which launches browser-based flow.
	// This operation respects disable_management and read_only configuration gates.
	// Emits "servers.changed" event on successful OAuth completion.
	// Method returns immediately after starting OAuth flow (actual completion is asynchronous).
	// Returns error if server name is empty, server not found, config gates block operation,
	// or server doesn't support OAuth.
	TriggerOAuthLogin(ctx context.Context, name string) error

	// TriggerOAuthLoginQuick initiates OAuth 2.x authentication flow and returns browser status immediately.
	// Unlike TriggerOAuthLogin which runs fully async, this returns actual browser_opened status.
	// Used by HTTP handler to return accurate OAuthStartResponse (Spec 020 fix).
	// opts are the caller's for this login only (GH #2282: NoBrowser).
	TriggerOAuthLoginQuick(ctx context.Context, name string, opts core.LoginOptions) (*core.OAuthStartResult, error)

	// OpenURLSignIn opens the sign-in page a server asked for itself (a URL
	// elicitation, health.sign_in_url). signInURL is the page the user was
	// shown; a different or no longer pending one wraps core.ErrSignInNotConfirmed.
	OpenURLSignIn(ctx context.Context, name, signInURL string, opts core.LoginOptions) (*core.OAuthStartResult, error)

	// TriggerOAuthLogout clears OAuth token and disconnects a specific server.
	// This operation respects disable_management and read_only configuration gates.
	// Emits "servers.changed" event on successful logout.
	// Returns error if server name is empty, server not found, config gates block operation,
	// or server doesn't support OAuth.
	// On success it also returns what the upstream's authorization server
	// said about revoking the cleared token (issue #2281); a failed
	// revocation never fails the logout.
	TriggerOAuthLogout(ctx context.Context, name string) (*contracts.TokenRevocation, error)

	// LogoutAllOAuth clears OAuth tokens for all OAuth-enabled servers.
	// Returns BulkOperationResult with success/failure counts.
	// This operation respects disable_management and read_only configuration gates.
	LogoutAllOAuth(ctx context.Context) (*BulkOperationResult, error)

	// SetScanSummaryEnricher wires the SecurityScanEnricher used by
	// ListServers to populate Server.SecurityScan. The scanner is constructed
	// later in the boot sequence than the management service, so this is a
	// setter rather than a constructor parameter. Optional — callers without
	// a scanner can skip the call and ListServers will return SecurityScan=nil.
	SetScanSummaryEnricher(e SecurityScanEnricher)

	// AddRuntimeWarningSource registers a producer of free-text findings that
	// Doctor appends to Diagnostics.RuntimeWarnings (and counts in
	// TotalIssues) on every call — the `mcpproxy doctor` seam for
	// configuration findings that are not errors (Spec 107 T052:
	// config.DoctorFindings over the live config; PR-D adds the audit sink's
	// failure counter). Sources are consulted in registration order.
	AddRuntimeWarningSource(source func() []string)
	// AddAdminRuntimeWarningSource registers a producer whose warnings only
	// an administrator's Doctor sees (scoped callers learn nothing new,
	// Spec 133 FR-019).
	AddAdminRuntimeWarningSource(source func() []string)
}

// EventEmitter defines the interface for emitting runtime events.
// This is used by the service to notify subscribers of state changes.
type EventEmitter interface {
	EmitServersChanged(reason string, extra map[string]any)
}

// SecurityScanEnricher provides the current security scan summary for a
// server, shaped for inclusion in contracts.Server.SecurityScan. nil means
// "no summary yet for this server" (never scanned, no cached result).
//
// ListServers calls this once per server when wired so REST and the SSE
// servers.changed embed (which goes through runtime.buildServersChangedPayload
// → lister.ListServers) share one enrichment site. Without that parity, the
// Web UI's mergeServers (which treats incoming server data as authoritative
// and deletes absent keys) silently strips security_scan from the store on
// every SSE delivery — same bug class as the pre-existing quarantine-stats
// staleness fixed by PR #463.
type SecurityScanEnricher interface {
	GetSecurityScanSummary(ctx context.Context, serverName string) *contracts.SecurityScanSummary
}

// RuntimeOperations defines the interface for runtime operations needed by the service.
// This allows the service to delegate to runtime without a direct dependency.
type RuntimeOperations interface {
	EnableServer(serverName string, enabled bool) error
	// EnableServerCtx is EnableServer carrying the request context, so the
	// config_change row names the caller (issue #1698).
	EnableServerCtx(ctx context.Context, serverName string, enabled bool) error
	RestartServer(serverName string) error
	// RestartServerCtx is RestartServer carrying the request context (issue
	// #1698): a restart of a disabled server enables it and records who asked.
	RestartServerCtx(ctx context.Context, serverName string) error
	GetAllServers() ([]map[string]interface{}, error)
	BulkEnableServers(serverNames []string, enabled bool) (map[string]error, error)
	GetServerTools(serverName string) ([]map[string]interface{}, error)
	GetToolApproval(serverName, toolName string) (*storage.ToolApprovalRecord, error)
	TriggerOAuthLogin(serverName string) error
	// TriggerOAuthLoginQuick returns browser status immediately (Spec 020 fix)
	TriggerOAuthLoginQuick(serverName string, opts core.LoginOptions) (*core.OAuthStartResult, error)
	// OpenURLSignIn opens the sign-in page a server asked for itself (URL
	// elicitation), only when confirmedURL is that page.
	OpenURLSignIn(serverName, confirmedURL string, opts core.LoginOptions) (*core.OAuthStartResult, error)
	TriggerOAuthLogout(serverName string) (*contracts.TokenRevocation, error)
	RefreshOAuthToken(serverName string) error
}

// service implements the Service interface with dependency injection.
type service struct {
	runtime        RuntimeOperations
	config         *config.Config
	configPath     string
	eventEmitter   EventEmitter
	secretResolver *secret.Resolver
	logger         *zap.SugaredLogger

	// scanEnricher is the optional adapter that populates each server's
	// SecurityScan field on ListServers. Wired by internal/server after
	// the scanner.Service is constructed (the scanner is created later
	// in the boot sequence than the management service). Read-mostly,
	// guarded by scanEnricherMu so wiring is concurrency-safe.
	scanEnricher   SecurityScanEnricher
	scanEnricherMu sync.RWMutex

	// warningSources feed Doctor's RuntimeWarnings; guarded like scanEnricher.
	warningSources      []func() []string
	adminWarningSources []func() []string
	warningSourcesMu    sync.RWMutex
}

// AddRuntimeWarningSource registers one Doctor runtime-warning producer. A nil
// source is ignored.
func (s *service) AddRuntimeWarningSource(source func() []string) {
	if source == nil {
		return
	}
	s.warningSourcesMu.Lock()
	s.warningSources = append(s.warningSources, source)
	s.warningSourcesMu.Unlock()
}

// AddAdminRuntimeWarningSource registers an administrator-only producer.
func (s *service) AddAdminRuntimeWarningSource(source func() []string) {
	if source == nil {
		return
	}
	s.warningSourcesMu.Lock()
	s.adminWarningSources = append(s.adminWarningSources, source)
	s.warningSourcesMu.Unlock()
}

// adminRuntimeWarningsFromSources evaluates every administrator-only source.
func (s *service) adminRuntimeWarningsFromSources() []string {
	s.warningSourcesMu.RLock()
	sources := append([]func() []string(nil), s.adminWarningSources...)
	s.warningSourcesMu.RUnlock()
	var out []string
	for _, src := range sources {
		out = append(out, src()...)
	}
	return out
}

// runtimeWarningsFromSources evaluates every registered source.
func (s *service) runtimeWarningsFromSources() []string {
	s.warningSourcesMu.RLock()
	sources := append([]func() []string(nil), s.warningSources...)
	s.warningSourcesMu.RUnlock()
	var out []string
	for _, src := range sources {
		out = append(out, src()...)
	}
	return out
}

// SetScanSummaryEnricher installs the SecurityScanEnricher used by
// ListServers to populate Server.SecurityScan. Called once during wire-up
// in internal/server.NewServerWithConfigPath right after the scanner is
// constructed. nil disables enrichment.
func (s *service) SetScanSummaryEnricher(e SecurityScanEnricher) {
	s.scanEnricherMu.Lock()
	s.scanEnricher = e
	s.scanEnricherMu.Unlock()
}

func (s *service) getScanEnricher() SecurityScanEnricher {
	s.scanEnricherMu.RLock()
	defer s.scanEnricherMu.RUnlock()
	return s.scanEnricher
}

// NewService creates a new management service with the given dependencies.
// The runtime parameter should implement RuntimeOperations (typically *runtime.Runtime).
func NewService(
	runtime RuntimeOperations,
	cfg *config.Config,
	configPath string,
	eventEmitter EventEmitter,
	secretResolver *secret.Resolver,
	logger *zap.SugaredLogger,
) Service {
	return &service{
		runtime:        runtime,
		config:         cfg,
		configPath:     configPath,
		eventEmitter:   eventEmitter,
		secretResolver: secretResolver,
		logger:         logger,
	}
}

// checkWriteGates verifies if write operations are allowed based on configuration.
// Returns an error if disable_management or read_only mode is enabled.
func (s *service) checkWriteGates() error {
	if s.config.DisableManagement {
		return fmt.Errorf("management operations are disabled (disable_management=true)")
	}
	if s.config.ReadOnlyMode {
		return fmt.Errorf("management operations are disabled (read_only_mode=true)")
	}
	return nil
}

// ListServers returns all configured servers with aggregate statistics.
// This is a read operation and never blocked by configuration gates.
// stringifyDiagnosticField coerces a diagnostic code/severity field to a
// plain string regardless of whether it was encoded as a Go named-string
// type (diagnostics.Code, diagnostics.Severity) or a plain string after a
// JSON round-trip. Spec 044.
func stringifyDiagnosticField(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		// Named string types (e.g. `type Code string`) won't match `string`
		// above, but their underlying value is still a string. Use the
		// generic `%v` formatter to extract it safely.
		return fmt.Sprintf("%v", x)
	}
}

func (s *service) ListServers(ctx context.Context) ([]*contracts.Server, *contracts.ServerStats, error) {
	// Get servers from runtime
	serversRaw, err := s.runtime.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to list servers", "error", err)
		return nil, nil, fmt.Errorf("failed to list servers: %w", err)
	}

	// Convert to contracts.Server format
	servers := make([]*contracts.Server, 0, len(serversRaw))
	stats := &contracts.ServerStats{}

	for _, srvRaw := range serversRaw {
		// Convert map to Server struct
		srv := &contracts.Server{}

		// Extract basic fields
		if name, ok := srvRaw["name"].(string); ok {
			srv.Name = name
		}
		if id, ok := srvRaw["id"].(string); ok {
			srv.ID = id
		}
		// Fallback: use name as ID if id is empty
		if srv.ID == "" {
			srv.ID = srv.Name
		}
		if protocol, ok := srvRaw["protocol"].(string); ok {
			srv.Protocol = protocol
		}
		if enabled, ok := srvRaw["enabled"].(bool); ok {
			srv.Enabled = enabled
		}
		if connected, ok := srvRaw["connected"].(bool); ok {
			srv.Connected = connected
		}
		if connecting, ok := srvRaw["connecting"].(bool); ok {
			srv.Connecting = connecting
		}
		if quarantined, ok := srvRaw["quarantined"].(bool); ok {
			srv.Quarantined = quarantined
		}
		if status, ok := srvRaw["status"].(string); ok {
			srv.Status = status
		}
		if lastError, ok := srvRaw["last_error"].(string); ok {
			srv.LastError = lastError
		}
		if url, ok := srvRaw["url"].(string); ok {
			srv.URL = url
		}
		if command, ok := srvRaw["command"].(string); ok {
			srv.Command = command
		}
		if args, ok := srvRaw["args"].([]string); ok {
			srv.Args = args
		} else if argsI, ok := srvRaw["args"].([]interface{}); ok {
			srv.Args = make([]string, 0, len(argsI))
			for _, a := range argsI {
				if s, ok := a.(string); ok {
					srv.Args = append(srv.Args, s)
				}
			}
		}
		if workingDir, ok := srvRaw["working_dir"].(string); ok {
			srv.WorkingDir = workingDir
		}

		// Extract headers and env. Accept both typed (map[string]string,
		// the shape used by the in-process StateView path) and generic
		// (map[string]interface{}, the shape after a JSON round-trip)
		// so this works regardless of how the runtime layer delivered
		// the server map. Header redaction is applied later in the HTTP
		// layer (see httpapi/server.go:redactServerSecrets).
		if headersTyped, ok := srvRaw["headers"].(map[string]string); ok && len(headersTyped) > 0 {
			srv.Headers = headersTyped
		} else if headersGeneric, ok := srvRaw["headers"].(map[string]interface{}); ok && len(headersGeneric) > 0 {
			srv.Headers = make(map[string]string, len(headersGeneric))
			for k, v := range headersGeneric {
				if vStr, ok := v.(string); ok {
					srv.Headers[k] = vStr
				}
			}
		}
		if envTyped, ok := srvRaw["env"].(map[string]string); ok && len(envTyped) > 0 {
			srv.Env = envTyped
		} else if envGeneric, ok := srvRaw["env"].(map[string]interface{}); ok && len(envGeneric) > 0 {
			srv.Env = make(map[string]string, len(envGeneric))
			for k, v := range envGeneric {
				if vStr, ok := v.(string); ok {
					srv.Env[k] = vStr
				}
			}
		}

		// Extract isolation overrides if present. Like OAuth above, both
		// typed and generic map shapes are accepted so this path works
		// whether the runtime provides a map[string]interface{} directly
		// or goes through a json round-trip first.
		if isoRaw, ok := srvRaw["isolation"].(map[string]interface{}); ok && isoRaw != nil {
			iso := &contracts.IsolationConfig{}
			// `enabled` is the EFFECTIVE state; `enabled_override` is the raw
			// tri-state and is absent when the server inherits (GH #1142).
			if enabled, ok := isoRaw["enabled"].(bool); ok {
				iso.Enabled = enabled
			}
			if override, ok := isoRaw["enabled_override"].(bool); ok {
				iso.EnabledOverride = config.BoolPtr(override)
			}
			if modeOverride, ok := isoRaw["mode_override"].(string); ok {
				iso.ModeOverride = modeOverride
			}
			if img, ok := isoRaw["image"].(string); ok {
				iso.Image = img
			}
			if nm, ok := isoRaw["network_mode"].(string); ok {
				iso.NetworkMode = nm
			}
			if extra, ok := isoRaw["extra_args"].([]string); ok {
				iso.ExtraArgs = extra
			} else if extraI, ok := isoRaw["extra_args"].([]interface{}); ok {
				iso.ExtraArgs = make([]string, 0, len(extraI))
				for _, a := range extraI {
					if s, ok := a.(string); ok {
						iso.ExtraArgs = append(iso.ExtraArgs, s)
					}
				}
			}
			if wd, ok := isoRaw["working_dir"].(string); ok {
				iso.WorkingDir = wd
			}
			srv.Isolation = iso
		}

		// Resolution block: explains WHY the server is (or is not) isolated so a
		// UI can render "inherits global: docker" instead of a bare toggle.
		if effRaw, ok := srvRaw["isolation_effective"].(map[string]interface{}); ok && effRaw != nil {
			eff := &contracts.IsolationEffective{}
			if mode, ok := effRaw["mode"].(string); ok {
				eff.Mode = mode
			}
			if isolated, ok := effRaw["isolated"].(bool); ok {
				eff.Isolated = isolated
			}
			if globalMode, ok := effRaw["global_mode"].(string); ok {
				eff.GlobalMode = globalMode
			}
			if inherited, ok := effRaw["inherited"].(bool); ok {
				eff.Inherited = inherited
			}
			if source, ok := effRaw["source"].(string); ok {
				eff.Source = source
			}
			srv.IsolationEffective = eff
		}

		// Populate resolved isolation defaults so UI clients (macOS tray,
		// web UI) can render meaningful placeholders for the override
		// fields. Only meaningful for stdio servers — HTTP servers don't
		// run in containers. We compute this regardless of whether the
		// server is currently isolated; the UI uses it as a hint.
		if srv.Protocol == "stdio" && srv.Command != "" && s.config != nil && s.config.DockerIsolation != nil {
			im := core.NewIsolationManager(s.config.DockerIsolation)
			// Args are load-bearing, not decoration: the git-capable image
			// substitution (#1143) is derived from them, so dropping them here
			// makes the placeholder resolve a different image than the spawn
			// path and the two surfaces disagree.
			tmpCfg := &config.ServerConfig{Name: srv.Name, Command: srv.Command, Args: srv.Args}
			if defaults := im.ResolveDefaults(tmpCfg); defaults != nil {
				srv.IsolationDefaults = &contracts.IsolationDefaults{
					RuntimeType: defaults.RuntimeType,
					Image:       defaults.Image,
					NetworkMode: defaults.NetworkMode,
					ExtraArgs:   defaults.ExtraArgs,
					WorkingDir:  defaults.ContainerWorkingDir,
				}
			}
		}

		if authenticated, ok := srvRaw["authenticated"].(bool); ok {
			srv.Authenticated = authenticated
		}

		// Extract OAuth config if present
		if oauthRaw, ok := srvRaw["oauth"].(map[string]interface{}); ok && oauthRaw != nil {
			oauthCfg := &contracts.OAuthConfig{}
			if clientID, ok := oauthRaw["client_id"].(string); ok {
				oauthCfg.ClientID = clientID
			}
			if v, ok := oauthRaw["client_secret"].(string); ok {
				oauthCfg.ClientSecret = v
			}
			if v, ok := oauthRaw["redirect_uri"].(string); ok {
				oauthCfg.RedirectURI = v
			}
			if v, ok := oauthRaw["callback_base_url"].(string); ok {
				oauthCfg.CallbackBaseURL = v
			}
			// Try both []string (from runtime) and []interface{} (from generic conversion)
			if scopes, ok := oauthRaw["scopes"].([]string); ok {
				oauthCfg.Scopes = scopes
			} else if scopes, ok := oauthRaw["scopes"].([]interface{}); ok {
				oauthCfg.Scopes = make([]string, 0, len(scopes))
				for _, scope := range scopes {
					if scopeStr, ok := scope.(string); ok {
						oauthCfg.Scopes = append(oauthCfg.Scopes, scopeStr)
					}
				}
			}
			contracts.ApplyOAuthRuntimeState(oauthCfg, oauthRaw)
			// Try both map[string]string (from runtime) and map[string]interface{} (from generic conversion)
			if extraParams, ok := oauthRaw["extra_params"].(map[string]string); ok {
				oauthCfg.ExtraParams = extraParams
			} else if extraParams, ok := oauthRaw["extra_params"].(map[string]interface{}); ok {
				oauthCfg.ExtraParams = make(map[string]string)
				for k, v := range extraParams {
					if vStr, ok := v.(string); ok {
						oauthCfg.ExtraParams[k] = vStr
					}
				}
			}
			if redirectPort, ok := oauthRaw["redirect_port"].(int); ok {
				oauthCfg.RedirectPort = redirectPort
			}
			if enabled, ok := oauthRaw["refresh_replay_enabled"].(bool); ok {
				oauthCfg.RefreshReplayEnabled = &enabled
			}
			if skip, ok := oauthRaw["skip_issuer_validation"].(bool); ok {
				oauthCfg.SkipIssuerValidation = &skip
			}
			if pkceEnabled, ok := oauthRaw["pkce_enabled"].(bool); ok {
				oauthCfg.PKCEEnabled = pkceEnabled
			}
			if v, ok := oauthRaw["authorization_endpoint"].(string); ok {
				oauthCfg.AuthorizationEndpoint = v
			}
			if v, ok := oauthRaw["token_endpoint"].(string); ok {
				oauthCfg.TokenEndpoint = v
			}
			if v, ok := oauthRaw["registration_endpoint"].(string); ok {
				oauthCfg.RegistrationEndpoint = v
			}
			if v, ok := oauthRaw["auth_server_metadata_url"].(string); ok {
				oauthCfg.AuthServerMetadataURL = v
			}
			if tokenExpiresAt, ok := oauthRaw["token_expires_at"].(string); ok && tokenExpiresAt != "" {
				if parsedTime, err := time.Parse(time.RFC3339, tokenExpiresAt); err == nil {
					oauthCfg.TokenExpiresAt = &parsedTime
				}
			}
			if tokenValid, ok := oauthRaw["token_valid"].(bool); ok {
				oauthCfg.TokenValid = tokenValid
			}
			if v, ok := oauthRaw["autodiscovery"].(bool); ok {
				oauthCfg.Autodiscovery = v
			}
			srv.OAuth = oauthCfg
		}

		// Extract numeric fields
		if toolCount, ok := srvRaw["tool_count"].(int); ok {
			srv.ToolCount = toolCount
			// Only count tools from servers that actually contribute available
			// tools: enabled, and not quarantined (#1064 -- a quarantined
			// server's tools are refused at dispatch and purged from the index).
			if config.ServerContributesTools(srv.Enabled, srv.Quarantined) {
				stats.TotalTools += toolCount
			}
		}
		if retryCount, ok := srvRaw["retry_count"].(int); ok {
			srv.ReconnectCount = retryCount
		}

		// Extract timestamp fields
		if created, ok := srvRaw["created"].(time.Time); ok {
			srv.Created = created
		}
		if updated, ok := srvRaw["updated"].(time.Time); ok {
			srv.Updated = updated
		}

		// Extract reconnect_on_use
		if reconnectOnUse, ok := srvRaw["reconnect_on_use"].(bool); ok {
			srv.ReconnectOnUse = reconnectOnUse
		}

		// Project the runtime's sleeping marker onto the DTO
		// so REST clients read the same value as the stateview.
		if sleeping, ok := srvRaw["sleeping"].(bool); ok {
			srv.Sleeping = sleeping
		}

		// MCP-2940: project the per-server auto-approve intent. Tri-state
		// *bool — only set the pointer when the key is present so an unset
		// flag stays nil and the Web UI toggle can tell unset from false.
		if autoApprove, ok := srvRaw["auto_approve_tool_changes"].(bool); ok {
			v := autoApprove
			srv.AutoApproveToolChanges = &v
		}

		// Spec 116 FR-017: the committed generation and incarnation (int64 in
		// the runtime projection). Clients echo the incarnation back as
		// expected_incarnation on approval writes.
		if g, ok := srvRaw["generation"].(int64); ok {
			srv.Generation = g
		}
		if inc, ok := srvRaw["incarnation"].(int64); ok {
			srv.Incarnation = inc
		}

		// Spec 112: project the forward_headers allowlist (names only).
		if names, ok := srvRaw["forward_headers"].([]string); ok && len(names) > 0 {
			srv.ForwardHeaders = append([]string(nil), names...)
		}
		if names, ok := srvRaw["depends_on"].([]string); ok && len(names) > 0 {
			srv.DependsOn = append([]string(nil), names...)
		}

		// #1964: project which client features the server may use.
		if names, ok := srvRaw["client_features"].([]string); ok && len(names) > 0 {
			srv.ClientFeatures = append([]string(nil), names...)
		}

		// Spec 086: project the per-server trust tier (auto|scan|manual) so the
		// GET payload, `mcpproxy upstream list` and the SSE servers.changed
		// embed can read back the persisted mode. Plain string — an absent key
		// leaves it empty, which contracts.Server omits from the wire.
		if trustMode, ok := srvRaw["trust_mode"].(string); ok {
			srv.TrustMode = trustMode
		}
		if mode, ok := srvRaw["tool_argument_error_mode"].(string); ok {
			srv.ToolArgumentErrorMode = mode
		}

		// MCP-3322: project the per-server init_timeout override. The runtime
		// emits it as a duration string; accept a typed *config.Duration too in
		// case the map was delivered without a JSON round-trip.
		if its, ok := srvRaw["init_timeout"].(string); ok && its != "" {
			if d, err := time.ParseDuration(its); err == nil {
				v := config.Duration(d)
				srv.InitTimeout = &v
			}
		} else if itd, ok := srvRaw["init_timeout"].(*config.Duration); ok && itd != nil {
			v := *itd
			srv.InitTimeout = &v
		}

		// Extract unified health status
		if health, ok := srvRaw["health"].(*contracts.HealthStatus); ok {
			srv.Health = health
		}

		// Spec 044 — extract structured diagnostic + stable error code.
		// The runtime layer already encodes these as a map[string]interface{}
		// alongside the raw code string.
		if errCode, ok := srvRaw["error_code"].(string); ok && errCode != "" {
			srv.ErrorCode = errCode
		}
		if diagRaw, ok := srvRaw["diagnostic"].(map[string]interface{}); ok && diagRaw != nil {
			d := &contracts.Diagnostic{}
			// Code arrives as diagnostics.Code (a named string type) when the
			// map is produced directly by runtime.GetAllServers, and as a
			// plain string after a JSON round-trip. Handle both.
			d.Code = stringifyDiagnosticField(diagRaw["code"])
			d.Severity = stringifyDiagnosticField(diagRaw["severity"])
			if cause, ok := diagRaw["cause"].(string); ok {
				// Audit F12: same double-wrapper the runtime already collapses on
				// last_error — mcp-go's transport wraps a send failure with
				// "failed to send request" at two nesting levels. The diagnostic
				// takes its cause straight from the raw connect error, so it
				// needs the same treatment or the detail panel repeats itself.
				d.Cause = stringutil.CollapseRepeatedErrorWrappers(cause)
			}
			if detected, ok := diagRaw["detected_at"].(time.Time); ok && !detected.IsZero() {
				t := detected
				d.DetectedAt = &t
			}
			if um, ok := diagRaw["user_message"].(string); ok {
				d.UserMessage = um
			}
			if docs, ok := diagRaw["docs_url"].(string); ok {
				d.DocsURL = docs
			}
			// fix_steps arrives as the concrete []diagnostics.FixStep slice
			// from runtime.GetAllServers, or as []interface{} after a JSON
			// round-trip. Use a JSON round-trip that works for both shapes —
			// it's cheap and sidesteps the type-assertion explosion.
			if steps, ok := diagRaw["fix_steps"]; ok && steps != nil {
				if raw, err := json.Marshal(steps); err == nil {
					_ = json.Unmarshal(raw, &d.FixSteps)
				}
			}
			srv.Diagnostic = d
		}

		// MCP-901 — project registry provenance so the approval/quarantine
		// view can show a server's origin. The SSE servers.changed embed
		// shares this projection (buildServersChangedPayload → ListServers),
		// so it stays in parity automatically.
		if regID, ok := srvRaw["source_registry_id"].(string); ok && regID != "" {
			srv.SourceRegistryID = regID
		}
		if prov, ok := srvRaw["source_registry_provenance"].(string); ok && prov != "" {
			srv.SourceRegistryProvenance = prov
		}

		servers = append(servers, srv)

		// Update stats
		stats.TotalServers++
		if srv.Connected {
			stats.ConnectedServers++
		}
		if srv.Quarantined {
			stats.QuarantinedServers++
		}
	}

	// Enrich with security scan summary so REST and the SSE servers.changed
	// embed share a single enrichment site. mergeServers on the Web UI
	// deletes absent fields from incoming payloads, so any field added later
	// on only one path silently goes stale on the other. Lives here so the
	// runtime's emitServersChanged → buildServersChangedPayload chain (which
	// calls ListServers) carries SecurityScan automatically.
	if enricher := s.getScanEnricher(); enricher != nil {
		for _, srv := range servers {
			if srv == nil {
				continue
			}
			if summary := enricher.GetSecurityScanSummary(ctx, srv.Name); summary != nil {
				srv.SecurityScan = summary
			}
		}
	}

	return servers, stats, nil
}

// GetServerLogs retrieves recent log entries for a specific server.
// This is a read operation and never blocked by configuration gates.
func (s *service) GetServerLogs(ctx context.Context, name string, tail int) ([]contracts.LogEntry, error) {
	// TODO: Implement later (not in critical path)
	return nil, fmt.Errorf("not implemented")
}

// EnableServer enables or disables a specific upstream server.
func (s *service) EnableServer(ctx context.Context, name string, enabled bool) error {
	// Check configuration gates
	if err := s.checkWriteGates(); err != nil {
		s.logger.Warnw("EnableServer blocked by configuration gate",
			"server", name,
			"enabled", enabled,
			"error", err)
		return err
	}

	// Delegate to runtime
	if err := s.runtime.EnableServerCtx(ctx, name, enabled); err != nil {
		s.logger.Errorw("Failed to enable/disable server",
			"server", name,
			"enabled", enabled,
			"error", err)
		return fmt.Errorf("failed to enable server '%s': %w", name, err)
	}

	s.logger.Infow("Successfully changed server enabled state",
		"server", name,
		"enabled", enabled)

	// Note: Runtime already emits the event, so we don't duplicate it here
	return nil
}

// RestartServer stops and restarts a specific upstream server connection.
func (s *service) RestartServer(ctx context.Context, name string) error {
	// Check configuration gates
	if err := s.checkWriteGates(); err != nil {
		s.logger.Warnw("RestartServer blocked by configuration gate",
			"server", name,
			"error", err)
		return err
	}

	// Delegate to runtime
	if err := s.runtime.RestartServerCtx(ctx, name); err != nil {
		s.logger.Errorw("Failed to restart server",
			"server", name,
			"error", err)
		return fmt.Errorf("failed to restart server '%s': %w", name, err)
	}

	s.logger.Infow("Successfully restarted server", "server", name)

	// Note: Runtime already emits the event, so we don't duplicate it here
	return nil
}

// T070: RestartAll restarts all configured servers sequentially.
// Continues on partial failures and returns detailed results.
func (s *service) RestartAll(ctx context.Context) (*BulkOperationResult, error) {
	startTime := time.Now()
	correlationID := reqcontext.GetCorrelationID(ctx)
	source := reqcontext.GetRequestSource(ctx)
	maxWorkers := 4

	s.logger.Infow("Bulk operation initiated",
		"operation", "restart_all",
		"correlation_id", correlationID,
		"source", source)

	// Check configuration gates
	if err := s.checkWriteGates(); err != nil {
		s.logger.Warnw("RestartAll blocked by configuration gate",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, err
	}

	// Get all servers
	servers, err := s.runtime.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to get servers for RestartAll",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, fmt.Errorf("failed to get servers: %w", err)
	}

	result := &BulkOperationResult{
		Errors: make(map[string]string),
	}

	// Collect valid server names
	targetServers := make([]string, 0, len(servers))
	for _, server := range servers {
		name, ok := server["name"].(string)
		if !ok {
			s.logger.Warnw("Server missing name field, skipping",
				"correlation_id", correlationID,
				"server", server)
			continue
		}
		targetServers = append(targetServers, name)
	}

	result.Total = len(targetServers)
	if len(targetServers) == 0 {
		return result, nil
	}

	// Parallelize restarts with a small worker pool
	sem := make(chan struct{}, maxWorkers)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, name := range targetServers {
		// Respect context cancellation before spawning
		select {
		case <-ctx.Done():
			mu.Lock()
			result.Errors[name] = ctx.Err().Error()
			result.Failed++
			mu.Unlock()
			continue
		default:
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(serverName string) {
			defer wg.Done()
			defer func() { <-sem }()

			if err := s.runtime.RestartServerCtx(ctx, serverName); err != nil {
				s.logger.Errorw("Failed to restart server in bulk operation",
					"correlation_id", correlationID,
					"server", serverName,
					"error", err)
				mu.Lock()
				result.Failed++
				result.Errors[serverName] = err.Error()
				mu.Unlock()
				return
			}

			s.logger.Infow("Successfully restarted server in bulk operation",
				"correlation_id", correlationID,
				"server", serverName)
			mu.Lock()
			result.Successful++
			mu.Unlock()
		}(name)
	}

	wg.Wait()

	duration := time.Since(startTime)
	s.logger.Infow("RestartAll completed",
		"correlation_id", correlationID,
		"source", source,
		"duration_ms", duration.Milliseconds(),
		"total", result.Total,
		"successful", result.Successful,
		"failed", result.Failed)

	return result, nil
}

// T071: EnableAll enables all configured servers.
// Continues on partial failures and returns detailed results.
func (s *service) EnableAll(ctx context.Context) (*BulkOperationResult, error) {
	startTime := time.Now()
	correlationID := reqcontext.GetCorrelationID(ctx)
	source := reqcontext.GetRequestSource(ctx)

	s.logger.Infow("Bulk operation initiated",
		"operation", "enable_all",
		"correlation_id", correlationID,
		"source", source)

	// Check configuration gates
	if err := s.checkWriteGates(); err != nil {
		s.logger.Warnw("EnableAll blocked by configuration gate",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, err
	}

	// Get all servers
	servers, err := s.runtime.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to get servers for EnableAll",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, fmt.Errorf("failed to get servers: %w", err)
	}

	// Filter to only servers that actually need an update
	targetServers := make([]string, 0, len(servers))
	for _, server := range servers {
		name, ok := server["name"].(string)
		enabled, hasEnabled := server["enabled"].(bool)
		if !ok {
			s.logger.Warnw("Server missing name field, skipping",
				"correlation_id", correlationID,
				"server", server)
			continue
		}
		if hasEnabled && enabled {
			continue // Already enabled; skip
		}
		targetServers = append(targetServers, name)
	}

	// Short-circuit if there's nothing to do
	if len(targetServers) == 0 {
		return &BulkOperationResult{
			Total:      0,
			Successful: 0,
			Failed:     0,
			Errors:     map[string]string{},
		}, nil
	}

	// Apply changes in one batch to reduce config writes
	perServerErrs, opErr := s.runtime.BulkEnableServers(targetServers, true)
	if opErr != nil {
		s.logger.Errorw("Failed to enable servers in bulk operation",
			"correlation_id", correlationID,
			"source", source,
			"error", opErr)
		return nil, opErr
	}

	result := &BulkOperationResult{
		Total:  len(targetServers),
		Errors: make(map[string]string),
	}

	for _, name := range targetServers {
		if errMsg, exists := perServerErrs[name]; exists && errMsg != nil {
			result.Failed++
			result.Errors[name] = errMsg.Error()
		} else {
			result.Successful++
		}
	}

	duration := time.Since(startTime)
	s.logger.Infow("EnableAll completed",
		"correlation_id", correlationID,
		"source", source,
		"duration_ms", duration.Milliseconds(),
		"total", result.Total,
		"successful", result.Successful,
		"failed", result.Failed)

	return result, nil
}

// T072: DisableAll disables all configured servers.
// Continues on partial failures and returns detailed results.
func (s *service) DisableAll(ctx context.Context) (*BulkOperationResult, error) {
	startTime := time.Now()
	correlationID := reqcontext.GetCorrelationID(ctx)
	source := reqcontext.GetRequestSource(ctx)

	s.logger.Infow("Bulk operation initiated",
		"operation", "disable_all",
		"correlation_id", correlationID,
		"source", source)

	// Check configuration gates
	if err := s.checkWriteGates(); err != nil {
		s.logger.Warnw("DisableAll blocked by configuration gate",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, err
	}

	// Get all servers
	servers, err := s.runtime.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to get servers for DisableAll",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, fmt.Errorf("failed to get servers: %w", err)
	}

	// Filter to only servers that actually need to be disabled
	targetServers := make([]string, 0, len(servers))
	for _, server := range servers {
		name, ok := server["name"].(string)
		enabled, hasEnabled := server["enabled"].(bool)
		if !ok {
			s.logger.Warnw("Server missing name field, skipping",
				"correlation_id", correlationID,
				"server", server)
			continue
		}
		if hasEnabled && !enabled {
			continue // Already disabled
		}
		targetServers = append(targetServers, name)
	}

	if len(targetServers) == 0 {
		return &BulkOperationResult{
			Total:      0,
			Successful: 0,
			Failed:     0,
			Errors:     map[string]string{},
		}, nil
	}

	perServerErrs, opErr := s.runtime.BulkEnableServers(targetServers, false)
	if opErr != nil {
		s.logger.Errorw("Failed to disable servers in bulk operation",
			"correlation_id", correlationID,
			"source", source,
			"error", opErr)
		return nil, opErr
	}

	result := &BulkOperationResult{
		Total:  len(targetServers),
		Errors: make(map[string]string),
	}

	for _, name := range targetServers {
		if errMsg, exists := perServerErrs[name]; exists && errMsg != nil {
			result.Failed++
			result.Errors[name] = errMsg.Error()
		} else {
			result.Successful++
		}
	}

	duration := time.Since(startTime)
	s.logger.Infow("DisableAll completed",
		"correlation_id", correlationID,
		"source", source,
		"duration_ms", duration.Milliseconds(),
		"total", result.Total,
		"successful", result.Successful,
		"failed", result.Failed)

	return result, nil
}

// Doctor is now implemented in diagnostics.go (T040-T044)

// GetServerTools retrieves all tools for a specific upstream server (T013).
// This method delegates to runtime's GetServerTools() which reads from StateView cache.
func (s *service) GetServerTools(ctx context.Context, name string) ([]map[string]interface{}, error) {
	// Validate input
	if name == "" {
		return nil, fmt.Errorf("server name required")
	}

	// Delegate to runtime (existing implementation)
	tools, err := s.runtime.GetServerTools(name)
	if err != nil {
		return nil, fmt.Errorf("failed to get tools: %w", err)
	}

	// Enrich with approval status from storage
	for i, tool := range tools {
		toolName, _ := tool["name"].(string)
		if toolName == "" {
			continue
		}
		if record, err := s.runtime.GetToolApproval(name, toolName); err == nil && record != nil {
			tools[i]["approval_status"] = string(record.Status)
			// Scan-gate hold evidence (spec 086 FR-018): why the tool is held,
			// including the matched TPA signature / check ids. Omitted entirely
			// when there is no scan hold, so pre-existing records are unchanged.
			if record.HeldReason != "" {
				tools[i]["held_reason"] = record.HeldReason
				tools[i]["held_verdict"] = record.HeldVerdict
				tools[i]["held_signals"] = record.HeldSignals
			}
		}
	}

	return tools, nil
}

// TriggerOAuthLogin initiates OAuth authentication flow for a server (T014).
// This method checks config gates, delegates to runtime, and emits events on completion.
func (s *service) TriggerOAuthLogin(ctx context.Context, name string) error {
	// Validate input
	if name == "" {
		return fmt.Errorf("server name required")
	}

	// Check configuration gates (T015)
	if err := s.checkWriteGates(); err != nil {
		return err
	}

	// Delegate to runtime (existing implementation)
	if err := s.runtime.TriggerOAuthLogin(name); err != nil {
		return fmt.Errorf("failed to start OAuth: %w", err)
	}

	// Event will be emitted by upstream manager on OAuth completion
	// (existing behavior - no changes needed)

	return nil
}

// OpenURLSignIn opens the sign-in page a server asked for itself, behind the
// same write gates as a login.
func (s *service) OpenURLSignIn(_ context.Context, name, signInURL string, opts core.LoginOptions) (*core.OAuthStartResult, error) {
	if name == "" {
		return nil, fmt.Errorf("server name required")
	}
	if err := s.checkWriteGates(); err != nil {
		return nil, err
	}
	return s.runtime.OpenURLSignIn(name, signInURL, opts)
}

// TriggerOAuthLoginQuick initiates OAuth and returns browser status immediately (Spec 020 fix).
// Unlike TriggerOAuthLogin which runs fully async, this returns actual browser_opened, auth_url status.
func (s *service) TriggerOAuthLoginQuick(ctx context.Context, name string, opts core.LoginOptions) (*core.OAuthStartResult, error) {
	// Validate input
	if name == "" {
		return nil, fmt.Errorf("server name required")
	}

	// Check configuration gates (T015)
	if err := s.checkWriteGates(); err != nil {
		return nil, err
	}

	// Delegate to runtime's quick OAuth method
	result, err := s.runtime.TriggerOAuthLoginQuick(name, opts)
	if err != nil {
		return result, fmt.Errorf("failed to start OAuth: %w", err)
	}

	// Event will be emitted by upstream manager on OAuth completion
	return result, nil
}

// AuthStatus returns detailed OAuth authentication status for a specific server.
func (s *service) AuthStatus(ctx context.Context, name string) (*contracts.AuthStatus, error) {
	// TODO: Implement later (not in critical path)
	return nil, fmt.Errorf("not implemented")
}

// TriggerOAuthLogout clears OAuth token and disconnects a specific server.
// This method checks config gates, delegates to runtime, and emits events on completion.
func (s *service) TriggerOAuthLogout(ctx context.Context, name string) (*contracts.TokenRevocation, error) {
	correlationID := reqcontext.GetCorrelationID(ctx)
	source := reqcontext.GetRequestSource(ctx)

	// Validate input
	if name == "" {
		return nil, fmt.Errorf("server name required")
	}

	s.logger.Infow("OAuth logout initiated",
		"correlation_id", correlationID,
		"source", source,
		"server", name)

	// Check configuration gates
	if err := s.checkWriteGates(); err != nil {
		s.logger.Warnw("TriggerOAuthLogout blocked by configuration gate",
			"correlation_id", correlationID,
			"source", source,
			"server", name,
			"error", err)
		return nil, err
	}

	// Delegate to runtime
	revocation, err := s.runtime.TriggerOAuthLogout(name)
	if err != nil {
		s.logger.Errorw("Failed to trigger OAuth logout",
			"correlation_id", correlationID,
			"source", source,
			"server", name,
			"error", err)
		return nil, fmt.Errorf("failed to logout: %w", err)
	}
	revocationStatus := ""
	if revocation != nil {
		revocationStatus = revocation.Status
	}

	s.logger.Infow("OAuth logout completed successfully",
		"correlation_id", correlationID,
		"source", source,
		"server", name,
		"upstream_revocation", revocationStatus)

	// Emit event for UI updates
	if s.eventEmitter != nil {
		s.eventEmitter.EmitServersChanged("oauth_logout", map[string]any{"server": name})
	}

	return revocation, nil
}

// LogoutAllOAuth clears OAuth tokens for all OAuth-enabled servers.
// Returns BulkOperationResult with success/failure counts.
func (s *service) LogoutAllOAuth(ctx context.Context) (*BulkOperationResult, error) {
	startTime := time.Now()
	correlationID := reqcontext.GetCorrelationID(ctx)
	source := reqcontext.GetRequestSource(ctx)

	s.logger.Infow("Bulk OAuth logout initiated",
		"correlation_id", correlationID,
		"source", source)

	// Check configuration gates
	if err := s.checkWriteGates(); err != nil {
		s.logger.Warnw("LogoutAllOAuth blocked by configuration gate",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, err
	}

	// Get all servers
	servers, err := s.runtime.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to get servers for LogoutAllOAuth",
			"correlation_id", correlationID,
			"source", source,
			"error", err)
		return nil, fmt.Errorf("failed to get servers: %w", err)
	}

	result := &BulkOperationResult{
		Errors:      make(map[string]string),
		Revocations: make(map[string]*contracts.TokenRevocation),
	}

	// Filter to only OAuth-enabled servers and attempt logout
	for _, server := range servers {
		name, ok := server["name"].(string)
		if !ok {
			continue
		}

		// Check if server has OAuth config
		if _, hasOAuth := server["oauth"]; !hasOAuth {
			continue
		}

		result.Total++

		revocation, err := s.runtime.TriggerOAuthLogout(name)
		if err != nil {
			s.logger.Warnw("Failed to logout OAuth server in bulk operation",
				"correlation_id", correlationID,
				"server", name,
				"error", err)
			result.Failed++
			result.Errors[name] = err.Error()
		} else {
			result.Successful++
			if revocation != nil {
				result.Revocations[name] = revocation
			}
		}
	}

	duration := time.Since(startTime)
	s.logger.Infow("LogoutAllOAuth completed",
		"correlation_id", correlationID,
		"source", source,
		"duration_ms", duration.Milliseconds(),
		"total", result.Total,
		"successful", result.Successful,
		"failed", result.Failed)

	// Emit single event for all changes
	if s.eventEmitter != nil && result.Successful > 0 {
		s.eventEmitter.EmitServersChanged("oauth_logout_all", map[string]any{
			"count": result.Successful,
		})
	}

	return result, nil
}
