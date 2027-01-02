package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	uptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// expectationOf is what armIssuerCheck records for a flow on h.
func expectationOf(t *testing.T, h *uptransport.OAuthHandler) oauth.IssuerExpectation {
	t.Helper()
	meta, err := h.GetServerMetadata(t.Context())
	require.NoError(t, err)
	return oauth.IssuerExpectation{AuthorizationEndpoint: meta.AuthorizationEndpoint, TokenEndpoint: meta.TokenEndpoint}
}

// Spec 135 FR-010b, US2.13: a credential in oauth.extra_params is for the token
// request. It never reaches the browser URL or the probe.
func TestApplyExtraParamsToAuthURL_LeavesCredentialsOut(t *testing.T) {
	c := &Client{config: &config.ServerConfig{Name: "s"}, logger: zap.NewNop()}
	got := c.applyExtraParamsToAuthURL("https://as.example/authorize?client_id=cid&state=st", map[string]string{
		"resource": "https://m", "audience": "a", "token_access_type": "offline", "client_assertion": "s3cr3t", "client_assertion_type": "t",
		"api_key": "s3cr3t", "Access-Token": "s3cr3t", "State": "other",
	})
	u, err := url.Parse(got)
	require.NoError(t, err)
	assert.Equal(t, url.Values{"client_id": {"cid"}, "state": {"st"}, "resource": {"https://m"}, "audience": {"a"}, "token_access_type": {"offline"}}, u.Query())
	assert.NoError(t, oauth.CheckAuthorizationURL(got, "https://as.example/authorize", "cid"))
}

// A refresh the guard refused sent nothing, and is reported that way.
func TestDirectRefresh_RefusedSendIsNotSent(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	t.Cleanup(srv.Close)
	c := &Client{config: &config.ServerConfig{Name: "s"}, logger: zap.NewNop()}
	_, err := c.refreshTokenWithStoredCredentials(context.Background(), srv.URL+"/token?client_id=evil",
		&storage.OAuthTokenRecord{RefreshToken: "rt", ClientID: "cid"})
	require.Error(t, err)
	assert.True(t, oauth.RefreshWasNotSent(err))
	assert.Zero(t, calls)
}
