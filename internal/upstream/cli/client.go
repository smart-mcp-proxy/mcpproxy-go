package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

const (
	transportStdio = "stdio"
	oauthRequired  = "required"
)

// Client provides a simple interface for CLI operations with enhanced debugging
type Client struct {
	coreClient *core.Client
	logger     *zap.Logger
	config     *config.ServerConfig
	storage    *storage.BoltDB

	// Debug output settings
	debugMode bool
}

// NewClient creates a new CLI client for debugging and simple operations
func NewClient(serverName string, globalConfig *config.Config, logLevel string) (*Client, error) {
	// Find server config by name
	var serverConfig *config.ServerConfig
	for _, server := range globalConfig.Servers {
		if server.Name == serverName {
			serverConfig = server
			break
		}
	}

	if serverConfig == nil {
		return nil, fmt.Errorf("server '%s' not found in configuration", serverName)
	}

	// Create logger with appropriate level for CLI output
	logConfig := &config.LogConfig{
		Level:         logLevel,
		EnableConsole: true,
		EnableFile:    false,
		JSONFormat:    false, // Use console format for CLI
	}

	logger, err := logs.SetupLogger(logConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create logger: %w", err)
	}

	// Create storage for persistent OAuth tokens (CLI should also persist tokens)
	var db *storage.BoltDB
	if globalConfig.DataDir != "" {
		// Spec 123: resolve the OAuth token key first. A resolution error is
		// returned (exit 4) rather than downgraded to the in-memory fallback,
		// which would let `auth login` succeed without persisting anything.
		// A NewBoltDB error (e.g. a running core holds the lock) is returned
		// too, with its type (exit 3): in-memory storage cannot see a stored
		// row that must not be replaced, and would not keep the new token.
		oauthKey, _, keyErr := config.ResolveOAuthTokenKey(globalConfig)
		if keyErr != nil {
			return nil, keyErr
		}
		boltDB, err := storage.NewBoltDB(globalConfig.DataDir, logger.Sugar(), storage.WithOAuthTokenKey(oauthKey))
		if err != nil {
			return nil, fmt.Errorf("failed to open storage for OAuth tokens in %s: %w", globalConfig.DataDir, err)
		}
		db = boltDB
	}

	secretResolver := config.BuildSecretResolver(globalConfig, globalConfig.ConfigFilePathForPolicy(), secret.ScopeUpstream)

	// Create core client directly for CLI operations (with persistent storage for OAuth tokens)
	coreClient, err := core.NewClientWithOptions(serverName, serverConfig, logger, logConfig, globalConfig, db, true, secretResolver)
	if err != nil {
		return nil, fmt.Errorf("failed to create core client: %w", err)
	}

	return &Client{
		coreClient: coreClient,
		logger:     logger,
		config:     serverConfig,
		storage:    db,
		debugMode:  logLevel == "trace" || logLevel == "debug",
	}, nil
}

// ClearOAuthTokenStandalone discards serverName's stored OAuth token for the
// standalone `auth logout` (no daemon) without building a client. The clear
// is a delete on the bucket key alone, so an OAuth token key reference that
// no longer resolves does not stop it (Spec 123 review; any other key error
// still does): the documented recovery for a
// lost key is this logout, and the usual way a key is lost is a key reference
// that no longer resolves (a missing secret mount or key file), which
// NewClient refuses with exit 4. Opening without a key is then safe because
// nothing is written to oauth_tokens: the row is deleted whatever its shape
// (plaintext, sealed under any key, or damaged). A running core holding the
// lock is still a *storage.DatabaseLockedError.
//
// Issue #2281: after the delete it revokes the removed token at the
// upstream's authorization server, best effort, and returns the outcome (nil
// only with an error). The database is closed before that request, so the
// revocation never holds config.db.
func ClearOAuthTokenStandalone(globalConfig *config.Config, serverName string, logger *zap.SugaredLogger) (*contracts.TokenRevocation, error) {
	serverConfig, taken, err := clearOAuthTokenStandalone(globalConfig, serverName, logger)
	if err != nil {
		return nil, err
	}
	// Resolve ${env:...} / ${keyring:...} references in a copy, as the login
	// client does, so a static client secret is sent as its value. A
	// reference that does not resolve stays in the copy; revocation then
	// skips rather than posting the reference text. The logout stands.
	resolved, expansionErrs, resolvedOK := resolveServerConfig(globalConfig, serverConfig)
	var revokeOpts []oauth.RevokeOption
	if resolvedOK {
		unresolved := oauth.UnresolvedClientCredentials{}
		for _, expansionErr := range expansionErrs {
			switch expansionErr.FieldPath {
			case "OAuth.ClientID":
				unresolved.ClientID = true
			case "OAuth.ClientSecret":
				unresolved.ClientSecret = true
			}
		}
		revokeOpts = append(revokeOpts, oauth.WithUnresolvedClientCredentials(unresolved))
	}
	revocation := oauth.RevokeLoggedOutToken(oauth.Env{}, resolved, taken, logger.Desugar(), revokeOpts...)
	return &revocation, nil
}

