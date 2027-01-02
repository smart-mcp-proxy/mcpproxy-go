package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

const remoteOriginT = "https://mcp.example.com"
const remoteRedirectT = "https://chatgpt.com/connector_platform_oauth_redirect"

type remoteHarness struct {
	t     *testing.T
	svc   *RemoteOAuthService
	store *storage.Manager
	mu    sync.Mutex
	cfg   *config.Config
	clock time.Time
}

func (h *remoteHarness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clock
}

func (h *remoteHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.clock = h.clock.Add(d)
	h.mu.Unlock()
}

func (h *remoteHarness) config() *config.Config {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg
}

// setConfig publishes next through the commit hook, as the runtime does.
func (h *remoteHarness) setConfig(mut func(c *config.Config)) {
	h.mu.Lock()
	prev := h.cfg
	cp := *prev
	cp.Profiles = append([]config.ProfileConfig(nil), prev.Profiles...)
	if prev.RemoteOAuth != nil {
		ro := *prev.RemoteOAuth
		cp.RemoteOAuth = &ro
	}
	h.mu.Unlock()
	mut(&cp)
	release, published := h.svc.beginConfigChange(prev, &cp, &adminOutbox{})
	h.mu.Lock()
	h.cfg = &cp
	h.mu.Unlock()
	release()
	published()
}

func newRemoteHarness(t *testing.T) *remoteHarness {
	t.Helper()
	st, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	on := true
	h := &remoteHarness{t: t, store: st, clock: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	h.cfg = &config.Config{
		MCPOAuthEnabled: true,
		RemoteOAuth:     &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteOriginT},
		Profiles: []config.ProfileConfig{
			{Name: "dot-readonly", MaxTier: "read", AllowRemote: &on},
			{Name: "local-only"},
		},
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	h.svc = NewRemoteOAuthService(RemoteOAuthDeps{
		Store: st, HMACKey: func() ([]byte, error) { return key, nil }, Config: h.config, Now: h.now,
		Requests: mcplogin.NewRemoteStore(key, h.now),
	})
	return h
}

func (h *remoteHarness) admin() Actor { return Actor{Kind: "admin", Name: "cli"} }

func (h *remoteHarness) register() string {
	h.t.Helper()
	resp, regErr, err := h.svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{remoteRedirectT}, ClientName: "ChatGPT"})
	require.NoError(h.t, err)
	require.Nil(h.t, regErr)
	return resp["client_id"].(string)
}

const remoteVerifier = "verifier-verifier-verifier-verifier-verifier-0123456789"

