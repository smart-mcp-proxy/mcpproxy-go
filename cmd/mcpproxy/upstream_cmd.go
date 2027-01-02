package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cli/output"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/configimport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
)

var (
	upstreamCmd = &cobra.Command{
		Use:   "upstream",
		Short: "Manage upstream MCP servers",
		Long:  "Commands for managing and monitoring upstream MCP servers",
	}

	upstreamListCmd = &cobra.Command{
		Use:   "list",
		Short: "List all upstream servers with status",
		Long: `List all configured upstream MCP servers with connection status, tool counts, and errors.

Examples:
  mcpproxy upstream list
  mcpproxy upstream list --output=json
  mcpproxy upstream list --log-level=debug`,
		RunE: runUpstreamList,
	}

	upstreamLogsCmd = &cobra.Command{
		Use:   "logs [server-name]",
		Short: "Show logs for a specific server",
		Long: `Display recent log entries from a specific upstream server.

Examples:
  mcpproxy upstream logs --server github-server
  mcpproxy upstream logs --server github-server --tail=100
  mcpproxy upstream logs weather-api --follow`,
		Args: cobra.MaximumNArgs(1),
		RunE: runUpstreamLogs,
	}

	upstreamEnableCmd = &cobra.Command{
		Use:   "enable [server-name]",
		Short: "Enable a server",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runUpstreamEnable,
	}

	upstreamDisableCmd = &cobra.Command{
		Use:   "disable [server-name]",
		Short: "Disable a server",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runUpstreamDisable,
	}

	upstreamRestartCmd = &cobra.Command{
		Use:   "restart [server-name]",
		Short: "Restart a server",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runUpstreamRestart,
	}

	upstreamAddCmd = &cobra.Command{
		Use:   "add <name> [url] [-- command args...]",
		Short: "Add an upstream MCP server",
		Long: `Add a new upstream MCP server to the configuration.

For HTTP-based servers:
  mcpproxy upstream add notion https://mcp.notion.com/sse
  mcpproxy upstream add weather https://api.weather.com/mcp --header "Authorization: Bearer token"

For stdio-based servers (use -- to separate command):
  mcpproxy upstream add fs -- npx -y @anthropic/mcp-server-filesystem /path/to/dir
  mcpproxy upstream add sqlite -- uvx mcp-server-sqlite --db mydb.db

New servers are quarantined by default for security. Review and admit one
without leaving the CLI:
  mcpproxy review fetch <name>       # capture its tool definitions (if none yet)
  mcpproxy review show <name>        # inspect the tools and scan verdicts
  mcpproxy security scan <name>      # scan it (approval needs a scan result)
  mcpproxy security report <name>    # read the scan report
  mcpproxy review approve <name> --yes   # admit it ('mcpproxy security approve <name>' is an alias)

A clean scan does not release the server, unless you add it with
--trust-mode scan: the daemon then scans it by itself and releases it when the
offline baseline scan is clean, without asking you.

The Web UI and macOS app offer the same review screen.`,
		RunE: runUpstreamAdd,
	}

	upstreamRemoveCmd = &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove an upstream MCP server",
		Long: `Remove an upstream MCP server from the configuration.

Examples:
  mcpproxy upstream remove notion
  mcpproxy upstream remove fs --yes  # Skip confirmation`,
		Args: cobra.ExactArgs(1),
		RunE: runUpstreamRemove,
	}

	upstreamRenameCmd = &cobra.Command{
		Use:   "rename <name> <new-name>",
		Short: "Rename an upstream MCP server",
		Long: `Rename an upstream MCP server, keeping its tool approvals, quarantine
state and OAuth login. Every reference follows in the same write: profile
server lists and tool rules, and the scope of agent tokens that name it.
A running server reconnects under the new name; agents see its tools as
<new-name>:<tool>. The activity log keeps past calls under the old name;
the server's own tool-call history is cleared.

The rename needs the running daemon: editing the name in mcp_config.json by
hand is a removal plus an add, which drops the server's approvals and login.

Examples:
  mcpproxy upstream rename gh github`,
		Args: cobra.ExactArgs(2),
		RunE: runUpstreamRename,
	}

	upstreamAddJSONCmd = &cobra.Command{
		Use:   "add-json <name> <json>",
		Short: "Add an upstream server using JSON configuration",
		Long: `Add a new upstream MCP server using a JSON configuration object.

Accepted keys: url, command, args, env, headers, working_dir, protocol
(or its alias type), trust_mode, oauth. Any other top-level key is ignored
with a warning on stderr; an unknown key inside oauth is refused.

Examples:
  mcpproxy upstream add-json weather '{"url":"https://api.weather.com/mcp","headers":{"Authorization":"Bearer token"}}'
  mcpproxy upstream add-json sqlite '{"command":"uvx","args":["mcp-server-sqlite","--db","mydb.db"]}'
  mcpproxy upstream add-json ha '{"url":"https://ha.example.com/api/mcp","oauth":{"client_id":"http://127.0.0.1:8765/","redirect_uri":"http://127.0.0.1:8765/oauth/callback"}}'`,
		Args: cobra.ExactArgs(2),
		RunE: runUpstreamAddJSON,
	}

	upstreamPatchCmd = &cobra.Command{
		Use:   "patch <name> [-- command args...]",
		Short: "Update command, args, headers or env on an existing upstream server",
		Long: `Update the command and arguments of a stdio server, HTTP headers, and
environment variables on an existing upstream server.

The PATCH endpoint uses JSON Merge Patch semantics for headers and env: keys
you specify are upserted, keys you delete with -remove flags are explicitly
removed, and every other key on the stored config is preserved. So you can
safely rotate a single header without seeing or touching the rest — including
sensitive values the backend redacts from list / inspect responses.

The command is replaced as a single value. Arguments are replaced as a whole
list: give every argument you want to keep. Changing either restarts the
server with the new command line.

Examples:
  # replace the whole command line of a stdio server
  mcpproxy upstream patch sqlite -- uvx mcp-server-sqlite --db-path /data/new.db

  # change only the program, keep the stored arguments
  mcpproxy upstream patch sqlite --command /usr/local/bin/uvx

  # replace only the arguments (repeat --arg, in order)
  mcpproxy upstream patch sqlite --arg mcp-server-sqlite --arg=--db-path --arg /data/new.db

  # remove all arguments
  mcpproxy upstream patch sqlite --clear-args

  # rotate the Authorization header on the my-server server
  mcpproxy upstream patch my-server --header "Authorization: Bearer new-token"

  # add a custom header without disturbing existing ones
  mcpproxy upstream patch my-server --header "X-Trace: on"

  # remove a header
  mcpproxy upstream patch my-server --header-remove "X-Stale"

  # set + remove in a single round-trip
  mcpproxy upstream patch my-server --header "X-New: v" --header-remove "X-Old"

  # update env vars on a stdio server
  mcpproxy upstream patch obsidian-pilot --env "LOG_LEVEL=debug" --env-remove "OLD_VAR"

  # replace the OAuth block (send all of it; changing credentials signs the server out)
  mcpproxy upstream patch ha --oauth-json '{"client_id":"my-client","scopes":["read","write"]}'

  # remove the OAuth block (the server signs in only if it asks for it)
  mcpproxy upstream patch ha --oauth-json null

Flags are repeatable. The corresponding null in the JSON Merge Patch body
is constructed automatically — you never have to think about wire format.`,
		Args: func(cmd *cobra.Command, args []string) error {
			_, _, err := splitUpstreamPatchArgs(args, cmd.ArgsLenAtDash())
			return err
		},
		RunE: runUpstreamPatch,
	}

	upstreamInspectCmd = &cobra.Command{
		Use:   "inspect <server-name>",
		Short: "Inspect tool approval status for a server",
		Long: `Show tool-level quarantine status for all tools on a server.
Displays approval status, hashes, and any detected description/schema changes.

Examples:
  mcpproxy upstream inspect github
  mcpproxy upstream inspect github --output=json
  mcpproxy upstream inspect github --tool create_issue`,
		Args: cobra.ExactArgs(1),
		RunE: runUpstreamInspect,
	}

	upstreamApproveCmd = &cobra.Command{
		Use:   "approve <server-name> [tool-names...]",
		Short: "Approve quarantined tools for a server",
		Long: `Approve pending or changed tools so they can be used by AI agents.
Without specific tool names, approves all pending/changed tools. This legacy
command remains available; use 'mcpproxy review approve <server> --tools ...'
for the unified review workflow.

Examples:
  mcpproxy upstream approve github                      # Approve all tools
  mcpproxy upstream approve github create_issue list_repos  # Approve specific tools`,
		Args: cobra.MinimumNArgs(1),
		RunE: runUpstreamApprove,
	}

	// Per-tool enable/disable. The "tools" subcommand groups the four
	// operations so the surface mirrors the server-level
	// "upstream enable/disable" + "upstream enable --all/--all" without
	// shadowing those flags.
	upstreamToolsCmd = &cobra.Command{
		Use:   "tools",
		Short: "Manage per-tool enable/disable state for a server",
		Long: `Enable or disable individual tools (or all tools) of an upstream server.

Disabled tools are filtered out of retrieve_tools results and rejected on
direct call_tool_* invocations. Use this to suppress noisy or unused tools
without removing the whole server.`,
	}

	upstreamToolsEnableCmd = &cobra.Command{
		Use:   "enable <server-name> <tool-name>",
		Short: "Enable a tool for a server",
		Args:  cobra.ExactArgs(2),
		RunE:  func(_ *cobra.Command, args []string) error { return runUpstreamToolAction(args[0], args[1], true) },
	}

	upstreamToolsDisableCmd = &cobra.Command{
		Use:   "disable <server-name> <tool-name>",
		Short: "Disable a tool for a server",
		Args:  cobra.ExactArgs(2),
		RunE:  func(_ *cobra.Command, args []string) error { return runUpstreamToolAction(args[0], args[1], false) },
	}

	upstreamToolsEnableAllCmd = &cobra.Command{
		Use:   "enable-all <server-name>",
		Short: "Enable every tool for a server",
		Args:  cobra.ExactArgs(1),
		RunE:  func(_ *cobra.Command, args []string) error { return runUpstreamToolBulkAction(args[0], true) },
	}

	upstreamToolsDisableAllCmd = &cobra.Command{
		Use:   "disable-all <server-name>",
		Short: "Disable every tool for a server",
		Args:  cobra.ExactArgs(1),
		RunE:  func(_ *cobra.Command, args []string) error { return runUpstreamToolBulkAction(args[0], false) },
	}

	upstreamImportCmd = &cobra.Command{
		Use:   "import <path>",
		Short: "Import servers from external configuration file",
		Long: `Import MCP server configurations from Claude Desktop, Claude Code, Cursor IDE, Codex CLI, or Gemini CLI.

Supported formats:
  - Claude Desktop: ~/Library/Application Support/Claude/claude_desktop_config.json
  - Claude Code: .claude/settings.json or .claude.json
  - Cursor IDE: ~/.cursor/mcp.json
  - Codex CLI: ~/.codex/config.toml
  - Gemini CLI: ~/.gemini/settings.json

The format is auto-detected from file content. Imported servers are quarantined by default.
Use --no-quarantine to skip quarantine for trusted configs.

Examples:
  # Import all servers from Claude Desktop config
  mcpproxy upstream import ~/Library/Application\ Support/Claude/claude_desktop_config.json

  # Preview import without making changes
  mcpproxy upstream import --dry-run ~/Library/Application\ Support/Claude/claude_desktop_config.json

  # Import specific server by name
  mcpproxy upstream import --server github ~/.cursor/mcp.json

  # Force format detection
  mcpproxy upstream import --format claude-desktop config.json

  # Import without quarantine (trusted configs)
  mcpproxy upstream import --no-quarantine ~/Library/Application\ Support/Claude/claude_desktop_config.json`,
		Args: cobra.ExactArgs(1),
		RunE: runUpstreamImport,
	}

	// Command flags
	upstreamLogLevel   string
	upstreamConfigPath string
	upstreamLogsTail   int
	upstreamLogsFollow bool
	upstreamAll        bool
	upstreamForce      bool
	upstreamServerName string
	// upstreamListStatus is FR-015: --status <value> is repeatable, and a
	// comma-separated value is equivalent to repeating the flag (StringArrayVar
	// preserves each raw token, so we split on "," ourselves in the filter).
	upstreamListStatus []string

	// Add command flags
	upstreamAddHeaders      []string
	upstreamAddEnvs         []string
	upstreamAddWorkingDir   string
	upstreamAddTransport    string
	upstreamAddIfNotExists  bool
	upstreamAddNoQuarantine bool
	upstreamAddTrustMode    string
	// upstreamAddSecretEnvs/Headers are the Spec 109 FR-065 secret flags:
	// each value is written to the OS keyring under the FR-065 ref name
	// (internal/secret.RefName) and the config gets ${keyring:<ref>} instead
	// of the raw value.
	upstreamAddSecretEnvs    []string
	upstreamAddSecretHeaders []string

	// Remove command flags
	upstreamRemoveYes      bool
	upstreamRemoveIfExists bool

	// Inspect command flags
	upstreamInspectTool string

	// Patch command flags
	upstreamPatchHeaders      []string
	upstreamPatchHeaderRemove []string
	upstreamPatchEnvs         []string
	upstreamPatchEnvRemove    []string
	upstreamPatchInitTimeout  string
	upstreamPatchCommand      string
	upstreamPatchArgs         []string
	upstreamPatchClearArgs    bool
	upstreamPatchOAuthJSON    string

	// Import command flags
	upstreamImportServer       string
	upstreamImportFormat       string
	upstreamImportDryRun       bool
	upstreamImportNoQuarantine bool
)

// GetUpstreamCommand returns the upstream command for adding to the root command.
// The upstream command provides subcommands for managing and monitoring upstream
// MCP servers, including list, logs, enable/disable, and restart operations.
func GetUpstreamCommand() *cobra.Command {
	return upstreamCmd
}

