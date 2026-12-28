package core

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// GH #2405: the connection path logged the first 10 bytes of the
// authorization code before the exchange. The callback only requires a
// non-empty code, so a shorter one panicked the login, and part of a code has
// no place in a log line. A short code must reach the exchange (which the
// test server refuses, as it never issued it) and must not be logged.
func TestHandleOAuthAuthorization_ShortCodeNeitherPanicsNorIsLogged(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "1") // never open a browser from a test
	t.Setenv("CI", "")

	srv := startOAuthServer(t, oauthserver.Options{})
	t.Cleanup(func() { _ = srv.Shutdown() })
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const name = "short-authorization-code"
	const shortCode = "sh0rtC0de" // 9 bytes, one fewer than the old slice needed
	stopCallbackServerAfterTest(t, name)

	logCore, logs := observer.New(zap.DebugLevel)
	cfg := &config.ServerConfig{
		Name: name, URL: srv.MCPURL, Protocol: "http", Enabled: true,
		OAuth: &config.OAuthConfig{ClientID: srv.ClientID, ClientSecret: srv.ClientSecret, Scopes: []string{"read"}},
	}
	c, err := NewClient(name, cfg, zap.New(logCore), nil, &config.Config{}, db, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Disconnect() })
	printed := make(chan string, 1)
	c.SetAuthURLPrinter(func(u string) {
		select {
		case printed <- u:
		default:
		}
	})

	// A manual flow is not deferred, so Connect waits for the callback in
	// handleOAuthAuthorization.
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), manualOAuthKey, true), 30*time.Second)
	defer cancel()
	connectErr := make(chan error, 1)
	go func() { connectErr <- c.Connect(ctx) }()

	var authURL *url.URL
	select {
	case raw := <-printed:
		authURL, err = url.Parse(raw)
		require.NoError(t, err)
	case err := <-connectErr:
		t.Fatalf("Connect ended before asking for a sign-in: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the authorization URL was not printed")
	}

	callback, err := url.Parse(authURL.Query().Get("redirect_uri"))
	require.NoError(t, err)
	callback.RawQuery = url.Values{"code": {shortCode}, "state": {authURL.Query().Get("state")}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback.String(), nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	select {
	case err := <-connectErr:
		require.Error(t, err, "the test server never issued this code")
		assert.Contains(t, err.Error(), "failed to process authorization response")
	case <-time.After(20 * time.Second):
		t.Fatal("Connect did not return after the callback")
	}
	assert.EqualValues(t, 1, srv.Server.TokenRequestCount(), "the short code must reach the token endpoint")

	var rendered string
	for _, entry := range logs.All() {
		rendered += entry.Message
		for k, v := range entry.ContextMap() {
			rendered += " " + k + "=" + toStr(v)
		}
	}
	assert.Contains(t, rendered, "Exchanging authorization code for token")
	for _, entry := range logs.FilterMessageSnippet("Exchanging authorization code for token").All() {
		assert.NotContains(t, entry.ContextMap(), "code", "not even a shorter prefix of the code")
	}
	assert.NotContains(t, rendered, shortCode, "no part of an authorization code belongs in the log")
}
