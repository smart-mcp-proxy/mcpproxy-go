package main

// @title MCPProxy API
// @version 1.0
// @description MCPProxy REST API for managing MCP servers, tools, and diagnostics
// @description
// @description MCPProxy is a smart proxy for AI agents using the Model Context Protocol (MCP).
// @description It provides intelligent tool discovery, massive token savings, and built-in security quarantine.
//
// @contact.name MCPProxy Support
// @contact.url https://github.com/smart-mcp-proxy/mcpproxy-go
//
// @license.name MIT
// @license.url https://opensource.org/licenses/MIT
//
// @securityDefinitions.apikey ApiKeyAuth
// @in header
// @name X-API-Key
// @description API key authentication. Provide your API key in the X-API-Key header.
//
// @securityDefinitions.apikey ApiKeyQuery
// @in query
// @name apikey
// @description API key authentication via query parameter. Use ?apikey=your-key

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/spf13/cobra"
	bbolterrors "go.etcd.io/bbolt/errors"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/branding"
	clioutput "github.com/smart-mcp-proxy/mcpproxy-go/internal/cli/output"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/experiments"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpapi"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/redirectionguard"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/registries"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
	_ "github.com/smart-mcp-proxy/mcpproxy-go/oas" // Import generated swagger docs
)

var (
	configFile             string
	dataDir                string
	listen                 string
	trayEndpoint           string
	enableSocket           bool
	logLevel               string
	debugSearch            bool
	toolResponseLimit      int
	toolResponseMode       string
	directToolResponseMode string
	logToFile              bool
	logDir                 string

	// Security flags
	requireMCPAuth           bool
	readOnlyMode             bool
	disableManagement        bool
	allowServerAdd           bool
	allowServerRemove        bool
	enablePrompts            bool
	aggregateUpstreamPrompts bool

	// Output formatting flags (global)
	globalOutputFormat string
	globalJSONOutput   bool

	version = "v0.1.0" // This will be injected by -ldflags during build
)

const (
	defaultLogLevel = "info"
)

// maskAPIKey returns a masked version of the API key showing only first and last 4 characters
func maskAPIKey(apiKey string) string {
	if len(apiKey) <= 8 {
		return "****"
	}
	return apiKey[:4] + "****" + apiKey[len(apiKey)-4:]
}

// globalOutputFlagUsage is the help text of the root persistent -o/--output flag.
// It points at `activity export --format`, whose local --output shadows this flag
// (Spec 109 C6).
const globalOutputFlagUsage = "Output format: table, json, yaml (terminal rendering; activity export uses --format for its file format)"

func main() {
	// Set up registries initialization callback to avoid circular imports
	config.SetRegistriesInitCallback(registries.SetRegistriesFromConfig)

	rootCmd := newRootCmd()

	if code := executeRoot(rootCmd, os.Stderr); code != ExitCodeSuccess {
		os.Exit(code)
	}
}

