package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 145 FR-008: the walk-every-route test. A real daemon with remote mode
// on; every pattern of the main router's inventory (each method, a sample
// path for each subtree pattern, path variants) plus unknown paths is sent as
// a remote request under each FR-005 signal, with valid credentials, over
// real TCP and the Unix socket. Everything outside the PR-1 allow-list (the
// two metadata documents) must answer 404. A route added to the main router
// later is in the inventory and therefore walked; it fails closed because
// the remote router is a separate allow-list.

const walkAPIKey = "test-api-key-e2e"

type remoteDaemon struct {
	t      *testing.T
	env    *TestEnvironment
	port   string
	socket string
}

func newRemoteDaemon(t *testing.T, remoteOn bool) *remoteDaemon {
	t.Helper()
	var sock string
	env := NewTestEnvironmentWithOptions(t, TestEnvironmentOptions{
		Mutate: func(cfg *config.Config, tempDir string) {
			cfg.MCPOAuthEnabled = true
			// The non-loopback peer signal needs a listener on every interface.
			cfg.Listen = strings.Replace(cfg.Listen, "127.0.0.1:", ":", 1)
			if remoteOn {
				cfg.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin}
			}
			if runtime.GOOS != "windows" {
				cfg.EnableSocket = true
				sock = filepath.Join(tempDir, "s.sock")
				cfg.TrayEndpoint = "unix://" + sock
			}
		},
	})
	t.Cleanup(env.Cleanup)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(strings.TrimSuffix(env.proxyAddr, "/mcp"), "http://"))
	require.NoError(t, err)
	return &remoteDaemon{t: t, env: env, port: port, socket: sock}
}

// rawStatus sends one raw HTTP/1.1 request and returns the status code. The
// request text is used verbatim so header names, Host and the request target
// are exactly what the test wrote.
func rawStatus(t *testing.T, network, addr, method, req string) int {
	t.Helper()
	c, err := net.DialTimeout(network, addr, 5*time.Second)
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, err = io.WriteString(c, req)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	require.NoError(t, err, "request:\n%s", req)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	return resp.StatusCode
}

type walkSignal struct {
	name    string
	network string
	addr    string
	host    string
	header  string // extra header line(s), "\r\n"-terminated
	absForm bool
}

func (d *remoteDaemon) signals() []walkSignal {
	loop := "127.0.0.1:" + d.port
	sigs := []walkSignal{
		{name: "public-host", network: "tcp", addr: loop, host: "mcp.example.com"},
		{name: "cf-ray-rewritten-host", network: "tcp", addr: loop, host: "localhost:" + d.port, header: "cf-ray: 8f00\r\n"},
		{name: "xff-lowercase", network: "tcp", addr: loop, host: "127.0.0.1:" + d.port, header: "x-forwarded-for: 203.0.113.9\r\nx-forwarded-proto: https\r\n"},
		{name: "forwarded-empty", network: "tcp", addr: loop, host: "localhost:" + d.port, header: "Forwarded:\r\n"},
		{name: "absolute-form", network: "tcp", addr: loop, host: "localhost:" + d.port, absForm: true},
		{name: "localhost-trailing-dot", network: "tcp", addr: loop, host: "localhost.:" + d.port},
	}
	if ip := nonLoopbackIPv4(); ip != "" {
		sigs = append(sigs, walkSignal{name: "non-loopback-peer", network: "tcp", addr: net.JoinHostPort(ip, d.port), host: "localhost:" + d.port})
	}
	if d.socket != "" {
		sigs = append(sigs,
			walkSignal{name: "socket-cf-ray", network: "unix", addr: d.socket, host: "localhost", header: "CF-Ray: 1\r\n"},
			walkSignal{name: "socket-public-host", network: "unix", addr: d.socket, host: "mcp.example.com"},
		)
	}
	return sigs
}

func nonLoopbackIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	return ""
}

