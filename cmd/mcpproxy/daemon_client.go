package main

// Shared daemon detection for CLI commands (v0.51.0-rc.1 QA finding CLI-SOCKET).
//
// Historically every CLI command detected a running daemon with a bare stat()
// on the Unix-socket path. When the daemon could not bind its socket (macOS
// 104-byte sun_path limit, enable_socket:false) it keeps serving over TCP,
// but the stat-only check reported "daemon not running" and commands silently
// fell back to standalone/config-only mode. daemonEndpoint adds a TCP
// fallback: socket first (unchanged semantics), then the config's listen
// address probed with the config's API key.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/socket"

	"go.uber.org/zap"
)

// daemonProbeTimeout caps the HTTP probe used to verify a TCP endpoint.
// On localhost a dead port fails in <1ms (connection refused), so commands
// stay fast when no daemon is running.
const daemonProbeTimeout = 2 * time.Second

// resolveAPIKey returns the API key the daemon would accept, mirroring
// Config.EnsureAPIKey precedence (MCPPROXY_API_KEY_FILE or MCPPROXY_API_KEY,
// which may not both be set, then the config file) WITHOUT ever generating
// a new key — a fabricated key cannot match a running daemon's.
func resolveAPIKey(cfg *config.Config) string {
	key, _ := resolveAPIKeySource(cfg)
	return key
}

// resolveAPIKeySource also names where the key came from, for messages.
func resolveAPIKeySource(cfg *config.Config) (key, source string) {
	envKey, err := config.ResolveEnvAPIKey()
	if err != nil {
		// Both variables are set, or MCPPROXY_API_KEY_FILE names a file that
		// cannot be used. Do not fall back to another key (it would be the
		// wrong one, or none): say so and let the command take its no-daemon
		// path. The error text never contains a key.
		fmt.Fprintf(os.Stderr, "Warning: %v; not using any API key\n", err)
		return "", noAPIKey
	}
	if envKey.Set && envKey.Key != "" {
		if envKey.FromFile {
			return envKey.Key, config.EnvAPIKeyFile
		}
		return envKey.Key, config.EnvAPIKey
	}
	if cfg != nil && cfg.APIKey != "" {
		return cfg.APIKey, "api_key in the configuration file"
	}
	return "", noAPIKey
}

const noAPIKey = "no API key"

// tcpFallbackEndpoint converts a config listen address into a dialable
// http:// URL. Wildcard hosts ("", "0.0.0.0", "::") are normalized to
// loopback; other hosts come from the user's own config and are kept
// verbatim. ok=false when the address cannot be parsed.
func tcpFallbackEndpoint(listen string) (endpoint string, ok bool) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return "", false
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port), true
}

// probeDaemon verifies a daemon is answering at endpoint by hitting
// GET /api/v1/status with the given API key.
func probeDaemon(endpoint, apiKey string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), daemonProbeTimeout)
	defer cancel()
	return cliclient.NewClientWithAPIKey(endpoint, apiKey, nil).Ping(ctx) == nil
}

// daemonState is what a probe found.
type daemonState int

const (
	// daemonAbsent: nothing answers, or something that is not MCPProxy.
	daemonAbsent daemonState = iota
	daemonReachable
	// daemonUnauthorized: a daemon runs and refused the credential.
	daemonUnauthorized
	// daemonFailing: a daemon runs and answered with another error.
	daemonFailing
)

func probeDaemonState(endpoint, apiKey string) daemonState {
	ctx, cancel := context.WithTimeout(context.Background(), daemonProbeTimeout)
	defer cancel()
	status, isDaemon, err := cliclient.NewClientWithAPIKey(endpoint, apiKey, nil).Probe(ctx)
	switch {
	case err != nil:
		return daemonAbsent
	case !isDaemon:
		return daemonAbsent
	case status == http.StatusOK:
		return daemonReachable
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return daemonUnauthorized
	default:
		return daemonFailing
	}
}

// daemonEndpoint resolves how to reach a running daemon.
// Order:
//  1. explicit http(s) MCPPROXY_TRAY_ENDPOINT (probed with the API key);
//  2. unix socket / named pipe — stat-only, preserves existing semantics;
//     socket connections bypass API-key auth so apiKey is "";
//  3. TCP fallback: cfg.Listen + API key (MCPPROXY_API_KEY env overrides
//     cfg.APIKey), verified by a short GET /api/v1/status probe. No key ⇒
//     no TCP attempt (the REST API always requires a key over TCP).
//
// ok=false means no daemon is reachable and the caller should use its
// standalone/config-only path (or error out for daemon-only commands).
func daemonEndpoint(cfg *config.Config) (endpoint, apiKey string, ok bool) {
	d := discoverDaemon(cfg, func(endpoint, apiKey string) daemonState {
		if apiKey == "" && endpoint != os.Getenv("MCPPROXY_TRAY_ENDPOINT") {
			return daemonAbsent // REST over TCP always requires a key
		}
		if probeDaemon(endpoint, apiKey) {
			return daemonReachable
		}
		return daemonAbsent
	})
	if d.state != daemonReachable {
		return "", "", false
	}
	return d.endpoint, d.apiKey, true
}

// daemonDiscovery is where a daemon was looked for last, and what was there.
type daemonDiscovery struct {
	state     daemonState
	endpoint  string
	apiKey    string
	keySource string // where the credential came from
}

// discoverDaemon is daemonEndpoint for the commands that tell a daemon that
// refused them from no daemon at all (Spec 104 FR-022), given probeDaemonState.
func discoverDaemon(cfg *config.Config, probe func(endpoint, apiKey string) daemonState) daemonDiscovery {
	if env := os.Getenv("MCPPROXY_TRAY_ENDPOINT"); strings.HasPrefix(env, "http://") || strings.HasPrefix(env, "https://") {
		key, source := resolveAPIKeySource(cfg)
		return daemonDiscovery{probe(env, key), env, key, source}
	}

	var dataDir string
	if cfg != nil {
		dataDir = cfg.DataDir
	}
	socketPath := socket.DetectSocketPath(dataDir)
	if socket.IsSocketAvailable(socketPath) {
		// Under --system the socket belongs to the mcpproxy user and refuses
		// any other uid (root included), so its presence proves nothing:
		// use it only when it answers, else fall through to HTTP.
		if !systemMode || probeDaemon(socketPath, "") {
			return daemonDiscovery{state: daemonReachable, endpoint: socketPath}
		}
	}

	key, source := resolveAPIKeySource(cfg)
	if cfg == nil {
		return daemonDiscovery{}
	}
	tcpEndpoint, valid := tcpFallbackEndpoint(cfg.Listen)
	if !valid {
		return daemonDiscovery{}
	}
	return daemonDiscovery{probe(tcpEndpoint, key), tcpEndpoint, key, source}
}

// newDaemonClient returns a client connected to the running daemon, or
// ok=false when no daemon is reachable (caller falls back to standalone mode).
func newDaemonClient(cfg *config.Config, logger *zap.SugaredLogger) (client *cliclient.Client, ok bool) {
	endpoint, apiKey, ok := daemonEndpoint(cfg)
	if !ok {
		return nil, false
	}
	return cliclient.NewClientWithAPIKey(endpoint, apiKey, logger), true
}
