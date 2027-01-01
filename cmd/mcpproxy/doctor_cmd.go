package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	clioutput "github.com/smart-mcp-proxy/mcpproxy-go/internal/cli/output"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/updatecheck"
)

// doctorUpdateActionLine renders the guided-update action for the /api/v1/info
// update object (Spec 079 US2, FR-009): the channel's exact one-line command
// when one exists, the channel-appropriate guidance otherwise, or "" when the
// daemon reported no install channel (older daemons). The release URL is
// already printed on the Download line, so guidance uses the generic
// "releases page" wording.
func doctorUpdateActionLine(updateInfo map[string]interface{}) string {
	if cmd := getStringField(updateInfo, "update_command"); cmd != "" {
		return "Run: " + cmd
	}
	channel := getStringField(updateInfo, "install_channel")
	if channel == "" {
		return ""
	}
	if guidance := updatecheck.GuidanceLine(channel, ""); guidance != "" {
		return "Update: " + guidance
	}
	return ""
}

var (
	doctorCmd = &cobra.Command{
		Use:   "doctor",
		Short: "Run health checks to identify issues",
		Long: `Run comprehensive health checks on MCPProxy to identify:
- Upstream server connection errors
- OAuth authentication requirements
- Missing secrets
- Runtime warnings
- Docker isolation status

This is the first command to run when debugging server issues.

Examples:
  mcpproxy doctor
  mcpproxy doctor --output=json`,
		RunE: runDoctor,
	}

	// Command flags
	doctorOutput     string
	doctorLogLevel   string
	doctorConfigPath string
	// Spec 044 — optional filter to scope diagnostics to a single server.
	doctorServerFilter string
)

// GetDoctorCommand returns the doctor command for adding to the root command.
// The doctor command runs comprehensive health checks on MCPProxy to identify
// upstream server connection errors, OAuth authentication requirements, missing
// secrets, and runtime warnings. This is the first command to run when debugging
// server issues.
func GetDoctorCommand() *cobra.Command {
	return doctorCmd
}

func init() {
	doctorCmd.Flags().StringVarP(&doctorOutput, "output", "o", "pretty", "Output format (pretty, json, yaml)")
	doctorCmd.Flags().StringVarP(&doctorLogLevel, "log-level", "l", "warn", "Log level")
	addConfigFlag(doctorCmd.Flags(), &doctorConfigPath, "Path to config file")
	doctorCmd.Flags().StringVar(&doctorServerFilter, "server", "", "Limit health checks to a single upstream server (by name)")
}

func runDoctor(cmd *cobra.Command, _ []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The local -o shadows the root -o/--json; honour the global ones when
	// doctor's own flag was not given.
	if !cmd.Flags().Changed("output") {
		switch {
		case globalJSONOutput:
			doctorOutput = "json"
		case globalOutputFormat != "" && globalOutputFormat != "table":
			doctorOutput = globalOutputFormat
		}
	}

	// Load configuration
	globalConfig, invalid, err := loadConfigOrDaemonAddress(doctorConfigPath)
	if err != nil {
		var pkgErr *packagedInstallError
		if !errors.As(err, &pkgErr) { // that one is self-explanatory; printed once by main
			fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		}
		return reportUnusableConfig(err)
	}
	if w := differentInstanceWarning(doctorConfigPath, os.Args[1:]); w != "" {
		fmt.Fprintln(os.Stderr, w)
	}

	doctorSecretLiterals = []string{globalConfig.APIKey}
	defer func() { doctorSecretLiterals = nil }()

	// Create logger
	logger, err := createDoctorLogger(doctorLogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating logger: %v\n", err)
		return err
	}

	// Check if daemon is running (socket first, then TCP fallback)
	daemon := discoverDaemon(globalConfig, probeDaemonState)
	if daemon.state != daemonReachable {
		return reportNoDiagnostics(daemon, globalConfig, invalid)
	}
	// MCPPROXY_API_KEY can hold another key than the file.
	doctorSecretLiterals = append(doctorSecretLiterals, daemon.apiKey)
	client := cliclient.NewClientWithAPIKey(daemon.endpoint, daemon.apiKey, logger.Sugar())

	logger.Info("Fetching diagnostics from daemon")
	return runDoctorClientMode(ctx, daemon, globalConfig, client, logger, invalid)
}

// reportNoDiagnostics is doctor without a daemon that answers it: the error,
// and in the machine-readable formats the same as an object.
func reportNoDiagnostics(daemon daemonDiscovery, cfg *config.Config, invalid error) error {
	mode := cfg.RoutingMode
	if mode == "" {
		mode = config.RoutingModeRetrieveTools
	}
	out := map[string]interface{}{}
	if invalid != nil {
		out["config_error"] = redactConfigError(invalid, cfg.APIKey)
	}
	var err error
	switch daemon.state {
	case daemonUnauthorized:
		err = unauthorizedError(daemon)
		out["state"], out["credential_source"] = "Unauthorized", daemon.keySource
	case daemonFailing:
		err = errUnreadable(fmt.Errorf("the daemon at %s answered with an error", shownEndpoint(daemon.endpoint)))
		out["state"], out["auto_routing"] = "Running", &autoRoutingReport{Message: msgUnreadable}
	default:
		configured := ""
		out["state"], out["routing_mode"] = "Not running", mode
		if mode == config.RoutingModeAuto {
			configured = fmt.Sprintf(" (configured routing_mode %q: %s)", mode, msgNoLive)
			out["auto_routing"] = &autoRoutingReport{Message: msgNoLive}
		}
		err = fmt.Errorf("doctor requires running daemon. Start with: mcpproxy serve%s", configured)
	}
	if !doctorMachineOutput() {
		if text, ok := out["config_error"]; ok {
			fmt.Fprintf(os.Stderr, "Configuration file: %s\n", text)
		}
		return err
	}
	return printDoctorFailure(out, err)
}

