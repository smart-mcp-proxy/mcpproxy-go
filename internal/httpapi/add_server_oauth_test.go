package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func serveJSON(t *testing.T, srv *Server, method, path string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// TestHandleAddServer_OAuth: POST /api/v1/servers had no oauth field, so an
// oauth block (and with it `upstream add-json … {"oauth":…}`) was dropped and
// the server failed sign-in with "no oauth.client_id is configured".
func TestHandleAddServer_OAuth(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("carried through on create", func(t *testing.T) {
		mockCtrl := &mockAddServerController{apiKey: "test-key"}
		w := serveJSON(t, NewServer(mockCtrl, logger, nil), http.MethodPost, "/api/v1/servers", map[string]any{
			"name": "ha",
			"url":  "https://ha.example.com/api/mcp",
			"oauth": map[string]any{
				"client_id":    "http://127.0.0.1:8765/",
				"redirect_uri": "http://127.0.0.1:8765/oauth/callback",
			},
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, mockCtrl.captured)
		require.NotNil(t, mockCtrl.captured.OAuth)
		assert.Equal(t, "http://127.0.0.1:8765/", mockCtrl.captured.OAuth.ClientID)
		assert.Equal(t, "http://127.0.0.1:8765/oauth/callback", mockCtrl.captured.OAuth.RedirectURI)
	})

	t.Run("invalid block refused before AddServer", func(t *testing.T) {
		mockCtrl := &mockAddServerController{apiKey: "test-key"}
		w := serveJSON(t, NewServer(mockCtrl, logger, nil), http.MethodPost, "/api/v1/servers", map[string]any{
			"name":  "ha",
			"url":   "https://ha.example.com/api/mcp",
			"oauth": map[string]any{"redirect_uri": "https://example.com/callback"},
		})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "oauth")
		assert.Nil(t, mockCtrl.captured)
	})
}

// TestHandlePatchServer_OAuth: PATCH used to refuse `oauth` outright, so the
// only ways to change a server's OAuth settings were remove + re-add, the MCP
// tool or a hand-edited config file. A present block now replaces the stored
// one, with masks echoed from a read bound back to the stored values.
func TestHandlePatchServer_OAuth(t *testing.T) {
	const secret = "s3cr3t-value-abcdef"
	stored := func() *config.ServerConfig {
		return &config.ServerConfig{Name: "ha", Protocol: "http", URL: "https://ha.example.com/mcp", OAuth: &config.OAuthConfig{
			ClientID:     "old-client",
			ClientSecret: secret,
			RedirectURI:  "http://127.0.0.1:8765/oauth/callback",
			Scopes:       []string{"read"},
		}}
	}
	patch := func(t *testing.T, oauthBlock map[string]any) (*mockPatchServerController, *httptest.ResponseRecorder) {
		t.Helper()
		mockCtrl := &mockPatchServerController{apiKey: "test-key", existingServer: stored()}
		w := serveJSON(t, NewServer(mockCtrl, zap.NewNop().Sugar(), nil), http.MethodPatch, "/api/v1/servers/ha", map[string]any{"oauth": oauthBlock})
		return mockCtrl, w
	}

	t.Run("replaces the block and keeps an echoed secret", func(t *testing.T) {
		masked := oauth.LiveRedaction.Leaf("client_secret", secret)
		require.NotEqual(t, secret, masked)
		mockCtrl, w := patch(t, map[string]any{
			"client_id":     "new-client",
			"client_secret": masked,
			"scopes":        []string{"read", "write"},
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		got := mockCtrl.capturedUpdates.OAuth
		require.NotNil(t, got)
		assert.Equal(t, "new-client", got.ClientID)
		assert.Equal(t, secret, got.ClientSecret, "the echoed mask must resolve to the stored secret")
		assert.Equal(t, []string{"read", "write"}, got.Scopes)
		assert.Empty(t, got.RedirectURI, "a field the block omits is cleared: the block replaces")
	})

	t.Run("an empty secret clears it", func(t *testing.T) {
		mockCtrl, w := patch(t, map[string]any{"client_id": "old-client"})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Empty(t, mockCtrl.capturedUpdates.OAuth.ClientSecret)
	})

	t.Run("a mask that does not bind to the stored secret is refused", func(t *testing.T) {
		mockCtrl, w := patch(t, map[string]any{"client_id": "x", "client_secret": "••••zz (12 chars)"})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "oauth.client_secret")
		assert.Nil(t, mockCtrl.capturedUpdates)
	})

	t.Run("null deletes the block", func(t *testing.T) {
		mockCtrl := &mockPatchServerController{apiKey: "test-key", existingServer: stored()}
		w := serveJSON(t, NewServer(mockCtrl, zap.NewNop().Sugar(), nil), http.MethodPatch, "/api/v1/servers/ha", map[string]any{"oauth": nil})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, mockCtrl.capturedUpdates)
		assert.True(t, mockCtrl.capturedUpdates.OAuthRemoved())
		assert.Nil(t, mockCtrl.capturedUpdates.OAuth)
	})

	t.Run("an omitted block is left alone", func(t *testing.T) {
		mockCtrl := &mockPatchServerController{apiKey: "test-key", existingServer: stored()}
		w := serveJSON(t, NewServer(mockCtrl, zap.NewNop().Sugar(), nil), http.MethodPatch, "/api/v1/servers/ha", map[string]any{"enabled": true})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.False(t, mockCtrl.capturedUpdates.OAuthRemoved())
		assert.Nil(t, mockCtrl.capturedUpdates.OAuth)
	})

	t.Run("an unknown key is refused, read-only keys are ignored", func(t *testing.T) {
		mockCtrl, w := patch(t, map[string]any{"client_id": "old-client", "client_secert": "new"})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "oauth.client_secert")
		assert.Nil(t, mockCtrl.capturedUpdates)

		// Every read-only field GET returns is accepted and ignored, so a
		// block read and sent back as it is still saves.
		mockCtrl, w = patch(t, map[string]any{"client_id": "old-client",
			"token_expires_at": "2026-12-01T00:00:00Z", "token_valid": true, "redirect_port": 8765, "autodiscovery": false,
			"discovery": map[string]any{"metadata_url": "https://auth.example/.well-known/oauth-authorization-server",
				"issuer": "https://auth.example", "authorization_endpoint": "https://auth.example/authorize",
				"token_endpoint": "https://auth.example/token", "registration_endpoint": "https://auth.example/register"},
			"registered_client_id": "dcr-client", "registered_redirect_uri": "http://127.0.0.1:8765/oauth/callback",
			"has_refresh_token": true})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, &config.OAuthConfig{ClientID: "old-client"}, mockCtrl.capturedUpdates.OAuth,
			"read-only fields must not reach the stored block")

		// auth_url and token_url are no longer returned, so they are unknown.
		mockCtrl, w = patch(t, map[string]any{"client_id": "old-client", "auth_url": "", "token_url": ""})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "oauth.auth_url, oauth.token_url")
		assert.Nil(t, mockCtrl.capturedUpdates)

		mockCtrl, w = patch(t, map[string]any{"autodiscovery": true})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "oauth.autodiscovery")
		assert.Nil(t, mockCtrl.capturedUpdates)
	})

	t.Run("a repeated oauth key is refused", func(t *testing.T) {
		for _, body := range []string{
			`{"oauth":{"client_secert":"x"},"oauth":{"client_id":"c"}}`,
			`{"oauth":{"autodiscovery":true},"OAuth":{"client_id":"c"}}`,
		} {
			mockCtrl := &mockPatchServerController{apiKey: "test-key", existingServer: stored()}
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/servers/ha", strings.NewReader(body))
			req.Header.Set("X-API-Key", "test-key")
			w := httptest.NewRecorder()
			NewServer(mockCtrl, zap.NewNop().Sugar(), nil).ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
			assert.Contains(t, w.Body.String(), "more than once")
			assert.Nil(t, mockCtrl.capturedUpdates)
		}
	})

	t.Run("an echoed secret does not follow a moved endpoint", func(t *testing.T) {
		masked := oauth.LiveRedaction.Leaf("client_secret", secret)
		mockCtrl, w := patch(t, map[string]any{"client_id": "old-client", "client_secret": masked,
			"token_endpoint": "https://other.example/token"})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "oauth.token_endpoint")
		assert.NotContains(t, w.Body.String(), secret)
		assert.Nil(t, mockCtrl.capturedUpdates)

		mockCtrl, w = patch(t, map[string]any{"client_id": "old-client", "client_secret": "typed-again",
			"token_endpoint": "https://other.example/token"})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, "typed-again", mockCtrl.capturedUpdates.OAuth.ClientSecret)
	})

	t.Run("an oversized body is refused", func(t *testing.T) {
		mockCtrl := &mockPatchServerController{apiKey: "test-key", existingServer: stored()}
		body := `{"enabled":true` + strings.Repeat(" ", 1<<20) + `}`
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/servers/ha", strings.NewReader(body))
		req.Header.Set("X-API-Key", "test-key")
		w := httptest.NewRecorder()
		NewServer(mockCtrl, zap.NewNop().Sugar(), nil).ServeHTTP(w, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "body=%s", w.Body.String())
		assert.Nil(t, mockCtrl.capturedUpdates)
	})

	t.Run("an invalid block is refused", func(t *testing.T) {
		mockCtrl, w := patch(t, map[string]any{"redirect_uri": "https://example.com/callback"})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Nil(t, mockCtrl.capturedUpdates)

		mockCtrl, w = patch(t, map[string]any{"client_id": "x", "refresh_replay_enabled": true})
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Nil(t, mockCtrl.capturedUpdates)
	})
}

