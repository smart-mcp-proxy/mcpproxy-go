package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	clioutput "github.com/smart-mcp-proxy/mcpproxy-go/internal/cli/output"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/socket"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/updatecheck"
)

// StatusInfo holds the collected status data for display.
type StatusInfo struct {
	State             string                   `json:"state"`
	Edition           string                   `json:"edition"`
	ListenAddr        string                   `json:"listen_addr"`
	Uptime            string                   `json:"uptime,omitempty"`
	UptimeSeconds     float64                  `json:"uptime_seconds,omitempty"`
	APIKey            string                   `json:"api_key"`
	WebUIURL          string                   `json:"web_ui_url"`
	RoutingMode       string                   `json:"routing_mode"`
	Endpoints         map[string]string        `json:"endpoints"`
	Servers           *ServerCounts            `json:"servers,omitempty"`
	SocketPath        string                   `json:"socket_path,omitempty"`
	ConfigPath        string                   `json:"config_path,omitempty"`
	Version           string                   `json:"version,omitempty"`
	LaunchedBy        string                   `json:"launched_by,omitempty"` // Spec 092 FR-001a; empty = user-launched/unknown or older daemon
	Update            *StatusUpdateInfo        `json:"update,omitempty"`
	ServerEditionInfo *ServerEditionStatusInfo `json:"server_edition,omitempty"`
	// NeedsAttention is the FR-001 attention count (Spec 109), the same
	// number `mcpproxy attention` and every other surface reads. nil when the
	// daemon could not be reached or is too old to serve GET /attention —
	// contracts/cli.md's first line is then omitted rather than printed as 0.
	NeedsAttention *int `json:"needs_attention,omitempty"`
	// TokenSavings is nil when the daemon could not be reached, the caller is
	// not an administrator (agent token), or the tokenizer is unavailable —
	// the "Token savings:" summary line (Spec 109-k, contracts/cli.md) is then
	// omitted rather than printed as zero.
	TokenSavings *StatusTokenSavings `json:"token_savings,omitempty"`
	// AutoRouting is set only while routing_mode is "auto" (Spec 104).
	AutoRouting *autoRoutingReport `json:"auto_routing,omitempty"`
	// CredentialSource names the credential a running daemon refused.
	CredentialSource string `json:"credential_source,omitempty"`
	// ConfigError is why the configuration file is invalid, while the rest is
	// what the running daemon reports.
	ConfigError string `json:"config_error,omitempty"`
}

// StatusTokenSavings mirrors the fields of contracts.ServerTokenMetrics that
// `mcpproxy status` renders (Spec 109-k).
type StatusTokenSavings struct {
	SavedTokens int  `json:"saved_tokens"`
	Estimated   bool `json:"estimated"`
}

// StatusUpdateInfo mirrors the `update` object of GET /api/v1/info
// (internal/updatecheck.InfoResponseUpdate) for status output. The daemon's
// background checker is the single source of truth; status only renders it.
type StatusUpdateInfo struct {
	Available      bool   `json:"available"`
	LatestVersion  string `json:"latest_version,omitempty"`
	ReleaseURL     string `json:"release_url,omitempty"`
	CheckedAt      string `json:"checked_at,omitempty"` // RFC 3339, as serialized by the daemon
	IsPrerelease   bool   `json:"is_prerelease,omitempty"`
	CheckError     string `json:"check_error,omitempty"`
	InstallChannel string `json:"install_channel,omitempty"` // Spec 079 FR-008
	UpdateCommand  string `json:"update_command,omitempty"`  // Spec 079 FR-009

	// BehindSummary is the daemon-rendered "N releases / M weeks behind"
	// clause (Spec 079 FR-002). Empty against a daemon too old to send it, or
	// when the delta could not be resolved — status then prints the same line
	// it printed before the delta existed.
	BehindSummary string `json:"behind_summary,omitempty"`
	// The raw figures behind that clause, for `status -o json` consumers that
	// would otherwise have to parse prose.
	ReleasesBehind          *int `json:"releases_behind,omitempty"`
	ReleasesBehindSaturated bool `json:"releases_behind_saturated,omitempty"`
	WeeksBehind             *int `json:"weeks_behind,omitempty"`
}

