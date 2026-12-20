package main

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/socket"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthDaemonDetection_NoDaemon(t *testing.T) {
	clearDaemonEnv(t)

	// Non-existent directory, no socket, no API key → no daemon
	_, _, ok := daemonEndpoint(&config.Config{DataDir: "/tmp/nonexistent-mcpproxy-test-dir-auth-88888"})
	assert.False(t, ok, "daemonEndpoint should report no daemon for non-existent directory")

	// Existing directory but no socket
	tmpDir := t.TempDir()
	_, _, ok = daemonEndpoint(&config.Config{DataDir: tmpDir})
	assert.False(t, ok, "daemonEndpoint should report no daemon when socket doesn't exist")
}

func TestAuthStatus_RequiresDaemon(t *testing.T) {
	clearDaemonEnv(t)
	tmpDir := t.TempDir()

	// Test that auth status requires daemon
	_, _, ok := daemonEndpoint(&config.Config{DataDir: tmpDir})
	assert.False(t, ok, "Should report no daemon when daemon not running")
}

func TestDetectSocketPath_Auth(t *testing.T) {
	tmpDir := t.TempDir()
	socketPath := socket.DetectSocketPath(tmpDir)

	assert.NotEmpty(t, socketPath, "DetectSocketPath should return non-empty path")

	// Platform-specific assertions
	if runtime.GOOS == "windows" {
		// Windows: Named pipes use global namespace with hash
		assert.True(t, strings.HasPrefix(socketPath, "npipe:////./pipe/mcpproxy-"),
			"Windows socket should be a named pipe")
	} else {
		// Unix: Socket file is within data directory
		assert.Contains(t, socketPath, tmpDir, "Socket path should be within data directory")
		assert.True(t, strings.HasPrefix(socketPath, "unix://"),
			"Unix socket should have unix:// prefix")
	}
}

func TestAuthLogin_FlagValidation(t *testing.T) {
	tests := []struct {
		name        string
		serverName  string
		allFlag     bool
		wantErr     bool
		errContains string
	}{
		{
			name:        "both server and all flags",
			serverName:  "test-server",
			allFlag:     true,
			wantErr:     true,
			errContains: "cannot use both --server and --all",
		},
		{
			name:        "neither server nor all flags",
			serverName:  "",
			allFlag:     false,
			wantErr:     true,
			errContains: "either --server or --all flag is required",
		},
		{
			name:       "only server flag - valid",
			serverName: "test-server",
			allFlag:    false,
			wantErr:    false, // validation passes, but will fail later due to no daemon
		},
		{
			name:       "only all flag - valid",
			serverName: "",
			allFlag:    true,
			wantErr:    false, // validation passes, but will fail later due to no daemon
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up test flags
			authServerName = tt.serverName
			authAll = tt.allFlag
			authConfigPath = "" // Use default
			authTimeout = 0     // Will use command default

			// Create a mock command
			cmd := &cobra.Command{
				Use: "login",
			}

			// Run the validation logic (first part of runAuthLogin)
			err := runAuthLogin(cmd, []string{})

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
			} else {
				// For these cases, we expect failure due to no daemon/config,
				// but NOT due to flag validation
				if err != nil {
					assert.NotContains(t, err.Error(), "cannot use both")
					assert.NotContains(t, err.Error(), "either --server or --all")
				}
			}

			// Reset flags
			authServerName = ""
			authAll = false
		})
	}
}

func TestAuthLogin_SilenceUsageAfterValidation(t *testing.T) {
	// Set up valid flags
	authServerName = "test-server"
	authAll = false
	authConfigPath = "" // Use default, will fail to load but that's after validation
	defer func() {
		authServerName = ""
		authAll = false
	}()

	cmd := &cobra.Command{
		Use: "login",
	}

	// SilenceUsage should be false initially
	assert.False(t, cmd.SilenceUsage, "SilenceUsage should be false initially")

	// Run the command (it will fail due to no config, but we just check the flag)
	_ = runAuthLogin(cmd, []string{})

	// SilenceUsage should be true after flag validation
	assert.True(t, cmd.SilenceUsage, "SilenceUsage should be true after flag validation")
}

