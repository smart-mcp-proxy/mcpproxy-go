package upstream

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
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

func wakeBoolPtr(v bool) *bool { return &v }

// newWakeToolUpstreamServer exposes one read-only tool "echo" whose annotation
// carries a TITLE. The StateView strips that title (Spec 137), so a post-wake
// re-check that compares against the StateView copy refuses an unchanged tool.
// The approval-contract comparison must ignore it on both sides.
func newWakeToolUpstreamServer() *mcpserver.MCPServer {
	srv := mcpserver.NewMCPServer("test-upstream", "0.0.1", mcpserver.WithToolCapabilities(true))
	tool := mcp.NewTool("echo",
		mcp.WithDescription("Echo a message"),
		mcp.WithReadOnlyHintAnnotation(true),
	)
	tool.Annotations.Title = "Echo"
	srv.AddTool(tool, func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	return srv
}

// connectWakeFixture connects one tool upstream and returns the manager, the
// client and the fresh tool definition on that connection.
func connectWakeFixture(t *testing.T) (*Manager, string, *config.ToolMetadata) {
	t.Helper()
	return connectWakeFixtureWithLogger(t, zap.NewNop())
}

// connectWakeFixtureWithLogger is connectWakeFixture with the manager built on
// logger from the start: tests that observe the manager's own logs must inject
// the observer at construction, never by writing the logger field afterwards
// (the manager's background goroutines read it concurrently).
func connectWakeFixtureWithLogger(t *testing.T, logger *zap.Logger) (*Manager, string, *config.ToolMetadata) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	m := newTestManagerWithLogger(t, logger)
	fixture := servertest.NewTestStreamableHTTPServer(newWakeToolUpstreamServer())
	t.Cleanup(func() { closeHTTPFixture(fixture) })
	const server = "wake"
	cfg := &config.ServerConfig{Name: server, Enabled: true, Protocol: "streamable-http", URL: fixture.URL}
	require.NoError(t, m.AddServerConfig(server, cfg))
	client, ok := m.GetClient(server)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	tools, err := client.ListToolsFresh(ctx)
	require.NoError(t, err)
	require.Len(t, tools, 1)
	return m, server, tools[0]
}

// approvalRecordFor is the record a dispatch gate would have captured for the
// fresh definition: the pre-sleep contract, with the title kept out of the
// contract annotations exactly as the approval producer stores it.
func approvalRecordFor(server string, fresh *config.ToolMetadata) *storage.ToolApprovalRecord {
	annotations := fresh.Annotations
	rec := &storage.ToolApprovalRecord{
		ServerName:          server,
		ToolName:            fresh.Name,
		Status:              storage.ToolApprovalStatusApproved,
		CurrentHash:         "recorded-hash",
		CurrentDescription:  fresh.Description,
		CurrentSchema:       fresh.ParamsJSON,
		CurrentOutputSchema: fresh.OutputSchemaJSON,
	}
	if annotations != nil {
		copied := *annotations
		copied.Title = ""
		rec.CurrentAnnotations = &copied
	}
	return rec
}

// A titled tool is released on the first call after the wake: the approval
// contract never reads titles, so the StateView's title strip cannot make an
// unchanged definition look changed.
func TestIdleSleep_WakeReleasesTitledTool(t *testing.T) {
	m, server, fresh := connectWakeFixture(t)
	require.NotEmpty(t, fresh.Annotations.Title, "fixture: the upstream tool carries a title")
	client, ok := m.GetClient(server)
	require.True(t, ok)
	rec := approvalRecordFor(server, fresh)

	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == server })

	epoch, woke, err := m.WakeToolIfSleeping(context.Background(), server, fresh.Name, rec)
	require.NoError(t, err, "an unchanged titled tool must be released")
	assert.True(t, woke)
	assert.NotZero(t, epoch, "the wake returns the connection epoch to pin the dispatch")
	assert.True(t, client.IsConnected())
}

// A tool whose definition changed while the server slept is refused with the
// canonical message, on the connection the wake opened.
func TestIdleSleep_WakeRefusesChangedTool(t *testing.T) {
	m, server, fresh := connectWakeFixture(t)
	client, ok := m.GetClient(server)
	require.True(t, ok)
	rec := approvalRecordFor(server, fresh)
	rec.CurrentDescription = "the pre-sleep description"

	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == server })

	_, woke, err := m.WakeToolIfSleeping(context.Background(), server, fresh.Name, rec)
	require.True(t, woke)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed while the server was sleeping")
}

