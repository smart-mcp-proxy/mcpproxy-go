package runtime

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// What Codex registers and sends (openai/codex perform_oauth_login.rs: the
// listener is bound first, so the port is part of the registered URI; the
// path is /callback because this server advertises
// authorization_response_iss_parameter_supported).
const codexRegisteredT = "http://127.0.0.1:1455/callback"

func (h *remoteHarness) createNative(id string) {
	h.t.Helper()
	_, err := h.svc.CreateClientWith(context.Background(), h.admin(), id, "Codex", "dot-readonly", RemoteClientOptions{Native: true})
	require.NoError(h.t, err)
}

func (h *remoteHarness) registerNative(uris ...string) string {
	h.t.Helper()
	resp, regErr, err := h.svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: uris, ClientName: "Codex"})
	require.NoError(h.t, err)
	require.Nil(h.t, regErr)
	return resp["client_id"].(string)
}

func (h *remoteHarness) authorizeAt(reg, client, redirect string) (*RemoteAuthorizeResult, *AuthorizeError) {
	return h.svc.BeginAuthorization(RemoteAuthorizeInput{
		RegistrationID: reg, RedirectURI: redirect, State: "st-n", CodeChallenge: remoteChallenge(),
		Method: "S256", Resource: remoteOriginT + "/mcp/oauth/" + client, ResponseType: "code",
	})
}

func TestRemoteOAuthNative_RegistrationNeedsADesktopClient(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	_, regErr, err := h.svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{codexRegisteredT}})
	require.NoError(t, err)
	require.NotNil(t, regErr, "no desktop client: loopback refused, as before")
	assert.Equal(t, mcplogin.ErrCodeInvalidRedirectURI, regErr.Code)

	h.createNative("codex")
	h.registerNative(codexRegisteredT)
	h.registerNative("http://localhost:8787/callback")
	h.registerNative("http://[::1]/callback")
	for _, bad := range []string{"http://127.1:1455/callback", "http://127.0.0.1.evil.com/callback",
		"http://user@127.0.0.1/callback", "codex://callback", "http://example.com/callback"} {
		_, regErr, err := h.svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{bad}})
		require.NoError(t, err)
		assert.NotNil(t, regErr, bad)
	}

	// Turning the last desktop client off closes loopback registration again.
	_, err = h.svc.SetClientNative(context.Background(), h.admin(), "codex", false)
	require.NoError(t, err)
	_, regErr, err = h.svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{codexRegisteredT}})
	require.NoError(t, err)
	require.NotNil(t, regErr)
}

func TestRemoteOAuthNative_FullFlowAnyPort(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	reg := h.registerNative(codexRegisteredT)
	presented := "http://127.0.0.1:61234/callback"
	res, aerr := h.authorizeAt(reg, "codex", presented)
	require.Nil(t, aerr)

	view, err := h.svc.GetRequest(res.Handle)
	require.NoError(t, err)
	assert.True(t, view.Native)
	assert.Equal(t, "127.0.0.1:61234/callback", view.RedirectHost)

	_, err = h.svc.ApproveByCode(context.Background(), h.admin(), "", mcplogin.FormatUserCode(h.userCode(res.Handle)))
	require.NoError(t, err)
	w, err := h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	assert.True(t, w.Native)
	require.True(t, strings.HasPrefix(w.Redirect, presented+"?code="), w.Redirect)
	u, err := url.Parse(w.Redirect)
	require.NoError(t, err)
	assert.Equal(t, remoteOriginT, u.Query().Get("iss"))

	tok, terr := h.svc.Exchange(context.Background(), RemoteTokenInput{Code: u.Query().Get("code"), RedirectURI: presented, ClientID: reg, CodeVerifier: remoteVerifier})
	require.Nil(t, terr)
	require.True(t, strings.HasPrefix(tok.AccessToken, mcplogin.RemoteAccessTokenPrefix))
	require.True(t, strings.HasPrefix(tok.RefreshToken, mcplogin.RemoteRefreshTokenPrefix))
	ac, _, err := h.svc.AuthenticateRemote(tok.AccessToken, "codex", h.now())
	require.NoError(t, err)
	require.True(t, ac.IsRemote())
	require.Equal(t, "dot-readonly", ac.ProfilePin)

	// Revoke works the same.
	n, err := h.svc.RevokeClientLogins(context.Background(), h.admin(), "codex")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "codex", h.now())
	require.Error(t, err)
}

func TestRemoteOAuthNative_PathAndHostAreExact(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	reg := h.registerNative(codexRegisteredT)
	for _, near := range []string{
		"http://127.0.0.1:61234/callback/", "http://127.0.0.1:61234/callback?x=1", "http://127.0.0.1:61234/Callback",
		"http://localhost:61234/callback", "http://[::1]:61234/callback", "https://127.0.0.1:61234/callback",
		"http://127.0.0.1.evil.com:61234/callback", "http://127.1:61234/callback", "http://evil@127.0.0.1:61234/callback",
		"http://127.0.0.1:61234/callback#x",
	} {
		_, aerr := h.authorizeAt(reg, "codex", near)
		require.NotNil(t, aerr, near)
		assert.Equal(t, AuthorizeNoRedirect, aerr.Kind, "%q: no redirect to an unregistered callback", near)
	}
}

