package core

import (
	"context"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// countBrowserLaunches replaces the browser start with a counter for the
// test, so no real browser opens whatever the code under test does.
func countBrowserLaunches(t *testing.T) *atomic.Int64 {
	t.Helper()
	var started atomic.Int64
	prev := browserStart
	browserStart = func(*exec.Cmd) error { started.Add(1); return nil }
	t.Cleanup(func() { browserStart = prev })
	return &started
}

func noBrowserTestClient(t *testing.T, name string) *Client {
	t.Helper()
	return newRetireCoreClient(t, &config.ServerConfig{Name: name, URL: "http://127.0.0.1:1/mcp", Protocol: "http"}, nil)
}

// GH #2282: HEADLESS disables every browser launch, the standalone
// `auth login` path (ForceOAuthFlow) included, which used to open one anyway.
func TestOpenBrowser_HeadlessOpensNothing(t *testing.T) {
	started := countBrowserLaunches(t)
	t.Setenv("HEADLESS", "true")
	c := noBrowserTestClient(t, "headless-open")

	err := c.openBrowser("http://127.0.0.1:1/authorize")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HEADLESS")
	assert.True(t, isBrowserSuppressed(err), "a suppressed launch is no failure")
	assert.Zero(t, started.Load())
}

// A client asked for no browser (`auth login --no-browser`) opens nothing.
func TestOpenBrowser_NoBrowserOpensNothing(t *testing.T) {
	started := countBrowserLaunches(t)
	t.Setenv("HEADLESS", "")
	c := noBrowserTestClient(t, "no-browser-open")
	c.SetNoBrowser(true)

	err := c.openBrowser("http://127.0.0.1:1/authorize")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no browser")
	assert.True(t, isBrowserSuppressed(err))
	assert.Zero(t, started.Load())
}

// The server's own sign-in page follows the same request, for that call only.
func TestOpenSignInURLWithOptions_NoBrowser(t *testing.T) {
	started := countBrowserLaunches(t)
	t.Setenv("HEADLESS", "")
	c := noBrowserTestClient(t, "no-browser-sign-in")

	err := c.OpenSignInURLWithOptions("https://example.com/connect", LoginOptions{NoBrowser: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no browser")
	assert.Zero(t, started.Load())

	if BrowserLauncherAvailable() {
		require.NoError(t, c.OpenSignInURLWithOptions("https://example.com/connect", LoginOptions{}))
		assert.EqualValues(t, 1, started.Load(), "a later call without the request opens the page")
	}
}

// The standalone `auth login` path (ForceOAuthFlow on the CLI's own client):
// with no browser it launches nothing and hands the printer the full,
// openable authorization URL, not the redacted log line.
func TestForceOAuthFlow_NoBrowserPrintsFullURL(t *testing.T) {
	for _, tc := range []struct {
		name      string
		headless  string
		noBrowser bool
	}{
		{"flag", "", true},
		{"headless env", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := countBrowserLaunches(t)
			t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
			t.Setenv("HEADLESS", tc.headless)
			t.Setenv("CI", "")

			srv := oauthserver.Start(t, oauthserver.Options{})
			t.Cleanup(func() { _ = srv.Shutdown() })
			db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			name := "standalone-no-browser-" + strings.ReplaceAll(tc.name, " ", "-")
			stopCallbackServerAfterTest(t, name)

			cfg := &config.ServerConfig{
				Name: name, URL: srv.MCPURL, Protocol: "http", Enabled: true,
				OAuth: &config.OAuthConfig{ClientID: srv.ClientID, ClientSecret: srv.ClientSecret, Scopes: []string{"read"}},
			}
			c, err := NewClient(name, cfg, zap.NewNop(), nil, &config.Config{}, db, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Disconnect() })
			c.SetNoBrowser(tc.noBrowser)
			printed := make(chan string, 1)
			c.SetAuthURLPrinter(func(u string) {
				select {
				case printed <- u:
				default:
				}
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); _ = c.ForceOAuthFlow(ctx) }()
			t.Cleanup(func() { cancel(); <-done })

			select {
			case u := <-printed:
				assert.Contains(t, u, srv.AuthorizationEndpoint)
				assert.Contains(t, u, "code_challenge=")
				assert.NotContains(t, u, "****", "the printed URL must be openable, not redacted")
			case <-time.After(20 * time.Second):
				t.Fatal("the authorization URL was not printed")
			}
			assert.Zero(t, started.Load())
		})
	}
}
