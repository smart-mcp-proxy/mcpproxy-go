package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/cli"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

var (
	authCmd = &cobra.Command{
		Use:   "auth",
		Short: "Authentication management commands",
		Long:  "Commands for managing OAuth authentication with upstream MCP servers",
	}

	authLoginCmd = &cobra.Command{
		Use:   "login",
		Short: "Manually authenticate with an OAuth-enabled server",
		Long: `Manually trigger OAuth authentication flow for a specific upstream server or all servers.
This is useful when:
- A server requires OAuth but automatic attempts have been rate limited
- You want to authenticate proactively before using server tools
- OAuth tokens have expired and need refreshing
- Multiple servers need re-authentication

The command will open your default browser for OAuth authorization.
With --no-browser (or HEADLESS set in this command's environment) no browser
opens: the authorization URL is printed for you to open, for example in
another browser profile or account. With 'mcpproxy serve' running
the request goes to the daemon for this login only.
Use --all to authenticate all servers that require OAuth (confirmation prompt unless --force is used).

Examples:
  mcpproxy auth login --server=Sentry-2
  mcpproxy auth login --all
  mcpproxy auth login --all --force
  mcpproxy auth login --server=github-server --no-browser
  mcpproxy auth login --server=github-server --log-level=debug
  mcpproxy auth login --server=google-calendar --timeout=5m`,
		RunE: runAuthLogin,
	}

	authStatusCmd = &cobra.Command{
		Use:   "status",
		Short: "Check authentication status for servers",
		Long: `Check the OAuth authentication status for one or all upstream servers.
Shows whether servers are authenticated, have expired tokens, or require authentication.

Examples:
  mcpproxy auth status --server=Sentry-2
  mcpproxy auth status --all
  mcpproxy auth status`,
		RunE: runAuthStatus,
	}

	authLogoutCmd = &cobra.Command{
		Use:   "logout",
		Short: "Clear OAuth token and disconnect from a server",
		Long: `Clear OAuth authentication token and disconnect from a specific upstream server.
This is useful when:
- You want to revoke access to an OAuth-enabled server
- You need to re-authenticate with different credentials
- Troubleshooting authentication issues

The command clears the stored OAuth token and disconnects the server.
You will need to re-authenticate before using the server's tools again.

Examples:
  mcpproxy auth logout --server=Sentry-2
  mcpproxy auth logout --server=github-server --log-level=debug`,
		RunE: runAuthLogout,
	}

	// Command flags for auth commands
	authServerName string
	authLogLevel   string
	authConfigPath string
	authTimeout    time.Duration
	authAll        bool
	authForce      bool
	authNoBrowser  bool
)

// GetAuthCommand returns the auth command for adding to the root command
func GetAuthCommand() *cobra.Command {
	return authCmd
}

func init() {
	// Add subcommands to auth command
	authCmd.AddCommand(authLoginCmd)
	authCmd.AddCommand(authStatusCmd)
	authCmd.AddCommand(authLogoutCmd)

	// Define flags for auth login command
	authLoginCmd.Flags().StringVarP(&authServerName, "server", "s", "", "Server name to authenticate with")
	authLoginCmd.Flags().BoolVar(&authAll, "all", false, "Authenticate all servers that require OAuth")
	authLoginCmd.Flags().BoolVar(&authForce, "force", false, "Skip the confirmation prompt (--all, or a sign-in page the server asked for)")
	authLoginCmd.Flags().BoolVar(&authNoBrowser, "no-browser", false, "Open no browser: print the authorization URL to open yourself (also when HEADLESS is set)")
	authLoginCmd.Flags().StringVarP(&authLogLevel, "log-level", "l", "info", "Log level (trace, debug, info, warn, error)")
	addConfigFlag(authLoginCmd.Flags(), &authConfigPath, "Path to MCP configuration file (default: ~/.mcpproxy/mcp_config.json)")
	authLoginCmd.Flags().DurationVar(&authTimeout, "timeout", 5*time.Minute, "Authentication timeout")

	// Define flags for auth status command
	authStatusCmd.Flags().StringVarP(&authServerName, "server", "s", "", "Server name to check status for (optional)")
	authStatusCmd.Flags().StringVarP(&authLogLevel, "log-level", "l", "info", "Log level (trace, debug, info, warn, error)")
	addConfigFlag(authStatusCmd.Flags(), &authConfigPath, "Path to MCP configuration file (default: ~/.mcpproxy/mcp_config.json)")
	authStatusCmd.Flags().BoolVar(&authAll, "all", false, "Show status for all servers")

	// Define flags for auth logout command
	authLogoutCmd.Flags().StringVarP(&authServerName, "server", "s", "", "Server name to logout from (required)")
	authLogoutCmd.Flags().StringVarP(&authLogLevel, "log-level", "l", "info", "Log level (trace, debug, info, warn, error)")
	addConfigFlag(authLogoutCmd.Flags(), &authConfigPath, "Path to MCP configuration file (default: ~/.mcpproxy/mcp_config.json)")
	authLogoutCmd.Flags().DurationVar(&authTimeout, "timeout", 30*time.Second, "Logout timeout")

	// Mark required flags
	// Note: auth login doesn't mark --server as required because --all can be used instead
	err := authLogoutCmd.MarkFlagRequired("server")
	if err != nil {
		panic(fmt.Sprintf("Failed to mark server flag as required: %v", err))
	}

	// Add examples
	authLoginCmd.Example = `  # Authenticate with Sentry-2 server
  mcpproxy auth login --server=Sentry-2

  # Authenticate all servers that require OAuth
  mcpproxy auth login --all

  # Authenticate all servers without confirmation prompt
  mcpproxy auth login --all --force

  # Print the authorization URL instead of opening a browser
  mcpproxy auth login --server=github-server --no-browser

  # Authenticate with debug logging
  mcpproxy auth login --server=github-server --log-level=debug

  # Authenticate with custom timeout
  mcpproxy auth login --server=google-calendar --timeout=10m`

	authStatusCmd.Example = `  # Check status for specific server
  mcpproxy auth status --server=Sentry-2

  # Check status for all servers
  mcpproxy auth status --all

  # Check status with debug logging
  mcpproxy auth status --all --log-level=debug`

	authLogoutCmd.Example = `  # Logout from Sentry-2 server
  mcpproxy auth logout --server=Sentry-2

  # Logout with debug logging
  mcpproxy auth logout --server=github-server --log-level=debug`
}

