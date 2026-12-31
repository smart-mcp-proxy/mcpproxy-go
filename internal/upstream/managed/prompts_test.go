package managed

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// newTestDisconnectedClient returns a managed.Client that has never
// connected, i.e. IsConnected() is false — the state newly-registered or
// dropped servers are in.
func newTestDisconnectedClient(t *testing.T) *Client {
	t.Helper()
	mc := &Client{logger: zap.NewNop()}
	mc.SetConfig(&config.ServerConfig{Name: "test-server"})
	mc.StateManager = types.NewStateManager()
	return mc
}

// newTestPromptManagedUpstream builds a real in-process MCP server that
// advertises Capabilities.Prompts and serves one "greeting" prompt.
func newTestPromptManagedUpstream(t *testing.T) *mcpserver.MCPServer {
	t.Helper()
	srv := mcpserver.NewMCPServer("test-upstream", "0.0.1",
		mcpserver.WithToolCapabilities(true),
		mcpserver.WithPromptCapabilities(true),
	)
	srv.AddPrompt(
		mcp.NewPrompt("greeting", mcp.WithPromptDescription("Say hello")),
		func(_ context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{
				Description: "A greeting",
				Messages: []mcp.PromptMessage{
					{Role: mcp.RoleAssistant, Content: mcp.TextContent{Type: "text", Text: "hello"}},
				},
			}, nil
		},
	)
	return srv
}

// connectedManagedTestClient creates a real managed.Client wired to an
// in-process MCP test server and connects it.
func connectedManagedTestClient(t *testing.T, url string) *Client {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	cfg := &config.ServerConfig{
		Name:     "test-server",
		Protocol: "streamable-http",
		URL:      url,
		Enabled:  true,
	}
	mc, err := NewClient("test-client", cfg, zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, mc.Connect(ctx))
	t.Cleanup(func() { _ = mc.Disconnect() })

	return mc
}

func TestClient_ListPrompts_NotConnected_ReturnsError(t *testing.T) {
	mc := newTestDisconnectedClient(t)

	prompts, err := mc.ListPrompts(context.Background())
	require.Error(t, err)
	assert.Nil(t, prompts)
	assert.Contains(t, err.Error(), "not connected")
}

func TestClient_ListPrompts_Success(t *testing.T) {
	upstream := newTestPromptManagedUpstream(t)
	testServer := servertest.NewTestStreamableHTTPServer(upstream)
	defer closeHTTPFixture(testServer)

	mc := connectedManagedTestClient(t, testServer.URL)

	prompts, err := mc.ListPrompts(context.Background())
	require.NoError(t, err)
	require.Len(t, prompts, 1)
	assert.Equal(t, "greeting", prompts[0].Name)
}

// TestClient_SetConfig_PropagatesExposePromptsToCoreClient is the regression
// test for PR #973 review's P2 finding: coreClient.config is set once at
// connect time and never reassigned, so a config hot-reload that only
// flipped expose_prompts left the underlying core.Client enforcing the
// stale value. managed.Client.SetConfig must push the new ExposePrompts
// value down to the coreClient without requiring a reconnect.
func TestClient_SetConfig_PropagatesExposePromptsToCoreClient(t *testing.T) {
	upstream := newTestPromptManagedUpstream(t)
	testServer := servertest.NewTestStreamableHTTPServer(upstream)
	defer closeHTTPFixture(testServer)

	mc := connectedManagedTestClient(t, testServer.URL)

	prompts, err := mc.ListPrompts(context.Background())
	require.NoError(t, err)
	assert.NotEmpty(t, prompts, "prompts must be exposed before the toggle")

	updated := config.CopyServerConfig(mc.GetConfig())
	exposePrompts := false
	updated.ExposePrompts = &exposePrompts
	mc.SetConfig(updated)

	prompts, err = mc.ListPrompts(context.Background())
	require.NoError(t, err)
	assert.Nil(t, prompts, "SetConfig must push expose_prompts:false down to the coreClient without a reconnect")
}

func TestClient_ListPrompts_UpstreamError(t *testing.T) {
	upstream := newTestPromptManagedUpstream(t)
	testServer := servertest.NewTestStreamableHTTPServer(upstream)
	mc := connectedManagedTestClient(t, testServer.URL)

	// Close the upstream out from under an established, "ready" client so the
	// next request fails at the transport layer instead of via IsConnected().
	closeHTTPFixture(testServer)

	prompts, err := mc.ListPrompts(context.Background())
	require.Error(t, err)
	assert.Nil(t, prompts)
}

func TestClient_GetPrompt_NotConnected_ReturnsError(t *testing.T) {
	mc := newTestDisconnectedClient(t)

	result, err := mc.GetPrompt(context.Background(), "greeting", nil)
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "not connected")
}

func TestClient_GetPrompt_Success(t *testing.T) {
	upstream := newTestPromptManagedUpstream(t)
	testServer := servertest.NewTestStreamableHTTPServer(upstream)
	defer closeHTTPFixture(testServer)

	mc := connectedManagedTestClient(t, testServer.URL)

	result, err := mc.GetPrompt(context.Background(), "greeting", nil)
	require.NoError(t, err)
	require.Len(t, result.Messages, 1)
	textContent, ok := result.Messages[0].Content.(mcp.TextContent)
	require.True(t, ok)
	assert.Equal(t, "hello", textContent.Text)
}