func init() {
	// Add subcommands
	upstreamCmd.AddCommand(upstreamListCmd)
	upstreamCmd.AddCommand(upstreamLogsCmd)
	upstreamCmd.AddCommand(upstreamEnableCmd)
	upstreamCmd.AddCommand(upstreamDisableCmd)
	upstreamCmd.AddCommand(upstreamRestartCmd)
	upstreamCmd.AddCommand(upstreamAddCmd)
	upstreamCmd.AddCommand(upstreamRemoveCmd)
	upstreamCmd.AddCommand(upstreamRenameCmd)
	upstreamCmd.AddCommand(upstreamAddJSONCmd)
	upstreamCmd.AddCommand(upstreamPatchCmd)
	upstreamCmd.AddCommand(upstreamInspectCmd)
	upstreamCmd.AddCommand(upstreamApproveCmd)
	upstreamCmd.AddCommand(upstreamImportCmd)
	upstreamCmd.AddCommand(upstreamToolsCmd)
	upstreamCmd.AddCommand(newUpstreamInstructionsCmd())
	upstreamToolsCmd.AddCommand(upstreamToolsEnableCmd)
	upstreamToolsCmd.AddCommand(upstreamToolsDisableCmd)
	upstreamToolsCmd.AddCommand(upstreamToolsEnableAllCmd)
	upstreamToolsCmd.AddCommand(upstreamToolsDisableAllCmd)

	// Define flags (note: output format handled by global --output/-o flag from root command)
	upstreamListCmd.Flags().StringVar(&upstreamListProfile, "profile", "", "Show only the servers of this profile's effective server set; TOOLS is the number of tools visible under it (Spec 108)")
	upstreamListCmd.Flags().StringVarP(&upstreamLogLevel, "log-level", "l", "warn", "Log level (trace, debug, info, warn, error)")
	addConfigFlag(upstreamListCmd.Flags(), &upstreamConfigPath, "Path to MCP configuration file")
	upstreamListCmd.Flags().StringArrayVar(&upstreamListStatus, "status", nil,
		"Filter by health status (repeatable; a comma-separated value is equivalent to repeating the flag): "+
			"ready, connecting, sign_in_required, needs_review, needs_secret, needs_config, error, disabled")

	upstreamLogsCmd.Flags().IntVarP(&upstreamLogsTail, "tail", "n", 50, "Number of log lines to show")
	upstreamLogsCmd.Flags().BoolVarP(&upstreamLogsFollow, "follow", "f", false, "Follow log output (requires daemon)")
	upstreamLogsCmd.Flags().StringVarP(&upstreamLogLevel, "log-level", "l", "warn", "Log level")
	addConfigFlag(upstreamLogsCmd.Flags(), &upstreamConfigPath, "Path to config file")
	upstreamLogsCmd.Flags().StringVarP(&upstreamServerName, "server", "s", "", "Name of the upstream server")

	// Add --all and --force flags to enable/disable/restart
	upstreamEnableCmd.Flags().BoolVar(&upstreamAll, "all", false, "Enable all servers")
	upstreamEnableCmd.Flags().BoolVar(&upstreamForce, "force", false, "Skip confirmation prompt")
	upstreamEnableCmd.Flags().StringVarP(&upstreamServerName, "server", "s", "", "Name of the upstream server (required unless --all)")

	upstreamDisableCmd.Flags().BoolVar(&upstreamAll, "all", false, "Disable all servers")
	upstreamDisableCmd.Flags().BoolVar(&upstreamForce, "force", false, "Skip confirmation prompt")
	upstreamDisableCmd.Flags().StringVarP(&upstreamServerName, "server", "s", "", "Name of the upstream server (required unless --all)")

	upstreamRestartCmd.Flags().BoolVar(&upstreamAll, "all", false, "Restart all servers")
	upstreamRestartCmd.Flags().StringVarP(&upstreamServerName, "server", "s", "", "Name of the upstream server (required unless --all)")

	// Add command flags
	upstreamAddCmd.Flags().StringArrayVar(&upstreamAddHeaders, "header", nil, "HTTP header in 'Name: value' format (repeatable)")
	upstreamAddCmd.Flags().StringArrayVar(&upstreamAddEnvs, "env", nil, "Environment variable in KEY=value format (repeatable)")
	upstreamAddCmd.Flags().StringVar(&upstreamAddWorkingDir, "working-dir", "", "Working directory for stdio commands")
	upstreamAddCmd.Flags().StringVar(&upstreamAddTransport, "transport", "", "Transport type: http or stdio (auto-detected if not specified)")
	upstreamAddCmd.Flags().BoolVar(&upstreamAddIfNotExists, "if-not-exists", false, "Don't error if server already exists")
	upstreamAddCmd.Flags().BoolVar(&upstreamAddNoQuarantine, "no-quarantine", false, "Don't quarantine the new server (use with caution)")
	upstreamAddCmd.Flags().StringVar(&upstreamAddTrustMode, "trust-mode", "", "Per-server trust tier governing admission AND tool-change approval: auto (approve without scanning), scan (new tools and changed tools are auto-approved only when the offline TPA scan is clean; findings are held for review), manual (human reviews every change). Unset uses scan for tool changes, but a clean scan does not release a quarantined server: only --trust-mode scan, set on the server, allows that")
	upstreamAddCmd.Flags().StringArrayVar(&upstreamAddSecretEnvs, "secret-env", nil, "Environment variable to store in the OS keyring instead of the config, in KEY=value format (repeatable, FR-065)")
	upstreamAddCmd.Flags().StringArrayVar(&upstreamAddSecretHeaders, "secret-header", nil, "HTTP header to store in the OS keyring instead of the config, in 'Name: value' format (repeatable, FR-065)")

	// Remove command flags
	upstreamRemoveCmd.Flags().BoolVar(&upstreamRemoveYes, "yes", false, "Skip confirmation prompt")
	upstreamRemoveCmd.Flags().BoolVarP(&upstreamRemoveYes, "y", "y", false, "Skip confirmation prompt (short form)")
	upstreamRemoveCmd.Flags().BoolVar(&upstreamRemoveIfExists, "if-exists", false, "Don't error if server doesn't exist")

	// Patch command flags
	upstreamPatchCmd.Flags().StringArrayVar(&upstreamPatchHeaders, "header", nil, "HTTP header to upsert in 'Name: value' format (repeatable)")
	upstreamPatchCmd.Flags().StringArrayVar(&upstreamPatchHeaderRemove, "header-remove", nil, "HTTP header name to delete (repeatable)")
	upstreamPatchCmd.Flags().StringArrayVar(&upstreamPatchEnvs, "env", nil, "Environment variable to upsert in KEY=value format (repeatable)")
	upstreamPatchCmd.Flags().StringArrayVar(&upstreamPatchEnvRemove, "env-remove", nil, "Environment variable name to delete (repeatable)")
	upstreamPatchCmd.Flags().StringVar(&upstreamPatchCommand, "command", "", "New command for a stdio server (the program to start); arguments are kept unless --arg / --clear-args is given")
	upstreamPatchCmd.Flags().StringArrayVar(&upstreamPatchArgs, "arg", nil, "Argument for a stdio server's command (repeatable, in order); REPLACES all stored arguments. Use --arg=--flag for values that start with a dash")
	upstreamPatchCmd.Flags().BoolVar(&upstreamPatchClearArgs, "clear-args", false, "Remove all arguments from a stdio server's command")
	upstreamPatchCmd.Flags().StringVar(&upstreamPatchOAuthJSON, "oauth-json", "", "OAuth block as a JSON object; REPLACES the stored block (fields it omits are cleared), or null to remove it. The masked client_secret shown by the API keeps the stored secret")
	upstreamPatchCmd.Flags().StringVar(&upstreamPatchInitTimeout, "init-timeout", "", "MCP initialize handshake deadline as a duration (e.g. '120s', '3m'); raise for upstreams that warm up before responding to initialize")

	// Inspect command flags
	upstreamInspectCmd.Flags().StringVar(&upstreamInspectTool, "tool", "", "Show details for a specific tool")

	// Import command flags
	upstreamImportCmd.Flags().StringVarP(&upstreamImportServer, "server", "s", "", "Import only a specific server by name")
	upstreamImportCmd.Flags().StringVar(&upstreamImportFormat, "format", "", "Force format (claude-desktop, claude-code, cursor, codex, gemini, mcpproxy)")
	upstreamImportCmd.Flags().BoolVar(&upstreamImportDryRun, "dry-run", false, "Preview import without making changes")
	upstreamImportCmd.Flags().BoolVar(&upstreamImportNoQuarantine, "no-quarantine", false, "Don't quarantine imported servers (use with caution)")
}

func runUpstreamList(_ *cobra.Command, _ []string) error {
	// Refuse a typo'd/miscased --status up front rather than silently
	// returning an empty table (GH #938-style validation for FR-015).
	if err := validateStatusFlag(upstreamListStatus); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Load configuration
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}

	// Create logger
	logger, err := createUpstreamLogger(upstreamLogLevel)
	if err != nil {
		return outputError(err, output.ErrCodeOperationFailed)
	}

	// Check if daemon is running (socket first, then TCP fallback). The key
	// the client will send decides whether the list is the whole install:
	// none (the socket) or the admin key is, an agent token's is not.
	if endpoint, apiKey, ok := daemonEndpoint(globalConfig); ok {
		logger.Info("Detected running daemon, using client mode")
		client := cliclient.NewClientWithAPIKey(endpoint, apiKey, logger.Sugar())
		return runUpstreamListClientMode(ctx, client, apiKey, logger)
	}
	if upstreamListProfile != "" {
		return outputError(output.NewStructuredError(output.ErrCodeConnectionFailed,
			"--profile needs the running daemon: profile scope and tool visibility are resolved there").
			WithGuidance("Start the daemon and retry").
			WithRecoveryCommand("mcpproxy serve"), output.ErrCodeConnectionFailed)
	}

	// No daemon - load from config file
	logger.Info("No daemon detected, reading from config file")
	return runUpstreamListFromConfig(globalConfig)
}

// upstreamListProfile is `upstream list --profile` (Spec 108 FR-032): the REST
// `profile` filter on GET /api/v1/servers.
var upstreamListProfile string

// upstreamListQuery is the REST query of the list flags.
func upstreamListQuery() url.Values {
	q := url.Values{}
	if upstreamListProfile != "" {
		q.Set("profile", upstreamListProfile)
	}
	return q
}

func runUpstreamListClientMode(ctx context.Context, client *cliclient.Client, apiKey string, _ *zap.Logger) error {
	// Call GET /api/v1/servers
	servers, err := client.GetServersWithQuery(ctx, upstreamListQuery())
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConnectionFailed, err.Error()).
			WithGuidance("Ensure the mcpproxy daemon is running").
			WithRecoveryCommand("mcpproxy serve"), output.ErrCodeConnectionFailed)
	}

	upstreamListSource = listOriginDaemonAdmin
	if strings.HasPrefix(apiKey, auth.TokenPrefixStr) {
		upstreamListSource = listOriginDaemonScoped
	}
	return outputServers(servers)
}

func runUpstreamListFromConfig(globalConfig *config.Config) error {
	// Review finding (this round): the daemon-less path can only classify
	// health.status for a disabled or quarantined server (StateDisabled /
	// StatusNeedsReview short-circuit CalculateHealth before it ever looks at
	// the synthetic "disconnected" connection state below); every other
	// server's status is cleared to "" a few lines down so the STATUS column
	// keeps the informative "Daemon not running" summary instead of a bogus
	// "Error" (round-6 finding, see upstream_list_daemonless_test.go). But
	// filterServersByStatus matches health.status exactly, so `--status
	// ready|connecting|sign_in_required|needs_secret|needs_config|error`
	// silently returns an empty (headers-only, exit 0) table for every
	// enabled server when the daemon is down — indistinguishable from "no
	// servers in that state", exactly the GH #938 failure mode
	// validateStatusFlag's doc comment says it exists to prevent. Warn on
	// stderr instead of fabricating a status this path cannot know; stdout
	// output (including -o json/yaml) is untouched.
	if statusFilterNeedsDaemon(upstreamListStatus) {
		fmt.Fprintln(os.Stderr, "Notice: no mcpproxy daemon running — only 'disabled' and 'needs_review' statuses "+
			"can be determined from the config file alone, so --status may return no rows for other values "+
			"even though matching servers exist. Run 'mcpproxy serve' for accurate status.")
	}

	// Convert config servers to output format
	servers := make([]map[string]interface{}, len(globalConfig.Servers))
	for i, srv := range globalConfig.Servers {
		// I-003: Use health.CalculateHealth() instead of inline logic for DRY principle
		healthInput := health.HealthCalculatorInput{
			Name:        srv.Name,
			Enabled:     srv.Enabled,
			Quarantined: srv.Quarantined,
			State:       "disconnected", // Daemon not running
			Connected:   false,
			ToolCount:   0,
		}
		healthStatus := health.CalculateHealth(healthInput, health.DefaultHealthConfig())

		// Override summary for config-only mode to indicate daemon status
		summary := healthStatus.Summary
		statusValue := healthStatus.Status
		if healthStatus.AdminState == health.StateEnabled {
			summary = "Daemon not running"
			// Round-6 review finding: the synthetic State: "disconnected"
			// input above always makes CalculateHealth set Status =
			// StatusError too (a disconnected server with no LastError still
			// resolves through connectionErrorStatus(ActionRestart) ==
			// StatusError). upstreamServerRows's STATUS column renders
			// health.StatusLabel(health.status) INSTEAD OF the free-text
			// summary whenever health.status is non-empty (Spec 109 FR-015),
			// so leaving it as "error" silently reverted the STATUS column
			// from "Daemon not running" back to the generic "Error" for
			// every enabled server. This daemon-less path cannot know the
			// server's real connection status at all — clear it so
			// upstreamServerRows falls back to the summary, matching
			// pre-Spec-109 behavior. (`--status` filtering on an empty
			// health.status already excludes these rows by design; see
			// filterServersByStatus's own doc comment.)
			statusValue = ""
		}

		servers[i] = map[string]interface{}{
			"name":       srv.Name,
			"enabled":    srv.Enabled,
			"protocol":   srv.Protocol,
			"connected":  false,
			"tool_count": 0,
			"status":     summary,
			"health": map[string]interface{}{
				"level":       healthStatus.Level,
				"admin_state": healthStatus.AdminState,
				"summary":     summary,
				"detail":      healthStatus.Detail,
				"action":      healthStatus.Action,
				"status":      statusValue,
				"usable":      healthStatus.Usable,
				"actions":     healthStatus.Actions,
			},
		}

		// Spec 086: surface the per-server trust tier in the daemon-less path
		// too, so `mcpproxy upstream list -o json` reads back the same field
		// whether or not the daemon is up. Omitted when never configured.
		if srv.TrustMode != "" {
			servers[i]["trust_mode"] = srv.TrustMode
		}
	}

	upstreamListSource = listOriginConfig
	return outputServers(servers)
}