func runAuthLogin(cmd *cobra.Command, _ []string) error {
	// Validate flags: either --server or --all must be provided (but not both)
	if authAll && authServerName != "" {
		return fmt.Errorf("cannot use both --server and --all flags together")
	}
	if !authAll && authServerName == "" {
		return fmt.Errorf("either --server or --all flag is required")
	}

	// After validation, silence usage for operational errors
	cmd.SilenceUsage = true

	ctx, cancel := context.WithTimeout(context.Background(), authTimeout)
	defer cancel()

	// Load configuration to get data directory
	cfg, err := loadAuthConfig()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	noBrowser := loginNoBrowser(authNoBrowser)

	// Handle --all flag: authenticate all servers
	if authAll {
		return runAuthLoginAll(ctx, cfg, noBrowser)
	}

	// Handle single server authentication
	// Check if daemon is running (socket first, then TCP fallback) and use client mode
	if client, ok := newDaemonClient(cfg, nil); ok {
		return runAuthLoginClientMode(ctx, client, authServerName, noBrowser)
	}

	// No daemon detected, use standalone mode
	return runAuthLoginStandalone(ctx, authServerName, noBrowser)
}

// loginNoBrowser reports whether this login opens no browser: --no-browser,
// or HEADLESS set in the CLI's own environment (GH #2282: with a daemon the
// login runs there, and the daemon's environment is not the CLI's, so the
// CLI carries the request to it).
func loginNoBrowser(flag bool) bool {
	return flag || os.Getenv("HEADLESS") != ""
}

// runAuthLoginAll authenticates all servers that require OAuth authentication.
func runAuthLoginAll(ctx context.Context, cfg *config.Config, noBrowser bool) error {
	logger, err := logs.SetupCommandLogger(false, authLogLevel, false, "")
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}
	defer func() { _ = logger.Sync() }()

	// Auth login --all REQUIRES daemon
	client, ok := newDaemonClient(cfg, logger.Sugar())
	if !ok {
		return fmt.Errorf("auth login --all requires running daemon. Start with: mcpproxy serve")
	}
	return runAuthLoginAllClient(ctx, client, noBrowser)
}

// runAuthLoginAllClient signs in every server the daemon says needs a login.
func runAuthLoginAllClient(ctx context.Context, client *cliclient.Client, noBrowser bool) error {
	// Ping daemon to verify connectivity
	pingCtx, pingCancel := context.WithTimeout(ctx, 2*time.Second)
	defer pingCancel()
	if err := client.Ping(pingCtx); err != nil {
		return fmt.Errorf("failed to connect to daemon: %w", err)
	}

	// Fetch all servers to find those that need OAuth authentication
	servers, err := client.GetServers(ctx)
	if err != nil {
		return fmt.Errorf("failed to get servers from daemon: %w", err)
	}

	// Filter servers that need login (health.action == "login")
	var serversNeedingAuth []string
	signInURLs := serverSignInURLs(servers)
	for _, srv := range servers {
		name, _ := srv["name"].(string)
		if health, ok := srv["health"].(map[string]interface{}); ok && health != nil {
			if action, ok := health["action"].(string); ok && action == "login" {
				serversNeedingAuth = append(serversNeedingAuth, name)
			}
		}
	}

	if len(serversNeedingAuth) == 0 {
		fmt.Println("✅ No servers require authentication")
		fmt.Println("   All OAuth-enabled servers are already authenticated.")
		return nil
	}

	// Display servers that will be authenticated
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println("🔐 Batch OAuth Authentication")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Printf("\nThe following %d server(s) require authentication:\n", len(serversNeedingAuth))
	for i, name := range serversNeedingAuth {
		fmt.Printf("  %d. %s\n", i+1, name)
		if u := signInURLs[name]; u != "" {
			fmt.Printf("     opens a page on %s: %s\n", signInHost(u), u)
		}
	}
	fmt.Println()

	// Show warning about multiple browser tabs
	if noBrowser {
		fmt.Println("No browser will open: each authorization URL is printed below.")
		fmt.Println()
	} else if len(serversNeedingAuth) > 1 {
		fmt.Printf("⚠️  This will open %d browser tabs for OAuth authorization.\n\n", len(serversNeedingAuth))
	}

	// Prompt for confirmation unless --force is used
	if !authForce {
		fmt.Print("Do you want to continue? (yes/no): ")
		var response string
		if _, err := fmt.Scanln(&response); err != nil {
			return fmt.Errorf("failed to read confirmation: %w", err)
		}
		response = strings.TrimSpace(strings.ToLower(response))
		if response != "yes" && response != "y" {
			fmt.Println("\n❌ Authentication cancelled")
			return nil
		}
		fmt.Println()
	}

	// Authenticate each server
	var successful, failed int
	failedServers := make(map[string]string) // server name -> error message

	fmt.Println("Starting authentication...")
	fmt.Println()

	for i, serverName := range serversNeedingAuth {
		fmt.Printf("[%d/%d] Authenticating %s...\n", i+1, len(serversNeedingAuth), serverName)

		// SignInURL: the page shown above.
		result, err := client.TriggerLogin(ctx, serverName, contracts.ServerLoginRequest{SignInURL: signInURLs[serverName], NoBrowser: noBrowser})
		switch {
		case err != nil:
			fmt.Printf("  ❌ Failed: %v\n", err)
			failed++
			failedServers[serverName] = err.Error()
		case noBrowser && result != nil && result.BrowserOpened:
			fmt.Printf("  ⚠️  %s\n", noBrowserIgnoredHint)
			if result.AuthURL != "" {
				fmt.Printf("     The authorization URL: %s\n", result.AuthURL)
			}
			successful++
		case noBrowser && result != nil && result.AuthURL != "":
			fmt.Printf("  🔗 Open this URL to sign in: %s\n", result.AuthURL)
			successful++
		case result != nil && !result.BrowserOpened && result.AuthURL != "":
			// Started, but nothing opened (HEADLESS, no browser): the URL is
			// the only way on.
			fmt.Printf("  ⚠️  Started, but no browser opened. Open: %s\n", result.AuthURL)
			successful++
		default:
			fmt.Printf("  ✅ Opened in the browser\n")
			successful++
		}
		fmt.Println()
	}

	// Display summary
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println("📊 Authentication Summary")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Printf("Total: %d  |  Successful: %d  |  Failed: %d\n", len(serversNeedingAuth), successful, failed)

	if failed > 0 {
		fmt.Println("\n❌ Failed servers:")
		for serverName, errMsg := range failedServers {
			fmt.Printf("  • %s: %s\n", serverName, errMsg)
		}
		fmt.Println("\nTip: Run 'mcpproxy auth login --server=<name>' to retry individual servers")
		return fmt.Errorf("%d server(s) failed to authenticate", failed)
	}

	if noBrowser {
		// Each login is only started: it finishes when its URL is opened.
		fmt.Println("\n✅ Sign-in started for every server. Open each URL above to finish;")
		fmt.Println("   check 'mcpproxy auth status' afterwards.")
		return nil
	}
	fmt.Println("\n✅ All servers authenticated successfully!")
	return nil
}