func remoteChallenge() string {
	sum := sha256.Sum256([]byte(remoteVerifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (h *remoteHarness) authorize(reg, client string) (*RemoteAuthorizeResult, *AuthorizeError) {
	return h.svc.BeginAuthorization(RemoteAuthorizeInput{
		RegistrationID: reg, RedirectURI: remoteRedirectT, State: "st-1", CodeChallenge: remoteChallenge(),
		Method: "S256", Resource: remoteOriginT + "/mcp/oauth/" + client, ResponseType: "code",
	})
}

func (h *remoteHarness) userCode(handle string) string {
	h.t.Helper()
	r, ok := h.svc.existingRequests().Get(handle)
	require.True(h.t, ok)
	return r.UserCode
}

// signIn runs the whole flow and returns the token result and registration.
func (h *remoteHarness) signIn(client string) (TokenResult, string) {
	h.t.Helper()
	reg := h.register()
	res, aerr := h.authorize(reg, client)
	require.Nil(h.t, aerr)
	_, err := h.svc.ApproveByCode(context.Background(), h.admin(), "", mcplogin.FormatUserCode(h.userCode(res.Handle)))
	require.NoError(h.t, err)
	w, err := h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(h.t, err)
	require.NotEmpty(h.t, w.Redirect)
	u, err := url.Parse(w.Redirect)
	require.NoError(h.t, err)
	require.Equal(h.t, remoteOriginT, u.Query().Get("iss"))
	require.Equal(h.t, "st-1", u.Query().Get("state"))
	tok, terr := h.svc.Exchange(context.Background(), RemoteTokenInput{Code: u.Query().Get("code"), RedirectURI: remoteRedirectT, ClientID: reg, CodeVerifier: remoteVerifier})
	require.Nil(h.t, terr)
	return tok, reg
}

func TestRemoteOAuth_CreateClientNeedsAllowRemote(t *testing.T) {
	h := newRemoteHarness(t)
	ctx := context.Background()
	_, err := h.svc.CreateClient(ctx, h.admin(), "chatgpt", "ChatGPT", "local-only")
	var ie *RemoteIneligibleError
	require.True(t, errors.As(err, &ie))
	require.Equal(t, RemoteIneligibleRemoteOff, ie.Reason)
	_, err = h.svc.CreateClient(ctx, h.admin(), "chatgpt", "", "ghost")
	require.True(t, errors.As(err, &ie))
	require.Equal(t, RemoteIneligibleProfileGone, ie.Reason)
	_, err = h.svc.CreateClient(ctx, h.admin(), "chatgpt", "", "")
	require.True(t, errors.As(err, &ie))

	// No profile allows remote connections at all: the FR-020a message.
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	_, err = h.svc.CreateClient(ctx, h.admin(), "chatgpt", "", "dot-readonly")
	require.ErrorIs(t, err, ErrNoRemoteProfile)
}

func TestRemoteOAuth_FullFlowAndTokenUse(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "ChatGPT", "dot-readonly")
	require.NoError(t, err)
	tok, reg := h.signIn("chatgpt")
	require.True(t, strings.HasPrefix(tok.AccessToken, mcplogin.RemoteAccessTokenPrefix))
	require.True(t, strings.HasPrefix(tok.RefreshToken, mcplogin.RemoteRefreshTokenPrefix))

	ac, g, err := h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	require.NoError(t, err)
	require.True(t, ac.IsRemote())
	require.Equal(t, "dot-readonly", ac.ProfilePin)
	require.False(t, ac.IsAdmin())
	// A remote caller never shares a principal (cache stamps, activity) with
	// a loopback client of the same id.
	require.Equal(t, auth.RemoteClientTokenName("chatgpt"), ac.AgentName)
	require.NotEqual(t, auth.ClientTokenName("chatgpt"), ac.AgentName)
	require.True(t, h.svc.RemoteGrantLive(g.GrantID, g.AccessHash, "dot-readonly"))

	// Only on its own address.
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "other", h.now())
	require.ErrorIs(t, err, ErrOAuthUnauthorized)

	// Refresh rotates; the old refresh token replays -> grant revoked.
	r2, terr := h.svc.Refresh(context.Background(), RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
	require.Nil(t, terr)
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	require.Error(t, err, "rotated access token is dead")
	_, terr = h.svc.Refresh(context.Background(), RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
	require.NotNil(t, terr)
	_, _, err = h.svc.AuthenticateRemote(r2.AccessToken, "chatgpt", h.now())
	require.Error(t, err, "replay revoked the grant")
}

func TestRemoteOAuth_AllowRemoteOffRefusesWithoutRotating(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	tok, reg := h.signIn("chatgpt")
	_, g, _ := h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())

	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	var fb *ErrRemoteForbidden
	require.True(t, errors.As(err, &fb), "got %v", err)
	require.False(t, h.svc.RemoteGrantLive(g.GrantID, g.AccessHash, "dot-readonly"), "open streams close")
	_, terr := h.svc.Refresh(context.Background(), RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
	require.NotNil(t, terr)
	require.Equal(t, TokenErrInvalidGrant, terr.Code)

	// Switched back on: the kept grant and its refresh token work (OQ-17).
	on := true
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = &on })
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	require.NoError(t, err)
	_, terr = h.svc.Refresh(context.Background(), RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
	require.Nil(t, terr, "refresh token unchanged by the refused attempt")
}

func TestRemoteOAuth_ApprovalRefusedBeforeCodeForIneligibleClient(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	reg := h.register()
	res, aerr := h.authorize(reg, "chatgpt")
	require.Nil(t, aerr)
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	// With the request id, eligibility is checked first and a wrong code is
	// not counted.
	_, err = h.svc.ApproveByCode(context.Background(), h.admin(), res.Handle, "ZZZZ-ZZZZ")
	require.ErrorIs(t, err, ErrNoRemoteProfile)
	require.Equal(t, 0, h.svc.existingRequests().WrongCodeCount())
}

func TestRemoteOAuth_AuthorizeUnknownAndIneligibleLookAlike(t *testing.T) {
	h := newRemoteHarness(t)
	reg := h.register()
	for _, client := range []string{"nobody", "local-api-client"} {
		_, aerr := h.authorize(reg, client)
		require.NotNil(t, aerr)
		require.Equal(t, AuthorizeNotFound, aerr.Kind)
	}
	// A redirect URI removed from the allow-list: no redirect at all.
	h.setConfig(func(c *config.Config) {
		c.RemoteOAuth.RedirectURIs = []string{"https://claude.ai/api/mcp/auth_callback"}
	})
	_, aerr := h.authorize(reg, "nobody")
	require.Equal(t, AuthorizeNoRedirect, aerr.Kind)
}

func TestRemoteOAuth_LoopbackCodesAndTokensRefused(t *testing.T) {
	h := newRemoteHarness(t)
	_, terr := h.svc.Exchange(context.Background(), RemoteTokenInput{Code: "mcp_oac_whatever"})
	require.NotNil(t, terr)
	key := []byte("0123456789abcdef0123456789abcdef")
	gid, _ := mcplogin.NewGrantID()
	local, _, _ := mcplogin.NewRefreshToken(key, gid)
	_, terr = h.svc.Refresh(context.Background(), RemoteTokenInput{RefreshToken: local})
	require.NotNil(t, terr)
	loopAccess, _ := mcplogin.NewAccessToken()
	_, _, err := h.svc.AuthenticateRemote(loopAccess, "chatgpt", h.now())
	require.ErrorIs(t, err, ErrOAuthUnauthorized)
}

func TestRemoteOAuth_ModeOffCancelsAndFencesCodes(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	reg := h.register()
	res, _ := h.authorize(reg, "chatgpt")
	_, err = h.svc.ApproveByCode(context.Background(), h.admin(), "", h.userCode(res.Handle))
	require.NoError(t, err)
	w, _ := h.svc.Wait(res.Handle, res.CookieSecret)
	code, _ := url.Parse(w.Redirect)
	epoch := h.svc.Epoch()
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	require.Greater(t, h.svc.Epoch(), epoch)
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = true })
	_, terr := h.svc.Exchange(context.Background(), RemoteTokenInput{Code: code.Query().Get("code"), RedirectURI: remoteRedirectT, ClientID: reg, CodeVerifier: remoteVerifier})
	require.NotNil(t, terr, "a code of an older generation is refused")
}

