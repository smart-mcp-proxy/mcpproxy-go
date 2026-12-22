package server

// mcp_idle_sleep_wake_test.go - wake + approval re-check on every tool route.
// A sleeping server is woken independent of reconnect_on_use, and the called
// tool's FRESH definition is compared with the approval record the gate
// captured before the wake (never with the StateView copy, whose annotations
// are title-stripped, Spec 137). A changed definition is refused with the
// canonical "changed while the server was sleeping" message and zero upstream
// calls.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// sleepTestServer stops the server's client and publishes the sleep marker
// the way the supervisor's ActionSleep does.
func sleepTestServer(t *testing.T, proxy *MCPProxyServer, rt *runtime.Runtime, serverName string) {
	t.Helper()
	client, ok := proxy.upstreamManager.GetClient(serverName)
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	require.False(t, client.IsConnected())
	rt.Supervisor().StateView().UpdateServer(serverName, func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest(serverName, true)
}

// seedWakeContract rewrites the tool's approval record into the pre-sleep
// contract a dispatch gate would have captured: a recorded hash, the live
// definition from the connected client and title-free annotations (the record
// keeps titles in separate fields, Spec 137). mutate edits it, e.g. to describe
// a definition that changed while the server slept. Call it BEFORE sleeping.
func seedWakeContract(t *testing.T, proxy *MCPProxyServer, server, tool string, mutate func(*storage.ToolApprovalRecord)) {
	t.Helper()
	client, ok := proxy.upstreamManager.GetClient(server)
	require.True(t, ok)
	tools, err := client.ListToolsFresh(context.Background())
	require.NoError(t, err)
	var fresh *config.ToolMetadata
	for _, candidate := range tools {
		if candidate != nil && candidate.Name == tool {
			fresh = candidate
			break
		}
	}
	require.NotNil(t, fresh, "the upstream must list %q", tool)

	rec, err := proxy.storage.GetToolApproval(server, tool)
	require.NoError(t, err)
	require.NotNil(t, rec)
	rec.CurrentHash = "wake-contract-hash"
	rec.CurrentDescription = fresh.Description
	rec.CurrentSchema = fresh.ParamsJSON
	rec.CurrentOutputSchema = fresh.OutputSchemaJSON
	rec.CurrentAnnotations = titleFreeToolAnnotations(fresh.Annotations)
	if mutate != nil {
		mutate(rec)
	}
	require.NoError(t, proxy.storage.SaveToolApproval(rec))
}

// changedSchema is the definition change used throughout: a new required
// property the approval never certified.
func changedSchema(rec *storage.ToolApprovalRecord) {
	rec.CurrentSchema = `{"type":"object","properties":{"x":{"type":"string"}}}`
}

// A tool WITH a title is released on the first call after the wake. The title
// reaches the upstream listing but is stripped from the StateView, so a
// re-check against the StateView copy would refuse the unchanged tool.
func TestIdleSleep_CallToolVariantReleasesTitledToolAfterWake(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	spec := readSpec("echo")
	spec.Title = "Echo"
	up := startCountingUpstream(t, proxy, rt, "sleepy", spec)

	seedWakeContract(t, proxy, "sleepy", "echo", nil)
	sleepTestServer(t, proxy, rt, "sleepy")

	_, text := callToolReadResult(t, proxy, adminCtx(), "sleepy:echo")
	assert.NotContains(t, text, "changed while the server was sleeping", "a title-only difference is not a contract change")
	assert.NotContains(t, text, "is not connected")
	assert.Equal(t, int64(1), up.count.Load(), "the titled tool must be dispatched after the wake")
}

// A tool whose definition changed while the server slept is refused, and the
// changed definition never reaches the upstream.
func TestIdleSleep_CallToolVariantRefusesChangedToolAfterWake(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up := startCountingUpstream(t, proxy, rt, "sleepy", readSpec("echo"))

	seedWakeContract(t, proxy, "sleepy", "echo", changedSchema)
	sleepTestServer(t, proxy, rt, "sleepy")

	_, text := callToolReadResult(t, proxy, adminCtx(), "sleepy:echo")
	assert.Contains(t, text, "changed while the server was sleeping")
	assert.Equal(t, int64(0), up.count.Load(), "the changed tool must never run")
}

// The code_execution bridge carries the same release rule.
func TestCodeExecution_RefusesChangedToolAfterWake(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	up := startCountingUpstream(t, proxy, rt, "sleepy", readSpec("echo"))

	seedWakeContract(t, proxy, "sleepy", "echo", changedSchema)
	sleepTestServer(t, proxy, rt, "sleepy")

	call := runSandboxCallTool(t, proxy, adminCtx(), "sleepy", "echo")
	assert.False(t, call.OK, "the changed tool must be refused inside the script")
	assert.Contains(t, call.Message, "changed while the server was sleeping")
	assert.Equal(t, int64(0), up.count.Load())
}

// Direct mode carries the same release rule.
func TestIdleSleep_DirectModeRefusesChangedToolAfterWake(t *testing.T) {
	f := newDirectRoutingFixture(t, directServerSpec{server: "github", tools: []toolSpec{readSpec("echo")}})

	seedWakeContract(t, f.proxy, "github", "echo", changedSchema)
	sleepTestServer(t, f.proxy, f.rt, "github")

	result := f.call(t, adminCtx(), "github", "echo")
	f.refused(t, result, "changed while the server was sleeping")
}

// REST replay carries the same release rule.
func TestReplayToolCall_RefusesChangedToolAfterWake(t *testing.T) {
	mainSrv, proxy, rt, up, callID := replayGateFixture(t, readSpec("create_issue"))

	seedWakeContract(t, proxy, "github", "create_issue", changedSchema)
	sleepTestServer(t, proxy, rt, "github")

	_, err := mainSrv.ReplayToolCall(adminCtx(), callID, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed while the server was sleeping")
	require.Empty(t, up.dispatched(), "the changed tool must never reach the upstream")
}

// Control for the route above: a matching contract is not refused, so the
// refusal is driven by the definition change and not by the sleep fixture.
func TestReplayToolCall_ReleasesMatchingContractAfterWake(t *testing.T) {
	mainSrv, proxy, rt, up, callID := replayGateFixture(t, readSpec("create_issue"))

	seedWakeContract(t, proxy, "github", "create_issue", nil)
	sleepTestServer(t, proxy, rt, "github")

	_, err := mainSrv.ReplayToolCall(adminCtx(), callID, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, len(up.dispatched()), "the unchanged tool is replayed after the wake")
}

// A server that is down (not sleeping) with reconnect_on_use=false keeps its
// established fast refusal: waking is sleep-scoped only.
func TestIdleSleep_DownServerWithoutReconnectOnUseStillRefused(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up := startCountingUpstream(t, proxy, rt, "sleepy", readSpec("echo"))
	client, ok := proxy.upstreamManager.GetClient("sleepy")
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", false)

	_, text := callToolReadResult(t, proxy, adminCtx(), "sleepy:echo")
	assert.Contains(t, text, "is not connected")
	assert.Equal(t, int64(0), up.count.Load())
}
