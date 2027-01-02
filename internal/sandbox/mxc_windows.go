package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/winjob"
)

const (
	mxcExecutable   = "wxc-exec.exe"
	mxcBinDirEnv    = "MXC_BIN_DIR"
	mxcProbeTimeout = 15 * time.Second
)

// WrapMXC returns the command that starts a server in MXC. It fails when MXC
// cannot enforce every rule, and the caller must then not start the server.
func WrapMXC(ctx context.Context, spec MXCSpec) (*MXCCommand, error) {
	binary, err := findMXC()
	if err != nil {
		return nil, err
	}
	hidden, err := mxcHiddenPaths(spec.Hidden)
	if err != nil {
		return nil, err
	}
	folders, err := mxcFolders()
	if err != nil {
		return nil, err
	}

	// These checks come before the first start of wxc-exec.exe.
	release := func() {}
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	workingDir := ""
	if spec.WorkingDir != "" {
		var folder windows.Handle
		if workingDir, folder, err = holdMXCWorkingDir(spec.WorkingDir); err != nil {
			return nil, err
		}
		release = func() { _ = windows.CloseHandle(folder) }
	}
	home, err := realHome()
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the mcpproxy program: %w", err)
	}
	if self, err = realPath(self); err != nil {
		return nil, err
	}
	if err := checkMXCPaths(workingDir, mxcPlaces{
		home: home, folders: folders, hidden: hidden, programs: []string{binary, self},
	}); err != nil {
		return nil, err
	}

	if err := probeMXC(ctx, binary); err != nil {
		return nil, err
	}

	dataDir, err := realPath(spec.DataDir)
	if err != nil {
		return nil, err
	}
	own := filepath.Join(folders, mxcFolderName(dataDir, spec.Name))
	if err := os.MkdirAll(own, 0o700); err != nil {
		return nil, fmt.Errorf("create the server's own folder: %w", err)
	}
	writable, cwd := []string{own}, own
	if workingDir != "" {
		writable, cwd = append(writable, workingDir), workingDir
	}

	env := mxcEnv(spec.Env, []string{
		// MXC refuses a request without these two.
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"LOCALAPPDATA=" + os.Getenv("LOCALAPPDATA"),
		// The user's own caches stay read-only: programs outside the sandbox
		// run what is in them.
		"npm_config_cache=" + filepath.Join(own, "npm-cache"),
		"UV_CACHE_DIR=" + filepath.Join(own, "uv-cache"),
		"UV_TOOL_DIR=" + filepath.Join(own, "uv-tools"),
	})
	commandLine, err := mxcCommandLine(spec, cwd, env)
	if err != nil {
		return nil, err
	}
	encoded, err := newMXCRequest(commandLine, cwd, env, writable, hidden, spec.Network).encode()
	if err != nil {
		return nil, err
	}

	started = true
	return &MXCCommand{
		Path: binary,
		Args: []string{"--config-env"},
		Env:  append(mxcLauncherEnv(), mxcConfigEnv+"="+encoded),
		// Windows also looks for libraries in the current folder, so
		// wxc-exec.exe must not start in a folder that the server can change.
		Dir:     filepath.Dir(binary),
		Release: release,
	}, nil
}

// mxcCommandLine starts a program directly, so its arguments arrive unchanged.
// cmd.exe expands %NAME%, splits at & and allows only 8191 characters, so it
// starts only what Windows cannot: .cmd and .bat files and its own commands.
func mxcCommandLine(spec MXCSpec, cwd string, env []string) (string, error) {
	if !onLocalDrive(spec.Command) {
		return "", fmt.Errorf("the command %s is not on a local drive; copy the program to this PC", spec.Command)
	}
	if program := findMXCProgram(spec.Command, cwd, env); program != "" {
		return windows.ComposeCommandLine(append([]string{program}, spec.Args...)), nil
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return "", fmt.Errorf("find the Windows system folder: %w", err)
	}
	return `"` + filepath.Join(system, "cmd.exe") + `" /d /s /c "` + spec.ShellCommand + `"`, nil
}