func runAuthStatus(_ *cobra.Command, _ []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), authTimeout)
	defer cancel()

	// Load configuration to get data directory
	cfg, err := loadAuthConfig()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	// Auth status REQUIRES daemon (to show real daemon state)
	client, ok := newDaemonClient(cfg, nil)
	if !ok {
		return fmt.Errorf("auth status requires running daemon. Start with: mcpproxy serve")
	}

	return runAuthStatusClientMode(ctx, client, authServerName, authAll)
}

// runAuthStatusClientMode fetches auth status from the daemon.
func runAuthStatusClientMode(ctx context.Context, client *cliclient.Client, serverName string, allServers bool) error {
	// Fetch all servers to check OAuth status
	servers, err := client.GetServers(ctx)
	if err != nil {
		return fmt.Errorf("failed to get servers from daemon: %w", err)
	}

	// Filter by server name if specified
	if serverName != "" && !allServers {
		var found bool
		for _, srv := range servers {
			if name, ok := srv["name"].(string); ok && name == serverName {
				servers = []map[string]interface{}{srv}
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("server '%s' not found", serverName)
		}
	}

	// Filter to only OAuth servers
	oauthServers := filterOAuthServers(servers)

	// Get the output formatter based on global flags
	formatter, err := GetOutputFormatter()
	if err != nil {
		return fmt.Errorf("failed to get output formatter: %w", err)
	}

	outputFormat := ResolveOutputFormat()

	// For structured formats (json, yaml), output raw data
	if outputFormat == "json" || outputFormat == "yaml" {
		result, err := formatter.Format(oauthServers)
		if err != nil {
			return fmt.Errorf("failed to format output: %w", err)
		}
		fmt.Println(result)
		return nil
	}

	// For table format, use human-readable display
	return displayAuthStatusPretty(oauthServers)
}

// filterOAuthServers filters servers to only those with OAuth configuration
func filterOAuthServers(servers []map[string]interface{}) []map[string]interface{} {
	var oauthServers []map[string]interface{}
	for _, srv := range servers {
		oauth, _ := srv["oauth"].(map[string]interface{})
		authenticated, _ := srv["authenticated"].(bool)
		lastError, _ := srv["last_error"].(string)

		// Check if this is an OAuth server by:
		// 1. Has oauth config OR
		// 2. Has OAuth-related error OR
		// 3. Is authenticated (has OAuth token)
		isOAuthServer := (oauth != nil) ||
			containsIgnoreCase(lastError, "oauth") ||
			authenticated

		if isOAuthServer {
			oauthServers = append(oauthServers, srv)
		}
	}
	return oauthServers
}

// displayAuthStatusPretty displays OAuth status in human-readable format
func displayAuthStatusPretty(servers []map[string]interface{}) error {
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println("🔐 OAuth Authentication Status")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println()

	if len(servers) == 0 {
		fmt.Println("ℹ️  No servers with OAuth configuration found.")
		fmt.Println("   Configure OAuth in mcp_config.json to enable authentication.")
		return nil
	}

	for _, srv := range servers {
		name, _ := srv["name"].(string)
		oauth, _ := srv["oauth"].(map[string]interface{})
		lastError, _ := srv["last_error"].(string)

		// Use unified health status from backend (FR-006, FR-007)
		var healthLevel, adminState, healthSummary, healthAction string
		if health, ok := srv["health"].(map[string]interface{}); ok && health != nil {
			healthLevel, _ = health["level"].(string)
			adminState, _ = health["admin_state"].(string)
			healthSummary, _ = health["summary"].(string)
			healthAction, _ = health["action"].(string)
		}

		// Determine status emoji based on admin_state first, then health level
		var statusEmoji string
		switch adminState {
		case "disabled":
			statusEmoji = "⏸️"
		case "quarantined":
			statusEmoji = "🔒"
		default:
			// Use health level for enabled servers
			switch healthLevel {
			case "healthy":
				statusEmoji = "✅"
			case "degraded":
				statusEmoji = "⚠️"
			case "unhealthy":
				statusEmoji = "❌"
			default:
				statusEmoji = "❓"
			}
		}

		fmt.Printf("Server: %s\n", name)
		fmt.Printf("  Health: %s %s\n", statusEmoji, escapeControlRunes(healthSummary))
		if adminState != "" && adminState != "enabled" {
			fmt.Printf("  Admin State: %s\n", adminState)
		}
		// Show action as command hint (FR-007)
		if healthAction != "" {
			switch healthAction {
			case "login":
				fmt.Printf("  Action: mcpproxy auth login --server=%s\n", name)
			case "restart":
				fmt.Printf("  Action: mcpproxy upstream restart %s\n", name)
			case "enable":
				fmt.Printf("  Action: mcpproxy upstream enable %s\n", name)
			case "approve":
				fmt.Printf("  Action: Approve via Web UI or tray menu\n")
			case "view_logs":
				fmt.Printf("  Action: mcpproxy upstream logs %s\n", name)
			}
		}
		// Spec 123: a stored token that cannot be decrypted is its own state,
		// never "log in": a sign-in could not overwrite the row.
		if srvOAuthTokenUndecryptable(srv) {
			fmt.Printf("  Stored token: ❌ cannot be decrypted (%s)\n", diagnostics.OAuthTokenUndecryptable)
			fmt.Printf("  Action: restore the encryption key and restart mcpproxy, or discard the token: mcpproxy auth logout --server=%s, then mcpproxy auth login --server=%s\n", name, name)
			fmt.Printf("  Details: mcpproxy doctor\n")
		}

		// Display OAuth configuration details (if available)
		// Check if this is an autodiscovery server (no explicit OAuth config, but has token)
		isAutodiscovery := false
		if oauth != nil {
			if autodiscovery, ok := oauth["autodiscovery"].(bool); ok && autodiscovery {
				isAutodiscovery = true
			}
		}

		if oauth != nil && !isAutodiscovery {
			if clientID, ok := oauth["client_id"].(string); ok && clientID != "" {
				fmt.Printf("  Client ID: %s\n", clientID)
			}

			// Handle both []string (from runtime) and []interface{} (from conversions)
			if scopes, ok := oauth["scopes"].([]string); ok && len(scopes) > 0 {
				fmt.Printf("  Scopes: %s\n", strings.Join(scopes, ", "))
			} else if scopes, ok := oauth["scopes"].([]interface{}); ok && len(scopes) > 0 {
				scopeStrs := make([]string, len(scopes))
				for i, s := range scopes {
					scopeStrs[i] = fmt.Sprintf("%v", s)
				}
				fmt.Printf("  Scopes: %s\n", strings.Join(scopeStrs, ", "))
			}

			if pkceEnabled, ok := oauth["pkce_enabled"].(bool); ok && pkceEnabled {
				fmt.Printf("  PKCE: Enabled\n")
			}

			// Handle both map[string]string (from runtime) and map[string]interface{} (from conversions)
			var manualResource string
			var otherParams []string
			if extraParams, ok := oauth["extra_params"].(map[string]string); ok && len(extraParams) > 0 {
				for key, val := range extraParams {
					if key == "resource" {
						manualResource = val
					} else {
						otherParams = append(otherParams, fmt.Sprintf("%s=%v", key, val))
					}
				}
			} else if extraParams, ok := oauth["extra_params"].(map[string]interface{}); ok && len(extraParams) > 0 {
				for key, val := range extraParams {
					if key == "resource" {
						manualResource = fmt.Sprintf("%v", val)
					} else {
						otherParams = append(otherParams, fmt.Sprintf("%s=%v", key, val))
					}
				}
			}

			// Show non-resource extra params
			if len(otherParams) > 0 {
				fmt.Printf("  Extra Params: %s\n", strings.Join(otherParams, ", "))
			}

			// Show RFC 8707 resource parameter with actual URL
			serverURL, _ := srv["url"].(string)
			if manualResource != "" {
				fmt.Printf("  Resource: %s (manual)\n", manualResource)
			} else if serverURL != "" {
				// Resource will be auto-detected from RFC 9728 Protected Resource Metadata
				// Show server URL as the expected value (fallback if metadata unavailable)
				fmt.Printf("  Resource: Auto-detect → %s\n", serverURL)
			} else {
				fmt.Printf("  Resource: Auto-detect (RFC 9728)\n")
			}
		} else {
			// Server requires OAuth but has no explicit config (discovery/DCR)
			fmt.Printf("  OAuth: Discovered via Dynamic Client Registration\n")
			// RFC 8707 resource will be auto-detected for zero-config OAuth servers
			serverURL, _ := srv["url"].(string)
			if serverURL != "" {
				fmt.Printf("  Resource: Auto-detect → %s\n", serverURL)
			} else {
				fmt.Printf("  Resource: Auto-detect (RFC 9728)\n")
			}
		}

		// Display token expiration if available
		if oauth != nil {
			if tokenExpiresAt, ok := oauth["token_expires_at"].(string); ok && tokenExpiresAt != "" {
				if expiryTime, err := time.Parse(time.RFC3339, tokenExpiresAt); err == nil {
					timeUntilExpiry := time.Until(expiryTime)
					if timeUntilExpiry > 0 {
						fmt.Printf("  Token Expires: %s (in %s)\n", expiryTime.Format("2006-01-02 15:04:05"), formatDuration(timeUntilExpiry))
					} else {
						fmt.Printf("  Token Expires: %s (⚠️  EXPIRED)\n", expiryTime.Format("2006-01-02 15:04:05"))
					}
				}
			} else if tokenValid, ok := oauth["token_valid"].(bool); ok {
				if tokenValid {
					fmt.Printf("  Token: Valid\n")
				} else {
					fmt.Printf("  Token: ⚠️  Invalid or Expired\n")
				}
			}

			// The registered client ID and the discovery metadata come from the
			// upstream authorization server, so their control characters are
			// escaped: an escape sequence must not drive the terminal.
			if id, _ := oauth["registered_client_id"].(string); id != "" {
				fmt.Printf("  Registered Client ID: %s\n", escapeControlRunes(id))
			}
			if d, ok := oauth["discovery"].(map[string]interface{}); ok {
				if v, _ := d["issuer"].(string); v != "" {
					fmt.Printf("  Issuer: %s\n", escapeControlRunes(v))
				}
				if v, _ := d["authorization_endpoint"].(string); v != "" {
					fmt.Printf("  Authorization Endpoint: %s\n", escapeControlRunes(v))
				}
				if v, _ := d["token_endpoint"].(string); v != "" {
					fmt.Printf("  Token Endpoint: %s\n", escapeControlRunes(v))
				}
			}
		}

		if lastError != "" {
			// last_error carries upstream text (error bodies, discovery failures).
			fmt.Printf("  Error: %s\n", escapeControlRunes(lastError))
		}

		fmt.Println()
	}

	return nil
}

// srvOAuthTokenUndecryptable reports whether a server entry of the daemon's
// servers payload carries the MCPX_OAUTH_TOKEN_UNDECRYPTABLE diagnostic.
func srvOAuthTokenUndecryptable(srv map[string]interface{}) bool {
	code := string(diagnostics.OAuthTokenUndecryptable)
	if c, _ := srv["error_code"].(string); c == code {
		return true
	}
	if d, ok := srv["diagnostic"].(map[string]interface{}); ok {
		if c, _ := d["code"].(string); c == code {
			return true
		}
	}
	lastError, _ := srv["last_error"].(string)
	return strings.Contains(lastError, "stored OAuth token cannot be decrypted")
}

func loadAuthConfig() (*config.Config, error) {
	cfgPath := resolveCLIConfigPath(authConfigPath)
	if cfgPath == "" {
		var err error
		if cfgPath, err = loaderHomeConfigPath(); err != nil {
			return nil, err
		}
	}

	globalConfig, err := config.LoadFromFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from %s: %w", cfgPath, err)
	}

	// Respect global --data-dir flag
	if dataDir != "" {
		globalConfig.DataDir = dataDir
	}

	return globalConfig, nil
}

