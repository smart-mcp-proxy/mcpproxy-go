package configimport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// importHTTPOAuth imports type "http" servers with these oauth blocks and
// returns their configs and warnings by server name.
func importHTTPOAuth(t *testing.T, blocks map[string]string) (ConfigFormat, map[string]*config.OAuthConfig, map[string]string) {
	t.Helper()
	var entries []string
	for name, oauth := range blocks {
		entries = append(entries, fmt.Sprintf(`%q: {"type": "http", "url": "https://example.com/%s", "oauth": %s}`, name, name, oauth))
	}
	result, err := Import([]byte(`{"mcpServers": {`+strings.Join(entries, ",")+`}}`), nil)
	require.NoError(t, err)
	require.Len(t, result.Imported, len(blocks), "failed: %v", result.Failed)

	oauth := map[string]*config.OAuthConfig{}
	warnings := map[string]string{}
	for _, s := range result.Imported {
		assert.Equal(t, "http", s.Server.Protocol)
		oauth[s.Server.Name] = s.Server.OAuth
		warnings[s.Server.Name] = strings.Join(s.Warnings, "\n")
	}
	return result.Format, oauth, warnings
}

func TestImport_GeminiHTTPOAuth(t *testing.T) {
	format, oauth, warnings := importHTTPOAuth(t, map[string]string{"remote": `{
		"enabled": true, "clientId": "c", "clientSecret": "s", "scopes": ["read"],
		"redirectUri": "http://localhost:7777/oauth2callback",
		"authorizationUrl": "https://auth.example.com/authorize", "tokenUrl": "https://auth.example.com/token"
	}`})

	assert.Equal(t, FormatGemini, format)
	assert.Equal(t, &config.OAuthConfig{
		ClientID: "c", ClientSecret: "s", Scopes: []string{"read"},
		RedirectURI:           "http://localhost:7777/oauth2callback",
		AuthorizationEndpoint: "https://auth.example.com/authorize",
		TokenEndpoint:         "https://auth.example.com/token",
	}, oauth["remote"])
	assert.NotContains(t, warnings["remote"], "dropped")
}

// The secret must not quietly go somewhere else than the file says.
func TestImport_GeminiOAuthUnusableEndpointIsWarnedAbout(t *testing.T) {
	_, oauth, warnings := importHTTPOAuth(t, map[string]string{"remote": `{
		"enabled": true, "clientId": "c", "clientSecret": "s", "redirectUri": "http://localhost:7777/cb",
		"authorizationUrl": 42, "tokenUrl": "http://user:hunter2@auth.example.com/token"
	}`})

	assert.Equal(t, &config.OAuthConfig{
		ClientID: "c", RedirectURI: "http://localhost:7777/cb",
	}, oauth["remote"], "a rejected tokenUrl drops clientSecret so it is not sent to a discovered endpoint")
	assert.Contains(t, warnings["remote"], "oauth.authorizationUrl is not usable by mcpproxy and was dropped")
	assert.Contains(t, warnings["remote"], "oauth.tokenUrl is not usable by mcpproxy and was dropped")
	assert.Contains(t, warnings["remote"], "oauth.clientSecret was also dropped")
	assert.NotContains(t, warnings["remote"], "hunter2")
}

// A Gemini block can turn OAuth on without a client ID. The provider then
// registers the client. Auto-detection used to read that file as Claude Code,
// drop the oauth block, and import a bare url in the same file as HTTP.
func TestImport_GeminiDynamicOAuthKeepsScopesAndSiblingTransport(t *testing.T) {
	content := []byte(`{"mcpServers":{
		"a": {"type": "http", "url": "https://example.com/mcp", "oauth": {"enabled": true, "scopes": ["read"], "redirectUri": "http://localhost:7777/oauth2callback"}},
		"b": {"url": "https://example.com/events"}
	}}`)
	result, err := Import(content, nil)
	require.NoError(t, err)
	require.Equal(t, FormatGemini, result.Format)
	require.Len(t, result.Imported, 2, "failed: %v", result.Failed)

	byName := map[string]*ImportedServer{}
	for _, s := range result.Imported {
		byName[s.Server.Name] = s
	}
	require.NotNil(t, byName["a"])
	require.NotNil(t, byName["b"])
	assert.Equal(t, "http", byName["a"].Server.Protocol)
	require.NotNil(t, byName["a"].Server.OAuth, "dynamic OAuth block was dropped")
	assert.Equal(t, "", byName["a"].Server.OAuth.ClientID)
	assert.Equal(t, []string{"read"}, byName["a"].Server.OAuth.Scopes)
	assert.Equal(t, "http://localhost:7777/oauth2callback", byName["a"].Server.OAuth.RedirectURI)
	assert.Equal(t, "sse", byName["b"].Server.Protocol)
}

