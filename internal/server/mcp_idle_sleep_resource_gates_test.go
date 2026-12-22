package server

// mcp_idle_sleep_resource_gates_test.go - the two gates around a sleeping
// server's resource read: reach runs BEFORE anything wakes it (FR-018), and a
// wake refused for a service is the FR-043 retry, not a not-found.

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// installSleepChecker mirrors production's SetSleepingChecker on the env's own
// manager (newResourceTestEnv builds one, runtime.go wires the real one).
func installSleepChecker(t *testing.T, env *resourceTestEnv) {
	t.Helper()
	env.um.SetSleepingChecker(func(name string) bool {
		if sup := env.rt.Supervisor(); sup != nil {
			if status, ok := sup.CurrentSnapshot().Servers[name]; ok && status != nil {
				return status.Sleeping
			}
		}
		return false
	})
}

// TestIdleSleep_ReadOutsideReachDoesNotWake: a scoped caller that cannot reach
// the server must not start it, even though the server is sleeping and its
// resource address is registered.
func TestIdleSleep_ReadOutsideReachDoesNotWake(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	installSleepChecker(t, env)
	sleepTestServer(t, env.proxy, env.rt, "alpha")

	refused := resRPC(t, env.proxy.server, resAgentCtx("beta"), "resources/read",
		readParams("mcpproxy://upstream/alpha/file:///alpha.md"))
	require.NotNil(t, refused["error"])

	c, ok := env.um.GetClient("alpha")
	require.True(t, ok)
	assert.False(t, c.IsConnected(), "a caller outside the server's reach must not wake it")
	assert.Zero(t, env.upstreams["alpha"].reads.Load())
}

// TestIdleSleep_ReadWakeServiceWaitIsAFR043Refusal: the wake meets a service
// that is not ready, so the caller is told to retry (FR-043) instead of being
// answered as if the address did not exist.
func TestIdleSleep_ReadWakeServiceWaitIsAFR043Refusal(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	installSleepChecker(t, env)
	sleepTestServer(t, env.proxy, env.rt, "alpha")

	c, ok := env.um.GetClient("alpha")
	require.True(t, ok)
	cfg := *c.GetConfig()
	cfg.DependsOn = []string{"backend"}
	c.SetConfig(&cfg)
	env.um.SetServiceGate(func(dependsOn []string) *types.ServiceWait {
		return &types.ServiceWait{Service: dependsOn[0], Detail: "the service is starting"}
	})

	got := resRPC(t, env.proxy.server, adminCtx(), "resources/read",
		readParams("mcpproxy://upstream/alpha/file:///alpha.md"))
	require.NotNil(t, got["error"])
	message := got["error"].(map[string]any)["message"].(string)
	assert.Contains(t, message, "is waiting for service")
	assert.NotContains(t, message, "resource not found")
	assert.Zero(t, env.upstreams["alpha"].reads.Load())
}
