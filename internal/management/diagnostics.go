package management

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/redirectionguard"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
)

// extractHealthFromMap extracts health status from a server map.
// The health can be stored as either *contracts.HealthStatus (from GetAllServers)
// or as map[string]interface{} (from JSON deserialization).
func extractHealthFromMap(srvRaw map[string]interface{}) (action, detail string) {
	healthRaw, ok := srvRaw["health"]
	if !ok || healthRaw == nil {
		return "", ""
	}

	// Try direct struct pointer first (from GetAllServers)
	if hs, ok := healthRaw.(*contracts.HealthStatus); ok && hs != nil {
		return hs.Action, hs.Detail
	}

	// Try map[string]interface{} (from JSON deserialization)
	if healthMap, ok := healthRaw.(map[string]interface{}); ok && healthMap != nil {
		action = getStringFromMap(healthMap, "action")
		detail = getStringFromMap(healthMap, "detail")
		return action, detail
	}

	return "", ""
}

// healthStatusFromMap returns health.status ("ready", "connecting", "error", …).
func healthStatusFromMap(srvRaw map[string]interface{}) string {
	switch h := srvRaw["health"].(type) {
	case *contracts.HealthStatus:
		if h != nil {
			return h.Status
		}
	case map[string]interface{}:
		return getStringFromMap(h, "status")
	}
	return ""
}

// oauthSignInState reports whether a server needs the user to sign in, and
// which OAuthRequirement.State that is ("unauthenticated" for a first-time
// login, "expired" for a session that expired or was revoked).
//
// health.action alone cannot answer this: health carries ONE action and
// quarantine outranks sign-in, so a quarantined OAuth server awaiting sign-in
// reports action "approve". The diagnostic code carries the sign-in half. Same
// rule as the Web UI's oauthSignInState (frontend/src/utils/health.ts) and the
// tray's ServerStatus.isOAuthLoginRequired. Other MCPX_OAUTH_* codes
// (discovery, callback) are configuration faults a sign-in does not fix.
//
// A disabled server is excluded: its diagnostic is left over from the last
// connect attempt and its next step is Enable (action "enable").
func oauthSignInState(srvRaw map[string]interface{}, healthAction string) (string, bool) {
	if enabled, ok := srvRaw["enabled"].(bool); ok && !enabled {
		return "", false
	}
	switch diagnostics.Code(extractDiagnosticCode(srvRaw)) {
	case diagnostics.OAuthReauthRequired, diagnostics.OAuthRefreshExpired, diagnostics.OAuthRefresh403:
		return "expired", true
	case diagnostics.OAuthLoginRequired:
		return "unauthenticated", true
	}
	if healthAction == health.ActionLogin {
		return "unauthenticated", true
	}
	return "", false
}

// extractDiagnosticCode returns the server's Spec 044 diagnostic code. The
// runtime stores it twice: inside the "diagnostic" map (as the named
// diagnostics.Code type, or a plain string after a JSON round-trip) and as
// the flat "error_code" string.
func extractDiagnosticCode(srvRaw map[string]interface{}) string {
	if diagRaw, ok := srvRaw["diagnostic"].(map[string]interface{}); ok && diagRaw != nil {
		if code := stringifyDiagnosticField(diagRaw["code"]); code != "" {
			return code
		}
	}
	return getStringFromMap(srvRaw, "error_code")
}