// reportUnusableConfig is doctor when the configuration cannot be used and no
// daemon runs that could answer instead.
func reportUnusableConfig(err error) error {
	if !doctorMachineOutput() {
		return err
	}
	// The address says where a daemon was looked for, and holds the key an
	// error may quote. Without one, whether a daemon runs is not known.
	out := map[string]interface{}{}
	apiKey := ""
	if address := daemonAddressOf(doctorConfigPath); address != nil {
		out["state"] = "Not running"
		apiKey = address.APIKey
	}
	out["config_error"] = redactConfigError(err, apiKey)
	return printDoctorFailure(out, err)
}

func doctorMachineOutput() bool { return doctorOutput == "json" || doctorOutput == "yaml" }

// printDoctorFailure prints out in the machine-readable format asked for and
// returns err, the failure it describes.
func printDoctorFailure(out map[string]interface{}, err error) error {
	formatter, formatErr := clioutput.NewFormatter(doctorOutput)
	if formatErr != nil {
		return formatErr
	}
	text, formatErr := formatter.Format(out)
	if formatErr != nil {
		return formatErr
	}
	fmt.Println(text)
	return err
}

// quarantineServerStats holds quarantine stats for a single server.
type quarantineServerStats struct {
	ServerName   string
	PendingCount int
	ChangedCount int
}

func runDoctorClientMode(ctx context.Context, daemon daemonDiscovery, cfg *config.Config, client *cliclient.Client, logger *zap.Logger, invalidConfig error) error {
	// Call GET /api/v1/info with refresh=true to get fresh update info
	info, err := client.GetInfoWithRefresh(ctx, true)
	if err != nil {
		logger.Debug("Failed to get info from daemon", zap.Error(err))
		// Non-fatal: continue with diagnostics even if info fails
	}

	// Call GET /api/v1/diagnostics
	diag, err := client.GetDiagnostics(ctx)
	if err != nil {
		if errors.Is(err, cliclient.ErrUnauthorized) {
			unauth := daemon
			unauth.state = daemonUnauthorized
			return reportNoDiagnostics(unauth, cfg, invalidConfig)
		}
		err = fmt.Errorf("failed to get diagnostics from daemon: %w", err)
		if !doctorMachineOutput() {
			return err
		}
		// A socket file left by a crash is found without being asked. The probe
		// has its own deadline: slow diagnostics have used up that of ctx.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemonProbeTimeout)
		defer cancel()
		state := "Running"
		if _, isDaemon, probeErr := client.Probe(probeCtx); probeErr != nil || !isDaemon {
			state = "Not running"
		}
		out := map[string]interface{}{"state": state, "error": redactDoctorString(err.Error())}
		if invalidConfig != nil {
			out["config_error"] = redactDoctorString(invalidConfig.Error())
		}
		return printDoctorFailure(out, err)
	}

	// Spec 109 FR-004: doctor's first section is the one needs-attention list
	// every surface reads (FR-001). Non-fatal: an older or unreachable
	// endpoint just omits the section rather than failing the whole command.
	attention, attErr := client.GetAttention(ctx)
	if attErr != nil {
		logger.Debug("Failed to get attention list from daemon", zap.Error(attErr))
		attention = nil
	}

	// Collect quarantine stats from servers
	quarantineStats := collectQuarantineStats(ctx, client, logger)

	// Host-environment hint (issue #457). Cheap probe — runs locally because
	// doctor is socket-bound, i.e. same host as the daemon. Skip on a single-
	// server filter since the hint is host-global, not server-scoped.
	var envHint string
	if doctorServerFilter == "" {
		servers, err := client.GetServers(ctx)
		if err != nil {
			logger.Debug("Failed to get servers for env hint", zap.Error(err))
		} else {
			inputs := snapDockerEnvInputs{
				SnapDockerPresent:      detectSnapDockerPresent(ctx),
				ServiceHomeOutsideHome: homeOutsideHome(detectServiceHome(ctx)),
				HasDockerUpstream:      hasDockerUpstream(servers),
			}
			if inputs.ShouldWarn() {
				envHint = snapDockerHint()
			}
		}
	}

	// Spec 044 — optionally narrow to a single server. Applied after
	// collection so the backend diagnostic shape is unchanged.
	if doctorServerFilter != "" {
		diag = filterDiagnosticsByServer(diag, doctorServerFilter)
		quarantineStats = filterQuarantineStatsByServer(quarantineStats, doctorServerFilter)
		attention = filterAttentionByServer(attention, doctorServerFilter)
	}

	// Spec 108-g: profile/client checks derived from GET /clients warnings.
	// Instance-level, so skipped when the run is scoped to one server.
	var profileChecks []profileCheck
	if doctorServerFilter == "" {
		profileChecks = collectProfileChecks(client)
	}

	var live doctorLiveState
	if invalidConfig != nil {
		live.ConfigError = invalidConfig.Error()
	}
	var routingErr error
	if doctorServerFilter == "" {
		if status, statusErr := client.GetStatus(ctx); statusErr != nil {
			if errors.Is(statusErr, cliclient.ErrUnauthorized) {
				unauth := daemon
				unauth.state = daemonUnauthorized
				return reportNoDiagnostics(unauth, cfg, invalidConfig)
			}
			live.AutoRouting, routingErr = &autoRoutingReport{Message: msgUnreadable}, errUnreadable(statusErr)
		} else {
			live.RoutingMode = getStringField(status, "routing_mode")
			live.AutoRouting, routingErr = fetchAutoRouting(ctx, client, live.RoutingMode)
			if errors.Is(routingErr, cliclient.ErrUnauthorized) {
				unauth := daemon
				unauth.state = daemonUnauthorized
				return reportNoDiagnostics(unauth, cfg, invalidConfig)
			}
		}
	}

	if err := outputDoctorReport(diag, info, quarantineStats, envHint, attention, profileChecks, live); err != nil {
		return err
	}
	return routingErr
}

