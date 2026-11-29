package managed

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

type departureSink struct {
	mu  sync.Mutex
	out []types.Transition
}

func (s *departureSink) observe(t types.Transition) {
	if t.From != types.StateReady || t.To == types.StateReady {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out = append(s.out, t)
}

func (s *departureSink) snapshot() []types.Transition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]types.Transition(nil), s.out...)
}

func buildFixture(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mcpfixture-requested")
	out, err := exec.Command("go", "build", "-o", bin, "github.com/smart-mcp-proxy/mcpproxy-go/cmd/mcpfixture").CombinedOutput()
	require.NoError(t, err, "build mcpfixture: %s", out)
	return bin
}

// QA of v0.76.0-rc.2 (defect A): when the core disconnects a connected stdio
// server on purpose (quarantine, disable, removal, shutdown all reach
// Client.Disconnect), the move out of Ready is marked as requested, so the
// activity log does not record it as "the connection was lost". A child
// process that dies is not marked.
func TestDisconnect_MarksTheMoveOutOfReadyAsRequested(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and spawns the mcpfixture stdio binary")
	}
	bin := buildFixture(t)

	interval := config.Duration(200 * time.Millisecond)
	cfg := &config.ServerConfig{
		Name:                "stdio-requested-disconnect",
		Command:             bin,
		Args:                []string{"--transport", "stdio"},
		Protocol:            "stdio",
		Enabled:             true,
		HealthCheckInterval: &interval,
	}
	mc, err := NewClient(cfg.Name, cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	sink := &departureSink{}
	mc.StateManager.SetTransitionObserver(sink.observe)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	require.NoError(t, mc.Connect(ctx))
	require.True(t, mc.IsConnected())

	require.NoError(t, mc.Disconnect())
	require.Eventually(t, func() bool { return len(sink.snapshot()) == 1 }, 5*time.Second, 10*time.Millisecond)
	got := sink.snapshot()[0]
	assert.Equal(t, types.StateDisconnected, got.To)
	assert.True(t, got.Requested, "a disconnect the core asked for is requested")
}

// Review round 1: ForceReconnectAll replaces a Docker server that reports
// Ready over a stopped or frozen container. That connection is already lost,
// so the disconnect of the replaced instance is not a requested one. The mark
// is used once.
func TestDisconnect_BrokenConnectionIsNotRequested(t *testing.T) {
	cfg := &config.ServerConfig{Name: "marked-broken", Command: "true", Protocol: "stdio", Enabled: true}
	mc, err := NewClient(cfg.Name, cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	sink := &departureSink{}
	mc.StateManager.SetTransitionObserver(sink.observe)

	mc.StateManager.TransitionTo(types.StateReady)
	mc.MarkConnectionBroken(true)
	require.NoError(t, mc.Disconnect())
	mc.StateManager.TransitionTo(types.StateReady)
	require.NoError(t, mc.Disconnect())

	require.Eventually(t, func() bool { return len(sink.snapshot()) == 2 }, 5*time.Second, 10*time.Millisecond)
	got := sink.snapshot()
	assert.False(t, got[0].Requested, "a connection found broken is a real loss")
	assert.True(t, got[1].Requested, "the mark is used once")

	// Review round 4: a mark set on one connection does not outlive it.
	mc.StateManager.TransitionTo(types.StateReady)
	mc.MarkConnectionBroken(true)
	mc.connectionEpoch.Store(mc.connectionEpoch.Load() + 1) // reconnected meanwhile
	require.NoError(t, mc.Disconnect())
	require.Eventually(t, func() bool { return len(sink.snapshot()) == 3 }, 5*time.Second, 10*time.Millisecond)
	assert.True(t, sink.snapshot()[2].Requested, "the newer connection was closed on purpose")
}

func TestStdioChildKilled_MoveOutOfReadyIsNotRequested(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and spawns the mcpfixture stdio binary")
	}
	if runtime.GOOS == "windows" {
		t.Skip("uses pkill to SIGKILL the child")
	}
	if _, err := exec.LookPath("pkill"); err != nil {
		t.Skip("pkill not available")
	}
	bin := buildFixture(t)

	interval := config.Duration(200 * time.Millisecond)
	cfg := &config.ServerConfig{
		Name:                "stdio-killed-not-requested",
		Command:             bin,
		Args:                []string{"--transport", "stdio"},
		Protocol:            "stdio",
		Enabled:             true,
		HealthCheckInterval: &interval,
	}
	mc, err := NewClient(cfg.Name, cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	sink := &departureSink{}
	mc.StateManager.SetTransitionObserver(sink.observe)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	require.NoError(t, mc.Connect(ctx))
	t.Cleanup(func() { _ = mc.Disconnect() })

	require.NoError(t, exec.Command("pkill", "-KILL", "-f", bin).Run())
	require.Eventually(t, func() bool {
		_, callErr := mc.CallTool(ctx, "ping", nil)
		return callErr != nil || len(sink.snapshot()) > 0
	}, 5*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return len(sink.snapshot()) > 0 }, 10*time.Second, 20*time.Millisecond,
		"the dead child takes the client out of Ready")
	assert.False(t, sink.snapshot()[0].Requested, "a process that died is a real loss")
}
