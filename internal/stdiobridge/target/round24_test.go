package target

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A relative data dir is resolved from the physical working directory, as
// the OS resolves the core's own relative path, not from a symlinked $PWD.
func TestAbsAgainstSymlinkedCwd(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	work := filepath.Join(root, "real", "work")
	require.NoError(t, os.MkdirAll(work, 0o700))
	link := filepath.Join(root, "link")
	if err := os.Symlink(work, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	assert.Equal(t, filepath.Join(root, "real", "state"), absAgainst(filepath.Join("..", "state"), link))
}

// Go's listeners accept a signed positive port: the fallback finds them.
func TestListenURLSignedPort(t *testing.T) {
	u, ok := listenURL("127.0.0.1:+8080", false)
	assert.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:8080", u)
	_, ok = listenURL("127.0.0.1:+", false)
	assert.False(t, ok)
	_, ok = listenURL("127.0.0.1:-8080", false)
	assert.False(t, ok)
}

// The core does not expand "~" in the config's data_dir: it is relative
// there, so the bridge refuses it (FR-002).
func TestStdioConfigDataDirTildeRefused(t *testing.T) {
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"data_dir":"~/state"}`)
	_, err := Resolve(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absolute path")
}

// Every trailing slash of an HTTP tray endpoint is dropped before the MCP
// path is joined.
func TestStdioTrayEndpointTrailingSlashes(t *testing.T) {
	in := input(t, map[string]string{"MCPPROXY_TRAY_ENDPOINT": "https://core.example/proxy//"})
	in.Path = "/mcp"
	tg, err := Resolve(in)
	require.NoError(t, err)
	require.Len(t, tg.Candidates, 1)
	assert.Equal(t, "https://core.example/proxy/mcp", tg.Candidates[0].URL)
}

// A service name may start with a digit; a zoned loopback listener is
// loopback.
func TestListenURLServiceNameAndZone(t *testing.T) {
	assert.True(t, serviceName("3com-amp3"))
	assert.True(t, serviceName("http"))
	assert.False(t, serviceName("8080"))
	assert.False(t, serviceName("a.b"))
	u, ok := listenURL("[::1%lo0]:8080", false)
	assert.True(t, ok)
	assert.Equal(t, "http://[::1]:8080", u)
}
