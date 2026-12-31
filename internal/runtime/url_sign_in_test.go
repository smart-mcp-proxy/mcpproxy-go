package runtime

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// TestURLSignIn_ReachesHealthAndServersChanged: a tool the upstream refuses
// with -32042 puts the page in the server's health (sign_in_url) and sends a
// servers.changed with reason "sign_in"; a disconnect takes it away and sends
// another.
func TestURLSignIn_ReachesHealthAndServersChanged(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	srv := mcpserver.NewMCPServer("signin", "1", mcpserver.WithToolCapabilities(false))
	srv.AddTool(mcp.NewTool("files", mcp.WithDescription("Lists files.")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{{
			Mode: mcp.ElicitationModeURL, ElicitationID: "e1", URL: "https://example.com/connect", Message: "Connect your Example account.",
		}}}
	})
	upstream := httptest.NewServer(mcpserver.NewStreamableHTTPServer(srv))
	t.Cleanup(upstream.Close)

	cfg := &config.ServerConfig{Name: "files", URL: upstream.URL, Protocol: "streamable-http", Enabled: true, TrustMode: string(config.TrustModeManual)}
	rt, err := New(&config.Config{DataDir: t.TempDir(), Listen: "127.0.0.1:0", Servers: []*config.ServerConfig{cfg}}, "", zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&config.ServerConfig{
		Name: "files", URL: upstream.URL, Protocol: "streamable-http", Enabled: true, TrustMode: string(config.TrustModeManual),
	}))
	// A server that has run before has an approval baseline (admission gate).
	seedApproval(t, rt, "files", "files", storage.ToolApprovalStatusApproved, "h1")

	var mu sync.Mutex
	var signInEvents int
	hook := func(reason string, extra map[string]any) {
		if reason == "sign_in" && extra["server"] == "files" {
			mu.Lock()
			signInEvents++
			mu.Unlock()
		}
	}
	rt.serversChangedHook.Store(&hook)
	t.Cleanup(func() { rt.serversChangedHook.Store(nil) })
	events := func() int { mu.Lock(); defer mu.Unlock(); return signInEvents }

	rt.StartBackgroundInitialization()
	require.Eventually(t, func() bool {
		client, ok := rt.UpstreamManager().GetClient("files")
		return ok && client.IsConnected() && !rt.serverIsQuarantined("files")
	}, 15*time.Second, 50*time.Millisecond)
	client, _ := rt.UpstreamManager().GetClient("files")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = client.CallTool(ctx, "files", nil)
	require.Error(t, err)

	signInURL := func() string {
		servers, err := rt.GetAllServers()
		if !assert.NoError(t, err) {
			return ""
		}
		for _, s := range servers {
			if s["name"] == "files" {
				if h, ok := s["health"].(*contracts.HealthStatus); ok && h != nil {
					return h.SignInURL
				}
			}
		}
		return ""
	}
	// Health reads the published server view, which trails the client: right
	// after the start it may not list the server as connected yet, or drop back
	// for a moment, and no page is offered until it does.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, "https://example.com/connect", signInURL())
	}, 15*time.Second, 20*time.Millisecond, "health names the sign-in page")
	require.Eventually(t, func() bool { return events() == 1 }, 5*time.Second, 20*time.Millisecond, "servers.changed for the new sign-in")

	require.NoError(t, client.Disconnect())
	assert.Empty(t, signInURL(), "a disconnected server offers no sign-in")
	require.Eventually(t, func() bool { return events() == 2 }, 5*time.Second, 20*time.Millisecond, "servers.changed for the cleared sign-in")
}