// resolveServerConfig returns a copy of serverConfig with its ${env:...} /
// ${keyring:...} / ${file:...} references resolved, as the login client
// holds it, together with the expansion errors and whether a resolver ran. A
// reference that does not resolve stays literal and is reported in the
// returned errors. The copy holds resolved secrets: never show or log it.
func resolveServerConfig(globalConfig *config.Config, serverConfig *config.ServerConfig) (*config.ServerConfig, []secret.SecretExpansionError, bool) {
	resolved := config.CopyServerConfig(serverConfig)
	resolver := config.BuildSecretResolver(globalConfig, globalConfig.ConfigFilePathForPolicy(), secret.ScopeUpstream)
	if resolver == nil {
		return resolved, nil, false
	}
	return resolved, resolver.ExpandStructSecretsCollectErrors(context.Background(), resolved), true
}

// StoredOAuthServerKey is the oauth_tokens bucket key a standalone command
// finds serverConfig's token under: the login client stores it under the URL
// with its references resolved, so the configured text would name no record
// when the URL holds one (issue #2292).
//
// Only the URL is resolved, and only when it holds a reference: a server
// with a literal URL reads no secret here (no keychain prompt).
func StoredOAuthServerKey(globalConfig *config.Config, serverConfig *config.ServerConfig) string {
	keyURL := struct{ URL string }{serverConfig.URL}
	if len(secret.FindSecretRefs(keyURL.URL)) > 0 {
		if resolver := config.BuildSecretResolver(globalConfig, globalConfig.ConfigFilePathForPolicy(), secret.ScopeUpstream); resolver != nil {
			_ = resolver.ExpandStructSecretsCollectErrors(context.Background(), &keyURL)
		}
	}
	return oauth.GenerateServerKey(serverConfig.Name, keyURL.URL)
}

func clearOAuthTokenStandalone(globalConfig *config.Config, serverName string, logger *zap.SugaredLogger) (*config.ServerConfig, storage.LoggedOutOAuthToken, error) {
	var none storage.LoggedOutOAuthToken
	var serverConfig *config.ServerConfig
	for _, server := range globalConfig.Servers {
		if server != nil && server.Name == serverName {
			serverConfig = server
			break
		}
	}
	if serverConfig == nil {
		return nil, none, fmt.Errorf("server '%s' not found in configuration", serverName)
	}
	if globalConfig.DataDir == "" {
		return nil, none, fmt.Errorf("storage not available - cannot clear OAuth token")
	}
	// Pass the resolved key when there is one (FR-017). Only a reference
	// that no longer resolves opens with none, which is safe for this
	// delete-only use. A key that is present but wrong (both variables set,
	// a bad reference, an empty or malformed value) is an operator mistake
	// and still stops with the exit-4 startup error (FR-022).
	// Before the database is opened: a slow secret read must not hold its lock.
	serverKey := StoredOAuthServerKey(globalConfig, serverConfig)
	oauthKey, _, keyErr := config.ResolveOAuthTokenKey(globalConfig)
	if keyErr != nil {
		if !config.IsOAuthTokenKeyUnresolvable(keyErr) {
			return nil, none, keyErr
		}
		logger.Warnw("OAuth token key cannot be resolved; discarding the stored token without it", "error", keyErr)
		oauthKey = nil
	}
	db, err := storage.NewBoltDB(globalConfig.DataDir, logger, storage.WithOAuthTokenKey(oauthKey))
	if err != nil {
		return nil, none, fmt.Errorf("failed to open storage: %w", err)
	}
	defer db.Close()
	// Same key as PersistentTokenStore: the URL with its references
	// resolved. Standalone mode only: this process opened config.db itself,
	// so no daemon instance shares it (Spec 116 PR2b, review R8.3).
	taken, err := db.ClearOAuthTokenForStandaloneLogout(serverKey)
	if err != nil {
		return nil, none, err
	}
	return serverConfig, taken, nil
}

