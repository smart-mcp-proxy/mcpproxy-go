package oauth

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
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
		`{"token_expires_at":null,"token_valid":false,"redirect_port":1,"autodiscovery":false,` +
			`"discovery":{"issuer":"https://i.example"},"registered_client_id":"r","registered_redirect_uri":"http://127.0.0.1/cb","has_refresh_token":true}`,
		`null`, `{}`,
	} {
		assert.NoError(t, CheckOAuthWriteKeys(json.RawMessage(ok)), ok)
	}
	// Every key a read returns is accepted, including read-only state added later.
	every := map[string]any{}
	for k := range jsonKeys(reflect.TypeOf(contracts.OAuthConfig{})) {
		every[k] = nil
	}
	raw, err := json.Marshal(every)
	require.NoError(t, err)
	assert.NoError(t, CheckOAuthWriteKeys(raw), string(raw))
	// auth_url and token_url are no longer returned by a read.
	require.ErrorContains(t, CheckOAuthWriteKeys(json.RawMessage(`{"auth_url":"","token_url":""}`)), "oauth.auth_url, oauth.token_url")

	err = CheckOAuthWriteKeys(json.RawMessage(`{"client_secert":"s","zeta":1}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oauth.client_secert, oauth.zeta")
	err = CheckOAuthWriteKeys(json.RawMessage(`{"client_id":"c","autodiscovery":true}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oauth.autodiscovery")
}

// The origin rule also covers a masked extra parameter (an api_key the
// transport sends with the token request), compares hosts byte for byte
// after ASCII lowercasing (U+0130 lowercases to "i" under Unicode rules but
// resolves to a different IDNA host), and treats an explicit default port as
// the same origin.
func TestUnmaskLiveOAuth_OriginRuleEdges(t *testing.T) {
	const key = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	stored := &config.OAuthConfig{
		TokenEndpoint: "https://i.example/token",
		ExtraParams:   map[string]string{"api_key": key},
	}
	maskedKey := LiveRedaction.Leaf("api_key", key)
	require.NotEqual(t, key, maskedKey)

	in := &config.OAuthConfig{TokenEndpoint: "https://other.example/token", ExtraParams: map[string]string{"api_key": maskedKey}}
	err := UnmaskLiveOAuth(in, stored)
	require.Error(t, err, "a masked extra parameter must not follow the block to a new host")
	assert.NotContains(t, err.Error(), key)

	in = &config.OAuthConfig{TokenEndpoint: "https://İ.example/token", ExtraParams: map[string]string{"api_key": maskedKey}}
	require.Error(t, UnmaskLiveOAuth(in, stored), "U+0130 is a different host, not i.example")

	in = &config.OAuthConfig{TokenEndpoint: "https://i.example:443/token", ExtraParams: map[string]string{"api_key": maskedKey}}
	require.NoError(t, UnmaskLiveOAuth(in, stored), "an explicit default port is the same origin")
	assert.Equal(t, key, in.ExtraParams["api_key"])

	// A new value the caller typed is its own choice: no refusal.
	in = &config.OAuthConfig{TokenEndpoint: "https://other.example/token", ExtraParams: map[string]string{"api_key": "typed-new-key"}}
	require.NoError(t, UnmaskLiveOAuth(in, stored))
}

// restoredMapKey: an empty key still reports a restore; an empty stored
// value is no credential.
func TestRestoredMapKey(t *testing.T) {
	k, ok := restoredMapKey(map[string]string{"": "m1", "api_key": "m2"}, map[string]string{"": "v1", "api_key": "v2"})
	assert.True(t, ok)
	assert.Equal(t, "", k)

	_, ok = restoredMapKey(map[string]string{"api_key": "(empty)"}, map[string]string{"api_key": ""})
	assert.False(t, ok, "an empty stored value is not a credential")

	_, ok = restoredMapKey(map[string]string{"a": "x"}, map[string]string{"a": "x"})
	assert.False(t, ok)
}
