//go:build linux || darwin

package core

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

// A launched child is recorded under the data directory; the reaper leaves
// it while this process runs and stops it once the record's owner is gone.
func TestLauncherRecord_ReapedOnlyAfterItsOwnerDies(t *testing.T) {
	dataDirMu.Lock()
	prev := dataDir
	dataDirMu.Unlock()
	SetInstanceDataDir(t.TempDir())
	t.Cleanup(func() { SetInstanceDataDir(prev) })

	const name = "team/launched" // the record's file name is escaped
	c := newRetireCoreClient(t, &config.ServerConfig{Name: name, Protocol: "http", URL: "http://127.0.0.1:1/mcp"}, nil)
	h := spawnSleepHelper(t)
	c.recordLauncherChild(h, "")
	path := launcherPIDFile(name)
	b, err := os.ReadFile(path)
	require.NoError(t, err, "the child is recorded")
	var rec launcher.OrphanRecord
	require.NoError(t, json.Unmarshal(b, &rec))
	assert.Equal(t, h.Pid(), rec.PID)
	assert.Equal(t, os.Getpid(), rec.Owner)

	c.reapOrphanedLauncherChild()
	ReapOrphanedLaunchedChildren(zap.NewNop())
	assert.FileExists(t, path, "a record whose owner runs stays")
	select {
	case <-h.Done():
		t.Fatal("a child whose owner runs was stopped")
	case <-time.After(200 * time.Millisecond):
	}

	rec.Owner, rec.OwnerStart = -1, 0 // the run that launched it died
	b, _ = json.Marshal(rec)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	ReapOrphanedLaunchedChildren(zap.NewNop())
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the startup sweep did not stop the orphaned child")
	}
	assert.NoFileExists(t, path)
}
