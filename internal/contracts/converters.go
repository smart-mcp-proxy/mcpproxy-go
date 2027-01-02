package contracts

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// ConvertServerConfig converts a config.ServerConfig to a contracts.Server.
//
// globalIsolation is the global docker_isolation block; it is required to
// resolve the EFFECTIVE isolation state, which is what `isolation.enabled`
// reports on the wire (GH #1142). Pass nil only when no global config exists —
// that resolves to "no isolation", the same answer the spawn path gives.
func ConvertServerConfig(cfg *config.ServerConfig, globalIsolation *config.DockerIsolationConfig, status string, connected bool, toolCount int, authenticated bool) *Server {
	server := &Server{
		ID:             cfg.Name,
		Name:           cfg.Name,
		URL:            cfg.URL,
		Protocol:       cfg.Protocol,
		Command:        cfg.Command,
		Args:           cfg.Args,
		WorkingDir:     cfg.WorkingDir,
		Env:            cfg.Env,
		Headers:        cfg.Headers,
		Enabled:        cfg.Enabled,
		Quarantined:    cfg.Quarantined,
		Connected:      connected,
		Status:         status,
		ToolCount:      toolCount,
		Created:        cfg.Created,
		Updated:        cfg.Updated,
		ReconnectCount: 0, // TODO: Get from runtime status
		Authenticated:  authenticated,
		// MCP-901: carry registry provenance so the approval/quarantine view
		// can show a server's origin. Empty for manually-configured servers.
		SourceRegistryID:         cfg.SourceRegistryID,
		SourceRegistryProvenance: cfg.SourceRegistryProvenance,
		// MCP-2940: surface the per-server auto-approve intent (tri-state *bool)
		// so the Web UI toggle reflects the persisted value.
		AutoApproveToolChanges: cfg.AutoApproveToolChanges,
		// Spec 086: surface the per-server trust_mode so callers can read back the
		// persisted trust tier they set via PATCH/POST.
		TrustMode:             cfg.TrustMode,
		ToolArgumentErrorMode: cfg.ToolArgumentErrorMode,
		// MCP-3322: surface the per-server init_timeout override so callers can
		// read back a configured handshake deadline.
		InitTimeout: cfg.InitTimeout,
		// F9: surface the per-server prompt-aggregation override so a caller that
		// PATCHed it can read it back.
		ExposePrompts:   cfg.ExposePrompts,
		ExposeResources: cfg.ExposeResources,
		ExposeSkills:    cfg.ExposeSkills,
		ClientFeatures:  append([]string(nil), cfg.ClientFeatures...),
		// Spec 112: allowlist of forwarded client header names (no values).
		ForwardHeaders: append([]string(nil), cfg.ForwardHeaders...),
		DependsOn:      append([]string(nil), cfg.DependsOn...),
		// Spec 093: surface the per-server concurrency overrides (tri-state) so a
		// caller that PATCHed a limit can read it back.
		MaxConcurrentRequests: cfg.MaxConcurrentRequests,
		QueueSize:             cfg.QueueSize,
		QueueTimeout:          cfg.QueueTimeout,
	}

	// Convert OAuth config if present
	if cfg.OAuth != nil {
		server.OAuth = &OAuthConfig{
			ClientID:    cfg.OAuth.ClientID,
			Scopes:      cfg.OAuth.Scopes,
			ExtraParams: nil, // TODO: Add to config.OAuthConfig
		}
		if cfg.OAuth.RefreshReplayEnabled != nil {
			enabled := *cfg.OAuth.RefreshReplayEnabled
			server.OAuth.RefreshReplayEnabled = &enabled
		}
		if cfg.OAuth.SkipIssuerValidation != nil {
			skip := *cfg.OAuth.SkipIssuerValidation
			server.OAuth.SkipIssuerValidation = &skip
		}
	}

	// Convert isolation config. The per-server overrides that actually live on
	// config.IsolationConfig are Enabled/Mode/Image/NetworkMode/ExtraArgs/
	// WorkingDir; MemoryLimit/CPULimit/Timeout are still only available at the
	// global DockerIsolationConfig level, so they stay empty here until that
	// refactor lands.
	//
	// `Enabled` on the wire is the EFFECTIVE state, so it needs the global
	// config to resolve; the raw tri-state override travels alongside it.
	server.Isolation, server.IsolationEffective = BuildIsolationView(globalIsolation, cfg)

	return server
}

