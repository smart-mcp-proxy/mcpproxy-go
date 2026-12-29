package runtime

import (
	"context"
	"encoding/json"
	"os"
	"sync"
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

// Issue #2427 (window 1): even after the connect worker registers a client for
// a quarantined server, orphan cleanup must still prune any leftover indexed
// tools whose earlier commitIndexPurge failed.
func TestCleanupOrphanedIndexEntries_PrunesQuarantinedServerWithRegisteredClient(t *testing.T) {
	const name = "quarantined-with-client"
	rt := runtimeWithRegisteredServer(t, name)

	_, err := rt.Commit("test", func(tx *CommitTx) error { return tx.SetQuarantined(name, true) })
	require.NoError(t, err)
	require.True(t, spec116Live(rt, name).Quarantined)
	require.Eventually(t, func() bool {
		_, ok := rt.upstreamManager.GetClient(name)
		return ok
	}, 10*time.Second, 5*time.Millisecond, "the quarantined server's client is registered")

	// Simulate leftover index entries from a failed commitIndexPurge.
	indexTwoTools(t, rt, name)

	rt.cleanupOrphanedIndexEntries()

	tools, err := rt.indexManager.GetToolsByServer(name)
	require.NoError(t, err)
	assert.Empty(t, tools, "quarantined server tools must be pruned even when its client is registered")
}

// Issue #2427 (window 2): cleanupOrphanedIndexEntries must serialize its
// ownership re-check and delete under captureSnapLock so a server re-enabled,
// given a registered client, and indexed after findOrphanedIndexServers runs
// keeps its freshly indexed tools. Removing the re-check under captureSnapLock
// causes this test to fail deterministically.
func TestCleanupOrphanedIndexEntries_ReChecksOwnershipUnderCaptureLock(t *testing.T) {
	const name = "readded-mid-cleanup"
	rt, _ := newSpec116Runtime(t, nil,
		explicitServer(&config.ServerConfig{Name: name, URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: false}),
	)
	indexTwoTools(t, rt, name)

	foundOrphan := make(chan struct{})
	proceedDelete := make(chan struct{})
	rt.testHooks.beforeOrphanDeleteLock = func(serverName string) {
		if serverName == name {
			close(foundOrphan)
			<-proceedDelete
		}
	}
	t.Cleanup(func() { rt.testHooks.beforeOrphanDeleteLock = nil })

	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.cleanupOrphanedIndexEntries()
	}()

	// Wait until cleanup has already classified name as an orphan and is about
	// to acquire captureSnapLock to delete its tools.
	<-foundOrphan

	// Re-enable the server, wait for its client to be installed, and index its
	// fresh tools while cleanup is paused before the lock/re-check.
	_, err := rt.Commit("test", func(tx *CommitTx) error {
		return tx.SetEnabled(name, true)
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, ok := rt.upstreamManager.GetClient(name)
		return ok
	}, 10*time.Second, 5*time.Millisecond, "connect worker installs the re-enabled server's client")
	indexTwoTools(t, rt, name)

	// Resume cleanup; the re-check under captureSnapLock must skip deletion.
	close(proceedDelete)
	<-done

	tools, err := rt.indexManager.GetToolsByServer(name)
	require.NoError(t, err)
	assert.Len(t, tools, 2, "freshly re-enabled server tools must not be deleted by a concurrent orphan cleanup")
}

// Issue #2427 (related): knownServerNamesForLastGoodPrune must include
// configured servers whose client is temporarily unregistered during reconnect
// so DiscoverAndIndexTools does not prematurely prune their lastGoodTools.
func TestKnownServerNamesForLastGoodPrune_IncludesConfiguredServerWithoutClient(t *testing.T) {
	const name = "configured-no-client"
	rt, _ := newSpec116Runtime(t, nil,
		explicitServer(&config.ServerConfig{Name: name, URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: false}),
	)
	require.NotContains(t, rt.upstreamManager.GetAllServerNames(), name)

	known := rt.knownServerNamesForLastGoodPrune()
	_, ok := known[name]
	assert.True(t, ok, "configured server without a registered client should stay in knownServerSet")
}