// doctorLiveState is what doctor adds about this run beside the diagnostics.
type doctorLiveState struct {
	// ConfigError: the file on disk is invalid; the daemon runs on an earlier one.
	ConfigError string
	RoutingMode string             // the served one; "" when unknown
	AutoRouting *autoRoutingReport // nil unless routing_mode "auto" is served
}

func (l doctorLiveState) warns() bool {
	return l.ConfigError != "" ||
		(l.AutoRouting != nil && (len(l.AutoRouting.Warnings) > 0 || l.AutoRouting.Message == msgUnreadable))
}

func (l doctorLiveState) print() {
	if l.ConfigError != "" {
		fmt.Println("⚠️  Configuration file")
		fmt.Printf("  %s\n", l.ConfigError)
		fmt.Println("  The daemon keeps running on the last valid configuration; the next start will fail.")
		fmt.Println()
	}
	if l.RoutingMode != "" {
		fmt.Printf("Routing mode (served): %s\n", l.RoutingMode)
		if l.AutoRouting == nil {
			fmt.Println()
		}
	}
	if l.AutoRouting != nil {
		for _, line := range l.AutoRouting.lines() {
			fmt.Println(line)
		}
		fmt.Println()
	}
}

// filterAttentionByServer narrows an attention response to the items whose
// subject is the requested server. A single-server doctor run is not
// interested in another server's attention items, or in client items at all.
func filterAttentionByServer(resp *cliclient.AttentionResponse, serverName string) *cliclient.AttentionResponse {
	if resp == nil {
		return nil
	}
	items := make([]contracts.AttentionItem, 0, len(resp.Items))
	for _, it := range resp.Items {
		if it.Subject.Type == "server" && it.Subject.ID == serverName {
			items = append(items, it)
		}
	}
	return &cliclient.AttentionResponse{Count: len(items), GeneratedAt: resp.GeneratedAt, Items: items}
}

// filterDiagnosticsByServer returns a shallow copy of the diagnostics
// payload where every per-server array is filtered to entries whose
// server_name equals `serverName`. Unknown fields are passed through
// unchanged. Spec 044.
func filterDiagnosticsByServer(diag map[string]interface{}, serverName string) map[string]interface{} {
	out := make(map[string]interface{}, len(diag))
	perServerArrayFields := map[string]bool{
		"upstream_errors":  true,
		"oauth_required":   true,
		"oauth_issues":     true,
		"runtime_warnings": true,
		"missing_secrets":  true,
	}
	total := 0
	for k, v := range diag {
		if perServerArrayFields[k] {
			if arr, ok := v.([]interface{}); ok {
				filtered := make([]interface{}, 0, len(arr))
				for _, item := range arr {
					if m, ok := item.(map[string]interface{}); ok {
						name := getStringField(m, "server_name")
						// missing_secrets uses `used_by` (array of server names).
						if k == "missing_secrets" {
							if usedBy := getArrayField(m, "used_by"); len(usedBy) > 0 {
								for _, u := range usedBy {
									if s, ok := u.(string); ok && s == serverName {
										filtered = append(filtered, item)
										break
									}
								}
								continue
							}
						}
						if name == serverName {
							filtered = append(filtered, item)
						}
					}
				}
				out[k] = filtered
				total += len(filtered)
				continue
			}
		}
		out[k] = v
	}
	out["total_issues"] = total
	return out
}

// filterQuarantineStatsByServer keeps only the stats for the requested server.
func filterQuarantineStatsByServer(stats []quarantineServerStats, serverName string) []quarantineServerStats {
	out := make([]quarantineServerStats, 0, 1)
	for _, s := range stats {
		if s.ServerName == serverName {
			out = append(out, s)
		}
	}
	return out
}