// ServerEditionStatusInfo holds server-edition-specific status information.
type ServerEditionStatusInfo struct {
	OAuthProvider string   `json:"oauth_provider"`
	AdminEmails   []string `json:"admin_emails"`
}

// ServerCounts holds upstream server statistics.
type ServerCounts struct {
	Connected   int `json:"connected"`
	Quarantined int `json:"quarantined"`
	Total       int `json:"total"`
}

var (
	statusShowKey  bool
	statusWebURL   bool
	statusResetKey bool
)

// GetStatusCommand returns the status cobra command.
func GetStatusCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show MCPProxy status, API key, and Web UI URL",
		Long: `Display the current state of the MCPProxy proxy including running status,
listen address, API key (masked by default), Web UI URL, and server statistics.

Examples:
  mcpproxy status                  # Show status with masked API key
  mcpproxy status --show-key       # Show full API key
  mcpproxy status --web-url        # Print only the Web UI URL (for piping)
  mcpproxy status --reset-key      # Regenerate API key
  mcpproxy status -o json          # JSON output`,
		RunE: runStatus,
	}

	cmd.Flags().BoolVar(&statusShowKey, "show-key", false, "Show full unmasked API key")
	cmd.Flags().BoolVar(&statusWebURL, "web-url", false, "Print the login URL including the unmasked API key (for piping to open)")
	cmd.Flags().BoolVar(&statusResetKey, "reset-key", false, "Regenerate API key and save to config")

	return cmd
}

func runStatus(cmd *cobra.Command, _ []string) error {
	cfg, invalid, err := loadConfigOrDaemonAddress(configFile)
	if err == nil && invalid != nil && statusResetKey {
		err = invalid // saving would replace the file with defaults
	}
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Look for the daemon with the key there is, before one is made up.
	daemon := discoverDaemon(cfg, probeDaemonState)

	// Ensure API key exists
	if invalid == nil {
		if _, _, _, keyErr := cfg.EnsureAPIKey(); keyErr != nil {
			return keyErr
		}
	}

	if w := differentInstanceWarning("", os.Args[1:]); w != "" {
		fmt.Fprintln(os.Stderr, w)
	}

	// The file actually loaded: with --config (or --system) it is not
	// necessarily <data-dir>/mcp_config.json, nor is one found in the working
	// directory or named by MCPP_CONFIG. --reset-key writes to it.
	configPath := resolveCLIConfigPath(configFile)
	if configPath == "" {
		configPath = cfg.ConfigFilePathForPolicy()
	}

	// Handle --reset-key first (before any display)
	if statusResetKey {
		newKey, resetErr := resetAPIKey(cfg, configPath)
		if resetErr != nil {
			return fmt.Errorf("failed to reset API key: %w", resetErr)
		}

		// Print warning about HTTP clients
		fmt.Fprintln(os.Stderr, "Warning: Resetting the API key will disconnect any HTTP clients using the current key.")
		fmt.Fprintln(os.Stderr, "         Socket connections (tray app) are NOT affected.")
		fmt.Fprintln(os.Stderr)

		// Check if env var overrides
		if envKey, envErr := config.ResolveEnvAPIKey(); envErr == nil && envKey.Set && envKey.Key != "" {
			if envKey.FromFile {
				fmt.Fprintf(os.Stderr, "Warning: %s is set and the key in %s will override the config file key.\n", config.EnvAPIKeyFile, envKey.Path)
			} else {
				fmt.Fprintln(os.Stderr, "Warning: MCPPROXY_API_KEY environment variable is set and will override the config file key.")
			}
			fmt.Fprintln(os.Stderr)
		}

		fmt.Fprintf(os.Stderr, "New API key: %s\n", newKey)
		fmt.Fprintf(os.Stderr, "Saved to: %s\n", configPath)
		fmt.Fprintln(os.Stderr)

		// Update config with new key for subsequent display
		cfg.APIKey = newKey
		// Implicit --show-key with --reset-key
		statusShowKey = true
		daemon = discoverDaemon(cfg, probeDaemonState)
	}

	// Collect status info. An error comes with what there is to show.
	info, statusErr := collectStatus(cfg, daemon, configPath)
	if invalid != nil {
		info.ConfigError = redactConfigError(invalid, cfg.APIKey)
	}
	if statusResetKey {
		// The running daemon keeps its old key until it restarts.
		statusErr = nil
	}

	// Handle --web-url: print only the URL and exit
	if statusWebURL {
		fmt.Println(info.WebUIURL)
		if daemon.state == daemonUnauthorized {
			return statusErr
		}
		return nil
	}
	if !statusShowKey {
		maskStatusCredentials(info)
	}

	// Format and print output
	format := clioutput.ResolveFormat(globalOutputFormat, globalJSONOutput)
	if err := printStatusOutput(info, format); err != nil {
		return err
	}
	return statusErr
}

