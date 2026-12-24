package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// A server registered and indexed while the startup orphan cleanup runs must
// not be treated as an orphan. The event fires right after the cleanup's first
// read, whichever list that is.
func TestFindOrphanedIndexServers_ServerAddedDuringCleanupIsKept(t *testing.T) {
	var active, indexed []string
	added := false
	addServer := func() {
		if !added {
			added = true
			active = append(active, "b")
			indexed = append(indexed, "b")
		}
	}
	listActive := func() []string {
		defer addServer()
		return append([]string(nil), active...)
	}
	listIndexed := func() ([]string, error) {
		defer addServer()
		return append([]string(nil), indexed...), nil
	}

	orphans, _, _, err := findOrphanedIndexServers(listIndexed, listActive)
	require.NoError(t, err)
	assert.Empty(t, orphans)
}

func TestFindOrphanedIndexServers_RemovedServerIsOrphan(t *testing.T) {
	orphans, activeCount, indexedCount, err := findOrphanedIndexServers(
		func() ([]string, error) { return []string{"a", "gone"}, nil },
		func() []string { return []string{"a"} },
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"gone"}, orphans)
	assert.Equal(t, 1, activeCount)
	assert.Equal(t, 2, indexedCount)
}

// runtimeWithRegisteredServer returns a runtime whose one server is enabled,
// not quarantined, and has a registered client.
func runtimeWithRegisteredServer(t *testing.T, name string) *Runtime {
	t.Helper()
	rt, _ := newSpec116Runtime(t, nil)
	pr3Create(t, rt, explicitServer(&config.ServerConfig{
		Name: name, URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true,
	}))
	require.Eventually(t, func() bool {
		_, ok := rt.upstreamManager.GetClient(name)
		return ok
	}, 10*time.Second, 5*time.Millisecond, "the commit's worker registers the client")
	return rt
}

// A commit that changes a server's connection settings unregisters its client
// (commit step 7) and leaves installing the new one to a post-commit worker. In
// between the server is configured but the upstream manager does not know its
// name. A cleanup that runs in that gap, on either side of the publish, must
// not delete the server's index entries.
func TestCleanupOrphanedIndexEntries_KeepsServerWhoseClientIsBeingReplaced(t *testing.T) {
	const name = "replaced-client"
	rt := runtimeWithRegisteredServer(t, name)
	indexTwoTools(t, rt, name)

	cleanupInGap := func(when string) {
		require.NotContains(t, rt.upstreamManager.GetAllServerNames(), name,
			"precondition (%s): the client is unregistered", when)
		rt.cleanupOrphanedIndexEntries()
		tools, err := rt.indexManager.GetToolsByServer(name)
		require.NoError(t, err)
		assert.Len(t, tools, 2, "%s: a configured server's tools stay indexed", when)
	}

	// Hold the worker that installs the new client until the test is over.
	release := make(chan struct{})
	rt.SetWorkerActHooksForTest(func(string, int64) { <-release }, nil)
	t.Cleanup(func() { close(release) })
	replaced, _ := rt.upstreamManager.GetClient(name)

	ran := false
	rt.testHooks.afterAdvance = func(string) {
		ran = true
		cleanupInGap("before the publish")
	}
	_, err := rt.Commit("test", func(tx *CommitTx) error {
		return tx.UpdateServer(name, func(cur *config.ServerConfig) error {
			cur.URL = "http://127.0.0.1:9/changed"
			return nil
		})
	})
	require.NoError(t, err)
	require.True(t, ran, "the commit reached step 7")
	require.True(t, replaced.Unregistered(), "the commit retired the registered client")

	cleanupInGap("after the publish")
}

// The cleanup is still the backstop for entries a commit's purge left behind:
// those of a server no longer configured, and those of a disabled server, which
// has no client.
func TestCleanupOrphanedIndexEntries_PrunesRemovedAndDisabledServers(t *testing.T) {
	rt, _ := newSpec116Runtime(t, nil,
		explicitServer(&config.ServerConfig{Name: "kept", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true}),
		&config.ServerConfig{Name: "removed", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true},
		&config.ServerConfig{Name: "disabled", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: false},
	)
	_, err := rt.Commit("test", func(tx *CommitTx) error { return tx.RemoveServer("removed") })
	require.NoError(t, err)
	for _, name := range []string{"kept", "removed", "disabled"} {
		indexTwoTools(t, rt, name)
	}

	rt.cleanupOrphanedIndexEntries()

	indexed, err := rt.indexManager.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.Equal(t, []string{"kept"}, indexed)
}

// A quarantined server's descriptions must not stay searchable. When the
// commit's purge failed, a cleanup that finds no client for the server removes
// what is left, although the server is enabled in the config.
func TestCleanupOrphanedIndexEntries_PrunesQuarantinedServerWithoutClient(t *testing.T) {
	const name = "quarantined"
	rt := runtimeWithRegisteredServer(t, name)

	// Hold the worker that installs the quarantined server's new client.
	release := make(chan struct{})
	rt.SetWorkerActHooksForTest(func(string, int64) { <-release }, nil)
	t.Cleanup(func() { close(release) })
	_, err := rt.Commit("test", func(tx *CommitTx) error { return tx.SetQuarantined(name, true) })
	require.NoError(t, err)
	require.True(t, spec116Live(rt, name).Quarantined)
	require.NotContains(t, rt.upstreamManager.GetAllServerNames(), name)
	// Stands in for entries the commit's purge failed to delete.
	indexTwoTools(t, rt, name)

	rt.cleanupOrphanedIndexEntries()

	tools, err := rt.indexManager.GetToolsByServer(name)
	require.NoError(t, err)
	assert.Empty(t, tools)
}

// An enabled server whose client cannot be built (here: a secret reference the
// policy refuses) has no replacement on the way, so its cached tools leave the
// index as soon as the build fails instead of being advertised forever.
func TestConnectWorker_PrunesIndexWhenClientCannotBeBuilt(t *testing.T) {
	const name = "unbuildable"
	rt, _ := newSpec116Runtime(t, nil, explicitServer(&config.ServerConfig{
		Name: name, URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true,
		Env: map[string]string{"K": "${env:MCPPROXY_API_KEY}"},
	}))
	indexTwoTools(t, rt, name)
	sg, ok := rt.ConfigSnapshot().ServerGeneration(name)
	require.True(t, ok)

	rt.connectWorker(spec116Live(rt, name), sg.Gen, sg.Incarnation, "")

	require.NotContains(t, rt.upstreamManager.GetAllServerNames(), name, "precondition: the build failed")
	tools, err := rt.indexManager.GetToolsByServer(name)
	require.NoError(t, err)
	assert.Empty(t, tools)
}
