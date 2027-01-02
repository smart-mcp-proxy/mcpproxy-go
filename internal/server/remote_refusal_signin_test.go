//go:build !server

package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Issue #2247: failed sign-ins on the remote allow-list (a rejected bearer on
// /mcp/oauth/<client>, a failed /oauth/token or /oauth/register, an unknown
// sign-in on /oauth/authorize) are counted and logged like the choke point's
// refusals, without any credential, code or query value.
func TestRemoteRefusalLog_FailedSignIns(t *testing.T) {
	on := true
	srv := newOAuthLoginTestServer(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin, ClientIPHeader: "CF-Connecting-IP"}
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "phone", MaxTier: "read", AllowRemote: &on})
	})
	svc := srv.remoteSvc()
	require.NotNil(t, svc)
	_, err := svc.CreateClient(context.Background(), runtime.Actor{Kind: "admin", Name: "test"}, "chatgpt", "ChatGPT", "phone")
	require.NoError(t, err)
	if srv.remoteMCPHandler == nil {
		srv.remoteMCPHandler = http.NotFoundHandler()
	}
	require.NotNil(t, srv.remote)
	logs, _, _ := observeRefusals(srv.remote)
	h := srv.remoteChokePoint(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a remote request reached the local chain")
	}))

	send := func(method, target, ctype, body string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, remoteTestOrigin+target, strings.NewReader(body))
		r.RequestURI = target
		r.RemoteAddr = "127.0.0.1:40000"
		r.Header.Set("CF-Connecting-IP", "203.0.113.50")
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		if body == "" {
			r.Body = http.NoBody
			r.ContentLength = 0
		}
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	cases := []struct {
		name       string
		do         func() *httptest.ResponseRecorder
		status     int
		reason     string
		clientID   string
		oauthError string
		path       string
	}{
		{"bogus bearer on the remote MCP address", func() *httptest.ResponseRecorder {
			return send(http.MethodPost, "/mcp/oauth/chatgpt", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`,
				map[string]string{"Authorization": "Bearer mcp_rat_bogussecret"})
		}, http.StatusUnauthorized, "unauthorized", "chatgpt", "", "/mcp/oauth/chatgpt"},
		{"no bearer on the remote MCP address", func() *httptest.ResponseRecorder {
			return send(http.MethodPost, "/mcp/oauth/chatgpt", "application/json", `{}`, nil)
		}, http.StatusUnauthorized, "unauthorized", "chatgpt", "", "/mcp/oauth/chatgpt"},
		{"bogus code at the token endpoint", func() *httptest.ResponseRecorder {
			form := url.Values{"grant_type": {"authorization_code"}, "code": {"mcp_rac_bogussecret"}, "client_id": {"x"},
				"code_verifier": {"verifiersecret"}, "redirect_uri": {"https://chatgpt.com/connector_platform_oauth_redirect"}}
			return send(http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form.Encode(), nil)
		}, http.StatusBadRequest, "token_failed", "", "invalid_grant", "/oauth/token"},
		{"wrong media type at the token endpoint", func() *httptest.ResponseRecorder {
			return send(http.MethodPost, "/oauth/token", "text/plain", "code=mcp_rac_bogussecret", nil)
		}, http.StatusBadRequest, "token_failed", "", "invalid_request", "/oauth/token"},
		{"bad registration", func() *httptest.ResponseRecorder {
			return send(http.MethodPost, "/oauth/register", "application/json", `{"redirect_uris":"bogussecret"`, nil)
		}, http.StatusBadRequest, "register_failed", "", "invalid_client_metadata", "/oauth/register"},
		{"unknown sign-in at authorize", func() *httptest.ResponseRecorder {
			return send(http.MethodGet, "/oauth/authorize?client_id=nobody&state=bogussecret", "", "", nil)
		}, http.StatusBadRequest, "authorize_failed", "", "", "/oauth/authorize"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs.TakeAll()
			key := c.reason + "/authority"
			before := srv.remote.counters.snapshot(24 * time.Hour).Refused[key]
			rec := c.do()
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			lines := refusalLines(logs)
			require.Len(t, lines, 1)
			assert.Equal(t, 1, srv.remote.counters.snapshot(24 * time.Hour).Refused[key]-before, "counted with the line")
			e := lines[0]
			assert.Equal(t, c.reason, fieldString(e, "reason"))
			assert.Equal(t, "authority", fieldString(e, "signal"), "the public Host is the first rule that matches")
			assert.EqualValues(t, c.status, fieldInt(e, "status"))
			assert.Equal(t, c.path, fieldString(e, "path"))
			assert.Equal(t, "203.0.113.50", fieldString(e, "client_ip"))
			assert.Equal(t, c.clientID, fieldString(e, "client_id"))
			assert.Equal(t, c.oauthError, fieldString(e, "oauth_error"))
			text := logText(lines)
			assert.NotContains(t, text, "bogussecret")
			assert.NotContains(t, text, "verifiersecret")
		})
	}

	// A successful metadata request is not a refusal.
	logs.TakeAll()
	rec := send(http.MethodGet, "/.well-known/oauth-authorization-server", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, refusalLines(logs))
}

// A login revoked while its request is still being sent is refused after it
// authenticated; that refusal is counted and logged as "forbidden" like the
// one the authentication itself gives (issue #2489).
func TestRemoteRefusalLog_LoginRevokedDuringUpload(t *testing.T) {
	const redirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	const verifier = "verifier-verifier-verifier-verifier-verifier-0123456789"
	on := true
	srv := newOAuthLoginTestServer(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin, ClientIPHeader: "CF-Connecting-IP"}
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "phone", MaxTier: "read", AllowRemote: &on})
	})
	svc := srv.remoteSvc()
	require.NotNil(t, svc)
	ctx, admin := context.Background(), runtime.Actor{Kind: "admin", Name: "test"}
	_, err := svc.CreateClient(ctx, admin, "chatgpt", "ChatGPT", "phone")
	require.NoError(t, err)

	reg, regErr, err := svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{redirect}, ClientName: "ChatGPT"})
	require.NoError(t, err)
	require.Nil(t, regErr)
	regID := reg["client_id"].(string)
	sum := sha256.Sum256([]byte(verifier))
	began, aerr := svc.BeginAuthorization(runtime.RemoteAuthorizeInput{RegistrationID: regID, RedirectURI: redirect, State: "st",
		CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]), Method: "S256",
		Resource: remoteTestOrigin + "/mcp/oauth/chatgpt", ResponseType: "code"})
	require.Nil(t, aerr)
	waiting, err := svc.Wait(began.Handle, began.CookieSecret)
	require.NoError(t, err)
	_, err = svc.ApproveByCode(ctx, admin, "", waiting.UserCode)
	require.NoError(t, err)
	done, err := svc.Wait(began.Handle, began.CookieSecret)
	require.NoError(t, err)
	back, err := url.Parse(done.Redirect)
	require.NoError(t, err)
	tok, terr := svc.Exchange(context.Background(), runtime.RemoteTokenInput{Code: back.Query().Get("code"), RedirectURI: redirect, ClientID: regID, CodeVerifier: verifier})
	require.Nil(t, terr)

	reached := false
	srv.remoteMCPHandler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })
	logs, _, _ := observeRefusals(srv.remote)
	h := srv.remoteChokePoint(http.NotFoundHandler())
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	r := httptest.NewRequest(http.MethodPost, remoteTestOrigin+"/mcp/oauth/chatgpt", &hookReader{Reader: strings.NewReader(body), before: func() {
		_, err := svc.RevokeClientLogins(ctx, admin, "chatgpt")
		require.NoError(t, err)
	}})
	r.RequestURI = "/mcp/oauth/chatgpt"
	r.ContentLength = int64(len(body))
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("CF-Connecting-IP", "203.0.113.50")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.False(t, reached, "nothing is dispatched for a revoked login")
	lines := refusalLines(logs)
	require.Len(t, lines, 1)
	assert.Equal(t, "forbidden", fieldString(lines[0], "reason"))
	assert.Equal(t, "chatgpt", fieldString(lines[0], "client_id"))
	assert.Equal(t, 1, srv.remote.counters.snapshot(24 * time.Hour).Refused["forbidden/authority"])
	assert.NotContains(t, logText(lines), tok.AccessToken)
}

// hookReader runs before once, ahead of the first read.
type hookReader struct {
	io.Reader
	before func()
	once   sync.Once
}

func (h *hookReader) Read(p []byte) (int, error) {
	h.once.Do(h.before)
	return h.Reader.Read(p)
}

// An oversized chunked body on a sign-in route still tells net/http the body
// was too large (it closes the connection instead of draining the body before
// the answer), through the outcome writer (review round 1).
func TestRemoteRefusalLog_OversizedBodyClosesConnection(t *testing.T) {
	srv := newOAuthLoginTestServer(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin, ClientIPHeader: "CF-Connecting-IP"}
	})
	require.NotNil(t, srv.remoteSvc())
	logs, _, _ := observeRefusals(srv.remote)
	ts := httptest.NewServer(srv.remoteChokePoint(http.NotFoundHandler()))
	defer ts.Close()
	for _, path := range []string{"/oauth/token", "/oauth/register"} {
		conn, err := net.Dial("tcp", ts.Listener.Addr().String())
		require.NoError(t, err)
		ctype := "application/x-www-form-urlencoded"
		if path == "/oauth/register" {
			ctype = "application/json"
		}
		_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: mcp.example.com\r\nCF-Connecting-IP: 203.0.113.60\r\nContent-Type: %s\r\nTransfer-Encoding: chunked\r\n\r\n", path, ctype)
		require.NoError(t, err)
		chunk := strings.Repeat("a", 32<<10)
		if path == "/oauth/register" {
			chunk = `{"client_name":"` + chunk + `"}`
		}
		_, err = fmt.Fprintf(conn, "%x\r\n%s\r\n0\r\n\r\n", len(chunk), chunk)
		require.NoError(t, err)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err, path)
		_ = resp.Body.Close()
		_ = conn.Close()
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, path)
		assert.True(t, resp.Close, "%s: net/http learned the body was too large", path)
	}
	lines := refusalLines(logs)
	require.Len(t, lines, 2)
	assert.EqualValues(t, http.StatusRequestEntityTooLarge, fieldInt(lines[0], "status"))
}
