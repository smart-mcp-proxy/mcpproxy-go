package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMXCRequest(t *testing.T) {
	encoded, err := newMXCRequest("server.exe", `C:\work`, []string{"KEY=value"},
		[]string{`C:\work`}, []string{`C:\data`}, MXCNetworkNoLoopback).encode()
	require.NoError(t, err)
	data, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, "processcontainer", got["containment"])
	assert.Equal(t, map[string]any{"commandLine": "server.exe", "cwd": `C:\work`, "env": []any{"KEY=value"}}, got["process"])
	files := got["filesystem"].(map[string]any)
	assert.Equal(t, []any{`C:\work`}, files["readwritePaths"])
	assert.Equal(t, []any{`C:\data`}, files["deniedPaths"])
	assert.Contains(t, files["readonlyPaths"], `C:\`)
	assert.Equal(t, map[string]any{"disable": false, "clipboard": "none", "injection": false}, got["ui"])
}

func TestMXCRequestNetwork(t *testing.T) {
	for network, want := range map[MXCNetwork][3]string{
		MXCNetworkNoLoopback: {"allow", "deny", "deny"},
		MXCNetworkHost:       {"allow", "deny", "allow"},
		MXCNetworkNone:       {"deny", "deny", "deny"},
	} {
		got := newMXCRequest("", "", nil, nil, nil, network).Network
		assert.Equal(t, want, [3]string{got.Egress.Default, got.Ingress.Default, got.Ingress.HostLoopback})
	}
}

func TestMXCRequestTooLong(t *testing.T) {
	_, err := newMXCRequest("", "", []string{"BIG=" + strings.Repeat("x", 30000)}, nil, nil, MXCNetworkNone).encode()
	require.ErrorContains(t, err, "too long for MXC")
}

func TestCheckMXCProbe(t *testing.T) {
	require.NoError(t, checkMXCProbe([]byte(`{"tier":"base-container"}`)))
	require.ErrorIs(t, checkMXCProbe([]byte(`{"error":"not supported"}`)), errMXCOldWindows)
	require.ErrorIs(t, checkMXCProbe([]byte(`{"tier":"appcontainer"}`)), errMXCOldWindows)
	err := checkMXCProbe([]byte("not JSON"))
	require.Error(t, err)
	require.NotErrorIs(t, err, errMXCOldWindows)
}

func TestMXCEnvMergesNamesByCase(t *testing.T) {
	got := mxcEnv(
		[]string{"Path=old", "PATH=new", "mxc_config_base64=x", "broken", "NPM_CONFIG_CACHE=mine"},
		[]string{"npm_config_cache=default", "SystemRoot=C:\\Windows"})
	assert.Equal(t, []string{"PATH=new", "NPM_CONFIG_CACHE=mine", "SystemRoot=C:\\Windows"}, got)
}

func TestCheckMXCPaths(t *testing.T) {
	places := mxcPlaces{
		home:     `C:\Users\me`,
		folders:  `C:\Users\me\AppData\Local\mcpproxy\mxc`,
		hidden:   []string{`C:\Users\me\.mcpproxy`},
		programs: []string{`D:\tools\mxc\wxc-exec.exe`},
	}
	for _, dir := range []string{"", `C:\Users\me\work`, `C:\Users\me\.mcpproxy2`, `D:\tools\mxc2`} {
		assert.NoError(t, checkMXCPaths(dir, places), dir)
	}
	for _, dir := range []string{
		`C:\`, `c:\users\ME`, `C:\Users\me\.mcpproxy`, `C:\Users\me\.mcpproxy\sub`,
		`C:\Users\me\AppData\Local`, places.folders + `\second-server`, `D:\`, `D:\tools`,
	} {
		assert.Error(t, checkMXCPaths(dir, places), dir)
	}

	places.programs = []string{places.folders + `\server\wxc-exec.exe`}
	assert.Error(t, checkMXCPaths("", places))
}

func TestMXCStartError(t *testing.T) {
	assert.Equal(t, "bad path", MXCStartError(`{"error":{"code":"x","message":"bad path"}}`))
	assert.Empty(t, MXCStartError(`{"jsonrpc":"2.0","error":{"code":-32600,"message":"no"}}`))
	assert.Empty(t, MXCStartError("server failed"))
}