// Mask both representations before any formatter sees the status. --web-url
// is an explicit request for a usable login URL and bypasses this function.
func maskStatusCredentials(info *StatusInfo) {
	info.APIKey = statusMaskAPIKey(info.APIKey)
	parsed, err := url.Parse(info.WebUIURL)
	if err != nil {
		info.WebUIURL = ""
		return
	}
	query := parsed.Query()
	if query.Has("apikey") {
		query.Set("apikey", info.APIKey)
		parsed.RawQuery = query.Encode()
		info.WebUIURL = parsed.String()
	}
}

// collectStatus always returns something to show, also with an error.
func collectStatus(cfg *config.Config, daemon daemonDiscovery, configPath string) (*StatusInfo, error) {
	socketPath := socket.DetectSocketPath(cfg.DataDir)

	switch daemon.state {
	case daemonReachable:
		client := cliclient.NewClientWithAPIKey(daemon.endpoint, daemon.apiKey, nil)
		return collectStatusFromDaemon(cfg, daemon, client, socketPath, configPath)
	case daemonUnauthorized:
		info := collectStatusFromConfig(cfg, socketPath, configPath)
		info.State, info.CredentialSource, info.AutoRouting = "Unauthorized", daemon.keySource, nil
		return info, unauthorizedError(daemon)
	case daemonFailing:
		return unreadableStatus(cfg, socketPath, configPath, fmt.Errorf("the daemon at %s answered with an error", shownEndpoint(daemon.endpoint)))
	}
	return collectStatusFromConfig(cfg, socketPath, configPath), nil
}

func unreadableStatus(cfg *config.Config, socketPath, configPath string, err error) (*StatusInfo, error) {
	info := collectStatusFromConfig(cfg, socketPath, configPath)
	info.State = "Running (status could not be read)"
	if info.AutoRouting != nil {
		info.AutoRouting.Message = msgUnreadable
	}
	return info, errUnreadable(err)
}

