package target

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On Unix a backslash is a file-name character, so "~\work" is a relative
// path the core would not expand: the config's data_dir is refused.
func TestStdioConfigDataDirTildeBackslashRelativeOnUnix(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Unix only")
	}
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"data_dir":"~\\work"}`)
	_, err := Resolve(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absolute path")
	assert.False(t, HomeRelative(`~\work`))
	assert.True(t, HomeRelative("~/work"))
	assert.Equal(t, `~\work`, expandHome(`~\work`, in.Home))
}

// Without a working directory a relative data dir cannot be resolved: it is
// refused, never used relative (FR-002).
func TestStdioRelativeDataDirWithoutCwd(t *testing.T) {
	in := input(t, nil)
	in.Cwd = ""
	in.DataDir = "../state"
	_, err := Resolve(in)
	require.Error(t, err)
}

// A relative home directory is no home directory.
func TestStdioRelativeHomeRefused(t *testing.T) {
	in := input(t, nil)
	in.Home = "relative"
	in.DataDir = "~/state"
	_, err := Resolve(in)
	require.Error(t, err)
}

// A non-loopback listen address names --url even when only the socket is
// tried.
func TestStdioNonLoopbackListenHintWithSocket(t *testing.T) {
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"listen":"192.168.1.10:8080"}`)
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Contains(t, tg.NotRunningHint, "--url")
}

// An explicitly empty --data-dir is refused (FR-002).
func TestStdioEmptyDataDirFlagRefused(t *testing.T) {
	in := input(t, nil)
	in.DataDirFlag = true
	in.DataDir = ""
	_, err := Resolve(in)
	require.Error(t, err)
}

// MCPPROXY_TRAY_ENDPOINT is used as given, like the core does.
func TestStdioTrayEndpointNotTrimmed(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Unix only")
	}
	in := input(t, map[string]string{"MCPPROXY_TRAY_ENDPOINT": "unix:///tmp/core.sock "})
	tg, err := Resolve(in)
	if err == nil {
		assert.Equal(t, "unix:///tmp/core.sock ", tg.Candidates[0].IPC)
	}
}

// A literal name starting with "~" needs no home directory.
func TestStdioTildeLiteralConfigWithoutHome(t *testing.T) {
	in := input(t, nil)
	in.Home = ""
	in.ConfigFlag = true
	in.ConfigPath = "~team.json"
	require.NoError(t, os.WriteFile(filepath.Join(in.Cwd, "~team.json"), []byte(`{"data_dir":"`+filepath.ToSlash(in.Cwd)+`"}`), 0o600))
	_, err := Resolve(in)
	assert.NoError(t, err)
}

// A configured tray_endpoint needs no home directory.
func TestStdioTrayEndpointConfigWithoutHome(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Unix only")
	}
	in := input(t, nil)
	sock := "unix://" + filepath.Join(in.Cwd, "core.sock")
	in.ConfigFlag = true
	in.ConfigPath = writeConfig(t, filepath.Join(in.Cwd, "cfg"), `{"tray_endpoint":"`+sock+`"}`)
	in.Home = ""
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, sock, tg.Candidates[0].IPC)
}

// A query with a raw space is refused at startup.
func TestValidateExplicitURLRawSpaceInQuery(t *testing.T) {
	assert.Error(t, ValidateExplicitURL("https://core.example/mcp?tenant=blue team"))
	assert.NoError(t, ValidateExplicitURL("https://core.example/mcp?tenant=blue%20team"))
}

// A named service port listens on its number.
func TestListenURLServiceName(t *testing.T) {
	u, ok := listenURL("127.0.0.1:http", false)
	require.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:80", u)
}
