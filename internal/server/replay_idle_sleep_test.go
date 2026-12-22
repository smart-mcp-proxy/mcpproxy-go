package server

// replay_idle_sleep_test.go - REST replay reaches the managed client directly
// (runtime.ReplayToolCall -> Client.CallToolOnEpoch). It used to refuse a
// sleeping server at the live identity check; it must instead wake it through
// the same eligibility and pinning the other front-door routes use, then
// replay on the connection the wake opened.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

func TestReplayToolCall_WakesSleepingServer(t *testing.T) {
	mainSrv, proxy, rt, up, callID := replayGateFixture(t, readSpec("create_issue"))

	client, ok := proxy.upstreamManager.GetClient("github")
	require.True(t, ok)
	liveCfg := *client.GetConfig()
	liveCfg.ReconnectOnUse = true
	client.SetConfig(&liveCfg)

	require.NoError(t, client.Disconnect())
	require.False(t, client.IsConnected())
	rt.Supervisor().StateView().UpdateServer("github", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("github", true)
	before := client.LastActivity()

	result, err := mainSrv.ReplayToolCall(auth.WithAuthContext(context.Background(), auth.AdminContext()), callID, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 1, len(up.dispatched()), "the replay must reach the upstream after the wake")
	assert.True(t, client.IsConnected(), "a successful wake leaves the client connected")
	assert.True(t, client.LastActivity().After(before), "the replayed dispatch stamps activity")
}