// resources/read wakes a sleeping server through the same helper.
func TestIdleSleep_ResourceReadWakesSleepingServer(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "r", &config.ServerConfig{Name: "res-srv", Enabled: true}, 1)
	client, ok := m.GetClient("r")
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == "res-srv" })

	_, err := m.ReadResource(context.Background(), "res-srv", "file:///doc0.md")
	require.NoError(t, err)
	assert.True(t, client.IsConnected(), "resources/read must wake a sleeping server")
}

// A server that is down (not sleeping) with reconnect_on_use=false keeps its
// old refusal and never stamps the idle clock.
func TestIdleSleep_DownServerWithoutReconnectOnUseStillRefused(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("down", false))
	client.StateManager.SetError(context.DeadlineExceeded)
	m.SetSleepingChecker(func(string) bool { return false })

	_, err := m.CallTool(context.Background(), "down:any_tool", nil)
	require.Error(t, err, "reconnect_on_use keeps its old meaning for a non-sleeping server")
	assert.True(t, client.LastActivity().IsZero(), "no wake was attempted, so nothing stamped the clock")
	assert.False(t, client.IsConnected())
}

// The reconnect budget is 15 s for every wake and every non-sleeping
// reconnect_on_use recovery (spec 144 "Kept for v1": that flag's budget is
// unchanged).
func TestDispatchReconnectTimeoutIs15s(t *testing.T) {
	ctx, cancel := wakeContext(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	assert.InDelta(t, 15*time.Second, time.Until(deadline), float64(time.Second))
}

// approvalContractMatchesFresh is the release rule: it must answer exactly as
// the v5 approval hash would, with titles excluded on both sides.
func TestApprovalContractMatchesFresh(t *testing.T) {
	fresh := func() *config.ToolMetadata {
		return &config.ToolMetadata{
			Name:        "echo",
			Description: "Echo",
			ParamsJSON:  `{"type":"object","properties":{"text":{"type":"string"}}}`,
			Annotations: &config.ToolAnnotations{
				Title:        "Echo",
				ReadOnlyHint: wakeBoolPtr(true),
			},
		}
	}
	record := func() *storage.ToolApprovalRecord {
		return &storage.ToolApprovalRecord{
			ServerName:         "s",
			ToolName:           "echo",
			Status:             storage.ToolApprovalStatusApproved,
			CurrentHash:        "h",
			CurrentDescription: "Echo",
			CurrentSchema:      `{"properties":{"text":{"type":"string"}},"type":"object"}`,
			CurrentAnnotations: &config.ToolAnnotations{ReadOnlyHint: wakeBoolPtr(true)},
		}
	}

	assert.True(t, approvalContractMatchesFresh(record(), fresh()),
		"key order and the title do not change the contract")

	changed := fresh()
	changed.Description = "Echo v2"
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a changed description is refused")

	changed = fresh()
	changed.ParamsJSON = `{"type":"object","properties":{"n":{"type":"number"}}}`
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a changed input schema is refused")

	changed = fresh()
	changed.OutputSchemaJSON = `{"type":"string"}`
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a new output schema is refused")

	changed = fresh()
	changed.Annotations = &config.ToolAnnotations{ReadOnlyHint: wakeBoolPtr(false)}
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a flipped safety hint is refused")

	titleOnly := fresh()
	titleOnly.Annotations = &config.ToolAnnotations{Title: "Renamed", ReadOnlyHint: wakeBoolPtr(true)}
	assert.True(t, approvalContractMatchesFresh(record(), titleOnly), "a title-only change is never a contract change")

	assert.False(t, approvalContractMatchesFresh(nil, fresh()), "no record cannot certify a definition")

	empty := &storage.ToolApprovalRecord{ServerName: "s", ToolName: "echo"}
	assert.True(t, approvalContractMatchesFresh(empty, fresh()),
		"a record with no contract snapshot cannot contradict the fresh definition")

	legacy := record()
	legacy.CurrentAnnotations = nil
	legacy.HashSchemaVersion = 0
	assert.True(t, approvalContractMatchesFresh(legacy, fresh()),
		"a pre-annotation record keeps the upgrade leniency")
}

// TestWake_SlowConnectUsesResolvedInitTimeoutNot15s is Spec 144 FR-041 / review
// Dec 23 item 1: the wake runs on its OWN context, bounded by the resolved
// init_timeout (here 60 s), never by the flat 15 s dispatchReconnectTimeout.
// Holding the initialize handshake past 15 s must NOT kill the wake; releasing
// it lets a 20 s+ wake succeed. An ordinary reconnect_on_use attempt keeps its
// 15 s budget (TestDispatchReconnectTimeoutIs15s).
func TestWake_SlowConnectUsesResolvedInitTimeoutNot15s(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	tmpDir := t.TempDir()
	gc := &config.Config{DataDir: tmpDir, InitTimeout: durPtr(60 * time.Second)}
	m := NewManager(zap.NewNop(), gc, nil, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.DisconnectAll() })
	m.SetServiceGate(nil)
	m.SetSleepingChecker(func(name string) bool { return name == "slow" })

	entered := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	hooks := &mcpserver.Hooks{}
	hooks.AddBeforeAny(func(_ context.Context, _ any, method mcp.MCPMethod, _ any) {
		if method != mcp.MethodInitialize {
			return
		}
		entered <- struct{}{}
		<-releaseCh
	})
	mcpSrv := mcpserver.NewMCPServer("slow", "0.0.1", mcpserver.WithToolCapabilities(true), mcpserver.WithHooks(hooks))
	tool := mcp.NewTool("echo", mcp.WithDescription("Echo"), mcp.WithReadOnlyHintAnnotation(true))
	mcpSrv.AddTool(tool, func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	ts := servertest.NewTestStreamableHTTPServer(mcpSrv)
	t.Cleanup(func() { closeHTTPFixture(ts) })

	const server = "slow"
	require.NoError(t, m.AddServerConfig(server, &config.ServerConfig{
		Name: server, Enabled: true, Protocol: "streamable-http", URL: ts.URL,
	}))
	client, ok := m.GetClient(server)
	require.True(t, ok)

	// First caller starts the real wake path (own context = resolved init_timeout).
	done := make(chan struct{}, 1)
	go func() {
		_, woke, err := m.WakeToolIfSleeping(context.Background(), server, "echo", nil)
		require.True(t, woke)
		require.NoError(t, err)
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the wake never reached the initialize handshake")
	}
	require.True(t, client.IsWakeInFlight(), "the wake flight is set while connecting")
	require.Eventually(t, func() bool { return client.IsConnecting() }, 5*time.Second, 10*time.Millisecond,
		"the wake must still be connecting")

	// The wake's own context is the resolved init_timeout (60 s): after 20 s
	// (> 15 s, the reconnect_on_use budget) the connect attempt is still
	// alive. A 15 s bound would have failed it by now.
	time.Sleep(20 * time.Second)
	require.True(t, client.IsConnecting(), "the wake must survive past the 15 s reconnect_on_use budget")

	// Release the handshake: the wake (bounded by 60 s, not 15 s) succeeds.
	close(releaseCh)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the slow wake never completed")
	}
	require.True(t, client.IsConnected(), "a successful wake leaves the client connected")
	require.False(t, client.IsWakeInFlight(), "the connect edge cleared the flight")
	require.NoError(t, client.Disconnect(), "release the test upstream so closeHTTPFixture can shut down")
}