func collectStatusFromDaemon(cfg *config.Config, daemon daemonDiscovery, client *cliclient.Client, socketPath, configPath string) (*StatusInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	info := &StatusInfo{
		State:       "Running",
		Edition:     Edition,
		APIKey:      cfg.APIKey,
		RoutingMode: cfg.RoutingMode,
		SocketPath:  socketPath,
		ConfigPath:  configPath,
	}

	// Apply routing mode default if empty
	if info.RoutingMode == "" {
		info.RoutingMode = config.RoutingModeRetrieveTools
	}

	// Add server edition info if available
	info.ServerEditionInfo = collectServerEditionInfo(cfg)

	// Get status data (running, listen_addr, upstream_stats)
	connected := false
	statusData, err := client.GetStatus(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected = true },
	}))
	if err != nil && errors.Is(err, cliclient.ErrUnauthorized) {
		u := collectStatusFromConfig(cfg, socketPath, configPath)
		u.State, u.CredentialSource, u.AutoRouting = "Unauthorized", daemon.keySource, nil
		return u, unauthorizedError(daemon)
	}
	if err != nil && connected {
		return unreadableStatus(cfg, socketPath, configPath, err)
	}
	if err != nil {
		// Fall back to config-only mode if daemon query fails
		return collectStatusFromConfig(cfg, socketPath, configPath), nil
	}

	if addr, ok := statusData["listen_addr"].(string); ok {
		info.ListenAddr = addr
	} else {
		info.ListenAddr = cfg.Listen
	}

	// Take the routing mode from the RUNNING daemon, not from the config file.
	// /mcp binds its mode at startup, so a mode saved but not yet adopted (or
	// hand-edited into the file) is not what the daemon is serving — and
	// `mcpproxy status` is one of the documented ways to check which surface an
	// agent will get. Older daemons omit the field; the config value stands in.
	if mode, ok := statusData["routing_mode"].(string); ok && mode != "" {
		info.RoutingMode = mode
	}

	var routingErr error
	info.AutoRouting, routingErr = fetchAutoRouting(ctx, client, info.RoutingMode)
	if errors.Is(routingErr, cliclient.ErrUnauthorized) {
		u := collectStatusFromConfig(cfg, socketPath, configPath)
		u.State, u.CredentialSource, u.AutoRouting = "Unauthorized", daemon.keySource, nil
		return u, unauthorizedError(daemon)
	}

	// Extract upstream stats
	if stats, ok := statusData["upstream_stats"].(map[string]interface{}); ok {
		info.Servers = extractServerCounts(stats)
	}

	// Calculate uptime from started_at if available
	if startedAt, ok := statusData["started_at"].(string); ok {
		if t, parseErr := time.Parse(time.RFC3339, startedAt); parseErr == nil {
			uptime := time.Since(t)
			info.Uptime = statusFormatDuration(uptime)
			info.UptimeSeconds = uptime.Seconds()
		}
	}

	// Spec 109 FR-001/FR-003: the same needs-attention count every surface
	// reads. Non-fatal — an older daemon (or a transient failure) just omits
	// the first line rather than failing the whole status call.
	if attResp, attErr := client.GetAttention(ctx); attErr == nil {
		count := attResp.Count
		info.NeedsAttention = &count
	}

	// Get info data (version, web_ui_url)
	infoData, err := client.GetInfo(ctx)
	if err == nil {
		if v, ok := infoData["version"].(string); ok {
			info.Version = v
		}
		if url, ok := infoData["web_ui_url"].(string); ok {
			info.WebUIURL = url
		}
		// Spec 092 FR-001a: durable launch provenance of the running core.
		// Older daemons omit the field entirely — rendered as absent, not as
		// "user-launched", because we cannot tell the two apart.
		if v, ok := infoData["launched_by"].(string); ok {
			info.LaunchedBy = v
		}
		info.Update = extractStatusUpdate(infoData)
	}

	// Spec 109-k: token savings summary line. Best-effort — a scoped (agent
	// token) caller gets 403 from the admin-only endpoint, and a daemon
	// without a tokenizer configured returns an error; either way the line is
	// simply omitted rather than failing the whole command.
	if tokenData, tokenErr := client.GetTokenStats(ctx); tokenErr == nil {
		info.TokenSavings = extractStatusTokenSavings(tokenData)
	}

	// Construct Web UI URL if not provided by daemon
	if info.WebUIURL == "" {
		info.WebUIURL = statusBuildWebUIURL(info.ListenAddr, cfg.APIKey)
	}

	// Build MCP endpoint URLs
	info.Endpoints = statusBuildEndpoints(info.ListenAddr)

	return info, routingErr
}

// extractStatusTokenSavings reads the fields 'status' renders from a
// GET /api/v1/stats/tokens response (contracts.ServerTokenMetrics, Spec 109-k).
func extractStatusTokenSavings(data map[string]interface{}) *StatusTokenSavings {
	if data == nil {
		return nil
	}
	return &StatusTokenSavings{
		SavedTokens: getIntField(data, "saved_tokens"),
		Estimated:   getBoolField(data, "estimated"),
	}
}

