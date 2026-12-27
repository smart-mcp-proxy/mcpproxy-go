package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpstreamAddConfigModeQuarantineFollowsTrustMode: `upstream add` must land
// in the same state with and without a running daemon. The REST path derives the
// add-time quarantine default from the trust tier
// (Config.QuarantineDefaultForServer — auto is admitted unquarantined); the
// no-daemon config path hardcoded quarantined=true, so the identical command
// produced a different server depending on whether the daemon happened to be up.
func TestUpstreamAddConfigModeQuarantineFollowsTrustMode(t *testing.T) {
	addServer := func(t *testing.T, trustMode string, explicit *bool) *config.ServerConfig {
		t.Helper()
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		req := &cliclient.AddServerRequest{
			Name:        "srv",
			URL:         "https://example.com/mcp",
			Protocol:    "streamable-http",
			TrustMode:   trustMode,
			Quarantined: explicit,
		}
		added, err := runUpstreamAddConfigMode(req, cfg)
		require.NoError(t, err)
		require.True(t, added)
		require.Len(t, cfg.Servers, 1)
		return cfg.Servers[0]
	}

	t.Run("auto is admitted unquarantined", func(t *testing.T) {
		srv := addServer(t, "auto", nil)
		assert.Equal(t, "auto", srv.TrustMode)
		assert.False(t, srv.Quarantined, "trust_mode auto must not be quarantined on add (matches the daemon path)")
	})

	for _, mode := range []string{"scan", "manual", ""} {
		t.Run("quarantined for trust_mode "+mode, func(t *testing.T) {
			assert.True(t, addServer(t, mode, nil).Quarantined)
		})
	}

	t.Run("explicit --no-quarantine still wins", func(t *testing.T) {
		no := false
		assert.False(t, addServer(t, "manual", &no).Quarantined)
	})

	t.Run("explicit quarantine wins over auto", func(t *testing.T) {
		yes := true
		assert.True(t, addServer(t, "auto", &yes).Quarantined)
	})
}

// TestParseAddJSONTrustMode: `upstream add-json` silently dropped trust_mode —
// the command reported success and persisted the fail-closed default while the
// operator believed the requested tier had been applied.
func TestParseAddJSONTrustMode(t *testing.T) {
	req, err := parseAddJSONRequest("srv", `{"url":"https://example.com/mcp","trust_mode":"scan"}`)
	require.NoError(t, err)
	assert.Equal(t, "scan", req.TrustMode, "add-json must carry trust_mode through")
	assert.Equal(t, "streamable-http", req.Protocol)

	t.Run("bogus value refused like every other write seam", func(t *testing.T) {
		_, err := parseAddJSONRequest("srv", `{"url":"https://example.com/mcp","trust_mode":"yolo"}`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "auto, scan, manual")
	})

	t.Run("omitted means inherit", func(t *testing.T) {
		req, err := parseAddJSONRequest("srv", `{"command":"echo"}`)
		require.NoError(t, err)
		assert.Equal(t, "", req.TrustMode)
		assert.Equal(t, "stdio", req.Protocol)
	})
}

