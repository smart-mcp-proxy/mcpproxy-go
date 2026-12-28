package core

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// startOAuthServer starts the OAuth fixture without cached discovery results.
// The cache is process-wide and keyed by URL, so a reused port could hand a
// test the metadata of an earlier fixture.
func startOAuthServer(t *testing.T, opts oauthserver.Options) *oauthserver.ServerResult {
	t.Helper()
	srv := oauthserver.Start(t, opts)
	oauth.InvalidateDiscovery(srv.MCPURL)
	t.Cleanup(func() { oauth.InvalidateDiscovery(srv.MCPURL) })
	return srv
}