// Doctor aggregates health diagnostics from all system components.
// This implements FR-009 through FR-013: comprehensive health diagnostics.
// Refactored to aggregate from Health.Action (single source of truth).
func (s *service) Doctor(ctx context.Context) (*contracts.Diagnostics, error) {
	// Get all servers from runtime
	serversRaw, err := s.runtime.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to get servers for diagnostics", "error", err)
		return nil, fmt.Errorf("failed to get servers: %w", err)
	}

	diag := &contracts.Diagnostics{
		Timestamp:       time.Now(),
		UpstreamErrors:  []contracts.UpstreamError{},
		OAuthRequired:   []contracts.OAuthRequirement{},
		OAuthIssues:     []contracts.OAuthIssue{},
		MissingSecrets:  []contracts.MissingSecretInfo{},
		RuntimeWarnings: []string{},
	}

	// Aggregate by secret name for cross-cutting view
	secretsMap := make(map[string][]string) // secret name -> list of servers using it

	// Issue #872: connect errors echoed into Health.Detail / last_error can
	// carry the full upstream URL, including query-string credentials.
	//
	// Issue #1167: the gate is the SHARED predicate, not the flag alone.
	// Doctor has exactly two callers in the tree - httpapi.handleGetDiagnostics
	// (GET /api/v1/diagnostics, GET /api/v1/doctor) and mcp.handleDoctor -
	// and BOTH pass a request context carrying an AuthContext, which this
	// function already received as its first parameter and simply ignored in
	// favour of the service's stored config. Neither door carries an admin
	// gate of its own, so this was also the one site where the MCP surface
	// leaked too. Evaluated once, here, so no branch below can re-derive it.
	reveal := auth.RevealSecretsAllowed(ctx, s.config != nil && s.config.RevealSecretHeaders)
	redactErr := func(msg string) string {
		if reveal {
			return msg
		}
		// Round 8 finding 2: the ONE shared free-text rule - the same one
		// oauth.RedactServerSecretFields applies to health.detail and last_error
		// on the REST/SSE door these strings are copied from.
		return oauth.ScrubUpstreamText(msg)
	}

	// Aggregate diagnostics from Health.Action (single source of truth)
	for _, srvRaw := range serversRaw {
		serverName := getStringFromMap(srvRaw, "name")
		lastError := getStringFromMap(srvRaw, "last_error")

		// #1166: a server the caller may not enumerate contributes nothing to
		// the diagnosis it is handed. Same predicate the REST list uses.
		if !auth.CanEnumerateServer(ctx, serverName) {
			continue
		}

		// Extract health status from server using helper that handles both
		// struct pointer (from GetAllServers) and map (from JSON)
		healthAction, healthDetail := extractHealthFromMap(srvRaw)
		rawHealthDetail := healthDetail

		// Scrub the two free-text strings ONCE, here, rather than at each use
		// site. Applying redactErr per branch is what let the ActionConfigure
		// case below emit this same healthDetail RAW into
		// contracts.OAuthIssue.Error while the ActionRestart case scrubbed it -
		// serialized verbatim by writeSuccess on /api/v1/doctor and by
		// mcp.handleDoctor, to any caller, with reveal_secret_headers OFF.
		// health.ExtractOAuthConfigError returns last_error VERBATIM for the
		// OAuth-config patterns, and last_error is the wrapped upstream connect
		// error - exactly the free-form text ScrubUpstreamText exists for.
		// Scrubbing at the top of the loop means a future health.Action case
		// cannot reintroduce a raw copy.
		healthDetail = redactErr(healthDetail)
		lastError = redactErr(lastError)

		// Sign-in is read beside health.action, not from it: a quarantined
		// server awaiting sign-in says "approve", which matched no bucket below
		// and left the server out of the report entirely. Review stays a
		// parallel step in the message rather than being dropped. Computed
		// before the switch, and every branch below is gated on !needsSignIn:
		// the diagnostic code oauthSignInState reads is independent of
		// health.Action, so a server whose Action is restart/configure/
		// set_secret can still carry a sign-in code. Nothing enforces the two
		// staying mutually exclusive except convention across the health
		// calculator, the diagnostic classifier and this function - without
		// this gate such a server would land in OAuthRequired AND its
		// Action-bucket, double-counting one problem in TotalIssues.
		signInState, needsSignIn := oauthSignInState(srvRaw, healthAction)

		// Aggregate based on Health.Action
		switch {
		case healthAction == health.ActionRestart && !needsSignIn && healthStatusFromMap(srvRaw) == health.StatusConnecting:
			// GH #1929: a network outage the client is still retrying on its
			// own (health status "connecting", amber "Reconnecting: …") is not
			// a connection error to report — like the attention list, doctor
			// leaves it out. It becomes one again once retries give up. Only
			// this bucket is skipped; the rest of the loop still runs.

		case healthAction == health.ActionRestart && !needsSignIn:
			errorTime := time.Now()
			if errorTimeStr := getStringFromMap(srvRaw, "error_time"); errorTimeStr != "" {
				if parsed, err := time.Parse(time.RFC3339, errorTimeStr); err == nil {
					errorTime = parsed
				}
			}
			diag.UpstreamErrors = append(diag.UpstreamErrors, contracts.UpstreamError{
				ServerName:   serverName,
				ErrorMessage: healthDetail,
				Timestamp:    errorTime,
			})

		case healthAction == health.ActionConfigure && !needsSignIn &&
			diagnostics.Code(extractDiagnosticCode(srvRaw)) == diagnostics.OAuthTokenUndecryptable:
			// Spec 123: an undecryptable stored OAuth row has action
			// "configure" but is no OAuth provider parameter mismatch; the
			// OAuth token storage section and its runtime warning name it.

		case healthAction == health.ActionConfigure && !needsSignIn:
			// Extract parameter name from error
			// The parameter NAME is read off the pre-scrub string: it is an
			// OAuth parameter identifier ('resource', 'audience'), never a
			// credential, and scrubbing can move the quote positions this
			// scanner keys on. Only the free-text Error field below is
			// narrowed, which is the field that carries the URL.
			paramName := extractParameterName(rawHealthDetail)
			diag.OAuthIssues = append(diag.OAuthIssues, contracts.OAuthIssue{
				ServerName:    serverName,
				Issue:         "OAuth provider parameter mismatch",
				Error:         healthDetail,
				MissingParams: []string{paramName},
				Resolution: "MCPProxy auto-detects RFC 8707 resource parameter from Protected Resource Metadata (RFC 9728). " +
					"Check detected values: mcpproxy auth status --server=" + serverName + ". " +
					"To override, add extra_params.resource to OAuth config.",
				DocumentationURL: "https://www.rfc-editor.org/rfc/rfc8707.html",
			})

		case healthAction == health.ActionSetSecret && !needsSignIn:
			// Group by secret name for cross-cutting view
			secretName := healthDetail
			if secretName != "" {
				secretsMap[secretName] = append(secretsMap[secretName], serverName)
			}
		}

		if needsSignIn {
			message := fmt.Sprintf("Run: mcpproxy auth login --server=%s", serverName)
			quarantined, _ := srvRaw["quarantined"].(bool)
			if quarantined || healthAction == health.ActionApprove {
				message += " (also quarantined: review and approve it in the Web UI)"
			}
			diag.OAuthRequired = append(diag.OAuthRequired, contracts.OAuthRequirement{
				ServerName: serverName,
				State:      signInState,
				Message:    message,
			})
		}

		// Fallback: check for errors without health action for backward compatibility
		// Only add to UpstreamErrors if not already handled by health action
		if healthAction == "" && lastError != "" && !needsSignIn {
			errorTime := time.Now()
			if errorTimeStr := getStringFromMap(srvRaw, "error_time"); errorTimeStr != "" {
				if parsed, err := time.Parse(time.RFC3339, errorTimeStr); err == nil {
					errorTime = parsed
				}
			}
			diag.UpstreamErrors = append(diag.UpstreamErrors, contracts.UpstreamError{
				ServerName:   serverName,
				ErrorMessage: lastError,
				Timestamp:    errorTime,
			})
		}
	}

	// Convert secrets map to slice
	for secretName, servers := range secretsMap {
		diag.MissingSecrets = append(diag.MissingSecrets, contracts.MissingSecretInfo{
			SecretName: secretName,
			UsedBy:     servers,
		})
	}

	// Check for deprecated configuration fields
	if s.configPath != "" {
		deprecated := config.CheckDeprecatedFields(s.configPath)
		for _, df := range deprecated {
			diag.DeprecatedConfigs = append(diag.DeprecatedConfigs, contracts.DeprecatedConfigWarning{
				Field:       df.JSONKey,
				Message:     df.Message,
				Replacement: df.Replacement,
			})
		}
	}

	// Check Docker status if isolation is enabled
	if s.config.DockerIsolation != nil && s.config.DockerIsolation.Enabled {
		diag.DockerStatus = s.checkDockerDaemon()
	}

	// macOS App-Data (TCC) denial probe (Spec 075 US3): surface a persisted denial
	// to read MCP client configs as an actionable runtime warning. No-op off darwin.
	if warning, ok := appDataDenialWarning(); ok {
		diag.RuntimeWarnings = append(diag.RuntimeWarnings, warning)
	}

	// #1844: Windows RedirectionGuard inherited from the installer breaks uv
	// servers (os error 448). No-op off Windows.
	if warning, ok := redirectionguard.Check(); ok {
		diag.RuntimeWarnings = append(diag.RuntimeWarnings, warning)
	}

	// #2031: upstream ${file:} references that secret_file_dirs refuses. The
	// startup WARN is gone from the log by now; this keeps the finding in
	// doctor and GET /api/v1/diagnostics. Server names only (never paths), and
	// a scoped caller sees only the servers it may enumerate.
	if warning, ok := s.fileRefsOutsideAllowListWarning(ctx); ok {
		diag.RuntimeWarnings = append(diag.RuntimeWarnings, warning)
	}

	// Spec 123 FR-030: the OAuth token storage section, and one runtime
	// warning per undecryptable server so the issue count and tray badge
	// reflect it. Optional: a runtime that cannot report leaves it out.
	if src, ok := s.runtime.(OAuthTokenStorageOperations); ok {
		if st, err := src.OAuthTokenStorageState(); err != nil {
			s.logger.Warnw("Failed to read OAuth token storage state for diagnostics", "error", err)
		} else {
			admin := !auth.IsScopedCaller(ctx)
			section := BuildOAuthTokenStorageReport(st, func(server string) bool {
				return auth.CanEnumerateServer(ctx, server)
			}, admin)
			diag.OAuthTokenStorage = section
			for _, srv := range section.Servers {
				diag.RuntimeWarnings = append(diag.RuntimeWarnings, oauthTokenStorageWarningLine(srv, admin))
			}
		}
	}

	// Spec 124 FR-035: the activity retention section, and one runtime warning
	// when the caps cannot hold the work-session window. Administrators only:
	// which sessions lost rows is not a scoped caller's to learn.
	if src, ok := s.runtime.(ActivityRetentionOperations); ok && !auth.IsScopedCaller(ctx) {
		if shortfall, window, err := src.ActivityRetentionState(); err != nil {
			s.logger.Warnw("Failed to read activity retention state for diagnostics", "error", err)
		} else {
			diag.ActivityRetention = BuildActivityRetentionReport(shortfall, window)
			if diag.ActivityRetention.Shortfall {
				diag.RuntimeWarnings = append(diag.RuntimeWarnings, activityRetentionWarningLine(diag.ActivityRetention))
			}
		}
	}

	// Spec 145 FR-035: the remote sign-in section, administrators only, and
	// one runtime warning per actionable finding.
	if src, ok := s.runtime.(RemoteOAuthReportOperations); ok && !auth.IsScopedCaller(ctx) {
		if rep := src.RemoteOAuthReport(); rep != nil {
			diag.RemoteOAuth = rep
			for _, w := range rep.Warnings {
				if !w.Informational {
					diag.RuntimeWarnings = append(diag.RuntimeWarnings, remoteOAuthWarningLine(w))
				}
			}
		}
	}

	// Registered runtime-warning sources (Spec 107 T052): configuration
	// findings such as an overridden require_mcp_auth or an unset public_url
	// on a non-loopback listener, read from the live config at call time.
	diag.RuntimeWarnings = append(diag.RuntimeWarnings, s.runtimeWarningsFromSources()...)
	if !auth.IsScopedCaller(ctx) {
		diag.RuntimeWarnings = append(diag.RuntimeWarnings, s.adminRuntimeWarningsFromSources()...)
	}

	// Calculate total issues
	diag.TotalIssues = len(diag.UpstreamErrors) + len(diag.OAuthRequired) +
		len(diag.OAuthIssues) + len(diag.MissingSecrets) + len(diag.RuntimeWarnings)

	s.logger.Infow("Doctor diagnostics completed",
		"total_issues", diag.TotalIssues,
		"upstream_errors", len(diag.UpstreamErrors),
		"oauth_required", len(diag.OAuthRequired),
		"oauth_issues", len(diag.OAuthIssues),
		"missing_secrets", len(diag.MissingSecrets))

	return diag, nil
}

