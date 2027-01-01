package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

// MXC (https://github.com/microsoft/mxc) is Microsoft's sandbox for Windows.
// Its wxc-exec.exe takes a JSON request and runs one command with limited
// files and network, passing stdin, stdout and stderr straight through. This
// file holds the parts that need no Windows API, so their tests run anywhere.
const (
	mxcConfigEnv    = "MXC_CONFIG_BASE64"
	mxcRequiredTier = "base-container"

	// Windows limits one environment variable to 32767 characters, including
	// the name, the "=" and the terminating zero.
	mxcMaxConfigLen = 32767 - len(mxcConfigEnv) - 2
)

// MXCNetwork says what a server in MXC can connect to.
type MXCNetwork int

const (
	// MXCNetworkNoLoopback reaches other machines, but not this one.
	MXCNetworkNoLoopback MXCNetwork = iota
	// MXCNetworkHost also connects to and from programs on this machine.
	MXCNetworkHost
	// MXCNetworkNone has no network.
	MXCNetworkNone
)

// MXCSpec describes a server to start in MXC.
type MXCSpec struct {
	// Name and DataDir select the server's own folder. Two mcpproxy programs
	// with their own data directories can have servers of the same name.
	Name    string
	DataDir string
	// Command is the command as cmd.exe reads it.
	Command string
	Env     []string
	// WorkingDir is writable. When it is empty, the server starts in its own
	// folder.
	WorkingDir string
	// Hidden are mcpproxy's own folders and files, which the server must not
	// read.
	Hidden  []string
	Network MXCNetwork
}

// MXCCommand starts a server through wxc-exec.exe.
type MXCCommand struct {
	Path string
	Args []string
	Env  []string
	Dir  string
	// Release lets go of the working directory. Call it once the server has
	// started or failed to start.
	Release func()
}

// mxcReady is the result of the last check of wxc-exec.exe.
var mxcReady atomic.Bool

// MXCReady reports whether MXC could enforce its rules when a server last
// started. It is false before the first start, and it does not run MXC.
func MXCReady() bool { return mxcReady.Load() }

type mxcRequest struct {
	Version     string        `json:"version"`
	Containment string        `json:"containment"`
	Process     mxcProcess    `json:"process"`
	Filesystem  mxcFilesystem `json:"filesystem"`
	Network     mxcNetwork    `json:"network"`
	UI          mxcUI         `json:"ui"`
}

type mxcProcess struct {
	CommandLine string   `json:"commandLine"`
	Cwd         string   `json:"cwd"`
	Env         []string `json:"env"`
}

type mxcFilesystem struct {
	ReadWrite []string `json:"readwritePaths"`
	ReadOnly  []string `json:"readonlyPaths"`
	Denied    []string `json:"deniedPaths"`
}

type mxcNetwork struct {
	Egress  mxcEgress  `json:"egress"`
	Ingress mxcIngress `json:"ingress"`
}

type mxcEgress struct {
	Default string `json:"default"`
}

type mxcIngress struct {
	Default      string `json:"default"`
	HostLoopback string `json:"hostLoopback"`
}

// mxcUI leaves Disable false: PowerShell and Python do not start without it.
type mxcUI struct {
	Disable   bool   `json:"disable"`
	Clipboard string `json:"clipboard"`
	Injection bool   `json:"injection"`
}