func TestRemoteOAuthNative_NonDesktopClientCannotUseLoopback(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	reg := h.registerNative(codexRegisteredT)

	_, aerr := h.authorizeAt(reg, "chatgpt", codexRegisteredT)
	require.NotNil(t, aerr)
	assert.Equal(t, AuthorizeNoRedirect, aerr.Kind)
	_, ok := h.svc.RemoteCallback(reg, remoteOriginT+"/mcp/oauth/chatgpt", codexRegisteredT)
	assert.False(t, ok)

	// Generic resource, missing resource, unknown client: never a redirect.
	for _, resource := range []string{remoteOriginT + "/mcp/oauth", "", remoteOriginT + "/mcp/oauth/nobody"} {
		_, aerr := h.svc.BeginAuthorization(RemoteAuthorizeInput{RegistrationID: reg, RedirectURI: codexRegisteredT,
			CodeChallenge: remoteChallenge(), Method: "S256", Resource: resource, ResponseType: "code"})
		require.NotNil(t, aerr, resource)
		assert.NotEqual(t, AuthorizeRedirect, aerr.Kind, resource)
	}

	// A desktop client's errors never redirect before approval: no browser
	// is sent to a loopback path on an unapproved request.
	_, aerr = h.svc.BeginAuthorization(RemoteAuthorizeInput{RegistrationID: reg, RedirectURI: "http://127.0.0.1:5000/callback",
		Resource: remoteOriginT + "/mcp/oauth/codex", ResponseType: "code"})
	require.NotNil(t, aerr)
	require.Equal(t, AuthorizeNoRedirect, aerr.Kind)
	// RemoteCallback (the redirect-site re-check) still rebuilds the target
	// from the registration with the presented port, for a desktop client only.
	cb, ok := h.svc.RemoteCallback(reg, remoteOriginT+"/mcp/oauth/codex", "http://127.0.0.1:5000/callback")
	require.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:5000/callback", cb)

	// An https registration never reaches the loopback rule either.
	httpsReg := h.register()
	_, aerr = h.authorizeAt(httpsReg, "codex", codexRegisteredT)
	require.NotNil(t, aerr)
	assert.Equal(t, AuthorizeNoRedirect, aerr.Kind)
}

func TestRemoteOAuthNative_TurningOffEndsPendingAndFencesCodes(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	reg := h.registerNative(codexRegisteredT)

	pending, aerr := h.authorizeAt(reg, "codex", codexRegisteredT)
	require.Nil(t, aerr)

	approved, aerr := h.authorizeAt(reg, "codex", codexRegisteredT)
	require.Nil(t, aerr)
	_, err := h.svc.ApproveByCode(context.Background(), h.admin(), approved.Handle, mcplogin.FormatUserCode(h.userCode(approved.Handle)))
	require.NoError(t, err)

	v, err := h.svc.SetClientNative(context.Background(), h.admin(), "codex", false)
	require.NoError(t, err)
	assert.False(t, v.Native)

	r, ok := h.svc.existingRequests().Get(pending.Handle)
	require.True(t, ok)
	assert.Equal(t, mcplogin.StatusCancelled, r.Status)
	w, err := h.svc.Wait(approved.Handle, approved.CookieSecret)
	require.NoError(t, err)
	assert.Empty(t, w.Redirect, "no code reaches a loopback callback of a client that is no longer a desktop client")

	_, aerr = h.authorizeAt(reg, "codex", codexRegisteredT)
	require.NotNil(t, aerr)
	assert.Equal(t, AuthorizeNoRedirect, aerr.Kind)
}

func (h *remoteHarness) nativeCode(reg, redirect string) string {
	h.t.Helper()
	res, aerr := h.authorizeAt(reg, "codex", redirect)
	require.Nil(h.t, aerr)
	_, err := h.svc.ApproveByCode(context.Background(), h.admin(), "", mcplogin.FormatUserCode(h.userCode(res.Handle)))
	require.NoError(h.t, err)
	w, err := h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(h.t, err)
	u, err := url.Parse(w.Redirect)
	require.NoError(h.t, err)
	return u.Query().Get("code")
}

