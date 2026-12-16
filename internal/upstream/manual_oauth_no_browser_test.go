package upstream

import (
	"os/exec"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// noBrowserManager is a manager with one OAuth server (the repo's test
// authorization server) and a browser launch that only counts: no real
// browser can open, whatever the code under test does.
func noBrowserManager(t *testing.T, name string) (*Manager, *atomic.Int32) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "")
	t.Setenv("CI", "")

	var launches atomic.Int32
	t.Cleanup(core.SetBrowserStartForTest(func(*exec.Cmd) error { launches.Add(1); return nil }))

	srv := oauthserver.Start(t, oauthserver.Options{})
	t.Cleanup(func() { _ = srv.Shutdown() })
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() {
		if mgr := oauth.GetGlobalCallbackManager(); mgr != nil {
			_ = mgr.StopCallbackServer(name)
		}
	})

	m := NewManager(zap.NewNop(), &config.Config{}, db, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.shutdownCancel() })
	require.NoError(t, m.AddServerConfig(name, &config.ServerConfig{
		Name: name, URL: srv.MCPURL, Protocol: "http", Enabled: false,
		OAuth: &config.OAuthConfig{ClientID: srv.ClientID, ClientSecret: srv.ClientSecret, Scopes: []string{"read"}},
	}))
	return m, &launches
}

// GH #2282: a login that asks for no browser gets the authorization URL back
// and the daemon launches nothing, although the daemon itself is not headless.
func TestStartManualOAuthQuick_NoBrowserOpensNothing(t *testing.T) {
	m, launches := noBrowserManager(t, "no-browser-login")

	result, err := m.StartManualOAuthQuickWithOptions("no-browser-login", core.LoginOptions{NoBrowser: true})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.NotEmpty(t, result.AuthURL, "the URL is the only way on")
	assert.False(t, result.BrowserOpened)
	assert.Contains(t, result.BrowserError, "no browser")
	assert.Zero(t, launches.Load(), "a no-browser login must not launch a browser")
}

// Without the request the login opens the browser as before (today's
// behaviour, which the Web UI and the tray rely on).
func TestStartManualOAuthQuick_DefaultOpensBrowser(t *testing.T) {
	if !core.BrowserLauncherAvailable() {
		t.Skip("no browser launcher on this host (xdg-open missing)")
	}
	m, launches := noBrowserManager(t, "default-login")

	result, err := m.StartManualOAuthQuick("default-login")
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.BrowserOpened)
	assert.EqualValues(t, 1, launches.Load())
}

// The request can only suppress the browser: a headless daemon stays
// headless for a login that does not ask for anything.
func TestStartManualOAuthQuick_HeadlessDaemonStaysHeadless(t *testing.T) {
	m, launches := noBrowserManager(t, "headless-daemon-login")
	t.Setenv("HEADLESS", "1")

	result, err := m.StartManualOAuthQuickWithOptions("headless-daemon-login", core.LoginOptions{NoBrowser: false})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.BrowserOpened)
	assert.NotEmpty(t, result.AuthURL)
	assert.Zero(t, launches.Load())
}
