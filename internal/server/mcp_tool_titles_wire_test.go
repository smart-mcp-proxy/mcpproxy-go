package server

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 137 SC-003 / FR-017a (review round 22): a title decision that changes
// after the catalog was built reaches the wire of BOTH direct tools/list
// mounts (/mcp/all and /mcp/s/<server>) without a rebuild. Removing either
// filter registration, or moving it after the stamp strip, fails this test.
func TestDirectToolsList_TitleDecisionReachesWireWithoutRebuild(t *testing.T) {
	f := newSkewFixture(t, []*config.ToolMetadata{
		skewTool("gh", "create", "Create an issue", `{"type":"object"}`, &config.ToolAnnotations{Title: "Create issue", ReadOnlyHint: boolPtr(false)}),
	})
	var mu sync.Mutex
	annTitle := "Create issue"
	f.proxy.titleSource = func(server, raw string) (string, string) {
		mu.Lock()
		defer mu.Unlock()
		if server == "gh" && raw == "create" {
			return "", annTitle
		}
		return "", ""
	}
	// Built from the production single-server options (p.singleServerOpts).
	single := newSingleServerSurfaceForTest(t, f.proxy, "gh").server

	admin := withDirectRequestKindBox(auth.WithAuthContext(context.Background(), auth.AdminContext()))
	initMsg := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	titlesOnWire := func(srv *mcpserver.MCPServer) map[string]string {
		require.NotNil(t, srv.HandleMessage(admin, initMsg))
		encoded, err := json.Marshal(srv.HandleMessage(admin, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)))
		require.NoError(t, err)
		var env struct {
			Result struct {
				Tools []struct {
					Name        string `json:"name"`
					Annotations struct {
						Title string `json:"title"`
					} `json:"annotations"`
				} `json:"tools"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(encoded, &env))
		out := map[string]string{}
		for _, tool := range env.Result.Tools {
			out[tool.Name] = tool.Annotations.Title
		}
		return out
	}
	type mountT struct {
		srv  *mcpserver.MCPServer
		name string // the tool's wire name on that mount
	}
	mounts := map[string]mountT{"/mcp/all": {f.proxy.directServer, "gh__create"}, "/mcp/s/gh": {single, "create"}}
	for mount, m := range mounts {
		got := titlesOnWire(m.srv)
		require.Contains(t, got, m.name, "%s lists the tool: %v", mount, got)
		assert.Equal(t, "Create issue", got[m.name], "%s serves the emitted title", mount)
	}

	// The runtime withdraws the title (suppression, changed record): no rebuild.
	mu.Lock()
	annTitle = ""
	mu.Unlock()
	for mount, m := range mounts {
		got := titlesOnWire(m.srv)
		require.Contains(t, got, m.name, "%s still lists the tool", mount)
		assert.Empty(t, got[m.name], "%s serves no withdrawn title", mount)
	}
}