// Gemini ignores a block without "enabled": true, so such a file keeps the
// client ID by staying with the Claude Code parser.
func TestImport_HTTPOAuthNotEnabledKeepsClientID(t *testing.T) {
	for name, block := range map[string]string{
		"absent": `{"clientId": "c", "redirectUri": "http://localhost:7777/cb"}`,
		"false":  `{"enabled": false, "clientId": "c"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, oauth, _ := importHTTPOAuth(t, map[string]string{"remote": block})
			require.NotNil(t, oauth["remote"])
			assert.Equal(t, "c", oauth["remote"].ClientID)
		})
	}
}

// One server written the Gemini way must not cost another one its settings.
func TestImport_HTTPOAuthMixedFile(t *testing.T) {
	for name, tt := range map[string]struct {
		other string
		want  *config.OAuthConfig
	}{
		"scopes string": {`{"clientId": "b", "scopes": "read"}`, &config.OAuthConfig{ClientID: "b", Scopes: []string{"read"}}},
		"metadata url": {
			`{"authServerMetadataUrl": "https://auth.example.com/meta"}`,
			&config.OAuthConfig{Scopes: []string{}, AuthServerMetadataURL: "https://auth.example.com/meta"},
		},
		"client id only": {`{"clientId": "b"}`, &config.OAuthConfig{ClientID: "b", Scopes: []string{}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, oauth, _ := importHTTPOAuth(t, map[string]string{
				"a": `{"enabled": true, "clientId": "a"}`,
				"b": tt.other,
			})
			require.NotNil(t, oauth["a"])
			assert.Equal(t, "a", oauth["a"].ClientID)
			assert.Equal(t, tt.want, oauth["b"])
		})
	}
}

func TestImport_GeminiDroppedRedirectURIWarningRedactsUserinfoAndQuery(t *testing.T) {
	_, oauth, warnings := importHTTPOAuth(t, map[string]string{"remote": `{
		"enabled": true,
		"redirectUri": "https://user:supersecret@auth.example.com:8443/cb?token=tok123#frag"
	}`})

	require.NotNil(t, oauth["remote"])
	assert.Empty(t, oauth["remote"].RedirectURI)
	assert.Contains(t, warnings["remote"], "auth.example.com:8443")
	assert.Contains(t, warnings["remote"], "dropped")
	assert.NotContains(t, warnings["remote"], "supersecret")
	assert.NotContains(t, warnings["remote"], "user:")
	assert.NotContains(t, warnings["remote"], "tok123")
	assert.NotContains(t, warnings["remote"], "frag")
}

func TestImport_GeminiMalformedSiblingOAuthSkipsWithWarning(t *testing.T) {
	content := []byte(`{"mcpServers":{
		"good": {"type": "http", "url": "https://example.com/good", "oauth": {"enabled": true, "scopes": ["read"]}},
		"bad":  {"type": "http", "url": "https://example.com/bad", "oauth": "not-an-object"}
	}}`)
	result, err := Import(content, nil)
	require.NoError(t, err)
	require.Equal(t, FormatGemini, result.Format)
	require.Len(t, result.Imported, 2, "failed: %v", result.Failed)

	byName := map[string]*ImportedServer{}
	for _, s := range result.Imported {
		byName[s.Server.Name] = s
	}
	require.NotNil(t, byName["good"])
	require.NotNil(t, byName["good"].Server.OAuth)
	assert.Equal(t, []string{"read"}, byName["good"].Server.OAuth.Scopes)

	require.NotNil(t, byName["bad"])
	assert.Nil(t, byName["bad"].Server.OAuth)
	assert.Contains(t, strings.Join(byName["bad"].Warnings, "\n"), "oauth field is malformed")
}

func TestImport_GeminiDynamicOAuthDropsUnusedClientSecret(t *testing.T) {
	_, oauth, warnings := importHTTPOAuth(t, map[string]string{"remote": `{
		"enabled": true,
		"clientSecret": "${env:MISSING_SECRET}",
		"scopes": ["read"]
	}`})

	require.NotNil(t, oauth["remote"])
	assert.Empty(t, oauth["remote"].ClientID)
	assert.Empty(t, oauth["remote"].ClientSecret)
	assert.Equal(t, []string{"read"}, oauth["remote"].Scopes)
	assert.Contains(t, warnings["remote"], "oauth.clientSecret was dropped")
	assert.NotContains(t, warnings["remote"], "MISSING_SECRET")
}

func TestImport_GeminiStandaloneSSEWithDynamicOAuth(t *testing.T) {
	content := []byte(`{"mcpServers":{
		"sse-only": {"type": "sse", "url": "https://example.com/sse", "oauth": {"enabled": true, "scopes": ["read"]}}
	}}`)
	result, err := Import(content, nil)
	require.NoError(t, err)
	require.Equal(t, FormatGemini, result.Format)
	require.Len(t, result.Imported, 1, "failed: %v", result.Failed)

	s := result.Imported[0].Server
	assert.Equal(t, "sse", s.Protocol)
	require.NotNil(t, s.OAuth)
	assert.Equal(t, []string{"read"}, s.OAuth.Scopes)
}

func TestImport_GeminiOAuthRejectedAuthorizationURLKeepsClientSecretWithValidTokenURL(t *testing.T) {
	_, oauth, warnings := importHTTPOAuth(t, map[string]string{"remote": `{
		"enabled": true, "clientId": "c", "clientSecret": "topsecret-val",
		"authorizationUrl": 42, "tokenUrl": "https://auth.example.com/token"
	}`})

	assert.Equal(t, &config.OAuthConfig{
		ClientID: "c", ClientSecret: "topsecret-val", TokenEndpoint: "https://auth.example.com/token",
	}, oauth["remote"])
	assert.Contains(t, warnings["remote"], "oauth.authorizationUrl is not usable by mcpproxy and was dropped")
	assert.NotContains(t, warnings["remote"], "oauth.clientSecret was also dropped")
	assert.NotContains(t, warnings["remote"], "topsecret-val")
}

func TestImport_GeminiOAuthStringEnabledOnSiblingDoesNotVeto(t *testing.T) {
	format, oauth, warnings := importHTTPOAuth(t, map[string]string{
		"a": `{"enabled": true, "scopes": ["read"]}`,
		"b": `{"enabled": "yes", "clientId": "b"}`,
	})

	assert.Equal(t, FormatGemini, format)
	require.NotNil(t, oauth["a"])
	assert.Equal(t, []string{"read"}, oauth["a"].Scopes)
	assert.Nil(t, oauth["b"])
	assert.Contains(t, warnings["b"], "oauth field is malformed")
}