// collectQuarantineStats queries each server's tool approvals to find pending tools.
func collectQuarantineStats(ctx context.Context, client *cliclient.Client, logger *zap.Logger) []quarantineServerStats {
	servers, err := client.GetServers(ctx)
	if err != nil {
		logger.Debug("Failed to get servers for quarantine check", zap.Error(err))
		return nil
	}

	var stats []quarantineServerStats
	for _, srv := range servers {
		name := getStringField(srv, "name")
		enabled := getBoolField(srv, "enabled")
		if name == "" || !enabled {
			continue
		}

		approvals, err := client.GetToolApprovals(ctx, name)
		if err != nil {
			logger.Debug("Failed to get tool approvals", zap.String("server", name), zap.Error(err))
			continue
		}

		pending := 0
		changed := 0
		for _, a := range approvals {
			switch a.Status {
			case "pending":
				pending++
			case "changed":
				changed++
			}
		}

		if pending > 0 || changed > 0 {
			stats = append(stats, quarantineServerStats{
				ServerName:   name,
				PendingCount: pending,
				ChangedCount: changed,
			})
		}
	}

	// Sort by server name for consistent output
	sort.Slice(stats, func(i, j int) bool {
		return stats[i].ServerName < stats[j].ServerName
	})

	return stats
}

// printDoctorAttentionSection prints doctor's first section (FR-004): the
// same needs-attention list FR-001 computes, rendered identically to
// `mcpproxy attention`'s table rows. nil (endpoint unreachable, e.g. an
// older daemon) prints nothing — the diagnostics sections below still run.
func printDoctorAttentionSection(attention *cliclient.AttentionResponse) {
	if attention == nil {
		return
	}
	fmt.Printf("📋 Needs attention (%d)\n", attention.Count)
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	if attention.Count == 0 {
		fmt.Println("All clear")
	} else {
		for _, item := range attention.Items {
			fmt.Printf("  [%s] %s (%s)\n", item.Kind, item.Summary, item.Fix.Label)
		}
	}
	fmt.Println()
}

func outputDiagnostics(diag map[string]interface{}, info map[string]interface{}, quarantineStats []quarantineServerStats, envHint string, attention *cliclient.AttentionResponse) error {
	return outputDiagnosticsWithProfileChecks(diag, info, quarantineStats, envHint, attention, nil)
}

func outputDiagnosticsWithProfileChecks(diag map[string]interface{}, info map[string]interface{}, quarantineStats []quarantineServerStats, envHint string, attention *cliclient.AttentionResponse, profileChecks []profileCheck) error {
	return outputDoctorReport(diag, info, quarantineStats, envHint, attention, profileChecks, doctorLiveState{})
}