// checkDockerDaemon checks if Docker daemon is available and returns status.
// This implements T042: helper for checking Docker availability.
func (s *service) checkDockerDaemon() *contracts.DockerStatus {
	status := &contracts.DockerStatus{
		Available: false,
	}

	// Try to run `docker info` to check daemon availability.
	// Resolve docker via shellwrap so we find Docker Desktop / Homebrew /
	// Colima installs even when mcpproxy was launched from a tray /
	// LaunchAgent with a minimal inherited PATH.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var logger *zap.Logger
	if s.logger != nil {
		logger = s.logger.Desugar()
	}
	dockerBin, resolveErr := shellwrap.ResolveDockerPath(logger)
	if resolveErr != nil || dockerBin == "" {
		// Honest availability (#696): if the CLI can't be resolved to an
		// absolute path, Docker-isolated servers can't spawn it. Report
		// unavailable with an actionable error rather than probing a bare
		// "docker" that is not the binary used for spawning.
		status.Available = false
		status.Error = "Docker CLI not found on PATH or well-known install locations (on macOS the CLI ships at /Applications/Docker.app/Contents/Resources/bin/docker even without the optional CLI-tools step)"
		s.logger.Debugw("Docker CLI not resolvable; reporting docker unavailable", "error", resolveErr)
		return status
	}
	cmd := exec.CommandContext(ctx, dockerBin, "info", "--format", "{{.ServerVersion}}")
	output, err := cmd.Output()

	if err != nil {
		status.Available = false
		status.Error = err.Error()
		s.logger.Debugw("Docker daemon not available", "error", err)
	} else {
		status.Available = true
		status.Version = strings.TrimSpace(string(output))
		s.logger.Debugw("Docker daemon available", "version", status.Version)
	}

	return status
}