func TestClient_GetPrompt_UpstreamError(t *testing.T) {
	upstream := newTestPromptManagedUpstream(t)
	testServer := servertest.NewTestStreamableHTTPServer(upstream)
	mc := connectedManagedTestClient(t, testServer.URL)

	closeHTTPFixture(testServer)

	result, err := mc.GetPrompt(context.Background(), "greeting", nil)
	require.Error(t, err)
	assert.Nil(t, result)
}

type stalledCompletions struct{ release chan struct{} }

func (s stalledCompletions) CompletePromptArgument(ctx context.Context, _ string, _ mcp.CompleteArgument, _ mcp.CompleteContext) (*mcp.Completion, error) {
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return &mcp.Completion{}, nil
}

// Clients drop a completion request whenever the user types on, so an
// abandoned one must not count as a broken connection.
func TestManagedClient_AbandonedCompletionKeepsConnection(t *testing.T) {
	stalled := stalledCompletions{release: make(chan struct{})}
	fixture := servertest.NewTestStreamableHTTPServer(mcpserver.NewMCPServer("up", "0",
		mcpserver.WithPromptCapabilities(true), mcpserver.WithCompletions(), mcpserver.WithPromptCompletionProvider(stalled)))
	defer closeHTTPFixture(fixture)
	defer close(stalled.release)
	c := connectedManagedTestClient(t, fixture.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.CompletePromptArgument(ctx, "greeting", mcp.CompleteArgument{Name: "who"}, mcp.CompleteContext{})
	require.Error(t, err)
	assert.True(t, c.IsConnected(), "state: %s", c.StateManager.GetState())
}

// A cancelled prompts/get, or a server error whose text mentions a
// timeout, must not mark a healthy upstream as disconnected; only a
// transport-raised connection error may.
func TestClassifyPromptGetError_KeepsConnectionUnlessTransportFails(t *testing.T) {
	// Caller canceled: never touch server state, no probe.
	mc := newTestClientForHealth(t)
	prober := newRecordingProber(nil)
	mc.healthProbe = prober
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mc.classifyPromptGetError(ctx,
		fmt.Errorf("GetPrompt failed for 'greeting': %w", transport.NewError(context.Canceled)),
		mc.connectionEpoch.Load())
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, prober.pingCount())

	// Server-answered error mentioning a timeout: connection works.
	mc = newTestClientForHealth(t)
	mc.classifyPromptGetError(context.Background(),
		fmt.Errorf("GetPrompt failed for 'greeting': %w", errors.New("rendering timeout after 30s")),
		mc.connectionEpoch.Load())
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())

	// Ambiguous cancellation with a live caller context: probe, stay Ready.
	mc = newTestClientForHealth(t)
	prober = newRecordingProber(nil)
	mc.healthProbe = prober
	mc.classifyPromptGetError(context.Background(),
		fmt.Errorf("GetPrompt failed for 'greeting': %w", transport.NewError(context.DeadlineExceeded)),
		mc.connectionEpoch.Load())
	prober.waitForPing(t)
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())

	// Hard transport failure still marks the server unhealthy.
	mc = newTestClientForHealth(t)
	mc.classifyPromptGetError(context.Background(),
		fmt.Errorf("GetPrompt failed for 'greeting': %w",
			transport.NewError(errors.New("dial tcp 127.0.0.1:1: connect: connection refused"))),
		mc.connectionEpoch.Load())
	assert.Equal(t, types.StateError, mc.StateManager.GetState())
}

// A client that gives up on a slow prompts/get says nothing about the
// upstream's connection.
func TestClient_GetPrompt_AbandonedByCallerKeepsConnection(t *testing.T) {
	for name, abandon := range map[string]func() (context.Context, context.CancelFunc){
		"cancelled": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(500*time.Millisecond, cancel)
			return ctx, cancel
		},
		"deadline passed": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 500*time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			release, started := make(chan struct{}), make(chan struct{})
			srv := mcpserver.NewMCPServer("up", "0", mcpserver.WithPromptCapabilities(true))
			srv.AddPrompt(mcp.NewPrompt("slow"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return &mcp.GetPromptResult{}, nil
			})
			fixture := servertest.NewTestStreamableHTTPServer(srv)
			defer closeHTTPFixture(fixture)
			defer close(release)
			mc := connectedManagedTestClient(t, fixture.URL)

			ctx, cancel := abandon()
			defer cancel()
			_, err := mc.GetPrompt(ctx, "slow", nil)
			require.Error(t, err)
			select {
			case <-started:
			default:
				t.Fatal("the request never reached the server")
			}
			assert.True(t, mc.IsConnected(), "state: %s", mc.StateManager.GetState())
		})
	}
}

func TestClient_GetPrompt_ErrorAnswerKeepsConnection(t *testing.T) {
	srv := mcpserver.NewMCPServer("up", "0", mcpserver.WithPromptCapabilities(true))
	srv.AddPrompt(mcp.NewPrompt("report"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return nil, errors.New("database timeout")
	})
	fixture := servertest.NewTestStreamableHTTPServer(srv)
	defer closeHTTPFixture(fixture)
	mc := connectedManagedTestClient(t, fixture.URL)

	_, err := mc.GetPrompt(context.Background(), "report", nil)
	require.ErrorContains(t, err, "database timeout")
	assert.True(t, mc.IsConnected(), "state: %s", mc.StateManager.GetState())
}
