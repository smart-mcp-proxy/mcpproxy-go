package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	uptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Issue #2410: a provider may quote the submitted code in its token error, and
// the login paths log and store that error.
func TestExchangeAuthorizationCode_ErrorDoesNotEchoTheCode(t *testing.T) {
	const code = "4/0AeanS0echoed-code"
	for name, body := range map[string]string{
		"OAuth error": `{"error":"invalid_grant","error_description":"unknown code ` + code + `"}`,
		"raw body":    "unknown code=" + url.QueryEscape(code),
	} {
		t.Run(name, func(t *testing.T) {
			f := newStaleDCRFixture(t, oauthserver.ErrorMode{}, "code-echo")
			h := uptransport.NewOAuthHandler(uptransport.OAuthConfig{
				ClientID:              "client",
				RedirectURI:           "http://127.0.0.1:1" + oauth.DefaultRedirectPath,
				AuthServerMetadataURL: f.srv.IssuerURL + "/.well-known/oauth-authorization-server",
				PKCEEnabled:           true,
				TokenStore:            uptransport.NewMemoryTokenStore(),
				HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost {
						return http.DefaultTransport.RoundTrip(r)
					}
					return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})},
			})
			verifier, err := uptransport.GenerateCodeVerifier()
			require.NoError(t, err)
			_, err = h.GetAuthorizationURL(context.Background(), "state", uptransport.GenerateCodeChallenge(verifier))
			require.NoError(t, err)

			_, err = exchangeForTest(context.Background(), t, f.client(t, nil), h, nil, code, "state", verifier)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unknown code")
			assert.NotContains(t, err.Error(), code)
			assert.NotContains(t, err.Error(), url.QueryEscape(code))

			var oauthErr uptransport.OAuthError
			assert.Equal(t, name == "OAuth error", errors.As(err, &oauthErr), "the provider's error stays classifiable")
		})
	}
}
