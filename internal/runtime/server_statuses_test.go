package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

func statusesByName(rt *Runtime, include func(string) bool) map[string]ServerStatus {
	out := map[string]ServerStatus{}
	for _, s := range rt.ServerStatuses(include) {
		out[s.Name] = s
	}
	return out
}

func everyServer(string) bool { return true }

func TestServerStatuses_MatchTheServerList(t *testing.T) {
	rt := healthCaseRuntime(t)
	lastTx := func() (id int) {
		require.NoError(t, rt.storageManager.GetDB().View(func(tx *bbolt.Tx) error { id = tx.ID(); return nil }))
		return id
	}
	before := lastTx()
	got := statusesByName(rt, everyServer)
	assert.Equal(t, before, lastTx(), "a read must not write to storage")

	require.Len(t, got, len(healthCases()))
	for _, c := range healthCases() {
		assert.Equal(t, ServerStatus{Name: c.name, Status: c.status, Action: c.action}, got[c.name])
	}

	only := statusesByName(rt, func(name string) bool { return name == "secret" })
	assert.Len(t, only, 1)
	assert.Contains(t, only, "secret")
}

func TestServerStatuses_NothingWithoutSupervisor(t *testing.T) {
	assert.Empty(t, (&Runtime{}).ServerStatuses(everyServer))
}

func TestServerStatuses_RemovedServerIsAbsent(t *testing.T) {
	rt, _ := newSpec116Runtime(t, nil, explicitServer(&config.ServerConfig{Name: "kept", Command: "true", Protocol: "stdio", Enabled: false}))
	view := rt.Supervisor().StateView()
	markConnected(t, rt, &config.ServerConfig{Name: "gone"}, 1)
	markConnected(t, rt, &config.ServerConfig{Name: "kept"}, 1)
	_, stale := view.GetServer("gone")
	require.True(t, stale, "premise: the state view still has the removed server")

	got := statusesByName(rt, everyServer)
	assert.NotContains(t, got, "gone")
	assert.Equal(t, "disabled", got["kept"].Status, "the committed configuration decides")
}

// readyRuntime is newInventoryRuntime with the connection the supervisor (not
// running here) would have put in the state view.
func readyRuntime(t *testing.T, up *inventoryUpstream) *Runtime {
	t.Helper()
	rt := newInventoryRuntime(t, up)
	inc, ok := rt.ServerIncarnation("inv")
	require.True(t, ok)
	rt.Supervisor().StateView().UpdateServer("inv", func(s *stateview.ServerStatus) {
		s.Name, s.Enabled, s.Connected, s.State, s.Incarnation = "inv", true, true, "connected", inc
	})
	return rt
}

// Spec 128 FR-011a.
func TestDiscoveryReady_FollowsTheFirstIndexUpdate(t *testing.T) {
	up := newInventoryUpstream(t)
	rt := readyRuntime(t, up)
	rt.Config().Profiles = []config.ProfileConfig{{Name: "p", Servers: []string{"inv"}}}
	ctx := context.Background()

	assert.False(t, rt.DiscoveryReady("inv"), "connected, nothing discovered")
	assert.False(t, rt.DiscoveryReady("unknown"))

	// A failed publication leaves the server not ready and no mark behind.
	rt.testHooks.discoveryPublishFault = func(string) (bool, error) { return false, errInjectedWrite }
	require.Error(t, rt.discoverAndIndexToolsForServer(ctx, "inv", false))
	assert.False(t, rt.DiscoveryReady("inv"))
	assert.False(t, rt.firstIndex.has("inv"), "the mark is cleared on failure")
	rt.testHooks.discoveryPublishFault = nil

	hold := func() (done chan error) {
		done = make(chan error, 1)
		rt.profileIndexMu.Lock()
		go func() { done <- rt.discoverAndIndexToolsForServer(ctx, "inv", false) }()
		return done
	}

	done := hold()
	require.Eventually(t, func() bool { _, ok := rt.currentDiscovery("inv"); return ok }, 10*time.Second, 5*time.Millisecond,
		"the discovery is published before the profile rebuild")
	assert.False(t, rt.DiscoveryReady("inv"), "the profile index is not rebuilt yet")
	rt.profileIndexMu.Unlock()
	require.NoError(t, spec116AwaitErr(t, done, "first pass"))
	assert.True(t, rt.DiscoveryReady("inv"))

	// A later pass on the same connection never makes it unready.
	up.withX.Store(true)
	lists := up.lists.Load()
	done = hold()
	require.Eventually(t, func() bool {
		st, ok := rt.currentDiscovery("inv")
		return up.lists.Load() > lists && ok && len(st.Tools) == 2
	}, 10*time.Second, 5*time.Millisecond)
	assert.True(t, rt.DiscoveryReady("inv"))
	rt.profileIndexMu.Unlock()
	require.NoError(t, spec116AwaitErr(t, done, "second pass"))
	assert.True(t, rt.DiscoveryReady("inv"))
}

// A stamp of an older connection does not count, and neither an empty tool
// set nor held tools make a server look like it is still connecting.
func TestDiscoveryReady_EmptyHeldAndReconnected(t *testing.T) {
	ctx := context.Background()
	up := newInventoryUpstream(t)
	up.empty.Store(true)
	rt := readyRuntime(t, up)
	require.NoError(t, rt.discoverAndIndexToolsForServer(ctx, "inv", true))
	assert.True(t, rt.DiscoveryReady("inv"), "a server without tools")

	up.empty.Store(false)
	require.NoError(t, rt.discoverAndIndexToolsForServer(ctx, "inv", false))
	up.destructive.Store(true)
	require.NoError(t, rt.discoverAndIndexToolsForServer(ctx, "inv", false))
	require.Empty(t, invIndexed(t, rt), "premise: every tool is held")
	assert.True(t, rt.DiscoveryReady("inv"), "a server whose tools are all held")

	c, ok := rt.upstreamManager.GetClient("inv")
	require.True(t, ok)
	require.NoError(t, c.Disconnect())
	require.NoError(t, c.Connect(ctx))
	assert.False(t, rt.DiscoveryReady("inv"), "the stamp belongs to the old connection")
}
