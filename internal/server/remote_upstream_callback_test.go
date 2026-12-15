package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
)

// upstreamCallbackFixture configures a real callback listener for name in
// the global manager with oauth.callback_base_url = base, and returns it.
func upstreamCallbackFixture(t *testing.T, name, base string) *oauth.CallbackServer {
	t.Helper()
	t.Cleanup(func() { _ = oauth.GetGlobalCallbackManager().StopCallbackServer(name) })
	_, err := oauth.CreateOAuthConfigWithLogger(&config.ServerConfig{
		Name: name, URL: "http://127.0.0.1:1/mcp", Protocol: "http",
		OAuth: &config.OAuthConfig{ClientID: "test-client", Scopes: []string{"read"}, CallbackBaseURL: base},
	}, nil, zap.NewNop())
	require.NoError(t, err)
	c, ok := oauth.GetCallbackServer(name)
	require.True(t, ok)
	return c
}

// notAllowedRefusals sums the not_allowed refusals over every signal.
func notAllowedRefusals(rig *remoteTestRig) int {
	n := 0
	for k, v := range rig.s.remote.counters.snapshot(24 * time.Hour).Refused {
		if strings.HasPrefix(k, remoteRefuseNotAllowed+"/") {
			n += v
		}
	}
	return n
}

// remoteCallbackReq is a GET classified remote by CF-Ray, as a tunnel sends it.
func remoteCallbackReq(method, target string) *http.Request {
	r := localReq(method, target)
	r.Host = "mcp.example.com"
	r.Header.Set("CF-Ray", "1")
	return r
}

