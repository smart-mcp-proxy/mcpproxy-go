package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue #2253: oauth_callback_base_url is the default for every server whose
// own oauth.callback_base_url is empty; "loopback" opts a server out.
func TestEffectiveOAuthCallbackBaseURL(t *testing.T) {
	const global = "https://ha.example:8447"
	for _, tc := range []struct {
		name   string
		global string
		server *ServerConfig
		want   string
	}{
		{"no global, no oauth block", "", &ServerConfig{Name: "s"}, ""},
		{"no global, per-server set", "", &ServerConfig{Name: "s", OAuth: &OAuthConfig{CallbackBaseURL: "https://own.example"}}, "https://own.example"},
		{"inherit with no oauth block", global, &ServerConfig{Name: "s"}, global},
		{"inherit with empty per-server value", global, &ServerConfig{Name: "s", OAuth: &OAuthConfig{Scopes: []string{"read"}}}, global},
		{"per-server value wins", global, &ServerConfig{Name: "s", OAuth: &OAuthConfig{CallbackBaseURL: "https://own.example"}}, "https://own.example"},
		{"opt-out keeps loopback", global, &ServerConfig{Name: "s", OAuth: &OAuthConfig{CallbackBaseURL: OAuthCallbackBaseURLLoopback}}, ""},
		{"opt-out with no global", "", &ServerConfig{Name: "s", OAuth: &OAuthConfig{CallbackBaseURL: OAuthCallbackBaseURLLoopback}}, ""},
		{"nil server", global, nil, global},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, EffectiveOAuthCallbackBaseURL(tc.global, tc.server))
		})
	}
	assert.Equal(t, "loopback", OAuthCallbackBaseURLLoopback, "the documented opt-out spelling")
}

func TestOAuthCallbackBaseURLLoopbackIsValidPerServerOnly(t *testing.T) {
	require.NoError(t, (&OAuthConfig{CallbackBaseURL: OAuthCallbackBaseURLLoopback}).Validate())
	cfg := &Config{Servers: []*ServerConfig{{Name: "linear", OAuth: &OAuthConfig{CallbackBaseURL: OAuthCallbackBaseURLLoopback}}}}
	assert.Empty(t, cfg.oauthRedirectURIErrors())
	// The sentinel is not an origin: it never becomes a redirect address.
	_, err := OAuthRemoteCallbackURL(OAuthCallbackBaseURLLoopback, "linear")
	require.Error(t, err)
	// Other spellings are not the sentinel.
	require.Error(t, (&OAuthConfig{CallbackBaseURL: "Loopback"}).Validate())
}

func TestGlobalOAuthCallbackBaseURLValidation(t *testing.T) {
	for _, valid := range []string{"", "https://ha.example", "https://ha.example:8447/"} {
		cfg := DefaultConfig()
		cfg.OAuthCallbackBaseURL = valid
		require.NoError(t, cfg.Validate(), valid)
	}
	for _, invalid := range []string{"http://ha.example", "https://ha.example/api/hassio_ingress/x", "https://u:p@ha.example", OAuthCallbackBaseURLLoopback, " https://ha.example"} {
		t.Run(invalid, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.OAuthCallbackBaseURL = invalid
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "oauth_callback_base_url")
		})
	}
}

func TestOAuthCallbackBaseURL_FileAndEnvOverride(t *testing.T) {
	t.Cleanup(ResetProcessOverrides)
	ResetProcessOverrides()
	t.Setenv(EnvOAuthCallbackBaseURL, "")
	assert.Equal(t, "MCPPROXY_OAUTH_CALLBACK_BASE_URL", EnvOAuthCallbackBaseURL)

	dir := t.TempDir()
	path := filepath.Join(dir, "mcp_config.json")
	require.NoError(t, SaveConfig(DefaultConfig(), path))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "oauth_callback_base_url", "empty is omitted")

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.Empty(t, cfg.OAuthCallbackBaseURL)

	cfg.OAuthCallbackBaseURL = "https://file.example"
	require.NoError(t, SaveConfig(cfg, path))
	cfg, err = LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "https://file.example", cfg.OAuthCallbackBaseURL)

	t.Setenv(EnvOAuthCallbackBaseURL, "https://env.example")
	cfg, err = LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "https://env.example", cfg.OAuthCallbackBaseURL, "env overrides the file value")
	require.NoError(t, SaveConfig(cfg, path))
	raw, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "https://file.example", "the env override is not persisted")
	assert.NotContains(t, string(raw), "https://env.example")

	t.Setenv(EnvOAuthCallbackBaseURL, "http://not-https.example")
	ResetProcessOverrides()
	_, err = LoadFromFile(path)
	require.Error(t, err, "an invalid env value is a config validation error")
}
