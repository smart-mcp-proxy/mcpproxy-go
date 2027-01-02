package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
	if spec.DataDir == "" {
		spec.DataDir = t.TempDir()
	}
	if spec.Command == "" {
		spec.ShellCommand = "echo started& " + spec.ShellCommand
	}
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
		ShellCommand: `echo ok> inside.txt& echo ok> "%npm_config_cache%.txt"& echo changed> "` + outside + `"& ` +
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

// One file can be hidden while its neighbours stay readable.
func TestMXCHidesSingleFiles(t *testing.T) {
	requireMXC(t)
	root, work, _ := mxcTestFolders(t)
	secret, neighbour := filepath.Join(root, "secret.key"), filepath.Join(root, "neighbour.txt")
	require.NoError(t, os.WriteFile(secret, []byte("dummy-secret"), 0o600))
	require.NoError(t, os.WriteFile(neighbour, []byte("readable"), 0o600))

	out := runMXC(t, MXCSpec{
		WorkingDir: work, Hidden: []string{secret},
		ShellCommand: `type "` + neighbour + `"& type "` + secret + `"`,
	}, "")
	assert.Contains(t, out, "readable")
	assert.NotContains(t, out, "dummy-secret")
}

// A rule holds for the file itself, whatever name leads to it.
func TestMXCHiddenPathsThroughOtherNames(t *testing.T) {
	requireMXC(t)
	root, work, _ := mxcTestFolders(t)
	data := filepath.Join(root, "long data folder")
	require.NoError(t, os.Mkdir(data, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "secret.txt"), []byte("dummy-secret"), 0o600))
	link := filepath.Join(work, "link")
	out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, data).CombinedOutput()
	require.NoError(t, err, string(out))

	names := map[string]string{"junction": link}
	if short := shortPath(t, data); !strings.EqualFold(short, data) {
		names["short name"] = short
	}
	for name, dir := range names {
		t.Run(name, func(t *testing.T) {
			secret := filepath.Join(dir, "secret.txt")
			require.FileExists(t, secret)
			out := runMXC(t, MXCSpec{WorkingDir: work, Hidden: []string{data}, ShellCommand: "type " + secret}, "")
			assert.Contains(t, out, "denied")
			assert.NotContains(t, out, "dummy-secret")
		})
	}
	if len(names) == 1 {
		t.Log("short names are off on this drive, so only the junction was tested")
	}
}

// A file in a hidden folder can be a link itself, and its target has a path
// of its own.
func TestMXCHidesTheTargetsOfLinkedFiles(t *testing.T) {
	requireMXC(t)
	root, work, data := mxcTestFolders(t)
	secret := filepath.Join(root, "moved.db")
	require.NoError(t, os.WriteFile(secret, []byte("dummy-secret"), 0o600))
	if err := os.Symlink(secret, filepath.Join(data, "config.db")); err != nil {
		t.Skip("this user cannot create file links: ", err)
	}
	out := runMXC(t, MXCSpec{WorkingDir: work, Hidden: []string{data}, ShellCommand: "type " + secret}, "")
	assert.Contains(t, out, "denied")
	assert.NotContains(t, out, "dummy-secret")
}

func shortPath(t *testing.T, path string) string {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	_, err = windows.GetShortPathName(name, &buf[0], uint32(len(buf)))
	require.NoError(t, err)
	return windows.UTF16ToString(buf)
}