func TestRemoteOAuth_OriginChangeRevokesPermanently(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	tok, _ := h.signIn("chatgpt")
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.PublicOrigin = "https://other.example.com" })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.PublicOrigin = remoteOriginT })
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	require.Error(t, err, "restoring the old origin revives nothing")
}

func TestRemoteOAuth_WaitWithoutCookieShowsStatusOnly(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	reg := h.register()
	res, _ := h.authorize(reg, "chatgpt")
	_, err = h.svc.ApproveByCode(context.Background(), h.admin(), res.Handle, h.userCode(res.Handle))
	require.NoError(t, err)
	w, err := h.svc.Wait(res.Handle, "not-the-cookie")
	require.NoError(t, err)
	require.False(t, w.Bound)
	require.Empty(t, w.Redirect)
	// Then the real browser still gets its code.
	w, err = h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	require.Contains(t, w.Redirect, "code="+mcplogin.RemoteCodePrefix)
}

func TestRemoteOAuth_RebindAndForget(t *testing.T) {
	h := newRemoteHarness(t)
	ctx := context.Background()
	_, err := h.svc.CreateClient(ctx, h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	tok, _ := h.signIn("chatgpt")
	_, err = h.svc.RebindClient(ctx, h.admin(), "chatgpt", "local-only")
	var ie *RemoteIneligibleError
	require.True(t, errors.As(err, &ie), "rebind to a profile with allow_remote off is refused")
	n, err := h.svc.ForgetClient(ctx, h.admin(), "chatgpt")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	require.Error(t, err)
}

func TestRemoteOAuth_AbsoluteLifetime(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	tok, reg := h.signIn("chatgpt")
	for range 4 {
		h.advance(25 * 24 * time.Hour)
		next, terr := h.svc.Refresh(context.Background(), RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
		if terr != nil {
			return // refused at or before the 90-day cap
		}
		tok = next
	}
	t.Fatal("a remote grant outlived its absolute lifetime")
}

// approvedCode runs the flow up to the delivered authorization code.
func (h *remoteHarness) approvedCode(client string) (code, reg string) {
	h.t.Helper()
	reg = h.register()
	res, aerr := h.authorize(reg, client)
	require.Nil(h.t, aerr)
	_, err := h.svc.ApproveByCode(context.Background(), h.admin(), "", mcplogin.FormatUserCode(h.userCode(res.Handle)))
	require.NoError(h.t, err)
	w, err := h.svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(h.t, err)
	u, err := url.Parse(w.Redirect)
	require.NoError(h.t, err)
	return u.Query().Get("code"), reg
}

// Review round 1: an exchange refused because the profile is paused leaves
// the code usable (FR-020a: no state change).
func TestRemoteOAuth_PausedExchangeKeepsTheCode(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	code, reg := h.approvedCode("chatgpt")
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	in := RemoteTokenInput{Code: code, RedirectURI: remoteRedirectT, ClientID: reg, CodeVerifier: remoteVerifier}
	_, terr := h.svc.Exchange(context.Background(), in)
	require.NotNil(t, terr)
	on := true
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = &on })
	_, terr = h.svc.Exchange(context.Background(), in)
	require.Nil(t, terr, "the code survives the refused attempt")
}