// TestWake_FailedWakeRetainedUntilConnect_SkipsServiceRedial is Spec 144
// FR-042 + review Dec 22 item 8: a failed wake stays set until the next
// successful connect, callers in that window get the stored failure, and a
// service-ready event does not redial the server while the flight is retained.
func TestWake_FailedWakeRetainedUntilConnect_SkipsServiceRedial(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	m := newTestManager(t)
	m.SetServiceGate(nil)
	m.SetSleepingChecker(func(name string) bool { return name == "fail" })

	const server = "fail"
	require.NoError(t, m.AddServerConfig(server, &config.ServerConfig{
		Name: server, Enabled: true, Protocol: "streamable-http", URL: "http://127.0.0.1:1",
	}))
	client, ok := m.GetClient(server)
	require.True(t, ok)

	epoch, woke, err := m.WakeToolIfSleeping(context.Background(), server, "echo", nil)
	require.True(t, woke)
	require.Error(t, err, "the connect to a dead port must fail")
	require.Zero(t, epoch)
	assert.True(t, client.IsWakeInFlight(), "a failed wake is retained until the next successful connect")

	// A second caller in the failed window gets the stored failure, no second dial.
	epoch2, woke2, err2 := m.WakeToolIfSleeping(context.Background(), server, "echo", nil)
	require.True(t, woke2)
	require.Error(t, err2)
	require.Zero(t, epoch2)

	// A service-ready event for a dependent is a background path: it must not
	// tear down or redial a server whose wake is retained in its failed state.
	before := client.LastActivity()
	require.NoError(t, m.RetryConnection(server))
	require.False(t, client.IsConnected(), "service-ready must not redial a retained failed wake")
	require.True(t, client.IsWakeInFlight(), "the failed flight is still retained")
	assert.False(t, client.LastActivity().After(before), "the skipped redial must not stamp activity")
}

