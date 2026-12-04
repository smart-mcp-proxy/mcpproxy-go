package server

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// A rename removes the old name and adds the new one, so the upstream_servers
// rename operation honors both allow_server_remove and allow_server_add.
func TestHandleUpstreamServers_RenameNeedsAddAndRemove(t *testing.T) {
	for _, tc := range []struct {
		name        string
		add, remove bool
		wantRefused bool
	}{
		{"remove disallowed", true, false, true},
		{"add disallowed", false, true, true},
		{"both allowed", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := createTestMCPProxyServer(t)
			proxy.config.AllowServerAdd = tc.add
			proxy.config.AllowServerRemove = tc.remove
			ctx := auth.WithAuthContext(context.Background(), auth.AdminContext())
			request := mcp.CallToolRequest{}
			request.Params.Arguments = map[string]interface{}{"operation": "rename", "name": "gh", "new_name": "github"}

			result, err := proxy.handleUpstreamServers(ctx, request)
			require.NoError(t, err)
			require.True(t, result.IsError, "this fixture has no server to rename, so every case is an error")
			text, ok := result.Content[0].(mcp.TextContent)
			require.True(t, ok)
			if tc.wantRefused {
				assert.Equal(t, "Renaming servers is not allowed", text.Text)
			} else {
				assert.NotContains(t, text.Text, "not allowed", "with both settings on the gate lets the rename through")
			}
		})
	}
}