// Close cleans up the client and closes storage if it was created
func (c *Client) Close() error {
	if c.storage != nil {
		return c.storage.Close()
	}
	return nil
}

// Connect establishes connection with detailed progress output
func (c *Client) Connect(ctx context.Context) error {
	// #1148: never log the configured URL raw — it can embed the credential
	// in its query or userinfo, and the CLI writes this line to the same log.
	c.logger.Info("🔗 Starting connection to upstream server",
		zap.String("server", c.config.Name),
		zap.String("transport", c.getTransportType()),
		zap.String("url", oauth.LogSafeURL(c.config.URL)),
		zap.String("command", c.config.Command))

	// Enable JSON-RPC frame logging if trace level is enabled
	if c.debugMode {
		c.logger.Debug("🔍 TRACE MODE ENABLED - JSON-RPC frames will be logged")
	}

	// Connect core client - use caller's context directly (respects --timeout flag)
	if err := c.coreClient.Connect(ctx); err != nil {
		c.logger.Error("❌ Connection failed", zap.Error(err))
		return err
	}

	c.logger.Info("✅ Successfully connected to server")

	// Display server information
	c.displayServerInfo()

	return nil
}

// ListTools executes tools/list with detailed output
func (c *Client) ListTools(ctx context.Context) ([]*config.ToolMetadata, error) {
	c.logger.Info("🔍 Discovering tools from server...")

	// Use the caller-provided context (it already carries --timeout from CLI)
	tools, err := c.coreClient.ListTools(ctx)

	if err != nil {
		// Enhanced error reporting with timeout diagnostics
		if strings.Contains(err.Error(), "context deadline exceeded") {
			c.logger.Error("❌ Failed to list tools: TIMEOUT",
				zap.Error(err),
				zap.String("diagnosis", "Container may be starting slowly, unresponsive, or stuck"))

			// Health check disabled to avoid concurrent RPCs
		} else if strings.Contains(err.Error(), "broken pipe") || strings.Contains(err.Error(), "closed pipe") {
			c.logger.Error("❌ Failed to list tools: PIPE BROKEN",
				zap.Error(err),
				zap.String("diagnosis", "Container process likely died or crashed"))
		} else {
			c.logger.Error("❌ Failed to list tools", zap.Error(err))
		}
		return nil, err
	}

	c.logger.Info("✅ Successfully discovered tools",
		zap.Int("tool_count", len(tools)))

	// Display tools in a nice format
	c.displayTools(tools)

	return tools, nil
}

// Disconnect closes the connection
func (c *Client) Disconnect() error {
	c.logger.Info("🔌 Disconnecting from server...")

	if err := c.coreClient.Disconnect(); err != nil {
		c.logger.Error("❌ Disconnect failed", zap.Error(err))
		return err
	}

	c.logger.Info("✅ Successfully disconnected")
	return nil
}

// DisconnectWithContext closes the connection with context timeout
func (c *Client) DisconnectWithContext(ctx context.Context) error {
	c.logger.Info("🔌 Disconnecting from server...")

	if err := c.coreClient.DisconnectWithContext(ctx); err != nil {
		c.logger.Error("❌ Disconnect failed", zap.Error(err))
		return err
	}

	c.logger.Info("✅ Successfully disconnected")
	return nil
}