func outputServers(servers []map[string]interface{}) error {
	// An install with no servers at all gets a next step after the empty
	// table, in table output only. A --profile list holds only that profile's
	// servers, so an empty one says nothing about the install. (A --status
	// filter is applied below, after this check.)
	noServersConfigured := len(servers) == 0 && upstreamListProfile == "" &&
		upstreamListSource != listOriginDaemonScoped

	// FR-015: --status <value> is repeatable, and a comma-separated value is
	// equivalent to repeating the flag; several values select the UNION of
	// their statuses. Applies to every output format (table, json, yaml).
	servers = filterServersByStatus(servers, upstreamListStatus)

	// Sort servers alphabetically by name for consistent output
	sort.Slice(servers, func(i, j int) bool {
		nameI := getStringField(servers[i], "name")
		nameJ := getStringField(servers[j], "name")
		return nameI < nameJ
	})

	// Get the output formatter based on global flags
	formatter, err := GetOutputFormatter()
	if err != nil {
		return output.NewStructuredError(output.ErrCodeInvalidOutputFormat, err.Error()).
			WithGuidance("Use -o table, -o json, or -o yaml")
	}

	outputFormat := ResolveOutputFormat()

	// For structured formats (json, yaml), output raw data
	if outputFormat == "json" || outputFormat == "yaml" {
		result, err := formatter.Format(servers)
		if err != nil {
			return fmt.Errorf("failed to format output: %w", err)
		}
		fmt.Println(result)
		return nil
	}

	// For table format, build headers and rows with formatted data
	headers := []string{"", "NAME", "PROTOCOL", "TOOLS", "STATUS", "ACTION"}
	rows := upstreamServerRows(servers)

	result, err := formatter.FormatTable(headers, rows)
	if err != nil {
		return fmt.Errorf("failed to format table: %w", err)
	}
	fmt.Print(result)
	if noServersConfigured {
		fmt.Print(firstServerHint(exec.LookPath, upstreamListSource != listOriginConfig))
	}
	return nil
}

// validateTrustModeFlag refuses an unrecognized --trust-mode value up front
// (GH #938). Empty means "inherit the default"; matching is case-sensitive
// because the runtime fails closed to manual on anything else, so silently
// accepting "Scan" would leave the operator believing scanning is on.
func validateTrustModeFlag(mode string) error {
	if config.IsValidTrustMode(mode) {
		return nil
	}
	return newFlagValidationError("invalid --trust-mode %q: must be one of: %s (values are case-sensitive)",
		mode, strings.Join(config.ValidTrustModes(), ", "))
}

// validateStatusFlag refuses an unrecognized --status value up front,
// mirroring validateTrustModeFlag (GH #938): without it, a typo'd or
// wrongly-cased value (e.g. `--status signin_required` or `--status READY`)
// matched nothing in filterServersByStatus and silently returned an empty
// result set (exit 0), indistinguishable from "no servers in that state".
// Accepts the same comma-separated-equals-repeated-flag shape
// filterServersByStatus does, and matching is case-sensitive because the
// vocabulary itself is (internal/health.StatusOrder, Spec 109 FR-015).
func validateStatusFlag(rawFilters []string) error {
	valid := make(map[string]bool, len(health.StatusOrder))
	for _, s := range health.StatusOrder {
		valid[s] = true
	}
	for _, raw := range rawFilters {
		for _, v := range strings.Split(raw, ",") {
			v = strings.TrimSpace(v)
			if v == "" {
				// Deliberately accepted, not a gap: an empty segment (from
				// `--status ""`, a trailing/leading comma, or `--status=$VAR`
				// with an unset $VAR) contributes nothing to the filter, so
				// filterServersByStatus falls back to its own "no filter"
				// default — the same result as omitting --status entirely.
				// This mirrors --trust-mode's "" = inherit-default contract
				// (config.IsValidTrustMode); it does not silently narrow the
				// result set the way an unrecognized status would.
				continue
			}
			if !valid[v] {
				return newFlagValidationError("invalid --status %q: must be one of: %s (values are case-sensitive)",
					v, strings.Join(health.StatusOrder, ", "))
			}
		}
	}
	return nil
}

// statusFilterNeedsDaemon reports whether a --status filter contains any
// value the daemon-less config-only path (runUpstreamListFromConfig) cannot
// resolve on its own. Only "disabled" and health.StatusNeedsReview short-
// circuit CalculateHealth before the synthetic "disconnected" state comes
// into play, so those two are safe without a daemon; every other value in the
// vocabulary depends on a live connection state runUpstreamListFromConfig
// deliberately clears to "" (see its own comment).
func statusFilterNeedsDaemon(rawFilters []string) bool {
	resolvableWithoutDaemon := map[string]bool{
		health.StatusDisabled:    true,
		health.StatusNeedsReview: true,
	}
	for _, raw := range rawFilters {
		for _, v := range strings.Split(raw, ",") {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			if !resolvableWithoutDaemon[v] {
				return true
			}
		}
	}
	return false
}

// serverHealthStatus extracts a server row's `health.status` value (the
// Spec 109 status vocabulary), or "" when absent (e.g. a payload from an
// older core that predates FR-010).
func serverHealthStatus(srv map[string]interface{}) string {
	healthData, ok := srv["health"].(map[string]interface{})
	if !ok {
		return ""
	}
	return getStringField(healthData, "status")
}

// filterServersByStatus is FR-015: `--status <value>` is repeatable, and a
// comma-separated value is equivalent to repeating the flag — several values
// select the UNION of their statuses. An empty filter (`--status` omitted)
// returns every server unchanged. A server with no `health.status` (an older
// core) never matches a filter, so an operator's `--status` never silently
// hides it in a mixed-version fleet by exclusion; it just doesn't sort into
// any bucket.
func filterServersByStatus(servers []map[string]interface{}, rawFilters []string) []map[string]interface{} {
	if len(rawFilters) == 0 {
		return servers
	}

	wanted := make(map[string]bool)
	for _, raw := range rawFilters {
		for _, v := range strings.Split(raw, ",") {
			v = strings.TrimSpace(v)
			if v != "" {
				wanted[v] = true
			}
		}
	}
	if len(wanted) == 0 {
		return servers
	}

	filtered := make([]map[string]interface{}, 0, len(servers))
	for _, srv := range servers {
		if wanted[serverHealthStatus(srv)] {
			filtered = append(filtered, srv)
		}
	}
	return filtered
}

// serverHoldSummary reports whether any of a server's tools need human review
// (count > 0 is the trigger — a record can be both blocked and pending, so the
// number is not an exact tool total) plus a short label naming the breakdown.
//
// GH #938 finding 3: the quarantine counts have always been in the
// GET /api/v1/servers payload (contracts.QuarantineStats) but `upstream list`
// dropped them, so a server whose only tool was held by the scan gate still
// rendered a green "✅ Connected (1 tool)". Blocked (disabled) tools are
// included because they are equally invisible in the connected/tool-count view.
func serverHoldSummary(srv map[string]interface{}) (count int, label string) {
	q, ok := srv["quarantine"].(map[string]interface{})
	if !ok {
		return 0, ""
	}
	pending := getIntField(q, "pending_count")
	changed := getIntField(q, "changed_count")
	blocked := getIntField(q, "blocked_count")

	var parts []string
	if pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", pending))
	}
	if changed > 0 {
		parts = append(parts, fmt.Sprintf("%d changed", changed))
	}
	if blocked > 0 {
		// "disabled", as the Web UI and the macOS app call it: "blocked" is
		// what the activity log calls a refused call.
		label := fmt.Sprintf("%d disabled", blocked)
		if stale, _ := q["blocked_count_stale"].(bool); stale {
			label += " (stale)"
		}
		parts = append(parts, label)
	}
	if len(parts) == 0 {
		return 0, ""
	}
	return pending + changed + blocked, strings.Join(parts, ", ")
}

// upstreamServerRows builds the `mcpproxy upstream list` table rows.
func upstreamServerRows(servers []map[string]interface{}) [][]string {
	rows := make([][]string, 0, len(servers))

	for _, srv := range servers {
		name := getStringField(srv, "name")
		protocol := getStringField(srv, "protocol")
		toolCount := getIntField(srv, "tool_count")

		// Extract unified health status
		healthData, _ := srv["health"].(map[string]interface{})
		healthLevel := "unknown"
		healthAdminState := "enabled"
		healthSummary := getStringField(srv, "status") // fallback to old status
		healthStatusValue := ""
		healthAction := ""
		healthDetail := ""

		if healthData != nil {
			healthLevel = getStringField(healthData, "level")
			healthAdminState = getStringField(healthData, "admin_state")
			healthSummary = getStringField(healthData, "summary")
			healthStatusValue = getStringField(healthData, "status")
			healthAction = getStringField(healthData, "action")
			healthDetail = getStringField(healthData, "detail")
		}

		// FR-015: STATUS is the status label, not the free-text summary (a
		// declared table-output change — the summary stays available in
		// `-o json` as health.summary). Falls back to the free-text summary
		// for an older core's payload that predates `health.status`.
		healthStatusText := healthSummary
		if healthStatusValue != "" {
			healthStatusText = health.StatusLabel(healthStatusValue)
		}

		// FR-012: ACTION is keyed on actions[0], not the legacy `action` field,
		// though today the two always agree (action == actions[0] is an
		// invariant of the health calculator). Falls back to `action` for an
		// older core's payload that predates `health.actions`.
		primaryAction := healthAction
		if healthData != nil {
			// The client (daemon) path decodes a JSON API response, where
			// `actions` always comes back as []interface{}; the config-only
			// (daemon-less) path builds this map directly from
			// health.CalculateHealth(...).Actions, a native []string, with no
			// JSON round-trip. Both shapes must be handled or ACTION silently
			// falls back to the legacy `action` field in config mode.
			switch rawActions := healthData["actions"].(type) {
			case []interface{}:
				if len(rawActions) > 0 {
					if first, ok := rawActions[0].(string); ok {
						primaryAction = first
					}
				}
			case []string:
				if len(rawActions) > 0 {
					primaryAction = rawActions[0]
				}
			}
		}

		// Status emoji based on health level and admin state
		statusEmoji := "⚪" // unknown
		switch healthAdminState {
		case "disabled":
			statusEmoji = "⏸️ " // paused
		case "quarantined":
			statusEmoji = "🔒" // locked
		default:
			switch healthLevel {
			case "healthy":
				statusEmoji = "✅"
			case "degraded":
				statusEmoji = "⚠️ "
			case "unhealthy":
				statusEmoji = "❌"
			}
		}

		// Format action as CLI command hint (Spec 109 FR-014, internal/health.ActionLabels).
		actionHint := "-"
		switch primaryAction {
		case health.ActionLogin:
			actionHint = fmt.Sprintf("auth login --server=%s", name)
		case health.ActionRestart:
			actionHint = fmt.Sprintf("upstream restart %s", name)
		case health.ActionEnable:
			actionHint = fmt.Sprintf("upstream enable %s", name)
		case health.ActionApprove:
			actionHint = fmt.Sprintf("review show %s", name)
		case health.ActionViewLogs:
			actionHint = fmt.Sprintf("upstream logs %s", name)
		case health.ActionSetSecret:
			if healthDetail != "" {
				actionHint = fmt.Sprintf("Set %s", healthDetail)
			} else {
				actionHint = "Set secret in config"
			}
		case health.ActionConfigure, health.ActionEditURL:
			actionHint = "Edit config"
		}

		// GH #938 finding 3: a tool held by the scan gate (or awaiting approval,
		// or blocked) must not hide behind a green "Connected (N tools)". Name
		// the hold in STATUS, downgrade the all-clear emoji, and point the
		// operator at the view that carries the hold evidence.
		if holds, holdLabel := serverHoldSummary(srv); holds > 0 {
			healthStatusText = fmt.Sprintf("%s · %s held", healthStatusText, holdLabel)
			if statusEmoji == "✅" {
				statusEmoji = "⚠️ "
			}
			if actionHint == "-" {
				actionHint = fmt.Sprintf("tools list --server=%s", name)
			}
		}

		rows = append(rows, []string{
			statusEmoji,
			name,
			protocol,
			fmt.Sprintf("%d", toolCount),
			healthStatusText,
			actionHint,
		})
	}

	return rows
}