// TestHandlePatchServer_OAuthValidationErrorKeepsMasks: an echoed mask is
// restored to the stored value before validation, so a validation error that
// quotes the field must quote the mask the caller sent, not the stored value
// the read door withheld. A loopback redirect_uri carrying a token in its
// query is tolerated on config load (hand-edited file) but refused on write.
func TestHandlePatchServer_OAuthValidationErrorKeepsMasks(t *testing.T) {
	const token = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	storedURI := "http://127.0.0.1:8765/cb?access_token=" + token
	mockCtrl := &mockPatchServerController{apiKey: "test-key", existingServer: &config.ServerConfig{
		Name: "ha", Protocol: "http", URL: "https://ha.example.com/mcp",
		OAuth: &config.OAuthConfig{ClientID: "c", RedirectURI: storedURI},
	}}
	masked := oauth.LiveRedaction.Leaf("redirect_uri", storedURI)
	require.NotContains(t, masked, token, "the fixture must render masked")

	w := serveJSON(t, NewServer(mockCtrl, zap.NewNop().Sugar(), nil), http.MethodPatch, "/api/v1/servers/ha",
		map[string]any{"oauth": map[string]any{"client_id": "c", "redirect_uri": masked}})
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.NotContains(t, w.Body.String(), token, "the 400 must not hand back the stored value")
	assert.Contains(t, w.Body.String(), "stored value of oauth.redirect_uri is not valid")
	assert.Nil(t, mockCtrl.capturedUpdates)

	// A rule about a restored key itself still names the key, never the value.
	reserved := &mockPatchServerController{apiKey: "test-key", existingServer: &config.ServerConfig{
		Name: "ha", Protocol: "http", URL: "https://ha.example.com/mcp",
		OAuth: &config.OAuthConfig{ClientID: "c", ExtraParams: map[string]string{"refresh_token": token}},
	}}
	w = serveJSON(t, NewServer(reserved, zap.NewNop().Sugar(), nil), http.MethodPatch, "/api/v1/servers/ha",
		map[string]any{"oauth": map[string]any{"client_id": "c", "extra_params": map[string]any{
			"refresh_token": oauth.LiveRedaction.Leaf("refresh_token", token)}}})
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.NotContains(t, w.Body.String(), token)
	assert.Contains(t, w.Body.String(), "refresh_token")
	assert.Nil(t, reserved.capturedUpdates)

	// A refusal of a value the caller sent itself names the rule and does not
	// blame the stored value. It quotes no part of the address, which can hold
	// a password.
	w = serveJSON(t, NewServer(mockCtrl, zap.NewNop().Sugar(), nil), http.MethodPatch, "/api/v1/servers/ha",
		map[string]any{"oauth": map[string]any{"client_id": "c", "redirect_uri": "https://user:hunter2@example.test/cb"}})
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "oauth.redirect_uri must use the http scheme")
	assert.NotContains(t, w.Body.String(), "stored value of")
	assert.NotContains(t, w.Body.String(), "hunter2")
	assert.NotContains(t, w.Body.String(), "example.test")
	assert.Nil(t, mockCtrl.capturedUpdates)
}