func collectStatusFromConfig(cfg *config.Config, socketPath, configPath string) *StatusInfo {
	listenAddr := cfg.Listen
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8080"
	}

	routingMode := cfg.RoutingMode
	if routingMode == "" {
		routingMode = config.RoutingModeRetrieveTools
	}

	info := &StatusInfo{
		State:       "Not running",
		Edition:     Edition,
		ListenAddr:  listenAddr + " (configured)",
		APIKey:      cfg.APIKey,
		WebUIURL:    statusBuildWebUIURL(listenAddr, cfg.APIKey),
		RoutingMode: routingMode,
		Endpoints:   statusBuildEndpoints(listenAddr),
		ConfigPath:  configPath,
	}

	info.ServerEditionInfo = collectServerEditionInfo(cfg)
	if routingMode == config.RoutingModeAuto {
		info.AutoRouting = &autoRoutingReport{Message: msgNoLive}
	}

	return info
}

func extractServerCounts(stats map[string]interface{}) *ServerCounts {
	counts := &ServerCounts{}

	// The daemon emits connected_servers/quarantined_servers/total_servers
	// (see the GetStats builders in internal/server and internal/upstream);
	// bare connected/quarantined/total are accepted for older daemons.
	counts.Connected = statsInt(stats, "connected_servers", "connected")
	counts.Quarantined = statsInt(stats, "quarantined_servers", "quarantined")
	if v, ok := statsIntOK(stats, "total_servers", "total"); ok {
		counts.Total = v
	} else {
		counts.Total = counts.Connected + counts.Quarantined
	}

	return counts
}

// statsInt returns the first of the given keys present in stats as an int.
func statsInt(stats map[string]interface{}, keys ...string) int {
	v, _ := statsIntOK(stats, keys...)
	return v
}

func statsIntOK(stats map[string]interface{}, keys ...string) (int, bool) {
	for _, key := range keys {
		switch v := stats[key].(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		}
	}
	return 0, false
}

// extractStatusUpdate pulls the `update` object out of the /api/v1/info
// payload. Returns nil when the daemon did not report update state.
func extractStatusUpdate(infoData map[string]interface{}) *StatusUpdateInfo {
	updateData, ok := infoData["update"].(map[string]interface{})
	if !ok {
		return nil
	}

	u := &StatusUpdateInfo{}
	if v, ok := updateData["available"].(bool); ok {
		u.Available = v
	}
	if v, ok := updateData["latest_version"].(string); ok {
		u.LatestVersion = v
	}
	if v, ok := updateData["release_url"].(string); ok {
		u.ReleaseURL = v
	}
	if v, ok := updateData["checked_at"].(string); ok {
		u.CheckedAt = v
	}
	if v, ok := updateData["is_prerelease"].(bool); ok {
		u.IsPrerelease = v
	}
	if v, ok := updateData["check_error"].(string); ok {
		u.CheckError = v
	}
	if v, ok := updateData["install_channel"].(string); ok {
		u.InstallChannel = v
	}
	if v, ok := updateData["update_command"].(string); ok {
		u.UpdateCommand = v
	}
	// Spec 079 FR-002. Absent from an older daemon, which is exactly the
	// daemon most likely to be running here — treat absence as "no delta",
	// never as an error.
	if v, ok := updateData["behind_summary"].(string); ok {
		u.BehindSummary = v
	}
	if v, ok := updateData["releases_behind"].(float64); ok {
		n := int(v)
		u.ReleasesBehind = &n
	}
	if v, ok := updateData["releases_behind_saturated"].(bool); ok {
		u.ReleasesBehindSaturated = v
	}
	if v, ok := updateData["weeks_behind"].(float64); ok {
		n := int(v)
		u.WeeksBehind = &n
	}
	return u
}