func TestRunAuthLoginAll_NoDaemon(t *testing.T) {
	clearDaemonEnv(t)
	ctx := context.Background()
	tmpDir := t.TempDir()

	err := runAuthLoginAll(ctx, &config.Config{DataDir: tmpDir}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires running daemon")
}

func TestAuthLogin_ForceFlagWithoutAll(t *testing.T) {
	// The --force flag should only be meaningful with --all
	// but it's not an error to use it with --server (it just has no effect)
	authServerName = "test-server"
	authAll = false
	authForce = true
	authConfigPath = ""
	defer func() {
		authServerName = ""
		authAll = false
		authForce = false
	}()

	cmd := &cobra.Command{
		Use: "login",
	}

	// This should not fail validation
	err := runAuthLogin(cmd, []string{})

	// It will fail for other reasons (no daemon/config), but not validation
	if err != nil {
		assert.NotContains(t, err.Error(), "cannot use both")
		assert.NotContains(t, err.Error(), "either --server or --all")
	}
}

func TestFilterOAuthServers(t *testing.T) {
	tests := []struct {
		name     string
		servers  []map[string]interface{}
		expected int
	}{
		{
			name: "filter servers with OAuth config",
			servers: []map[string]interface{}{
				{
					"name":  "oauth-server",
					"oauth": map[string]interface{}{"client_id": "test"},
				},
				{
					"name": "non-oauth-server",
				},
			},
			expected: 1,
		},
		{
			name: "filter servers with authenticated status",
			servers: []map[string]interface{}{
				{
					"name":          "authenticated-server",
					"authenticated": true,
				},
				{
					"name":          "non-authenticated-server",
					"authenticated": false,
				},
			},
			expected: 1,
		},
		{
			name: "filter servers with OAuth errors",
			servers: []map[string]interface{}{
				{
					"name":       "error-server",
					"last_error": "OAuth authentication required",
				},
				{
					"name":       "other-error-server",
					"last_error": "Connection refused",
				},
			},
			expected: 1,
		},
		{
			name:     "empty server list",
			servers:  []map[string]interface{}{},
			expected: 0,
		},
		{
			name: "all OAuth servers",
			servers: []map[string]interface{}{
				{
					"name":  "oauth1",
					"oauth": map[string]interface{}{"client_id": "test1"},
				},
				{
					"name":          "oauth2",
					"authenticated": true,
				},
				{
					"name":       "oauth3",
					"last_error": "OAuth error",
				},
			},
			expected: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterOAuthServers(tt.servers)
			assert.Equal(t, tt.expected, len(result), "filterOAuthServers should return correct number of OAuth servers")
		})
	}
}

func TestPrintDaemonOAuthLoginResult_BrowserNotOpened(t *testing.T) {
	var out bytes.Buffer
	printDaemonOAuthLoginResult(&out, "github", &cliclient.OAuthLoginResult{
		ServerName:    "github",
		AuthURL:       "https://auth.example.com/authorize?state=abc",
		BrowserOpened: false,
		BrowserError:  "HEADLESS mode - browser not opened. Please open the auth_url manually.",
	}, false)

	got := out.String()
	assert.Contains(t, got, "OAuth authentication flow initiated successfully for server: github")
	assert.Contains(t, got, "Could not open a browser automatically")
	assert.Contains(t, got, "HEADLESS mode - browser not opened")
	assert.Contains(t, got, "https://auth.example.com/authorize?state=abc")
	assert.Contains(t, got, "mcpproxy upstream list")
}

func TestPrintDaemonOAuthLoginResult_BrowserOpened(t *testing.T) {
	var out bytes.Buffer
	printDaemonOAuthLoginResult(&out, "github", &cliclient.OAuthLoginResult{
		ServerName:    "github",
		AuthURL:       "https://auth.example.com/authorize?state=abc",
		BrowserOpened: true,
	}, false)

	got := out.String()
	assert.Contains(t, got, "OAuth authentication flow initiated successfully for server: github")
	assert.Contains(t, got, "If the browser did not open, visit:")
	assert.Contains(t, got, "https://auth.example.com/authorize?state=abc")
	assert.NotContains(t, got, "Could not open a browser automatically")
}

func TestPrintDaemonOAuthLoginResult_NoAuthURL(t *testing.T) {
	var out bytes.Buffer
	printDaemonOAuthLoginResult(&out, "github", &cliclient.OAuthLoginResult{
		ServerName:    "github",
		BrowserOpened: false,
	}, false)

	got := out.String()
	assert.Contains(t, got, "OAuth authentication flow initiated successfully for server: github")
	assert.NotContains(t, got, "visit:")
	assert.Contains(t, got, "mcpproxy upstream list")
}

// TestConfirmSignInURL: the page a server asks for is shown (host and full
// URL) and opens only on a yes, or with --force.
func TestConfirmSignInURL(t *testing.T) {
	const u = "https://accounts.example.com/connect?state=abc"
	for _, tc := range []struct {
		in    string
		force bool
		ok    bool
	}{
		{"yes\n", false, true},
		{"Y\n", false, true},
		{"no\n", false, false},
		{"\n", false, false},
		{"", true, true},
	} {
		var out bytes.Buffer
		ok, err := confirmSignInURL(strings.NewReader(tc.in), &out, "files", u, tc.force)
		if tc.in == "\n" {
			assert.Error(t, err, "an empty answer is a failed read, not a yes")
		} else {
			require.NoError(t, err)
		}
		assert.Equal(t, tc.ok, ok, "%q", tc.in)
		assert.Contains(t, out.String(), "files asks you to sign in on accounts.example.com:")
		assert.Contains(t, out.String(), u)
		assert.Equal(t, !tc.force, strings.Contains(out.String(), "Open this page?"), "%q", tc.in)
	}
}