// Spec 145 FR-007a (issue #2255): the upstream OAuth callback is served to a
// remote request only for a server whose callback URL is on the public origin
// and a state that is waiting; every other case is the uniform 404.
func TestRemoteUpstreamCallback(t *testing.T) {
	skipUnlessRemoteServes(t)
	const name = "remote-cb-2255"
	c := upstreamCallbackFixture(t, name, remoteTestOrigin)
	ch := c.RegisterState("live-state")
	other := upstreamCallbackFixture(t, name+"-proxy", "https://proxy.example")
	other.RegisterState("proxy-state")

	rig := newRemoteTestRig(t, remoteOnConfig())
	baseline := rig.serve(remoteCallbackReq(http.MethodGet, "/no/such/path"))
	require.Equal(t, http.StatusNotFound, baseline.Code)

	path := "/oauth/callback/" + name
	refused := []*http.Request{
		remoteCallbackReq(http.MethodGet, "/oauth/callback/"+name+"-proxy?code=x&state=proxy-state"), // different origin
		remoteCallbackReq(http.MethodGet, path+"?code=x&state=unknown"),                              // no waiter for it
		remoteCallbackReq(http.MethodGet, "/oauth/callback/missing-server?code=x&state=live-state"),  // unknown server
		remoteCallbackReq(http.MethodGet, path+"?code=x&state=live-state&state=live-state"),          // bad query
		remoteCallbackReq(http.MethodGet, path+"?code=%zz&state=live-state"),                         // malformed
		remoteCallbackReq(http.MethodGet, path),                                                      // no query
		remoteCallbackReq(http.MethodPost, path+"?code=x&state=live-state"),                          // POST
		remoteCallbackReq(http.MethodHead, path+"?code=x&state=live-state"),                          // HEAD
	}
	withBody := remoteCallbackReq(http.MethodGet, path+"?code=x&state=live-state")
	withBody.Body = http.NoBody
	withBody.ContentLength = 5
	refused = append(refused, withBody)
	before := notAllowedRefusals(rig)
	for _, r := range refused {
		rec := rig.serve(r)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s", r.Method, r.RequestURI)
		if r.Method != http.MethodHead {
			assert.Equal(t, baseline.Body.String(), rec.Body.String(), "%s %s: same body as any other 404", r.Method, r.RequestURI)
		}
		assert.Equal(t, baseline.Header(), rec.Header(), "%s %s: same headers as any other 404", r.Method, r.RequestURI)
		require.True(t, c.HasState("live-state"), "%s %s: the waiter is untouched", r.Method, r.RequestURI)
	}
	require.True(t, other.HasState("proxy-state"))
	after := notAllowedRefusals(rig)
	assert.Equal(t, before+len(refused), after, "each refusal is counted as not_allowed")
	assert.Zero(t, rig.local.Load(), "no remote callback reaches the local chain")

	rec := rig.serve(remoteCallbackReq(http.MethodGet, path+"?code=real-code&state=live-state"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
	assert.Contains(t, rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'")
	assert.Equal(t, "real-code", (<-ch).Get("code"))

	// Replayed: the waiter is consumed, so the replay is the uniform 404.
	rec = rig.serve(remoteCallbackReq(http.MethodGet, path+"?code=real-code&state=live-state"))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Zero(t, rig.local.Load())
}

// Remote mode off after use: the callback is refused like every other path,
// and the waiter survives.
func TestRemoteUpstreamCallback_ModeOff(t *testing.T) {
	skipUnlessRemoteServes(t)
	const name = "remote-cb-2255-off"
	c := upstreamCallbackFixture(t, name, remoteTestOrigin)
	c.RegisterState("s")
	rig := newRemoteTestRig(t, remoteOnConfig())
	require.Equal(t, http.StatusOK, rig.serve(remoteCallbackReq(http.MethodGet, "/.well-known/oauth-authorization-server")).Code)
	off := remoteOnConfig()
	off.RemoteOAuth.Enabled = false
	rig.cfg.Store(off)
	rec := rig.serve(remoteCallbackReq(http.MethodGet, "/oauth/callback/"+name+"?code=x&state=s"))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	require.True(t, c.HasState("s"))
	assert.Zero(t, rig.local.Load())
}

// A local request to the callback path still goes to the local chain,
// whatever remote mode says.
func TestRemoteUpstreamCallback_LocalUnchanged(t *testing.T) {
	const name = "remote-cb-2255-local"
	c := upstreamCallbackFixture(t, name, remoteTestOrigin)
	c.RegisterState("s")
	rig := newRemoteTestRig(t, remoteOnConfig())
	rec := rig.serve(localReq(http.MethodGet, "/oauth/callback/"+name+"?code=x&state=s"))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("X-Local"))
	assert.EqualValues(t, 1, rig.local.Load())
	require.True(t, c.HasState("s"), "the rig's local sentinel does not deliver")
}

// The in-flight cap applies to the callback route.
func TestRemoteUpstreamCallback_InflightCap(t *testing.T) {
	skipUnlessRemoteServes(t)
	const name = "remote-cb-2255-busy"
	c := upstreamCallbackFixture(t, name, remoteTestOrigin)
	c.RegisterState("s")
	rig := newRemoteTestRig(t, remoteOnConfig())
	rig.s.remote.inflight.Store(remoteMaxInFlight)
	rec := rig.serve(remoteCallbackReq(http.MethodGet, "/oauth/callback/"+url.PathEscape(name)+"?code=x&state=s"))
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.True(t, c.HasState("s"), "a busy refusal does not consume the waiter")
	rig.s.remote.inflight.Store(0)
	assert.False(t, strings.Contains(rec.Body.String(), name))
}

// Issue #2253 after #2255: admission follows the effective callback base URL.
// A server that only inherits the global oauth_callback_base_url equal to
// public_origin is admitted; a server set to "loopback" is not.
func TestRemoteUpstreamCallback_EffectiveCallbackBaseURL(t *testing.T) {
	skipUnlessRemoteServes(t)
	fixture := func(t *testing.T, name, own string) *oauth.CallbackServer {
		t.Helper()
		t.Cleanup(func() { _ = oauth.GetGlobalCallbackManager().StopCallbackServer(name) })
		_, _, err := oauth.CreateOAuthConfigWithEnv(oauth.Env{DefaultCallbackBaseURL: remoteTestOrigin}, &config.ServerConfig{
			Name: name, URL: "http://127.0.0.1:1/mcp", Protocol: "http",
			OAuth: &config.OAuthConfig{ClientID: "test-client", Scopes: []string{"read"}, CallbackBaseURL: own},
		}, nil, zap.NewNop())
		require.NoError(t, err)
		c, ok := oauth.GetCallbackServer(name)
		require.True(t, ok)
		return c
	}

	t.Run("inherited global is admitted", func(t *testing.T) {
		const name = "remote-cb-2253-inherit"
		c := fixture(t, name, "")
		ch := c.RegisterState("s")
		rig := newRemoteTestRig(t, remoteOnConfig())
		rec := rig.serve(remoteCallbackReq(http.MethodGet, "/oauth/callback/"+name+"?code=x&state=s"))
		assert.Equal(t, http.StatusOK, rec.Code)
		select {
		case p := <-ch:
			assert.Equal(t, "x", p.Get("code"))
		case <-time.After(2 * time.Second):
			t.Fatal("callback not delivered")
		}
		assert.Zero(t, rig.local.Load())
	})

	t.Run("loopback opt-out is refused", func(t *testing.T) {
		const name = "remote-cb-2253-loopback"
		c := fixture(t, name, config.OAuthCallbackBaseURLLoopback)
		c.RegisterState("s")
		rig := newRemoteTestRig(t, remoteOnConfig())
		before := notAllowedRefusals(rig)
		rec := rig.serve(remoteCallbackReq(http.MethodGet, "/oauth/callback/"+name+"?code=x&state=s"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, before+1, notAllowedRefusals(rig))
		require.True(t, c.HasState("s"), "a refusal does not consume the waiter")
		assert.Zero(t, rig.local.Load())
	})
}