// findMXCProgram finds command as cmd.exe does: in the current folder and then
// in the server's PATH. It returns "" when that is not an .exe or .com file.
// The result runs in the sandbox, so a server gains nothing by replacing it.
// The search itself runs outside it, so it leaves out network folders.
func findMXCProgram(command, cwd string, env []string) string {
	lookup := func(name string) string {
		for _, entry := range env {
			if key, value, _ := strings.Cut(entry, "="); strings.EqualFold(key, name) {
				return value
			}
		}
		return ""
	}
	folders := []string{cwd}
	if strings.ContainsAny(command, `\/:`) {
		if filepath.IsAbs(command) {
			folders = []string{""}
		}
	} else {
		for _, folder := range filepath.SplitList(lookup("PATH")) {
			// A relative entry is probed from mcpproxy's current directory.
			// When that directory is a mapped network drive, the probe reaches
			// the share before the sandbox applies (#2612). onLocalDrive treats
			// a path with no volume name as local, so it is not enough here.
			if !filepath.IsAbs(folder) {
				continue
			}
			if onLocalDrive(folder) {
				folders = append(folders, folder)
			}
		}
	}
	extensions := lookup("PATHEXT")
	if extensions == "" {
		extensions = ".COM;.EXE;.BAT;.CMD"
	}
	suffixes := strings.Split(extensions, ";")
	if filepath.Ext(command) != "" {
		suffixes = append([]string{""}, suffixes...)
	}
	for _, folder := range folders {
		for _, suffix := range suffixes {
			path := filepath.Join(folder, command+suffix)
			if info, err := os.Stat(path); err != nil || info.IsDir() {
				continue
			}
			switch strings.ToLower(filepath.Ext(path)) {
			case ".exe", ".com":
				return path
			}
			return ""
		}
	}
	return ""
}