// newMXCRequest builds the request. Like the Linux sandbox it leaves reads
// open and limits writes. The rule nearest to a path wins, so the writable and
// hidden folders override the read-only drives.
func newMXCRequest(commandLine, cwd string, env, writable, hidden []string, network MXCNetwork) mxcRequest {
	drives := make([]string, 0, 26)
	for letter := 'A'; letter <= 'Z'; letter++ {
		drives = append(drives, string(letter)+`:\`) // MXC ignores missing drives
	}
	rules := mxcNetwork{
		Egress:  mxcEgress{Default: "allow"},
		Ingress: mxcIngress{Default: "deny", HostLoopback: "deny"},
	}
	switch network {
	case MXCNetworkHost:
		rules.Ingress.HostLoopback = "allow"
	case MXCNetworkNone:
		rules.Egress.Default = "deny"
	case MXCNetworkNoLoopback:
	}
	return mxcRequest{
		Version:     "1.0.0",
		Containment: "processcontainer",
		Process:     mxcProcess{CommandLine: commandLine, Cwd: cwd, Env: env},
		Filesystem:  mxcFilesystem{ReadWrite: writable, ReadOnly: drives, Denied: hidden},
		Network:     rules,
		UI:          mxcUI{Clipboard: "none"},
	}
}

// encode returns the request for MXC_CONFIG_BASE64. It holds the server's
// secrets, and a variable keeps them off the command line and out of files.
func (r mxcRequest) encode() (string, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("encode the MXC request: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	if len(encoded) > mxcMaxConfigLen {
		return "", fmt.Errorf("the command and its environment are too long for MXC (%d characters, the limit is %d); shorten env or args",
			len(encoded), mxcMaxConfigLen)
	}
	return encoded, nil
}

var errMXCOldWindows = errors.New("this version of Windows is too old for MXC. Install the latest Windows 11 updates: " +
	"MXC needs build 26100.9278, 26200.9278, 26300.9550, 28000.2804 or later")

// checkMXCProbe accepts only the tier that enforces every path rule. On other
// tiers MXC can ignore read-only and hidden paths.
func checkMXCProbe(out []byte) error {
	var probe struct {
		Tier string `json:"tier"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		return fmt.Errorf("read the result of wxc-exec.exe --probe: %w", err)
	}
	if probe.Tier != mxcRequiredTier {
		return errMXCOldWindows
	}
	return nil
}

// mxcEnv merges names that differ only in case, because Windows reads one of
// them, and the last one wins. defaults apply to names that env does not set.
func mxcEnv(env, defaults []string) []string {
	index := make(map[string]int, len(env)+len(defaults))
	out := make([]string, 0, len(env)+len(defaults))
	for i, entry := range append(append([]string{}, env...), defaults...) {
		name, _, ok := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		if !ok || name == "" || key == mxcConfigEnv {
			continue
		}
		at, seen := index[key]
		switch {
		case !seen:
			index[key] = len(out)
			out = append(out, entry)
		case i < len(env):
			out[at] = entry
		}
	}
	return out
}

// mxcPlaces are the folders and programs that a server must not be able to
// change, because mcpproxy uses them outside the sandbox.
type mxcPlaces struct {
	home     string
	folders  string // parent of every server's own folder
	hidden   []string
	programs []string // wxc-exec.exe and mcpproxy
}

// checkMXCPaths refuses folders that would let the server change its own
// sandbox. All paths are absolute and free of links. dir is the working_dir
// and can be empty.
func checkMXCPaths(dir string, places mxcPlaces) error {
	for _, program := range places.programs {
		if windowsPathWithin(program, places.folders) {
			return fmt.Errorf("a server could replace %s, because it is in %s; move it", program, places.folders)
		}
	}
	if dir == "" {
		return nil
	}
	if windowsPathWithin(places.home, dir) {
		return fmt.Errorf("working_dir %s holds your home folder; choose a folder for this server only", dir)
	}
	for _, program := range places.programs {
		if windowsPathWithin(program, dir) {
			return fmt.Errorf("the server could replace %s, because it is in working_dir %s; move one of them", program, dir)
		}
	}
	for _, folder := range append([]string{places.folders}, places.hidden...) {
		if windowsPathWithin(folder, dir) || windowsPathWithin(dir, folder) {
			return fmt.Errorf("working_dir %s overlaps mcpproxy's own folder %s; move one of them", dir, folder)
		}
	}
	return nil
}

// windowsPathWithin reports whether path is root or lies below it.
func windowsPathWithin(path, root string) bool {
	path, root = strings.ToLower(path), strings.TrimSuffix(strings.ToLower(root), `\`)
	return path == root || strings.HasPrefix(path, root+`\`)
}

// MXCStartError returns the error of wxc-exec.exe when line is its report that
// it could not start the command. A server can print the same text, so this
// is a hint for the error message and nothing else.
func MXCStartError(line string) string {
	var report struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(line), &report) != nil || report.Error.Code == "" {
		return ""
	}
	return report.Error.Message
}