// TestParseAddJSONOAuthAndUnknownKeys: add-json dropped oauth (and any other
// key it did not name) while reporting success.
func TestParseAddJSONOAuthAndUnknownKeys(t *testing.T) {
	t.Run("oauth carried through", func(t *testing.T) {
		req, err := parseAddJSONRequest("ha", `{"url":"https://ha.example.com/api/mcp","oauth":{"client_id":"http://127.0.0.1:8765/","redirect_uri":"http://127.0.0.1:8765/oauth/callback"}}`)
		require.NoError(t, err)
		require.NotNil(t, req.OAuth)
		assert.Equal(t, "http://127.0.0.1:8765/", req.OAuth.ClientID)
		assert.Equal(t, "http://127.0.0.1:8765/oauth/callback", req.OAuth.RedirectURI)
	})

	t.Run("invalid oauth refused", func(t *testing.T) {
		_, err := parseAddJSONRequest("ha", `{"url":"https://ha.example.com/api/mcp","oauth":{"redirect_uri":"https://example.com/cb"}}`)
		require.Error(t, err)
	})

	t.Run("refresh replay without token endpoint refused", func(t *testing.T) {
		_, err := parseAddJSONRequest("srv", `{"url":"https://example.com/mcp","oauth":{"client_id":"x","refresh_replay_enabled":true}}`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "token_endpoint")
	})

	t.Run("unknown top-level keys are reported, not refused", func(t *testing.T) {
		req, unknown, err := parseAddJSON("srv", `{"url":"https://example.com/mcp","isolation":{},"enabled":true}`)
		require.NoError(t, err)
		require.NotNil(t, req)
		assert.Equal(t, "https://example.com/mcp", req.URL)
		assert.Equal(t, []string{"enabled", "isolation"}, unknown)

		msg := addJSONUnknownKeysWarning(unknown)
		assert.Contains(t, msg, `"enabled", "isolation"`)
		assert.Contains(t, msg, "oauth")
		assert.Contains(t, msg, "ignored")

		_, unknown, err = parseAddJSON("srv", `{"url":"https://example.com/mcp"}`)
		require.NoError(t, err)
		assert.Empty(t, unknown)
	})

	t.Run("unknown key inside oauth refused", func(t *testing.T) {
		_, err := parseAddJSONRequest("srv", `{"url":"https://example.com/mcp","oauth":{"clientId":"x"}}`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clientId")
	})

	t.Run("type is an alias for protocol", func(t *testing.T) {
		req, err := parseAddJSONRequest("srv", `{"type":"http","url":"https://example.com/mcp"}`)
		require.NoError(t, err)
		assert.Equal(t, "http", req.Protocol)

		_, err = parseAddJSONRequest("srv", `{"type":"http","protocol":"sse","url":"https://example.com/mcp"}`)
		require.Error(t, err)
	})
}

// TestUpstreamAddConfigModeKeepsOAuth: the no-daemon path writes the oauth
// block to the config, like the daemon path does.
func TestUpstreamAddConfigModeKeepsOAuth(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	req := &cliclient.AddServerRequest{
		Name:     "ha",
		URL:      "https://ha.example.com/api/mcp",
		Protocol: "http",
		OAuth:    &config.OAuthConfig{ClientID: "http://127.0.0.1:8765/"},
	}
	added, err := runUpstreamAddConfigMode(req, cfg)
	require.NoError(t, err)
	require.True(t, added)
	require.NotNil(t, cfg.Servers[0].OAuth)
	assert.Equal(t, "http://127.0.0.1:8765/", cfg.Servers[0].OAuth.ClientID)
}

// persistedIdleSleep reads the saved config file and returns the
// idle_sleep_timeout stored for its only server.
func persistedIdleSleep(t *testing.T, raw []byte) *config.IdleSleepDuration {
	t.Helper()
	var doc struct {
		Servers []struct {
			IdleSleepTimeout *config.IdleSleepDuration `json:"idle_sleep_timeout"`
		} `json:"mcpServers"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.Len(t, doc.Servers, 1)
	return doc.Servers[0].IdleSleepTimeout
}

// TestAddJSONIdleSleepTimeout: `upstream add-json` dropped idle_sleep_timeout
// (PR #2191 review): the native key list did not name it, so it was warned
// about and ignored. It must import with its tri-state meaning: absent or null
// inherits, "0s" is an explicit opt-out, and a duration is the value.
func TestAddJSONIdleSleepTimeout(t *testing.T) {
	add := func(t *testing.T, payload string) (*config.ServerConfig, *config.IdleSleepDuration) {
		t.Helper()
		req, unknown, err := parseAddJSON("sleeper", payload)
		require.NoError(t, err)
		assert.Empty(t, unknown, "idle_sleep_timeout is a native key, not an unknown one")

		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		added, err := runUpstreamAddConfigMode(req, cfg)
		require.NoError(t, err)
		require.True(t, added)
		require.Len(t, cfg.Servers, 1)

		raw, err := os.ReadFile(config.GetConfigPath(cfg.DataDir))
		require.NoError(t, err)
		return cfg.Servers[0], persistedIdleSleep(t, raw)
	}

	t.Run("2m persists", func(t *testing.T) {
		srv, saved := add(t, `{"command":"echo","idle_sleep_timeout":"2m"}`)
		require.NotNil(t, srv.IdleSleepTimeout)
		assert.Equal(t, 2*time.Minute, srv.IdleSleepTimeout.Duration())
		require.NotNil(t, saved)
		assert.Equal(t, 2*time.Minute, saved.Duration())
	})

	t.Run("0s persists as explicit off", func(t *testing.T) {
		srv, saved := add(t, `{"command":"echo","idle_sleep_timeout":"0s"}`)
		require.NotNil(t, srv.IdleSleepTimeout, "an explicit 0s must stay distinct from unset")
		assert.Zero(t, srv.IdleSleepTimeout.Duration())
		require.NotNil(t, saved, "an explicit 0s must be written, not dropped")
		assert.Zero(t, saved.Duration())
	})

	for name, payload := range map[string]string{
		"absent persists nothing": `{"command":"echo"}`,
		"null inherits":           `{"command":"echo","idle_sleep_timeout":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, saved := add(t, payload)
			assert.Nil(t, srv.IdleSleepTimeout)
			assert.Nil(t, saved)
		})
	}
}

// TestAddJSONIdleSleepTimeoutBounds: the offline add-json door applies the
// same {0} ∪ [1m, 24h] bound as every other write door. A 30s value must be
// refused before it reaches the config file, while 0s and 1m persist.
func TestAddJSONIdleSleepTimeoutBounds(t *testing.T) {
	for _, bad := range []string{"30s", "25h"} {
		t.Run("reject "+bad, func(t *testing.T) {
			req, _, err := parseAddJSON("sleeper", `{"command":"echo","idle_sleep_timeout":"`+bad+`"}`)
			require.NoError(t, err)
			cfg := config.DefaultConfig()
			cfg.DataDir = t.TempDir()
			added, err := runUpstreamAddConfigMode(req, cfg)
			require.Error(t, err)
			assert.False(t, added)
			assert.Contains(t, err.Error(), "idle_sleep_timeout")
			assert.Empty(t, cfg.Servers, "a rejected timeout must not be persisted")
		})
	}
	for _, value := range []string{"0s", "1m"} {
		t.Run("accept "+value, func(t *testing.T) {
			req, _, err := parseAddJSON("sleeper", `{"command":"echo","idle_sleep_timeout":"`+value+`"}`)
			require.NoError(t, err)
			cfg := config.DefaultConfig()
			cfg.DataDir = t.TempDir()
			added, err := runUpstreamAddConfigMode(req, cfg)
			require.NoError(t, err)
			require.True(t, added)
			require.Len(t, cfg.Servers, 1)
			raw, err := os.ReadFile(config.GetConfigPath(cfg.DataDir))
			require.NoError(t, err)
			saved := persistedIdleSleep(t, raw)
			require.NotNil(t, saved)
			want, err := time.ParseDuration(value)
			require.NoError(t, err)
			assert.Equal(t, want, saved.Duration())
		})
	}
}
