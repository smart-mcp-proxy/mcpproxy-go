package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func newTestResourceUpstream(t *testing.T, label string, n int) *mcpserver.MCPServer {
	t.Helper()
	srv := mcpserver.NewMCPServer("res-"+label, "0.0.1",
		mcpserver.WithToolCapabilities(true), mcpserver.WithResourceCapabilities(false, false))
	for i := 0; i < n; i++ {
		srv.AddResource(mcp.NewResource(fmt.Sprintf("file:///doc%d.md", i), fmt.Sprintf("doc%d", i)),
			func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: label + ":" + req.Params.URI}}, nil
			})
	}
	srv.AddResourceTemplate(mcp.NewResourceTemplate("file:///{name}", "files"),
		func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: label + ":" + req.Params.URI}}, nil
		})
	return srv
}

func addConnectedResourceServer(t *testing.T, m *Manager, id string, cfg *config.ServerConfig, n int) *httptest.Server {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	ts := servertest.NewTestStreamableHTTPServer(newTestResourceUpstream(t, cfg.Name, n))
	t.Cleanup(func() { closeHTTPFixture(ts) })
	cfg.Protocol = "streamable-http"
	cfg.URL = ts.URL
	require.NoError(t, m.AddServerConfig(id, cfg))
	c, ok := m.GetClient(id)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	return ts
}

func TestManager_ListResources_AggregatesEligibleServers(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "a", &config.ServerConfig{Name: "alpha", Enabled: true}, 2)
	addConnectedResourceServer(t, m, "b", &config.ServerConfig{Name: "beta", Enabled: true}, 2)
	addConnectedResourceServer(t, m, "q", &config.ServerConfig{Name: "quar", Enabled: true, Quarantined: true}, 2)
	// A disabled server is never connected; give it a config only.
	require.NoError(t, m.AddServerConfig("d", &config.ServerConfig{Name: "off", Enabled: false, Protocol: "stdio", Command: "true"}))

	inv, err := m.ListResources(context.Background())
	require.NoError(t, err)
	byServer := map[string]int{}
	for _, r := range inv.Resources {
		byServer[r.Server]++
	}
	assert.Equal(t, map[string]int{"alpha": 2, "beta": 2}, byServer)
	assert.Equal(t, map[string]bool{"alpha": true, "beta": true}, inv.Complete)

	tinv, err := m.ListResourceTemplates(context.Background())
	require.NoError(t, err)
	assert.Len(t, tinv.Templates, 2)
	for _, tt := range tinv.Templates {
		assert.Equal(t, "file:///{name}", tt.Template.URITemplate.Raw())
	}
}

func TestManager_ListResources_TotalCap(t *testing.T) {
	m := newTestManager(t)
	old := maxAggregatedResources
	maxAggregatedResources = 3
	t.Cleanup(func() { maxAggregatedResources = old })
	addConnectedResourceServer(t, m, "a", &config.ServerConfig{Name: "alpha", Enabled: true}, 2)
	addConnectedResourceServer(t, m, "b", &config.ServerConfig{Name: "beta", Enabled: true}, 2)
	inv, err := m.ListResources(context.Background())
	require.NoError(t, err)
	assert.Len(t, inv.Resources, 3)
	// alpha fits whole; beta was cut, so it is not complete.
	assert.Equal(t, map[string]bool{"alpha": true}, inv.Complete)
	assert.True(t, inv.Listed["beta"])
}

// The refresh-wide byte budget drops a server's whole listing when it does
// not fit, and reports that server incomplete.
func TestManager_ListResources_ByteBudget(t *testing.T) {
	m := newTestManager(t)
	old := maxAggregatedListingBytes
	maxAggregatedListingBytes = 1
	t.Cleanup(func() { maxAggregatedListingBytes = old })
	addConnectedResourceServer(t, m, "a", &config.ServerConfig{Name: "alpha", Enabled: true}, 2)
	inv, err := m.ListResources(context.Background())
	require.NoError(t, err)
	assert.Empty(t, inv.Resources)
	assert.Empty(t, inv.Complete)
	assert.True(t, inv.Listed["alpha"])
}

