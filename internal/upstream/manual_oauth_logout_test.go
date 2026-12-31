package upstream

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// Issue #2488: a logout ("Forget") while a sign-in is still waiting for the
// browser used to leave that sign-in running. Finishing it afterwards wrote
// the forgotten registration and new tokens back.

type logoutLoginFixture struct {
	srv *oauthserver.ServerResult
	db  *storage.BoltDB
	m   *Manager
	key string
}

func newLogoutLoginFixture(t *testing.T, name string) *logoutLoginFixture {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "1")
	t.Setenv("CI", "")

	srv := oauthserver.Start(t, oauthserver.Options{EnableAuthCode: true, EnableDCR: true, EnableRefreshToken: true, RequirePKCE: true})
	t.Cleanup(func() { _ = srv.Shutdown() })
	sm, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })
	t.Cleanup(func() {
		if mgr := oauth.GetGlobalCallbackManager(); mgr != nil {
			_ = mgr.StopCallbackServer(name)
		}
	})
	m := NewManager(zap.NewNop(), &config.Config{}, sm.GetBoltDB(), secret.NewTestWildcardResolver(), sm)
	t.Cleanup(func() { m.shutdownCancel() })
	require.NoError(t, m.AddServerConfig(name, &config.ServerConfig{
		Name: name, URL: srv.MCPURL, Protocol: "http", Enabled: true,
	}))
	return &logoutLoginFixture{srv: srv, db: sm.GetBoltDB(), m: m, key: oauth.GenerateServerKey(name, srv.MCPURL)}
}

// approve submits the test server's login form and returns the callback URL
// the browser would be sent to.
func (f *logoutLoginFixture) approve(t *testing.T, rawAuthURL string) string {
	t.Helper()
	authURL, err := url.Parse(rawAuthURL)
	require.NoError(t, err)
	form := url.Values{}
	for k, v := range authURL.Query() {
		form.Set(k, v[0])
	}
	form.Set("username", "testuser")
	form.Set("password", "testpass")
	form.Set("consent", "on")
	form.Set("action", "approve")
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.PostForm(f.srv.AuthorizationEndpoint, form)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	return resp.Header.Get("Location")
}

func (f *logoutLoginFixture) record(t *testing.T) *storage.OAuthTokenRecord {
	t.Helper()
	rec, err := f.db.GetOAuthToken(f.key)
	if err != nil {
		return nil
	}
	return rec
}

func getStatus(t *testing.T, target string) int {
	t.Helper()
	resp, err := http.Get(target) //nolint:gosec,noctx // loopback test server
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestLogout_EndsSignInWaitingForTheBrowser(t *testing.T) {
	const name = "logout-pending-login"
	f := newLogoutLoginFixture(t, name)

	first, err := f.m.StartManualOAuthQuick(name)
	require.NoError(t, err)
	callback := f.approve(t, first.AuthURL)

	_, err = f.m.ClearOAuthTokenForLogout(name)
	require.NoError(t, err)

	select {
	case exchanged := <-first.Done():
		assert.False(t, exchanged)
	case <-time.After(5 * time.Second):
		t.Fatal("the logout left the sign-in waiting for its callback")
	}
	assert.Equal(t, http.StatusBadRequest, getStatus(t, callback), "the browser must not be told the sign-in succeeded")
	assert.Nil(t, f.record(t), "the ended sign-in must not write the registration or a token back")

	// A sign-in started after the logout works as usual.
	second, err := f.m.StartManualOAuthQuick(name)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, getStatus(t, f.approve(t, second.AuthURL)))
	require.Eventually(t, func() bool {
		rec := f.record(t)
		return rec != nil && rec.AccessToken != "" && rec.ClientID != ""
	}, 5*time.Second, 50*time.Millisecond, "a sign-in after the logout must be stored")
}

// The code exchange already came back when the user signs out: the token must
// not be written after the logout cleared the store.
func TestLogout_DuringTokenSaveStoresNothing(t *testing.T) {
	const name = "logout-during-save"
	f := newLogoutLoginFixture(t, name)

	login, err := f.m.StartManualOAuthQuick(name)
	require.NoError(t, err)

	// Installed after the registration was stored: only the token save parks.
	parked, release := make(chan struct{}, 8), make(chan struct{})
	restore := oauth.SetBindingTestHooks(oauth.BindingTestHooks{BeforePersist: func(server string, _ commitview.CredentialBinding) {
		if server == name {
			parked <- struct{}{}
			<-release
		}
	}})
	t.Cleanup(restore)

	getStatus(t, f.approve(t, login.AuthURL))
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		t.Fatal("the code exchange never reached the token save")
	}
	_, err = f.m.ClearOAuthTokenForLogout(name)
	require.NoError(t, err)
	close(release)

	select {
	case exchanged := <-login.Done():
		assert.False(t, exchanged)
	case <-time.After(5 * time.Second):
		t.Fatal("the sign-in did not end")
	}
	assert.Nil(t, f.record(t), "a token saved after the logout signs the server in again")
}