// BuildIsolationView projects a server's isolation configuration onto the wire
// types: the override block (raw tri-state preserved) and the resolved
// effective state.
//
// Both are emitted for every stdio server, even one with no `isolation` block
// at all — a client that reads `isolation?.enabled` must get a real answer for
// an inheriting server rather than the absence that used to read as "off"
// (GH #1142). Servers with no local command carry neither.
func BuildIsolationView(globalIsolation *config.DockerIsolationConfig, cfg *config.ServerConfig) (*IsolationConfig, *IsolationEffective) {
	return BuildRunningIsolationView(globalIsolation, cfg, false)
}

// BuildRunningIsolationView is BuildIsolationView for a caller that knows
// whether the server's process runs in MXC now.
func BuildRunningIsolationView(globalIsolation *config.DockerIsolationConfig, cfg *config.ServerConfig, runsInMXC bool) (*IsolationConfig, *IsolationEffective) {
	if cfg == nil {
		return nil, nil
	}
	// A server with no local command has no child process to isolate, so the
	// block is meaningless — unless it carries a stale override the operator
	// should still be able to see and clear.
	if cfg.Command == "" && cfg.Isolation == nil {
		return nil, nil
	}

	resolved := config.ResolveRunningIsolation(globalIsolation, cfg, runsInMXC)

	iso := &IsolationConfig{Enabled: resolved.Isolated}
	if src := cfg.Isolation; src != nil {
		if src.Enabled != nil {
			// Copy the value: the wire type must not alias the config pointer.
			iso.EnabledOverride = config.BoolPtr(*src.Enabled)
		}
		if src.Mode != nil {
			iso.ModeOverride = string(*src.Mode)
		}
		iso.Image = src.Image
		iso.NetworkMode = src.NetworkMode
		if len(src.ExtraArgs) > 0 {
			iso.ExtraArgs = append([]string(nil), src.ExtraArgs...)
		}
		iso.WorkingDir = src.WorkingDir
	}

	eff := &IsolationEffective{
		Mode:       string(resolved.Mode),
		Isolated:   resolved.Isolated,
		GlobalMode: string(resolved.GlobalMode),
		Inherited:  resolved.Inherited,
		Source:     resolved.Source,
	}
	return iso, eff
}

// ConvertToolMetadata converts a config.ToolMetadata to a contracts.Tool
func ConvertToolMetadata(meta *config.ToolMetadata) *Tool {
	tool := &Tool{
		Name:        meta.Name,
		ServerName:  meta.ServerName,
		Description: meta.Description,
		Schema:      make(map[string]interface{}),
		Usage:       0, // TODO: Get from storage stats
	}

	// Parse schema from JSON string if present
	if meta.ParamsJSON != "" {
		// TODO: Parse meta.ParamsJSON into tool.Schema
		// For now, just create an empty schema
		tool.Schema = make(map[string]interface{})
	}

	return tool
}

// ConvertSearchResult converts a config.SearchResult to a contracts.SearchResult
func ConvertSearchResult(result *config.SearchResult) *SearchResult {
	return &SearchResult{
		Tool:    *ConvertToolMetadata(result.Tool),
		Score:   result.Score,
		Snippet: "", // TODO: Add Snippet field to config.SearchResult
		Matches: 0,  // TODO: Add Matches field to config.SearchResult
	}
}

// ConvertLogEntry converts a string log line to a contracts.LogEntry
// This is a simplified conversion - in a real implementation you'd parse structured logs
func ConvertLogEntry(line, serverName string) *LogEntry {
	// Use a fixed timestamp for testing consistency
	timestamp := time.Date(2025, 9, 19, 12, 0, 0, 0, time.UTC)

	return &LogEntry{
		Timestamp: timestamp,
		Level:     "INFO", // TODO: Parse actual log level
		Message:   line,
		Server:    serverName,
		Fields:    make(map[string]interface{}),
	}
}

// ConvertUpstreamStatsToServerStats converts upstream stats map to typed ServerStats
func ConvertUpstreamStatsToServerStats(stats map[string]interface{}) ServerStats {
	serverStats := ServerStats{}

	// Extract server statistics from the upstream stats map
	if servers, ok := stats["servers"].(map[string]interface{}); ok {
		totalServers := len(servers)
		connectedServers := 0
		quarantinedServers := 0
		totalTools := 0

		for _, serverStat := range servers {
			if stat, ok := serverStat.(map[string]interface{}); ok {
				if connected, ok := stat["connected"].(bool); ok && connected {
					connectedServers++
				}
				if quarantined, ok := stat["quarantined"].(bool); ok && quarantined {
					quarantinedServers++
				}
				if toolCount, ok := stat["tool_count"].(int); ok {
					totalTools += toolCount
				}
			}
		}

		serverStats.TotalServers = totalServers
		serverStats.ConnectedServers = connectedServers
		serverStats.QuarantinedServers = quarantinedServers
		serverStats.TotalTools = totalTools
	}

	// Extract Docker container count if available
	if dockerCount, ok := stats["docker_containers"].(int); ok {
		serverStats.DockerContainers = dockerCount
	}

	return serverStats
}

