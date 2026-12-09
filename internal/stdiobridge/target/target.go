// Package target resolves where `mcpproxy stdio` finds the core (Spec 141
// FR-002/FR-003). It is read-only: it reads at most one config file, decodes
// only the endpoint fields, and never creates a file or directory, opens
// config.db or reads the API key.
package target

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/tailscale/hujson"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/socket"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stdiobridge"
)

const (
	configFileName  = "mcp_config.json"
	defaultDataDir  = ".mcpproxy"
	defaultListen   = "127.0.0.1:8080"
	maxConfigBytes  = 1 << 20
	envTrayEndpoint = "MCPPROXY_TRAY_ENDPOINT"
	envListen       = "MCPPROXY_LISTEN"
	envTLSEnabled   = "MCPPROXY_TLS_ENABLED"
	envDataDir      = "MCPPROXY_DATA_DIR"
	envDataLegacy   = "MCPPROXY_DATA"
)

// Error is a resolution error; the command exits 4 with its message, which
// never echoes a URL or the credential.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func errorf(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }

// Input is everything the resolver may consult.
type Input struct {
	URL           string // --url
	URLFlag       bool   // --url was given (an empty value is an error)
	ConfigPath    string // --config
	ConfigFlag    bool   // --config was given
	DataDir       string // --data-dir, else MCPPROXY_DATA_DIR
	DataDirFlag   bool   // --data-dir was given
	System        bool   // --system
	SystemConfig  string // packaged config path
	SystemDataDir string // packaged data dir
	Path          string // MCP path: /mcp, /mcp/s/<x>, /mcp/p/<x>, /mcp/<mode>
	TCPFallback   bool   // --tcp-fallback
	HasCredential bool
	// PackagedService reports a detected packaged Linux service.
	PackagedService bool
	// LegacyConfig returns the path of a legacy config (cwd or
	// ~/.mcpproxy), or "".
	LegacyConfig func() string
	Getenv       func(string) string
	Cwd          string
	Home         string
	GOOS         string
}

// Target is the resolved list of candidates.
type Target struct {
	Exclusive bool
	// RawExplicit is the explicit URL or tray endpoint exactly as given,
	// checked for the credential before any rebuilding.
	RawExplicit string
	Candidates  []stdiobridge.Candidate
	// Warnings are printed once on stderr.
	Warnings []string
	// NotRunningHint is added to the not-running message (FR-008).
	NotRunningHint string
}

type decodedConfig struct {
	Listen       *string `json:"listen"`
	TrayEndpoint string  `json:"tray_endpoint"`
	DataDir      string  `json:"data_dir"`
	EnableSocket *bool   `json:"enable_socket"`
	TLS          *struct {
		Enabled bool `json:"enabled"`
	} `json:"tls"`
}

