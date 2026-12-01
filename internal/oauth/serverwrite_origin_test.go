package oauth

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// An echoed client_secret mask is restored only while every endpoint override
// keeps its origin, like UnmaskURL's authority rule.
func TestUnmaskLiveOAuth_SecretStaysWithItsEndpoints(t *testing.T) {
	const secret = "s3cr3t-value-abcdef"
	stored := &config.OAuthConfig{ClientSecret: secret, TokenEndpoint: "https://auth.example.com/token"}
	masked := LiveRedaction.Leaf("client_secret", secret)
	require.NotEqual(t, secret, masked)

	cases := []struct {
		name, token, metadata string
		ok                    bool
	}{
		{"unchanged", "https://auth.example.com/token", "", true},
		{"same origin, new path", "https://AUTH.example.com/v2/token", "", true},
		{"new host", "https://other.example/token", "", false},
		{"new scheme", "http://auth.example.com/token", "", false},
		{"new port", "https://auth.example.com:8443/token", "", false},
		{"removed", "", "", false},
		{"other endpoint added", "https://auth.example.com/token", "https://other.example/.well-known/oauth-authorization-server", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := &config.OAuthConfig{ClientSecret: masked, TokenEndpoint: tc.token, AuthServerMetadataURL: tc.metadata}
			err := UnmaskLiveOAuth(in, stored)
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, secret, in.ClientSecret)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "type the client secret again")
			assert.NotContains(t, err.Error(), secret)
		})
	}

	t.Run("a typed secret or a reference may move", func(t *testing.T) {
		for _, v := range []string{"typed-again", "${keyring:oauth-secret}"} {
			st := &config.OAuthConfig{ClientSecret: v, TokenEndpoint: "https://auth.example.com/token"}
			in := &config.OAuthConfig{ClientSecret: v, TokenEndpoint: "https://other.example/token"}
			require.NoError(t, UnmaskLiveOAuth(in, st))
			assert.Equal(t, v, in.ClientSecret)
		}
	})
}

func TestCheckOAuthWriteKeys(t *testing.T) {
	for _, ok := range []string{
		`{"client_id":"c","client_secret":"s","scopes":["a"],"extra_params":{"x":"y"}}`,
		`{"auth_url":"","token_url":"","token_expires_at":null,"token_valid":false,"redirect_port":1,"autodiscovery":false}`,
		`null`, `{}`,
	} {
		assert.NoError(t, CheckOAuthWriteKeys(json.RawMessage(ok)), ok)
	}
	err := CheckOAuthWriteKeys(json.RawMessage(`{"client_secert":"s","zeta":1}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oauth.client_secert, oauth.zeta")
	err = CheckOAuthWriteKeys(json.RawMessage(`{"client_id":"c","autodiscovery":true}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oauth.autodiscovery")
}
