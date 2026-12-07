package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// The code-execution bridge holds the managed client directly, so it
// used to bypass Manager.callTool's reconnect_on_use branch: a script reaching
// a sleeping server got "client not connected" and the server never woke. The
// bridge must stamp activity and wake an eligible sleeping server before an
// unpinned dispatch.
func TestCodeExecution_WakesSleepingServer(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true, ReconnectOnUse: true},
	})
	up := startCountingUpstream(t, proxy, rt, "sleepy", readSpec("echo"))

	client, ok := proxy.upstreamManager.GetClient("sleepy")
	require.True(t, ok)
	liveCfg := *client.GetConfig()
	liveCfg.ReconnectOnUse = true
	client.SetConfig(&liveCfg)

	require.NoError(t, client.Disconnect())
	require.False(t, client.IsConnected())
	rt.Supervisor().StateView().UpdateServer("sleepy", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", true)

	call := runSandboxCallTool(t, proxy, adminCtx(), "sleepy", "echo")
	assert.True(t, call.OK, "the script call must succeed after the wake: code=%s message=%s", call.Code, call.Message)
	assert.Equal(t, int64(1), up.count.Load(), "the call must reach the upstream after the wake")
	assert.True(t, client.IsConnected(), "the sleeping server must be connected after the wake")
	assert.False(t, client.LastActivity().IsZero(), "the wake request must stamp activity")
}
