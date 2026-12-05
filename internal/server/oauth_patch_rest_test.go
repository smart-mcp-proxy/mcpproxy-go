package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpapi"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/management"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// PATCH oauth end to end, through the REST door and the real runtime: a
// policy-only change keeps the server's stored tokens, a credential change
// clears them.
func TestPatchServerOAuthClearsTokensOnlyOnCredentialChange(t *testing.T) {
	srv := &config.ServerConfig{Name: "o", Enabled: false, URL: "http://127.0.0.1:1/mcp", Protocol: "streamable-http",
		OAuth: &config.OAuthConfig{ClientID: "c", Scopes: []string{"read"}}}
	p, rt := createTestProxyWithRuntimeCfg(t, []*config.ServerConfig{srv}, func(cfg *config.Config) {
		cfg.APIKey = "synthetic-admin-key"
		cfg.Tokenizer = &config.TokenizerConfig{Enabled: false}
	})
	p.mainServer.logger = zap.NewNop()
	p.mainServer.serverCtx = rt.AppContext()
	cfg := rt.ConfigSnapshot().Clone()
	path := config.GetConfigPath(cfg.DataDir)
	require.NoError(t, config.SaveConfig(cfg, path))
	rt.UpdateConfig(cfg, path)
	rt.SetManagementService(management.NewService(rt, cfg, path, nil, nil, zap.NewNop().Sugar()))
	api := httpapi.NewServer(p.mainServer, zap.NewNop().Sugar(), nil)

	db := rt.StorageManager().GetBoltDB()
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: "o", DisplayName: "o", AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer",
	}))
	tokenKept := func() bool {
		rec, err := db.GetOAuthToken("o")
		return err == nil && rec != nil
	}
	patch := func(body string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPatch, "/api/v1/servers/o", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-API-Key", cfg.APIKey)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}

	patch(`{"oauth":{"client_id":"c","scopes":["read"],"skip_issuer_validation":true}}`)
	require.True(t, tokenKept(), "a policy-only change keeps the stored token")

	patch(`{"oauth":{"client_id":"c2","scopes":["read"],"skip_issuer_validation":true}}`)
	require.False(t, tokenKept(), "a credential change clears the stored token")
}
