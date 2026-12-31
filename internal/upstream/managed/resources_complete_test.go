package managed

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stalledTemplateCompletions struct{ release chan struct{} }

func (s stalledTemplateCompletions) CompleteResourceArgument(ctx context.Context, _ string, _ mcp.CompleteArgument, _ mcp.CompleteContext) (*mcp.Completion, error) {
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return &mcp.Completion{}, nil
}

func TestManagedClient_AbandonedTemplateCompletionKeepsConnection(t *testing.T) {
	stalled := stalledTemplateCompletions{release: make(chan struct{})}
	fixture := servertest.NewTestStreamableHTTPServer(mcpserver.NewMCPServer("up", "0",
		mcpserver.WithResourceCapabilities(false, false), mcpserver.WithCompletions(), mcpserver.WithResourceCompletionProvider(stalled)))
	defer closeHTTPFixture(fixture)
	defer close(stalled.release)
	c := connectedManagedTestClient(t, fixture.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.CompleteResourceArgument(ctx, "file:///{path}", mcp.CompleteArgument{Name: "path"}, mcp.CompleteContext{})
	require.Error(t, err)
	assert.True(t, c.IsConnected(), "state: %s", c.StateManager.GetState())
}