// Resolve applies FR-002/FR-003.
func Resolve(in Input) (*Target, error) {
	if in.Getenv == nil {
		in.Getenv = os.Getenv
	}
	if in.GOOS == "" {
		in.GOOS = runtime.GOOS
	}
	if in.Path == "" {
		in.Path = "/mcp"
	}
	// Exclusive targets are selected before any implicit setting is read.
	if in.URLFlag && strings.TrimSpace(in.URL) == "" {
		return nil, errorf("--url is empty")
	}
	if in.URL != "" {
		if in.ConfigFlag || in.DataDirFlag {
			return nil, errorf("--url names the core; drop --config/--data-dir")
		}
		if err := ValidateExplicitURL(in.URL); err != nil {
			return nil, err
		}
		return &Target{Exclusive: true, RawExplicit: in.URL, Candidates: []stdiobridge.Candidate{{Kind: stdiobridge.KindExplicit, URL: in.URL}}}, nil
	}
	env := in.Getenv(envTrayEndpoint) // not trimmed: the core uses the value as given
	if IsHTTPEndpoint(env) {
		if err := ValidateExplicitURL(env); err != nil {
			return nil, err
		}
		u, _ := url.Parse(env)
		// in.Path is already escaped: join it to the escaped base path.
		joinedEsc := strings.TrimRight(u.EscapedPath(), "/") + in.Path
		joined, err := url.PathUnescape(joinedEsc)
		if err != nil {
			return nil, errorf("cannot build the MCP URL from MCPPROXY_TRAY_ENDPOINT")
		}
		u.Path, u.RawPath = joined, joinedEsc
		return &Target{Exclusive: true, RawExplicit: env, Candidates: []stdiobridge.Candidate{{Kind: stdiobridge.KindExplicit, URL: u.String()}}}, nil
	}

	// Implicit discovery needs the home directory: without it the default
	// paths would silently become relative to the working directory.
	if !in.System && !filepath.IsAbs(in.Home) {
		if !in.ConfigFlag && in.DataDir == "" {
			return nil, errNoHome
		}
		in.Home = ""
	}
	cfgPath, dataDir, explicitCfg, err := selectConfig(in)
	if err != nil {
		return nil, err
	}
	var dc decodedConfig
	if cfgPath != "" {
		raw, found, err := ReadBounded(cfgPath, maxConfigBytes)
		switch {
		case err != nil:
			return nil, errorf("cannot read the config %s: %s", quotePath(cfgPath), describe(err))
		case !found && explicitCfg:
			return nil, errorf("the config %s does not exist", quotePath(cfgPath))
		case found:
			// The config may be JSONC (comments, trailing commas); text hujson
			// cannot parse falls through to encoding/json for its error.
			if std, serr := hujson.Standardize(raw); serr == nil {
				raw = std
			}
			if err := json.Unmarshal(raw, &dc); err != nil {
				return nil, errorf("the config %s is not valid JSON", quotePath(cfgPath))
			}
		}
	}

	// Data dir: --data-dir / MCPPROXY_DATA_DIR win over the config's.
	if dataDir == "" {
		legacy := strings.TrimSpace(in.Getenv(envDataLegacy))
		switch {
		case dc.DataDir != "" && strings.Contains(dc.DataDir, "${"):
			// Only --data-dir / MCPPROXY_DATA_DIR override a reference (FR-002).
			return nil, errorf("the config's data_dir is a reference the bridge does not resolve; pass --data-dir or --url")
		case legacy != "":
			dataDir = absAgainst(legacy, in.Cwd) // "~" is not expanded, as in the core
			if !filepath.IsAbs(dataDir) {
				return nil, errNoCwd
			}
		case dc.DataDir != "":
			// The core does not expand "~" in the config's data_dir: for it
			// "~/state" is relative, so it is refused like any relative path.
			if !filepath.IsAbs(dc.DataDir) {
				return nil, errorf("the config's data_dir must be an absolute path; pass --data-dir or --url")
			}
			dataDir = dc.DataDir
		default:
			if in.Home == "" {
				if env == "" && dc.TrayEndpoint == "" {
					return nil, errNoHome
				}
				break // the named IPC endpoint needs no data dir
			}
			dataDir = filepath.Join(in.Home, defaultDataDir)
		}
	}

	listen := defaultListen
	if dc.Listen != nil && *dc.Listen != "" { // the core applies the default to an empty listen
		listen = *dc.Listen
	}
	if v := in.Getenv(envListen); v != "" {
		listen = v
	}
	tlsEnabled := dc.TLS != nil && dc.TLS.Enabled
	if v := in.Getenv(envTLSEnabled); v != "" {
		tlsEnabled = v == "true" || v == "1"
	}
	socketDisabled := dc.EnableSocket != nil && !*dc.EnableSocket

	// IPC endpoint: env unix:// / npipe://, else the config's tray_endpoint,
	// else the data dir's socket / pipe.
	ipc := ""
	switch {
	case env != "":
		if err := validateIPC(env, in.GOOS); err != nil {
			return nil, err
		}
		ipc = env
	case dc.TrayEndpoint != "":
		if err := validateIPC(dc.TrayEndpoint, in.GOOS); err != nil {
			return nil, err
		}
		ipc = dc.TrayEndpoint
	default:
		ipc = socket.GetDefaultSocketPath(dataDir)
	}

	t := &Target{}
	t.Candidates = append(t.Candidates, stdiobridge.Candidate{Kind: stdiobridge.KindIPC, IPC: ipc, URL: "http://localhost" + in.Path})

	// Discovered TCP (b): opt-in, only when no same-user IPC endpoint exists.
	tcpEligible := socketDisabled || in.PackagedService
	switch {
	case !tcpEligible:
		if _, ok := listenURL(listen, tlsEnabled); !ok {
			// Only the socket is tried; a LAN listener is reachable only
			// when named (FR-003).
			t.NotRunningHint = "the configured listen address is not loopback; use --url to name the core"
		}
	case !in.TCPFallback:
		t.NotRunningHint = "MCPProxy's socket is disabled or owned by the service; pass --tcp-fallback to try its listen address, or --url"
	case in.HasCredential:
		t.Warnings = append(t.Warnings, "mcpproxy stdio: --tcp-fallback is ignored with a credential: a loopback port does not prove who listens on it")
		t.NotRunningHint = "--url sends the credential to a TCP address you name"
	default:
		u, ok := listenURL(listen, tlsEnabled)
		if !ok {
			t.NotRunningHint = "the configured listen address is not loopback; use --url to name the core"
			break
		}
		t.Candidates = append(t.Candidates, stdiobridge.Candidate{Kind: stdiobridge.KindDiscoveredTCP, URL: u + in.Path})
	}
	return t, nil
}

