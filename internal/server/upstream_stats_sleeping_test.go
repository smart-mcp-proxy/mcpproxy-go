package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// Spec 144: the two REST payloads that describe upstreams must agree about a
// sleeper. /api/v1/servers reports sleeping=true with the sleeping health
// verdict; /api/v1/status's upstream_stats entry must carry the same marker
// instead of reading like an ordinary disconnected server. Awake servers keep
// the existing shape on both.
func TestUpstreamStats_SleepingMarkerMatchesServerList(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
		{Name: "awake", Enabled: true},
	})
	proxy.mainServer.logger = zap.NewNop()

	view := rt.Supervisor().StateView()
	view.UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Enabled = true
		st.Connected = false
		st.Sleeping = true
		st.State = "disconnected"
	})
	view.UpdateServer("awake", func(st *stateview.ServerStatus) {
		st.Name = "awake"
		st.Enabled = true
	})

	// /api/v1/status: the live upstream_stats map (served top-level and as
	// status.upstream_stats).
	stats := proxy.mainServer.GetUpstreamStats()
	servers, ok := stats["servers"].(map[string]interface{})
	require.True(t, ok, "no servers map in %#v", stats)
	sleepyStats, ok := servers["sleepy"].(map[string]interface{})
	require.True(t, ok, "no sleepy entry in %#v", servers)
	assert.Equal(t, true, sleepyStats["sleeping"], "the status entry must carry the sleep marker")
	awakeStats, ok := servers["awake"].(map[string]interface{})
	require.True(t, ok, "no awake entry in %#v", servers)
	_, hasKey := awakeStats["sleeping"]
	assert.False(t, hasKey, "awake servers keep the existing entry shape")

	// /api/v1/servers: the same sleeper reads sleeping=true and health
	// status=sleeping.
	rows, err := proxy.mainServer.GetAllServers()
	require.NoError(t, err)
	byName := make(map[string]map[string]interface{}, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		byName[name] = row
	}
	require.Contains(t, byName, "sleepy")
	assert.Equal(t, true, byName["sleepy"]["sleeping"])
	hs, ok := byName["sleepy"]["health"].(*contracts.HealthStatus)
	require.True(t, ok, "the servers payload carries a health object")
	assert.Equal(t, health.StatusSleeping, hs.Status)
	_, hasKey = byName["awake"]["sleeping"]
	assert.False(t, hasKey, "awake servers keep the existing list shape")
}
