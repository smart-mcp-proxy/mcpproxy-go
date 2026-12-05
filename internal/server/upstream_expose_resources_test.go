package server

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// TestBuildPatchConfig_ExposeResources: the upstream_servers patch/update tool maps
// expose_resources into the ServerConfig patch as a tri-state *bool.
func TestBuildPatchConfig_ExposeResources(t *testing.T) {
	proxy, _ := createTestProxyWithRuntime(t, nil)
	existing := &config.ServerConfig{Name: "srv", Protocol: "stdio", Enabled: true}

	t.Run("explicit false sets the pointer", func(t *testing.T) {
		req := mcp.CallToolRequest{Params: mcp.CallToolParams{
			Arguments: map[string]interface{}{"operation": "patch", "name": "srv", "expose_resources": false},
		}}
		patch, _, err := proxy.buildPatchConfigFromRequest(req, existing)
		require.NoError(t, err)
		require.NotNil(t, patch.ExposeResources)
		require.False(t, *patch.ExposeResources)
	})
	t.Run("omitted key leaves nil", func(t *testing.T) {
		req := mcp.CallToolRequest{Params: mcp.CallToolParams{
			Arguments: map[string]interface{}{"operation": "patch", "name": "srv", "enabled": true},
		}}
		patch, _, err := proxy.buildPatchConfigFromRequest(req, existing)
		require.NoError(t, err)
		require.Nil(t, patch.ExposeResources)
	})
	t.Run("non-boolean is rejected", func(t *testing.T) {
		req := mcp.CallToolRequest{Params: mcp.CallToolParams{
			Arguments: map[string]interface{}{"operation": "patch", "name": "srv", "expose_resources": "yes"},
		}}
		_, _, err := proxy.buildPatchConfigFromRequest(req, existing)
		require.Error(t, err)
		require.Contains(t, err.Error(), "expose_resources")
	})
}