// outputError formats and outputs an error based on the current output format.
// For structured formats (json, yaml), it outputs a StructuredError.
// For table format, it outputs a human-readable error message to stderr.
// T023: Updated to extract request_id from APIError for log correlation
func outputError(err error, code string) error {
	outputFormat := ResolveOutputFormat()

	// T023: Extract request_id from APIError if available
	var requestID string
	var apiErr *cliclient.APIError
	if errors.As(err, &apiErr) && apiErr.HasRequestID() {
		requestID = apiErr.RequestID
	}

	// Convert to StructuredError if not already
	var structErr output.StructuredError
	if se, ok := err.(output.StructuredError); ok {
		structErr = se
	} else {
		structErr = output.NewStructuredError(code, err.Error())
	}

	// T023: Add request_id to StructuredError if available
	if requestID != "" {
		structErr = structErr.WithRequestID(requestID)
	}

	// For structured formats, output JSON/YAML error to stdout
	if outputFormat == "json" || outputFormat == "yaml" {
		formatter, fmtErr := GetOutputFormatter()
		if fmtErr != nil {
			// Fallback to plain error if formatter fails
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return err
		}

		result, formatErr := formatter.FormatError(structErr)
		if formatErr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return err
		}

		fmt.Println(result)
		return structErr
	}

	// For table format, output human-readable error to stderr
	// T023: Include request ID with log retrieval suggestion if available
	if requestID != "" {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		fmt.Fprintf(os.Stderr, "\nRequest ID: %s\n", requestID)
		fmt.Fprintf(os.Stderr, "Use 'mcpproxy activity list --request-id %s' to find related logs.\n", requestID)
	} else {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	}
	return err
}

// upstreamConfigFilePath resolves the config path for every `upstream`
// subcommand. Config-mode mutations must use this same path as loading so an
// explicit root --config file is never redirected to DataDir/mcp_config.json.
func upstreamConfigFilePath(globalConfig *config.Config) string {
	if p := resolveCLIConfigPath(upstreamConfigPath); p != "" {
		return p
	}
	if globalConfig != nil {
		return config.GetConfigPath(globalConfig.DataDir)
	}
	return ""
}

// loadUpstreamConfig resolves the config path for every `upstream` subcommand.
// Only `upstream list`/`upstream logs` register their own local --config flag
// (bound to upstreamConfigPath); every other upstream subcommand (add,
// remove, enable, disable, restart, patch, inspect, import, ...) has no local
// --config flag, so a user's --config=<path> is parsed against the ROOT
// persistent flag and lands in the package-level configFile variable instead.
// Falling back to configFile when upstreamConfigPath is unset means those
// subcommands honor the flag the user actually passed rather than silently
// defaulting to ~/.mcpproxy/mcp_config.json (found via live QA: this caused
// `upstream add --config=<scratch>` to write into the real production
// config). upstreamConfigPath still wins when a command sets it explicitly.
func loadUpstreamConfig() (*config.Config, error) {
	return loadCLIConfig(upstreamConfigFilePath(nil))
}

func createUpstreamLogger(level string) (*zap.Logger, error) {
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

func runUpstreamLogs(cmd *cobra.Command, args []string) error {
	serverName, err := resolveServerName(args, false)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Load configuration
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		return err
	}

	// Create logger
	logger, err := createUpstreamLogger(upstreamLogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating logger: %v\n", err)
		return err
	}

	// Detect daemon (socket first, then TCP fallback)
	client, daemonOK := newDaemonClient(globalConfig, logger.Sugar())

	// Follow mode requires daemon
	if upstreamLogsFollow {
		if !daemonOK {
			return fmt.Errorf("--follow requires running daemon")
		}
		logger.Info("Following logs from daemon")
		// Use background context with signal handling for follow mode
		bgCtx, bgCancel := context.WithCancel(context.Background())
		defer bgCancel()

		// Handle Ctrl+C gracefully
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(sigChan)

		go func() {
			select {
			case <-sigChan:
				logger.Info("Received interrupt signal, stopping...")
				bgCancel()
			case <-bgCtx.Done():
				// Context canceled, exit goroutine
			}
		}()

		return runUpstreamLogsFollowMode(bgCtx, client, serverName, logger)
	}

	// Check if daemon is running
	if daemonOK {
		logger.Info("Detected running daemon, using client mode")
		return runUpstreamLogsClientMode(ctx, client, serverName)
	}

	// No daemon - read from log file
	logger.Info("No daemon detected, reading from log file")
	return runUpstreamLogsFromFile(globalConfig, serverName)
}

func runUpstreamLogsClientMode(ctx context.Context, client *cliclient.Client, serverName string) error {
	// Call GET /api/v1/servers/{name}/logs?tail=N
	logs, err := client.GetServerLogs(ctx, serverName, upstreamLogsTail)
	if err != nil {
		return fmt.Errorf("failed to get logs from daemon: %w", err)
	}

	for _, entry := range logs {
		fmt.Printf("%s [%s] %s\n", entry.Timestamp.Format("2006-01-02 15:04:05"), entry.Level, entry.Message)
	}

	return nil
}

func runUpstreamLogsFromFile(globalConfig *config.Config, serverName string) error {
	// Read from log file directly
	logDir := globalConfig.Logging.LogDir
	if logDir == "" {
		// Use OS-specific standard log directory
		var err error
		logDir, err = logs.GetLogDir()
		if err != nil {
			return fmt.Errorf("failed to determine log directory: %w", err)
		}
	}

	logFile := filepath.Join(logDir, logs.ServerLogFilename(serverName))

	// Defense-in-depth: logs.ServerLogFilename already sanitizes the (user-controlled)
	// server name to a single path element, but verify the resolved path stays inside
	// logDir before it reaches os.Stat/tail so a crafted name can never escape the log
	// directory (path-injection barrier).
	if !strings.HasPrefix(filepath.Clean(logFile), filepath.Clean(logDir)+string(os.PathSeparator)) {
		return fmt.Errorf("invalid server name: %s", serverName)
	}

	// Check if file exists
	if _, err := os.Stat(logFile); os.IsNotExist(err) {
		return fmt.Errorf("log file not found: %s (daemon may not have run yet)", logFile)
	}

	// Read last N lines using tail command
	cmd := exec.Command("tail", "-n", fmt.Sprintf("%d", upstreamLogsTail), logFile)
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("failed to read log file: %w", err)
	}

	fmt.Print(string(output))
	return nil
}

func runUpstreamLogsFollowMode(ctx context.Context, client *cliclient.Client, serverName string, logger *zap.Logger) error {
	fmt.Printf("Following logs for server '%s' (Ctrl+C to stop)...\n", serverName)

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	// Ring buffer to track recently seen lines and prevent unbounded memory growth
	const maxTrackedLines = 1000
	lastLines := make(map[string]bool)
	lineOrder := make([]string, 0, maxTrackedLines)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			logs, err := client.GetServerLogs(ctx, serverName, upstreamLogsTail)
			if err != nil {
				logger.Warn("Failed to fetch logs", zap.Error(err))
				continue
			}

			// Print only new lines
			for _, entry := range logs {
				// Format the log entry as a unique string for deduplication
				logLine := fmt.Sprintf("%s [%s] %s", entry.Timestamp.Format("2006-01-02 15:04:05"), entry.Level, entry.Message)

				if !lastLines[logLine] {
					fmt.Println(logLine)
					lastLines[logLine] = true
					lineOrder = append(lineOrder, logLine)

					// Implement ring buffer: remove oldest line if we exceed max
					if len(lineOrder) > maxTrackedLines {
						oldestLine := lineOrder[0]
						delete(lastLines, oldestLine)
						lineOrder = lineOrder[1:]
					}
				}
			}
		}
	}
}

func runUpstreamEnable(cmd *cobra.Command, args []string) error {
	if upstreamAll {
		if upstreamServerName != "" || len(args) > 0 {
			return fmt.Errorf("do not combine --all with a specific server")
		}
		return runUpstreamBulkAction("enable", upstreamForce)
	}
	serverName, err := resolveServerName(args, true)
	if err != nil {
		return err
	}
	return runUpstreamAction(serverName, "enable")
}

func runUpstreamDisable(cmd *cobra.Command, args []string) error {
	if upstreamAll {
		if upstreamServerName != "" || len(args) > 0 {
			return fmt.Errorf("do not combine --all with a specific server")
		}
		return runUpstreamBulkAction("disable", upstreamForce)
	}
	serverName, err := resolveServerName(args, true)
	if err != nil {
		return err
	}
	return runUpstreamAction(serverName, "disable")
}

func runUpstreamRestart(cmd *cobra.Command, args []string) error {
	if upstreamAll {
		if upstreamServerName != "" || len(args) > 0 {
			return fmt.Errorf("do not combine --all with a specific server")
		}
		return runUpstreamBulkAction("restart", false) // restart doesn't need confirmation
	}
	serverName, err := resolveServerName(args, true)
	if err != nil {
		return err
	}
	return runUpstreamAction(serverName, "restart")
}

func resolveServerName(args []string, allowAll bool) (string, error) {
	// Prefer --server, but allow positional for parity with other commands
	if upstreamServerName != "" && len(args) > 0 {
		if args[0] != upstreamServerName {
			return "", fmt.Errorf("specify server once, either as positional or with --server")
		}
	}

	if upstreamServerName != "" {
		return upstreamServerName, nil
	}

	if len(args) > 0 {
		return args[0], nil
	}

	if allowAll {
		return "", fmt.Errorf("server name required (or use --all)")
	}

	return "", fmt.Errorf("server name required")
}

// validateServerExists checks if a server exists in the configuration
func validateServerExists(cfg *config.Config, serverName string) error {
	for _, srv := range cfg.Servers {
		if srv.Name == serverName {
			return nil
		}
	}
	return fmt.Errorf("server '%s' not found in configuration", serverName)
}

// verbPast is the past form of an action verb ("enable" -> "enabled",
// "restart" -> "restarted").
func verbPast(verb string) string { return strings.TrimSuffix(verb, "e") + "ed" }

// verbProgressive is the -ing form of an action verb ("enable" -> "enabling").
func verbProgressive(verb string) string { return strings.TrimSuffix(verb, "e") + "ing" }

func runUpstreamAction(serverName, action string) error {
	// Create context with correlation ID and request source tracking
	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Load configuration
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		return err
	}

	// Validate server exists
	if err := validateServerExists(globalConfig, serverName); err != nil {
		return err
	}

	// Create logger
	logger, err := createUpstreamLogger(upstreamLogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating logger: %v\n", err)
		return err
	}

	// Require daemon for actions
	client, ok := newDaemonClient(globalConfig, logger.Sugar())
	if !ok {
		return fmt.Errorf("server actions require running daemon. Start with: mcpproxy serve")
	}

	fmt.Printf("Performing action '%s' on server '%s'...\n", action, serverName)

	err = client.ServerAction(ctx, serverName, action)
	if err != nil {
		return fmt.Errorf("failed to %s server: %w", action, err)
	}

	fmt.Printf("✅ Successfully %s server '%s'\n", verbPast(action), serverName)
	return nil
}

// runUpstreamToolAction toggles a single tool for a server via the daemon.
// The action verb ("enable"/"disable") is derived from `enabled` so the
// surface stays narrow.
func runUpstreamToolAction(serverName, toolName string, enabled bool) error {
	verb := "enable"
	if !enabled {
		verb = "disable"
	}

	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		return err
	}
	if err := validateServerExists(globalConfig, serverName); err != nil {
		return err
	}

	logger, err := createUpstreamLogger(upstreamLogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating logger: %v\n", err)
		return err
	}

	client, ok := newDaemonClient(globalConfig, logger.Sugar())
	if !ok {
		return fmt.Errorf("tool actions require running daemon. Start with: mcpproxy serve")
	}

	// "enabling" / "disabling" are ASCII, so an inline ASCII-only title-case
	// is fine here and avoids the deprecated strings.Title.
	doing := verbProgressive(verb)
	fmt.Printf("%s%s tool '%s' on server '%s'...\n", strings.ToUpper(doing[:1]), doing[1:], toolName, serverName)
	if err := client.SetToolEnabled(ctx, serverName, toolName, enabled); err != nil {
		return fmt.Errorf("failed to %s tool: %w", verb, err)
	}
	fmt.Printf("✅ Tool '%s' %s on server '%s'\n", toolName, verbPast(verb), serverName)
	return nil
}

// runUpstreamToolBulkAction enables or disables every known tool for a server.
func runUpstreamToolBulkAction(serverName string, enabled bool) error {
	verb := "enable-all"
	if !enabled {
		verb = "disable-all"
	}

	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		return err
	}
	if err := validateServerExists(globalConfig, serverName); err != nil {
		return err
	}

	logger, err := createUpstreamLogger(upstreamLogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating logger: %v\n", err)
		return err
	}

	client, ok := newDaemonClient(globalConfig, logger.Sugar())
	if !ok {
		return fmt.Errorf("tool actions require running daemon. Start with: mcpproxy serve")
	}

	fmt.Printf("Running tools %s on server '%s'...\n", verb, serverName)
	changed, err := client.SetAllToolsEnabled(ctx, serverName, enabled)
	if err != nil {
		return fmt.Errorf("failed to %s tools: %w", verb, err)
	}
	if changed == 0 {
		fmt.Printf("ℹ️  No tools changed (already in target state) on server '%s'\n", serverName)
		return nil
	}
	state := "enabled"
	if !enabled {
		state = "disabled"
	}
	fmt.Printf("✅ %d tool(s) %s on server '%s'\n", changed, state, serverName)
	return nil
}

