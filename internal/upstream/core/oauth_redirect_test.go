package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 135 FR-010: the refresh token and client secret do not follow a
// redirect, and the grant is kept: a redirect says nothing about it.
func TestRefreshWithStoredCredentials_RedirectNotFollowed(t *testing.T) {
	var reached atomic.Int32
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"a","token_type":"Bearer"}`))
	}))
	t.Cleanup(dest.Close)
	// The body names an OAuth error code, as a web page may.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", dest.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = w.Write([]byte("moved: invalid_grant"))
	}))
	t.Cleanup(srv.Close)

	c := &Client{config: &config.ServerConfig{Name: "s"}, logger: zap.NewNop()}
	_, err := c.refreshTokenWithStoredCredentials(context.Background(), srv.URL,
		&storage.OAuthTokenRecord{RefreshToken: "r", ClientID: "cid", ClientSecret: "secret"})
	require.Error(t, err)
	assert.Zero(t, reached.Load(), "the redirect target was contacted")
	assert.ErrorContains(t, err, "redirect")
	class, status := oauth.ClassifyRefreshError(err)
	assert.Equal(t, http.StatusTemporaryRedirect, status)
	assert.Equal(t, oauth.RefreshClassOther, class)
}
