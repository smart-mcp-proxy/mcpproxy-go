package server

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue #2221 item 3: the MCP door refuses an env key the process
// environment would split at `=`, like the REST door, and adds nothing.
func TestHandleUpstreamServers_AddFromRegistry_RefusesUnsettableEnvKeys(t *testing.T) {
	startTestRegistry(t, []map[string]interface{}{
		{"id": "everything", "name": "everything", "installCmd": "npx -y @modelcontextprotocol/server-everything"},
	})
	srv := newAddFromRegistryTestServer(t)

	result := callAddFromRegistry(t, srv, map[string]interface{}{
		"operation": "add_from_registry",
		"registry":  "testreg",
		"id":        "everything",
		"env_json":  `{"PATH=blue-finch-7":"x"}`,
	})

	require.True(t, result.IsError)
	tc, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, tc.Text, "must not contain '='")
	assert.NotContains(t, tc.Text, "blue-finch-7", "what follows '=' is not echoed")
	for _, s := range srv.config.Servers {
		assert.NotEqual(t, "everything", s.Name, "nothing may be added")
	}
}