// selectConfig picks the config file and the data dir override (FR-002).
func selectConfig(in Input) (cfgPath, dataDir string, explicit bool, err error) {
	if in.System {
		return in.SystemConfig, in.SystemDataDir, true, nil
	}
	if in.DataDirFlag && strings.TrimSpace(in.DataDir) == "" {
		// An explicitly empty --data-dir is refused, never taken as unset.
		return "", "", false, errorf("the data dir is empty")
	}
	if in.DataDir != "" {
		if strings.Contains(in.DataDir, "${") {
			return "", "", false, errorf("the data dir must be a path, not a reference")
		}
		// Relative to the working directory (FR-002); "~" is not expanded,
		// as the core does not expand it either.
		dataDir = absAgainst(in.DataDir, in.Cwd)
		if !filepath.IsAbs(dataDir) {
			return "", "", false, errNoCwd
		}
	}
	if in.ConfigFlag {
		// An explicitly empty --config is refused, never taken as "no
		// config" (e.g. when the working directory is unknown).
		if strings.TrimSpace(in.ConfigPath) == "" {
			return "", "", false, errorf("the config path is empty")
		}
		// Not cleaned: the OS resolves ".." after symlinks, as serve's own
		// read of the path does.
		p := rawAgainst(in.ConfigPath, in.Cwd) // "~" is not expanded, as in the core
		if !filepath.IsAbs(p) {
			return "", "", false, errNoCwd
		}
		return p, dataDir, true, nil
	}
	if dataDir != "" {
		p := filepath.Join(dataDir, configFileName)
		_, statErr := os.Stat(p)
		switch {
		case statErr == nil:
			return p, dataDir, true, nil
		case errors.Is(statErr, fs.ErrNotExist):
			if _, lerr := os.Lstat(p); lerr == nil {
				// A dangling symlink is a config that cannot be read, not an
				// absent one.
				return "", "", false, errorf("cannot read the config %s: it is a symlink to a missing file", quotePath(p))
			}
			if in.LegacyConfig != nil {
				if legacy := in.LegacyConfig(); legacy != "" {
					return "", "", false, errorf("%s does not exist but the legacy config %s does; pass --config to choose one", quotePath(p), quotePath(legacy))
				}
			}
			return "", dataDir, false, nil
		default:
			return "", "", false, errorf("cannot read the config %s: %s", quotePath(p), describe(statErr))
		}
	}
	return filepath.Join(in.Home, defaultDataDir, configFileName), "", false, nil
}

// ReadBounded reads a regular file through a bound without blocking on a
// FIFO (FR-002a, FR-004). found is false when the file does not exist.
func ReadBounded(path string, limit int) (data []byte, found bool, err error) {
	f, err := openNoBlock(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(path); lerr == nil {
			// A dangling symlink is a file that cannot be read, not an
			// absent one (e.g. a config on an unmounted volume).
			return nil, true, errorf("it is a symlink to a missing file")
		}
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, true, err
	}
	if !st.Mode().IsRegular() {
		return nil, true, errors.New("not a regular file")
	}
	data, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, true, err
	}
	if len(data) > limit {
		return nil, true, fmt.Errorf("larger than %d bytes", limit)
	}
	return data, true, nil
}

