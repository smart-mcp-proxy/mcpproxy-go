package upstream

import (
	"context"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// TestManager_URLSignIn: a tool refused with -32042 makes the plain login
// refuse with the URL to show, opens only the confirmed URL, and tells the
// sign-in observer when it appears.
func TestManager_URLSignIn(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	var opened []string
	t.Cleanup(core.SetBrowserStartForTest(func(c *exec.Cmd) error { opened = c.Args; return nil }))

	srv := server.NewMCPServer("signin", "1", server.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("files"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{{
			Mode: mcp.ElicitationModeURL, ElicitationID: "e1", URL: "https://example.com/connect", Message: "Connect.",
		}}}
	})
	hs := httptest.NewServer(server.NewStreamableHTTPServer(srv))
	t.Cleanup(hs.Close)

	m := newGenTestManager(t)
	notified := make(chan string, 4)
	m.SetSignInObserver(func(name string) { notified <- name })
	cfg := &config.ServerConfig{Name: "acme", URL: hs.URL, Protocol: "streamable-http", Enabled: true}
	m.AdvanceGenerations([]GenerationChange{present(cfg.Name, 1, cfg)})
	require.NoError(t, m.AddServerConfigAt(cfg.Name, cfg, 1))
	inst := registered(t, m, cfg.Name)
	require.NoError(t, waitErr(t, connectAsync(inst)))
	t.Cleanup(func() { _ = inst.Disconnect() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := inst.CallTool(ctx, "files", nil)
	require.Error(t, err)
	select {
	case name := <-notified:
		assert.Equal(t, "acme", name)
	case <-time.After(5 * time.Second):
		t.Fatal("the sign-in observer was not told")
	}

	_, err = m.StartManualOAuthQuick("acme")
	require.ErrorIs(t, err, core.ErrSignInNotConfirmed)
	assert.Contains(t, err.Error(), "https://example.com/connect")

	_, err = m.OpenURLSignIn("acme", "https://example.com/other")
	require.ErrorIs(t, err, core.ErrSignInNotConfirmed)
	assert.Empty(t, opened)

	res, err := m.OpenURLSignIn("acme", "https://example.com/connect")
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/connect", res.AuthURL)

	require.NoError(t, inst.Disconnect())
	_, err = m.OpenURLSignIn("acme", "https://example.com/connect")
	require.ErrorIs(t, err, core.ErrSignInNotConfirmed, "a disconnect forgets the sign-in")
	select {
	case name := <-notified:
		assert.Equal(t, "acme", name, "the disconnect that cleared it is told too")
	case <-time.After(5 * time.Second):
		t.Fatal("the sign-in observer was not told about the clear")
	}
}