func outputDoctorReport(diag map[string]interface{}, info map[string]interface{}, quarantineStats []quarantineServerStats, envHint string, attention *cliclient.AttentionResponse, profileChecks []profileCheck, live doctorLiveState) error {
	// The one funnel for every doctor format: credentials (the keyed
	// web_ui_url from GET /api/v1/info, tokens in upstream error messages, the
	// admin key itself) never reach stdout. The report is made to be shared.
	diag = redactDoctorMap(diag)
	info = redactDoctorMap(info)
	envHint = redactDoctorString(envHint)
	attention = redactDoctorTyped(attention)
	profileChecks = redactDoctorTyped(profileChecks)
	quarantineStats = redactDoctorTyped(quarantineStats)
	live.ConfigError = redactDoctorString(live.ConfigError)

	switch doctorOutput {
	case "json", "yaml":
		// Combine diagnostics with info for JSON output
		combined := map[string]interface{}{
			"diagnostics": diag,
		}
		if info != nil {
			combined["info"] = info
		}
		if len(quarantineStats) > 0 {
			combined["quarantine"] = quarantineStats
		}
		if envHint != "" {
			combined["environment_warnings"] = []string{envHint}
		}
		if attention != nil {
			combined["attention"] = attention
		}
		if profileChecks != nil {
			combined["profile_checks"] = profileChecks
		}
		if live.ConfigError != "" {
			combined["config_error"] = live.ConfigError
		}
		if live.RoutingMode != "" {
			combined["routing_mode"] = live.RoutingMode
		}
		if live.AutoRouting != nil {
			combined["auto_routing"] = live.AutoRouting
		}
		if doctorOutput == "yaml" {
			formatter, err := clioutput.NewFormatter("yaml")
			if err != nil {
				return err
			}
			output, err := formatter.Format(combined)
			if err != nil {
				return fmt.Errorf("failed to format output: %w", err)
			}
			fmt.Print(output)
			return nil
		}
		output, err := json.MarshalIndent(combined, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to format output: %w", err)
		}
		fmt.Println(string(output))
	case "pretty", "": // Handle both "pretty" and empty string (default value)
		// Pretty format - parse and display diagnostics
		totalIssues := getIntField(diag, "total_issues")

		fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		fmt.Println("🔍 MCPProxy Health Check")
		fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

		// Display version information
		if info != nil {
			version := getStringField(info, "version")
			if version != "" {
				// Check for update info
				if updateInfo, ok := info["update"].(map[string]interface{}); ok {
					updateAvailable := getBoolField(updateInfo, "available")
					latestVersion := getStringField(updateInfo, "latest_version")
					releaseURL := getStringField(updateInfo, "release_url")

					if updateAvailable && latestVersion != "" {
						// Spec 079 FR-002: the same daemon-rendered delta
						// clause status prints, so the two surfaces cannot
						// word it differently. Absent from an older daemon.
						behind := ""
						if b := getStringField(updateInfo, "behind_summary"); b != "" {
							behind = ", " + b
						}
						fmt.Printf("Version: %s (update available: %s%s)\n", version, latestVersion, behind)
						if releaseURL != "" {
							fmt.Printf("Download: %s\n", releaseURL)
						}
						// Spec 079 US2 (FR-009): channel-aware guided update.
						if action := doctorUpdateActionLine(updateInfo); action != "" {
							fmt.Println(action)
						}
					} else {
						fmt.Printf("Version: %s (latest)\n", version)
					}
				} else {
					fmt.Printf("Version: %s\n", version)
				}
			}
		}
		fmt.Println()

		// Spec 109 FR-004: doctor's first section, from the same GET
		// /attention every other surface reads (FR-001/FR-003).
		printDoctorAttentionSection(attention)
		printProfileChecksSection(profileChecks)
		live.print()

		// Fix review finding: the "all clear" verdict must also require the
		// FR-001 attention list (a separate counter from `total_issues`) to
		// be empty, or a quarantined server / tool awaiting review with no
		// other diagnostics findings prints two contradicting verdicts back
		// to back — exactly what FR-004 exists to prevent.
		attentionClear := (attention == nil || attention.Count == 0) && !profileChecksWarn(profileChecks) && !live.warns()
		if totalIssues == 0 && attentionClear {
			fmt.Println("✅ All systems operational! No issues detected.")
			fmt.Println()

			// Show quarantine stats even when no other issues
			displayQuarantineStats(quarantineStats)

			// Show deprecated config warnings even when no issues
			displayDeprecatedConfigs(diag)

			// Spec 123 FR-030: stored OAuth token protection (silent when
			// no key is configured and nothing is sealed).
			displayOAuthTokenStorage(diag)

			// Spec 124 FR-035: silent unless the caps cannot hold the
			// work-session retention window.
			displayActivityRetention(diag)

			// Spec 145 FR-035: silent while remote sign-in was never used.
			displayRemoteOAuth(diag)

			// Host-environment hint (snap-docker, issue #457). Surfaced even
			// when no per-server diagnostics fired because the upstreams may
			// still be in retry — the hint preempts the next failure.
			displayEnvironmentHint(envHint)

			// Display security features status even when no issues
			fmt.Println("🔒 Security Features")
			fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			displaySecurityFeaturesStatus()
			fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			return nil
		}

		// Show issue summary. FR-004: "need attention" refers only to the
		// FR-001 attention count above; the diagnostics count below is a
		// different, separately named number.
		fmt.Printf("Diagnostics: %d findings\n", totalIssues)
		fmt.Println()

		// 1. Upstream Connection Errors
		if upstreamErrors := getArrayField(diag, "upstream_errors"); len(upstreamErrors) > 0 {
			// Sort by server name for consistent output
			sortArrayByServerName(upstreamErrors)

			fmt.Println("❌ Upstream Server Connection Errors")
			fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			for _, errItem := range upstreamErrors {
				if errMap, ok := errItem.(map[string]interface{}); ok {
					server := getStringField(errMap, "server_name")
					message := getStringField(errMap, "error_message")
					fmt.Printf("\nServer: %s\n", server)
					fmt.Printf("  Error: %s\n", message)
				}
			}
			fmt.Println()
			fmt.Println("💡 Remediation:")
			fmt.Println("  • Check server configuration in mcp_config.json")
			fmt.Println("  • View detailed logs: mcpproxy upstream logs <server-name>")
			fmt.Println("  • Restart server: mcpproxy upstream restart <server-name>")
			fmt.Println("  • Disable if not needed: mcpproxy upstream disable <server-name>")
			fmt.Println()
		}

		// 2. OAuth Required
		if oauthRequired := getArrayField(diag, "oauth_required"); len(oauthRequired) > 0 {
			// Sort by server name for consistent output
			sortArrayByServerName(oauthRequired)

			fmt.Println("🔑 OAuth Authentication Required")
			fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			for _, item := range oauthRequired {
				if oauthMap, ok := item.(map[string]interface{}); ok {
					serverName := getStringField(oauthMap, "server_name")
					message := getStringField(oauthMap, "message")
					fmt.Printf("\nServer: %s\n", serverName)
					if message != "" {
						fmt.Printf("  %s\n", message)
					} else {
						fmt.Printf("  Run: mcpproxy auth login --server=%s\n", serverName)
					}
				}
			}
			fmt.Println()
		}

		// 3. OAuth Configuration Issues
		if oauthIssues := getArrayField(diag, "oauth_issues"); len(oauthIssues) > 0 {
			// Sort by server name for consistent output
			sortArrayByServerName(oauthIssues)

			fmt.Println("🔍 OAuth Configuration Issues")
			fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			for _, issueItem := range oauthIssues {
				if issueMap, ok := issueItem.(map[string]interface{}); ok {
					serverName := getStringField(issueMap, "server_name")
					issue := getStringField(issueMap, "issue")
					errorMsg := getStringField(issueMap, "error")
					resolution := getStringField(issueMap, "resolution")
					docURL := getStringField(issueMap, "documentation_url")

					fmt.Printf("\n  Server: %s\n", serverName)
					fmt.Printf("    Issue: %s\n", issue)
					fmt.Printf("    Error: %s\n", errorMsg)
					fmt.Printf("    Impact: Server cannot authenticate until parameter is provided\n")
					fmt.Println()
					fmt.Printf("    Resolution:\n")
					fmt.Printf("      %s\n", resolution)
					if docURL != "" {
						fmt.Printf("      Documentation: %s\n", docURL)
					}
				}
			}
			fmt.Println()
		}

		// 4. Missing Secrets
		if missingSecrets := getArrayField(diag, "missing_secrets"); len(missingSecrets) > 0 {
			fmt.Println("🔐 Missing Secrets")
			fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			for _, secretItem := range missingSecrets {
				if secretMap, ok := secretItem.(map[string]interface{}); ok {
					// Use correct field names from contracts.MissingSecretInfo
					secretName := getStringField(secretMap, "secret_name")
					usedBy := getArrayField(secretMap, "used_by")

					fmt.Printf("\n  • %s\n", secretName)
					if len(usedBy) > 0 {
						fmt.Printf("    Used by: ")
						for i, server := range usedBy {
							if serverStr, ok := server.(string); ok {
								if i > 0 {
									fmt.Printf(", ")
								}
								fmt.Printf("%s", serverStr)
							}
						}
						fmt.Println()
					}
				}
			}
			fmt.Println()
			fmt.Println("💡 Remediation:")
			fmt.Println("  • Set environment variables with required secrets")
			fmt.Println("  • Update secret references in mcp_config.json")
			fmt.Println("  • Use mcpproxy secrets command to manage secrets")
			fmt.Println()
		}

		// 4. Runtime Warnings
		if runtimeWarnings := getArrayField(diag, "runtime_warnings"); len(runtimeWarnings) > 0 {
			fmt.Println("⚠️  Runtime Warnings")
			fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
			for _, warningItem := range runtimeWarnings {
				// The daemon's management Doctor emits free-text warnings as
				// plain strings (config findings, audit counters, the
				// signature-bundle freshness warnings); the legacy path emits
				// structured objects. Both render here.
				if warningText, ok := warningItem.(string); ok {
					if warningText != "" {
						fmt.Printf("  • %s\n", warningText)
					}
					continue
				}
				if warningMap, ok := warningItem.(map[string]interface{}); ok {
					message := getStringField(warningMap, "message")
					severity := getStringField(warningMap, "severity")
					title := getStringField(warningMap, "title")

					// Display title if present, otherwise just the message
					if title != "" {
						fmt.Printf("\n  • %s\n", title)
						if message != "" {
							fmt.Printf("    %s\n", message)
						}
					} else if message != "" {
						fmt.Printf("  • %s\n", message)
					}

					if severity != "" && severity != "warning" {
						fmt.Printf("    Severity: %s\n", severity)
					}
				}
			}
			fmt.Println()
			fmt.Println("💡 Remediation:")
			fmt.Println("  • Review main log: tail -f ~/.mcpproxy/logs/main.log")
			fmt.Println("  • Check server status: mcpproxy upstream list")
			fmt.Println()
		}

		// Spec 123 FR-030: stored OAuth token protection.
		displayOAuthTokenStorage(diag)
		displayActivityRetention(diag)
		displayRemoteOAuth(diag)

		// 5. Tools Pending Quarantine Approval
		displayQuarantineStats(quarantineStats)

		// Deprecated Configuration warnings
		displayDeprecatedConfigs(diag)

		// Host-environment hint (snap-docker, issue #457).
		displayEnvironmentHint(envHint)

		fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		fmt.Println()
		fmt.Println("For more details, run: mcpproxy doctor --output=json")
		fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

		// Display security features status
		fmt.Println()
		fmt.Println("🔒 Security Features")
		fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		displaySecurityFeaturesStatus()
		fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	default:
		return fmt.Errorf("unsupported output format %q for doctor (pretty, json, yaml)", doctorOutput)
	}

	return nil
}