// Issue #2478 (item 1): orphan cleanup must also clear stale documents from
// per-profile indexes while preserving unrelated servers in the same profile.
func TestCleanupOrphanedIndexEntries_ReconcilesProfileIndexAfterPurge(t *testing.T) {
	rt, _ := newSpec116Runtime(t, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{
			{Name: "alpha", Servers: []string{"kept", "quarantined"}},
		}
	},
		explicitServer(&config.ServerConfig{Name: "kept", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true}),
		explicitServer(&config.ServerConfig{Name: "quarantined", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true, Quarantined: true}),
	)

	indexTwoTools(t, rt, "kept")
	indexTwoTools(t, rt, "quarantined")
	rt.reindexAffectedProfiles("kept")
	rt.reindexAffectedProfiles("quarantined")

	pm, err := rt.indexManager.ForProfile("alpha")
	require.NoError(t, err)
	staleBefore, err := pm.GetToolsByServer("quarantined")
	require.NoError(t, err)
	require.Len(t, staleBefore, 2, "precondition: profile holds stale quarantined tools")

	rt.cleanupOrphanedIndexEntries()

	sharedAfter, err := rt.indexManager.GetToolsByServer("quarantined")
	require.NoError(t, err)
	assert.Empty(t, sharedAfter)

	profAfter, err := pm.GetToolsByServer("quarantined")
	require.NoError(t, err)
	assert.Empty(t, profAfter, "per-profile index must drop purged orphan server tools")

	profKept, err := pm.GetToolsByServer("kept")
	require.NoError(t, err)
	assert.Len(t, profKept, 2, "unrelated server tools in profile index must remain")
}

// Issue #2478 (item 2a): quarantining a server by editing the config file on
// disk and reloading must run orphan cleanup so stale indexed tools are purged.
func TestReloadConfiguration_RunsOrphanCleanupOnConfigFileQuarantine(t *testing.T) {
	const name = "file-quarantined"
	rt, cfgPath := newSpec116Runtime(t, nil,
		explicitServer(&config.ServerConfig{Name: name, URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true}),
	)
	indexTwoTools(t, rt, name)

	// Simulate editing the config file on disk to quarantine the server.
	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	var diskCfg config.Config
	require.NoError(t, json.Unmarshal(raw, &diskCfg))
	for _, sc := range diskCfg.Servers {
		if sc != nil && sc.Name == name {
			sc.Quarantined = true
		}
	}
	updated, err := json.MarshalIndent(&diskCfg, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, updated, 0600))

	require.NoError(t, rt.ReloadConfiguration())
	require.True(t, spec116Live(rt, name).Quarantined)

	tools, err := rt.indexManager.GetToolsByServer(name)
	require.NoError(t, err)
	assert.Empty(t, tools, "config-file quarantine reload must leave no tools indexed")
}

// Issue #2478 (item 2b): the periodic discovery pass (discoverAndIndexTools
// with onlyDue=true) must also run orphan cleanup.
func TestDiscoverAndIndexTools_RunsOrphanCleanupOnPeriodicPass(t *testing.T) {
	rt, _ := newSpec116Runtime(t, nil,
		explicitServer(&config.ServerConfig{Name: "kept", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: true}),
		&config.ServerConfig{Name: "disabled-orphan", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: false},
	)
	indexTwoTools(t, rt, "kept")
	indexTwoTools(t, rt, "disabled-orphan")

	require.NoError(t, rt.discoverAndIndexTools(context.Background(), true))

	orphanTools, err := rt.indexManager.GetToolsByServer("disabled-orphan")
	require.NoError(t, err)
	assert.Empty(t, orphanTools, "periodic discovery pass must clean up orphaned index entries")
	keptTools, err := rt.indexManager.GetToolsByServer("kept")
	require.NoError(t, err)
	assert.Len(t, keptTools, 2)
}

// Issue #2478 (item 3): captureSnapLocks entries must be pruned once no
// goroutine holds or waits on them so the map does not grow without bound.
func TestCaptureSnapLock_PrunesEntriesWhenUnused(t *testing.T) {
	rt, _ := newSpec116Runtime(t, nil,
		&config.ServerConfig{Name: "orphan-a", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: false},
		&config.ServerConfig{Name: "orphan-b", URL: "http://127.0.0.1:9/mcp", Protocol: "http", Enabled: false},
	)
	indexTwoTools(t, rt, "orphan-a")
	indexTwoTools(t, rt, "orphan-b")

	rt.cleanupOrphanedIndexEntries()
	assert.Equal(t, 0, rt.captureSnapLockCount(), "lock map must be empty after orphan cleanup finishes")

	// Concurrent lock/rlock contention on the same server name must remain
	// race-free and leave zero residual map entries.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if (i+j)%2 == 0 {
					unlock := rt.lockCaptureSnap("contended")
					unlock()
				} else {
					unlock := rt.rlockCaptureSnap("contended")
					unlock()
				}
			}
		}(i)
	}
	wg.Wait()
	assert.Equal(t, 0, rt.captureSnapLockCount(), "lock map must prune contended entries once all holders finish")
}