func authServerExistsInConfig(serverName string, cfg *config.Config) bool {
	for _, server := range cfg.Servers {
		if server.Name == serverName {
			return true
		}
	}
	return false
}

func getAuthAvailableServerNames(cfg *config.Config) []string {
	var names []string
	for _, server := range cfg.Servers {
		names = append(names, server.Name)
	}
	return names
}

// runAuthLoginClientMode triggers OAuth via the daemon HTTP API.
func runAuthLoginClientMode(ctx context.Context, client *cliclient.Client, serverName string, noBrowser bool) error {
	// Create simple logger for client (no file logging for command)
	logger, err := logs.SetupCommandLogger(false, authLogLevel, false, "")
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}
	defer func() { _ = logger.Sync() }()

	// Ping daemon to verify connectivity
	pingCtx, pingCancel := context.WithTimeout(ctx, 2*time.Second)
	defer pingCancel()
	if err := client.Ping(pingCtx); err != nil {
		logger.Warn("Failed to ping daemon, falling back to standalone mode",
			zap.Error(err))
		// Fall back to standalone mode
		return runAuthLoginStandalone(ctx, serverName, noBrowser)
	}

	// Spec 123: an undecryptable stored row is explained here, before the
	// daemon is asked to log in (which it would refuse anyway).
	if err := preflightDaemonOAuthRow(ctx, client, serverName); err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "ℹ️  Using daemon mode - coordinating OAuth with running server\n\n")

	// A server that asked for its own sign-in names the page to open: show
	// it in full and ask before opening it (MCP URL elicitation consent).
	var signInURL string
	if servers, err := client.GetServers(ctx); err == nil {
		signInURL = serverSignInURLs(servers)[serverName]
	}
	if signInURL != "" {
		ok, err := confirmSignInURL(os.Stdin, os.Stdout, serverName, signInURL, authForce)
		if err != nil || !ok {
			return err
		}
	}

	// Trigger OAuth via daemon. NoBrowser is sent only when asked, so a
	// default login sends what older CLIs sent (GH #2282).
	result, err := client.TriggerLogin(ctx, serverName, contracts.ServerLoginRequest{SignInURL: signInURL, NoBrowser: noBrowser})
	if err != nil {
		if refusal := oauthRefusalFromAPIError(err, serverName); refusal != nil {
			return refusal
		}
		// Spec 020: Check for structured OAuth errors and display rich output
		var oauthFlowErr *contracts.OAuthFlowError
		if errors.As(err, &oauthFlowErr) {
			displayOAuthFlowError(oauthFlowErr)
			return fmt.Errorf("OAuth authentication failed")
		}

		var oauthValidationErr *contracts.OAuthValidationError
		if errors.As(err, &oauthValidationErr) {
			displayOAuthValidationError(oauthValidationErr)
			return fmt.Errorf("OAuth validation failed")
		}

		// T025: Use cliError to include request_id in error output
		return cliError("failed to trigger OAuth login via daemon", err)
	}

	printDaemonOAuthLoginResult(os.Stdout, serverName, result, noBrowser)

	return nil
}