func TestMXCPassesInputAndOnlyGivenVariables(t *testing.T) {
	requireMXC(t)
	_, work, data := mxcTestFolders(t)
	t.Setenv("MCPPROXY_TEST_HOST_ONLY", "host-value")

	out := runMXC(t, MXCSpec{
		WorkingDir: work, Hidden: []string{data}, Env: []string{"GIVEN=given-value"},
		ShellCommand: "set& findstr hello",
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
			ShellCommand: "curl.exe -s --http0.9 -m 5 " + url,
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

// TestMXCArgumentHelper is not a test: it prints its arguments in the sandbox.
func TestMXCArgumentHelper(t *testing.T) {
	if os.Getenv("MXC_ARGUMENT_HELPER") == "" {
		t.Skip("helper process only")
	}
	data, err := json.Marshal(flag.Args())
	require.NoError(t, err)
	fmt.Println("started", string(data))
}

// cmd.exe would expand, split or cut these arguments.
func TestMXCKeepsArguments(t *testing.T) {
	requireMXC(t)
	_, work, data := mxcTestFolders(t)
	self, err := os.Executable()
	require.NoError(t, err)
	want := []string{"%USERNAME%", `{"a": "b c"}`, `say "hi"`, "a&b|c", `C:\two words\`, "^", "", strings.Repeat("x", 9000)}

	out := runMXC(t, MXCSpec{
		WorkingDir: work, Hidden: []string{data},
		Command: self, Args: append([]string{"-test.run=^TestMXCArgumentHelper$", "--"}, want...),
		Env: []string{"MXC_ARGUMENT_HELPER=1", "USERNAME=expanded"},
	}, "")
	_, line, _ := strings.Cut(out, "started ")
	line, _, _ = strings.Cut(line, "\n")
	var got []string
	require.NoError(t, json.Unmarshal([]byte(line), &got), out)
	assert.Equal(t, want, got)
}

func TestMXCCommandLine(t *testing.T) {
	root, work, _ := mxcTestFolders(t)
	tools := filepath.Join(root, "my tools")
	require.NoError(t, os.Mkdir(tools, 0o700))
	for _, name := range []string{"tool.exe", "script.cmd", "both.exe", "both.cmd", "dotted.name.exe"} {
		require.NoError(t, os.WriteFile(filepath.Join(tools, name), nil, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(work, "local.exe"), nil, 0o600))
	env := []string{"Path=" + root + ";" + tools}

	for command, want := range map[string]string{
		"tool": "tool.exe", "TOOL.EXE": "TOOL.EXE", "both": "both.exe", "dotted.name": "dotted.name.exe",
		filepath.Join(tools, "tool"): "tool.exe",
	} {
		got, err := mxcCommandLine(MXCSpec{Command: command, Args: []string{"%A%", "b c"}}, work, env)
		require.NoError(t, err)
		// PATHEXT has the extensions in upper case, and Windows ignores case.
		assert.True(t, strings.EqualFold(`"`+filepath.Join(tools, want)+`" %A% "b c"`, got), got)
	}
	for _, command := range []string{"local", `.\local.exe`} {
		got, err := mxcCommandLine(MXCSpec{Command: command}, work, env)
		require.NoError(t, err)
		assert.True(t, strings.EqualFold(filepath.Join(work, "local.exe"), got), got)
	}
	for _, command := range []string{"script", "script.cmd", "both.cmd", "missing", "echo"} {
		got, err := mxcCommandLine(MXCSpec{Command: command, ShellCommand: command + " x"}, work, env)
		require.NoError(t, err)
		assert.Contains(t, got, `cmd.exe" /d /s /c "`+command+` x"`)
	}
}

// A relative PATH entry is looked up from mcpproxy's current directory. That
// probe runs before the sandbox, so it is skipped even when the entry names a
// program (#2612). An absolute entry on a local drive is still used.
func TestMXCSkipsRelativePATHEntries(t *testing.T) {
	root, work, _ := mxcTestFolders(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "tool.exe"), nil, 0o600))
	t.Chdir(filepath.Dir(root))
	relative := filepath.Base(root)

	assert.Empty(t, findMXCProgram("tool", work, []string{"PATH=" + relative}))
	assert.Empty(t, findMXCProgram("tool", work, []string{"PATH=.\\" + relative}))
	assert.True(t, strings.EqualFold(filepath.Join(root, "tool.exe"),
		findMXCProgram("tool", work, []string{"PATH=" + relative + ";" + root})))
}

// mcpproxy looks the program up outside the sandbox, so network_mode does not
// hold there. It must not contact a server that a path names.
func TestMXCLooksUpProgramsOnLocalDrivesOnly(t *testing.T) {
	root, work, _ := mxcTestFolders(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "tool.exe"), nil, 0o600))
	share := `\\localhost\` + root[:1] + `$` + root[2:]

	for _, command := range []string{
		filepath.Join(share, "tool.exe"),
		filepath.ToSlash(filepath.Join(share, "tool.exe")),
		`\\?\UNC` + share[1:] + `\tool.exe`,
		`\\.\UNC` + share[1:] + `\tool.exe`,
	} {
		_, err := mxcCommandLine(MXCSpec{Command: command}, work, nil)
		require.ErrorContains(t, err, "is not on a local drive", command)
	}
	local, err := mxcCommandLine(MXCSpec{Command: `\\?\` + filepath.Join(root, "tool.exe")}, work, nil)
	require.NoError(t, err)
	assert.Contains(t, local, "tool.exe")

	if _, err := os.Stat(filepath.Join(share, "tool.exe")); err != nil {
		t.Skip("this user cannot open the administrative share, which PATH needs here: ", err)
	}
	assert.Empty(t, findMXCProgram("tool", work, []string{"PATH=" + share}))
	assert.True(t, strings.EqualFold(filepath.Join(root, "tool.exe"), findMXCProgram("tool", work, []string{"PATH=" + share + ";" + root})))
}

// A process that the probe leaves behind must not hold up the server's start.
func TestMXCProbeDoesNotWaitForLeftoverProcesses(t *testing.T) {
	system, err := windows.GetSystemDirectory()
	require.NoError(t, err)
	// cmd.exe ends at once, and ping keeps its output open for 30 seconds.
	cmd := exec.Command(filepath.Join(system, "cmd.exe"), "/d", "/c", "start /b ping -n 30 127.0.0.1")
	start := time.Now()
	_, err = runBounded(cmd)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second)
}

// Two mcpproxy programs can have a server of the same name. Neither may change
// the packages that the other one runs.
func TestMXCFoldersBelongToOneDataDirectory(t *testing.T) {
	requireMXC(t)
	root, _, data := mxcTestFolders(t)
	other := filepath.Join(root, "other-data")
	require.NoError(t, os.Mkdir(other, 0o700))

	runMXC(t, MXCSpec{DataDir: data, Hidden: []string{data}, ShellCommand: "echo first> owner.txt"}, "")
	out := runMXC(t, MXCSpec{DataDir: other, Hidden: []string{other}, ShellCommand: "if exist owner.txt echo shared"}, "")
	assert.NotContains(t, out, "shared")
	out = runMXC(t, MXCSpec{DataDir: strings.ToUpper(data), Hidden: []string{data}, ShellCommand: "type owner.txt"}, "")
	assert.Contains(t, out, "first", "the same server keeps its folder")
}

func TestMXCFolderName(t *testing.T) {
	assert.Regexp(t, `^my-server-[0-9a-f]{32}$`, mxcFolderName(`C:\data`, "my server"))
	assert.NotEqual(t, mxcFolderName(`C:\data`, "a/b"), mxcFolderName(`C:\data`, "a-b"))
	assert.Len(t, mxcFolderName(`C:\data`, strings.Repeat("long", 20)), 49)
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
