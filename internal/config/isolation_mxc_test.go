package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// MXC sends telemetry, so only its own mode may select it.
func TestOnlyMXCModeSelectsMXC(t *testing.T) {
	on := true
	mxc := IsolationModeMXC
	server := &ServerConfig{Name: "s", Command: "npx"}

	for _, mode := range []IsolationMode{"", IsolationModeDocker, IsolationModeSandbox, IsolationModeNone} {
		global := &DockerIsolationConfig{Enabled: true, Mode: mode}
		assert.NotEqual(t, IsolationModeMXC, ResolveIsolation(global, server).Mode, mode)
		optIn := &ServerConfig{Name: "s", Command: "npx", Isolation: &IsolationConfig{Enabled: &on}}
		assert.NotEqual(t, IsolationModeMXC, ResolveIsolation(global, optIn).Mode, mode)
	}

	assert.Equal(t, IsolationModeMXC, ResolveIsolation(&DockerIsolationConfig{Mode: mxc}, server).Mode)
	own := &ServerConfig{Name: "s", Command: "npx", Isolation: &IsolationConfig{Mode: &mxc}}
	assert.Equal(t, IsolationModeMXC, ResolveIsolation(nil, own).Mode)
}

func TestMXCStaysOnForDockerNames(t *testing.T) {
	mxc := IsolationModeMXC
	for _, command := range []string{"docker", "docker-mcp-server", `C:\docker-tools\server.exe`} {
		server := &ServerConfig{Name: "s", Command: command, Isolation: &IsolationConfig{Mode: &mxc}}
		assert.Equal(t, IsolationModeMXC, ResolveIsolation(nil, server).Mode, command)
	}
}

// The mode says what the next start does, not where the process runs now.
func TestMXCIsReportedOnlyForARunningServer(t *testing.T) {
	mxc := IsolationModeMXC
	server := &ServerConfig{Name: "s", Command: "npx", Isolation: &IsolationConfig{Mode: &mxc}}
	got := ResolveIsolation(nil, server)
	assert.False(t, got.Isolated)
	assert.Equal(t, IsolationSourceMXCNotRunning, got.Source)

	got = ResolveRunningIsolation(nil, server, true)
	assert.True(t, got.Isolated)
	assert.Equal(t, IsolationSourceServerMode, got.Source)

	got = ResolveRunningIsolation(nil, &ServerConfig{Name: "s", Command: "npx"}, true)
	assert.False(t, got.Isolated, "the mode changed from mxc to none")
}