// serverSignInURLs maps each server that asked for its own sign-in to the
// page its login opens (health.sign_in_url).
func serverSignInURLs(servers []map[string]interface{}) map[string]string {
	urls := map[string]string{}
	for _, srv := range servers {
		name, _ := srv["name"].(string)
		if health, ok := srv["health"].(map[string]interface{}); ok {
			if u, _ := health["sign_in_url"].(string); u != "" {
				urls[name] = u
			}
		}
	}
	return urls
}

// confirmSignInURL shows the page a server asks the user to sign in on (host
// and full URL, as the MCP elicitation spec requires) and asks before it is
// opened, unless force. ok is false when the user declined.
func confirmSignInURL(in io.Reader, out io.Writer, serverName, signInURL string, force bool) (ok bool, err error) {
	fmt.Fprintf(out, "%s asks you to sign in on %s:\n   %s\n\n", serverName, signInHost(signInURL), signInURL)
	if force {
		return true, nil
	}
	fmt.Fprint(out, "Open this page? (yes/no): ")
	var response string
	if _, err := fmt.Fscanln(in, &response); err != nil {
		return false, fmt.Errorf("failed to read confirmation: %w", err)
	}
	if r := strings.ToLower(strings.TrimSpace(response)); r != "yes" && r != "y" {
		fmt.Fprintln(out, "❌ Sign-in cancelled")
		return false, nil
	}
	return true, nil
}

