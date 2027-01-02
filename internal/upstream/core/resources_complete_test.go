package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mptransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

type templateSuggestions struct {
	calls  int
	answer []string
}

func (s *templateSuggestions) CompleteResourceArgument(_ context.Context, uri string, arg mcp.CompleteArgument, _ mcp.CompleteContext) (*mcp.Completion, error) {
	s.calls++
	if s.answer != nil {
		return &mcp.Completion{Values: s.answer}, nil
	}
	return &mcp.Completion{Values: []string{uri + ":" + arg.Name + ":" + arg.Value}}, nil
}

func templateSuggestionClient(t *testing.T, provider *templateSuggestions, extra ...mcpserver.ServerOption) *Client {
	t.Helper()
	disableOAuthForTest(t)
	opts := append([]mcpserver.ServerOption{
		mcpserver.WithResourceCapabilities(false, false), mcpserver.WithResourceCompletionProvider(provider),
	}, extra...)
	fixture := servertest.NewTestStreamableHTTPServer(mcpserver.NewMCPServer("up", "0", opts...))
	t.Cleanup(func() { closeHTTPFixture(fixture) })
	return connectedTestClient(t, fixture.URL, nil)
}

func TestClient_CompleteResourceArgument(t *testing.T) {
	arg := mcp.CompleteArgument{Name: "path", Value: "gu"}
	complete := func(ctx context.Context, c *Client) (*mcp.Completion, error) {
		return c.CompleteResourceArgument(ctx, "file:///{path}", arg, mcp.CompleteContext{})
	}

	t.Run("forwarded", func(t *testing.T) {
		got, err := complete(context.Background(), templateSuggestionClient(t, &templateSuggestions{}, mcpserver.WithCompletions()))
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, []string{"file:///{path}:path:gu"}, got.Values)
	})

	t.Run("no completions capability", func(t *testing.T) {
		got, err := complete(context.Background(), templateSuggestionClient(t, &templateSuggestions{}))
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("resources opted out", func(t *testing.T) {
		up := &templateSuggestions{}
		c := templateSuggestionClient(t, up, mcpserver.WithCompletions())
		no := false
		c.exposeResources.Store(&no)
		_, err := complete(context.Background(), c)
		require.ErrorIs(t, err, ErrResourceReadRefused)
		assert.Zero(t, up.calls)
	})

	t.Run("refused at the send boundary", func(t *testing.T) {
		up := &templateSuggestions{}
		c := templateSuggestionClient(t, up, mcpserver.WithCompletions())
		_, err := complete(WithResourceSendCheck(context.Background(), func() error { return errors.New("revoked") }), c)
		require.ErrorIs(t, err, ErrResourceReadRefused)
		assert.Zero(t, up.calls)
	})

	t.Run("response limit", func(t *testing.T) {
		up := &templateSuggestions{answer: []string{strings.Repeat("x", 2<<20)}}
		_, err := complete(context.Background(), templateSuggestionClient(t, up, mcpserver.WithCompletions()))
		require.ErrorIs(t, err, mptransport.ErrResponseTooLarge)
	})
}

// On SSE a long tool call holds the request lock: a completion, a read and a
// listing give up at their own deadline instead of waiting for it.
func TestClient_ResourceRequestsStopWaitingForSSE(t *testing.T) {
	up := &templateSuggestions{}
	c := templateSuggestionClient(t, up, mcpserver.WithCompletions())
	c.mu.Lock()
	c.transportType = "sse"
	c.mu.Unlock()
	c.sseRequestMu.Lock()
	defer c.sseRequestMu.Unlock()

	for name, send := range map[string]func(context.Context) error{
		"completion": func(ctx context.Context) error {
			_, err := c.CompleteResourceArgument(ctx, "file:///{path}", mcp.CompleteArgument{Name: "path"}, mcp.CompleteContext{})
			return err
		},
		"read": func(ctx context.Context) error {
			_, err := c.ReadResource(ctx, "file:///a")
			return err
		},
		"resource listing": func(ctx context.Context) error {
			_, _, err := c.ListResources(ctx)
			return err
		},
		"template listing": func(ctx context.Context) error {
			_, _, err := c.ListResourceTemplates(ctx)
			return err
		},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		done := make(chan error, 1)
		go func() { done <- send(ctx) }()
		select {
		case err := <-done:
			if !strings.HasSuffix(name, "listing") {
				require.ErrorIs(t, err, ErrResourceReadRefused, name)
			}
			require.ErrorIs(t, err, context.DeadlineExceeded, name)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still waiting for the lock after the deadline", name)
		}
		cancel()
	}
	assert.Zero(t, up.calls)
}
