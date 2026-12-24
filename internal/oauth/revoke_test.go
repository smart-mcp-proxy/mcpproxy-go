package oauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

const (
	revokeTestRefresh = "rt-secret-value-1234567890"
	revokeTestAccess  = "at-secret-value-1234567890"
	revokeTestSecret  = "cs-secret-value-1234567890"
)

// revokeAS is a fake authorization server: metadata at
// /.well-known/oauth-authorization-server and a revocation endpoint whose
// behaviour each test sets.
type revokeAS struct {
	srv        *httptest.Server
	mu         sync.Mutex
	forms      []url.Values
	basicAuth  []bool
	handler    func(w http.ResponseWriter, r *http.Request)
	revokePath string // "" = metadata lists no revocation_endpoint
	revokeURL  string // overrides the advertised revocation_endpoint
	// authMethods is revocation_endpoint_auth_methods_supported (nil: omitted).
	authMethods []string
}

func newRevokeAS(t *testing.T) *revokeAS {
	t.Helper()
	as := &revokeAS{revokePath: "/revoke"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		doc := map[string]any{
			"issuer":                   as.srv.URL,
			"authorization_endpoint":   as.srv.URL + "/authorize",
			"token_endpoint":           as.srv.URL + "/token",
			"response_types_supported": []string{"code"},
		}
		if as.authMethods != nil {
			doc["revocation_endpoint_auth_methods_supported"] = as.authMethods
		}
		switch {
		case as.revokeURL != "":
			doc["revocation_endpoint"] = as.revokeURL
		case as.revokePath != "":
			doc["revocation_endpoint"] = as.srv.URL + as.revokePath
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		_, _, basic := r.BasicAuth()
		as.mu.Lock()
		as.forms = append(as.forms, r.PostForm)
		as.basicAuth = append(as.basicAuth, basic)
		h := as.handler
		as.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	as.srv = httptest.NewServer(mux)
	t.Cleanup(as.srv.Close)
	return as
}

func (as *revokeAS) requests() []url.Values {
	as.mu.Lock()
	defer as.mu.Unlock()
	return append([]url.Values(nil), as.forms...)
}

// serverConfig points the server at the fake AS through
// auth_server_metadata_url, so no protected-resource preflight runs.
func (as *revokeAS) serverConfig(name string) *config.ServerConfig {
	return &config.ServerConfig{
		Name:     name,
		URL:      as.srv.URL + "/mcp/" + name,
		Protocol: "http",
		OAuth:    &config.OAuthConfig{AuthServerMetadataURL: as.srv.URL + "/.well-known/oauth-authorization-server"},
	}
}

func liveRecord() *storage.OAuthTokenRecord {
	return &storage.OAuthTokenRecord{
		AccessToken:  revokeTestAccess,
		RefreshToken: revokeTestRefresh,
		ExpiresAt:    time.Now().Add(time.Hour),
		ClientID:     "dcr-client",
	}
}

func taken(rec *storage.OAuthTokenRecord) storage.LoggedOutOAuthToken {
	return storage.LoggedOutOAuthToken{Record: rec}
}

func TestRevokeLoggedOutToken_ConfirmedPublicClient(t *testing.T) {
	as := newRevokeAS(t)
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("pub"), taken(liveRecord()), nil)

	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	assert.Equal(t, strings.TrimPrefix(as.srv.URL, "http://"), res.Endpoint)
	reqs := as.requests()
	require.Len(t, reqs, 2)
	assert.Equal(t, revokeTestRefresh, reqs[0].Get("token"))
	assert.Equal(t, "refresh_token", reqs[0].Get("token_type_hint"))
	assert.Equal(t, revokeTestAccess, reqs[1].Get("token"))
	assert.Equal(t, "access_token", reqs[1].Get("token_type_hint"))
	for _, f := range reqs {
		assert.Equal(t, "dcr-client", f.Get("client_id"))
		_, hasSecret := f["client_secret"]
		assert.False(t, hasSecret, "a public client sends no secret")
	}
}

func TestRevokeLoggedOutToken_ConfidentialClientUsesClientSecretPost(t *testing.T) {
	as := newRevokeAS(t)
	rec := liveRecord()
	rec.ClientSecret = revokeTestSecret
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("conf"), taken(rec), nil)
	require.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	for i, f := range as.requests() {
		assert.Equal(t, "dcr-client", f.Get("client_id"))
		assert.Equal(t, revokeTestSecret, f.Get("client_secret"))
		assert.False(t, as.basicAuth[i])
	}
}