// Review round 1: an origin changed while remote mode was off is still a
// permanent change once remote mode comes back with it.
func TestRemoteOAuth_OriginChangedWhileOffRevokes(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	tok, _ := h.signIn("chatgpt")
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.PublicOrigin = "https://other.example.com" })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = true })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.PublicOrigin = remoteOriginT })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = true })
	_, _, err = h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	require.Error(t, err, "the old-origin login stays revoked")

	// Round 2: changed and restored entirely while remote mode is off.
	tok3, _ := h.signIn("chatgpt")
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.PublicOrigin = "https://other.example.com" })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.PublicOrigin = remoteOriginT })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = true })
	_, _, err = h.svc.AuthenticateRemote(tok3.AccessToken, "chatgpt", h.now())
	require.Error(t, err, "an origin change while off is permanent too")

	// Removing the block (or clearing the origin) is only "off": the same
	// origin restored keeps the logins.
	tok4, _ := h.signIn("chatgpt")
	saved := *h.config().RemoteOAuth
	h.setConfig(func(c *config.Config) { c.RemoteOAuth = nil })
	h.setConfig(func(c *config.Config) { r := saved; c.RemoteOAuth = &r })
	_, _, err = h.svc.AuthenticateRemote(tok4.AccessToken, "chatgpt", h.now())
	require.NoError(t, err, "same origin restored")

	// Off and on again with the same origin keeps the logins (FR-025).
	tok2, _ := h.signIn("chatgpt")
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = true })
	_, _, err = h.svc.AuthenticateRemote(tok2.AccessToken, "chatgpt", h.now())
	require.NoError(t, err)
}

