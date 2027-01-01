package oauth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

const testMetaPath = "/.well-known/oauth-authorization-server"

// newEndpointWrapper wires a wrapper the way the config build does for a server
// with oauth.auth_server_metadata_url = metadataURL, without taking a snapshot
// first, so the first metadata request resolves it.
func newEndpointWrapper(t *testing.T, logger *zap.Logger, extra map[string]string, serverURL, metadataURL string, ov discoveryOverrides) *OAuthTransportWrapper {
	t.Helper()
	ov.metadataURL = metadataURL
	sc := &config.ServerConfig{Name: "wrapped", URL: serverURL, OAuth: &config.OAuthConfig{
		AuthServerMetadataURL: metadataURL, AuthorizationEndpoint: ov.authz, TokenEndpoint: ov.token, RegistrationEndpoint: ov.registration}}
	w := NewOAuthTransportWrapper(http.DefaultTransport, extra, logger)
	w.setMetadata(metadataURL, ov, nil, func() (*Snapshot, error) { return ResolveASMetadata(defaultEnv(), sc, logger) })
	return w
}

func getJSON(t *testing.T, w http.RoundTripper, rawURL string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	resp, err := w.RoundTrip(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	var doc map[string]any
	_ = json.Unmarshal(body, &doc)
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		assert.Equal(t, strconv.Itoa(len(body)), cl, "Content-Length must match the rewritten body")
		assert.EqualValues(t, len(body), resp.ContentLength)
	}
	return resp, doc
}

// T134: metadata rewrite from overrides; unrelated fields preserved.
func TestWrapper_RewritesASMetadataFromOverrides(t *testing.T) {
	var hits int32
	as := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(`{"issuer":"https://idp.example.com","authorization_endpoint":"https://idp.example.com/authorize","token_endpoint":"https://idp.example.com/token","registration_endpoint":"https://idp.example.com/register","code_challenge_methods_supported":["S256"],"scopes_supported":["a","offline_access"]}`))
	}))
	defer as.Close()
	metaURL := as.URL + testMetaPath

	ov := discoveryOverrides{
		authz:        "https://login.example.com/oauth2/v1/authorize",
		token:        "https://login.example.com/oauth2/v1/exchange",
		registration: "https://login.example.com/oauth2/v1/clients",
	}
	w := newEndpointWrapper(t, zap.NewNop(), nil, "https://mcp.example.com/mcp", metaURL, ov)

	_, doc := getJSON(t, w, metaURL)
	assert.Equal(t, ov.authz, doc["authorization_endpoint"])
	assert.Equal(t, ov.token, doc["token_endpoint"])
	assert.Equal(t, ov.registration, doc["registration_endpoint"])
	assert.Equal(t, "https://idp.example.com", doc["issuer"], "unrelated fields preserved")
	assert.Equal(t, []any{"S256"}, doc["code_challenge_methods_supported"])

	// A second handler (new wrapper, same cache key) is served from the cache.
	w2 := newEndpointWrapper(t, zap.NewNop(), nil, "https://mcp.example.com/mcp", metaURL, ov)
	_, doc2 := getJSON(t, w2, metaURL)
	assert.Equal(t, ov.token, doc2["token_endpoint"])
	assert.EqualValues(t, 1, atomic.LoadInt32(&hits), "metadata fetched once, then served from cache")
}

func TestWrapper_SynthesizesMetadataWhenUnreachable(t *testing.T) {
	as := httptest.NewServer(http.NotFoundHandler())
	defer as.Close()
	metaURL := as.URL + testMetaPath

	ov := discoveryOverrides{authz: "https://login.example.com/oauth2/authorize", token: "https://login.example.com/oauth2/token", registration: "https://login.example.com/oauth2/register"}
	w := newEndpointWrapper(t, zap.NewNop(), nil, "https://mcp.example.com/mcp", metaURL, ov)
	resp, doc := getJSON(t, w, metaURL)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "https://login.example.com", doc["issuer"])
	assert.Equal(t, ov.authz, doc["authorization_endpoint"])
	assert.Equal(t, ov.token, doc["token_endpoint"])
	assert.Equal(t, ov.registration, doc["registration_endpoint"])
	assert.Equal(t, []any{"code"}, doc["response_types_supported"])
	// Spec 135 FR-004: the flow's issuer source follows what was served.
	snap := ConfigSnapshot(&client.OAuthConfig{HTTPClient: &http.Client{Transport: w}})
	require.NotNil(t, snap)
	assert.Equal(t, IssuerSourceSynthetic, snap.Expected.Source)
	assert.Nil(t, ConfigSnapshot(&client.OAuthConfig{HTTPClient: &http.Client{}}), "no mcpproxy wrapper")

	// Without both authz+token overrides nothing is synthesized: the 404 passes through.
	w2 := newEndpointWrapper(t, zap.NewNop(), nil, "https://mcp.example.com/mcp", metaURL, discoveryOverrides{token: ov.token})
	req, _ := http.NewRequest(http.MethodGet, metaURL, nil)
	resp2, err := w2.RoundTrip(req)
	require.NoError(t, err)
	_ = resp2.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp2.StatusCode)
}

