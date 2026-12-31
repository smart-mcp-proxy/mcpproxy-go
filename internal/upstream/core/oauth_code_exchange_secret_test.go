package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	uptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
)

// A token endpoint can repeat the credentials of the code exchange in its
// refusal, without a parameter name or a known secret format next to them. The
// error reaches the log, last_error and the login reply, so none may be in it.
func TestExchangeAuthorizationCode_ErrorHidesSubmittedCredentials(t *testing.T) {
	const code = "%2B%2F%2B%23splendid"
	cases := []struct {
		name, secret string
		echo         func(form url.Values) string
	}{
		{"client secret", "plain opaque words", func(f url.Values) string { return "bad credential " + f.Get("client_secret") + " given" }},
		{"form-encoded", `we<ird/"secret&+`, func(f url.Values) string { return "bad credential " + url.QueryEscape(f.Get("client_secret")) }},
		{"JSON-escaped", `we<ird/"secret&+`, func(f url.Values) string { return "bad credential " + f.Get("client_secret") }},
		{"secret containing the code", "pre " + code + " post", func(f url.Values) string { return "bad credential " + f.Get("client_secret") }},
		{"space as %20", "maple orbit+739", func(f url.Values) string {
			return "bad credential " + strings.ReplaceAll(url.QueryEscape(f.Get("client_secret")), "+", "%20")
		}},
		{"encoded secret containing the code", "+/+#splendid=pre post", func(f url.Values) string {
			return "bad credential " + url.QueryEscape(f.Get("client_secret"))
		}},
		{"extra parameter", "plain opaque words", func(url.Values) string { return "unknown key granite lantern" }},
		{"code verifier", "plain opaque words", func(f url.Values) string { return "no match for " + f.Get("code_verifier") }},
		{"code", "plain opaque words", func(f url.Values) string { return "unknown " + f.Get("code") }},
	}
	for _, tc := range cases {
		for _, asJSON := range []bool{true, false} {
			name := tc.name + "/raw body"
			if asJSON {
				name = tc.name + "/error_description"
			}
			t.Run(name, func(t *testing.T) {
				var srv *httptest.Server
				sent := make(chan url.Values, 1)
				srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/token" {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token",
							"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
						})
						return
					}
					_ = r.ParseForm()
					sent <- r.PostForm
					w.WriteHeader(http.StatusBadRequest)
					body, _ := json.Marshal(map[string]string{"error": "invalid_client", "error_description": tc.echo(r.PostForm)})
					if !asJSON {
						body = append([]byte("proxy page: "), body...)
					}
					_, _ = w.Write(body)
				}))
				t.Cleanup(srv.Close)

				h := uptransport.NewOAuthHandler(uptransport.OAuthConfig{
					ClientID: "static-client", ClientSecret: tc.secret, RedirectURI: "http://127.0.0.1:1/cb",
					AuthServerMetadataURL: srv.URL + "/.well-known/oauth-authorization-server",
					PKCEEnabled:           true, TokenStore: uptransport.NewMemoryTokenStore(),
				})
				verifier, err := uptransport.GenerateCodeVerifier()
				require.NoError(t, err)
				_, err = h.GetAuthorizationURL(t.Context(), "state-1", uptransport.GenerateCodeChallenge(verifier))
				require.NoError(t, err)
				c := &Client{logger: zap.NewNop(), config: &config.ServerConfig{
					Name: "exchange-secret", URL: srv.URL + "/mcp",
					OAuth: &config.OAuthConfig{ClientID: "static-client", ClientSecret: tc.secret,
						ExtraParams: map[string]string{"api_key": "granite lantern"}},
				}}

				_, err = exchangeForTest(context.Background(), t, c, h, nil, code, "state-1", verifier)
				require.Error(t, err)
				select {
				case form := <-sent:
					require.Equal(t, tc.secret, form.Get("client_secret"), "the secret was submitted")
				default:
					t.Fatalf("no token request was sent: %v", err)
				}
				assert.Contains(t, err.Error(), "invalid_client", "the reason stays readable")
				assert.Contains(t, err.Error(), "REDACTED")
				for _, v := range []string{tc.secret, verifier, code, "granite lantern"} {
					for _, form := range oauth.SentValueSpellings(v) {
						assert.NotContains(t, err.Error(), form)
					}
				}
				assert.NotContains(t, err.Error(), "pre")
				assert.NotContains(t, err.Error(), "post")
			})
		}
	}
}