// newRootCmd assembles the full command tree. It is a function (not inline in
// main) so tests can walk the real tree, e.g. the docs command smoke test.
func newRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "mcpproxy",
		Short: "Smart MCP Proxy - Intelligent tool discovery and proxying for Model Context Protocol servers",
		// Long is shown in `mcpproxy --help`. It carries the project links
		// (discussion #948) so the way back to the homepage/repo/docs is always
		// one --help away, no matter how the binary was installed.
		Long: "Smart MCP Proxy - Intelligent tool discovery and proxying for Model Context Protocol servers.\n\n" +
			"Homepage: " + branding.Homepage + "\n" +
			"GitHub:   " + branding.Repo + "\n" +
			"Docs:     " + branding.Docs,
		Version: version,
	}
	rootCmd.SetVersionTemplate(versionLine())

	// Add global flags
	registerRootPathFlags(rootCmd)
	rootCmd.PersistentFlags().StringVar(&logLevel, "log-level", "", "Log level (trace, debug, info, warn, error) - defaults: server=info, other commands=warn")
	rootCmd.PersistentFlags().BoolVar(&logToFile, "log-to-file", false, "Enable logging to file in standard OS location (default: console only)")
	rootCmd.PersistentFlags().StringVar(&logDir, "log-dir", "", "Custom log directory path (overrides standard OS location)")

	// Output formatting flags (global)
	rootCmd.PersistentFlags().StringVarP(&globalOutputFormat, "output", "o", "", globalOutputFlagUsage)
	rootCmd.PersistentFlags().BoolVar(&globalJSONOutput, "json", false, "Shorthand for -o json")
	rootCmd.MarkFlagsMutuallyExclusive("output", "json")

	// Add server command
	serverCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the MCP proxy server",
		Long:  "Start the MCP proxy server to handle connections and proxy tool calls",
		RunE:  runServer,
	}

	// Add server-specific flags
	serverCmd.Flags().StringVarP(&listen, "listen", "l", "", "Listen address for HTTP mode (host:port). Pass \"\" or \":0\" for native stdio transport")
	serverCmd.Flags().String("policy-file", "", "Policy document (Spec 149, mcpproxy.policy/v1). Default: policy.yaml beside the config file")
	serverCmd.Flags().StringVar(&trayEndpoint, "tray-endpoint", "", "Tray endpoint override (unix:///path/socket.sock or npipe:////./pipe/name). Default: auto-detect from data-dir")
	serverCmd.Flags().BoolVar(&enableSocket, "enable-socket", true, "Enable Unix socket/named pipe for local IPC (default: true)")
	serverCmd.Flags().BoolVar(&debugSearch, "debug-search", false, "Enable debug search tool for search relevancy debugging")
	serverCmd.Flags().IntVar(&toolResponseLimit, "tool-response-limit", 0, "Tool response limit in characters (0 = disabled, default: 20000 from config)")
	serverCmd.Flags().StringVar(&toolResponseMode, "tool-response-mode", "", "retrieve_tools serialization mode: full (default) or compact (Spec 085)")
	serverCmd.Flags().StringVar(&directToolResponseMode, "direct-tool-response-mode", "", "direct-surface serialization mode: full (default) or deferred (Spec 102)")
	serverCmd.Flags().BoolVar(&requireMCPAuth, "require-mcp-auth", false, "Require authentication on /mcp endpoint (agent tokens or API key)")
	serverCmd.Flags().BoolVar(&readOnlyMode, "read-only", false, "Enable read-only mode")
	serverCmd.Flags().BoolVar(&disableManagement, "disable-management", false, "Disable management features")
	serverCmd.Flags().BoolVar(&allowServerAdd, "allow-server-add", true, "Allow adding new servers")
	serverCmd.Flags().BoolVar(&allowServerRemove, "allow-server-remove", true, "Allow removing existing servers")
	serverCmd.Flags().BoolVar(&enablePrompts, "enable-prompts", true, "Enable prompts for user input")
	serverCmd.Flags().BoolVar(&aggregateUpstreamPrompts, "aggregate-upstream-prompts", false, "Aggregate upstream servers' MCP prompts into mcpproxy's prompt list (opt-in)")

	// Add search-servers command
	searchCmd := createSearchServersCommand()

	// Add tools command
	toolsCmd := GetToolsCommand()

	// Add call command
	callCmd := GetCallCommand()

	// Add code command
	codeCmd := GetCodeCommand()

	// Add auth command
	authCmd := GetAuthCommand()

	// Add secrets command
	secretsCmd := GetSecretsCommand()

	// Add trust-cert command
	trustCertCmd := GetTrustCertCommand()

	// Add upstream command
	upstreamCmd := GetUpstreamCommand()

	// Add doctor command
	doctorCmd := GetDoctorCommand()

	// Add activity command
	activityCmd := GetActivityCommand()

	// Add TUI command
	tuiCmd := GetTUICommand()

	// Add status command
	statusCmd := GetStatusCommand()

	// Add attention command (Spec 109 FR-001/FR-003)
	attentionCmd := GetAttentionCommand()

	// Add token command (Spec 028: Agent tokens)
	tokenCmd := GetTokenCommand()

	// Add telemetry command (Spec 036)
	telemetryCmd := GetTelemetryCommand()

	// Add feedback command (Spec 036)
	feedbackCmd := GetFeedbackCommand()

	// Add security command (Spec 039: Security scanner plugins)
	securityCmd := GetSecurityCommand()
	reviewCmd := GetReviewCommand()

	// Add connect/disconnect commands
	connectCmd := GetConnectCommand()
	clientCmd := GetClientCommand()
	profileCmd := GetProfileCommand()
	accessCmd := GetAccessCommand()
	disconnectCmd := GetDisconnectCommand()

	// Add commands to root
	rootCmd.AddCommand(serverCmd)
	rootCmd.AddCommand(newSandboxExecCommand())
	rootCmd.AddCommand(searchCmd)
	rootCmd.AddCommand(GetRegistryCommand())
	rootCmd.AddCommand(GetCatalogCommand())
	rootCmd.AddCommand(toolsCmd)
	rootCmd.AddCommand(callCmd)
	rootCmd.AddCommand(codeCmd)
	rootCmd.AddCommand(authCmd)
	rootCmd.AddCommand(secretsCmd)
	rootCmd.AddCommand(trustCertCmd)
	rootCmd.AddCommand(upstreamCmd)
	rootCmd.AddCommand(doctorCmd)
	rootCmd.AddCommand(activityCmd)
	rootCmd.AddCommand(tuiCmd)
	rootCmd.AddCommand(statusCmd)
	rootCmd.AddCommand(attentionCmd)
	rootCmd.AddCommand(GetSkillsCommand()) // Spec 125: skills over MCP (administrator view)
	rootCmd.AddCommand(tokenCmd)
	rootCmd.AddCommand(telemetryCmd)
	rootCmd.AddCommand(dbCmd)
	rootCmd.AddCommand(feedbackCmd)
	rootCmd.AddCommand(securityCmd)
	rootCmd.AddCommand(reviewCmd)
	rootCmd.AddCommand(connectCmd)
	rootCmd.AddCommand(agentInstructionsCmd)
	rootCmd.AddCommand(clientCmd)
	rootCmd.AddCommand(profileCmd)
	rootCmd.AddCommand(accessCmd)
	rootCmd.AddCommand(policyCmd) // Spec 149: policy document (validate, migrate --dry-run)
	rootCmd.AddCommand(disconnectCmd)
	rootCmd.AddCommand(GetVersionCommand())
	rootCmd.AddCommand(GetUpdateCommand())
	rootCmd.AddCommand(GetStdioCommand()) // Spec 141: stdio bridge to the running core
	rootCmd.AddCommand(GetOAuthCommand()) // Spec 145: remote-mode reset

	// Server-edition-only commands (e.g. `credential`). No-op in personal edition.
	registerServerEditionCommands(rootCmd)
	registerQADebugCommands(rootCmd)

	// --system (packaged Linux service) resolves to --config/--data-dir after
	// flag parsing; SetupHelpJSON below wraps this hook.
	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		// `stdio` resolves --system to paths itself, read-only, so --wait
		// governs it and no message echoes the command line (Spec 141 FR-002).
		if cmd.Name() == "stdio" && cmd.HasParent() && !cmd.Parent().HasParent() {
			return nil
		}
		return applySystemFlag(cmd)
	}

	// Setup --help-json for machine-readable help discovery
	// This must be called AFTER all commands are added
	clioutput.SetupHelpJSON(rootCmd)

	// Default to server command for backward compatibility
	rootCmd.RunE = runServer

	watchStdioFlagValues(rootCmd)

	return rootCmd
}

