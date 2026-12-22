package managed

// idlesleep_dispatch_test.go - the idle-sleep activity stamp and in-flight
// count are stamped inside the managed client's own dispatch, so a route that
// holds the client directly (code execution, resources/read, REST replay)
// cannot forget them. Tool entry points are covered in calltool_inflight_test.go;
// this file proves the prompt and resource dispatch with a real connected core
// client whose handler blocks.

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// connectCoreTo starts srv on a streamable-HTTP test server and connects a real
// core client to it.
func connectCoreTo(t *testing.T, name string, srv *mcpserver.MCPServer) *core.Client {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	ts := servertest.NewTestStreamableHTTPServer(srv)
	t.Cleanup(ts.Close)

	cc, err := core.NewClient(name, &config.ServerConfig{
		Name:     name,
		URL:      ts.URL,
		Protocol: "streamable-http",
		Enabled:  true,
		Created:  time.Now(),
	}, zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, cc.Connect(ctx))
	return cc
}

func TestIdleSleepBookkeeping_BracketsPromptDispatch(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := mcpserver.NewMCPServer("prompt-upstream", "0.0.1", mcpserver.WithPromptCapabilities(true))
	srv.AddPrompt(mcp.NewPrompt("block"), func(_ context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		close(started)
		<-release
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{
			{Role: mcp.RoleAssistant, Content: mcp.TextContent{Type: "text", Text: "ok"}},
		}}, nil
	})

	mc := newTestClientForHealth(t)
	mc.coreClient = connectCoreTo(t, "prompt-upstream", srv)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = mc.GetPrompt(context.Background(), "block", nil)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the blocking prompt handler")
	}
	require.Eventually(t, func() bool { return mc.InFlightCalls() == 1 }, time.Second, 5*time.Millisecond,
		"the in-flight count must be set for the whole prompt request")
	assert.True(t, mc.LastActivity().IsZero(),
		"prompts/get stamps activity at the end of the call, not when it starts")

	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for GetPrompt to return")
	}
	assert.Zero(t, mc.InFlightCalls(), "the deferred EndCall must clear the count")
	assert.False(t, mc.LastActivity().IsZero(), "an admitted prompts/get stamps activity at its end")
}

func TestIdleSleepBookkeeping_BracketsResourceRead(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := mcpserver.NewMCPServer("res-upstream", "0.0.1", mcpserver.WithResourceCapabilities(false, false))
	srv.AddResource(mcp.NewResource("file:///block.md", "block"), func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		close(started)
		<-release
		return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: "ok"}}, nil
	})

	mc := newTestClientForHealth(t)
	mc.coreClient = connectCoreTo(t, "res-upstream", srv)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = mc.ReadResource(context.Background(), "file:///block.md")
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the blocking resource handler")
	}
	require.Eventually(t, func() bool { return mc.InFlightCalls() == 1 }, time.Second, 5*time.Millisecond,
		"the in-flight count must be set for the whole resource read")
	assert.True(t, mc.LastActivity().IsZero(),
		"resources/read stamps activity at the end of the call, not when it starts")

	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ReadResource to return")
	}
	assert.Zero(t, mc.InFlightCalls(), "the deferred EndCall must clear the count")
	assert.False(t, mc.LastActivity().IsZero(), "an admitted resources/read stamps activity at its end")
}

// A prompt or resource request refused before the transport is not activity:
// the idle clock must not move and the in-flight count must stay balanced.
func TestIdleSleepBookkeeping_RefusedDispatchesDoNotStamp(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*Client) error
	}{
		{"GetPrompt", func(mc *Client) error {
			_, err := mc.GetPrompt(context.Background(), "p", nil)
			return err
		}},
		{"ReadResource", func(mc *Client) error {
			_, err := mc.ReadResource(context.Background(), "file:///x")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := newTestClientForHealth(t)
			mc.StateManager.Reset() // disconnected: refused before the transport
			require.Error(t, tc.call(mc))
			assert.True(t, mc.LastActivity().IsZero(), "a refused request must not stamp the idle clock")
			assert.Zero(t, mc.InFlightCalls(), "the deferred EndCall must clear the count on the refusal path too")
		})
	}
}
