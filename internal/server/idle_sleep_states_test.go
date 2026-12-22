package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// IdleSleepStates is the core side of the REST sleep object (Spec 144
// FR-026): the timestamps come from the supervisor's retained snapshot, where
// the sleep marker owns the episode start and every wake path clears it.
func TestServer_IdleSleepStates(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
		{Name: "awake", Enabled: true},
	})
	sup := rt.Supervisor()
	sup.SetSleepingMarkerForTest("sleepy", true)
	sup.SetSleepingMarkerForTest("awake", false)

	states := proxy.mainServer.IdleSleepStates()
	sleepy, ok := states["sleepy"]
	require.True(t, ok, "sleeping server missing from %#v", states)
	assert.False(t, sleepy.SleepingSince.IsZero(), "a sleeping server records when it entered sleep")
	awake, ok := states["awake"]
	require.True(t, ok, "awake server missing from %#v", states)
	assert.True(t, awake.SleepingSince.IsZero(), "an awake server has no sleep start")

	sup.SetSleepingMarkerForTest("sleepy", false)
	sleepy = proxy.mainServer.IdleSleepStates()["sleepy"]
	assert.True(t, sleepy.SleepingSince.IsZero(), "waking clears the episode start")
}