// signInHost is the host a sign-in URL opens, shown apart from the URL.
func signInHost(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return rawURL
}

// printDaemonOAuthLoginResult reports the outcome of a daemon-mode login trigger.
// When the daemon could not open a browser (headless host, SSH session, HEADLESS=1)
// the authorization URL is the only way for the user to finish the flow, so it is
// printed prominently; when the browser did open it is still printed as a fallback,
// mirroring the standalone path in internal/upstream/core/connection_oauth.go.
//
// noBrowser is a login that asked for no browser (GH #2282): the URL is the
// way on, and nothing failed. A daemon older than the request opens one
// anyway; that is said, with how to keep it closed.
func printDaemonOAuthLoginResult(w io.Writer, serverName string, result *cliclient.OAuthLoginResult, noBrowser bool) {
	fmt.Fprintf(w, "✅ OAuth authentication flow initiated successfully for server: %s\n", serverName)

	if result != nil && result.AuthURL != "" {
		switch {
		case noBrowser && result.BrowserOpened:
			fmt.Fprintf(w, "⚠️  %s\n", noBrowserIgnoredHint)
			fmt.Fprintln(w, "   The authorization URL:")
		case noBrowser:
			fmt.Fprintln(w, "🔗 No browser opened, as asked. Open this URL in a browser to complete authentication:")
		case result.BrowserOpened:
			fmt.Fprintln(w, "   If the browser did not open, visit:")
		default:
			fmt.Fprintln(w, "⚠️  Could not open a browser automatically.")
			if result.BrowserError != "" {
				fmt.Fprintf(w, "   Reason: %s\n", result.BrowserError)
			}
			fmt.Fprintln(w, "   Open this URL in a browser to complete authentication:")
		}
		fmt.Fprintf(w, "   %s\n", result.AuthURL)
		fmt.Fprintln(w)
	}

	fmt.Fprintln(w, "   The daemon will handle the OAuth callback and update server state.")
	fmt.Fprintln(w, "   Check 'mcpproxy upstream list' to verify authentication status.")
}

// noBrowserIgnoredHint: the daemon opened a browser for a login that asked
// for none, so it predates the request (GH #2282).
const noBrowserIgnoredHint = "The daemon opened a browser anyway: it is older than this CLI and ignores --no-browser. Update mcpproxy, or start 'mcpproxy serve' with HEADLESS=1."

// runAuthLoginStandalone executes OAuth login in standalone mode (original behavior).
// noBrowser: open no browser, print the full authorization URL (GH #2282).
func runAuthLoginStandalone(ctx context.Context, serverName string, noBrowser bool) error {
	fmt.Printf("🔐 Manual OAuth Authentication - Server: %s\n", serverName)
	fmt.Printf("📝 Log Level: %s\n", authLogLevel)
	fmt.Printf("⏱️  Timeout: %v\n", authTimeout)
	fmt.Printf("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n")

	// Load configuration
	globalConfig, err := loadAuthConfig()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	// Validate server exists in config
	if !authServerExistsInConfig(serverName, globalConfig) {
		return fmt.Errorf("server '%s' not found in configuration. Available servers: %v",
			serverName, getAuthAvailableServerNames(globalConfig))
	}

	// Spec 123: read the stored row first. An undecryptable one is explained
	// (reason, key ids, next commands) and stops here: no client, no
	// discovery, no browser.
	for _, srv := range globalConfig.Servers {
		if srv != nil && srv.Name == serverName {
			if err := preflightStandaloneOAuthRow(globalConfig, srv); err != nil {
				return err
			}
			break
		}
	}

	// Create CLI client for manual OAuth
	fmt.Printf("🔗 Connecting to server '%s' for OAuth authentication...\n", serverName)
	fmt.Println("   Note: Running in standalone mode (no daemon detected)")
	fmt.Println("   OAuth tokens will not be shared with daemon automatically.")
	fmt.Println()

	cliClient, err := cli.NewClient(serverName, globalConfig, authLogLevel)
	if err != nil {
		return fmt.Errorf("failed to create CLI client: %w", err)
	}
	defer cliClient.Close() // Ensure storage is closed
	cliClient.SetNoBrowser(noBrowser)
	// This terminal is the user's: when no browser opens, show the URL in
	// full (the default line is redacted for logs and cannot be opened).
	cliClient.SetAuthURLPrinter(func(authURL string) {
		fmt.Printf("🔗 Open this URL in a browser to complete authentication:\n   %s\n\n", authURL)
	})

	// Trigger manual OAuth flow
	fmt.Printf("🌐 Starting manual OAuth flow...\n")
	if noBrowser {
		fmt.Printf("No browser will open: the authorization URL is printed below.\n\n")
	} else {
		fmt.Printf("⚠️  This will open your browser for authentication.\n\n")
	}

	if err := cliClient.TriggerManualOAuthWithForce(ctx, true); err != nil {
		fmt.Printf("❌ OAuth authentication failed: %v\n", err)
		return fmt.Errorf("OAuth authentication failed: %w", err)
	}

	fmt.Printf("✅ OAuth authentication successful for server '%s'!\n", serverName)
	fmt.Printf("🎉 You can now use tools from this server.\n")

	return nil
}

