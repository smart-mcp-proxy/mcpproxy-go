package sandbox

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// requireMXC skips only when MXC is not set up or Windows is too old. An MXC
// that is set up and does not work fails the test.
func requireMXC(t *testing.T) {
	t.Helper()
	if os.Getenv(mxcBinDirEnv) == "" {
		t.Skip("MXC is not set up; set " + mxcBinDirEnv)
	}
	binary, err := findMXC()
	require.NoError(t, err)
	err = probeMXC(context.Background(), binary)
	if errors.Is(err, errMXCOldWindows) {
		t.Skip(err)
	}
	require.NoError(t, err)
}

// mxcTestFolders returns folders without links or short names, and keeps the
// servers' own folders out of the real LOCALAPPDATA.
func mxcTestFolders(t *testing.T) (root, work, data string) {
	t.Helper()
	root, err := realPath(t.TempDir())
	require.NoError(t, err)
	work, data = filepath.Join(root, "work"), filepath.Join(root, "data")
	require.NoError(t, os.Mkdir(work, 0o700))
	require.NoError(t, os.Mkdir(data, 0o700))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local"))
	return root, work, data
}

func runMXC(t *testing.T, spec MXCSpec, stdin string) string {
	t.Helper()
	spec.Name = "server"
	spec.Command = "echo started& " + spec.Command
	spec.Env = append(spec.Env, "PATH="+os.Getenv("PATH"))
	wrapped, err := WrapMXC(context.Background(), spec)
	require.NoError(t, err)
	defer wrapped.Release()
	cmd := exec.Command(wrapped.Path, wrapped.Args...)
	cmd.Env, cmd.Dir, cmd.Stdin = wrapped.Env, wrapped.Dir, strings.NewReader(stdin)
	out, _ := cmd.CombinedOutput()
	require.Contains(t, string(out), "started", "the command did not run")
	return string(out)
}

func TestMXCEnforcesFileRules(t *testing.T) {
	requireMXC(t)
	root, work, data := mxcTestFolders(t)
	outside, secret := filepath.Join(root, "outside.txt"), filepath.Join(data, "secret.txt")
	require.NoError(t, os.WriteFile(outside, []byte("original"), 0o600))
	require.NoError(t, os.WriteFile(secret, []byte("dummy-secret"), 0o600))

	out := runMXC(t, MXCSpec{
		WorkingDir: work,
		Hidden:     []string{data},
		Command: `echo ok> inside.txt& echo ok> "%npm_config_cache%.txt"& echo changed> "` + outside + `"& ` +
			`type "` + outside + `"& type "` + secret + `"`,
	}, "")

	assert.FileExists(t, filepath.Join(work, "inside.txt"))
	own, err := filepath.Glob(filepath.Join(root, "local", "mcpproxy", "mxc", "server-*", "npm-cache.txt"))
	require.NoError(t, err)
	assert.Len(t, own, 1)
	content, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, "original", string(content))
	assert.Contains(t, out, "original", "other files stay readable")
	assert.NotContains(t, out, "dummy-secret")
}

func TestMXCPassesInputAndOnlyGivenVariables(t *testing.T) {
	requireMXC(t)
	_, work, data := mxcTestFolders(t)
	t.Setenv("MCPPROXY_TEST_HOST_ONLY", "host-value")

	out := runMXC(t, MXCSpec{
		WorkingDir: work, Hidden: []string{data}, Env: []string{"GIVEN=given-value"},
		Command: "set& findstr hello",
	}, "hello from stdin\n")

	assert.Contains(t, out, "hello from stdin")
	assert.Contains(t, out, "given-value")
	assert.NotContains(t, out, "host-value")
}

func TestMXCNetworkModes(t *testing.T) {
	requireMXC(t)
	_, work, data := mxcTestFolders(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\nlocal-page"))
			_ = conn.Close()
		}
	}()
	url := "http://127.0.0.1:" + strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)

	for network, reachable := range map[MXCNetwork]bool{
		MXCNetworkHost: true, MXCNetworkNoLoopback: false, MXCNetworkNone: false,
	} {
		out := runMXC(t, MXCSpec{
			WorkingDir: work, Hidden: []string{data}, Network: network,
			Command: "curl.exe -s --http0.9 -m 5 " + url,
		}, "")
		assert.Equal(t, reachable, strings.Contains(out, "local-page"), "network %d: %s", network, out)
	}
}

// Rules follow the path, so a working_dir must keep its name while the server
// starts.
func TestMXCWorkingDirKeepsItsName(t *testing.T) {
	root, _, _ := mxcTestFolders(t)
	parent := filepath.Join(root, "parent")
	dir := filepath.Join(parent, "server")
	require.NoError(t, os.MkdirAll(dir, 0o700))

	_, folder, err := holdMXCWorkingDir(dir)
	require.NoError(t, err)
	assert.Error(t, os.Rename(dir, dir+"2"))
	assert.Error(t, os.Rename(parent, parent+"2"))
	assert.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), nil, 0o600))

	require.NoError(t, windows.CloseHandle(folder))
	assert.NoError(t, os.Rename(parent, parent+"2"))
}

// A server can write to folders that are in PATH.
func TestMXCIsNotTakenFromPath(t *testing.T) {
	_, work, _ := mxcTestFolders(t)
	require.NoError(t, os.WriteFile(filepath.Join(work, mxcExecutable), nil, 0o600))
	t.Setenv("PATH", work)
	t.Setenv(mxcBinDirEnv, "")
	_, err := findMXC()
	require.ErrorContains(t, err, mxcBinDirEnv+" is not set")
}

func TestMXCRefusesLinks(t *testing.T) {
	root, work, _ := mxcTestFolders(t)
	link := filepath.Join(root, "link")
	out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, work).CombinedOutput()
	require.NoError(t, err, string(out))

	_, _, err = holdMXCWorkingDir(link)
	require.ErrorContains(t, err, "goes through a link")

	require.NoError(t, os.Mkdir(filepath.Join(work, mxcArch()), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(work, mxcArch(), mxcExecutable), nil, 0o600))
	t.Setenv(mxcBinDirEnv, link)
	_, err = findMXC()
	require.ErrorContains(t, err, "goes through a link")
}

func TestMXCHiddenPaths(t *testing.T) {
	root, _, data := mxcTestFolders(t)
	hidden, err := mxcHiddenPaths([]string{data, filepath.Join(root, "missing", "a", "b")})
	require.NoError(t, err)
	assert.Equal(t, []string{data, filepath.Join(root, "missing")}, hidden)

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	_, err = mxcHiddenPaths([]string{home})
	require.ErrorContains(t, err, "holds your home folder")
}