func TestManager_ReadResource(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "a", &config.ServerConfig{Name: "alpha", Enabled: true}, 1)
	addConnectedResourceServer(t, m, "b", &config.ServerConfig{Name: "beta", Enabled: true}, 1)

	res, err := m.ReadResource(context.Background(), "beta", "file:///doc0.md")
	require.NoError(t, err)
	require.Len(t, res.Contents, 1)
	assert.Equal(t, "beta:file:///doc0.md", res.Contents[0].(mcp.TextResourceContents).Text)

	_, err = m.ReadResource(context.Background(), "nobody", "file:///doc0.md")
	require.Error(t, err)
}

func TestManager_ReadResource_RefusesQuarantinedAndDisabled(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "q", &config.ServerConfig{Name: "quar", Enabled: true, Quarantined: true}, 1)
	_, err := m.ReadResource(context.Background(), "quar", "file:///doc0.md")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quarantined")

	addConnectedResourceServer(t, m, "d", &config.ServerConfig{Name: "dis", Enabled: true}, 1)
	c, _ := m.GetClient("d")
	cfg := *c.GetConfig()
	cfg.Enabled = false
	c.SetConfig(&cfg)
	_, err = m.ReadResource(context.Background(), "dis", "file:///doc0.md")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disabled")
}

// Both listings of one session carry the same stamp, and it is the server's
// current one; a server quarantined or replaced is no longer live for a
// listing that is still running.
func TestManager_ListResources_StampsAndLiveness(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "a", &config.ServerConfig{Name: "alpha", Enabled: true}, 1)

	inv, err := m.ListResources(context.Background())
	require.NoError(t, err)
	tinv, err := m.ListResourceTemplates(context.Background())
	require.NoError(t, err)
	require.Contains(t, inv.Stamp, "alpha")
	assert.Equal(t, inv.Stamp["alpha"], tinv.Stamp["alpha"])
	cur, ok := m.CurrentResourceStamp("alpha")
	require.True(t, ok)
	assert.Equal(t, inv.Stamp["alpha"], cur)

	c, _ := m.GetClient("a")
	require.NoError(t, m.resourceListLive("alpha", c))
	cfg := *c.GetConfig()
	cfg.Quarantined = true
	c.SetConfig(&cfg)
	assert.ErrorIs(t, m.resourceListLive("alpha", c), ErrResourceServerUnavailable)
	_, ok = m.CurrentResourceStamp("alpha")
	assert.False(t, ok)
}

// A server the caller's admission refuses is not asked for either listing.
func TestManager_ListResources_CallerAdmissionSendsNothing(t *testing.T) {
	m := newTestManager(t)
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	var listCalls atomic.Int32
	hooks := &mcpserver.Hooks{}
	hooks.AddBeforeAny(func(_ context.Context, _ any, method mcp.MCPMethod, _ any) {
		if method == mcp.MethodResourcesList || method == mcp.MethodResourcesTemplatesList {
			listCalls.Add(1)
		}
	})
	srv := mcpserver.NewMCPServer("res-beta", "0.0.1", mcpserver.WithHooks(hooks),
		mcpserver.WithToolCapabilities(true), mcpserver.WithResourceCapabilities(false, false))
	srv.AddResource(mcp.NewResource("file:///doc0.md", "doc0"),
		func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: "x"}}, nil
		})
	ts := servertest.NewTestStreamableHTTPServer(srv)
	t.Cleanup(func() { closeHTTPFixture(ts) })
	require.NoError(t, m.AddServerConfig("b", &config.ServerConfig{Name: "beta", Enabled: true, Protocol: "streamable-http", URL: ts.URL}))
	c, _ := m.GetClient("b")
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(cctx))
	addConnectedResourceServer(t, m, "a", &config.ServerConfig{Name: "alpha", Enabled: true}, 1)

	ctx := WithResourceAdmission(context.Background(), func(server string) error {
		if server == "beta" {
			return errors.New("served skills")
		}
		return nil
	})
	inv, err := m.ListResources(ctx)
	require.NoError(t, err)
	tinv, err := m.ListResourceTemplates(ctx)
	require.NoError(t, err)
	assert.True(t, inv.Listed["alpha"])
	assert.False(t, inv.Listed["beta"])
	assert.False(t, tinv.Listed["beta"])
	assert.Zero(t, listCalls.Load(), "beta was asked for nothing")
}
