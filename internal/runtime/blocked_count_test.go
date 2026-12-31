package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/supervisor"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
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
	// A successful same-connection empty list supersedes the last name
	// for counting, even though lenient discovery keeps the index intact.
	capture := supervisor.DiscoveryCapture{}
	sup := rt.Supervisor()
	sup.MarkServersToolsDiscovered([]string{"demo"}, map[string]supervisor.DiscoveryCapture{"demo": capture})
	names, current = rt.DiscoveredToolNames("demo")
	require.True(t, current)
	require.Empty(t, names)
	check(nil)
	retained, ok := view.GetServer("demo")
	require.True(t, ok)
	require.Len(t, retained.Tools, 1)
	require.Equal(t, "present", retained.Tools[0].Name)
	published, err := sup.RefreshServerToolsFromDiscovery("demo", []*config.ToolMetadata{{ServerName: "demo", Name: "present"}}, capture)
	require.NoError(t, err)
	require.True(t, published)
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

// Issue #2490: a discovery that changes only what blocked_count is counted
// against (nothing to index) must still tell open clients.
func TestBlockedCountBasisChangeEmitsServersChanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
		want     []string
	}{
		{"disabled tool", true, []string{"empty", "restored"}},
		// The event must not tell that a disabled tool exists.
		{"nothing disabled", false, []string{"empty", "restored"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, _ := newSpec116Runtime(t, nil, explicitServer(&config.ServerConfig{Name: "demo", Command: "true", Protocol: "stdio", Enabled: true}))
			require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
				ServerName: "demo", ToolName: "present", Disabled: tc.disabled, Status: storage.ToolApprovalStatusApproved,
			}))
			inc, ok := rt.ServerIncarnation("demo")
			require.True(t, ok)
			rt.Supervisor().StateView().UpdateServer("demo", func(st *stateview.ServerStatus) {
				st.Name, st.Enabled, st.Connected, st.Incarnation = "demo", true, true, inc
				st.ToolsDiscovered = true
				st.Tools = []stateview.ToolInfo{{Name: "present"}}
			})
			manager := rt.upstreamManager
			rt.upstreamManager = nil // count from the StateView alone
			t.Cleanup(func() { rt.upstreamManager = manager })

			step := ""
			var got []string
			hook := func(reason string, extra map[string]any) {
				if reason == "tool_catalog_changed" {
					require.Equal(t, "demo", extra["server"])
					got = append(got, step)
				}
			}
			rt.serversChangedHook.Store(&hook)
			t.Cleanup(func() { rt.serversChangedHook.Store(nil) })

			gen := rt.discoveryGeneration("demo")
			empty := func() {
				require.True(t, rt.markServerZeroToolsDiscovered("demo", gen, storedStamp(t, rt, "demo").Stamp.Gen, managed.InventoryCapture{}))
			}
			step = "empty"
			empty()
			step = "empty again"
			empty()
			step = "restored"
			eligible, published, err := rt.commitDiscoveredToolsAt(context.Background(), "demo",
				[]*config.ToolMetadata{{ServerName: "demo", Name: "present", ParamsJSON: `{"type":"object"}`, Hash: "h"}},
				storedStamp(t, rt, "demo").Stamp.Gen, &gen)
			require.NoError(t, err)
			require.True(t, eligible && published)
			require.Equal(t, tc.want, got)
		})
	}
}

// A catalog change says less than the index change of the same pass, so it
// must not replace its marker and lose the counts.
func TestCatalogChangeKeepsPendingToolsChanged(t *testing.T) {
	c := newServersChangedCoalescer(nil, time.Hour)
	rt := &Runtime{coalescer: c}

	rt.emitServersChanged("tools_changed", map[string]any{"server": "demo", "added": 1})
	rt.emitServersChanged(reasonToolCatalogChanged, map[string]any{"server": "demo"})
	require.Equal(t, "tools_changed", c.pending.Load().reason)
	require.Equal(t, 1, c.pending.Load().extra["added"])

	c.pending.Store(nil)
	rt.emitServersChanged(reasonToolCatalogChanged, map[string]any{"server": "demo"})
	require.Equal(t, reasonToolCatalogChanged, c.pending.Load().reason, "alone it is still delivered")
	rt.emitServersChanged("tools_changed", map[string]any{"server": "demo", "added": 1})
	require.Equal(t, "tools_changed", c.pending.Load().reason)
}