// containsIgnoreCase checks if a string contains a substring (case-insensitive)
func containsIgnoreCase(s, substr string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(substr))
}

// displayOAuthFlowError displays a structured OAuth flow error with rich formatting.
// Spec 020: OAuth Login Error Feedback
func displayOAuthFlowError(err *contracts.OAuthFlowError) {
	fmt.Fprintf(os.Stderr, "\n❌ OAuth Authentication Failed\n")
	fmt.Fprintf(os.Stderr, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
	fmt.Fprintf(os.Stderr, "Server:     %s\n", err.ServerName)
	fmt.Fprintf(os.Stderr, "Error Type: %s (%s)\n", err.ErrorType, err.ErrorCode)
	fmt.Fprintf(os.Stderr, "Message:    %s\n", err.Message)

	if err.Details != nil {
		fmt.Fprintf(os.Stderr, "\nDetails:\n")
		if err.Details.ServerURL != "" {
			fmt.Fprintf(os.Stderr, "  Server URL: %s\n", err.Details.ServerURL)
		}
		if err.Details.ProtectedResourceMetadata != nil {
			meta := err.Details.ProtectedResourceMetadata
			fmt.Fprintf(os.Stderr, "  Protected Resource Metadata:\n")
			fmt.Fprintf(os.Stderr, "    Found: %v\n", meta.Found)
			fmt.Fprintf(os.Stderr, "    URL Checked: %s\n", meta.URLChecked)
			if meta.Error != "" {
				fmt.Fprintf(os.Stderr, "    Error: %s\n", meta.Error)
			}
			if len(meta.AuthorizationServers) > 0 {
				fmt.Fprintf(os.Stderr, "    Authorization Servers: %s\n", strings.Join(meta.AuthorizationServers, ", "))
			}
		}
		if err.Details.AuthorizationServerMetadata != nil {
			meta := err.Details.AuthorizationServerMetadata
			fmt.Fprintf(os.Stderr, "  Authorization Server Metadata:\n")
			fmt.Fprintf(os.Stderr, "    Found: %v\n", meta.Found)
			fmt.Fprintf(os.Stderr, "    URL Checked: %s\n", meta.URLChecked)
			if meta.Error != "" {
				fmt.Fprintf(os.Stderr, "    Error: %s\n", meta.Error)
			}
		}
		if err.Details.DCRStatus != nil {
			dcr := err.Details.DCRStatus
			fmt.Fprintf(os.Stderr, "  Dynamic Client Registration:\n")
			fmt.Fprintf(os.Stderr, "    Attempted: %v\n", dcr.Attempted)
			fmt.Fprintf(os.Stderr, "    Success: %v\n", dcr.Success)
			if dcr.StatusCode > 0 {
				fmt.Fprintf(os.Stderr, "    Status Code: %d\n", dcr.StatusCode)
			}
			if dcr.Error != "" {
				fmt.Fprintf(os.Stderr, "    Error: %s\n", dcr.Error)
			}
		}
	}

	fmt.Fprintf(os.Stderr, "\n💡 Suggestion: %s\n", err.Suggestion)

	// Build debug hint with log correlation commands
	// OAuth errors are logged to main.log, not server-specific logs
	fmt.Fprintf(os.Stderr, "\n🔍 Debug:\n")
	fmt.Fprintf(os.Stderr, "   Server logs: mcpproxy upstream logs %s\n", err.ServerName)
	if err.CorrelationID != "" {
		if logDir, logDirErr := logs.GetLogDir(); logDirErr == nil {
			fmt.Fprintf(os.Stderr, "   OAuth logs:  grep %s %s/main.log\n", err.CorrelationID, logDir)
		}
		fmt.Fprintf(os.Stderr, "   Correlation ID: %s\n", err.CorrelationID)
	}
	if err.RequestID != "" {
		fmt.Fprintf(os.Stderr, "   Request ID: %s\n", err.RequestID)
	}
	fmt.Fprintf(os.Stderr, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
}

// displayOAuthValidationError displays a structured OAuth validation error with rich formatting.
// Spec 020: OAuth Login Error Feedback
func displayOAuthValidationError(err *contracts.OAuthValidationError) {
	fmt.Fprintf(os.Stderr, "\n❌ OAuth Validation Failed\n")
	fmt.Fprintf(os.Stderr, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
	fmt.Fprintf(os.Stderr, "Server:     %s\n", err.ServerName)
	fmt.Fprintf(os.Stderr, "Error Type: %s\n", err.ErrorType)
	fmt.Fprintf(os.Stderr, "Message:    %s\n", err.Message)

	if len(err.AvailableServers) > 0 {
		fmt.Fprintf(os.Stderr, "\nAvailable servers:\n")
		for _, name := range err.AvailableServers {
			fmt.Fprintf(os.Stderr, "  - %s\n", name)
		}
	}

	fmt.Fprintf(os.Stderr, "\n💡 Suggestion: %s\n", err.Suggestion)

	if err.CorrelationID != "" {
		fmt.Fprintf(os.Stderr, "\n🔍 Correlation ID: %s\n", err.CorrelationID)
	}
	fmt.Fprintf(os.Stderr, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
}

// formatDuration formats a duration into a human-readable string
func formatDuration(d time.Duration) string {
	if d < 0 {
		return "expired"
	}

	days := int(d.Hours() / 24)
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60

	if days > 0 {
		return fmt.Sprintf("%dd %dh", days, hours)
	} else if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	} else {
		return fmt.Sprintf("%dm", minutes)
	}
}

func runAuthLogout(_ *cobra.Command, _ []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), authTimeout)
	defer cancel()

	// Load configuration to get data directory
	cfg, err := loadAuthConfig()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	// Check if daemon is running (socket first, then TCP fallback) and use client mode
	if client, ok := newDaemonClient(cfg, nil); ok {
		return runAuthLogoutClientMode(ctx, client, authServerName)
	}

	// No daemon detected, use standalone mode
	return runAuthLogoutStandalone(ctx, authServerName, cfg)
}

// runAuthLogoutClientMode triggers OAuth logout via the daemon HTTP API.
func runAuthLogoutClientMode(ctx context.Context, client *cliclient.Client, serverName string) error {
	// Create simple logger for client (no file logging for command)
	logger, err := logs.SetupCommandLogger(false, authLogLevel, false, "")
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}
	defer func() { _ = logger.Sync() }()

	// Ping daemon to verify connectivity
	pingCtx, pingCancel := context.WithTimeout(ctx, 2*time.Second)
	defer pingCancel()
	if err := client.Ping(pingCtx); err != nil {
		logger.Warn("Failed to ping daemon, falling back to standalone mode",
			zap.Error(err))

		// Load config for standalone mode
		cfg, loadErr := loadAuthConfig()
		if loadErr != nil {
			return fmt.Errorf("failed to load configuration for standalone: %w", loadErr)
		}
		return runAuthLogoutStandalone(ctx, serverName, cfg)
	}

	fmt.Fprintf(os.Stderr, "ℹ️  Using daemon mode - coordinating OAuth logout with running server\n\n")

	// Trigger OAuth logout via daemon
	revocation, err := client.TriggerOAuthLogout(ctx, serverName)
	if err != nil {
		// T025: Use cliError to include request_id in error output
		return cliError("failed to trigger OAuth logout via daemon", err)
	}

	fmt.Printf("✅ OAuth logout completed successfully for server: %s\n", serverName)
	fmt.Println("   The OAuth token has been cleared and the server has been disconnected.")
	printLogoutRevocation(revocation)
	fmt.Println("   Use 'mcpproxy auth login --server=" + serverName + "' to re-authenticate.")

	return nil
}

