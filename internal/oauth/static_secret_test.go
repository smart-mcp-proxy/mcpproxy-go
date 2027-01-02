package oauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// The list is what the token request carries after oauth.extra_params were
// added to it (OAuthTransportWrapper.injectFormParams).
func TestConfiguredClientSecrets(t *testing.T) {
	for name, tc := range map[string]struct {
		o    *config.OAuthConfig
		want []string
	}{
		"no block":                     {nil, nil},
		"public":                       {&config.OAuthConfig{ClientID: "c", ExtraParams: map[string]string{"audience": "a", "client_assertion_type": "t", "client_id": "x"}}, nil},
		"secret":                       {&config.OAuthConfig{ClientID: "c", ClientSecret: "s"}, []string{"s"}},
		"secret without id is unused":  {&config.OAuthConfig{ClientSecret: "s"}, nil},
		"extra replaces it":            {&config.OAuthConfig{ClientID: "c", ClientSecret: "s", ExtraParams: map[string]string{"client_secret": "e"}}, []string{"e"}},
		"another spelling sends both":  {&config.OAuthConfig{ClientID: "c", ClientSecret: "s", ExtraParams: map[string]string{"Client_Secret": "e"}}, []string{"s", "e"}},
		"assertion and api key":        {&config.OAuthConfig{ExtraParams: map[string]string{"client_assertion": "j", "api_key": "k"}}, []string{"j", "k"}},
		"flow-owned is not configured": {&config.OAuthConfig{ExtraParams: map[string]string{"refresh_token": "r"}}, nil},
	} {
		assert.ElementsMatch(t, tc.want, ConfiguredClientSecrets(tc.o), name)
	}
}

func TestEnsureSecretsBound(t *testing.T) {
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	a := bindingOf("https://as-a.example", "https://as-a.example", IssuerSourceDiscovered)
	b := bindingOf("https://as-b.example", "https://as-b.example", IssuerSourceDiscovered)
	ensure := func(record bool, c IssuerCheck) error {
		return EnsureSecretsBound(db, GenerateServerKey("srv", "https://m.example"), "srv", commitview.CredentialBinding{}, c, record)
	}
	s1 := storage.OAuthStaticSecrets{Values: []string{"s1"}}
	changed := func(err error) bool { return asIssuerChanged(err) != nil && RefreshWasNotSent(err) }

	require.NoError(t, ensure(true, IssuerCheck{}), "nothing to check without secrets")
	err = ensure(true, IssuerCheck{Secrets: s1})
	require.Error(t, err, "the server must be known")
	assert.False(t, changed(err))

	require.NoError(t, ensure(false, IssuerCheck{Current: a, Secrets: s1}))
	require.NoError(t, ensure(false, IssuerCheck{Current: b, Secrets: s1}), "a check decides nothing")
	require.NoError(t, ensure(true, IssuerCheck{Current: a, Secrets: s1}))
	assert.True(t, changed(ensure(true, IssuerCheck{Current: b, Secrets: s1})))
	require.NoError(t, ensure(true, IssuerCheck{Current: a, Secrets: s1}))

	err = ensure(true, IssuerCheck{Current: b, Secrets: s1, Provisional: true})
	require.Error(t, err)
	assert.False(t, changed(err), "a difference during an outage is not a change")

	// One refused secret keeps the request back, and the other one free.
	assert.True(t, changed(ensure(true, IssuerCheck{Current: b, Secrets: storage.OAuthStaticSecrets{Values: []string{"s2", "s1"}}})))
	require.NoError(t, ensure(false, IssuerCheck{Current: b, Secrets: storage.OAuthStaticSecrets{Values: []string{"s2"}}}))

	// The opt-out ignores the declared issuer, never the address.
	renamed := a
	renamed.Issuer = "https://other.example"
	assert.True(t, changed(ensure(true, IssuerCheck{Current: renamed, Secrets: s1})))
	require.NoError(t, ensure(true, IssuerCheck{Current: renamed, Secrets: s1, Skip: true}))
	assert.True(t, changed(ensure(true, IssuerCheck{Current: b, Secrets: s1, Skip: true})))
}

// A configured metadata address is compared as written: the other spelling can
// be another document.
func TestBindingMatches_ConfiguredAddressIsExact(t *testing.T) {
	at := func(target string, src IssuerSource) storage.OAuthIssuerBinding {
		return bindingOf("https://as.example", target, src)
	}
	assert.False(t, BindingMatches(at("https://m.example/t", IssuerSourceConfigured), at("https://m.example/t/", IssuerSourceConfigured), false))
	assert.True(t, BindingMatches(at("https://m.example/t", IssuerSourceConfigured), at("https://m.example/t", IssuerSourceConfigured), false))
	assert.True(t, BindingMatches(at("https://m.example/t", IssuerSourceDiscovered), at("https://m.example/t/", IssuerSourceDiscovered), false))
}