func TestRevokeLoggedOutToken_StaticClientOverridesStoredRegistration(t *testing.T) {
	as := newRevokeAS(t)
	sc := as.serverConfig("static")
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = "static-secret"
	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil)
	require.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	for _, f := range as.requests() {
		assert.Equal(t, "static-client", f.Get("client_id"))
		assert.Equal(t, "static-secret", f.Get("client_secret"))
	}
}

func TestRevokeLoggedOutToken_ExpiredAccessTokenIsNotSent(t *testing.T) {
	as := newRevokeAS(t)
	rec := liveRecord()
	rec.ExpiresAt = time.Now().Add(-time.Minute)
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("expired"), taken(rec), nil)
	require.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	reqs := as.requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "refresh_token", reqs[0].Get("token_type_hint"))
}

func TestRevokeLoggedOutToken_OnlyExpiredAccessTokenIsSkipped(t *testing.T) {
	as := newRevokeAS(t)
	rec := liveRecord()
	rec.RefreshToken = ""
	rec.ExpiresAt = time.Now().Add(-time.Minute)
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("nolive"), taken(rec), nil)
	assert.Equal(t, contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: "no_live_token"}, res)
	assert.Empty(t, as.requests())
}

func TestRevokeLoggedOutToken_Unsupported(t *testing.T) {
	as := newRevokeAS(t)
	as.revokePath = ""
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("unsupported"), taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocation{Status: contracts.TokenRevocationUnsupported, Detail: "no_revocation_endpoint"}, res)
}

func TestRevokeLoggedOutToken_DiscoveredWithoutMetadataOverride(t *testing.T) {
	as := newRevokeAS(t)
	sc := as.serverConfig("discovered")
	sc.OAuth = nil // the RFC 8414 preflight on the server's origin finds the document
	sc.URL = as.srv.URL
	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	assert.Len(t, as.requests(), 2)
}

