package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
)

// upstream_servers update/patch: a present oauth_json REPLACES the stored
// block, as REST PATCH does, so an agent can clear a field; 'null' removes it;
// a mask echoed from a read keeps the stored secret, and a foreign mask is
// refused.
func TestUpstreamServers_OAuthJSONReplacesBlock(t *testing.T) {
	const secret = "stored-client-secret-value"
	setup := func(t *testing.T) *MCPProxyServer {
		p := createTestMCPProxyServer(t)
		res, err := p.handleAddUpstream(context.Background(), fwdRequest(map[string]interface{}{
			"name": "oauthsrv", "url": "https://127.0.0.1:1/mcp", "protocol": "streamable-http",
			"oauth_json": `{"client_id":"abc","client_secret":"` + secret + `","scopes":["read","write"]}`,
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, fwdResultText(t, res))
		return p
	}
	stored := func(t *testing.T, p *MCPProxyServer) *config.OAuthConfig {
		sc, err := p.storage.GetUpstreamServer("oauthsrv")
		require.NoError(t, err)
		return sc.OAuth
	}

	for _, op := range []string{"patch", "update"} {
		call := func(p *MCPProxyServer, oauthJSON string) (bool, string) {
			req := fwdRequest(map[string]interface{}{"operation": op, "name": "oauthsrv", "oauth_json": oauthJSON})
			if op == "patch" {
				r, _, err := p.handlePatchUpstream(context.Background(), req)
				require.NoError(t, err)
				return r.IsError, fwdResultText(t, r)
			}
			r, _, err := p.handleUpdateUpstream(context.Background(), req)
			require.NoError(t, err)
			return r.IsError, fwdResultText(t, r)
		}

		t.Run(op+": a field left out is cleared", func(t *testing.T) {
			p := setup(t)
			isErr, text := call(p, `{"client_id":"new-client"}`)
			require.False(t, isErr, text)
			assert.Equal(t, &config.OAuthConfig{ClientID: "new-client"}, stored(t, p))
		})

		t.Run(op+": an echoed mask keeps the stored secret", func(t *testing.T) {
			p := setup(t)
			mask := oauth.LiveRedaction.Leaf("client_secret", secret)
			require.NotEqual(t, secret, mask)
			isErr, text := call(p, `{"client_id":"abc","client_secret":"`+mask+`"}`)
			require.False(t, isErr, text)
			got := stored(t, p)
			assert.Equal(t, secret, got.ClientSecret)
			assert.Nil(t, got.Scopes, "scopes were left out, so they are cleared")
		})

		t.Run(op+": a foreign mask is refused and nothing changes", func(t *testing.T) {
			p := setup(t)
			isErr, text := call(p, `{"client_id":"abc","client_secret":"••••zz (9 chars)"}`)
			require.True(t, isErr)
			assert.Contains(t, text, "redaction placeholder")
			assert.Equal(t, secret, stored(t, p).ClientSecret)
			assert.Equal(t, []string{"read", "write"}, stored(t, p).Scopes)
		})

		t.Run(op+": null removes the block", func(t *testing.T) {
			p := setup(t)
			isErr, text := call(p, `null`)
			require.False(t, isErr, text)
			assert.Nil(t, stored(t, p))
		})
	}
}

// list shows the oauth block masked, and sending it back unedited through
// patch keeps the stored secret: the read-modify-write an agent needs now
// that oauth_json replaces the block.
func TestUpstreamServers_ListShowsOAuthForRoundTrip(t *testing.T) {
	const secret = "stored-client-secret-value"
	p := createTestMCPProxyServer(t)
	res, err := p.handleAddUpstream(context.Background(), fwdRequest(map[string]interface{}{
		"name": "oauthsrv", "url": "https://127.0.0.1:1/mcp", "protocol": "streamable-http",
		"oauth_json": `{"client_id":"abc","client_secret":"` + secret + `","scopes":["read"]}`,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, fwdResultText(t, res))

	listed, err := p.handleListUpstreams(context.Background())
	require.NoError(t, err)
	text := fwdResultText(t, listed)
	require.NotContains(t, text, secret)
	var out struct {
		Servers []map[string]interface{} `json:"servers"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	var block map[string]interface{}
	for _, s := range out.Servers {
		if s["name"] == "oauthsrv" {
			block, _ = s["oauth"].(map[string]interface{})
		}
	}
	require.NotNil(t, block, "list must show the oauth block")
	assert.Equal(t, "abc", block["client_id"])

	block["scopes"] = []string{"read", "write"}
	echo, err := json.Marshal(block)
	require.NoError(t, err)
	r, _, err := p.handlePatchUpstream(context.Background(), fwdRequest(map[string]interface{}{
		"operation": "patch", "name": "oauthsrv", "oauth_json": string(echo),
	}))
	require.NoError(t, err)
	require.False(t, r.IsError, fwdResultText(t, r))
	sc, err := p.storage.GetUpstreamServer("oauthsrv")
	require.NoError(t, err)
	assert.Equal(t, secret, sc.OAuth.ClientSecret)
	assert.Equal(t, []string{"read", "write"}, sc.OAuth.Scopes)
}

// list never shows the oauth secret, even under reveal_secret_headers for an
// authenticated admin: the block exists for a read-modify-write, and the
// echoed mask keeps the stored secret.
func TestUpstreamServers_ListMasksOAuthUnderReveal(t *testing.T) {
	const secret = "stored-client-secret-value"
	p := createTestMCPProxyServer(t)
	p.config.RevealSecretHeaders = true
	require.NoError(t, p.storage.SaveUpstreamServer(&config.ServerConfig{
		Name: "oauthsrv", URL: "https://127.0.0.1:1/mcp", Protocol: "streamable-http", Enabled: true,
		OAuth: &config.OAuthConfig{ClientID: "abc", ClientSecret: secret},
	}))
	listed, err := p.handleListUpstreams(auth.WithAuthContext(context.Background(), auth.AdminContext()))
	require.NoError(t, err)
	text := fwdResultText(t, listed)
	assert.Contains(t, text, `"oauth"`)
	assert.NotContains(t, text, secret)
}