// executeRoot runs the command tree and reports a failure exactly once. Cobra
// prints "Error: <err>" itself unless SilenceErrors is set, and main() used to
// print it again, so every RunE error (including the connect binding-guard
// "Fixes:" list) appeared twice. Errors are silenced in cobra and written here
// once; usage output on flag errors is unchanged (SilenceUsage is untouched).
func executeRoot(root *cobra.Command, stderr io.Writer) int {
	root.SilenceErrors = true
	// rootRan tells a failure of the root command itself (serve, where
	// "stdio" was only a flag value) from one where Cobra selected nothing.
	rootRan := false
	if run := root.RunE; run != nil {
		root.RunE = func(c *cobra.Command, args []string) error {
			rootRan = true
			return run(c, args)
		}
	}
	// A stdio invocation never prints usage on an error (FR-019), even when
	// Cobra fails at the root before it selected the command: Cobra writes
	// a line (an empty one too) for any usage text, so it is silenced here.
	// Help still prints its listing (no error).
	usageSilenced := false
	if stdioSelected(root, rootArgs(root)) && !root.SilenceUsage {
		root.SilenceUsage, usageSilenced = true, true
	}
	cmd, err := root.ExecuteC()
	if err == nil {
		return ExitCodeSuccess
	}
	// Spec 141 FR-015/FR-019: `stdio` wrote its own line through its bounded
	// sink; any other error of a stdio invocation (flag groups, root hooks)
	// gets the fixed, value-free line, since the rejected text may hold the
	// credential.
	var silent *silentExitError
	if errors.As(err, &silent) {
		return silent.code
	}
	if cmd != nil && cmd.Name() == "stdio" && cmd.HasParent() && !cmd.Parent().HasParent() {
		return stdioRootError()
	}
	// Cobra did not select stdio (e.g. an unknown root flag took "stdio" as
	// its value, leaving the root or another command): a stdio invocation
	// still gets only the fixed line, since the rejected text may hold the
	// credential.
	if (cmd != root || !rootRan) && stdioSelected(root, rootArgs(root)) {
		return stdioRootError()
	}
	fmt.Fprintf(stderr, "Error: %v\n", err)
	// A failure of the root command itself, where "stdio" was only a flag
	// value, keeps the usage Cobra would have printed.
	if usageSilenced && cmd == root && rootRan {
		fmt.Fprintln(stderr, cmd.UsageString())
	}
	// Cobra appends this hint itself only when it prints the error.
	if strings.HasPrefix(err.Error(), "unknown command") {
		fmt.Fprintf(stderr, "Run '%s --help' for usage.\n", root.CommandPath())
	}
	return classifyError(err)
}

