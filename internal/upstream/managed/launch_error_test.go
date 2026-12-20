package managed

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

const managedSleepHelper = "MCPPROXY_TEST_MANAGED_SLEEP"

// TestManagedSleepHelper is a launched child that runs without serving.
func TestManagedSleepHelper(t *testing.T) {
	if os.Getenv(managedSleepHelper) == "" {
		t.Skip("helper process only")
	}
	// Not `select {}`: with no timer pending the Go runtime ends a process
	// whose goroutines are all asleep, at a moment of its own choosing.
	for {
		time.Sleep(time.Hour)
	}
}

// A launched command that never serves its URL fails on a refused dial, but
// nothing remote is involved: it is a plain error, never a network failure
// that waits for connectivity to come back.
func TestConnect_LaunchFailureIsNotANetworkFailure(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	mc := newNetworkRecoveryClient(t, closedLocalURL(t), func(c *config.ServerConfig) {
		c.Command = os.Args[0]
		c.Args = []string{"-test.run=^TestManagedSleepHelper$"}
		c.Env = map[string]string{managedSleepHelper: "1"}
		c.LauncherWaitTimeout = config.Duration(time.Second)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.Error(t, mc.Connect(ctx))

	info := mc.GetConnectionInfo()
	require.Equal(t, types.StateError, info.State)
	assert.False(t, info.NetworkFailure, "a launch failure is not a network failure: %v", info.LastError)
	assert.False(t, mc.NetworkRecoveryEligible(time.Now()))
}
