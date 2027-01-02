//go:build !server

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

const remoteAdminOrigin = "https://mcp.example.com"
const remoteAdminRedirect = "https://chatgpt.com/connector_platform_oauth_redirect"

type remoteAdminHarness struct {
	*oauthHarness
	remote *internalRuntime.RemoteOAuthService
	reqs   *mcplogin.RemoteStore
}

func newRemoteAdminHarness(t *testing.T) *remoteAdminHarness {
	t.Helper()
	h := newOAuthHarness(t, true)
	on := true
	h.cfg.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteAdminOrigin}
	h.cfg.Profiles = append(h.cfg.Profiles, config.ProfileConfig{Name: "remote-ro", Servers: []string{"a"}, AllowRemote: &on})
	reqs := mcplogin.NewRemoteStore(h.key, nil)
	svc := internalRuntime.NewRemoteOAuthService(internalRuntime.RemoteOAuthDeps{
		Store: h.sm, HMACKey: func() ([]byte, error) { return h.key, nil },
		Config: func() *config.Config { return h.cfg }, Activity: h.sm.SaveActivity, Requests: reqs,
	})
	h.srv.SetRemoteOAuthService(svc)
	return &remoteAdminHarness{oauthHarness: h, remote: svc, reqs: reqs}
}

// pendingRemote starts a remote sign-in for client and returns its handle and
// user code.
func (h *remoteAdminHarness) pendingRemote(client string) (string, string) {
	h.t.Helper()
	reg, rerr, err := h.remote.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{remoteAdminRedirect}, ClientName: "ChatGPT"})
	require.NoError(h.t, err)
	require.Nil(h.t, rerr)
	sum := sha256.Sum256([]byte(strings.Repeat("v", 43)))
	res, aerr := h.remote.BeginAuthorization(internalRuntime.RemoteAuthorizeInput{
		RegistrationID: reg["client_id"].(string), RedirectURI: remoteAdminRedirect, State: "st",
		CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]), Method: "S256",
		Resource: remoteAdminOrigin + "/mcp/oauth/" + client, ResponseType: "code",
	})
	require.Nil(h.t, aerr)
	v, err := h.remote.Wait(res.Handle, res.CookieSecret)
	require.NoError(h.t, err)
	return res.Handle, v.UserCode
}

func TestRemoteOAuthREST_AdministratorOnly(t *testing.T) {
	h := newRemoteAdminHarness(t)
	secret := h.mint("cursor", "ro")
	for _, rt := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/oauth/remote/status", ""},
		{http.MethodGet, "/api/v1/oauth/remote/clients", ""},
		{http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"chatgpt","profile":"remote-ro"}`},
		{http.MethodGet, "/api/v1/oauth/remote/clients/chatgpt", ""},
		{http.MethodPut, "/api/v1/oauth/remote/clients/chatgpt/binding", `{"profile":"remote-ro"}`},
		{http.MethodPut, "/api/v1/oauth/remote/clients/chatgpt/native", `{"native":true}`},
		{http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"codex","profile":"remote-ro","native":true}`},
		{http.MethodPost, "/api/v1/oauth/remote/clients/chatgpt/revoke", ""},
		{http.MethodDelete, "/api/v1/oauth/remote/clients/chatgpt", ""},
		{http.MethodGet, "/api/v1/oauth/remote/requests", ""},
		{http.MethodGet, "/api/v1/oauth/remote/requests/x", ""},
		{http.MethodPost, "/api/v1/oauth/remote/requests/approve", `{"code":"ABCD-EFGH"}`},
		{http.MethodPost, "/api/v1/oauth/remote/requests/x/deny", ""},
	} {
		w := h.call(rt.method, rt.path, rt.body, secret)
		assert.Equal(t, http.StatusForbidden, w.Code, rt.method+" "+rt.path)
	}
	clients, err := h.remote.ListClients()
	require.NoError(t, err)
	assert.Empty(t, clients)
}