func buildRaw(sig walkSignal, method, target, extra, body string) string {
	t := target
	if sig.absForm {
		t = "http://localhost" + target
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\n", method, t, sig.host)
	b.WriteString(sig.header)
	b.WriteString("X-API-Key: " + walkAPIKey + "\r\nAuthorization: Bearer " + walkAPIKey + "\r\n")
	b.WriteString(extra)
	if body != "" {
		fmt.Fprintf(&b, "Content-Type: application/json\r\nContent-Length: %d\r\n", len(body))
	}
	b.WriteString("Connection: close\r\n\r\n")
	b.WriteString(body)
	return b.String()
}

// samplePaths expands one inventory pattern into concrete paths.
func samplePaths(pattern string) []string {
	if _, p, ok := strings.Cut(pattern, " "); ok {
		pattern = p
	}
	switch {
	case pattern == "/":
		return []string{"/", "/unknown-route", "/ui", "/favicon.ico", "/index.html"}
	case strings.HasSuffix(pattern, "/"):
		return []string{pattern, pattern + "sample", pattern + "a/b"}
	default:
		return []string{pattern}
	}
}

// pathVariants are spellings that a normaliser might fold onto a route.
func pathVariants(p string) []string {
	out := []string{p + "/", "/" + p, strings.Replace(p, "/", "/./", 1), "/x/.." + p, p + "?apikey=" + walkAPIKey, strings.ToUpper(p)}
	if i := strings.LastIndex(p, "/"); i > 0 {
		out = append(out, p[:i]+"%2F"+p[i+1:])
	}
	if len(p) > 1 {
		out = append(out, "/%"+fmt.Sprintf("%02X", p[1])+p[2:])
	}
	return out
}

// walkExpect returns the answers a remote request may get. Everything outside
// the FR-007 allow-list is 404. On the allow-list, the walk sends no valid
// sign-in input (no registration, request or remote token), so each route
// refuses with its own status; the budgeted ones may also answer 429.
func walkExpect(method, target string) []int {
	nf := []int{http.StatusNotFound}
	if !oauthLoginEditionSupported {
		return nf // the server edition serves nothing remote
	}
	path, query, _ := strings.Cut(target, "?")
	limited := func(code int) []int { return []int{code, http.StatusTooManyRequests} }
	switch {
	case method == http.MethodGet && target == remoteASMetadataPath,
		method == http.MethodGet && target == remoteResourceMetadataPath+"sample":
		return []int{http.StatusOK}
	case method == http.MethodGet && path == remoteAuthorizePath:
		return limited(http.StatusBadRequest) // unknown client_id: error page, no redirect
	case method == http.MethodGet && path == remoteWaitPath:
		if query == "" {
			return []int{http.StatusNotFound}
		}
		return limited(http.StatusNotFound)
	case method == http.MethodPost && target == remoteRegisterPath:
		return limited(http.StatusBadRequest) // no allow-listed redirect URI
	case method == http.MethodPost && target == remoteTokenPath:
		return limited(http.StatusBadRequest) // not a form body
	case (method == http.MethodGet || method == http.MethodPost || method == http.MethodDelete) &&
		strings.HasPrefix(target, remoteMCPPrefix) && auth.ValidClientID(strings.TrimPrefix(target, remoteMCPPrefix)):
		return []int{http.StatusUnauthorized} // the API key is not a remote token
	}
	return nf
}

var walkUnknown = []string{"/api", "/api/v2/x", "/oauth", "/oauth/", "/oauth/x", "/.well-known/", "/.well-known/openid-configuration",
	"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/mcp/oauth/chatgpt/x", "/mcp/s/github", "/mcp/p/default",
	"/debug/pprof/heap", "/swagger/index.html", "/readyz", "/livez", "/ready", "/health", "/v1/tool_code", "/events?apikey=" + walkAPIKey}

const walkInitBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"walk","version":"1"}}}`

func (d *remoteDaemon) walk(t *testing.T, full bool) {
	patterns := d.env.proxyServer.routes.Patterns()
	require.NotEmpty(t, patterns, "the route inventory is empty: routes are registered outside it")
	var paths []string
	for _, p := range patterns {
		paths = append(paths, samplePaths(p)...)
	}
	paths = append(paths, walkUnknown...)
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead, http.MethodOptions}
	extras := []string{"", "X-HTTP-Method-Override: POST\r\n", "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n", "Accept: text/event-stream\r\n"}
	sigs := d.signals()
	if !full {
		methods = []string{http.MethodGet, http.MethodPost}
		extras = []string{""}
		sigs = sigs[:2]
	}
	fails, sent := 0, 0
	defer func() { t.Logf("walked %d remote requests over %d patterns", sent, len(patterns)) }()
	check := func(sig walkSignal, method, target, extra string) {
		if fails >= 30 {
			return // a leak makes every request slow; stop after enough evidence
		}
		body := ""
		if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
			body = walkInitBody
		}
		sent++
		want := walkExpect(method, target)
		if sig.absForm {
			want = []int{http.StatusNotFound}
		}
		got := rawStatus(t, sig.network, sig.addr, method, buildRaw(sig, method, target, extra, body))
		if !slices.Contains(want, got) {
			fails++
			t.Errorf("%s %s %s (%q): got %d want %v", sig.name, method, target, strings.TrimSpace(extra), got, want)
		}
	}
	for _, sig := range sigs {
		for _, p := range paths {
			for _, m := range methods {
				for _, ex := range extras {
					check(sig, m, p, ex)
				}
			}
		}
	}
	// Path variants and both OPTIONS forms with the header signal.
	sig := sigs[1]
	for _, p := range paths {
		if !full && len(p) > 0 {
			break
		}
		for _, v := range pathVariants(p) {
			check(sig, http.MethodGet, v, "")
			check(sig, http.MethodPost, v, "")
		}
	}
	check(sig, http.MethodOptions, "*", "")
	check(sigs[0], http.MethodOptions, "*", "")
}

func TestRemoteWalk_EveryRouteIsClosedToRemote(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a daemon")
	}
	d := newRemoteDaemon(t, true)
	d.walk(t, true)

	// Local requests are untouched while remote mode is on.
	local := walkSignal{name: "local", network: "tcp", addr: "127.0.0.1:" + d.port, host: "127.0.0.1:" + d.port}
	require.Equal(t, http.StatusOK, rawStatus(t, "tcp", local.addr, http.MethodGet, buildRaw(local, http.MethodGet, "/api/v1/status", "", "")))
	if d.socket != "" {
		sock := walkSignal{name: "socket", network: "unix", addr: d.socket, host: "localhost"}
		require.Equal(t, http.StatusOK, rawStatus(t, "unix", d.socket, http.MethodGet, buildRaw(sock, http.MethodGet, "/api/v1/status", "", "")))
	}
	// A remote credential on a local request is refused before the chain.
	require.Equal(t, http.StatusUnauthorized, rawStatus(t, "tcp", local.addr, http.MethodPost,
		"POST /mcp HTTP/1.1\r\nHost: 127.0.0.1:"+d.port+"\r\nAuthorization: Bearer mcp_rat_x\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}"))
}

// FR-008 (2): the walk repeats under each configuration that could open a
// route to a caller; none may change the answer for a remote request.
func TestRemoteWalk_ConfigurationMatrix(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a daemon")
	}
	d := newRemoteDaemon(t, true)
	base := *d.env.proxyServer.runtime.Config()
	variants := map[string]func(c *config.Config){
		"require_mcp_auth_false": func(c *config.Config) { c.RequireMCPAuth = false },
		"require_mcp_auth_true":  func(c *config.Config) { c.RequireMCPAuth = true },
		"anonymous_profile": func(c *config.Config) {
			c.Profiles = enforcementMatrixProfiles()
			c.AnonymousProfile = "work-readonly"
		},
		"trusted_hosts_star":   func(c *config.Config) { c.TrustedHosts = []string{"*"} },
		"trusted_proxies":      func(c *config.Config) { c.TrustedProxies = []string{"127.0.0.0/8", "0.0.0.0/0", "::/0"} },
		"routing_direct":       func(c *config.Config) { c.RoutingMode = config.RoutingModeDirect },
		"routing_code_exec":    func(c *config.Config) { c.RoutingMode = config.RoutingModeCodeExecution },
		"routing_retrieve":     func(c *config.Config) { c.RoutingMode = config.RoutingModeRetrieveTools },
		"enable_skills":        func(c *config.Config) { c.EnableSkills = true },
		"web_ui_on":            func(c *config.Config) { ff := config.DefaultFeatureFlags(); ff.EnableWebUI = true; c.Features = &ff }, //nolint:staticcheck // SA1019: the only Web UI switch the config has
		"mcp_reject_query_key": func(c *config.Config) { c.MCPRejectQueryAPIKey = true },
	}
	for name, mut := range variants {
		t.Run(name, func(t *testing.T) {
			c := base
			mut(&c)
			d.env.proxyServer.runtime.UpdateConfig(&c, "")
			d.walk(t, false)
		})
	}
}

// FR-003 / FR-025a on a real daemon: never used -> previous answers (a
// forwarded request reaches the local chain); switched on then off -> 404 on
// every path for remote requests; reset -> previous answers again.
func TestRemoteWalk_NeverUsedOffAfterUseAndReset(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a daemon")
	}
	d := newRemoteDaemon(t, false)
	addr := "127.0.0.1:" + d.port
	fwd := walkSignal{name: "fwd", network: "tcp", addr: addr, host: "127.0.0.1:" + d.port, header: "X-Forwarded-For: 1.2.3.4\r\nCF-Ray: 1\r\n"}
	statusReq := buildRaw(fwd, http.MethodGet, "/api/v1/status", "", "")
	require.Equal(t, http.StatusOK, rawStatus(t, "tcp", addr, http.MethodGet, statusReq), "never used: forwarded requests are answered as before")
	require.False(t, d.env.proxyServer.RemoteOAuthMarkerPresent())
	sm := d.env.proxyServer.runtime.StorageManager()
	mk, err := sm.RemoteOAuthMarker()
	require.NoError(t, err)
	require.Nil(t, mk, "nothing is written while remote mode is never used")

	on := *d.env.proxyServer.runtime.Config()
	on.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin}
	d.env.proxyServer.runtime.UpdateConfig(&on, "")
	require.Equal(t, http.StatusNotFound, rawStatus(t, "tcp", addr, http.MethodGet, statusReq))
	mk, err = sm.RemoteOAuthMarker()
	require.NoError(t, err)
	require.NotNil(t, mk, "the marker is written when remote mode is switched on")

	off := on
	off.RemoteOAuth = nil
	d.env.proxyServer.runtime.UpdateConfig(&off, "")
	require.Equal(t, http.StatusNotFound, rawStatus(t, "tcp", addr, http.MethodGet, statusReq), "off after use: still refused")
	require.Equal(t, http.StatusNotFound, rawStatus(t, "tcp", addr, http.MethodGet, buildRaw(fwd, http.MethodGet, remoteASMetadataPath, "", "")))

	// Reset is refused while on, allowed while off.
	d.env.proxyServer.runtime.UpdateConfig(&on, "")
	_, err = d.env.proxyServer.ResetRemoteOAuth(context.Background())
	require.ErrorIs(t, err, errRemoteModeOn)
	d.env.proxyServer.runtime.UpdateConfig(&off, "")
	_, err = d.env.proxyServer.ResetRemoteOAuth(context.Background())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rawStatus(t, "tcp", addr, http.MethodGet, statusReq), "after reset: previous answers")
	mk, err = sm.RemoteOAuthMarker()
	require.NoError(t, err)
	require.Nil(t, mk)
}