// genericInt coerces a value from a generic map into an int. Generic server
// maps reach this converter both straight from Go structs (int) and from JSON
// round-trips (float64), so both encodings must be accepted. The bool result
// distinguishes "key absent or not numeric" from a legitimate 0 — which matters
// for the tri-state concurrency overrides, where 0 means "disabled" and absent
// means "inherit" (spec 093 FR-020).
func genericInt(v interface{}) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

// genericInt64 is genericInt for int64 values (generations exceed no int
// range in practice, but they are int64 end to end).
func genericInt64(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

// ConvertGenericServersToTyped converts []map[string]interface{} to []Server
func ConvertGenericServersToTyped(genericServers []map[string]interface{}) []Server {
	servers := make([]Server, 0, len(genericServers))

	for _, generic := range genericServers {
		server := Server{}

		// Extract basic fields
		if id, ok := generic["id"].(string); ok {
			server.ID = id
		}
		if name, ok := generic["name"].(string); ok {
			server.Name = name
		}
		if url, ok := generic["url"].(string); ok {
			server.URL = url
		}
		if protocol, ok := generic["protocol"].(string); ok {
			server.Protocol = protocol
		}
		if command, ok := generic["command"].(string); ok {
			server.Command = command
		}
		if enabled, ok := generic["enabled"].(bool); ok {
			server.Enabled = enabled
		}
		if quarantined, ok := generic["quarantined"].(bool); ok {
			server.Quarantined = quarantined
		}
		// Spec 116 FR-017: committed generation and incarnation.
		if v, ok := genericInt64(generic["generation"]); ok {
			server.Generation = v
		}
		if v, ok := genericInt64(generic["incarnation"]); ok {
			server.Incarnation = v
		}
		if v, ok := genericInt64(generic["listing_revision"]); ok {
			server.ListingRevision = v
		}
		// MCP-2940: tri-state *bool — only set the pointer when the key is
		// present so an unset flag stays nil (the Web UI distinguishes unset
		// from an explicit false).
		if autoApprove, ok := generic["auto_approve_tool_changes"].(bool); ok {
			v := autoApprove
			server.AutoApproveToolChanges = &v
		}
		// F9: prompt-aggregation override is tri-state — only set the pointer when
		// the key is present so an unset override stays nil.
		if exposePrompts, ok := generic["expose_prompts"].(bool); ok {
			v := exposePrompts
			server.ExposePrompts = &v
		}
		if exposeResources, ok := generic["expose_resources"].(bool); ok {
			v := exposeResources
			server.ExposeResources = &v
		}
		if exposeSkills, ok := generic["expose_skills"].(bool); ok {
			v := exposeSkills
			server.ExposeSkills = &v
		}
		server.ClientFeatures = stringListFromAny(generic["client_features"])
		// Spec 112: forward_headers is a list of header names. The generic map
		// carries []string from the runtime projection or []interface{} after a
		// JSON round-trip.
		server.ForwardHeaders = stringListFromAny(generic["forward_headers"])
		server.DependsOn = stringListFromAny(generic["depends_on"])
		if mode, ok := generic["tool_argument_error_mode"].(string); ok {
			server.ToolArgumentErrorMode = mode
		}
		// Spec 086: per-server trust tier round-trips as a plain string.
		if trustMode, ok := generic["trust_mode"].(string); ok {
			server.TrustMode = trustMode
		}
		// MCP-3322: init_timeout serializes as a duration string (e.g. "120s").
		// Parse it back into a *config.Duration so the GET payload round-trips.
		if initTimeout, ok := generic["init_timeout"].(string); ok && initTimeout != "" {
			if d, err := time.ParseDuration(initTimeout); err == nil {
				v := config.Duration(d)
				server.InitTimeout = &v
			}
		}
		// Spec 093: per-server concurrency overrides are tri-state, so only set
		// the pointer when the key is actually present. Generic maps come from
		// JSON, where every number decodes as float64.
		if v, ok := genericInt(generic["max_concurrent_requests"]); ok {
			server.MaxConcurrentRequests = &v
		}
		if v, ok := genericInt(generic["queue_size"]); ok {
			server.QueueSize = &v
		}
		if queueTimeout, ok := generic["queue_timeout"].(string); ok && queueTimeout != "" {
			if d, err := time.ParseDuration(queueTimeout); err == nil {
				v := config.Duration(d)
				server.QueueTimeout = &v
			}
		}
		if connected, ok := generic["connected"].(bool); ok {
			server.Connected = connected
		}
		if connecting, ok := generic["connecting"].(bool); ok {
			server.Connecting = connecting
		}
		if status, ok := generic["status"].(string); ok {
			server.Status = status
		}
		if lastError, ok := generic["last_error"].(string); ok {
			server.LastError = lastError
		}
		if toolCount, ok := generic["tool_count"].(int); ok {
			server.ToolCount = toolCount
		}
		if reconnectCount, ok := generic["reconnect_count"].(int); ok {
			server.ReconnectCount = reconnectCount
		}
		if authenticated, ok := generic["authenticated"].(bool); ok {
			server.Authenticated = authenticated
		}
		if oauthStatus, ok := generic["oauth_status"].(string); ok {
			server.OAuthStatus = oauthStatus
		}
		if tokenExpiresAt, ok := generic["token_expires_at"].(time.Time); ok {
			server.TokenExpiresAt = &tokenExpiresAt
		}
		if shouldRetry, ok := generic["should_retry"].(bool); ok {
			server.ShouldRetry = shouldRetry
		}
		switch rc := generic["retry_count"].(type) {
		case int:
			server.RetryCount = rc
		case float64:
			server.RetryCount = int(rc)
		}
		if retryStopped, ok := generic["retry_stopped"].(bool); ok {
			server.RetryStopped = retryStopped
		}
		if code, ok := generic["retry_stopped_code"].(string); ok {
			server.RetryStoppedCode = code
		}
		if reason, ok := generic["retry_stopped_reason"].(string); ok {
			server.RetryStoppedReason = reason
		}
		switch v := generic["last_retry_time"].(type) {
		case time.Time:
			server.LastRetryTime = &v
		case *time.Time:
			if v != nil && !v.IsZero() {
				server.LastRetryTime = v
			}
		}

		// Extract args slice
		if args, ok := generic["args"].([]interface{}); ok {
			server.Args = make([]string, len(args))
			for i, arg := range args {
				if argStr, ok := arg.(string); ok {
					server.Args[i] = argStr
				}
			}
		}

		// Extract env map
		if env, ok := generic["env"].(map[string]interface{}); ok {
			server.Env = make(map[string]string)
			for k, v := range env {
				if vStr, ok := v.(string); ok {
					server.Env[k] = vStr
				}
			}
		}

		// Extract headers map
		if headers, ok := generic["headers"].(map[string]interface{}); ok {
			server.Headers = make(map[string]string)
			for k, v := range headers {
				if vStr, ok := v.(string); ok {
					server.Headers[k] = vStr
				}
			}
		}

		// Extract OAuth config
		if oauth, ok := generic["oauth"].(map[string]interface{}); ok {
			server.OAuth = &OAuthConfig{}
			ApplyOAuthRuntimeState(server.OAuth, oauth)
			if clientID, ok := oauth["client_id"].(string); ok {
				server.OAuth.ClientID = clientID
			}
			if v, ok := oauth["client_secret"].(string); ok {
				server.OAuth.ClientSecret = v
			}
			if v, ok := oauth["redirect_uri"].(string); ok {
				server.OAuth.RedirectURI = v
			}
			if v, ok := oauth["callback_base_url"].(string); ok {
				server.OAuth.CallbackBaseURL = v
			}
			if v, ok := oauth["autodiscovery"].(bool); ok {
				server.OAuth.Autodiscovery = v
			}
			if scopes, ok := oauth["scopes"].([]interface{}); ok {
				server.OAuth.Scopes = make([]string, len(scopes))
				for i, scope := range scopes {
					if scopeStr, ok := scope.(string); ok {
						server.OAuth.Scopes[i] = scopeStr
					}
				}
			}
			if extraParams, ok := oauth["extra_params"].(map[string]interface{}); ok {
				server.OAuth.ExtraParams = make(map[string]string)
				for k, v := range extraParams {
					if vStr, ok := v.(string); ok {
						server.OAuth.ExtraParams[k] = vStr
					}
				}
			}
			if redirectPort, ok := oauth["redirect_port"].(int); ok {
				server.OAuth.RedirectPort = redirectPort
			}
			if enabled, ok := oauth["refresh_replay_enabled"].(bool); ok {
				server.OAuth.RefreshReplayEnabled = &enabled
			}
			if skip, ok := oauth["skip_issuer_validation"].(bool); ok {
				server.OAuth.SkipIssuerValidation = &skip
			}
			if pkceEnabled, ok := oauth["pkce_enabled"].(bool); ok {
				server.OAuth.PKCEEnabled = pkceEnabled
			}
			if v, ok := oauth["authorization_endpoint"].(string); ok {
				server.OAuth.AuthorizationEndpoint = v
			}
			if v, ok := oauth["token_endpoint"].(string); ok {
				server.OAuth.TokenEndpoint = v
			}
			if v, ok := oauth["registration_endpoint"].(string); ok {
				server.OAuth.RegistrationEndpoint = v
			}
			if v, ok := oauth["auth_server_metadata_url"].(string); ok {
				server.OAuth.AuthServerMetadataURL = v
			}
			if tokenExpiresAt, ok := oauth["token_expires_at"].(string); ok && tokenExpiresAt != "" {
				if parsedTime, err := time.Parse(time.RFC3339, tokenExpiresAt); err == nil {
					server.OAuth.TokenExpiresAt = &parsedTime
				}
			}
			if tokenValid, ok := oauth["token_valid"].(bool); ok {
				server.OAuth.TokenValid = tokenValid
			}
		}

		// Extract timestamps
		if created, ok := generic["created"].(time.Time); ok {
			server.Created = created
		}
		if updated, ok := generic["updated"].(time.Time); ok {
			server.Updated = updated
		}
		if connectedAt, ok := generic["connected_at"].(time.Time); ok {
			server.ConnectedAt = &connectedAt
		}
		if lastReconnectAt, ok := generic["last_reconnect_at"].(time.Time); ok {
			server.LastReconnectAt = &lastReconnectAt
		}

		// Spec 044 — carry structured diagnostic + stable error code through
		// the legacy fallback path. The management service does the same for
		// the happy path; this ensures the REST envelope never drops them.
		if errCode, ok := generic["error_code"].(string); ok && errCode != "" {
			server.ErrorCode = errCode
		}
		if diagRaw, ok := generic["diagnostic"].(map[string]interface{}); ok && diagRaw != nil {
			d := &Diagnostic{}
			// JSON round-trip handles both named-string types (diagnostics.Code,
			// diagnostics.Severity) and plain strings (after a JSON decode).
			if raw, err := json.Marshal(diagRaw); err == nil {
				_ = json.Unmarshal(raw, d)
			}
			server.Diagnostic = d
		}

		// MCP-901 — registry provenance, carried through the legacy fallback
		// projection in parity with the management.ListServers happy path.
		if regID, ok := generic["source_registry_id"].(string); ok && regID != "" {
			server.SourceRegistryID = regID
		}
		if prov, ok := generic["source_registry_provenance"].(string); ok && prov != "" {
			server.SourceRegistryProvenance = prov
		}

		// Unified health object (incl. Spec 109 status/usable/actions). The
		// runtime emits a *HealthStatus; a JSON-decoded map is also accepted.
		server.Health = healthFromGeneric(generic["health"])

		servers = append(servers, server)
	}

	return servers
}

// ConvertGenericToolsToTyped converts []map[string]interface{} to []Tool
func ConvertGenericToolsToTyped(genericTools []map[string]interface{}) []Tool {
	tools := make([]Tool, 0, len(genericTools))

	for _, generic := range genericTools {
		tool := Tool{
			Schema: make(map[string]interface{}),
		}

		// Extract basic fields
		if name, ok := generic["name"].(string); ok {
			tool.Name = name
		}
		if serverName, ok := generic["server_name"].(string); ok {
			tool.ServerName = serverName
		}
		if description, ok := generic["description"].(string); ok {
			tool.Description = description
		}
		if usage, ok := generic["usage"].(int); ok {
			tool.Usage = usage
		}

		// Extract schema. Every generic-map producer (runtime.GetServerTools,
		// server.GetServerTools, mcp.go) emits the upstream input schema under the
		// "inputSchema" key, so that is the authoritative source; "schema" is kept
		// as a legacy fallback. Reading only "schema" silently dropped every schema
		// from the /api/v1/tools response (MCP-3132/MCP-3167).
		if schema, ok := generic["inputSchema"].(map[string]interface{}); ok {
			tool.Schema = schema
		} else if schema, ok := generic["schema"].(map[string]interface{}); ok {
			tool.Schema = schema
		}

		// Extract timestamps
		if lastUsed, ok := generic["last_used"].(time.Time); ok {
			tool.LastUsed = &lastUsed
		}

		// Extract annotations — may be a struct pointer or a map depending on source
		// Spec 137 FR-020: the generic converter is title-blind. A title in a
		// generic map comes from a cache (StateView, the index), which is
		// never a title authority; the request-aware HTTP layer sets the
		// emitted titles from the approval record.
		if annotations, ok := generic["annotations"].(map[string]interface{}); ok {
			tool.Annotations = convertMapToToolAnnotation(annotations)
			if tool.Annotations != nil {
				tool.Annotations.Title = ""
			}
		} else if annotationsPtr, ok := generic["annotations"].(*config.ToolAnnotations); ok && annotationsPtr != nil {
			tool.Annotations = &ToolAnnotation{
				ReadOnlyHint:    annotationsPtr.ReadOnlyHint,
				DestructiveHint: annotationsPtr.DestructiveHint,
				IdempotentHint:  annotationsPtr.IdempotentHint,
				OpenWorldHint:   annotationsPtr.OpenWorldHint,
			}
		}
		// Spec 109 FR-028/X11: computed here, once, for every producer of a
		// Tool — never left for the Web/macOS/CLI surface to derive locally.
		tool.Tier = AnnotationTier(toolAnnotationToConfig(tool.Annotations))

		tools = append(tools, tool)
	}

	return tools
}

// ApplyToolListingFields copies the captured listing extras (Spec 137 FR-020)
// onto tool. Every caller gets the icons, defer_loading and task_support;
// _meta and the drop diagnostics only when admin is set, which the caller may
// do only for a request positively authenticated as an administrator.
// ConvertGenericToolsToTyped never copies these fields. nil extras leave tool
// untouched. Slices are copied, never shared with the stored extras.
func ApplyToolListingFields(tool *Tool, e *config.ToolListingExtras, admin bool) {
	if tool == nil || e == nil {
		return
	}
	if len(e.Icons) > 0 {
		tool.Icons = make([]ToolIcon, len(e.Icons))
		for i, ic := range e.Icons {
			tool.Icons[i] = ToolIcon{Src: ic.Src, MIMEType: ic.MIMEType, Sizes: append([]string(nil), ic.Sizes...), Theme: ic.Theme}
		}
	}
	tool.DeferLoading = e.DeferLoading
	tool.TaskSupport = e.TaskSupport
	if !admin {
		return
	}
	if e.IconsDropped != nil {
		d := &ToolIconsDropped{Count: e.IconsDropped.Count}
		for _, it := range e.IconsDropped.Items {
			d.Items = append(d.Items, ToolIconDrop{Index: it.Index, Reason: it.Reason})
		}
		tool.IconsDropped = d
	}
	if len(e.Meta) > 0 {
		tool.Meta = append([]byte(nil), e.Meta...)
	}
	tool.MetaDropped = e.MetaDropped
	// Titles and their diagnostics come from the approval record
	// (ApplyToolTitleFields), never from the cached extras (Spec 137 FR-008).
}

// ToolTitleFields are a tool's title fields as the approval record holds them
// (Spec 137): the emitted values (already through the runtime's servable
// gate) and, for administrators, the approved and pending values and the
// invalid-title diagnostics.
type ToolTitleFields struct {
	Title, AnnotationsTitle                 string
	ApprovedTitle, ApprovedAnnotationsTitle string
	PendingTitle, PendingAnnotationsTitle   string
	TitleInvalid, AnnotationsTitleInvalid   *ToolTitleInvalid
}

// ApplyToolTitleFields sets tool's titles. Every caller gets the emitted
// titles and the title_pending flag; admin (a positively authenticated
// administrator, never defaulted to true) also gets the approved and pending
// values and the diagnostics (FR-013a, FR-020).
func ApplyToolTitleFields(tool *Tool, f ToolTitleFields, admin bool) {
	if tool == nil {
		return
	}
	if tool.Annotations != nil {
		tool.Annotations.Title = f.AnnotationsTitle
	} else if f.AnnotationsTitle != "" {
		tool.Annotations = &ToolAnnotation{Title: f.AnnotationsTitle}
	}
	tool.TitlePending = f.PendingTitle != "" || f.PendingAnnotationsTitle != ""
	tool.Title = f.Title
	if !admin {
		return
	}
	tool.ApprovedTitle, tool.ApprovedAnnotationsTitle = f.ApprovedTitle, f.ApprovedAnnotationsTitle
	tool.PendingTitle, tool.PendingAnnotationsTitle = f.PendingTitle, f.PendingAnnotationsTitle
	tool.TitleInvalid, tool.AnnotationsTitleInvalid = f.TitleInvalid, f.AnnotationsTitleInvalid
}

// ConvertGenericSearchResultsToTyped converts []map[string]interface{} to []SearchResult
func ConvertGenericSearchResultsToTyped(genericResults []map[string]interface{}) []SearchResult {
	results := make([]SearchResult, 0, len(genericResults))

	for _, generic := range genericResults {
		result := SearchResult{}

		// Extract basic fields
		if score, ok := generic["score"].(float64); ok {
			result.Score = score
		}
		if snippet, ok := generic["snippet"].(string); ok {
			result.Snippet = snippet
		}
		if matches, ok := generic["matches"].(int); ok {
			result.Matches = matches
		}

		// Extract embedded tool
		if toolData, ok := generic["tool"].(map[string]interface{}); ok {
			tools := ConvertGenericToolsToTyped([]map[string]interface{}{toolData})
			if len(tools) > 0 {
				result.Tool = tools[0]
			}
		}

		results = append(results, result)
	}

	return results
}

// Helper function to create typed API responses
func NewSuccessResponse(data interface{}) APIResponse {
	return APIResponse{
		Success: true,
		Data:    data,
	}
}

// NewErrorResponse creates an error response without request ID (for backward compatibility)
func NewErrorResponse(errorMsg string) APIResponse {
	return APIResponse{
		Success: false,
		Error:   errorMsg,
	}
}

// NewErrorResponseWithRequestID creates an error response with request ID for log correlation
func NewErrorResponseWithRequestID(errorMsg, requestID string) APIResponse {
	return APIResponse{
		Success:   false,
		Error:     errorMsg,
		RequestID: requestID,
	}
}

// Type assertion helper with better error messages
func AssertType[T any](data interface{}, fieldName string) (T, error) {
	var zero T
	if typed, ok := data.(T); ok {
		return typed, nil
	}
	return zero, fmt.Errorf("field %s has unexpected type %T", fieldName, data)
}

// ConvertStorageToolCallToContract converts storage.ToolCallRecord to contracts.ToolCallRecord
func ConvertStorageToolCallToContract(storageRecord interface{}) *ToolCallRecord {
	// Handle conversion from storage package types
	// Since storage.ToolCallRecord and contracts.ToolCallRecord have the same structure,
	// we can use a map as an intermediary

	recordMap, ok := storageRecord.(map[string]interface{})
	if !ok {
		// If it's already a proper struct, try direct field mapping
		return nil
	}

	record := &ToolCallRecord{}

	if id, ok := recordMap["id"].(string); ok {
		record.ID = id
	}
	if serverID, ok := recordMap["server_id"].(string); ok {
		record.ServerID = serverID
	}
	if serverName, ok := recordMap["server_name"].(string); ok {
		record.ServerName = serverName
	}
	if toolName, ok := recordMap["tool_name"].(string); ok {
		record.ToolName = toolName
	}
	if arguments, ok := recordMap["arguments"].(map[string]interface{}); ok {
		record.Arguments = arguments
	}
	if response := recordMap["response"]; response != nil {
		record.Response = response
	}
	if errorMsg, ok := recordMap["error"].(string); ok {
		record.Error = errorMsg
	}
	if duration, ok := recordMap["duration"].(int64); ok {
		record.Duration = duration
	}
	if timestamp, ok := recordMap["timestamp"].(time.Time); ok {
		record.Timestamp = timestamp
	}
	if configPath, ok := recordMap["config_path"].(string); ok {
		record.ConfigPath = configPath
	}
	if requestID, ok := recordMap["request_id"].(string); ok {
		record.RequestID = requestID
	}

	return record
}

// Config validation converters

// ConvertValidationErrors converts config.ValidationError slice to contracts.ValidationError slice
func ConvertValidationErrors(configErrors []config.ValidationError) []ValidationError {
	contractErrors := make([]ValidationError, len(configErrors))
	for i, err := range configErrors {
		contractErrors[i] = ValidationError{
			Field:   err.Field,
			Message: err.Message,
		}
	}
	return contractErrors
}

// ConvertConfigToContract converts config.Config to a map for API response
func ConvertConfigToContract(cfg *config.Config) interface{} {
	if cfg == nil {
		return nil
	}

	// Materialize the resolved telemetry.enabled value before marshaling.
	// Telemetry is opt-out (default enabled), but DefaultConfig leaves the
	// Telemetry field nil and Enabled is a pointer with `omitempty`, so a fresh
	// install would omit the `telemetry` key entirely. Both the web UI and macOS
	// clients coerce the missing bool to false, displaying telemetry as DISABLED
	// even though Config.IsTelemetryEnabled() reports true (MCP-2477). Mirror that
	// resolution into the serialized response without mutating the shared config.
	if cfg.Telemetry == nil || cfg.Telemetry.Enabled == nil {
		cfgCopy := *cfg
		var tel config.TelemetryConfig
		if cfg.Telemetry != nil {
			tel = *cfg.Telemetry
		}
		enabled := cfg.IsTelemetryEnabled()
		tel.Enabled = &enabled
		cfgCopy.Telemetry = &tel
		return &cfgCopy
	}

	// Return the config as-is for JSON marshaling
	// The JSON tags on config.Config will handle serialization
	return cfg
}

// convertMapToToolAnnotation converts a map to ToolAnnotation
func convertMapToToolAnnotation(m map[string]interface{}) *ToolAnnotation {
	if m == nil {
		return nil
	}

	annotation := &ToolAnnotation{}

	if title, ok := m["title"].(string); ok {
		annotation.Title = title
	}
	if readOnly, ok := m["readOnlyHint"].(bool); ok {
		annotation.ReadOnlyHint = &readOnly
	}
	if destructive, ok := m["destructiveHint"].(bool); ok {
		annotation.DestructiveHint = &destructive
	}
	if idempotent, ok := m["idempotentHint"].(bool); ok {
		annotation.IdempotentHint = &idempotent
	}
	if openWorld, ok := m["openWorldHint"].(bool); ok {
		annotation.OpenWorldHint = &openWorld
	}

	return annotation
}

// toolAnnotationToConfig adapts the wire-shaped ToolAnnotation to
// config.ToolAnnotations — the type AnnotationTier takes — so the tier
// computation stays the single pure function in tier.go rather than being
// duplicated against this package's own annotation type.
func toolAnnotationToConfig(a *ToolAnnotation) *config.ToolAnnotations {
	if a == nil {
		return nil
	}
	return &config.ToolAnnotations{
		Title:           a.Title,
		ReadOnlyHint:    a.ReadOnlyHint,
		DestructiveHint: a.DestructiveHint,
		IdempotentHint:  a.IdempotentHint,
		OpenWorldHint:   a.OpenWorldHint,
	}
}

// stringListFromAny converts a []string or []interface{} of strings (the two
// shapes a generic server map takes, depending on whether it crossed a JSON
// round-trip) into a []string. Anything else, or an empty list, yields nil.
func stringListFromAny(v interface{}) []string {
	var out []string
	switch t := v.(type) {
	case []string:
		out = append(out, t...)
	case []interface{}:
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// healthFromGeneric projects the "health" entry of a generic server map onto a
// *HealthStatus. It accepts the runtime's *HealthStatus / HealthStatus and a
// JSON-decoded map[string]interface{}; anything else (including absent or nil)
// yields nil. The result never aliases the input and Actions is never nil.
func healthFromGeneric(raw interface{}) *HealthStatus {
	var h HealthStatus
	switch v := raw.(type) {
	case *HealthStatus:
		if v == nil {
			return nil
		}
		h = *v
	case HealthStatus:
		h = v
	case map[string]interface{}:
		if v == nil {
			return nil
		}
		// JSON round-trip: the field set and tags are owned by HealthStatus.
		b, err := json.Marshal(v)
		if err != nil || json.Unmarshal(b, &h) != nil {
			return nil
		}
	default:
		return nil
	}
	h.Actions = append([]string{}, h.Actions...)
	return &h
}

// ApplyOAuthRuntimeState copies the read-only OAuth state the runtime reports
// in its server map ("discovery", "registered_client_id",
// "registered_redirect_uri", "has_refresh_token") onto o.
func ApplyOAuthRuntimeState(o *OAuthConfig, raw map[string]interface{}) {
	if d, ok := raw["discovery"].(map[string]interface{}); ok {
		str := func(k string) string { v, _ := d[k].(string); return v }
		o.Discovery = &OAuthDiscovery{
			MetadataURL:           str("metadata_url"),
			Issuer:                str("issuer"),
			AuthorizationEndpoint: str("authorization_endpoint"),
			TokenEndpoint:         str("token_endpoint"),
			RegistrationEndpoint:  str("registration_endpoint"),
		}
	}
	o.RegisteredClientID, _ = raw["registered_client_id"].(string)
	o.RegisteredRedirectURI, _ = raw["registered_redirect_uri"].(string)
	o.HasRefreshToken, _ = raw["has_refresh_token"].(bool)
}