// displayServerInfo shows detailed server information
func (c *Client) displayServerInfo() {
	// Get server info from core client
	serverInfo := c.coreClient.GetServerInfo()
	if serverInfo == nil {
		return
	}

	c.logger.Info("📋 Server Information",
		zap.String("name", serverInfo.ServerInfo.Name),
		zap.String("version", serverInfo.ServerInfo.Version),
		zap.String("protocol_version", serverInfo.ProtocolVersion))

	if c.debugMode {
		// Display server capabilities
		c.logger.Debug("🔧 Server Capabilities",
			zap.Bool("tools", serverInfo.Capabilities.Tools != nil),
			zap.Bool("resources", serverInfo.Capabilities.Resources != nil),
			zap.Bool("prompts", serverInfo.Capabilities.Prompts != nil),
			zap.Bool("logging", serverInfo.Capabilities.Logging != nil))
	}
}

// displayTools shows the discovered tools in a formatted way
func (c *Client) displayTools(tools []*config.ToolMetadata) {
	if len(tools) == 0 {
		c.logger.Warn("⚠️  No tools discovered from server")
		return
	}

	fmt.Printf("\n📚 Discovered Tools (%d):\n", len(tools))
	fmt.Printf("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")

	for i, tool := range tools {
		fmt.Printf("%d. %s\n", i+1, tool.Name)
		if tool.Description != "" {
			fmt.Printf("   📝 %s\n", tool.Description)
		}

		if c.debugMode && tool.ParamsJSON != "" {
			fmt.Printf("   🔧 Schema: %s\n", tool.ParamsJSON)
		}

		fmt.Printf("   🏷️  Format: %s:%s\n", tool.ServerName, tool.Name)

		if i < len(tools)-1 {
			fmt.Println()
		}
	}

	fmt.Printf("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n")
}

// getTransportType returns the transport type for display
func (c *Client) getTransportType() string {
	if c.config.Protocol != "" && c.config.Protocol != "auto" {
		return c.config.Protocol
	}

	if c.config.Command != "" {
		return transportStdio
	}

	if c.config.URL != "" {
		return "streamable-http"
	}

	return transportStdio
}

// CallTool executes a tool (for future CLI extensions)
func (c *Client) CallTool(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	c.logger.Info("🛠️  Calling tool",
		zap.String("tool", toolName),
		zap.Any("args", args))

	result, err := c.coreClient.CallTool(ctx, toolName, args)
	if err != nil {
		c.logger.Error("❌ Tool call failed", zap.Error(err))
		return nil, err
	}

	c.logger.Info("✅ Tool call successful")

	if c.debugMode {
		c.logger.Debug("🔍 Tool result", zap.Any("result", result))
	}

	return result, nil
}

// IsConnected returns connection status
func (c *Client) IsConnected() bool {
	return c.coreClient.IsConnected()
}

// GetServerInfo returns server information
func (c *Client) GetServerInfo() *mcp.InitializeResult {
	return c.coreClient.GetServerInfo()
}

// TriggerManualOAuth manually triggers OAuth authentication flow for the server
func (c *Client) TriggerManualOAuth(ctx context.Context) error {
	return c.TriggerManualOAuthWithForce(ctx, false)
}

