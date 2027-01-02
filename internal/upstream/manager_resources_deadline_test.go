package upstream

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Listings still running or still waiting for a slot when the refresh runs out
// of time are left out, and one warning says how many (Spec 139 FR-011).
func TestManager_ListEach_WarnsAboutServersLeftOut(t *testing.T) {
	observed, logs := observer.New(zap.WarnLevel)
	m := newTestManagerWithLogger(t, zap.New(observed))
	outOfTime := func() []observer.LoggedEntry { return logs.FilterMessageSnippet("ran out of time").All() }
	const servers = resourceListParallel + 2
	for i := range servers {
		addConnectedResourceServer(t, m, fmt.Sprintf("id%d", i), &config.ServerConfig{Name: fmt.Sprintf("s%d", i), Enabled: true}, 1)
	}
	clients := m.resourceEligibleClients()
	require.Len(t, clients, servers)

	// list answers for s0 at once; with hang, every other server ignores its
	// deadline until the test ends.
	release := make(chan struct{})
	list := func(hang bool) func(context.Context, *managed.Client) ([]mcp.Resource, managed.StampedListing, error) {
		return func(_ context.Context, c *managed.Client) ([]mcp.Resource, managed.StampedListing, error) {
			if hang && c.GetConfig().Name != "s0" {
				<-release
			}
			return []mcp.Resource{{URI: "file:///a"}}, managed.StampedListing{Complete: true}, nil
		}
	}
	size := func(mcp.Resource) int { return 1 }
	defer close(release)

	// Everything answers: no warning.
	listEach(context.Background(), m, clients, "resources", list(false), size)
	assert.Empty(t, outOfTime())

	// A cancelled refresh (shutdown) says nothing either.
	cancelled, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	listEach(cancelled, m, clients, "resources", list(true), size)
	assert.Empty(t, outOfTime())

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	out := listEach(ctx, m, clients, "resources", list(true), size)
	listed := 0
	for _, o := range out {
		if o.ok {
			listed++
		}
	}
	require.Less(t, listed, servers)
	warned := outOfTime()
	require.Len(t, warned, 1)
	assert.Equal(t, "Listing resources ran out of time; the servers left out offer none until the next refresh", warned[0].Message)
	// Counts only: no name, address or error text.
	assert.Equal(t, map[string]any{"servers": int64(servers), "left_out": int64(servers - listed)}, warned[0].ContextMap())
}
