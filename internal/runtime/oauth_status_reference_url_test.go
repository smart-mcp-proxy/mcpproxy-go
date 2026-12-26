package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
)

// Issue #2445: a signed-in server whose URL holds a ${env:...} reference was
// reported as not authenticated, because the status lookup keyed the stored
// token on the configured URL instead of the resolved one.
func TestGetAllServers_ReportsAuthenticatedForAURLWithAReference(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	referenceURLServer(t, rt, "status-ref")
	client, ok := rt.upstreamManager.GetClient("status-ref")
	require.True(t, ok)
	markConnected(t, rt, client.GetConfig(), 3)

	servers, err := rt.GetAllServers()
	require.NoError(t, err)

	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-ref" {
			found = s
		}
	}
	require.NotNil(t, found, "server missing from the list: %v", servers)
	assert.Equal(t, true, found["authenticated"], "signed-in server reported as not authenticated: %v", found)
}

func TestGetAllServers_ReportsAuthenticatedForALiteralURL(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	sc := &config.ServerConfig{
		Name:     "status-literal",
		URL:      "https://upstream.example.invalid/mcp",
		Protocol: "http",
		Enabled:  true,
	}
	saveLiveToken(t, rt, oauth.GenerateServerKey(sc.Name, sc.URL), sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))
	markConnected(t, rt, sc, 3)

	servers, err := rt.GetAllServers()
	require.NoError(t, err)
	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-literal" {
			found = s
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, true, found["authenticated"])
}
