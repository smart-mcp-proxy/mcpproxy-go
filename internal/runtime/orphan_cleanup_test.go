package runtime

import (
	"testing"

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

// A commit that changes a server's connection settings unregisters its client
// (commit step 7) and leaves installing the new one to a post-commit worker. In
// between the server is configured but the upstream manager does not know its
// name. A cleanup that runs in that gap, on either side of the publish, must
// not delete the server's index entries.
func TestCleanupOrphanedIndexEntries_KeepsServerWhoseClientIsBeingReplaced(t *testing.T) {
	const name = "replaced-client"
	rt, _ := newSpec116Runtime(t, nil, &config.ServerConfig{
		Name: name, URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true,
	})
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

	cleanupInGap("after the publish")
}

// The cleanup is still the backstop for entries a commit's purge left behind:
// those of a server no longer configured, and those of a disabled server, which
// has no client.
func TestCleanupOrphanedIndexEntries_PrunesRemovedAndDisabledServers(t *testing.T) {
	rt, _ := newSpec116Runtime(t, nil,
		&config.ServerConfig{Name: "kept", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true},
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