// ITEM 1: a secret change while sleeping marks the server stale; the wake
// rebuilds the client with fresh secret resolution, so the rebuilt (new
// InstanceID) instance is the one connected — the old handle is never dialed.
func TestWake_RebuildsClientForChangedSecret(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	m := newTestManagerWithLogger(t, zap.NewNop())
	m.SetSleepingChecker(func(name string) bool { return name == "secret-srv" })

	upstream := mcpserver.NewMCPServer("ts", "0.1", mcpserver.WithToolCapabilities(true))
	tool := mcp.NewTool("echo", mcp.WithDescription("Echo"), mcp.WithReadOnlyHintAnnotation(true))
	upstream.AddTool(tool, func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	ts := servertest.NewTestStreamableHTTPServer(upstream)
	t.Cleanup(func() { closeHTTPFixture(ts) })

	const server = "secret-srv"
	require.NoError(t, m.AddServerConfig(server, &config.ServerConfig{
		Name: server, Enabled: true, Protocol: "streamable-http", URL: ts.URL,
	}))
	client, ok := m.GetClient(server)
	require.True(t, ok)
	oldInstance := client.InstanceID()
	assert.False(t, client.IsConnected(), "fixture: the client starts disconnected")

	// A secret changed while the server slept: remember it instead of restarting.
	m.MarkWakeSecretsStale(server)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	epoch, woke, err := m.WakeIfSleeping(ctx, server)
	require.NoError(t, err, "the wake to a healthy fixture must succeed")
	assert.True(t, woke)
	assert.NotZero(t, epoch)

	client, ok = m.GetClient(server)
	require.True(t, ok)
	assert.NotEqual(t, oldInstance, client.InstanceID(),
		"the wake must connect the rebuilt instance, never the stale handle")
	assert.True(t, client.IsConnected(), "the rebuilt instance must be connected")
	assert.False(t, client.IsWakeInFlight(), "a successful wake clears the flight")
	assert.Equal(t, epoch, client.ConnectionEpoch(), "the returned epoch pins the dispatch")
}

// ITEM 2: a definitive sleeper-wake connect failure fires the callback once
// with the server name and a positive duration; a service-wait refusal does not.
func TestWakeFailedCallback_FiresOnConnectFailure(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	m := newTestManager(t)
	m.SetServiceGate(nil)
	m.SetSleepingChecker(func(name string) bool { return name == "fail" })

	const server = "fail"
	require.NoError(t, m.AddServerConfig(server, &config.ServerConfig{
		Name: server, Enabled: true, Protocol: "streamable-http", URL: "http://127.0.0.1:1",
	}))
	client, _ := m.GetClient(server)

	var gotName string
	var gotMs int64
	fired := make(chan struct{}, 1)
	m.SetWakeFailedCallback(func(name string, wakeMs int64) {
		gotName = name
		gotMs = wakeMs
		fired <- struct{}{}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, woke, err := m.WakeToolIfSleeping(ctx, server, "echo", nil)
	require.True(t, woke)
	require.Error(t, err, "the connect to a dead port must fail")

	select {
	case <-fired:
	case <-time.After(10 * time.Second):
		t.Fatal("wake-failed callback did not fire")
	}
	assert.Equal(t, server, gotName)
	assert.Greater(t, gotMs, int64(0), "wake_ms must be positive")
	assert.True(t, client.IsWakeInFlight(), "a failed wake is retained until the next connect")
}

// ITEM 2: a service-wait refusal (Spec 144 FR-043) is never a failed wake,
// so the callback must not fire.
func TestWakeFailedCallback_NotFiredOnServiceWait(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	m := newTestManager(t)
	m.SetSleepingChecker(func(name string) bool { return name == "wait" })
	m.SetServiceGate(func([]string) *types.ServiceWait {
		return &types.ServiceWait{Service: "dep", Detail: "starting"}
	})

	const server = "wait"
	require.NoError(t, m.AddServerConfig(server, &config.ServerConfig{
		Name:      server,
		Enabled:   true,
		Protocol:  "streamable-http",
		URL:       "http://127.0.0.1:1",
		DependsOn: []string{"dep"},
	}))

	var fired int
	m.SetWakeFailedCallback(func(name string, wakeMs int64) { fired++ })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, woke, err := m.WakeToolIfSleeping(ctx, server, "echo", nil)
	require.True(t, woke)
	var waitErr *WakeWaitingForServiceError
	require.ErrorAs(t, err, &waitErr, "a service wait must be a refusal, not a failed wake")
	assert.Zero(t, fired, "the callback must not fire for a service-wait refusal")
}
