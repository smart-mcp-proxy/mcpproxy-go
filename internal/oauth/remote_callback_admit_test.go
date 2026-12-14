package oauth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// remoteReq builds a request the way net/http would hand it to the remote
// router: RequestURI is the raw target.
func remoteReq(method, target string) *http.Request {
	r := httptest.NewRequest(method, "http://mcp.example.com"+target, nil)
	r.RequestURI = target
	return r
}

// Spec 145 FR-007a: a remote callback is admitted only when the server's
// callback URL is on the public origin, the path matches exactly, the query
// parses and its state is a live waiter. A refusal touches nothing.
func TestAdmitRemoteCallback(t *testing.T) {
	const origin = "https://mcp.example.com"
	m, c := remoteCallbackFixture(t, "linear")
	require.NoError(t, c.configureRemoteCallback(origin+"/oauth/callback/linear"))
	ch := c.RegisterState("live")
	c.ReserveState("reserved")

	refused := []struct {
		name, origin, target string
	}{
		{"different origin", "https://other.example.com", "/oauth/callback/linear?code=x&state=live"},
		{"empty origin", "", "/oauth/callback/linear?code=x&state=live"},
		{"unknown server", origin, "/oauth/callback/missing?code=x&state=live"},
		{"unknown state", origin, "/oauth/callback/linear?code=x&state=nope"},
		{"reserved state", origin, "/oauth/callback/linear?code=x&state=reserved"},
		{"no state", origin, "/oauth/callback/linear?code=x"},
		{"no query", origin, "/oauth/callback/linear"},
		{"repeated state", origin, "/oauth/callback/linear?code=x&state=live&state=live"},
		{"code and error", origin, "/oauth/callback/linear?code=x&error=e&state=live"},
		{"malformed query", origin, "/oauth/callback/linear?code=%zz&state=live"},
		{"encoded path", origin, "/oauth/callback/lin%65ar?code=x&state=live"},
		{"trailing slash", origin, "/oauth/callback/linear/?code=x&state=live"},
		{"dot segment", origin, "/oauth/callback/x/../linear?code=x&state=live"},
		{"empty name", origin, "/oauth/callback/?code=x&state=live"},
		{"case", origin, "/oauth/callback/LINEAR?code=x&state=live"},
	}
	for _, tc := range refused {
		r := remoteReq(http.MethodGet, tc.target)
		if u, err := url.ParseRequestURI(tc.target); err == nil {
			r.URL = u
		}
		_, ok := m.AdmitRemoteCallback(r, tc.origin)
		require.False(t, ok, tc.name)
		require.True(t, c.HasState("live"), "%s: the waiter is untouched", tc.name)
	}
	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodPut} {
		_, ok := m.AdmitRemoteCallback(remoteReq(method, "/oauth/callback/linear?code=x&state=live"), origin)
		require.False(t, ok, method)
	}
	body := remoteReq(http.MethodGet, "/oauth/callback/linear?code=x&state=live")
	body.Body = http.NoBody
	body.ContentLength = 3
	_, ok := m.AdmitRemoteCallback(body, origin)
	require.False(t, ok, "a body is refused")
	te := remoteReq(http.MethodGet, "/oauth/callback/linear?code=x&state=live")
	te.TransferEncoding = []string{"chunked"}
	_, ok = m.AdmitRemoteCallback(te, origin)
	require.False(t, ok, "a chunked body is refused")
	frag := remoteReq(http.MethodGet, "/oauth/callback/linear?code=x&state=live")
	frag.URL.Fragment = "f"
	_, ok = m.AdmitRemoteCallback(frag, origin)
	require.False(t, ok, "a fragment is refused")
	hash := remoteReq(http.MethodGet, "/oauth/callback/linear?code=x&state=live")
	hash.RequestURI = "/oauth/callback/linear?state=live&code=x#f"
	hash.URL.RawQuery = "state=live&code=x#f"
	_, ok = m.AdmitRemoteCallback(hash, origin)
	require.False(t, ok, "a literal '#' left in the raw query is refused")
	abs := remoteReq(http.MethodGet, "/oauth/callback/linear?code=x&state=live")
	abs.RequestURI = origin + "/oauth/callback/linear?code=x&state=live"
	_, ok = m.AdmitRemoteCallback(abs, origin)
	require.False(t, ok, "an absolute-form target is refused")
	require.True(t, c.HasState("live"))

	// The origin comparison ignores case and an explicit default port.
	for _, o := range []string{origin, "https://MCP.example.com", "https://mcp.example.com:443"} {
		_, ok := m.AdmitRemoteCallback(remoteReq(http.MethodGet, "/oauth/callback/linear?code=x&state=live"), o)
		require.True(t, ok, o)
	}

	cb, ok := m.AdmitRemoteCallback(remoteReq(http.MethodGet, "/oauth/callback/linear?code=real&state=live&iss=https%3A%2F%2Fas.example"), origin)
	require.True(t, ok)
	w := httptest.NewRecorder()
	cb.Serve(w)
	require.Equal(t, http.StatusOK, w.Code)
	got := <-ch
	require.Equal(t, "real", got.Get("code"))
	require.Equal(t, []string{"https://as.example"}, got.Query["iss"])

	// Replay: the waiter is gone, so the replay is not admitted.
	_, ok = m.AdmitRemoteCallback(remoteReq(http.MethodGet, "/oauth/callback/linear?code=real&state=live"), origin)
	require.False(t, ok)
}

// A server whose callback is on a different origin (a local reverse proxy)
// is never reachable remotely, and a server with no remote callback at all
// neither.
func TestAdmitRemoteCallbackNeedsConfiguredPublicCallback(t *testing.T) {
	m, c := remoteCallbackFixture(t, "notion")
	c.RegisterState("s")
	_, ok := m.AdmitRemoteCallback(remoteReq(http.MethodGet, "/oauth/callback/notion?code=x&state=s"), "https://mcp.example.com")
	require.False(t, ok, "callback on https://proxy.example")
	require.True(t, c.HasState("s"))
	c.UnregisterState("s")
	require.NoError(t, c.configureRemoteCallback(""))
	c.RegisterState("s")
	_, ok = m.AdmitRemoteCallback(remoteReq(http.MethodGet, "/oauth/callback/notion?code=x&state=s"), "https://proxy.example")
	require.False(t, ok, "no remote callback configured")
	require.True(t, c.HasState("s"))
}

// Server names that need escaping are matched on the escaped form the
// callback URL was built with.
func TestAdmitRemoteCallbackEscapedName(t *testing.T) {
	name := "my server"
	m, c := remoteCallbackFixture(t, name)
	require.NoError(t, c.configureRemoteCallback("https://mcp.example.com/oauth/callback/"+url.PathEscape(name)))
	c.RegisterState("s")
	target := "/oauth/callback/" + url.PathEscape(name) + "?code=x&state=s"
	require.True(t, strings.Contains(target, "%20"))
	r := remoteReq(http.MethodGet, target)
	_, ok := m.AdmitRemoteCallback(r, "https://mcp.example.com")
	require.True(t, ok)
}
