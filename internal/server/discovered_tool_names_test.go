package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

func TestDiscoveredToolNamesRequiresCurrentCatalog(t *testing.T) {
	s := newAdmissionTestServer(t, newFakeSecurityScanner(), &config.ServerConfig{Name: "demo", Enabled: true})
	inc, ok := s.ServerIncarnation("demo")
	require.True(t, ok)
	view := s.runtime.Supervisor().StateView()
	view.UpdateServer("demo", func(st *stateview.ServerStatus) {
		st.Incarnation = inc
		st.Connected = true
		st.ToolsDiscovered = false
		st.Tools = []stateview.ToolInfo{{Name: "old"}}
	})
	_, ok = s.DiscoveredToolNames("demo")
	require.False(t, ok, "waiting for discovery")
	view.UpdateServer("demo", func(st *stateview.ServerStatus) { st.ToolsDiscovered = true; st.Tools = nil })
	require.NotNil(t, s.runtime.UpstreamManager())
	_, ok = s.DiscoveredToolNames("demo")
	require.False(t, ok, "no live client for the snapshot")
}