func describe(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return "does not exist"
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// quotePath escapes control characters so a path cannot add lines.
func quotePath(p string) string {
	q := strconv.Quote(p)
	return q[1 : len(q)-1]
}

var errNoHome = errorf("cannot determine the home directory; pass --config, --data-dir or --url")

// IsHTTPEndpoint reports whether a MCPPROXY_TRAY_ENDPOINT value names an
// http(s) URL (an exclusive target); the scheme is case-insensitive.
func IsHTTPEndpoint(env string) bool {
	return hasPrefixFold(env, "http://") || hasPrefixFold(env, "https://")
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// HomeRelative reports whether p needs the home directory: "~", "~/…" and,
// on Windows only, "~\…" (a backslash is a file-name character on Unix).
func HomeRelative(p string) bool {
	return p == "~" || strings.HasPrefix(p, "~/") || (filepath.Separator == '\\' && strings.HasPrefix(p, `~\`))
}

// TrimSeparators removes trailing path separators of this platform only: a
// backslash is an ordinary file-name character on Unix.
func TrimSeparators(p string) string {
	if filepath.Separator == '\\' {
		return strings.TrimRight(p, `/\`)
	}
	return strings.TrimRight(p, "/")
}

// errNoCwd refuses a relative path when the working directory is unknown:
// it is never used relative to wherever the process happens to be.
var errNoCwd = errorf("cannot resolve a relative path: the working directory is unknown; pass an absolute path or --url")

func absAgainst(p, cwd string) string {
	if !filepath.IsAbs(p) && cwd != "" {
		// Cleaned lexically like the core's filepath.Join, but against the
		// physical working directory: the OS resolves the core's relative
		// path from there, not from a symlinked $PWD.
		if r, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = r
		}
	}
	return filepath.Clean(rawAgainst(p, cwd))
}

// rawAgainst makes p absolute without lexical cleaning.
func rawAgainst(p, cwd string) string {
	if filepath.IsAbs(p) || cwd == "" {
		return p
	}
	if vol := filepath.VolumeName(p); filepath.Separator == '\\' && vol != "" {
		// A drive-relative Windows path ("C:state"): relative to the
		// working directory when it is on that drive, otherwise to the
		// drive's own working directory, which only the OS knows.
		if strings.EqualFold(vol, filepath.VolumeName(cwd)) {
			return strings.TrimRight(cwd, string(filepath.Separator)) + string(filepath.Separator) + p[len(vol):]
		}
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
		return p
	}
	if filepath.Separator == '\\' && (strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/")) {
		// A drive-root-relative Windows path: rooted on the working
		// directory's drive, not under the working directory.
		return filepath.VolumeName(cwd) + p
	}
	return strings.TrimRight(cwd, string(filepath.Separator)) + string(filepath.Separator) + p
}

// validateIPC accepts only the platform's IPC form (FR-003).
func validateIPC(ep, goos string) error {
	if goos == "windows" {
		if !strings.HasPrefix(ep, "npipe://") || len(ep) == len("npipe://") {
			return errorf("the tray endpoint must be an npipe:// address on Windows; use --url for a TCP core")
		}
		return nil
	}
	if !strings.HasPrefix(ep, "unix://") {
		return errorf("the tray endpoint must be a unix:// address; use --url for a TCP core")
	}
	// A POSIX socket path: judged by POSIX rules whatever the host.
	if p := strings.TrimPrefix(ep, "unix://"); !path.IsAbs(p) {
		return errorf("the unix:// tray endpoint must be an absolute path (or use --url)")
	}
	return nil
}

// listenURL maps a listen address to a loopback URL (tcpFallbackEndpoint's
// rule); ok is false for a non-loopback host.
func listenURL(listen string, tlsEnabled bool) (string, bool) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", false
	}
	if len(port) > 1 && port[0] == '+' && port[1] >= '0' && port[1] <= '9' {
		port = port[1:] // Go's listeners accept a signed positive port
	}
	n, perr := strconv.ParseUint(port, 10, 16)
	if perr != nil {
		// A service name ("http") listens on its number; resolved from the
		// local services database only.
		if !serviceName(port) {
			return "", false
		}
		p, lerr := net.LookupPort("tcp", port)
		if lerr != nil {
			return "", false
		}
		n = uint64(p)
	}
	if n < 1 || n > 65535 {
		return "", false
	}
	port = strconv.FormatUint(n, 10) // "08080" listens on 8080
	if i := strings.IndexByte(host, '%'); i >= 0 {
		// A zoned address ("::1%lo"): loopback needs no zone to be dialed.
		if ip := net.ParseIP(host[:i]); ip != nil && ip.IsLoopback() {
			host = host[:i]
		}
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1" // every spelling of a wildcard listener
	}
	if !isLoopbackHost(host) {
		return "", false
	}
	scheme := "http"
	if tlsEnabled {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
}

// serviceName reports whether port can be a service name: letters, digits
// and hyphens with at least one letter (e.g. "http", "3com-amp3"); the
// local services database decides whether it exists.
func serviceName(port string) bool {
	hasLetter := false
	for _, r := range port {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasLetter = true
		case (r >= '0' && r <= '9') || r == '-':
		default:
			return false
		}
	}
	return hasLetter
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ValidateExplicitURL checks an explicit target (FR-005b): http(s) with a
// host, no userinfo, no apikey query. The message never echoes the URL.
func ValidateExplicitURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errorf("the target URL must be an http:// or https:// URL with a host")
	}
	if u.User != nil {
		return errorf("the target URL must not contain user info; use --key or --key-file")
	}
	if strings.Contains(u.Host, "%") {
		// An IPv6 zone is stripped from the Host header net/http sends,
		// so no check would see the header's final form.
		return errorf("the target host must not carry an IPv6 zone")
	}
	for _, r := range u.Hostname() {
		if r >= 0x80 {
			// net/http would send the punycode form, which no check sees.
			return errorf("the target host must be ASCII; write an internationalised name in its xn-- form")
		}
	}
	for _, r := range u.RawQuery {
		if r <= 0x20 || r >= 0x7f {
			// Go sends the query as written: a space or control would break
			// the request target.
			return errorf("the target URL's query must be percent-encoded")
		}
	}
	// Scan the raw query: url.Query drops malformed pairs, which would let
	// an apikey parameter through.
	for _, pair := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		name, _, _ := strings.Cut(pair, "=")
		if dec, err := url.QueryUnescape(name); err == nil {
			name = dec
		}
		if strings.EqualFold(strings.TrimSpace(name), "apikey") {
			return errorf("the target URL must not carry an apikey parameter; use --key or --key-file")
		}
	}
	return nil
}

// URLContains reports whether the credential occurs in a URL, raw or in any
// percent-decoded component (FR-005b).
func URLContains(raw, cred string) bool {
	if cred == "" {
		return false
	}
	if strings.Contains(raw, cred) {
		return true
	}
	if dec, err := url.PathUnescape(raw); err == nil && strings.Contains(dec, cred) {
		return true
	}
	if dec, err := url.QueryUnescape(raw); err == nil && strings.Contains(dec, cred) {
		return true
	}
	// A malformed escape elsewhere must not disable decoding: decode every
	// valid %XX leniently, and each query pair on its own.
	if strings.Contains(lenientUnescape(raw), cred) || strings.Contains(lenientUnescape(strings.ReplaceAll(raw, "+", " ")), cred) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	// The forms net/http actually serialises (escaping can build the
	// credential, e.g. a space becoming %20).
	parts := []string{u.Host, u.Path, u.Fragment, u.Hostname(), u.String(), u.RequestURI(), u.EscapedPath(), u.RawQuery}
	for k, vs := range u.Query() {
		parts = append(parts, k)
		parts = append(parts, vs...)
	}
	for _, p := range parts {
		if strings.Contains(p, cred) {
			return true
		}
	}
	return false
}

// lenientUnescape decodes every valid %XX and keeps anything else as is.
func lenientUnescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			b.WriteByte(byte(v))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// IsLoopbackURL reports whether an http URL's host is loopback.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return isLoopbackHost(u.Hostname())
}