// statusVersionSuffix renders the update annotation appended to the Version
// line, mirroring doctor's presentation. A failed or not-yet-completed check
// renders nothing (quiet on failure; the error stays in JSON for diagnostics).
//
// Spec 079 FR-002/FR-003: the "N releases / M weeks behind" delta is appended
// here when the daemon reports one. The clause itself is authored by the
// daemon (updatecheck.FormatBehindSummary) rather than assembled here, so
// status, doctor, the startup log, the Web UI banner and the tray cannot word
// it differently. An older daemon omits it and this renders the legacy form.
func statusVersionSuffix(u *StatusUpdateInfo) string {
	if u == nil || u.CheckError != "" {
		return ""
	}
	if u.Available && u.LatestVersion != "" {
		behind := ""
		if u.BehindSummary != "" {
			behind = ", " + u.BehindSummary
		}
		// Spec 079 US2 (FR-009): append the channel's exact one-line update
		// command, or the channel-appropriate guidance when no command is
		// safe. Older daemons omit install_channel — render the legacy form.
		action := ""
		switch {
		case u.UpdateCommand != "":
			action = " — Run: " + u.UpdateCommand
		case u.InstallChannel != "":
			// The release URL already appears in the suffix; pass "" so the
			// guidance says "the releases page" instead of repeating it.
			if g := updatecheck.GuidanceLine(u.InstallChannel, ""); g != "" {
				action = " — " + g
			}
		}
		if u.ReleaseURL != "" {
			return fmt.Sprintf(" (update available: %s%s — %s%s)", u.LatestVersion, behind, u.ReleaseURL, action)
		}
		return fmt.Sprintf(" (update available: %s%s%s)", u.LatestVersion, behind, action)
	}
	if u.LatestVersion != "" {
		// A successful check confirmed we are current.
		return " (latest)"
	}
	return ""
}

// statusMaskAPIKey returns a masked version of the API key showing first and last 4 chars.
func statusMaskAPIKey(apiKey string) string {
	if len(apiKey) <= 8 {
		return "****"
	}
	return apiKey[:4] + "****" + apiKey[len(apiKey)-4:]
}

// statusBuildEndpoints constructs the MCP endpoint URLs map.
func statusBuildEndpoints(listenAddr string) map[string]string {
	addr := listenAddr
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	base := "http://" + addr
	return map[string]string{
		"default":        base + "/mcp",
		"retrieve_tools": base + "/mcp/call",
		"direct":         base + "/mcp/all",
		"code_execution": base + "/mcp/code",
	}
}

// statusBuildWebUIURL constructs the Web UI URL with embedded API key.
func statusBuildWebUIURL(listenAddr, apiKey string) string {
	addr := listenAddr
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	loginURL := &url.URL{
		Scheme: "http",
		Host:   addr,
		Path:   "/ui/",
	}
	if apiKey != "" {
		query := loginURL.Query()
		query.Set("apikey", apiKey)
		loginURL.RawQuery = query.Encode()
	}
	return loginURL.String()
}

func statusFormatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60

	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, minutes)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

func resetAPIKey(cfg *config.Config, configPath string) (string, error) {
	// Generate new cryptographic key (256-bit)
	keyBytes := make([]byte, 32)
	if _, err := rand.Read(keyBytes); err != nil {
		return "", fmt.Errorf("failed to generate random key: %w", err)
	}
	newKey := hex.EncodeToString(keyBytes)

	// Update config and save
	cfg.APIKey = newKey
	if err := config.SaveConfig(cfg, configPath); err != nil {
		return "", fmt.Errorf("failed to save config: %w", err)
	}

	return newKey, nil
}

func printStatusOutput(info *StatusInfo, format string) error {
	switch format {
	case "json":
		return printStatusJSON(info)
	case "yaml":
		formatter, err := clioutput.NewFormatter("yaml")
		if err != nil {
			return err
		}
		output, err := formatter.Format(info)
		if err != nil {
			return err
		}
		fmt.Println(output)
		return nil
	default:
		printStatusTable(info)
		return nil
	}
}

func printStatusJSON(info *StatusInfo) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal status: %w", err)
	}
	fmt.Println(string(data))
	return nil
}