// T081-T082: Updated to use new bulk operation endpoints
func runUpstreamBulkAction(action string, force bool) error {
	// Create context with correlation ID and request source tracking
	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	// Use a longer parent context (2 minutes) to allow multiple operations
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	// Load configuration
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		return err
	}

	// Create logger
	logger, err := createUpstreamLogger(upstreamLogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating logger: %v\n", err)
		return err
	}

	// Require daemon
	client, ok := newDaemonClient(globalConfig, logger.Sugar())
	if !ok {
		return fmt.Errorf("server actions require running daemon. Start with: mcpproxy serve")
	}

	// Get server count for confirmation
	servers, err := client.GetServers(ctx)
	if err != nil {
		return fmt.Errorf("failed to get server list: %w", err)
	}

	if len(servers) == 0 {
		fmt.Printf("⚠️  No servers configured\n")
		return nil
	}

	// Require confirmation for enable/disable --all
	if action == "enable" || action == "disable" {
		confirmed, err := confirmBulkAction(action, len(servers), force)
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Println("Operation cancelled")
			return nil
		}
	}

	// Call appropriate bulk operation endpoint
	var result *cliclient.BulkOperationResult
	switch action {
	case "restart":
		result, err = client.RestartAll(ctx)
	case "enable":
		result, err = client.EnableAll(ctx)
	case "disable":
		result, err = client.DisableAll(ctx)
	default:
		return fmt.Errorf("unknown bulk action: %s", action)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Bulk %s failed: %v\n", action, err)
		return err
	}

	// Display results
	actionTitle := action
	if len(action) > 0 {
		actionTitle = strings.ToUpper(action[:1]) + action[1:]
	}
	fmt.Printf("\n%s Operation Results:\n", actionTitle)
	fmt.Printf("  Total servers:      %d\n", result.Total)
	fmt.Printf("  ✅ Successful:      %d\n", result.Successful)
	fmt.Printf("  ❌ Failed:          %d\n", result.Failed)

	// Show errors if any
	if len(result.Errors) > 0 {
		fmt.Printf("\nErrors:\n")
		for serverName, errMsg := range result.Errors {
			fmt.Printf("  • %s: %s\n", serverName, errMsg)
		}
	}

	// Return error if any servers failed
	if result.Failed > 0 {
		return fmt.Errorf("%d server(s) failed to %s", result.Failed, action)
	}

	return nil
}

// runUpstreamAdd handles the 'upstream add' command
func runUpstreamAdd(cmd *cobra.Command, args []string) error {
	// Parse command-line arguments
	// Usage: add <name> [url] [-- command args...]
	if len(args) < 1 {
		return fmt.Errorf("server name is required")
	}

	serverName := args[0]

	// Validate server name (alphanumeric, hyphens, underscores, 1-64 chars)
	if err := validateServerName(serverName); err != nil {
		return err
	}

	// Check for -- separator to detect stdio mode
	var url string
	var stdioCmd []string
	dashDashIndex := cmd.ArgsLenAtDash()

	if dashDashIndex >= 0 {
		// Stdio mode: args before -- are name (and optionally url), args after are command
		preArgs := args[:dashDashIndex]
		stdioCmd = args[dashDashIndex:]

		if len(preArgs) > 1 {
			url = preArgs[1] // URL provided before --
		}
		if len(stdioCmd) == 0 {
			return fmt.Errorf("command required after '--'")
		}
	} else {
		// HTTP mode or auto-detect
		if len(args) > 1 {
			url = args[1]
		}
	}

	// Determine transport type
	transport := upstreamAddTransport
	if transport == "" {
		if len(stdioCmd) > 0 {
			transport = "stdio"
		} else if url != "" {
			transport = "streamable-http"
		}
	}

	// Validate based on transport
	if transport == "stdio" && len(stdioCmd) == 0 {
		return fmt.Errorf("command required for stdio transport (use -- to separate)")
	}
	if (transport == "http" || transport == "streamable-http") && url == "" {
		return fmt.Errorf("URL required for http transport")
	}

	// Parse headers (for HTTP)
	headers := make(map[string]string)
	for _, h := range upstreamAddHeaders {
		parts := strings.SplitN(h, ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid header format: %s (expected 'Name: value')", h)
		}
		headers[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
	}

	// Parse environment variables (for stdio)
	env := make(map[string]string)
	for _, e := range upstreamAddEnvs {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid env format: %s (expected 'KEY=value')", e)
		}
		env[parts[0]] = parts[1]
	}

	// GH #938: refuse a typo'd tier before anything is written, with the same
	// vocabulary the REST layer reports in its 400. Checked BEFORE the
	// secret-write block below: applySecretFlags writes to the OS keyring,
	// so validating trust-mode first means a typo'd tier can never orphan a
	// secret that was written only to have the whole add aborted moments
	// later (review round 1).
	if err := validateTrustModeFlag(upstreamAddTrustMode); err != nil {
		return err
	}

	// FR-065: --secret-env/--secret-header write to the OS keyring instead
	// of the config, under the shared per-kind ref name, and merge
	// ${keyring:<ref>} into the same env/headers maps above.
	resolver := config.BuildSecretResolverForKeyringCLI()
	var writtenSecretRefs []string
	if len(upstreamAddSecretEnvs) > 0 || len(upstreamAddSecretHeaders) > 0 {
		var err error
		writtenSecretRefs, err = applySecretFlags(resolver, serverName, upstreamAddSecretEnvs, upstreamAddSecretHeaders, env, headers)
		if err != nil {
			return err
		}
	}
	// Every return path below this point that does NOT end with the server
	// actually being added (a daemon/config-mode failure, or a
	// --if-not-exists skip telling the user "skipped" while the secret WAS
	// stored) must not leave an orphaned keyring entry behind — added is set
	// true only once runUpstreamAddDaemonMode/runUpstreamAddConfigMode
	// confirms a genuine add (review round 1).
	added := false
	defer func() {
		if !added {
			rollbackKeyringRefs(resolver, writtenSecretRefs)
		}
	}()

	// Build the request
	req := &cliclient.AddServerRequest{
		Name:       serverName,
		URL:        url,
		Headers:    headers,
		Env:        env,
		WorkingDir: upstreamAddWorkingDir,
		Protocol:   transport,
		TrustMode:  upstreamAddTrustMode,
	}

	// Set quarantine based on --no-quarantine flag
	if upstreamAddNoQuarantine {
		quarantined := false
		req.Quarantined = &quarantined
	}

	// For stdio, extract command and args
	if len(stdioCmd) > 0 {
		req.Command = stdioCmd[0]
		if len(stdioCmd) > 1 {
			req.Args = stdioCmd[1:]
		}
	}

	// Create context
	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Load configuration to get data dir
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}

	// Check if daemon is running
	if client, ok := newDaemonClient(globalConfig, nil); ok {
		wasAdded, addErr := runUpstreamAddDaemonMode(ctx, client, req)
		added = wasAdded
		return addErr
	}

	// Direct config file mode
	wasAdded, addErr := runUpstreamAddConfigMode(req, globalConfig)
	added = wasAdded
	return addErr
}

// outputSkipNotice prints a human skip notice (for --if-not-exists /
// --if-exists) to stderr and, in machine formats, emits a structured skip
// object on stdout so `-o json` consumers always receive parseable output.
func outputSkipNotice(notice string, payload map[string]interface{}) error {
	fmt.Fprintln(os.Stderr, notice)
	outputFormat := ResolveOutputFormat()
	if outputFormat == "json" || outputFormat == "yaml" {
		formatter, err := GetOutputFormatter()
		if err != nil {
			return err
		}
		formatted, err := formatter.Format(payload)
		if err != nil {
			return err
		}
		fmt.Println(formatted)
	}
	return nil
}

// runUpstreamAddDaemonMode returns (added, err): added is true only when the
// daemon actually created the server. A --if-not-exists skip (nil error,
// added=false) is deliberately distinguished from a genuine add so the
// caller (runUpstreamAdd) knows whether to roll back any --secret-env/
// --secret-header values it already wrote to the keyring for this request
// (review round 1: a skip must not leave the secret orphaned).
func runUpstreamAddDaemonMode(ctx context.Context, client *cliclient.Client, req *cliclient.AddServerRequest) (bool, error) {
	result, err := client.AddServer(ctx, req)
	if err != nil {
		// Check if it's "already exists" error and --if-not-exists is set
		if upstreamAddIfNotExists && strings.Contains(err.Error(), "already exists") {
			return false, outputSkipNotice(
				fmt.Sprintf("Server '%s' already exists (skipped)", req.Name),
				map[string]interface{}{"name": req.Name, "skipped": true},
			)
		}
		return false, outputError(output.NewStructuredError(output.ErrCodeOperationFailed, err.Error()).
			WithGuidance("Check the server name and configuration"), output.ErrCodeOperationFailed)
	}

	// Output success
	outputFormat := ResolveOutputFormat()
	if outputFormat == "json" || outputFormat == "yaml" {
		formatter, _ := GetOutputFormatter()
		output, _ := formatter.Format(result)
		fmt.Println(output)
	} else {
		fmt.Printf("✅ Added server '%s'\n", req.Name)
		switch needs, known := daemonServerNeedsReview(ctx, client, req.Name, result); {
		case needs:
			printQuarantineNextSteps(os.Stdout, req.Name, true, admitsOnCleanScan(req.TrustMode))
		case !known:
			// The state could not be read back; do not claim it is quarantined
			// or admitted, only say what to run if it is waiting for review.
			printConditionalNextSteps(os.Stdout, req.Name, true)
		}
	}

	return true, nil
}

// daemonServerNeedsReview reports whether the just-added server is waiting for
// review. POST /api/v1/servers answers with a ServerActionResponse that carries
// no quarantine state, so the real state is read back from the server list;
// the add result's own flag is only the fallback when that read fails.
func daemonServerNeedsReview(ctx context.Context, client *cliclient.Client, name string, result *cliclient.AddServerResult) (needs, known bool) {
	servers, err := client.GetServers(ctx)
	if err == nil {
		for _, srv := range servers {
			if n, _ := srv["name"].(string); n != name {
				continue
			}
			if q, _ := srv["quarantined"].(bool); q {
				return true, true
			}
			if h, ok := srv["health"].(map[string]interface{}); ok {
				if st, _ := h["admin_state"].(string); st == "quarantined" {
					return true, true
				}
				if st, _ := h["status"].(string); st == "needs_review" {
					return true, true
				}
			}
			return false, true
		}
	}
	// Readback failed or the server is not listed: only the add result's own
	// flag (normally absent) says anything.
	if result != nil && result.Quarantined {
		return true, true
	}
	return false, false
}

// printQuarantineNextSteps tells a terminal user how to review and admit a
// freshly added (quarantined) server using only CLI commands (ACT-02). With an
// explicit trust mode scan the approval is not theirs to give: mcpproxy scans
// the server and releases it on a clean scan, so the text says that (#2297).
func printQuarantineNextSteps(w io.Writer, name string, daemonRunning, releasedByScan bool) {
	if releasedByScan {
		fmt.Fprintf(w, "   ⚠️  '%s' is quarantined. Its trust mode is scan: the daemon scans it by itself, and a clean\n", name)
		fmt.Fprintln(w, "      offline baseline scan releases it without your approval. Until then you can approve it yourself.")
		fmt.Fprintln(w, "      To decide yourself, add servers without --trust-mode scan.")
	} else {
		fmt.Fprintf(w, "   ⚠️  '%s' is quarantined: its tools stay hidden and uncallable until you approve it.\n", name)
		fmt.Fprintln(w, "      A clean scan does not release it.")
	}
	fmt.Fprintln(w, "   Next steps:")
	printReviewSteps(w, name, daemonRunning)
}

// admitsOnCleanScan reports whether a server added with this trust mode is
// released by a clean scan (config.ServerConfig.AdmitsOnCleanScan).
func admitsOnCleanScan(trustMode string) bool {
	return (&config.ServerConfig{TrustMode: trustMode}).AdmitsOnCleanScan()
}

// printConditionalNextSteps is the guidance for when the server's admission
// state could not be read back after the add: it asserts neither quarantine
// nor admission.
func printConditionalNextSteps(w io.Writer, name string, daemonRunning bool) {
	fmt.Fprintf(w, "   Could not confirm whether '%s' needs review. New servers are usually quarantined.\n", name)
	fmt.Fprintln(w, "   If it is waiting for review:")
	printReviewSteps(w, name, daemonRunning)
}

func printReviewSteps(w io.Writer, name string, daemonRunning bool) {
	step := func(cmd, why string) { fmt.Fprintf(w, "     %-*s # %s\n", 36+len(name), cmd, why) }
	if !daemonRunning {
		step("mcpproxy serve", "start the daemon (review commands talk to it)")
	}
	step("mcpproxy review fetch "+name, "capture its tool definitions (if none yet)")
	step("mcpproxy review show "+name, "inspect the tools and scan verdicts")
	step("mcpproxy security scan "+name, "scan it (approval needs a scan result)")
	step("mcpproxy security report "+name, "read the scan report")
	step("mcpproxy review approve "+name+" --yes", "admit it (alias: mcpproxy security approve "+name+")")
	fmt.Fprintln(w, "   Or review it in the Web UI / macOS app.")
}

// runUpstreamAddConfigMode returns (added, err) — see runUpstreamAddDaemonMode.
func runUpstreamAddConfigMode(req *cliclient.AddServerRequest, globalConfig *config.Config) (bool, error) {
	// Check if server already exists
	for _, srv := range globalConfig.Servers {
		if srv.Name == req.Name {
			if upstreamAddIfNotExists {
				return false, outputSkipNotice(
					fmt.Sprintf("Server '%s' already exists (skipped)", req.Name),
					map[string]interface{}{"name": req.Name, "skipped": true},
				)
			}
			return false, fmt.Errorf("server '%s' already exists", req.Name)
		}
	}

	// Determine quarantine status. This MUST match the daemon path
	// (internal/httpapi POST /api/v1/servers), which derives the add-time
	// default from the trust tier via Config.QuarantineDefaultForServer — auto is
	// admitted unquarantined, scan|manual are quarantined on add (spec 086
	// FR-011). Hardcoding true here meant `upstream add --trust-mode auto`
	// produced a DIFFERENT server depending on whether the daemon happened to be
	// running. The explicit --no-quarantine/--quarantine flag still wins after.
	quarantined := globalConfig.QuarantineDefaultForServer(&config.ServerConfig{
		TrustMode: req.TrustMode,
	})
	if req.Quarantined != nil {
		quarantined = *req.Quarantined
	}

	// Create new server config
	newServer := &config.ServerConfig{
		Name:        req.Name,
		URL:         req.URL,
		Command:     req.Command,
		Args:        req.Args,
		Env:         req.Env,
		Headers:     req.Headers,
		WorkingDir:  req.WorkingDir,
		Protocol:    req.Protocol,
		Enabled:     true,
		Quarantined: quarantined,
		TrustMode:   req.TrustMode,
		OAuth:       req.OAuth,
	}
	if req.Quarantined != nil {
		// A stated --quarantine/--no-quarantine is written to the file as an
		// operator statement; otherwise SaveConfig drops quarantined:false
		// and the admission gate holds the server on the next start.
		newServer.MarkQuarantineExplicitlySet(true)
	}

	// Add to config
	globalConfig.Servers = append(globalConfig.Servers, newServer)

	// Save config
	configPath := upstreamConfigFilePath(globalConfig)
	if err := config.SaveConfig(globalConfig, configPath); err != nil {
		return false, fmt.Errorf("failed to save config: %w", err)
	}

	// Output success
	fmt.Printf("✅ Added server '%s' to config\n", req.Name)
	if quarantined {
		printQuarantineNextSteps(os.Stdout, req.Name, false, admitsOnCleanScan(req.TrustMode))
	}

	return true, nil
}