func TestRemoteOAuthNative_CodeFencedAtExchange(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	reg := h.registerNative(codexRegisteredT)
	in := func(code, redirect string) RemoteTokenInput {
		return RemoteTokenInput{Code: code, RedirectURI: redirect, ClientID: reg, CodeVerifier: remoteVerifier}
	}

	// The token request must name the redirect of the authorization, port
	// included.
	code := h.nativeCode(reg, "http://127.0.0.1:40001/callback")
	_, terr := h.svc.Exchange(context.Background(), in(code, codexRegisteredT))
	require.NotNil(t, terr)

	// The flag is cleared directly in storage (no cancel): Exchange itself
	// refuses the delivered code.
	code = h.nativeCode(reg, codexRegisteredT)
	require.NoError(t, h.store.SetRemoteOAuthClientNative("codex", false, h.now()))
	_, terr = h.svc.Exchange(context.Background(), in(code, codexRegisteredT))
	require.NotNil(t, terr)
	require.NoError(t, h.store.SetRemoteOAuthClientNative("codex", true, h.now()))

	// allow_remote off refuses as for any remote client, without burning it.
	code = h.nativeCode(reg, codexRegisteredT)
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	_, terr = h.svc.Exchange(context.Background(), in(code, codexRegisteredT))
	require.NotNil(t, terr)
	on := true
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = &on })
	_, terr = h.svc.Exchange(context.Background(), in(code, codexRegisteredT))
	require.Nil(t, terr)
}

func TestRemoteOAuthNative_ViewsAndReset(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	v, err := h.svc.ClientView("codex")
	require.NoError(t, err)
	assert.True(t, v.Native)
	list, err := h.svc.ListClients()
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.True(t, list[0].Native)

	_, err = h.svc.SetClientNative(context.Background(), h.admin(), "ghost", true)
	var nf *RemoteClientNotFoundError
	require.ErrorAs(t, err, &nf)

	// Rebinding keeps the flag.
	on := true
	h.setConfig(func(c *config.Config) {
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "other", AllowRemote: &on})
	})
	v, err = h.svc.RebindClient(context.Background(), h.admin(), "codex", "other")
	require.NoError(t, err)
	assert.True(t, v.Native)

	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	_, err = h.svc.Reset(context.Background())
	require.NoError(t, err)
	c, err := h.store.GetRemoteOAuthClient("codex")
	require.NoError(t, err)
	assert.Nil(t, c)
	_ = storage.ErrRemoteClientNotFound
}

// Defence in depth: a loopback request whose client lost the flag without
// the request being cancelled (flag cleared in storage directly) cannot be
// approved, and the refusal is not a wrong-code strike.
func TestRemoteOAuthNative_ApproveRefusesLoopbackForNonDesktop(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	reg := h.registerNative(codexRegisteredT)
	res, aerr := h.authorizeAt(reg, "codex", codexRegisteredT)
	require.Nil(t, aerr)
	require.NoError(t, h.store.SetRemoteOAuthClientNative("codex", false, h.now()))
	_, err := h.svc.ApproveByCode(context.Background(), h.admin(), res.Handle, mcplogin.FormatUserCode(h.userCode(res.Handle)))
	var ie *RemoteIneligibleError
	require.ErrorAs(t, err, &ie)
	assert.Equal(t, RemoteIneligibleNotDesktop, ie.Reason)
	code, status, ok := RemoteOAuthErrorStatus(err)
	require.True(t, ok)
	assert.Equal(t, "remote_not_desktop_client", code)
	assert.Equal(t, 409, status)
	assert.Equal(t, 0, h.svc.existingRequests().WrongCodeCount())
}

// Denied, cancelled or expired loopback requests never redirect: only an
// approved code goes back to the local program.
func TestRemoteOAuthNative_RefusalsDoNotRedirectToLoopback(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	reg := h.registerNative(codexRegisteredT)
	res, aerr := h.authorizeAt(reg, "codex", codexRegisteredT)
	require.Nil(t, aerr)
	require.NoError(t, h.svc.Deny(context.Background(), h.admin(), res.Handle))
	w, err := h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	assert.Equal(t, mcplogin.StatusDenied, w.Status)
	assert.Empty(t, w.Redirect)

	res, aerr = h.authorizeAt(reg, "codex", codexRegisteredT)
	require.Nil(t, aerr)
	h.advance(11 * time.Minute)
	w, err = h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	assert.Empty(t, w.Redirect, "expired: no redirect")

	// A web connector's refusal still returns to its https callback.
	_, err = h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	hreg := h.register()
	res, aerr = h.authorize(hreg, "chatgpt")
	require.Nil(t, aerr)
	require.NoError(t, h.svc.Deny(context.Background(), h.admin(), res.Handle))
	w, err = h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	assert.Contains(t, w.Redirect, "error=access_denied")
	assert.False(t, w.Native)
}

// The "desktop app" note follows the request's callback, not the client
// flag: a desktop-marked client using an https callback is not labelled.
func TestRemoteOAuthNative_NoteFollowsTheCallback(t *testing.T) {
	h := newRemoteHarness(t)
	h.createNative("codex")
	reg := h.register() // https callback
	res, aerr := h.authorize(reg, "codex")
	require.Nil(t, aerr)
	v, err := h.svc.GetRequest(res.Handle)
	require.NoError(t, err)
	assert.False(t, v.Native)
	w, err := h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	assert.False(t, w.Native)
}
