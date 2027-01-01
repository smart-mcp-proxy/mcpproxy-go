package oauth

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Spec 135 FR-010: a request that carries a code, refresh token or client
// secret follows no redirect, to the same origin or another. The caller sees
// the redirect as the token endpoint's answer. 302 and 303 count too: they
// would turn the request into a GET.
func TestCredentialCheckRedirect_PostNotFollowed(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, other := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d other origin %v", status, other), func(t *testing.T) {
				var reached atomic.Int32
				dest := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) })
				elsewhere := httptest.NewServer(dest)
				defer elsewhere.Close()
				mux := http.NewServeMux()
				mux.Handle("/moved", dest)
				mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
					to := "/moved"
					if other {
						to = elsewhere.URL + to
					}
					http.Redirect(w, r, to, status)
				})
				srv := httptest.NewServer(mux)
				defer srv.Close()

				c := &http.Client{CheckRedirect: CredentialCheckRedirect}
				resp, err := c.Post(srv.URL+"/token", "application/x-www-form-urlencoded", strings.NewReader("refresh_token=r"))
				require.NoError(t, err)
				_ = resp.Body.Close()
				assert.Equal(t, status, resp.StatusCode)
				assert.Zero(t, reached.Load(), "the redirect target was contacted")
			})
		}
	}
}

// A redirect of a token or registration request is not an OAuth answer: an
// error code in its body must not count, since invalid_client would clear the
// stored client registration. A broken Location still yields the status.
func TestWrapper_RedirectBodyIsNotAnOAuthError(t *testing.T) {
	for _, location := range []string{"/moved", "http://[broken"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}))
		metadataURL, issuer := metadataServer(t, srv.URL)
		h := transport.NewOAuthHandler(transport.OAuthConfig{
			ClientID: "cid",
			HTTPClient: &http.Client{
				Transport:     NewOAuthTransportWrapper(http.DefaultTransport, nil, zap.NewNop()),
				CheckRedirect: CredentialCheckRedirect,
			},
			AuthServerMetadataURL: metadataURL,
			CredentialsIssuer:     issuer,
		})
		_, err := h.RefreshToken(context.Background(), "r")
		srv.Close()
		require.Error(t, err)
		class, status := ClassifyRefreshError(err)
		assert.Equal(t, RefreshClassOther, class, "%v", err)
		assert.Equal(t, http.StatusTemporaryRedirect, status, "%v", err)
		assert.ErrorContains(t, err, "redirects are not followed")
	}
}

// metadataServer serves authorization server metadata whose endpoints are on
// endpoints.
func metadataServer(t *testing.T, endpoints string) (metadataURL, issuer string) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"response_types_supported":["code"]}`,
			srv.URL, endpoints+"/authorize", endpoints+"/token")
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/.well-known/oauth-authorization-server", srv.URL
}

// Discovery asks the MCP server without credentials, with a POST. A server
// that redirects /mcp to /mcp/ must still be discovered.
func TestDiscoveryProbe_FollowsRedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/mcp", http.RedirectHandler("/mcp/", http.StatusPermanentRedirect))
	mux.HandleFunc("/mcp/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	resp, err := defaultEnv().client(0).Post(srv.URL+"/mcp", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

// Every HTTP client built in the packages that send OAuth credentials states
// its redirect policy: Go's default re-sends a POST body to another host on a
// 307 or 308.
func TestOAuthHTTPClientsHaveCheckRedirect(t *testing.T) {
	clients := 0
	for _, dir := range []string{".", "../upstream/core", "../serveredition/broker"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		for _, name := range files {
			// Env.client only sends requests without credentials: discovery.
			if strings.HasSuffix(name, "_test.go") || name == "env.go" {
				continue
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, name, nil, 0)
			require.NoError(t, err)
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CompositeLit:
					if isSelector(n.Type, "http", "Client") {
						clients++
						assert.True(t, setsField(n, "CheckRedirect"), "%s: http.Client without CheckRedirect", fset.Position(n.Pos()))
					}
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "HTTPClient" {
						t.Errorf("%s: a gate's HTTPClient has no CheckRedirect; build the client here", fset.Position(n.Pos()))
					}
				case *ast.SelectorExpr:
					assert.False(t, isSelector(n, "http", "DefaultClient"), "%s: http.DefaultClient", fset.Position(n.Pos()))
				}
				return true
			})
		}
	}
	assert.GreaterOrEqual(t, clients, 5, "the scan found the clients")
}

func isSelector(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}

func setsField(lit *ast.CompositeLit, field string) bool {
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == field {
				return true
			}
		}
	}
	return false
}