// Helper functions to extract fields from map[string]interface{}

// extractParameterName extracts the parameter name from an error message.
// Example: "requires 'resource' parameter" -> "resource"
func extractParameterName(errorMsg string) string {
	// Look for pattern: 'parameter_name' parameter
	start := strings.Index(errorMsg, "'")
	if start == -1 {
		return "unknown"
	}
	end := strings.Index(errorMsg[start+1:], "'")
	if end == -1 {
		return "unknown"
	}
	return errorMsg[start+1 : start+1+end]
}

func getStringFromMap(m map[string]interface{}, key string) string {
	if val, ok := m[key]; ok {
		if str, ok := val.(string); ok {
			return str
		}
	}
	return ""
}

// fileRefsOutsideAllowListWarning builds the doctor line for upstream servers
// whose ${file:} references secret_file_dirs refuses by path.
func (s *service) fileRefsOutsideAllowListWarning(ctx context.Context) (string, bool) {
	// The live config (it changes on hot reload), when the runtime offers it.
	cfg := s.config
	if lc, ok := s.runtime.(interface{ Config() *config.Config }); ok {
		if live := lc.Config(); live != nil {
			cfg = live
		}
	}
	if cfg == nil {
		return "", false
	}
	// Filter by scope BEFORE resolving any path: an out-of-scope server's
	// references must not cost the caller filesystem time.
	scoped := *cfg
	scoped.Servers = nil
	for _, sc := range cfg.Servers {
		if sc != nil && auth.CanEnumerateServer(ctx, sc.Name) {
			scoped.Servers = append(scoped.Servers, sc)
		}
	}
	visible := config.UpstreamFileRefsOutsideAllowList(&scoped)
	if len(visible) == 0 {
		return "", false
	}
	return fmt.Sprintf("%s: %s", config.MsgUpstreamFileRefsOutsideAllowList, strings.Join(visible, ", ")), true
}