// onLocalDrive is false for a network share, a mapped network drive and a
// device path. It asks Windows only for the type of a drive letter and does not
// open the path itself.
func onLocalDrive(path string) bool {
	volume := strings.TrimPrefix(filepath.VolumeName(filepath.FromSlash(path)), `\\?\`)
	if len(volume) != 2 || volume[1] != ':' {
		return volume == ""
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	return err == nil && windows.GetDriveType(root) != windows.DRIVE_REMOTE
}

// mxcLauncherEnv is the environment of wxc-exec.exe itself.
func mxcLauncherEnv() []string {
	var env []string
	for _, name := range []string{"SystemRoot", "LOCALAPPDATA", "USERPROFILE", "TEMP", "TMP"} {
		if value := os.Getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// findMXC returns wxc-exec.exe from MXC_BIN_DIR and never from PATH: a server
// could put its own wxc-exec.exe in a PATH folder that it can write to. Every
// server is checked against the same file, so none that runs can write to it.
func findMXC() (string, error) {
	const install = "install MXC from https://github.com/microsoft/mxc/releases and set " + mxcBinDirEnv + " to its bin folder"
	dir := os.Getenv(mxcBinDirEnv)
	if dir == "" {
		return "", fmt.Errorf("%s is not set; %s", mxcBinDirEnv, install)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%s must be a full path, and it is %s", mxcBinDirEnv, dir)
	}
	path := filepath.Join(dir, mxcArch(), mxcExecutable)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s does not exist; %s", path, install)
	}
	return path, requireRealPath(path)
}

// mxcArch names MXC's folder for this machine. The x64 mcpproxy also runs on
// ARM64.
func mxcArch() string {
	const imageFileMachineARM64 = 0xaa64
	var process, native uint16
	if err := windows.IsWow64Process2(windows.CurrentProcess(), &process, &native); err == nil && native == imageFileMachineARM64 {
		return "arm64"
	}
	return "x64"
}

func probeMXC(ctx context.Context, binary string) error {
	ctx, cancel := context.WithTimeout(ctx, mxcProbeTimeout)
	defer cancel()
	out, err := runBounded(exec.CommandContext(ctx, binary, "--probe"))
	if err != nil {
		return fmt.Errorf("%s --probe failed: %w", binary, err)
	}
	return checkMXCProbe(out)
}

// runBounded returns what cmd prints. The job ends every process that cmd
// starts, and WaitDelay ends the wait for one that keeps the output open.
func runBounded(cmd *exec.Cmd) ([]byte, error) {
	job, err := winjob.New()
	if err != nil {
		return nil, err
	}
	defer func() { _ = job.Close() }()
	var out bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stdout = filepath.Dir(cmd.Path), mxcLauncherEnv(), &out
	cmd.WaitDelay = time.Second
	winjob.MarkSuspended(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if err := job.AssignAndResume(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	err = cmd.Wait()
	return out.Bytes(), err
}

// mxcFolders returns the parent of the servers' own folders. No server can
// write to it, so a server cannot replace its folder with a link.
func mxcFolders() (string, error) {
	local, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("find the local app data folder: %w", err)
	}
	dir := filepath.Join(local, "mcpproxy", "mxc")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	return realPath(dir)
}

var mxcUnsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// mxcFolderName adds a hash, so two servers never share a folder. The name is
// short, because package caches have long paths.
func mxcFolderName(dataDir, server string) string {
	name := mxcUnsafeName.ReplaceAllString(server, "-")
	if len(name) > 16 {
		name = name[:16]
	}
	sum := sha256.Sum256([]byte(strings.ToLower(dataDir) + "\x00" + server))
	return fmt.Sprintf("%s-%x", name, sum[:16])
}

func realHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home folder: %w", err)
	}
	return realPath(home)
}

// linkedFiles returns the files that links directly in dir lead to, such as a
// database that was moved to another drive.
func linkedFiles(dir string) ([]string, error) {
	entries, _ := os.ReadDir(dir) // dir can be a file, or missing
	var files []string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			continue
		}
		target, err := realPath(path)
		if err != nil {
			return nil, err
		}
		files = append(files, target)
	}
	return files, nil
}

// mxcHiddenPaths returns each path and, when a link leads to it, its target.
// It adds the files that links in a hidden folder lead to.
// MXC refuses a rule for a path without a parent folder, so a missing path
// moves up to the first missing folder.
func mxcHiddenPaths(paths []string) ([]string, error) {
	home, err := realHome()
	if err != nil {
		return nil, err
	}
	var hidden []string
	for _, path := range paths {
		path, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		for parent := filepath.Dir(path); parent != path; parent = filepath.Dir(path) {
			if _, err := os.Stat(parent); err == nil {
				break
			}
			path = parent
		}
		target := path
		if _, err := os.Stat(path); err == nil {
			if target, err = realPath(path); err != nil {
				return nil, err
			}
		}
		if windowsPathWithin(home, target) {
			return nil, fmt.Errorf("mcpproxy keeps its own files in %s, which holds your home folder, so the server cannot run without reading them; move them to a folder of their own", path)
		}
		linked, err := linkedFiles(path)
		if err != nil {
			return nil, err
		}
		for _, path := range append([]string{path, target}, linked...) {
			if !slices.ContainsFunc(hidden, func(folder string) bool { return windowsPathWithin(path, folder) }) {
				hidden = append(hidden, path)
			}
		}
	}
	return hidden, nil
}

// holdMXCWorkingDir opens dir so that no other server can rename it, or a
// folder above it, while this one starts. It refuses a path with links:
// a server that can write to the folder above could point them elsewhere.
func holdMXCWorkingDir(dir string) (string, windows.Handle, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", 0, err
	}
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return "", 0, err
	}
	// No FILE_SHARE_DELETE, which is what blocks the rename.
	folder, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", 0, fmt.Errorf("open working_dir %s: %w", dir, err)
	}
	if err := requireRealPath(dir); err != nil {
		_ = windows.CloseHandle(folder)
		return "", 0, err
	}
	return dir, folder, nil
}

// requireRealPath refuses a path that goes through a link, a short name or a
// network share.
func requireRealPath(path string) error {
	target, err := realPath(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(target, filepath.Clean(path)) {
		return fmt.Errorf("%s goes through a link or a short name; use the real path, %s", path, target)
	}
	return nil
}

// realPath returns the path that Windows opens for path. EvalSymlinks does not
// follow every junction.
func realPath(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	if int(n) >= len(buf) {
		return "", errors.New("the path is too long: " + path)
	}
	target := windows.UTF16ToString(buf[:n])
	if strings.HasPrefix(target, `\\?\UNC\`) {
		return "", fmt.Errorf("%s is on a network share; MXC needs a local folder", path)
	}
	return strings.TrimPrefix(target, `\\?\`), nil
}