func loadDoctorConfig() (*config.Config, error) {
	return loadCLIConfig(doctorConfigPath)
}

func createDoctorLogger(level string) (*zap.Logger, error) {
	var zapLevel zap.AtomicLevel
	switch level {
	case "trace", "debug":
		zapLevel = zap.NewAtomicLevelAt(zap.DebugLevel)
	case "info":
		zapLevel = zap.NewAtomicLevelAt(zap.InfoLevel)
	case "warn":
		zapLevel = zap.NewAtomicLevelAt(zap.WarnLevel)
	case "error":
		zapLevel = zap.NewAtomicLevelAt(zap.ErrorLevel)
	default:
		zapLevel = zap.NewAtomicLevelAt(zap.WarnLevel)
	}

	cfg := zap.Config{
		Level:            zapLevel,
		Development:      false,
		Encoding:         "console",
		EncoderConfig:    zap.NewDevelopmentEncoderConfig(),
		OutputPaths:      []string{"stderr"},
		ErrorOutputPaths: []string{"stderr"},
	}

	return cfg.Build()
}

// sortArrayByServerName sorts an array of maps by the "server_name" field alphabetically.
func sortArrayByServerName(arr []interface{}) {
	sort.Slice(arr, func(i, j int) bool {
		iMap, iOk := arr[i].(map[string]interface{})
		jMap, jOk := arr[j].(map[string]interface{})
		if !iOk || !jOk {
			return false
		}
		iName := getStringField(iMap, "server_name")
		jName := getStringField(jMap, "server_name")
		return iName < jName
	})
}