// runUpstreamRemove handles the 'upstream remove' command
func runUpstreamRemove(cmd *cobra.Command, args []string) error {
	serverName := args[0]

	// Create context
	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Load configuration
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}

	// Prompt for confirmation if not --yes
	if !upstreamRemoveYes {
		confirmed, err := promptConfirmation(fmt.Sprintf("Remove server '%s'?", serverName))
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Println("Operation cancelled")
			return nil
		}
	}

	// Check if daemon is running
	if client, ok := newDaemonClient(globalConfig, nil); ok {
		return runUpstreamRemoveDaemonMode(ctx, client, serverName)
	}

	// Direct config file mode
	return runUpstreamRemoveConfigMode(serverName, globalConfig)
}

func runUpstreamRename(_ *cobra.Command, args []string) error {
	from, to := args[0], args[1]
	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}
	client, ok := newDaemonClient(globalConfig, nil)
	if !ok {
		return outputError(output.NewStructuredError(output.ErrCodeOperationFailed, "renaming a server requires the running daemon").
			WithGuidance("The daemon moves the server's approvals and login to the new name; a hand edit of mcp_config.json drops them").
			WithRecoveryCommand("mcpproxy serve"), output.ErrCodeOperationFailed)
	}
	res, err := client.RenameServer(ctx, from, to)
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeOperationFailed, err.Error()).
			WithGuidance("Check the server name and that no profile, rule or token already names the new one"), output.ErrCodeOperationFailed)
	}
	outputFormat := ResolveOutputFormat()
	if outputFormat == "json" || outputFormat == "yaml" {
		formatter, _ := GetOutputFormatter()
		out, _ := formatter.Format(res)
		fmt.Println(out)
		return nil
	}
	fmt.Printf("✅ Renamed server '%s' to '%s'\n", from, to)
	if len(res.Profiles) > 0 {
		fmt.Printf("   Profiles updated: %s\n", strings.Join(res.Profiles, ", "))
	}
	return nil
}

func runUpstreamRemoveDaemonMode(ctx context.Context, client *cliclient.Client, serverName string) error {
	err := client.RemoveServer(ctx, serverName)
	if err != nil {
		// Check if it's "not found" error and --if-exists is set
		if upstreamRemoveIfExists && strings.Contains(err.Error(), "not found") {
			return outputSkipNotice(
				fmt.Sprintf("Server '%s' not found (skipped)", serverName),
				map[string]interface{}{"name": serverName, "skipped": true},
			)
		}
		return outputError(output.NewStructuredError(output.ErrCodeOperationFailed, err.Error()).
			WithGuidance("Check the server name"), output.ErrCodeOperationFailed)
	}

	// Output success
	outputFormat := ResolveOutputFormat()
	if outputFormat == "json" || outputFormat == "yaml" {
		formatter, _ := GetOutputFormatter()
		output, _ := formatter.Format(map[string]interface{}{
			"name":    serverName,
			"removed": true,
		})
		fmt.Println(output)
	} else {
		fmt.Printf("✅ Removed server '%s'\n", serverName)
	}

	return nil
}

func runUpstreamRemoveConfigMode(serverName string, globalConfig *config.Config) error {
	// Find and remove server
	found := false
	newServers := make([]*config.ServerConfig, 0, len(globalConfig.Servers))
	for _, srv := range globalConfig.Servers {
		if srv.Name == serverName {
			found = true
			continue
		}
		newServers = append(newServers, srv)
	}

	if !found {
		if upstreamRemoveIfExists {
			return outputSkipNotice(
				fmt.Sprintf("Server '%s' not found (skipped)", serverName),
				map[string]interface{}{"name": serverName, "skipped": true},
			)
		}
		return fmt.Errorf("server '%s' not found", serverName)
	}

	// Update config
	globalConfig.Servers = newServers

	// Save config
	configPath := upstreamConfigFilePath(globalConfig)
	if err := config.SaveConfig(globalConfig, configPath); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	fmt.Printf("✅ Removed server '%s' from config\n", serverName)
	return nil
}

// parseAddJSONRequest decodes the `upstream add-json` payload into an add
// request.
//
// trust_mode is decoded and validated here (GH #938): the previous anonymous
// struct had no such field, so `upstream add-json srv '{"url":…,
// "trust_mode":"scan"}'` reported success and persisted the fail-closed default
// — the operator believed the tier had been applied. A bogus value is refused
// with the same vocabulary every other write seam uses instead of being
// silently downgraded.
//
// The same happened to oauth, and to every other key the struct did not name,
// so any key outside addJSONKeys is now reported on stderr (the server is still
// added: refusing would break payloads that used to succeed), while an unknown
// key inside oauth is refused (oauth was never carried before). "type" (the Claude Desktop / VS Code spelling) is accepted as
// an alias for protocol so configs pasted from those clients still work.
func parseAddJSONRequest(serverName, jsonStr string) (*cliclient.AddServerRequest, error) {
	req, _, err := parseAddJSON(serverName, jsonStr)
	return req, err
}

// parseAddJSON is parseAddJSONRequest plus the sorted top-level keys it did not
// apply, so the caller can warn about them.
func parseAddJSON(serverName, jsonStr string) (*cliclient.AddServerRequest, []string, error) {
	s, unknown, err := configimport.ParseNativeServer([]byte(jsonStr), validateTrustModeFlag)
	if err != nil {
		return nil, nil, err
	}
	return &cliclient.AddServerRequest{
		Name:       serverName,
		URL:        s.URL,
		Command:    s.Command,
		Args:       s.Args,
		Headers:    s.Headers,
		Env:        s.Env,
		WorkingDir: s.WorkingDir,
		Protocol:   s.Protocol,
		TrustMode:  s.TrustMode,
		OAuth:      s.OAuth,
	}, unknown, nil
}

// addJSONUnknownKeysWarning is the stderr line for top-level keys add-json did
// not apply.
func addJSONUnknownKeysWarning(unknown []string) string {
	quoted := make([]string, len(unknown))
	for i, k := range unknown {
		quoted[i] = strconv.Quote(k)
	}
	return fmt.Sprintf("warning: ignored unsupported key(s) %s: add-json accepts only %s",
		strings.Join(quoted, ", "), strings.Join(addJSONKeys, ", "))
}

// addJSONKeys are the top-level keys `upstream add-json` understands.
var addJSONKeys = configimport.NativeServerKeys

// runUpstreamAddJSON handles the 'upstream add-json' command
func runUpstreamAddJSON(cmd *cobra.Command, args []string) error {
	serverName := args[0]
	jsonStr := args[1]

	// Validate server name
	if err := validateServerName(serverName); err != nil {
		return err
	}

	req, unknown, err := parseAddJSON(serverName, jsonStr)
	if err != nil {
		return err
	}
	if len(unknown) > 0 {
		fmt.Fprintln(os.Stderr, addJSONUnknownKeysWarning(unknown))
	}

	// Create context
	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Load configuration
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}

	// Check if daemon is running
	if client, ok := newDaemonClient(globalConfig, nil); ok {
		_, err := runUpstreamAddDaemonMode(ctx, client, req)
		return err
	}

	// Direct config file mode
	_, err = runUpstreamAddConfigMode(req, globalConfig)
	return err
}

// validateServerName validates server name format (alphanumeric, hyphens, underscores, 1-64 chars)
func validateServerName(name string) error {
	if len(name) == 0 {
		return fmt.Errorf("server name cannot be empty")
	}
	if len(name) > 64 {
		return fmt.Errorf("server name too long (max 64 characters)")
	}

	for i, c := range name {
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isAllowed := c == '-' || c == '_'
		if !isAlphaNum && !isAllowed {
			return fmt.Errorf("invalid character '%c' at position %d in server name (allowed: a-z, A-Z, 0-9, -, _)", c, i)
		}
	}

	return nil
}

// promptConfirmation prompts the user for yes/no confirmation
func promptConfirmation(message string) (bool, error) {
	fmt.Printf("%s [y/N]: ", message)
	var response string
	_, err := fmt.Scanln(&response)
	if err != nil {
		// If EOF or empty, treat as "no"
		return false, nil
	}

	response = strings.ToLower(strings.TrimSpace(response))
	return response == "y" || response == "yes", nil
}

// runUpstreamImport handles the 'upstream import' command
func runUpstreamImport(_ *cobra.Command, args []string) error {
	filePath := args[0]

	// Read file content
	content, err := os.ReadFile(filePath)
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeInvalidInput, fmt.Sprintf("failed to read file: %v", err)).
			WithGuidance("Check that the file exists and is readable"), output.ErrCodeInvalidInput)
	}

	// Build import options
	opts := &configimport.ImportOptions{
		Preview:        upstreamImportDryRun,
		SkipQuarantine: upstreamImportNoQuarantine,
		Now:            time.Now(),
	}

	// Parse format hint if provided
	if upstreamImportFormat != "" {
		format := parseImportFormat(upstreamImportFormat)
		if format == configimport.FormatUnknown {
			return outputError(output.NewStructuredError(output.ErrCodeInvalidInput, fmt.Sprintf("unknown format: %s", upstreamImportFormat)).
				WithGuidance("Valid formats: claude-desktop, claude-code, cursor, codex, gemini, mcpproxy"), output.ErrCodeInvalidInput)
		}
		opts.FormatHint = format
	}

	// Filter by server name if specified
	if upstreamImportServer != "" {
		opts.ServerNames = []string{upstreamImportServer}
	}

	// Load current configuration to check for existing servers
	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}

	// Build list of existing server names
	existingNames := make([]string, len(globalConfig.Servers))
	for i, srv := range globalConfig.Servers {
		existingNames[i] = srv.Name
	}
	opts.ExistingServers = existingNames
	// Never import the entry that points back at this instance's /mcp endpoint.
	opts.SelfListenAddrs = importSelfListenAddrs(globalConfig)

	// Run import
	result, err := configimport.Import(content, opts)
	if err != nil {
		// Check if it's a format detection error
		var importErr *configimport.ImportError
		if errors.As(err, &importErr) {
			return outputError(output.NewStructuredError(output.ErrCodeInvalidInput, importErr.Message).
				WithGuidance("Use --format to specify the configuration format"), output.ErrCodeInvalidInput)
		}
		return outputError(output.NewStructuredError(output.ErrCodeOperationFailed, err.Error()), output.ErrCodeOperationFailed)
	}

	// Apply once, before choosing a renderer. The parser's Imported slice is a
	// plan; only successful writes may be reported as imported after execution.
	planned := len(result.Imported)
	applied := 0
	var applyErr error
	if !upstreamImportDryRun && planned > 0 {
		var successful []*configimport.ImportedServer
		var failed []configimport.FailedServer
		successful, failed, applyErr = applyImportedServers(result.Imported, globalConfig)
		result.Imported = successful
		result.Failed = append(result.Failed, failed...)
		result.Summary.Imported = len(successful)
		result.Summary.Failed = len(result.Failed)
		applied = len(successful)
	}
	outcome := importOutcome{planned: planned, applied: applied, dryRun: upstreamImportDryRun}

	// Render the completed outcome even when some writes failed. Automation gets
	// the per-server failures on stdout and a nonzero exit status.
	outputFormat := ResolveOutputFormat()
	var outputErr error
	if outputFormat == "json" || outputFormat == "yaml" {
		outputErr = outputImportResultStructured(result, outcome)
	} else {
		outputErr = outputImportResultTable(result, outcome, upstreamImportNoQuarantine)
	}
	if outputErr != nil {
		return outputErr
	}
	if applyErr != nil {
		return applyErr
	}
	if result.Summary.Failed > 0 {
		if outcome.dryRun {
			return fmt.Errorf("validation failed for %d of %d source servers; no changes made", result.Summary.Failed, result.Summary.Total)
		}
		return fmt.Errorf("failed to import %d of %d servers", result.Summary.Failed, result.Summary.Total)
	}
	return nil
}

// importSelfListenAddrs returns the addresses the local mcpproxy answers on,
// for the import self-reference filter. The configured listen can differ from
// the running daemon's (`serve --listen` is a process-only override, and the
// file may have been edited since start), and Connect writes the LIVE address
// into client configs — so ask the daemon too when one is reachable.
func importSelfListenAddrs(cfg *config.Config) []string {
	addrs := []string{cfg.Listen}
	client, ok := newDaemonClient(cfg, nil)
	if !ok {
		return addrs
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	status, err := client.GetStatus(ctx)
	if err != nil {
		return addrs
	}
	if live, ok := status["listen_addr"].(string); ok && live != "" {
		addrs = append(addrs, live)
	}
	return addrs
}

// parseImportFormat converts a format string to ConfigFormat
func parseImportFormat(format string) configimport.ConfigFormat {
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
	default:
		return configimport.FormatUnknown
	}
}

type importOutcome struct {
	planned int
	applied int
	dryRun  bool
}

func importOutputSummary(result *configimport.ImportResult, outcome importOutcome) map[string]int {
	return map[string]int{
		"total": result.Summary.Total, "imported": result.Summary.Imported,
		"planned": outcome.planned, "applied": outcome.applied,
		"skipped": result.Summary.Skipped, "failed": result.Summary.Failed,
	}
}