func createSearchServersCommand() *cobra.Command {
	var registryFlag, searchFlag, tagFlag string
	var listRegistries bool
	var limitFlag int
	var outputFormat string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "search-servers",
		Short: "Search MCP registries for available servers with repository detection",
		Long: `Search known MCP registries for available servers that can be added as upstreams.
This tool queries embedded registries to discover MCP servers and includes automatic
npm/PyPI package detection to enhance results with install commands.
Results can be directly used with the 'upstream_servers add' command.

Examples:
  # List all known registries
  mcpproxy search-servers --list-registries

  # Search for weather-related servers in the Smithery registry (limit 10 results)
  mcpproxy search-servers --registry smithery --search weather --limit 10

  # Search for servers tagged as "finance" in the Pulse registry
  mcpproxy search-servers --registry pulse --tag finance

  # Output as JSON
  mcpproxy search-servers --registry smithery --search weather -o json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Setup logger for search command (non-server command = WARN level by default)
			cmdLogLevel, _ := cmd.Flags().GetString("log-level")
			cmdLogToFile, _ := cmd.Flags().GetBool("log-to-file")
			cmdLogDir, _ := cmd.Flags().GetString("log-dir")

			logger, err := logs.SetupCommandLogger(false, cmdLogLevel, cmdLogToFile, cmdLogDir)
			if err != nil {
				return fmt.Errorf("failed to setup logger: %w", err)
			}
			defer func() {
				_ = logger.Sync()
			}()

			// Resolve output format
			format := clioutput.ResolveFormat(outputFormat, jsonOutput)
			formatter, err := clioutput.NewFormatter(format)
			if err != nil {
				return err
			}

			if listRegistries {
				listAllRegistriesFormatted(logger, formatter)
				return nil
			}

			if registryFlag == "" {
				return fmt.Errorf("--registry is required (use --list-registries to see available options)")
			}

			ctx := context.Background()

			// Create config to check if repository guessing is enabled. The
			// global -c/--config/--system choose the file; defaults otherwise.
			cfg, err := config.LoadFromFile(resolveCLIConfigPath(""))
			if err != nil {
				// Use default config if loading fails
				cfg = config.DefaultConfig()
			}

			// Initialize registries from config
			registries.SetRegistriesFromConfig(cfg)

			// Create experiments guesser if repository checking is enabled
			var guesser *experiments.Guesser
			if cfg.CheckServerRepo {
				// Use the proper logger instead of no-op
				guesser = experiments.NewGuesser(nil, logger)
			}

			logger.Info("Searching servers",
				zap.String("registry", registryFlag),
				zap.String("search", searchFlag),
				zap.String("tag", tagFlag),
				zap.Int("limit", limitFlag))

			servers, err := registries.SearchServers(ctx, registryFlag, tagFlag, searchFlag, limitFlag, guesser)
			if err != nil {
				logger.Error("Search failed", zap.Error(err))
				return fmt.Errorf("search failed: %w", err)
			}

			logger.Info("Search completed", zap.Int("results_count", len(servers)))

			// Format output based on format flag
			if format == "table" {
				// Build table output
				headers := []string{"NAME", "DESCRIPTION", "INSTALL CMD"}
				var rows [][]string
				for _, s := range servers {
					// Truncate description for table display
					desc := s.Description
					if len(desc) > 50 {
						desc = desc[:47] + "..."
					}
					installCmd := s.InstallCmd
					if installCmd == "" && s.RepositoryInfo != nil && s.RepositoryInfo.NPM != nil && s.RepositoryInfo.NPM.InstallCmd != "" {
						installCmd = s.RepositoryInfo.NPM.InstallCmd
					}
					if installCmd == "" {
						installCmd = "-"
					}
					rows = append(rows, []string{s.Name, desc, installCmd})
				}
				out, err := formatter.FormatTable(headers, rows)
				if err != nil {
					return fmt.Errorf("failed to format results: %w", err)
				}
				fmt.Print(out)
				fmt.Printf("\nFound %d servers\n", len(servers))
			} else {
				// JSON or YAML output
				out, err := formatter.Format(servers)
				if err != nil {
					return fmt.Errorf("failed to format results: %w", err)
				}
				fmt.Println(out)
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&registryFlag, "registry", "r", "", "Registry ID or name to search (exact match)")
	cmd.Flags().StringVarP(&searchFlag, "search", "s", "", "Search term for server name/description")
	cmd.Flags().StringVarP(&tagFlag, "tag", "t", "", "Filter servers by tag/category")
	cmd.Flags().IntVarP(&limitFlag, "limit", "l", 10, "Maximum number of results to return (default: 10, max: 50)")
	cmd.Flags().BoolVar(&listRegistries, "list-registries", false, "List all known registries")
	cmd.Flags().StringVarP(&outputFormat, "output", "o", "", "Output format: table, json, yaml (default: table)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON (shorthand for -o json)")

	return cmd
}

func listAllRegistriesFormatted(logger *zap.Logger, formatter clioutput.OutputFormatter) {
	// Load config (global -c/--config/--system, else defaults) and initialize registries
	cfg, err := config.LoadFromFile(resolveCLIConfigPath(""))
	if err != nil {
		// Use default config if loading fails
		cfg = config.DefaultConfig()
	}

	logger.Info("Loading registries configuration")

	// Initialize registries from config
	registries.SetRegistriesFromConfig(cfg)

	registryList := registries.ListRegistries()

	logger.Info("Found registries", zap.Int("count", len(registryList)))

	// Check if we have a table formatter (for table output)
	if _, isTable := formatter.(*clioutput.TableFormatter); isTable {
		// Format as table
		headers := []string{"ID", "NAME", "DESCRIPTION"}
		var rows [][]string
		for i := range registryList {
			reg := &registryList[i]
			rows = append(rows, []string{reg.ID, reg.Name, reg.Description})
		}
		out, err := formatter.FormatTable(headers, rows)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error formatting output: %v\n", err)
			return
		}
		fmt.Print(out)
		fmt.Printf("\nUse --registry <ID> to search a specific registry\n")
	} else {
		// JSON or YAML output
		out, err := formatter.Format(registryList)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error formatting output: %v\n", err)
			return
		}
		fmt.Println(out)
	}
}

func runServer(cmd *cobra.Command, _ []string) error {
	// Get flag values from command (handles both global and local flags)
	cmdLogLevel, _ := cmd.Flags().GetString("log-level")
	cmdLogToFile, _ := cmd.Flags().GetBool("log-to-file")

	// Load configuration first to get logging settings
	cfg, saver, err := loadConfig(cmd)
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	applyServeLoggingFlags(cmd, cfg)

	// Setup logger with new logging system
	logger, err := logs.SetupLogger(cfg.Logging)
	if err != nil {
		return fmt.Errorf("failed to setup logger: %w", err)
	}
	defer func() {
		_ = logger.Sync()
	}()

	// Spec 107 FR-035: the loader has no logger, so the removed-key /
	// deprecated-key findings it recorded are emitted here, once, now that
	// one exists (server build only; the personal build records none).
	config.LogLoadDiagnostics(cfg, logger)

	// Log startup information including log directory info
	logDirInfo, err := logs.GetLogDirInfo()
	if err != nil {
		logger.Warn("Failed to get log directory info", zap.Error(err))
	} else {
		logger.Info("Log directory configured",
			zap.String("path", logDirInfo.Path),
			zap.String("os", logDirInfo.OS),
			zap.String("standard", logDirInfo.Standard))
	}

	logger.Info("Starting mcpproxy",
		zap.String("version", version),
		zap.String("edition", Edition),
		zap.String("log_level", cmdLogLevel),
		zap.Bool("log_to_file", cmdLogToFile))

	// #1844: warn once when this process inherited the Windows RedirectionGuard
	// mitigation (e.g. started by an Inno Setup 6.7.0-6.7.3 postinstall entry).
	// No-op off Windows.
	if msg, ok := redirectionguard.Check(); ok {
		logger.Warn(msg)
	}

	// MCP-2751: when launched from a macOS GUI/launchd context (Launchpad, the
	// SMAppService login item, or the tray spawning the core), the process
	// inherits a launchd-minimal environment and never sources the user's
	// login shell — so it lacks Homebrew/Docker PATH entries and exported vars
	// like DOCKER_HOST. Hydrate a curated allow-list (PATH + DOCKER_*/proxy/
	// tool-home) once, before any manager reads os.Environ(), so every spawn
	// path (docker, stdio servers, uvx/npx, ResolveDockerPath,
	// secureenv.BuildSecureEnvironment) inherits a correct environment with no
	// call-site changes. No-op on terminal launches and non-macOS.
	shellwrap.HydrateFromLoginShell(logger)

	// Pass edition and version to internal packages
	httpapi.SetEdition(Edition)
	server.SetMCPServerVersion(version)
	// Spec 042: surface header for outbound CLI HTTP requests.
	cliclient.SetClientVersion(version)
	// Issue #566: registries (e.g. Pulse) require a versioned User-Agent.
	registries.SetVersion(version)

	applyServeRuntimeFlags(cmd, cfg)

	logger.Info("Configuration loaded",
		zap.String("data_dir", cfg.DataDir),
		zap.Strings("process_overrides", config.ProcessOverrideFields()),
		zap.Int("servers_count", len(cfg.Servers)),
		zap.Bool("require_mcp_auth", cfg.RequireMCPAuth),
		zap.Bool("read_only_mode", cfg.ReadOnlyMode),
		zap.Bool("disable_management", cfg.DisableManagement),
		zap.Bool("allow_server_add", cfg.AllowServerAdd),
		zap.Bool("allow_server_remove", cfg.AllowServerRemove),
		zap.Bool("enable_prompts", cfg.EnablePrompts))

	// Ensure API key is configured
	apiKey, wasGenerated, source, keyErr := cfg.EnsureAPIKey()
	if keyErr != nil {
		// Both MCPPROXY_API_KEY and MCPPROXY_API_KEY_FILE are set, or the file
		// cannot be used. Stop here: generating and saving a key instead would
		// replace the credential the operator meant to run with.
		return keyErr
	}
	// SECURITY: API key is always required - empty keys are never allowed
	if apiKey == "" {
		return fmt.Errorf("API key is required but could not be generated")
	}

	if wasGenerated {
		// Save the auto-generated key to config file for persistence, then
		// report it. SEC-01: the raw key goes to the human sink only - see
		// announceGeneratedAPIKey.
		saver.setGeneratedAPIKey(apiKey)
		configPathToSave := saver.path
		saveErr := saver.save(cfg, configPathToSave)

		announceGeneratedAPIKey(logger, os.Stderr, stderrIsTerminal(), generatedAPIKeyInfo{
			APIKey:     apiKey,
			Listen:     cfg.Listen,
			Source:     source.String(),
			ConfigPath: configPathToSave,
			SaveErr:    saveErr,
		})
	} else {
		// Mask API key when it comes from environment or config file
		maskedKey := maskAPIKey(apiKey)
		logger.Info("API key authentication enabled",
			zap.String("source", source.String()),
			zap.String("api_key_prefix", maskedKey))
	}

	// Create server with the config path that was actually loaded
	actualConfigPath := saver.path
	// Spec 107 T109: construct the audit sink before the server so a bad
	// audit_log configuration fails startup with exit code 4 (classifyError,
	// below) rather than silently running without attribution. Transport is
	// derived exactly as internal/server.Server.Start does (Listen empty or
	// ":0" means the native stdio MCP transport, where stdout carries
	// JSON-RPC and can never double as a log sink - FR-014).
	transport := config.TransportHTTP
	if cfg.Listen == "" || cfg.Listen == ":0" {
		transport = config.TransportStdio
	}
	resolvedAudit, auditWarning, err := config.EffectiveAuditLog(cfg, transport)
	if err != nil {
		recordStartupOutcome(cfg, actualConfigPath, classifyStartupError(err), saver.save)
		return err
	}
	if auditWarning != "" {
		logger.Warn(auditWarning)
	}

	var auditSink audit.Sink
	if resolvedAudit.Enabled {
		if resolvedAudit.Path != "" {
			auditSink, err = audit.NewFileSink(
				resolvedAudit.Path,
				resolvedAudit.MaxSizeMB,
				resolvedAudit.MaxBackups,
				resolvedAudit.MaxAgeDays,
				resolvedAudit.Compress,
				audit.WithFailureLogger(func(werr error) {
					logger.Warn("audit_log write failed", zap.Error(werr))
				}),
			)
			if err != nil {
				startupErr := config.NewStartupError(config.ExitCodeAuditLogError,
					fmt.Sprintf("audit_log.path %q cannot be opened for append: %v", resolvedAudit.Path, err))
				recordStartupOutcome(cfg, actualConfigPath, classifyStartupError(startupErr), saver.save)
				return startupErr
			}
		} else if resolvedAudit.Stdout {
			auditSink = audit.NewStdoutSink(os.Stdout,
				audit.WithFailureLogger(func(werr error) {
					logger.Warn("audit_log write failed", zap.Error(werr))
				}),
			)
		}
	}
	if auditSink != nil {
		defer func() { _ = auditSink.Close() }()
	}

	// Spec 042: print the one-time first-run telemetry notice on stderr (if
	// the user has not already seen it). Persist the flag so we never nag
	// twice. This runs BEFORE the runtime exists (#1592): there is no config
	// commit yet, so the direct save cannot race one, and the runtime is built
	// from a cfg that already carries notice_shown.
	if telemetry.MaybePrintFirstRunNotice(cfg, os.Stderr) {
		_ = saver.save(cfg, actualConfigPath)
	}

	srv, err := server.NewServerWithConfigPath(cfg, actualConfigPath, logger, server.WithAuditSink(auditSink))
	if err != nil {
		// Spec 042: classify the failure into a startup outcome enum.
		recordStartupOutcome(cfg, actualConfigPath, classifyStartupError(err), saver.save)
		return fmt.Errorf("failed to create server: %w", err)
	}

	// Setup signal handling for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Spec 024: Track received signal for activity logging
	var receivedSignal atomic.Value
	receivedSignal.Store("")

	// Setup signal handling for graceful shutdown with force quit on a further
	// signal and a hard deadline so a wedged shutdown cannot make the daemon
	// unkillable. See runSignalHandler in signal_handler.go.
	//
	// This starts BEFORE the log line below on purpose: signal.Notify is
	// already registered, so from here until something reads sigChan the
	// runtime is swallowing SIGINT/SIGTERM into a one-slot buffer. A log write
	// can block (a full disk, a stalled pipe to the tray), and a daemon that
	// cannot be killed while it is logging is the bug this handler exists to
	// prevent.
	go runSignalHandler(signalHandlerDeps{
		sigChan: sigChan,
		cancel:  cancel,
		// Spec 024: Store signal for activity logging.
		onSignal: func(sig os.Signal) { receivedSignal.Store(sig.String()) },
		exit:     os.Exit,
		logger:   logger,
	})
	logger.Info("Signal handler goroutine starting - waiting for SIGINT or SIGTERM")
	_ = logger.Sync()

	// Start the server
	logger.Info("Starting mcpproxy server")
	if err := srv.StartServer(ctx); err != nil {
		// Spec 042: classify the failure into a startup outcome enum.
		recordStartupOutcomeLive(srv, classifyStartupError(err))
		return fmt.Errorf("failed to start server: %w", err)
	}
	// Spec 042: clean start.
	recordStartupOutcomeLive(srv, "success")

	// Wait for context cancellation (signal) or a fatal serve failure
	select {
	case <-ctx.Done():
		logger.Info("Shutting down server")
		// Spec 024: Set shutdown info for activity logging
		srv.SetShutdownInfo("signal", receivedSignal.Load().(string))
		// Use Shutdown() instead of StopServer() to ensure proper container cleanup
		// Shutdown() calls runtime.Close() which triggers ShutdownAll() for Docker cleanup
		if err := srv.Shutdown(); err != nil {
			logger.Error("Error shutting down server", zap.Error(err))
		}
		return nil
	case err := <-srv.ServeErr():
		// The async StartServer goroutine hit a fatal error (e.g. the listen
		// port is already in use). Exit instead of lingering with no
		// listeners so the tray sees the documented exit code (2 for port
		// conflicts) and can react via its state machine.
		logger.Error("Server failed, shutting down", zap.Error(err))
		// Spec 042: overwrite the optimistic "success" outcome recorded above.
		recordStartupOutcomeLive(srv, classifyStartupError(err))
		srv.SetShutdownInfo("error", "")
		if shutdownErr := srv.Shutdown(); shutdownErr != nil {
			logger.Error("Error shutting down server", zap.Error(shutdownErr))
		}
		return fmt.Errorf("server failed: %w", err)
	}
}

// serveConfigSaver persists the config during `serve` without leaking the
// process-only overrides that loadConfig and runServer layer onto the in-memory
// config: CLI flags (--listen, --tray-endpoint, --enable-socket,
// --tool-response-*, --log-level, --read-only, ...) and MCPPROXY_* env values.
// An override applies to that one process only; persisting it would make the
// next unflagged start — or the tray-launched core — inherit a one-off choice
// (`--listen :0` used to write `"listen": ":0"` into the file, after which the
// core silently booted in stdio mode).
//
// The three `serve` saves (auto-generated API key, first-run telemetry notice,
// startup outcome) own exactly two things: the generated key and the telemetry
// state. Everything else is written back from the config FILE as it is at save
// time, so a save that fires late (the fatal-serve-error path can run hours
// after startup) never resurrects a startup-era server list over changes the
// runtime persisted in the meantime.
type serveConfigSaver struct {
	// path is the config file loadConfig actually read (or created): the
	// destination of every serve save and the runtime's config path.
	path string
	// fileCfg is the file as read at startup (see readConfigFile), the base
	// only when the file can no longer be read at save time.
	fileCfg config.Config
	// generatedAPIKey is set only when serve generated the key itself. It
	// fills an empty api_key; a key rotated through the API since is kept.
	generatedAPIKey string
}

// newServeConfigSaver snapshots the file at path; when it cannot be read
// (e.g. --config=/dev/null) the loaded cfg — taken before any flag override,
// Logging copied because runServer mutates it in place — stands in.
func newServeConfigSaver(cfg *config.Config, path string) *serveConfigSaver {
	s := &serveConfigSaver{path: path}
	if fileCfg, err := readConfigFile(path); err == nil {
		s.fileCfg = *fileCfg
		return s
	}
	s.fileCfg = *cfg
	if cfg.Logging != nil {
		logging := *cfg.Logging
		s.fileCfg.Logging = &logging
	}
	return s
}

// setGeneratedAPIKey marks key as generated by this process so save persists it.
func (s *serveConfigSaver) setGeneratedAPIKey(key string) {
	s.generatedAPIKey = key
}

// save writes the current file contents plus the fields `serve` owns: the
// API key it generated (only into an empty api_key) and cfg.Telemetry
// (last_startup_outcome, first-run notice flag).
func (s *serveConfigSaver) save(cfg *config.Config, path string) error {
	persisted := s.fileCfg
	if onDisk, err := readConfigFile(path); err == nil {
		persisted = *onDisk
	}
	if persisted.APIKey == "" {
		persisted.APIKey = s.generatedAPIKey
	}
	persisted.Telemetry = cfg.Telemetry
	return config.SaveConfig(&persisted, path)
}

// readConfigFile is the side-effect-free read the saver merges into.
// config.LoadFromFile is NOT a read: it applies MCPPROXY_* env overrides,
// copies MCPPROXY_API_KEY into api_key via Validate, creates data_dir and
// replaces the process-global registry list — none of which a save may do.
func readConfigFile(path string) (*config.Config, error) {
	return config.DecodeConfigFile(path)
}

// implicitDataDirConfigPath is the config file `serve` uses when no --config was
// given but a data directory was: <data-dir>/mcp_config.json when it exists, and
// on a first run (no config in the data dir or in the legacy discovery
// locations) the same path so the default config is seeded inside the named
// directory instead of under $HOME. "" keeps the legacy discovery (cwd, then
// $HOME/.mcpproxy).
func implicitDataDirConfigPath() string {
	if dataDir == "" {
		return ""
	}
	p := config.GetConfigPath(dataDir)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if !legacyConfigExists() {
		return p
	}
	return ""
}

func loadConfig(cmd *cobra.Command) (*config.Config, *serveConfigSaver, error) {
	var cfg *config.Config
	var err error

	// A --data-dir (or MCPPROXY_DATA_DIR) names where this instance keeps its
	// state, config included: every management command already reads
	// <data-dir>/mcp_config.json (GH #854/#897/#908), so `serve` must too or
	// the two disagree about the listen address and API key. An explicit
	// --config still wins.
	configPath := configFile
	if configPath == "" {
		configPath = implicitDataDirConfigPath()
	}
	loadedPath := configPath

	// Load configuration - use LoadFromFile if config file specified, otherwise use Load
	if configPath != "" {
		// A named config that has never been written is a FIRST RUN, not an
		// error: the relocated tray instance of GH #936 spawns its core with
		// --data-dir <root> --config <root>/mcp_config.json against a root
		// nothing has used before. The implicit path has always created its
		// default here; the explicit one used to exit with "no such file or
		// directory" instead, which made that whole flow unusable.
		if _, ensureErr := config.EnsureConfigFile(configPath, dataDir); ensureErr != nil {
			return nil, nil, ensureErr
		}
		cfg, err = config.LoadFromFile(configPath)
	} else {
		cfg, loadedPath, err = config.LoadWithPath()
	}

	if err != nil {
		return nil, nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	// Snapshot the file before any flag override so the saves in runServer
	// never persist a one-off CLI choice.
	saver := newServeConfigSaver(cfg, loadedPath)

	// Override with command line flags ONLY if they were explicitly set. Each
	// one is a process-only override (config.OverrideForProcess): the effective
	// config carries it, no save path persists it — see process_overrides.go.
	if dataDir != "" {
		config.OverrideForProcess(cfg, config.FieldDataDir, config.OverrideSourceFlag, dataDir)
	}
	if cmd.Flags().Changed("listen") {
		listenFlag, _ := cmd.Flags().GetString("listen")
		// An explicit empty --listen asks for native stdio transport, but
		// cfg.Validate() below resets an empty Listen to the HTTP default (it
		// cannot tell "no listen key in the file" from "cleared on purpose").
		// ":0" is the sentinel the server recognises after validation, so map
		// the empty flag onto it here — the only place the intent is knowable.
		if listenFlag == "" {
			listenFlag = ":0"
		}
		config.OverrideForProcess(cfg, config.FieldListen, config.OverrideSourceFlag, listenFlag)
	}
	if cmd.Flags().Changed("policy-file") {
		policyFileFlag, _ := cmd.Flags().GetString("policy-file")
		config.OverrideForProcess(cfg, config.FieldPolicyFile, config.OverrideSourceFlag, policyFileFlag)
	}
	if cmd.Flags().Changed("tray-endpoint") {
		trayEndpointFlag, _ := cmd.Flags().GetString("tray-endpoint")
		config.OverrideForProcess(cfg, config.FieldTrayEndpoint, config.OverrideSourceFlag, trayEndpointFlag)
	}
	if cmd.Flags().Changed("enable-socket") {
		enableSocketFlag, _ := cmd.Flags().GetBool("enable-socket")
		config.OverrideForProcess(cfg, config.FieldEnableSocket, config.OverrideSourceFlag, enableSocketFlag)
	}
	if toolResponseLimit != 0 {
		config.OverrideForProcess(cfg, config.FieldToolResponseLimit, config.OverrideSourceFlag, toolResponseLimit)
	}
	applyToolResponseModeFlag(cfg, cmd.Flags().Changed("tool-response-mode"), toolResponseMode)
	applyDirectToolResponseModeFlag(cfg, cmd.Flags().Changed("direct-tool-response-mode"), directToolResponseMode)

	// Validate the configuration
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid configuration: %w", err)
	}

	return cfg, saver, nil
}

// applyToolResponseModeFlag applies the --tool-response-mode serve flag onto
// the loaded config (Spec 085 T017). Only an explicitly set flag overrides the
// file/env value (so an unset flag never clobbers MCPPROXY_TOOL_RESPONSE_MODE
// or the config file); cfg.Validate(), which runs right after, rejects
// invalid values with a tool_response_mode error.
func applyToolResponseModeFlag(cfg *config.Config, changed bool, mode string) {
	if changed {
		config.OverrideForProcess(cfg, config.FieldToolResponseMode, config.OverrideSourceFlag, mode)
	}
}

// applyDirectToolResponseModeFlag applies the --direct-tool-response-mode serve
// flag onto the loaded config (Spec 102 FR-001). Same contract as its
// retrieve_tools sibling above: only an explicitly set flag overrides the
// file/env value, so an unset flag never clobbers
// MCPPROXY_DIRECT_TOOL_RESPONSE_MODE or the config file, and cfg.Validate()
// rejects invalid values with a direct_tool_response_mode error.
func applyDirectToolResponseModeFlag(cfg *config.Config, changed bool, mode string) {
	if changed {
		config.OverrideForProcess(cfg, config.FieldDirectToolResponseMode, config.OverrideSourceFlag, mode)
	}
}

// applyServeLoggingFlags fills serve's logging defaults and layers the
// --log-level / --log-to-file / --log-dir flags on top. The flags are
// process-only overrides (config.OverrideForProcess) so no save path writes
// them into the file. File logging and the log directory are serve defaults
// recorded the same way (config.OverrideSourceServeDefault), so the first
// start does not write them into a file that leaves them out; INFO and
// main.log equal the config defaults and are plain fills.
func applyServeLoggingFlags(cmd *cobra.Command, cfg *config.Config) {
	cmdLogLevel, _ := cmd.Flags().GetString("log-level")
	cmdLogToFile, _ := cmd.Flags().GetBool("log-to-file")
	cmdLogDir, _ := cmd.Flags().GetString("log-dir")

	if cfg.Logging == nil {
		cfg.Logging = &config.LogConfig{
			EnableConsole: true,
			Filename:      "main.log",
			MaxSize:       10,
			MaxBackups:    5,
			MaxAge:        30,
			Compress:      true,
			JSONFormat:    false,
		}
	}

	if cmdLogLevel != "" {
		config.OverrideForProcess(cfg, config.FieldLogLevel, config.OverrideSourceFlag, cmdLogLevel)
	} else if cfg.Logging.Level == "" {
		cfg.Logging.Level = defaultLogLevel // Server command defaults to INFO
	}

	// For serve mode: Enable file logging by default, only disable if explicitly set to false
	if cmd.Flags().Changed("log-to-file") {
		config.OverrideForProcess(cfg, config.FieldLogEnableFile, config.OverrideSourceFlag, cmdLogToFile)
	} else if !cfg.Logging.EnableFile {
		// Default to true for serve mode, without writing it into the file.
		config.OverrideForProcess(cfg, config.FieldLogEnableFile, config.OverrideSourceServeDefault, true)
	}

	if cfg.Logging.Filename == "" || cfg.Logging.Filename == "mcpproxy.log" {
		cfg.Logging.Filename = "main.log"
	}

	// Resolve the log directory. An explicit --log-dir wins; otherwise a
	// non-default data dir co-locates logs under <data-dir>/logs so that
	// tests/e2e/harness `serve` runs do not pollute the shared OS-standard
	// prod log (root cause of the phantom "core restarts every 10s" in
	// MCP-2250). The default data dir keeps the OS-standard location.
	logDir := resolveServeLogDir(cmdLogDir, cfg.Logging.LogDir, cfg.DataDir, defaultDataDirPath())
	if cmdLogDir != "" {
		config.OverrideForProcess(cfg, config.FieldLogDir, config.OverrideSourceFlag, logDir)
	} else if logDir != cfg.Logging.LogDir {
		config.OverrideForProcess(cfg, config.FieldLogDir, config.OverrideSourceServeDefault, logDir)
	}
}

// applyServeRuntimeFlags layers the remaining serve flags onto the loaded
// config, each as a process-only override (config.OverrideForProcess).
func applyServeRuntimeFlags(cmd *cobra.Command, cfg *config.Config) {
	flags := cmd.Flags()

	// --debug-search has always applied unconditionally (its default is
	// false), so it is recorded unconditionally too.
	cmdDebugSearch, _ := flags.GetBool("debug-search")
	config.OverrideForProcess(cfg, config.FieldDebugSearch, config.OverrideSourceFlag, cmdDebugSearch)

	// Apply security settings from command line ONLY if explicitly set
	for _, f := range []struct {
		flag  string
		field config.Field[bool]
	}{
		{"require-mcp-auth", config.FieldRequireMCPAuth},
		{"read-only", config.FieldReadOnlyMode},
		{"disable-management", config.FieldDisableManagement},
		{"allow-server-add", config.FieldAllowServerAdd},
		{"allow-server-remove", config.FieldAllowServerRemove},
		{"enable-prompts", config.FieldEnablePrompts},
		{"aggregate-upstream-prompts", config.FieldAggregateUpstreamPrompts},
	} {
		if flags.Changed(f.flag) {
			v, _ := flags.GetBool(f.flag)
			config.OverrideForProcess(cfg, f.field, config.OverrideSourceFlag, v)
		}
	}
}

// flagValidationError marks a CLI flag-validation error (e.g. an invalid
// --status or --trust-mode value) so classifyError returns
// ExitCodeGeneralError for it directly, before the string heuristics below
// ever see its text. Those heuristics key on words like "config" and
// "invalid" that a flag's own enumerated valid-values list can legitimately
// contain — validateStatusFlag's error text enumerates the real status
// "needs_config", which used to trip the config-error heuristic and exit 4
// instead of 1, unlike the otherwise-identical --trust-mode error (whose
// valid-values list happens not to contain "config").
type flagValidationError struct{ error }

// cliRefusalError marks a refusal reported by the daemon's REST API. Its text
// is the daemon's, so classifyError must not run the config/permission string
// heuristics over it (a message mentioning "config" is not a config-file
// error); it exits 1.
type cliRefusalError struct{ error }

func (e cliRefusalError) Unwrap() error { return e.error }

func newFlagValidationError(format string, args ...any) error {
	return flagValidationError{fmt.Errorf(format, args...)}
}

// classifyError categorizes errors to return appropriate exit codes
func classifyError(err error) int {
	if err == nil {
		return ExitCodeSuccess
	}

	var flagErr flagValidationError
	if errors.As(err, &flagErr) {
		return ExitCodeGeneralError
	}
	var refusalErr cliRefusalError
	if errors.As(err, &refusalErr) {
		return ExitCodeGeneralError
	}

	// Spec 098: a preflight verdict is a RESULT, not a failure of mcpproxy, and
	// it carries its own exit code (10/11/12). It is checked first so the
	// string-matching heuristics below — "config", "invalid", "denied" all
	// appear in remediation text — can never reclassify a verdict as a config
	// or permission error.
	var preflightErr *preflightVerdictError
	if errors.As(err, &preflightErr) {
		return preflightErr.ExitCode()
	}

	// …and a preflight failure that is NOT a verdict is a plain general error
	// (FR-009), for the same reason: the heuristics below read the daemon's
	// message, which a transport or argument failure does not control.
	var preflightGeneralErr *preflightGeneralError
	if errors.As(err, &preflightGeneralErr) {
		return preflightGeneralErr.ExitCode()
	}

	// Spec 107 FR-014: a typed configuration StartupError (e.g. an unwritable
	// audit_log.path, or audit_log.stdout refused under the stdio transport)
	// carries its own exit code, matched here BEFORE the string heuristics
	// below - a wrapped "permission denied" underneath must classify as exit
	// 4 (config error), never fall through to exit 5.
	var startupErr *config.StartupError
	if errors.As(err, &startupErr) {
		return startupErr.ExitCode
	}

	// Check for port conflict errors
	var portErr *server.PortInUseError
	if errors.As(err, &portErr) {
		return ExitCodePortConflict
	}

	// Check for database lock errors (specific type first, then generic bbolt timeout)
	var dbLockedErr *storage.DatabaseLockedError
	if errors.As(err, &dbLockedErr) {
		return ExitCodeDBLocked
	}

	if errors.Is(err, bbolterrors.ErrTimeout) {
		return ExitCodeDBLocked
	}

	// Check for permission errors (exit code 5)
	var permErr *server.PermissionError
	if errors.As(err, &permErr) {
		return ExitCodePermissionError
	}

	// Check for string-based error messages from various sources
	errMsg := strings.ToLower(err.Error())

	// Port conflict indicators
	if strings.Contains(errMsg, "address already in use") ||
		strings.Contains(errMsg, "port") && strings.Contains(errMsg, "in use") ||
		strings.Contains(errMsg, "bind: address already in use") {
		return ExitCodePortConflict
	}

	// Database lock indicators
	if strings.Contains(errMsg, "database is locked") ||
		strings.Contains(errMsg, "database locked") ||
		strings.Contains(errMsg, "bolt") && strings.Contains(errMsg, "timeout") {
		return ExitCodeDBLocked
	}

	// Configuration error indicators
	if strings.Contains(errMsg, "invalid configuration") ||
		strings.Contains(errMsg, "config") && (strings.Contains(errMsg, "invalid") || strings.Contains(errMsg, "error")) ||
		strings.Contains(errMsg, "failed to load configuration") {
		return ExitCodeConfigError
	}

	// Permission error indicators (fallback for string-based errors)
	if strings.Contains(errMsg, "permission denied") ||
		strings.Contains(errMsg, "access denied") ||
		strings.Contains(errMsg, "operation not permitted") {
		return ExitCodePermissionError
	}

	// Default to general error
	return ExitCodeGeneralError
}

// ResolveOutputFormat determines the output format from global flags and environment.
// Priority: --json alias > -o flag > MCPPROXY_OUTPUT env var > default (table)
func ResolveOutputFormat() string {
	return clioutput.ResolveFormat(globalOutputFormat, globalJSONOutput)
}

// GetOutputFormatter creates a formatter for the resolved output format.
func GetOutputFormatter() (clioutput.OutputFormatter, error) {
	return clioutput.NewFormatter(ResolveOutputFormat())
}