// displayDeprecatedConfigs shows deprecated configuration warnings in the doctor output.
func displayDeprecatedConfigs(diag map[string]interface{}) {
	deprecatedConfigs := getArrayField(diag, "deprecated_configs")
	if len(deprecatedConfigs) == 0 {
		return
	}

	fmt.Println("⚠️  Deprecated Configuration")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	for _, item := range deprecatedConfigs {
		if cfgMap, ok := item.(map[string]interface{}); ok {
			field := getStringField(cfgMap, "field")
			message := getStringField(cfgMap, "message")
			replacement := getStringField(cfgMap, "replacement")

			fmt.Printf("\n  • %s\n", field)
			fmt.Printf("    %s\n", message)
			if replacement != "" {
				fmt.Printf("    Suggestion: %s\n", replacement)
			}
		}
	}
	fmt.Println()
}

// displaySecurityFeaturesStatus shows the status of security features in the doctor output.
func displaySecurityFeaturesStatus() {
	// Load config to check security feature settings
	cfg, err := loadDoctorConfig()
	if err != nil {
		fmt.Println("  Unable to load configuration")
		return
	}

	// Routing Mode status (Spec 031)
	routingMode := cfg.RoutingMode
	if routingMode == "" {
		routingMode = config.RoutingModeRetrieveTools
	}
	// Labelled "configured" on purpose: this function reads the config FILE, and
	// /mcp binds its routing mode at startup — a mode saved but not yet adopted
	// (or hand-edited into the file) is not what a running daemon is serving.
	// `mcpproxy status` asks the daemon and reports the served one.
	fmt.Printf("  Routing Mode (configured): %s\n", routingMode)
	switch routingMode {
	case config.RoutingModeDirect:
		fmt.Println("    All upstream tools exposed directly via /mcp endpoint")
	case config.RoutingModeCodeExecution:
		fmt.Println("    JS orchestration via code_execution tool")
	case config.RoutingModeAuto:
		fmt.Println("    Each session gets the largest tool surface that fits context_budget_tokens")
	default:
		fmt.Println("    BM25 search via retrieve_tools + call_tool variants")
	}
	fmt.Printf("    Endpoints: /mcp/all (direct), /mcp/code (code_execution), /mcp/call (retrieve_tools)\n")
	fmt.Println("    A running daemon keeps serving the mode it started with — `mcpproxy status` reports that one")
	fmt.Println()

	// Sensitive Data Detection status
	sddConfig := cfg.SensitiveDataDetection
	if sddConfig == nil || sddConfig.IsEnabled() {
		fmt.Println("  ✓ Sensitive Data Detection: enabled (default)")

		// Show enabled categories
		if sddConfig != nil && sddConfig.Categories != nil {
			enabledCategories := []string{}
			for category, enabled := range sddConfig.Categories {
				if enabled {
					enabledCategories = append(enabledCategories, category)
				}
			}
			if len(enabledCategories) > 0 {
				sort.Strings(enabledCategories)
				fmt.Printf("    Categories: %s\n", formatCategoryList(enabledCategories))
			}
		} else {
			// Default categories when not explicitly configured
			fmt.Println("    Categories: all (cloud_credentials, api_token, private_key, ...)")
		}

		fmt.Println("    View detections: mcpproxy activity list --sensitive-data")
	} else {
		fmt.Println("  ✗ Sensitive Data Detection: disabled")
		fmt.Println("    Enable: set sensitive_data_detection.enabled = true in config")
	}
}

// formatCategoryList formats a list of categories for display, truncating if too long.
func formatCategoryList(categories []string) string {
	if len(categories) <= 4 {
		return joinStrings(categories, ", ")
	}
	return joinStrings(categories[:4], ", ") + fmt.Sprintf(", ... (%d total)", len(categories))
}

// joinStrings joins strings with a separator (simple helper).
func joinStrings(items []string, sep string) string {
	result := ""
	for i, item := range items {
		if i > 0 {
			result += sep
		}
		result += item
	}
	return result
}

// displayQuarantineStats shows tools pending quarantine approval in the doctor output.
func displayQuarantineStats(stats []quarantineServerStats) {
	if len(stats) == 0 {
		return
	}

	totalPending := 0
	totalChanged := 0
	for _, s := range stats {
		totalPending += s.PendingCount
		totalChanged += s.ChangedCount
	}

	fmt.Println("⚠️  Tools Pending Quarantine Approval")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	for _, s := range stats {
		total := s.PendingCount + s.ChangedCount
		detail := ""
		if s.PendingCount > 0 && s.ChangedCount > 0 {
			detail = fmt.Sprintf(" (%d new, %d changed)", s.PendingCount, s.ChangedCount)
		} else if s.ChangedCount > 0 {
			detail = " (changed)"
		}
		fmt.Printf("  %s: %d tool%s pending%s\n", s.ServerName, total, pluralSuffix(total), detail)
	}
	fmt.Println()

	totalTools := totalPending + totalChanged
	fmt.Printf("  Total: %d tool%s across %d server%s\n",
		totalTools, pluralSuffix(totalTools),
		len(stats), pluralSuffix(len(stats)))
	fmt.Println()
	fmt.Println("💡 Remediation:")
	fmt.Println("  • Review and approve tools in Web UI: Server Detail → Tools tab")
	fmt.Println("  • Approve via CLI: mcpproxy upstream approve <server-name>")
	fmt.Println("  • Inspect tools: mcpproxy upstream inspect <server-name>")
	fmt.Println()
}

