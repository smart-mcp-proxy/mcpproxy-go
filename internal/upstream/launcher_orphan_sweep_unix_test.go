//go:build linux || darwin

package upstream

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

// Starting the manager stops a child an earlier run left behind, even for a
// server that is no longer configured.
func TestNewManager_ReapsChildrenOfADeadRun(t *testing.T) {
	h, err := launcher.Spawn(context.Background(), &launcher.Spec{Cmd: exec.Command("/bin/sh", "-c", "sleep 300 & wait"),
		Name: "left-behind", StopGrace: 200 * time.Millisecond}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Kill() })

	rec, ok := launcher.RecordFor(h.Pid())
	require.True(t, ok)
	rec.Owner, rec.OwnerStart = -1, 0 // the run that launched it died
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, "launcher", "removed-server.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	b, _ := json.Marshal(rec)
	require.NoError(t, os.WriteFile(path, b, 0o600))

	m := NewManager(zap.NewNop(), &config.Config{DataDir: dataDir}, nil, nil, nil)
	t.Cleanup(func() { m.shutdownCancel(); core.SetInstanceDataDir("") })
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the child of a dead run is still running")
	}
	require.NoFileExists(t, path)
}