func printStatusTable(info *StatusInfo) {
	fmt.Println("MCPProxy Status")

	// Spec 109 FR-001/FR-003 (contracts/cli.md): fixed first line after the
	// header, so parallel PRs' own lines land at a stable position.
	if info.NeedsAttention != nil {
		if *info.NeedsAttention > 0 {
			fmt.Printf("Needs attention: %d (run 'mcpproxy attention')\n", *info.NeedsAttention)
		} else {
			fmt.Println("Needs attention: none")
		}
	}

	fmt.Printf("  %-12s %s\n", "State:", info.State)
	fmt.Printf("  %-12s %s\n", "Edition:", info.Edition)

	if info.Version != "" {
		fmt.Printf("  %-12s %s%s\n", "Version:", info.Version, statusVersionSuffix(info.Update))
	}

	// Spec 092 FR-001a. Only rendered when the core asserted a marker: an
	// empty value means user-launched/unknown (or a pre-092 daemon), and
	// printing "unknown" for the ordinary `mcpproxy serve` case would be
	// noise on every status call.
	if info.LaunchedBy != "" {
		fmt.Printf("  %-12s %s\n", "Launched by:", info.LaunchedBy)
	}

	fmt.Printf("  %-12s %s\n", "Listen:", info.ListenAddr)

	if info.Uptime != "" {
		fmt.Printf("  %-12s %s\n", "Uptime:", info.Uptime)
	}

	fmt.Printf("  %-12s %s\n", "API Key:", info.APIKey)
	fmt.Printf("  %-12s %s\n", "Routing:", info.RoutingMode)
	fmt.Printf("  %-12s %s\n", "Web UI:", info.WebUIURL)

	if info.Servers != nil {
		fmt.Printf("  %-12s %d connected, %d quarantined\n", "Servers:", info.Servers.Connected, info.Servers.Quarantined)
	}

	// Spec 109-k, contracts/cli.md: directly after Servers:, suffixed
	// " (estimate)" while the tokenizer has not seen a real retrieve_tools
	// call yet (contracts.ServerTokenMetrics.Estimated).
	if info.TokenSavings != nil {
		suffix := ""
		if info.TokenSavings.Estimated {
			suffix = " (estimate)"
		}
		fmt.Printf("  %-12s ~%d tokens/request%s\n", "Token savings:", info.TokenSavings.SavedTokens, suffix)
	}

	if info.SocketPath != "" {
		fmt.Printf("  %-12s %s\n", "Socket:", info.SocketPath)
	}

	if info.ConfigPath != "" {
		fmt.Printf("  %-12s %s\n", "Config:", info.ConfigPath)
	}
	if info.ConfigError != "" {
		fmt.Printf("  %-12s %s\n", "Config error:", info.ConfigError)
	}
	if info.CredentialSource != "" {
		fmt.Printf("  %-12s refused by the daemon (tried: %s)\n", "Credential:", info.CredentialSource)
	}

	if info.AutoRouting != nil {
		fmt.Println()
		for _, line := range info.AutoRouting.lines() {
			fmt.Println(line)
		}
	}

	if info.Endpoints != nil {
		fmt.Println()
		fmt.Println("Endpoint & mode")
		fmt.Printf("  %-16s %s\n", "Routing mode:", info.RoutingMode)
		if v, ok := info.Endpoints["default"]; ok {
			fmt.Printf("  %-16s %s  (default, %s mode)\n", "/mcp", v, info.RoutingMode)
		}
		if v, ok := info.Endpoints["retrieve_tools"]; ok {
			fmt.Printf("  %-16s %s  (retrieve + call tools)\n", "/mcp/call", v)
		}
		if v, ok := info.Endpoints["direct"]; ok {
			fmt.Printf("  %-16s %s  (all tools, direct access)\n", "/mcp/all", v)
		}
		if v, ok := info.Endpoints["code_execution"]; ok {
			fmt.Printf("  %-16s %s  (code execution)\n", "/mcp/code", v)
		}
	}

	if info.ServerEditionInfo != nil {
		fmt.Println()
		fmt.Println("Server Edition")
		fmt.Printf("  %-12s %s\n", "OAuth:", info.ServerEditionInfo.OAuthProvider)
		fmt.Printf("  %-12s %s\n", "Admins:", strings.Join(info.ServerEditionInfo.AdminEmails, ", "))
	}
}