func TestRevokeLoggedOutToken_EndpointErrorResponse(t *testing.T) {
	as := newRevokeAS(t)
	as.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"unsupported_token_type","echo":"` + revokeTestRefresh + `"}`))
	}
	core, logs := observer.New(zapcore.DebugLevel)
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("err"), taken(liveRecord()), zap.New(core))
	assert.Equal(t, contracts.TokenRevocationFailed, res.Status)
	assert.Equal(t, "refresh_token: http_status_400", res.Detail)
	assertNoSecrets(t, res, logs)
}

func TestRevokeLoggedOutToken_Timeout(t *testing.T) {
	old := revocationTimeout
	revocationTimeout = 300 * time.Millisecond
	t.Cleanup(func() { revocationTimeout = old })
	as := newRevokeAS(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	as.handler = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	start := time.Now()
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("slow"), taken(liveRecord()), nil)
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.Equal(t, contracts.TokenRevocationFailed, res.Status)
	assert.Equal(t, "refresh_token: timeout", res.Detail)
}

func TestRevokeLoggedOutToken_RedirectIsNotFollowed(t *testing.T) {
	as := newRevokeAS(t)
	var hits int
	var mu sync.Mutex
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	as.handler = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
	}
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("redirect"), taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocationFailed, res.Status)
	assert.Equal(t, "refresh_token: redirect_refused", res.Detail)
	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, hits, "the token must not be re-sent to the redirect target")
}

func TestRevokeLoggedOutToken_PlainHTTPEndpointRefused(t *testing.T) {
	as := newRevokeAS(t)
	as.revokeURL = "http://revoke.example.com/revoke"
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("plainhttp"), taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocation{Status: contracts.TokenRevocationFailed, Detail: "insecure_endpoint"}, res)
	assert.Empty(t, as.requests())
}

func TestCheckRevocationEndpoint(t *testing.T) {
	cases := map[string]string{
		"https://as.example.com/revoke":    "",
		"http://127.0.0.1:9/revoke":        "",
		"http://localhost:9/revoke":        "",
		"http://[::1]:9/revoke":            "",
		"http://as.example.com/revoke":     "insecure_endpoint",
		"https://user:pw@as.example.com/r": "invalid_endpoint",
		"https://as.example.com/r#frag":    "invalid_endpoint",
		"ftp://as.example.com/r":           "invalid_endpoint",
		"/relative":                        "invalid_endpoint",
		"https:opaque":                     "invalid_endpoint",
	}
	for raw, want := range cases {
		_, got := checkRevocationEndpoint(raw)
		assert.Equal(t, want, got, raw)
	}
}

func TestRevokeLoggedOutToken_MetadataUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	sc := &config.ServerConfig{Name: "nometa", URL: srv.URL + "/mcp", OAuth: &config.OAuthConfig{AuthServerMetadataURL: srv.URL + "/missing"}}
	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocation{Status: contracts.TokenRevocationFailed, Detail: "metadata_unavailable"}, res)
}

func TestRevokeLoggedOutToken_UnreadableAndMissingRecords(t *testing.T) {
	as := newRevokeAS(t)
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("unreadable"), storage.LoggedOutOAuthToken{Unreadable: true}, nil)
	assert.Equal(t, contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: "token_unreadable"}, res)
	res = RevokeLoggedOutToken(Env{}, as.serverConfig("none"), storage.LoggedOutOAuthToken{}, nil)
	assert.Equal(t, contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: "no_token"}, res)
	assert.Empty(t, as.requests())
}

func TestRevokeLoggedOutToken_LogsHostOnly(t *testing.T) {
	as := newRevokeAS(t)
	rec := liveRecord()
	rec.ClientSecret = revokeTestSecret
	core, logs := observer.New(zapcore.DebugLevel)
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("logs"), taken(rec), zap.New(core))
	require.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	assertNoSecrets(t, res, logs)
	var sawLine bool
	for _, e := range logs.All() {
		if e.Message == "OAuth logout: upstream token revocation" {
			sawLine = true
			assert.Equal(t, res.Endpoint, e.ContextMap()["endpoint_host"])
		}
	}
	assert.True(t, sawLine)
}

func assertNoSecrets(t *testing.T, res contracts.TokenRevocation, logs *observer.ObservedLogs) {
	t.Helper()
	b, _ := json.Marshal(res)
	all := string(b)
	for _, e := range logs.All() {
		all += e.Message
		for k, v := range e.ContextMap() {
			all += k + "=" + revokeJSON(v)
		}
	}
	for _, s := range []string{revokeTestRefresh, revokeTestAccess, revokeTestSecret, "unsupported_token_type", "/revoke"} {
		assert.NotContains(t, all, s)
	}
}

func revokeJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestRevokeLoggedOutToken_BasicOnlyRevocationEndpoint(t *testing.T) {
	as := newRevokeAS(t)
	as.authMethods = []string{"client_secret_basic"}
	rec := liveRecord()
	rec.ClientSecret = revokeTestSecret
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("basic"), taken(rec), nil)
	require.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	for i, f := range as.requests() {
		assert.True(t, as.basicAuth[i], "client_secret_basic when it is the only listed method")
		_, hasSecret := f["client_secret"]
		assert.False(t, hasSecret)
		_, hasID := f["client_id"]
		assert.False(t, hasID)
	}
}

func TestRevocationAuthMethod(t *testing.T) {
	assert.Equal(t, "", revocationAuthMethod("", []string{"client_secret_basic"}), "public client")
	assert.Equal(t, "client_secret_post", revocationAuthMethod("s", nil))
	assert.Equal(t, "client_secret_post", revocationAuthMethod("s", []string{"client_secret_basic", "client_secret_post"}))
	assert.Equal(t, "client_secret_basic", revocationAuthMethod("s", []string{"client_secret_basic"}))
	assert.Equal(t, "client_secret_post", revocationAuthMethod("s", []string{"private_key_jwt"}))
}

// With an oauth.token_endpoint override the refresh token only ever goes to
// that origin; a revocation endpoint elsewhere is refused.
func TestRevokeLoggedOutToken_TokenEndpointOverrideOriginMismatch(t *testing.T) {
	as := newRevokeAS(t)
	other := newRevokeAS(t)
	as.revokeURL = other.srv.URL + "/revoke"
	sc := as.serverConfig("override")
	sc.OAuth.TokenEndpoint = as.srv.URL + "/token"
	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocationFailed, res.Status)
	assert.Equal(t, "endpoint_origin_mismatch", res.Detail)
	assert.Empty(t, other.requests())

	as.revokeURL = ""
	same := as.serverConfig("override-same")
	same.OAuth.TokenEndpoint = as.srv.URL + "/token"
	res = RevokeLoggedOutToken(Env{}, same, taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status, "same origin as the override is fine")
}

func TestRevokeLoggedOutToken_AccessTokenTriedAfterRefreshFailure(t *testing.T) {
	as := newRevokeAS(t)
	as.handler = func(w http.ResponseWriter, r *http.Request) {
		if r.PostForm.Get("token_type_hint") == "refresh_token" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("partial"), taken(liveRecord()), nil)
	assert.Equal(t, "refresh_token: http_status_503", res.Detail)
	assert.Len(t, as.requests(), 2)
}

// No methods listed: a 401 to client_secret_post is retried once with Basic
// (RFC 8414's default), and Basic is kept for the access token.
func TestRevokeLoggedOutToken_UnlistedMethodFallsBackToBasicOn401(t *testing.T) {
	as := newRevokeAS(t)
	as.handler = func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); ok {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}
	rec := liveRecord()
	rec.ClientSecret = revokeTestSecret
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("fallback"), taken(rec), nil)
	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	assert.Len(t, as.requests(), 3, "post, then basic for the refresh token; basic for the access token")
	as.mu.Lock()
	defer as.mu.Unlock()
	assert.Equal(t, []bool{false, true, true}, as.basicAuth)
}

func TestRevokeLoggedOutToken_PublicClient401IsNotRetried(t *testing.T) {
	as := newRevokeAS(t)
	as.handler = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("pub401"), taken(liveRecord()), nil)
	assert.Equal(t, "refresh_token: http_status_401", res.Detail)
	assert.Len(t, as.requests(), 2, "one request per token, no Basic retry without a secret")
}

func TestRevokeLoggedOutToken_UnlistedMethodFallsBackToBasicOn400InvalidClient(t *testing.T) {
	as := newRevokeAS(t)
	as.handler = func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); ok {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}
	rec := liveRecord()
	rec.ClientSecret = revokeTestSecret
	res := RevokeLoggedOutToken(Env{}, as.serverConfig("fallback400"), taken(rec), nil)
	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	assert.Len(t, as.requests(), 3)
}

// Issue #2396: an unresolved oauth.client_secret used to be posted as the
// literal reference text. Revocation must not send that, and the local
// logout still stands.
func TestRevokeLoggedOutToken_UnresolvedClientSecretIsNotSent(t *testing.T) {
	as := newRevokeAS(t)
	sc := as.serverConfig("unresolved")
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = "${keyring:missing-logout-secret}"

	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil)
	assert.Equal(t, contracts.TokenRevocationSkipped, res.Status)
	assert.Equal(t, "unresolved_secret", res.Detail)
	assert.Empty(t, as.requests(), "the literal secret reference must not be sent")
}

// Issue #2396: the guard used the unanchored secret.IsSecretRef, so a
// successfully resolved client secret whose own value merely contains a
// ${type:name} substring was mistaken for an unresolved reference. When the
// caller carries a clean resolution verdict, such a value must be sent.
func TestRevokeLoggedOutToken_ResolvedSecretContainingRefPatternIsSent(t *testing.T) {
	as := newRevokeAS(t)
	sc := as.serverConfig("resolved-pattern")
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = "rotated-${env:OTHER_TOKEN}-value"

	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil,
		WithUnresolvedClientCredentials(UnresolvedClientCredentials{}))
	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status,
		"a resolved secret that only contains a reference pattern must still be revoked")
	reqs := as.requests()
	require.Len(t, reqs, 2, "refresh and access token are both revoked")
	assert.Equal(t, "rotated-${env:OTHER_TOKEN}-value", reqs[0].Get("client_secret"))
	assert.Equal(t, "static-client", reqs[0].Get("client_id"))
}

// Case 1 from review: without a verdict the resolution is unverified, so the
// conservative substring check stays in force and a partly unresolved value
// is refused even though it is not one complete reference.
func TestRevokeLoggedOutToken_NoVerdictKeepsSubstringGuard(t *testing.T) {
	for _, secret := range []string{"prefix-${env:X}", "${env:X}-suffix", "${env:missing}"} {
		as := newRevokeAS(t)
		sc := as.serverConfig("unverified")
		sc.OAuth.ClientID = "static-client"
		sc.OAuth.ClientSecret = secret

		res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil)
		assert.Equal(t, contracts.TokenRevocationSkipped, res.Status, secret)
		assert.Equal(t, "unresolved_secret", res.Detail, secret)
		assert.Empty(t, as.requests(), secret)
	}
}

// Case 2 from review: the persisted/stored pair is not described by the
// config verdict, so it is checked on its own even when a verdict is present
// and the config has no static client.
func TestRevokeLoggedOutToken_StoredPairIsCheckedDespiteVerdict(t *testing.T) {
	for _, storedSecret := range []string{"${env:X}", "prefix-${env:X}"} {
		as := newRevokeAS(t)
		sc := as.serverConfig("stored")
		// OAuth block exists but names no static client, so the record pair is used.
		rec := liveRecord()
		rec.ClientID = "dcr-client"
		rec.ClientSecret = storedSecret

		res := RevokeLoggedOutToken(Env{}, sc, taken(rec), nil,
			WithUnresolvedClientCredentials(UnresolvedClientCredentials{}))
		assert.Equal(t, contracts.TokenRevocationSkipped, res.Status, storedSecret)
		assert.Equal(t, "unresolved_secret", res.Detail, storedSecret)
		assert.Empty(t, as.requests(), storedSecret)
	}
}

// A nil option must not panic.
func TestRevokeLoggedOutToken_NilOptionIsIgnored(t *testing.T) {
	as := newRevokeAS(t)
	sc := as.serverConfig("nil-opt")
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = revokeTestSecret

	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil, nil)
	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status)
}

// The expansion-error field paths map to the two OAuth credentials.
func TestUnresolvedClientCredentialsFromExpansion(t *testing.T) {
	errs := []secret.SecretExpansionError{
		{FieldPath: "URL"},
		{FieldPath: "OAuth.ClientID"},
		{FieldPath: "Headers[Authorization]"},
		{FieldPath: "OAuth.ClientSecret"},
		{FieldPath: "OAuth.Scopes"},
	}
	got := UnresolvedClientCredentialsFromExpansion(errs)
	assert.True(t, got.ClientID)
	assert.True(t, got.ClientSecret)

	none := UnresolvedClientCredentialsFromExpansion([]secret.SecretExpansionError{{FieldPath: "URL"}})
	assert.False(t, none.ClientID)
	assert.False(t, none.ClientSecret)
}

// The resolver verdict is authoritative: a field expansion that failed is
// skipped even when the retained value no longer matches the loose pattern.
func TestRevokeLoggedOutToken_CarriedUnresolvedVerdictSkips(t *testing.T) {
	as := newRevokeAS(t)
	sc := as.serverConfig("carried-skip")
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = "literal-credential-text"

	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil,
		WithUnresolvedClientCredentials(UnresolvedClientCredentials{ClientSecret: true}))
	assert.Equal(t, contracts.TokenRevocationSkipped, res.Status)
	assert.Equal(t, "unresolved_secret", res.Detail)
	assert.Empty(t, as.requests())
}

// A successful resolution carries a clear verdict, so a secret whose resolved
// value is itself exactly a ${type:name}-shaped string is sent rather than
// re-inspected and rejected.
func TestRevokeLoggedOutToken_CarriedResolvedVerdictSendsRefShapedValue(t *testing.T) {
	as := newRevokeAS(t)
	sc := as.serverConfig("carried-resolved")
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = "${env:LOOKS_LIKE_REF}"

	res := RevokeLoggedOutToken(Env{}, sc, taken(liveRecord()), nil,
		WithUnresolvedClientCredentials(UnresolvedClientCredentials{}))
	assert.Equal(t, contracts.TokenRevocationRevoked, res.Status)
	reqs := as.requests()
	require.Len(t, reqs, 2)
	assert.Equal(t, "${env:LOOKS_LIKE_REF}", reqs[0].Get("client_secret"))
}