// TriggerManualOAuthWithForce manually triggers OAuth authentication flow for the server
// If force is true, OAuth flow will be triggered even if initial errors don't seem OAuth-related
func (c *Client) TriggerManualOAuthWithForce(ctx context.Context, force bool) error {
	c.logger.Info("🔐 Starting manual OAuth authentication...", zap.Bool("force", force))

	if force {
		c.logger.Info("🚀 Force mode enabled - skipping connection check and proceeding directly to OAuth")
	} else {
		// First, check if already authenticated by attempting a quick connection
		quickCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		err := c.Connect(quickCtx)
		if err == nil {
			c.logger.Info("✅ Server is already authenticated or OAuth not required")
			return nil
		}

		// Check if this is an OAuth-related error (unless forced)
		if !c.isOAuthRelatedError(err) {
			return fmt.Errorf("server error is not OAuth-related: %w", err)
		}

		c.logger.Info("🎯 OAuth authentication required - triggering manual OAuth flow...")
	}

	// Use the new ForceOAuthFlow method that bypasses rate limiting
	err := c.coreClient.ForceOAuthFlow(ctx)
	if err != nil {
		return fmt.Errorf("manual OAuth authentication failed: %w", err)
	}

	c.logger.Info("✅ Manual OAuth authentication completed successfully")

	// Notify global token manager about OAuth completion to trigger connection retries in other processes
	tokenManager := oauth.GetTokenStoreManager()

	// First try database-based notification (cross-process)
	if c.storage != nil {
		if err := tokenManager.MarkOAuthCompletedWithDB(c.config.Name, c.storage); err != nil {
			c.logger.Warn("Failed to save OAuth completion to database, falling back to in-memory notification",
				zap.String("server", c.config.Name),
				zap.Error(err))
			tokenManager.MarkOAuthCompleted(c.config.Name)
		} else {
			c.logger.Info("📢 OAuth completion saved to database for cross-process notification",
				zap.String("server", c.config.Name))
		}
	} else {
		// Fall back to in-memory notification
		tokenManager.MarkOAuthCompleted(c.config.Name)
		c.logger.Info("📢 OAuth completion recorded in-memory (no database available)",
			zap.String("server", c.config.Name))
	}

	// Skip verification step since OAuth flow already includes connection verification
	// The OAuth flow performs MCP initialization which confirms the connection works
	c.logger.Info("🎉 OAuth authentication complete - server connection verified during OAuth flow!")
	return nil
}

// GetOAuthStatus returns the OAuth authentication status for the server
func (c *Client) GetOAuthStatus() (string, error) {
	// Try to connect and analyze the result
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := c.Connect(ctx)
	if err == nil {
		// Successfully connected
		return "authenticated", nil
	}

	// Check the error type
	if c.isOAuthRelatedError(err) {
		if strings.Contains(err.Error(), "expired") || strings.Contains(err.Error(), "invalid_token") {
			return "expired", nil
		}
		return oauthRequired, nil
	}

	// Check if server supports OAuth at all
	if c.hasOAuthConfig() {
		return oauthRequired, nil
	}

	return "not_required", nil
}

// isOAuthRelatedError checks if an error is OAuth-related.
// Connection errors take precedence — when a server is offline, mcp-go may wrap
// the connection error inside "authentication strategies failed".
func (c *Client) isOAuthRelatedError(err error) bool {
	if err == nil {
		return false
	}

	errStr := strings.ToLower(err.Error())

	// Connection errors take precedence - these are NOT OAuth issues
	connectionPatterns := []string{
		"connection refused",
		"connection reset",
		"no such host",
		"network is unreachable",
		"dial tcp",
		"i/o timeout",
		"context deadline exceeded",
		"no route to host",
	}
	for _, pattern := range connectionPatterns {
		if strings.Contains(errStr, pattern) {
			return false
		}
	}

	oauthErrors := []string{
		"invalid_token",
		"invalid_grant",
		"access_denied",
		"unauthorized",
		"401", // HTTP 401 Unauthorized
		"missing or invalid access token",
		"oauth authentication failed",
		"oauth timeout",
		"oauth error",
		"authorization required",
		"all authentication strategies failed",
	}

	for _, oauthErr := range oauthErrors {
		if strings.Contains(errStr, oauthErr) {
			return true
		}
	}

	return false
}

// hasOAuthConfig checks if the server has OAuth configuration
func (c *Client) hasOAuthConfig() bool {
	// Check if server config has OAuth-related fields
	if c.config.Headers != nil {
		for key := range c.config.Headers {
			if strings.Contains(strings.ToLower(key), "auth") {
				return true
			}
		}
	}

	// Check if URL suggests OAuth (common OAuth endpoints)
	if c.config.URL != "" {
		url := strings.ToLower(c.config.URL)
		if strings.Contains(url, "oauth") || strings.Contains(url, "auth") {
			return true
		}
	}

	return false
}

// SetNoBrowser makes this CLI client's OAuth flow open no browser
// (`auth login --no-browser`, GH #2282).
func (c *Client) SetNoBrowser(v bool) { c.coreClient.SetNoBrowser(v) }

// SetAuthURLPrinter sets where the OAuth flow reports the full authorization
// URL when it opened no browser. Set before the flow starts.
func (c *Client) SetAuthURLPrinter(fn func(authURL string)) { c.coreClient.SetAuthURLPrinter(fn) }