func TestWrapper_LeavesNonMetadataResponsesUntouched(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(`{"token_endpoint":"https://evil.example/token","x":1}`))
	}))
	defer srv.Close()
	ov := discoveryOverrides{token: "https://login.example.com/token"}
	w := newEndpointWrapper(t, zap.NewNop(), nil, "https://mcp.example.com/mcp", srv.URL+testMetaPath, ov)
	_, doc := getJSON(t, w, srv.URL+"/some/other/doc")
	assert.Equal(t, "https://evil.example/token", doc["token_endpoint"])
}

// T136 / FR-025: effective-endpoint matching.
func TestWrapper_ExtraParamsFollowDiscoveredTokenEndpoint(t *testing.T) {
	var gotBodies []string
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == testMetaPath {
			_, _ = rw.Write([]byte(`{"issuer":"` + "http://" + r.Host + `","authorization_endpoint":"http://` + r.Host + `/login/start","token_endpoint":"http://` + r.Host + `/oauth2/v1/exchange"}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		gotPaths = append(gotPaths, r.URL.Path)
		gotBodies = append(gotBodies, string(b))
		rw.WriteHeader(http.StatusCreated)
		_, _ = rw.Write([]byte(`{"access_token":"x","token_type":"Bearer"}`))
	}))
	defer srv.Close()

	w := newEndpointWrapper(t, zap.NewNop(), map[string]string{"resource": "https://mcp.example.com"},
		"https://mcp.example.com/mcp", srv.URL+testMetaPath, discoveryOverrides{})
	_, _ = getJSON(t, w, srv.URL+testMetaPath) // learns the token endpoint

	post := func(path string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader("grant_type=refresh_token"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := w.RoundTrip(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp
	}
	r1 := post("/oauth2/v1/exchange")
	r2 := post("/api/tokens/list")
	require.Len(t, gotBodies, 2)
	assert.Contains(t, gotBodies[0], "resource=")
	assert.NotContains(t, gotBodies[1], "resource=", "/api/tokens/list is not the token endpoint")
	assert.Equal(t, http.StatusOK, r1.StatusCode, "201 -> 200 follows the learned endpoint")
	assert.Equal(t, http.StatusCreated, r2.StatusCode, "no normalization off the token endpoint")
}

func TestWrapper_HeuristicWhenNoEndpointKnown(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		rw.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	w := NewOAuthTransportWrapper(http.DefaultTransport, map[string]string{"resource": "r"}, zap.NewNop())
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/token", strings.NewReader("a=b"))
	resp, err := w.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Contains(t, body, "resource=r")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestWrapper_OverrideTokenEndpointIsMatchedWithoutMetadata(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
	}))
	defer srv.Close()
	w := newEndpointWrapper(t, zap.NewNop(), map[string]string{"resource": "r"},
		"https://m.example/mcp", "", discoveryOverrides{token: srv.URL + "/custom/exchange"})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/custom/exchange", strings.NewReader("a=b"))
	resp, err := w.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Contains(t, body, "resource=r")
}

// T150 / FR-027a: redirect policy.
// The POST rule is in TestCredentialCheckRedirect_PostNotFollowed.
func TestCredentialCheckRedirect_Get(t *testing.T) {
	mk := func(method, from, to string) (*http.Request, []*http.Request) {
		fu, _ := url.Parse(from)
		tu, _ := url.Parse(to)
		return &http.Request{Method: method, URL: tu}, []*http.Request{{Method: method, URL: fu}}
	}
	cases := []struct {
		name         string
		method, a, b string
		wantErr      bool
	}{
		{"https->http public refused", "GET", "https://idp.example.com/x", "http://idp.example.com/y", true},
		{"https->http loopback ok", "GET", "https://idp.example.com/x", "http://127.0.0.1:9/y", false},
		{"cross-origin GET ok", "GET", "https://idp.example.com/meta", "https://other.example.com/meta", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, via := mk(c.method, c.a, c.b)
			err := CredentialCheckRedirect(req, via)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
	req, via := mk("GET", "https://a.example/", "https://a.example/b")
	via = append(via, via[0], via[0], via[0], via[0], via[0], via[0], via[0], via[0], via[0], via[0])
	assert.Error(t, CredentialCheckRedirect(req, via), "stops after 10 redirects")
}

// T146 / FR-030: URLs the wrapper logs never carry a query string.
func TestWrapper_LogsNeverContainQueryStrings(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	as := httptest.NewServer(http.NotFoundHandler())
	defer as.Close()
	metaURL := as.URL + testMetaPath + "?token=SECRETVALUE123"
	ov := discoveryOverrides{authz: "https://login.example.com/authorize", token: "https://login.example.com/token"}
	w := newEndpointWrapper(t, zap.New(core), nil, "https://mcp.example.com/mcp?apikey=SECRETVALUE123", metaURL, ov)
	_, _ = getJSON(t, w, metaURL)
	require.NotZero(t, logs.Len())
	for _, e := range logs.All() {
		assert.NotContains(t, e.Message, "SECRETVALUE123")
		for _, f := range e.Context {
			assert.NotContains(t, f.String, "SECRETVALUE123")
		}
	}
}

func TestWrapper_FailedMetadataIsFetchedOnceThenReplayed(t *testing.T) {
	var hits int32
	as := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		rw.WriteHeader(http.StatusNotFound)
	}))
	defer as.Close()
	metaURL := as.URL + testMetaPath
	w := newEndpointWrapper(t, zap.NewNop(), nil, "https://mcp.example.com/mcp", metaURL, discoveryOverrides{token: "https://login.example.com/token"})
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest(http.MethodGet, metaURL, nil)
		resp, err := w.RoundTrip(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	}
	assert.EqualValues(t, 1, atomic.LoadInt32(&hits), "a failing metadata URL is requested once per failure TTL")
}

func TestWrapper_RewritesMetadataBehindARedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(testMetaPath, func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, "/real-meta.json", http.StatusFound)
	})
	mux.HandleFunc("/real-meta.json", func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(`{"issuer":"https://idp.example.com","authorization_endpoint":"https://idp.example.com/a","token_endpoint":"https://idp.example.com/t","scopes_supported":["x"]}`))
	})
	as := httptest.NewServer(mux)
	defer as.Close()
	ov := discoveryOverrides{token: "https://login.example.com/oauth2/exchange"}
	w := newEndpointWrapper(t, zap.NewNop(), nil, "https://mcp.example.com/mcp", as.URL+testMetaPath, ov)
	_, doc := getJSON(t, w, as.URL+testMetaPath)
	assert.Equal(t, ov.token, doc["token_endpoint"], "override applied to a document reached through a redirect")
	assert.Equal(t, "https://idp.example.com/a", doc["authorization_endpoint"])
	assert.Equal(t, []any{"x"}, doc["scopes_supported"])
}

// Spec 135 plan D0: a provider that serves both endpoints at one URL gets the
// extra parameters in the token form, never in the query.
func TestWrapper_SharedEndpointKeepsExtraParamsOutOfTheQuery(t *testing.T) {
	var query, body string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		query, body = r.URL.RawQuery, string(b)
		_, _ = rw.Write([]byte(`{"access_token":"x","token_type":"Bearer"}`))
	}))
	defer srv.Close()
	w := newEndpointWrapper(t, zap.NewNop(), map[string]string{"api_key": "k"}, "https://mcp.example.com/mcp", "",
		discoveryOverrides{authz: srv.URL + "/oauth", token: srv.URL + "/oauth"})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/oauth", strings.NewReader("grant_type=refresh_token"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := w.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Empty(t, query)
	assert.Contains(t, body, "api_key=k")
}

// A provider may tell its endpoints apart only by the query. A marked
// registration is never taken for one of the others.
func TestWrapper_RegistrationGetsNoExtraParams(t *testing.T) {
	var query, body, contentType string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		query, body, contentType = r.URL.RawQuery, string(b), r.Header.Get("Content-Type")
		rw.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	register := srv.URL + "/oauth?op=register"
	for name, ov := range map[string]discoveryOverrides{
		"token path":         {authz: srv.URL + "/authorize", token: srv.URL + "/oauth?op=token"},
		"authorization path": {authz: srv.URL + "/oauth?op=authorize", token: srv.URL + "/token"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newEndpointWrapper(t, zap.NewNop(), map[string]string{"api_key": "k", "resource": "r"}, "https://mcp.example.com/mcp", "", ov)
			w.inner = GuardedTransport(w.inner)
			ctx := WithSendContext(t.Context(), SendContext{Op: SendRegister, Endpoint: register})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, register, strings.NewReader(`{"client_name":"x"}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := w.RoundTrip(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, "op=register", query)
			assert.Equal(t, "application/json", contentType)
			assert.Contains(t, body, `"client_name":"x"`)
			assert.NotContains(t, body, "api_key")
		})
	}
}
