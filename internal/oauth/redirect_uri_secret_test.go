package oauth

import (
	"fmt"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest/observer"
)

func assertLogsHide(t *testing.T, logs *observer.ObservedLogs, secrets ...string) {
	t.Helper()
	for _, e := range logs.All() {
		line := e.Message + fmt.Sprint(e.ContextMap())
		for _, s := range secrets {
			assert.NotContains(t, line, s)
		}
	}
}

// A pinned redirect_uri with a password stops the sign-in setup, and neither
// the log nor the returned error shows the password or the user name.
func TestCreateOAuthConfig_PinnedURIWithUserinfoRefusedAndNotLogged(t *testing.T) {
	upstream := newUnreachableUpstream(t)
	name := "pin-userinfo"
	stopCallbackServer(t, name)
	logger, logs := observedLogger(t)

	cfg, err := createOAuthConfigInternal(defaultEnv(), &config.ServerConfig{
		Name: name, URL: upstream.URL + "/mcp",
		OAuth: &config.OAuthConfig{
			ClientID:    "static-client",
			RedirectURI: fmt.Sprintf("http://cbuser:hunter2pw@localhost:%d/cb", reserveLoopbackPort(t)),
		},
	}, setupTestStorage(t), nil, logger)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.NotContains(t, err.Error(), "hunter2pw")
	assert.NotContains(t, err.Error(), "cbuser")
	require.NotZero(t, logs.Len(), "the refusal is logged")
	assertLogsHide(t, logs, "hunter2pw", "cbuser")
}

// A registration an older version stored for a pin with a password is
// replaced, and the log line about it does not show the password.
func TestCreateOAuthConfig_StoredURIWithUserinfoNotLogged(t *testing.T) {
	upstream := newUnreachableUpstream(t)
	name := "stored-userinfo"
	stopCallbackServer(t, name)
	store := setupTestStorage(t)
	port := reserveLoopbackPort(t)
	key := GenerateServerKey(name, upstream.URL+"/mcp")
	require.NoError(t, store.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: key, DisplayName: name, ClientID: "dcr-client", CallbackPort: port,
		RedirectURI: fmt.Sprintf("http://cbuser:hunter2pw@localhost:%d/cb", port),
	}))
	logger, logs := observedLogger(t)

	_, err := createOAuthConfigInternal(defaultEnv(), &config.ServerConfig{
		Name: name, URL: upstream.URL + "/mcp",
		OAuth: &config.OAuthConfig{RedirectURI: fmt.Sprintf("http://localhost:%d/cb", port)},
	}, store, nil, logger)
	require.NoError(t, err)
	require.NotZero(t, logs.FilterMessageSnippet("Stored DCR credentials were registered for a different redirect_uri").Len())
	assertLogsHide(t, logs, "hunter2pw", "cbuser")
}

func TestLogSafeRedirectURI(t *testing.T) {
	for in, want := range map[string]string{
		"":                                      "",
		"http://127.0.0.1:54108/oauth/callback": "http://127.0.0.1:54108/oauth/callback",
		"http://[::1]:7/a%2Fb":                  "http://[::1]:7/a%2Fb",
		"http://u:p@localhost:7/cb?k=v#f":       "http://localhost:7/cb",
		"http://u:p%zz@localhost:7/cb":          "(unreadable redirect URI)",
		"u:p@localhost:7/cb":                    "(unreadable redirect URI)",
	} {
		assert.Equal(t, want, LogSafeRedirectURI(in), in)
	}
}
