package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func TestServersChangedBlockedCount(t *testing.T) {
	base := setupQuarantineRuntime(t, nil, []*config.ServerConfig{{Name: "demo", Enabled: true}})
	for _, name := range []string{"gone", "present"} {
		require.NoError(t, base.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{ServerName: "demo", ToolName: name, Disabled: true, Status: storage.ToolApprovalStatusApproved}))
	}
	// Use a snapshot-only runtime until the live manager is attached.
	rt := newPayloadTestRuntime(t, &fakeServersLister{servers: []*contracts.Server{{Name: "demo", Connected: true}}, stats: &contracts.ServerStats{}})
	rt.storageManager, rt.configSvc, rt.supervisor = base.storageManager, base.configSvc, base.supervisor
	inc, ok := rt.ServerIncarnation("demo")
	require.True(t, ok)
	view := rt.Supervisor().StateView()
	view.UpdateServer("demo", func(st *stateview.ServerStatus) {
		st.Incarnation = inc
		st.Connected = true
		st.ToolsDiscovered = true
		st.Tools = []stateview.ToolInfo{{Name: "present"}}
	})
	check := func(want *contracts.QuarantineStats) {
		t.Helper()
		evt := rt.buildServersChangedPayload(context.Background(), "test", nil)
		list := evt.Payload["servers"].([]contracts.Server)
		require.Len(t, list, 1)
		require.Equal(t, want, list[0].Quarantine)
	}
	names, current := rt.DiscoveredToolNames("demo")
	require.True(t, current)
	require.Equal(t, map[string]bool{"present": true}, names)
	check(&contracts.QuarantineStats{BlockedCount: 1})
	view.UpdateServer("demo", func(st *stateview.ServerStatus) { st.ToolsDiscovered = false })
	check(&contracts.QuarantineStats{BlockedCount: 2, BlockedCountStale: true})
	view.UpdateServer("demo", func(st *stateview.ServerStatus) { st.ToolsDiscovered = true })
	view.UpdateServer("demo", func(st *stateview.ServerStatus) { st.Tools = nil })
	check(nil)
	view.UpdateServer("demo", func(st *stateview.ServerStatus) { st.Incarnation++ })
	check(&contracts.QuarantineStats{BlockedCount: 2, BlockedCountStale: true})
	view.UpdateServer("demo", func(st *stateview.ServerStatus) { st.Incarnation = inc })
	// During a connection edit the old snapshot can outlive its client.
	rt.upstreamManager = base.UpstreamManager()
	require.NotNil(t, rt.upstreamManager)
	check(&contracts.QuarantineStats{BlockedCount: 2, BlockedCountStale: true})
}