// outputImportResultStructured outputs the import result in JSON/YAML format.
func outputImportResultStructured(result *configimport.ImportResult, outcome importOutcome) error {
	// Build output structure
	output := map[string]interface{}{
		"format":      result.Format,
		"format_name": result.FormatDisplayName,
		"summary":     importOutputSummary(result, outcome),
		"dry_run":     outcome.dryRun,
		"imported":    buildImportedServersOutput(result.Imported),
		"skipped":     result.Skipped,
		"failed":      result.Failed,
		"warnings":    result.Warnings,
	}

	formatter, err := GetOutputFormatter()
	if err != nil {
		return err
	}

	formatted, err := formatter.Format(output)
	if err != nil {
		return fmt.Errorf("failed to format output: %w", err)
	}

	fmt.Println(formatted)
	return nil
}

// buildImportedServersOutput builds the output structure for imported servers
func buildImportedServersOutput(imported []*configimport.ImportedServer) []map[string]interface{} {
	// Issue #1148, round 8: the import preview echoes the operator's source
	// file back as CLI JSON — a shape an agent pipes as readily as a human
	// reads. The shared LIVE rule leaves an ordinary command, path or URL
	// byte-identical and renders a credential as `••••<last2> (<N> chars)`, so
	// the operator can still verify that the secret imported and how long it
	// is without the value itself reaching stdout.
	result := make([]map[string]interface{}, len(imported))
	for i, s := range imported {
		view := oauth.RedactedConfigView("", s.Server)
		m := map[string]interface{}{
			"name":           s.Server.Name,
			"protocol":       s.Server.Protocol,
			"url":            viewOr(view, "url", s.Server.URL),
			"command":        viewOr(view, "command", s.Server.Command),
			"args":           oauth.LiveRedaction.Argv(s.Server.Args),
			"enabled":        s.Server.Enabled,
			"quarantined":    s.Server.Quarantined,
			"source_format":  s.SourceFormat,
			"original_name":  s.OriginalName,
			"fields_skipped": s.FieldsSkipped,
			"warnings":       s.Warnings,
			// Spec 109-b FR-040: same tags the Web UI preview shows, already
			// redacted by configimport.Import. `summary` follows below.
			"tags": s.Tags,
		}
		// Match the REST DTO's `omitempty` on summary: a malformed stdio
		// entry with neither command nor URL has an empty summary, which
		// REST omits, so the CLI must not emit `"summary": ""` either.
		if s.Summary != "" {
			m["summary"] = s.Summary
		}
		// Match the REST DTO's `omitempty` (internal/httpapi/import.go
		// ImportedServerResponse.Env/Headers): a server with nothing to
		// classify omits the key entirely instead of emitting `null`, so a
		// schema-sensitive consumer of `-o json` sees the same shape on
		// both surfaces for the same import.
		if len(s.EnvFields) > 0 {
			m["env"] = s.EnvFields
		}
		if len(s.HeaderFields) > 0 {
			m["headers"] = s.HeaderFields
		}
		result[i] = m
	}
	return result
}

// outputImportResultTable outputs the import result in table format
func outputImportResultTable(result *configimport.ImportResult, outcome importOutcome, noQuarantine bool) error {
	// Header
	if outcome.dryRun {
		fmt.Println("🔍 DRY RUN - No changes will be made")
		fmt.Println()
	}

	fmt.Printf("📁 Detected format: %s\n", result.FormatDisplayName)
	fmt.Println()

	// Summary
	fmt.Printf("Summary:\n")
	fmt.Printf("  Total servers found: %d\n", result.Summary.Total)
	fmt.Printf("  Planned:            %d\n", outcome.planned)
	fmt.Printf("  Applied:            %d\n", outcome.applied)
	fmt.Printf("  Skipped:            %d\n", result.Summary.Skipped)
	fmt.Printf("  Failed:             %d\n", result.Summary.Failed)
	fmt.Println()

	// Show imported servers
	if len(result.Imported) > 0 {
		if outcome.dryRun {
			fmt.Println("Servers to import:")
		} else {
			fmt.Println("Imported servers:")
		}

		for _, s := range result.Imported {
			statusIcon := "✅"
			if outcome.dryRun {
				statusIcon = "📋"
			}
			fmt.Printf("  %s %s (%s)\n", statusIcon, s.Server.Name, s.Server.Protocol)

			// Show warnings for this server
			if len(s.Warnings) > 0 {
				for _, w := range s.Warnings {
					fmt.Printf("      ⚠️  %s\n", w)
				}
			}

			// Show skipped fields
			if len(s.FieldsSkipped) > 0 {
				fmt.Printf("      ℹ️  Skipped fields: %s\n", strings.Join(s.FieldsSkipped, ", "))
			}
		}
		fmt.Println()
	}

	// Show skipped servers
	if len(result.Skipped) > 0 {
		fmt.Println("Skipped servers:")
		for _, s := range result.Skipped {
			reason := s.Reason
			switch reason {
			case "already_exists":
				reason = "already exists in config"
			case "filtered_out":
				reason = "not in --server filter"
			case configimport.SkipReasonSelfReference:
				reason = "points at this mcpproxy instance"
			}
			fmt.Printf("  ⏭️  %s (%s)\n", s.Name, reason)
		}
		fmt.Println()
	}

	// Show failed servers
	if len(result.Failed) > 0 {
		fmt.Println("Failed servers:")
		for _, s := range result.Failed {
			fmt.Printf("  ❌ %s: %s\n", s.Name, s.Details)
		}
		fmt.Println()
	}

	// Show global warnings
	if len(result.Warnings) > 0 {
		fmt.Println("Warnings:")
		for _, w := range result.Warnings {
			fmt.Printf("  ⚠️  %s\n", w)
		}
		fmt.Println()
	}

	if outcome.applied > 0 {
		if noQuarantine {
			fmt.Println("✅ Servers imported without quarantine. They are ready to use.")
		} else {
			fmt.Println("🔒 New servers are quarantined by default. Approve them in the web UI.")
		}
	}

	return nil
}

// applyImportedServers adds the imported servers to the configuration
func applyImportedServers(imported []*configimport.ImportedServer, globalConfig *config.Config) ([]*configimport.ImportedServer, []configimport.FailedServer, error) {
	// Create context
	ctx := reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Check if daemon is running
	if client, ok := newDaemonClient(globalConfig, nil); ok {
		return applyImportedServersDaemonMode(ctx, client, imported)
	}

	// Direct config file mode
	if err := applyImportedServersConfigMode(imported, globalConfig); err != nil {
		failed := make([]configimport.FailedServer, 0, len(imported))
		for _, s := range imported {
			failed = append(failed, configimport.FailedServer{Name: s.Server.Name, Error: "apply_failed", Details: err.Error()})
		}
		return nil, failed, err
	}
	return imported, nil, nil
}

// applyImportedServersDaemonMode adds servers via the daemon
func applyImportedServersDaemonMode(ctx context.Context, client *cliclient.Client, imported []*configimport.ImportedServer) ([]*configimport.ImportedServer, []configimport.FailedServer, error) {
	var applied []*configimport.ImportedServer
	var failed []configimport.FailedServer
	for _, s := range imported {
		req := &cliclient.AddServerRequest{
			Name:       s.Server.Name,
			URL:        s.Server.URL,
			Command:    s.Server.Command,
			Args:       s.Server.Args,
			Env:        s.Server.Env,
			Headers:    s.Server.Headers,
			WorkingDir: s.Server.WorkingDir,
			Protocol:   s.Server.Protocol,
			OAuth:      s.Server.OAuth,
		}

		// The daemon turns a server on unless the request says otherwise.
		enabled := s.Server.Enabled
		req.Enabled = &enabled

		// Use the quarantine state from the import result (controlled by --no-quarantine flag)
		quarantined := s.Server.Quarantined
		req.Quarantined = &quarantined

		_, err := client.AddServer(ctx, req)
		if err != nil {
			failed = append(failed, configimport.FailedServer{Name: s.Server.Name, Error: "apply_failed", Details: err.Error()})
			continue
		}
		applied = append(applied, s)
	}
	if len(failed) > 0 {
		return applied, failed, fmt.Errorf("failed to import %d of %d servers", len(failed), len(imported))
	}
	return applied, nil, nil
}

// runUpstreamInspect handles the 'upstream inspect' command (Spec 032)
func runUpstreamInspect(_ *cobra.Command, args []string) error {
	serverName := args[0]

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}

	logger, err := createUpstreamLogger("warn")
	if err != nil {
		return outputError(err, output.ErrCodeOperationFailed)
	}

	client, ok := newDaemonClient(globalConfig, logger.Sugar())
	if !ok {
		return fmt.Errorf("mcpproxy daemon is not running. Start it with: mcpproxy serve")
	}

	// If a specific tool is requested, show the diff
	if upstreamInspectTool != "" {
		record, err := client.GetToolDiff(ctx, serverName, upstreamInspectTool)
		if err != nil {
			return cliError("failed to get tool diff", err)
		}

		outputFormat := ResolveOutputFormat()
		if outputFormat == "json" || outputFormat == "yaml" {
			formatter, fmtErr := GetOutputFormatter()
			if fmtErr != nil {
				return fmtErr
			}
			result, fmtErr := formatter.Format(record)
			if fmtErr != nil {
				return fmtErr
			}
			fmt.Println(result)
			return nil
		}

		// Table format: show detailed diff
		fmt.Printf("Tool Diff: %s:%s\n", serverName, record.ToolName)
		fmt.Printf("Status: %s\n\n", record.Status)
		fmt.Printf("--- Previous Description ---\n%s\n\n", record.PreviousDescription)
		fmt.Printf("+++ Current Description ---\n%s\n\n", record.CurrentDescription)
		if record.PreviousSchema != "" || record.CurrentSchema != "" {
			fmt.Printf("--- Previous Schema ---\n%s\n\n", record.PreviousSchema)
			fmt.Printf("+++ Current Schema ---\n%s\n", record.CurrentSchema)
		}
		return nil
	}

	// List all tool approvals for this server
	records, err := client.GetToolApprovals(ctx, serverName)
	if err != nil {
		return cliError("failed to get tool approvals", err)
	}

	if len(records) == 0 {
		fmt.Printf("No tool approval records found for server '%s'\n", serverName)
		return nil
	}

	outputFormat := ResolveOutputFormat()
	if outputFormat == "json" || outputFormat == "yaml" {
		formatter, fmtErr := GetOutputFormatter()
		if fmtErr != nil {
			return fmtErr
		}
		result, fmtErr := formatter.Format(records)
		if fmtErr != nil {
			return fmtErr
		}
		fmt.Println(result)
		return nil
	}

	// Table format
	headers := []string{"TOOL", "STATUS", "HASH", "DESCRIPTION"}
	var rows [][]string
	pendingCount, changedCount, approvedCount := 0, 0, 0
	for _, r := range records {
		status := r.Status
		switch status {
		case "pending":
			pendingCount++
		case "changed":
			changedCount++
		case "approved":
			approvedCount++
		}

		desc := truncateCell(r.Description, 60)

		hash := r.Hash
		if len(hash) > 12 {
			hash = hash[:12]
		}

		rows = append(rows, []string{r.ToolName, status, hash, desc})
	}

	formatter, fmtErr := GetOutputFormatter()
	if fmtErr != nil {
		return fmtErr
	}
	result, fmtErr := formatter.FormatTable(headers, rows)
	if fmtErr != nil {
		return fmtErr
	}
	fmt.Print(result)
	fmt.Printf("\nSummary: %d approved, %d pending, %d changed (total: %d)\n", approvedCount, pendingCount, changedCount, len(records))

	if pendingCount > 0 || changedCount > 0 {
		fmt.Printf("\nTo approve all tools: mcpproxy upstream approve %s\n", serverName)
		if changedCount > 0 {
			fmt.Printf("To inspect changes:   mcpproxy upstream inspect %s --tool <name>\n", serverName)
		}
	}

	return nil
}

// runUpstreamApprove handles the 'upstream approve' command (Spec 032)
func runUpstreamApprove(_ *cobra.Command, args []string) error {
	serverName := args[0]
	toolNames := args[1:]

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return outputError(output.NewStructuredError(output.ErrCodeConfigNotFound, err.Error()).
			WithGuidance("Check that your config file exists and is valid").
			WithRecoveryCommand("mcpproxy doctor"), output.ErrCodeConfigNotFound)
	}

	logger, err := createUpstreamLogger("warn")
	if err != nil {
		return outputError(err, output.ErrCodeOperationFailed)
	}

	client, ok := newDaemonClient(globalConfig, logger.Sugar())
	if !ok {
		return fmt.Errorf("mcpproxy daemon is not running. Start it with: mcpproxy serve")
	}

	approveAll := len(toolNames) == 0
	count, err := client.ApproveTools(ctx, serverName, toolNames, approveAll)
	if err != nil {
		return cliError("failed to approve tools", err)
	}

	outputFormat := ResolveOutputFormat()
	if outputFormat == "json" || outputFormat == "yaml" {
		formatter, fmtErr := GetOutputFormatter()
		if fmtErr != nil {
			return fmtErr
		}
		result, fmtErr := formatter.Format(map[string]interface{}{
			"server_name": serverName,
			"approved":    count,
			"tools":       toolNames,
		})
		if fmtErr != nil {
			return fmtErr
		}
		fmt.Println(result)
		return nil
	}

	if approveAll {
		fmt.Printf("Approved %d tools for server '%s'\n", count, serverName)
	} else {
		fmt.Printf("Approved %d tool(s) for server '%s': %s\n", count, serverName, strings.Join(toolNames, ", "))
	}

	return nil
}

// applyImportedServersConfigMode adds servers directly to the config file
func applyImportedServersConfigMode(imported []*configimport.ImportedServer, globalConfig *config.Config) error {
	// Add all imported servers to config
	for _, s := range imported {
		globalConfig.Servers = append(globalConfig.Servers, s.Server)
	}

	// Save config
	configPath := upstreamConfigFilePath(globalConfig)
	if err := config.SaveConfig(globalConfig, configPath); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	return nil
}

