package managed

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

func signInErr(mode, url string) error {
	return fmt.Errorf("CallTool failed for 'x': %w", mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{
		{Mode: mode, ElicitationID: "e1", URL: url, Message: "Sign in to Example."},
	}})
}

func TestSignInFrom(t *testing.T) {
	s := signInFrom(signInErr(mcp.ElicitationModeURL, "https://example.com/login"), true)
	require.NotNil(t, s)
	assert.Equal(t, urlSignIn{id: "e1", url: "https://example.com/login", message: "Sign in to Example.", fromList: true}, *s)

	for _, err := range []error{
		nil,
		errors.New("URL elicitation required"), // text only, no typed error
		signInErr(mcp.ElicitationModeForm, "https://example.com/login"), // not URL mode
		signInErr(mcp.ElicitationModeURL, "file:///etc/passwd"),         // never opened
		signInErr(mcp.ElicitationModeURL, "javascript:alert(1)"),        // never opened
		signInErr(mcp.ElicitationModeURL, "/relative"),                  // no host
		mcp.URLElicitationRequiredError{},                               // no elicitations
	} {
		assert.Nil(t, signInFrom(err, false), "%v", err)
	}
}

func TestURLSignIn_ClearRules(t *testing.T) {
	mc := newTestClientForOAuth(t)

	mc.recordURLSignIn(signInErr(mcp.ElicitationModeURL, "https://example.com/a"), false)
	url, msg := mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/a", url)
	assert.Equal(t, "Sign in to Example.", msg)

	mc.recordURLSignIn(errors.New("boom"), false)
	url, _ = mc.PendingURLSignIn()
	assert.NotEmpty(t, url, "another error leaves the sign-in pending")

	mc.clearURLSignIn(true)
	url, _ = mc.PendingURLSignIn()
	assert.NotEmpty(t, url, "a tools/list success says nothing about a refused tools/call")

	mc.elicitationCompleted("other")
	url, _ = mc.PendingURLSignIn()
	assert.NotEmpty(t, url, "a completion for another elicitation leaves it pending")

	mc.clearURLSignIn(false)
	url, _ = mc.PendingURLSignIn()
	assert.Empty(t, url, "a successful tool call lifts it")

	mc.recordURLSignIn(signInErr(mcp.ElicitationModeURL, "https://example.com/b"), true)
	mc.clearURLSignIn(true)
	url, _ = mc.PendingURLSignIn()
	assert.Empty(t, url, "a tools/list success lifts a refused tools/list")

	mc.recordURLSignIn(signInErr(mcp.ElicitationModeURL, "https://example.com/c"), false)
	mc.elicitationCompleted("e1")
	url, _ = mc.PendingURLSignIn()
	assert.Empty(t, url, "the server's completion notification lifts it")
}

// TestURLSignIn_RecheckListsUntilSignedIn: after the user opens a sign-in that
// tools/list was refused for, the tools are listed again until it succeeds.
func TestURLSignIn_RecheckListsUntilSignedIn(t *testing.T) {
	prevEvery := signInRecheckEvery
	signInRecheckEvery = 10 * time.Millisecond
	t.Cleanup(func() { signInRecheckEvery = prevEvery })

	mc := newTestClientForOAuth(t)
	cc, err := core.NewClientWithOptions("s", &config.ServerConfig{Name: "s", Command: "unused"}, zap.NewNop(), nil, &config.Config{}, nil, false, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	mc.coreClient = cc
	var opened []string
	t.Cleanup(core.SetBrowserStartForTest(func(c *exec.Cmd) error { opened = c.Args; return nil }))

	var lists atomic.Int32
	mc.toolDiscoveryCallback = func(context.Context, string) error {
		if lists.Add(1) == 3 {
			mc.clearURLSignIn(true)
		}
		return nil
	}
	mc.recordURLSignIn(signInErr(mcp.ElicitationModeURL, "https://example.com/login"), true)

	res, ok := mc.StartURLSignIn()
	require.True(t, ok)
	assert.Equal(t, "https://example.com/login", res.AuthURL)
	if !res.BrowserOpened { // HEADLESS set in the environment
		assert.Contains(t, res.BrowserError, "HEADLESS")
	} else {
		assert.Contains(t, opened, "https://example.com/login")
	}
	require.Eventually(t, func() bool { return !mc.signInRecheck.Load() }, 5*time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 3, lists.Load(), "listing stops once the sign-in is done")

	mc.urlSignIn.Store(nil)
	_, ok = mc.StartURLSignIn()
	assert.False(t, ok, "no sign-in pending: the login action falls through to OAuth")
}

// TestURLSignIn_FromRealUpstream runs the signal over a real MCP connection:
// a tool refused with -32042 marks the server, and the server's
// notifications/elicitation/complete lifts it.
func TestURLSignIn_FromRealUpstream(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	srv := mcpserver.NewMCPServer("signin-up", "1")
	srv.AddTool(mcp.NewTool("files"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{{
			Mode: mcp.ElicitationModeURL, ElicitationID: "e1", URL: "https://example.com/connect", Message: "Connect your Example account.",
		}}}
	})
	srv.AddTool(mcp.NewTool("done"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationElicitationComplete), map[string]any{"elicitationId": "e1"})
		return nil, errors.New("still failing") // only the notification may lift the sign-in
	})
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(srv))
	defer closeHTTPFixture(hs)

	cfg := &config.ServerConfig{Name: "s", Protocol: "streamable-http", URL: hs.URL, Enabled: true}
	mc, err := NewClient("s", cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, mc.Connect(ctx))
	t.Cleanup(func() { _ = mc.Disconnect() })

	_, err = mc.CallTool(ctx, "files", nil)
	require.Error(t, err)
	url, msg := mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/connect", url)
	assert.Equal(t, "Connect your Example account.", msg)
	assert.True(t, mc.IsConnected(), "a sign-in request is not a connection failure")

	_, err = mc.CallTool(ctx, "done", nil)
	require.Error(t, err)
	require.Eventually(t, func() bool { u, _ := mc.PendingURLSignIn(); return u == "" }, 5*time.Second, 10*time.Millisecond)
	assert.False(t, strings.Contains(fmt.Sprint(mc.GetLastError()), "elicitation"))
}