// pluralSuffix returns "s" if count != 1, "" otherwise.
func pluralSuffix(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}

// displayActivityRetention prints the activity retention section of doctor
// (Spec 124 FR-035). It is silent when the daemon did not report the section
// (an older daemon, or a scoped caller) and when the caps hold the whole
// work-session retention window.
func displayActivityRetention(diag map[string]interface{}) {
	rep, ok := activityRetentionReport(diag)
	if !ok || !rep.Shortfall {
		return
	}
	for _, line := range activityRetentionLines(rep) {
		fmt.Println(line)
	}
	fmt.Println()
}

func activityRetentionReport(diag map[string]interface{}) (contracts.ActivityRetentionReport, bool) {
	var rep contracts.ActivityRetentionReport
	raw, ok := diag["activity_retention"]
	if !ok || raw == nil {
		return rep, false
	}
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &rep) != nil {
		return rep, false
	}
	return rep, true
}

// activityRetentionLines renders a shortfall for a terminal.
func activityRetentionLines(rep contracts.ActivityRetentionReport) []string {
	causes := map[string]string{
		"age_cap":    "the age cap removed older rows from a session that is still kept",
		"record_cap": "the record cap was reached",
		"size_cap":   "the size cap was reached",
	}
	cause := causes[rep.Cause]
	if cause == "" {
		cause = rep.Cause
	}
	lines := []string{
		"🗂  Activity Retention",
		"━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━",
		fmt.Sprintf("  ⚠️  Work sessions are meant to be kept whole for %d days, but %s.", rep.WindowDays, cause),
		"     A session inside the window lost rows; its counts are still exact.",
	}
	if rep.OldestCompleteSessionAt != nil {
		lines = append(lines, "     Oldest complete session started at "+rep.OldestCompleteSessionAt.Local().Format("2006-01-02 15:04")+".")
	}
	if len(rep.Raise) > 0 {
		lines = append(lines, "     To keep the whole window, raise: "+strings.Join(rep.Raise, ", ")+".")
	}
	return lines
}

// displayRemoteOAuth prints the remote sign-in section of doctor (Spec 145
// FR-035). The daemon leaves the section out while remote mode is off and was
// never used, and for scoped callers; then nothing is printed. Warnings that
// need action are also in runtime_warnings, so this section repeats only the
// informational ones beside the status.
func displayRemoteOAuth(diag map[string]interface{}) {
	rep, ok := remoteOAuthReport(diag)
	if !ok {
		return
	}
	for _, line := range remoteOAuthLines(rep) {
		fmt.Println(line)
	}
	fmt.Println()
}

func remoteOAuthReport(diag map[string]interface{}) (contracts.RemoteOAuthReport, bool) {
	var rep contracts.RemoteOAuthReport
	raw, ok := diag["remote_oauth"]
	if !ok || raw == nil {
		return rep, false
	}
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &rep) != nil {
		return rep, false
	}
	return rep, true
}

// remoteOAuthLines renders the remote sign-in section for a terminal.
func remoteOAuthLines(rep contracts.RemoteOAuthReport) []string {
	lines := []string{
		"🌐 Remote Sign-in (tunnel)",
		"━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━",
	}
	switch {
	case rep.Enabled:
		lines = append(lines, "  Remote mode: on, public address "+rep.PublicOrigin)
	case rep.MarkerPresent:
		lines = append(lines,
			"  Remote mode: off. Tunnel requests get 404 until you run:",
			"     mcpproxy oauth remote reset")
	default:
		lines = append(lines, "  Remote mode: off")
	}
	if !rep.Enabled && rep.PublicOrigin != "" {
		lines = append(lines, "  Configured public address: "+rep.PublicOrigin)
	}
	lines = append(lines, fmt.Sprintf("  Remote clients: %d · active sign-ins: %d · pending requests: %d",
		rep.RemoteClients, rep.ActiveLogins, rep.PendingRequests))
	if len(rep.AllowRemoteProfiles) > 0 {
		lines = append(lines, "  Profiles open to remote clients: "+strings.Join(rep.AllowRemoteProfiles, ", "))
	}
	classified, refused := 0, 0
	for _, n := range rep.ClassifiedLast24h {
		classified += n
	}
	for _, n := range rep.RefusedLast24h {
		refused += n
	}
	if classified > 0 || refused > 0 {
		lines = append(lines, fmt.Sprintf("  Last 24 hours: %d remote requests, %d refused", classified, refused))
		// FR-035: the counts by the signal that classified them.
		if by := countsLine(rep.ClassifiedLast24h); by != "" {
			lines = append(lines, "     classified by: "+by)
		}
		if by := countsLine(rep.RefusedLast24h); by != "" {
			lines = append(lines, "     refused (reason/signal): "+by)
		}
	}
	for _, w := range rep.Warnings {
		if w.Informational {
			lines = append(lines, "  ℹ️  "+w.Message)
		} else {
			lines = append(lines, "  ⚠️  "+w.Message)
		}
	}
	return lines
}

// countsLine renders a count map as "key n, key n" in key order, skipping zeros.
func countsLine(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k, n := range m {
		if n > 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}