// TestHandleGetServers_OAuthSecretMasked: GET now carries client_secret,
// redirect_uri and callback_base_url so a client can show and round-trip the
// whole block; the secret is masked with the rendering PATCH binds back.
func TestHandleGetServers_OAuthSecretMasked(t *testing.T) {
	const secret = "s3cr3t-value-abcdef"
	mockCtrl := &mockPatchServerController{apiKey: "test-key", allServers: []map[string]interface{}{{
		"id": "ha", "name": "ha", "enabled": true,
		"oauth": map[string]interface{}{
			"client_id":         "my-client",
			"client_secret":     secret,
			"redirect_uri":      "http://127.0.0.1:8765/oauth/callback",
			"callback_base_url": "https://proxy.example.com",
		},
	}, {
		"id": "found", "name": "found", "enabled": true,
		"oauth": map[string]interface{}{"autodiscovery": true},
	}}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers", http.NoBody)
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	NewServer(mockCtrl, zap.NewNop().Sugar(), nil).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	body := w.Body.String()
	assert.NotContains(t, body, secret)
	var resp struct {
		Data struct {
			Servers []struct {
				OAuth map[string]any `json:"oauth"`
			} `json:"servers"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data.Servers, 2)
	o := resp.Data.Servers[0].OAuth
	assert.Nil(t, o["autodiscovery"], "a configured block is not marked")
	assert.Equal(t, true, resp.Data.Servers[1].OAuth["autodiscovery"], "OAuth found at runtime is marked, so a client can tell it from an empty block")
	assert.NotContains(t, resp.Data.Servers[1].OAuth, "client_secret", "no secret stays absent (the leaf rule renders \"\" as \"(empty)\")")
	assert.Equal(t, oauth.LiveRedaction.Leaf("client_secret", secret), o["client_secret"])
	assert.Equal(t, "http://127.0.0.1:8765/oauth/callback", o["redirect_uri"])
	assert.Equal(t, "https://proxy.example.com", o["callback_base_url"])
}

// TestHandleAddServer_OAuthMaskedSecretRefused: a client_secret that is a
// redaction placeholder copied out of a read payload must be refused on create
// (never persisted) and the response must not echo the value.
func TestHandleAddServer_OAuthMaskedSecretRefused(t *testing.T) {
	mockCtrl := &mockAddServerController{apiKey: "test-key"}
	const masked = "••••ab (12 chars)"
	w := serveJSON(t, NewServer(mockCtrl, zap.NewNop().Sugar(), nil), http.MethodPost, "/api/v1/servers", map[string]any{
		"name": "ha",
		"url":  "https://ha.example.com/api/mcp",
		"oauth": map[string]any{
			"client_id":     "example-client",
			"client_secret": masked,
		},
	})
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Nil(t, mockCtrl.captured, "a masked secret must never reach AddServer")
	assert.Contains(t, w.Body.String(), "oauth.client_secret")
	assert.NotContains(t, w.Body.String(), masked)
}

// TestHandleAddServer_OAuthRefreshReplayNeedsTokenEndpoint: the MCP
// upstream_servers door refuses refresh_replay_enabled without an explicit
// token_endpoint; the REST create door must not persist a block that
// config validation rejects on the next load.
func TestHandleAddServer_OAuthRefreshReplayNeedsTokenEndpoint(t *testing.T) {
	mockCtrl := &mockAddServerController{apiKey: "test-key"}
	w := serveJSON(t, NewServer(mockCtrl, zap.NewNop().Sugar(), nil), http.MethodPost, "/api/v1/servers", map[string]any{
		"name": "ha",
		"url":  "https://ha.example.com/api/mcp",
		"oauth": map[string]any{
			"client_id":              "example-client",
			"refresh_replay_enabled": true,
		},
	})
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Nil(t, mockCtrl.captured)
}