// runAuthLogoutStandalone clears OAuth token in standalone mode.
func runAuthLogoutStandalone(_ context.Context, serverName string, cfg *config.Config) error {
	fmt.Printf("🔐 OAuth Logout - Server: %s\n", serverName)
	fmt.Printf("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n")

	// Validate server exists in config
	if !authServerExistsInConfig(serverName, cfg) {
		return fmt.Errorf("server '%s' not found in configuration. Available servers: %v",
			serverName, getAuthAvailableServerNames(cfg))
	}

	// Create CLI client for OAuth logout
	fmt.Printf("🔗 Clearing OAuth token for server '%s'...\n", serverName)
	fmt.Println("   Note: Running in standalone mode (no daemon detected)")
	fmt.Println()

	// Spec 123: not cli.NewClient. It resolves the OAuth token
	// key first, and an unresolvable key reference (the usual lost-key case)
	// would refuse the very logout the docs prescribe for it. The clear is a
	// key-only delete, so it needs no key.
	logger, err := logs.SetupCommandLogger(false, authLogLevel, false, "")
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}
	defer func() { _ = logger.Sync() }()
	revocation, err := cli.ClearOAuthTokenStandalone(cfg, serverName, logger.Sugar())
	if err != nil {
		return fmt.Errorf("failed to clear OAuth token: %w", err)
	}

	fmt.Printf("✅ OAuth token cleared successfully for server '%s'!\n", serverName)
	printLogoutRevocation(revocation)
	fmt.Println("   Use 'mcpproxy auth login --server=" + serverName + "' to re-authenticate.")

	return nil
}

// printLogoutRevocation prints the upstream token revocation outcome of a
// logout (issue #2281). nil (a daemon that predates it) prints nothing.
func printLogoutRevocation(rev *contracts.TokenRevocation) {
	fmt.Print(formatLogoutRevocation(rev))
}

func formatLogoutRevocation(rev *contracts.TokenRevocation) string {
	if rev == nil {
		return ""
	}
	at := ""
	if rev.Endpoint != "" {
		at = " at " + rev.Endpoint
	}
	switch rev.Status {
	case contracts.TokenRevocationRevoked:
		return "   Upstream revocation: confirmed" + at + " (the provider accepted the revocation request).\n"
	case contracts.TokenRevocationUnsupported:
		return "   Upstream revocation: not supported (the provider lists no revocation endpoint);\n" +
			"   the token stays valid at the provider until it expires.\n"
	case contracts.TokenRevocationSkipped:
		if rev.Detail == "token_unreadable" {
			return "   Upstream revocation: skipped (the stored token could not be read, so it could not be sent).\n"
		}
		if rev.Detail == "unresolved_secret" {
			return "   ⚠️  Upstream revocation: skipped (the OAuth client id or secret is a reference that could not be resolved,\n" +
				"   so nothing was sent); the token may stay valid at the provider until it expires.\n"
		}
		return "   Upstream revocation: skipped (no token to revoke).\n"
	default:
		return fmt.Sprintf("   ⚠️  Upstream revocation failed%s (%s); the local logout is complete,\n"+
			"   but the token may stay valid at the provider until it expires.\n", at, rev.Detail)
	}
}