func TestRemoteOAuthREST_ClientsAndApproval(t *testing.T) {
	h := newRemoteAdminHarness(t)
	// A profile without allow_remote cannot take a remote client.
	w := h.call(http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"chatgpt","profile":"ro"}`, bindingAdminKey)
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "remote_allow_remote_off", decodeBody(t, w)["code"])

	w = h.call(http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"chatgpt","display_name":"ChatGPT","profile":"remote-ro"}`, bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "remote-ro", dataOf(t, w)["profile"])
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"chatgpt","profile":"remote-ro"}`, bindingAdminKey)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, "client_exists", decodeBody(t, w)["code"])
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"Bad/ID","profile":"remote-ro"}`, bindingAdminKey)
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	w = h.call(http.MethodGet, "/api/v1/oauth/remote/clients", "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"client_id":"chatgpt"`)

	handle, code := h.pendingRemote("chatgpt")
	w = h.call(http.MethodGet, "/api/v1/oauth/remote/requests", "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), handle)
	// The code is typed by the administrator from the remote browser; no
	// administrator read ever shows it.
	assert.NotContains(t, w.Body.String(), code)
	w = h.call(http.MethodGet, "/api/v1/oauth/remote/requests/"+handle, "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, w.Body.String(), code)
	assert.Equal(t, "chatgpt", dataOf(t, w)["client_id"])

	w = h.call(http.MethodPost, "/api/v1/oauth/remote/requests/approve", `{"code":"ZZZZ-ZZZZ"}`, bindingAdminKey)
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	assert.Equal(t, "wrong_code", decodeBody(t, w)["code"])
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/requests/approve", `{}`, bindingAdminKey)
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/requests/approve", `{"code":"`+mcplogin.FormatUserCode(code)+`","request_id":"`+handle+`"}`, bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, string(mcplogin.StatusApproved), dataOf(t, w)["status"])
	assert.NotContains(t, w.Body.String(), "redirect_url", "the approval answer never carries the redirect")
	assert.NotContains(t, w.Body.String(), "code=", "nor the authorization code")
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/requests/"+handle+"/deny", "", bindingAdminKey)
	assert.Equal(t, http.StatusConflict, w.Code)

	handle2, _ := h.pendingRemote("chatgpt")
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/requests/"+handle2+"/deny", "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/requests/nope/deny", "", bindingAdminKey)
	assert.Equal(t, http.StatusNotFound, w.Code)

	w = h.call(http.MethodPut, "/api/v1/oauth/remote/clients/chatgpt/binding", `{"profile":"ro"}`, bindingAdminKey)
	assert.Equal(t, http.StatusConflict, w.Code)
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/clients/chatgpt/revoke", "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = h.call(http.MethodDelete, "/api/v1/oauth/remote/clients/chatgpt", "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = h.call(http.MethodGet, "/api/v1/oauth/remote/clients/chatgpt", "", bindingAdminKey)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestRemoteOAuthREST_ResetPurgesRemoteState(t *testing.T) {
	h := newRemoteAdminHarness(t)
	purged := 0
	h.srv.SetRemoteOAuthReset(func(context.Context) (int, error) { purged++; return 3, nil })
	w := h.call(http.MethodPost, "/api/v1/oauth/remote/reset", "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, purged)
	assert.EqualValues(t, 3, dataOf(t, w)["logins_revoked"])
}

func TestRemoteOAuthREST_Status(t *testing.T) {
	h := newRemoteAdminHarness(t)
	w := h.call(http.MethodGet, "/api/v1/oauth/remote/status", "", bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	d := dataOf(t, w)
	assert.Equal(t, true, d["enabled"])
	assert.Contains(t, d, "warnings")
	assert.Contains(t, d, "classified_last_24h")
	assert.Equal(t, []interface{}{"remote-ro"}, d["allow_remote_profiles"])
}

// Desktop clients over REST: created with native, changed with PUT .../native,
// shown in the views; a loopback registration is refused until one exists.
func TestRemoteOAuthREST_NativeClients(t *testing.T) {
	h := newRemoteAdminHarness(t)
	loopback := mcplogin.RegistrationRequest{RedirectURIs: []string{"http://127.0.0.1:1455/callback"}, ClientName: "Codex"}
	_, rerr, err := h.remote.Register(context.Background(), loopback)
	require.NoError(t, err)
	require.NotNil(t, rerr)

	w := h.call(http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"codex","display_name":"Codex","profile":"remote-ro","native":true}`, bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"native":true`)
	assert.Contains(t, w.Body.String(), `"mcp_url":"`+remoteAdminOrigin+`/mcp/oauth/codex"`)
	_, rerr, err = h.remote.Register(context.Background(), loopback)
	require.NoError(t, err)
	require.Nil(t, rerr)

	w = h.call(http.MethodGet, "/api/v1/oauth/remote/clients/codex", "", bindingAdminKey)
	assert.Contains(t, w.Body.String(), `"native":true`)
	w = h.call(http.MethodPut, "/api/v1/oauth/remote/clients/codex/native", `{"native":false}`, bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"native":false`)
	w = h.call(http.MethodPut, "/api/v1/oauth/remote/clients/ghost/native", `{"native":true}`, bindingAdminKey)
	assert.Equal(t, http.StatusNotFound, w.Code)
	w = h.call(http.MethodPut, "/api/v1/oauth/remote/clients/codex/native", `{"native":"yes"}`, bindingAdminKey)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	w = h.call(http.MethodPut, "/api/v1/oauth/remote/clients/codex/native", `{"native":true,"extra":1}`, bindingAdminKey)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	for _, body := range []string{"", "{}", `{"native":null}`} {
		w = h.call(http.MethodPut, "/api/v1/oauth/remote/clients/codex/native", body, bindingAdminKey)
		assert.Equal(t, http.StatusBadRequest, w.Code, "body %q must not switch the flag", body)
	}
	// The web connector default stays: no native field means false.
	w = h.call(http.MethodPost, "/api/v1/oauth/remote/clients", `{"client_id":"chatgpt","profile":"remote-ro"}`, bindingAdminKey)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"native":false`)
}
