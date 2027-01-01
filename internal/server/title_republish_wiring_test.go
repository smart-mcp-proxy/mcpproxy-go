package server

import (
	"context"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 137 FR-017a, through a real proxy: the event loop handles no event at
// all, and a changed title still reaches the direct listing.
func TestTitleRepublish_PublishesWhileTheEventLoopIsStuck(t *testing.T) {
	var stuck atomic.Bool
	release := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	// Set before the server starts and cleared after it stopped (cleanups run
	// last in, first out), so the listener never races these writes.
	routingListenerBeforeEvent = func(runtime.Event) {
		if stuck.Load() {
			once.Do(func() { close(entered) })
			<-release
		}
	}
	t.Cleanup(func() { routingListenerBeforeEvent = nil })

	up := mcpserver.NewMCPServer("titled-upstream", "1.0.0", mcpserver.WithToolCapabilities(true))
	setTitle := func(title string) {
		up.SetTools(mcpserver.ServerTool{
			Tool: mcp.NewTool("list_items", mcp.WithDescription("Lists the items"), mcp.WithTitleAnnotation(title), mcp.WithReadOnlyHintAnnotation(true)),
			Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("none"), nil
			},
		})
	}
	setTitle("List items")
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(up))
	t.Cleanup(func() { closeHTTPFixture(hs) })

	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("titled", hs.URL)}, nil)
	t.Cleanup(func() { close(release) }) // before the server shuts down

	c := env.fwdClient("/mcp/all", nil)
	require.Eventually(t, func() bool { return listedTitle(t, c) == "List items" }, 20*time.Second, 50*time.Millisecond)

	// The registration loses the title first. While it still carries one, the
	// answers below would differ from it and schedule a rebuild themselves.
	setTitle("")
	require.NoError(t, env.proxyServer.runtime.DiscoverAndIndexTools(context.Background()))
	require.Eventually(t, func() bool {
		p := env.proxyServer.mcpProxy
		entry := p.loadDirectCatalog().byDisplayName["titled__list_items"]
		return entry != nil && (entry.Annotations == nil || entry.Annotations.Title == "") && p.titleRepublish.behind() == 0
	}, 20*time.Second, 50*time.Millisecond)

	stuck.Store(true)
	select {
	case env.proxyServer.routingEventsCh <- runtime.Event{Type: "test.pause"}:
	case <-entered: // another event got there first
	}
	<-entered // no event handler is still running
	setTitle("List all items")
	require.NoError(t, env.proxyServer.runtime.DiscoverAndIndexTools(context.Background()))
	require.Eventually(t, func() bool { return listedTitle(t, c) == "List all items" }, 20*time.Second, 50*time.Millisecond)
}

func listedTitle(t *testing.T, c *client.Client) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		return ""
	}
	for _, tool := range res.Tools {
		if tool.Name == "titled__list_items" {
			return tool.Annotations.Title
		}
	}
	return ""
}