// Review round 1: open requests end on a pause even if it is undone before
// their next check, on a rebind, and when the access token is replaced.
func TestRemoteOAuth_OpenRequestsEnd(t *testing.T) {
	h := newRemoteHarness(t)
	on := true
	h.setConfig(func(c *config.Config) {
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "dot-two", AllowRemote: &on})
	})
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	tok, reg := h.signIn("chatgpt")
	_, g, err := h.svc.AuthenticateRemote(tok.AccessToken, "chatgpt", h.now())
	require.NoError(t, err)

	e := h.svc.Epoch()
	seq := h.svc.ScopeSeq()
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = &on })
	require.False(t, h.svc.ScopeUnchangedSince("chatgpt", "dot-readonly", seq), "a pause ends the profile's open requests")
	require.True(t, h.svc.ScopeUnchangedSince("claude", "dot-two", seq), "and nobody else's")
	require.Equal(t, e, h.svc.Epoch(), "a pause is not a global cut")
	require.True(t, h.svc.RemoteGrantLive(g.GrantID, g.AccessHash, "dot-readonly"))

	seq = h.svc.ScopeSeq()
	_, err = h.svc.RebindClient(context.Background(), h.admin(), "chatgpt", "dot-two")
	require.NoError(t, err)
	require.False(t, h.svc.ScopeUnchangedSince("chatgpt", "dot-readonly", seq), "a rebind ends the client's open requests")
	require.True(t, h.svc.ScopeUnchangedSince("claude", "dot-two", seq), "and not another client's")
	require.Equal(t, e, h.svc.Epoch())
	require.False(t, h.svc.RemoteGrantLive(g.GrantID, g.AccessHash, "dot-readonly"), "pinned to the old profile")

	_, terr := h.svc.Refresh(context.Background(), RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
	require.Nil(t, terr)
	require.False(t, h.svc.RemoteGrantLive(g.GrantID, g.AccessHash, "dot-two"), "the replaced access token")
}

func TestRemoteOAuth_ClientViewWhileRemoteModeOff(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	v, err := h.svc.ClientView("chatgpt")
	require.NoError(t, err)
	require.False(t, v.Usable)
	require.Equal(t, "remote_disabled", v.BlockedBy)
}

// CodeQL follow-up: the error redirect goes only to a callback registered for
// the registration that exactly equals the presented one (RFC 6749 §3.1.2),
// re-checked against the current allow-list at the moment of the redirect.
func TestRemoteOAuth_RemoteCallbackExactAndCurrent(t *testing.T) {
	h := newRemoteHarness(t)
	reg := h.register()
	got, ok := h.svc.RemoteCallback(reg, remoteOriginT+"/mcp/oauth/chatgpt", remoteRedirectT)
	require.True(t, ok)
	require.Equal(t, remoteRedirectT, got)
	for _, near := range []string{
		remoteRedirectT + "/", remoteRedirectT + "?x=1", remoteRedirectT + "#f",
		strings.ToUpper(remoteRedirectT), "https://evil.example.com/connector_platform_oauth_redirect",
		"https://chatgpt.com.evil.example.com/connector_platform_oauth_redirect", "",
	} {
		_, ok := h.svc.RemoteCallback(reg, remoteOriginT+"/mcp/oauth/chatgpt", near)
		assert.False(t, ok, "%q is not the registered callback", near)
		_, aerr := h.svc.BeginAuthorization(RemoteAuthorizeInput{
			RegistrationID: reg, RedirectURI: near, State: "s", CodeChallenge: remoteChallenge(),
			Method: "S256", Resource: remoteOriginT + "/mcp/oauth/chatgpt", ResponseType: "code",
		})
		require.NotNil(t, aerr)
		assert.NotEqual(t, AuthorizeRedirect, aerr.Kind, "%q: no redirect to an unregistered callback", near)
	}
	_, ok = h.svc.RemoteCallback("unknown-registration", "", remoteRedirectT)
	assert.False(t, ok)
	// Removed from the allow-list: no longer a callback.
	h.setConfig(func(c *config.Config) {
		c.RemoteOAuth.RedirectURIs = []string{"https://claude.ai/api/mcp/auth_callback"}
	})
	_, ok = h.svc.RemoteCallback(reg, remoteOriginT+"/mcp/oauth/chatgpt", remoteRedirectT)
	assert.False(t, ok)
}