// runUpstreamPatch handles the 'upstream patch' command. Translates the
// repeatable --header / --env / --header-remove / --env-remove flags into
// a JSON Merge Patch (RFC 7396) body and POSTs it to PATCH /api/v1/servers/{name}.
//
// Upserts encode as {"headers": {"X-Foo": "bar"}}; deletes encode as
// {"headers": {"X-Stale": null}}. Both shapes go through encoding/json
// (`map[string]*string`) where a nil pointer renders as the literal
// `null` token — verified by the backend's PATCH tests.
// upstreamPatchInput is everything `upstream patch` reads from the command
// line, kept apart from the cobra globals so the body can be built and tested
// without a daemon.
type upstreamPatchInput struct {
	Headers      []string
	HeaderRemove []string
	Envs         []string
	EnvRemove    []string
	InitTimeout  string
	// Command is --command; CommandSet tells an explicit empty value (an
	// error) from an omitted flag.
	Command    string
	CommandSet bool
	// Args is --arg (repeatable); ClearArgs is --clear-args.
	Args      []string
	ClearArgs bool
	// CommandLine is everything after `--`: the new command and its arguments.
	CommandLine []string
	// OAuthJSON is --oauth-json: the whole oauth block, which replaces the
	// stored one.
	OAuthJSON string
	// OAuthJSONSet is whether --oauth-json was given at all, so an empty
	// value (an unset shell variable) is refused instead of ignored.
	OAuthJSONSet bool
}

// splitUpstreamPatchArgs separates the server name from the optional command
// line after `--`. dash is cobra's ArgsLenAtDash: -1 when `--` was not used.
//
// A server name may start with a dash, and the only way to pass one is behind
// `--` (`upstream patch --env A=b -- -name`). That form predates the command
// line and keeps its meaning: a single argument after a leading `--` is the
// name, never a command.
func splitUpstreamPatchArgs(args []string, dash int) (name string, commandLine []string, err error) {
	before := args
	switch {
	case dash == 0 && len(args) == 1:
		// `-- <name>`: the name alone.
	case dash >= 0:
		before = args[:dash]
		commandLine = args[dash:]
	}
	if len(before) != 1 {
		return "", nil, fmt.Errorf("exactly one server name is required before any `--` (got %d)", len(before))
	}
	name = strings.TrimSpace(before[0])
	if name == "" {
		return "", nil, fmt.Errorf("server name is required")
	}
	if dash > 0 && len(commandLine) == 0 {
		return "", nil, fmt.Errorf("a command is required after --")
	}
	return name, commandLine, nil
}

// buildUpstreamPatchBody turns the flags into the PATCH /api/v1/servers/{id}
// body and a short summary of what it changes. The summary never repeats a
// value: headers, env values and arguments can all carry credentials.
func buildUpstreamPatchBody(in upstreamPatchInput) (body map[string]interface{}, summary []string, err error) {
	initTimeout := strings.TrimSpace(in.InitTimeout)
	if len(in.Headers) == 0 && len(in.HeaderRemove) == 0 &&
		len(in.Envs) == 0 && len(in.EnvRemove) == 0 && initTimeout == "" &&
		!in.CommandSet && len(in.Args) == 0 && !in.ClearArgs && len(in.CommandLine) == 0 && !in.OAuthJSONSet {
		return nil, nil, fmt.Errorf("at least one of --command / --arg / --clear-args / `-- command args...` / --header / --header-remove / --env / --env-remove / --init-timeout / --oauth-json must be specified")
	}

	// Validate --init-timeout locally so we fail fast with a clear message
	// before hitting the daemon (the backend re-validates the bounds).
	if initTimeout != "" {
		if _, perr := time.ParseDuration(initTimeout); perr != nil {
			return nil, nil, fmt.Errorf("invalid --init-timeout %q: %v (expected a duration like '120s' or '3m')", initTimeout, perr)
		}
	}

	body = map[string]interface{}{}

	// Command and arguments (issue #2008). `args` REPLACES the stored vector,
	// so it is sent only when the caller asked for it; an explicit empty array
	// clears it, while an omitted key leaves it alone.
	switch {
	case len(in.CommandLine) > 0:
		if in.CommandSet || len(in.Args) > 0 || in.ClearArgs {
			return nil, nil, fmt.Errorf("`-- command args...` cannot be combined with --command, --arg or --clear-args; use one form")
		}
		// The command is stored as given: a path is not ours to trim.
		command := in.CommandLine[0]
		if strings.TrimSpace(command) == "" {
			return nil, nil, fmt.Errorf("command after -- must not be empty")
		}
		rest := append([]string{}, in.CommandLine[1:]...)
		body["command"] = command
		body["args"] = rest
		summary = append(summary, "command set")
		if len(rest) > 0 {
			summary = append(summary, fmt.Sprintf("%d arg(s) set", len(rest)))
		} else {
			summary = append(summary, "args cleared")
		}
	default:
		if in.CommandSet {
			if strings.TrimSpace(in.Command) == "" {
				return nil, nil, fmt.Errorf("--command must not be empty")
			}
			body["command"] = in.Command
			summary = append(summary, "command set")
		}
		if len(in.Args) > 0 && in.ClearArgs {
			return nil, nil, fmt.Errorf("--arg and --clear-args conflict; pick one")
		}
		if len(in.Args) > 0 {
			body["args"] = append([]string{}, in.Args...)
			summary = append(summary, fmt.Sprintf("%d arg(s) set", len(in.Args)))
		}
		if in.ClearArgs {
			body["args"] = []string{}
			summary = append(summary, "args cleared")
		}
	}

	headers := map[string]*string{}
	for _, h := range in.Headers {
		parts := strings.SplitN(h, ":", 2)
		if len(parts) != 2 {
			return nil, nil, fmt.Errorf("invalid --header format: %q (expected 'Name: value')", h)
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		if key == "" {
			return nil, nil, fmt.Errorf("invalid --header: empty header name in %q", h)
		}
		headers[key] = &val
	}
	for _, k := range in.HeaderRemove {
		key := strings.TrimSpace(k)
		if key == "" {
			return nil, nil, fmt.Errorf("invalid --header-remove: empty name")
		}
		if _, dupe := headers[key]; dupe {
			return nil, nil, fmt.Errorf("--header and --header-remove for %q conflict; pick one", key)
		}
		headers[key] = nil // JSON Merge Patch: null = delete
	}

	envs := map[string]*string{}
	for _, e := range in.Envs {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) != 2 {
			return nil, nil, fmt.Errorf("invalid --env format: %q (expected 'KEY=value')", e)
		}
		key := strings.TrimSpace(parts[0])
		val := parts[1]
		if key == "" {
			return nil, nil, fmt.Errorf("invalid --env: empty key in %q", e)
		}
		envs[key] = &val
	}
	for _, k := range in.EnvRemove {
		key := strings.TrimSpace(k)
		if key == "" {
			return nil, nil, fmt.Errorf("invalid --env-remove: empty name")
		}
		if _, dupe := envs[key]; dupe {
			return nil, nil, fmt.Errorf("--env and --env-remove for %q conflict; pick one", key)
		}
		envs[key] = nil
	}

	if len(headers) > 0 {
		body["headers"] = headers
	}
	if len(envs) > 0 {
		body["env"] = envs
	}
	if initTimeout != "" {
		body["init_timeout"] = initTimeout
	}
	switch {
	case !in.OAuthJSONSet:
	case strings.TrimSpace(in.OAuthJSON) == "":
		return nil, nil, fmt.Errorf("--oauth-json is empty: give a JSON object, or null to remove the block")
	case strings.TrimSpace(in.OAuthJSON) == "null":
		body["oauth"] = nil // the backend deletes the block
		summary = append(summary, "oauth removed")
	default:
		var oauthBlock map[string]interface{}
		if err := json.Unmarshal([]byte(in.OAuthJSON), &oauthBlock); err != nil || oauthBlock == nil {
			return nil, nil, fmt.Errorf("invalid --oauth-json: expected a JSON object, or null to remove the block")
		}
		if err := oauth.CheckOAuthWriteKeys(json.RawMessage(in.OAuthJSON)); err != nil {
			return nil, nil, fmt.Errorf("invalid --oauth-json: %w", err)
		}
		body["oauth"] = oauthBlock
		summary = append(summary, "oauth replaced")
	}

	if n := len(in.Headers); n > 0 {
		summary = append(summary, fmt.Sprintf("%d header(s) set", n))
	}
	if n := len(in.HeaderRemove); n > 0 {
		summary = append(summary, fmt.Sprintf("%d header(s) removed", n))
	}
	if n := len(in.Envs); n > 0 {
		summary = append(summary, fmt.Sprintf("%d env var(s) set", n))
	}
	if n := len(in.EnvRemove); n > 0 {
		summary = append(summary, fmt.Sprintf("%d env var(s) removed", n))
	}
	if initTimeout != "" {
		summary = append(summary, fmt.Sprintf("init_timeout=%s", initTimeout))
	}
	return body, summary, nil
}

func runUpstreamPatch(cmd *cobra.Command, args []string) error {
	serverName, commandLine, err := splitUpstreamPatchArgs(args, cmd.ArgsLenAtDash())
	if err != nil {
		return err
	}

	body, summary, err := buildUpstreamPatchBody(upstreamPatchInput{
		Headers:      upstreamPatchHeaders,
		HeaderRemove: upstreamPatchHeaderRemove,
		Envs:         upstreamPatchEnvs,
		EnvRemove:    upstreamPatchEnvRemove,
		InitTimeout:  upstreamPatchInitTimeout,
		Command:      upstreamPatchCommand,
		CommandSet:   cmd.Flags().Changed("command"),
		Args:         upstreamPatchArgs,
		ClearArgs:    upstreamPatchClearArgs,
		CommandLine:  commandLine,
		OAuthJSON:    upstreamPatchOAuthJSON,
		OAuthJSONSet: cmd.Flags().Changed("oauth-json"),
	})
	if err != nil {
		return err
	}

	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal patch body: %w", err)
	}

	ctx, cancel := context.WithTimeout(reqcontext.WithMetadata(context.Background(), reqcontext.SourceCLI), 15*time.Second)
	defer cancel()

	globalConfig, err := loadUpstreamConfig()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	logger, err := createUpstreamLogger("warn")
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}
	client, ok := newDaemonClient(globalConfig, logger.Sugar())
	if !ok {
		return fmt.Errorf("mcpproxy daemon is not running — start it with `mcpproxy serve` first; the `patch` subcommand requires a live backend so configuration changes are applied with full deep-merge semantics and propagated to running upstream connections immediately. Editing the config file by hand only works while the daemon is offline")
	}

	if err := client.PatchServer(ctx, serverName, bodyBytes); err != nil {
		return err
	}

	fmt.Printf("✅ Patched %s", serverName)
	if len(summary) > 0 {
		fmt.Printf(": %s", strings.Join(summary, ", "))
	}
	fmt.Println()
	return nil
}

// viewOr reads one string leaf out of a redacted server view (see
// oauth.RedactedConfigView), falling back to the raw value when the key was
// omitted — every string field of config.ServerConfig is `omitempty`, and an
// empty value carries no secret.
func viewOr(view map[string]interface{}, key, fallback string) string {
	if v, ok := view[key].(string); ok {
		return v
	}
	return fallback
}

// firstServerHint is the empty-state next step for `mcpproxy upstream list`
// on an install with no servers (Spec 126 US2, CLI surface). It suggests one
// credential-free reference server through the catalog door, in the Spec 126
// FR-002 starter order (time, then sequentialthinking), choosing the first
// whose launcher this machine has. The catalog door applies quarantine, trust
// mode and the admission scan exactly as for any catalog add; the hint itself
// adds, runs and approves nothing. lookPath is exec.LookPath in production.
func firstServerHint(lookPath func(string) (string, error), daemonRunning bool) string {
	var b strings.Builder
	b.WriteString("\nNo upstream servers yet. Next steps:\n")
	if !daemonRunning {
		b.WriteString("  mcpproxy serve                                      # start the core first (catalog add and review need it)\n")
	}
	has := func(name string) bool { _, err := lookPath(name); return err == nil }
	switch {
	case has("uvx"):
		b.WriteString("  mcpproxy catalog add reference/time                 # reference server, no credentials (runs: uvx mcp-server-time)\n")
	case has("npx"):
		b.WriteString("  mcpproxy catalog add reference/sequentialthinking   # reference server, no credentials (runs: npx -y @modelcontextprotocol/server-sequential-thinking)\n")
	default:
		b.WriteString("  (local reference servers need uv (uvx) or Node.js (npx); neither is on PATH)\n")
	}
	b.WriteString("  mcpproxy upstream add <name> <url>                  # any remote MCP server\n")
	b.WriteString("  mcpproxy catalog search <query>                     # browse the catalog\n")
	b.WriteString("New servers are quarantined and scanned; inspect one with 'mcpproxy review show <name>' and admit it with 'mcpproxy review approve <name> --yes'.\n")
	return b.String()
}

// upstreamListOrigin says where `upstream list` got its servers, which
// decides whether an empty list means an empty install (first-server hint).
type upstreamListOrigin int

const (
	// listOriginDaemonAdmin: the daemon, as an administrator (socket or the
	// instance API key). An empty list is an empty install.
	listOriginDaemonAdmin upstreamListOrigin = iota
	// listOriginConfig: no daemon; the config file. An empty list is an empty
	// install, but the core must be started before catalog add / review.
	listOriginConfig
	// listOriginDaemonScoped: the daemon, as an agent token. The list holds
	// only the servers the token may see, so an empty one says nothing about
	// the install, and adding servers is not the token's operation.
	listOriginDaemonScoped
)

// upstreamListSource is set by the two list paths before outputServers.
var upstreamListSource = listOriginDaemonAdmin
