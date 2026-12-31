package oauth

import (
	"errors"
	"fmt"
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

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
)

// issuerFixture is an MCP server plus an authorization server on one listener.
// Every authorization server document is declared by the test, so the issuer a
// document names is independent of the URL it is served at.
type issuerFixture struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits []string

	prmAS     string            // authorization_servers entry; "" = no PRM at all
	docs      map[string]string // escaped path -> declared issuer ("-" = field absent)
	redirects map[string]string // escaped path -> absolute URL
}

func newIssuerFixture(t *testing.T) *issuerFixture {
	t.Helper()
	resetDiscoveryStateForTest(t)
	f := &issuerFixture{docs: map[string]string{}, redirects: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		f.mu.Lock()
		f.hits = append(f.hits, r.Method+" "+p)
		f.mu.Unlock()
		base := "http://" + r.Host
		if to, ok := f.redirects[p]; ok {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		if iss, ok := f.docs[p]; ok {
			field := ""
			switch {
			case strings.HasPrefix(iss, `"`):
				field = iss + "," // raw members
			case iss != "-":
				field = fmt.Sprintf(`"issuer":%q,`, iss)
			}
			_, _ = fmt.Fprintf(w, `{%s"authorization_endpoint":"%s/authorize","token_endpoint":"%s/token","registration_endpoint":"%s/register","scopes_supported":["read"]}`, field, base, base, base)
			return
		}
		switch {
		case p == "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		case p == "/.well-known/oauth-protected-resource/mcp" && f.prmAS != "":
			_, _ = fmt.Fprintf(w, `{"resource":"%s/mcp","authorization_servers":[%q],"scopes_supported":["read"]}`, base, f.prmAS)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *issuerFixture) hit(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.hits {
		if h == "GET "+path {
			return true
		}
	}
	return false
}

func (f *issuerFixture) build(t *testing.T, name string, o *config.OAuthConfig) (string, bool, error) {
	t.Helper()
	stopCallbackServer(t, name)
	cfg, err := createOAuthConfigInternal(defaultEnv(), &config.ServerConfig{Name: name, URL: f.srv.URL + "/mcp", OAuth: o}, setupTestStorage(t), nil, zap.NewNop())
	if cfg == nil {
		return "", false, err
	}
	return cfg.AuthServerMetadataURL, MetadataIssuerWaived(cfg), err
}

func requireMetadataMismatch(t *testing.T, err error, overridable bool) {
	t.Helper()
	var mm *MetadataIssuerMismatchError
	require.ErrorAs(t, err, &mm)
	assert.Equal(t, overridable, mm.Overridable)
	assert.Equal(t, diagnostics.OAuthMetadataIssuerMismatch, diagnostics.Classify(err, diagnostics.ClassifierHints{}))
	assert.Equal(t, diagnostics.OAuthMetadataIssuerMismatch, diagnostics.Classify(errors.New("failed to connect: "+err.Error()), diagnostics.ClassifierHints{}), "text only")
	assert.NotContains(t, err.Error(), "evil", "the declared issuer is not shown")
}

const (
	wkAS   = "/.well-known/oauth-authorization-server"
	wkOIDC = "/.well-known/openid-configuration"
)

func TestDiscovery_Issuer_PRMOrigin(t *testing.T) {
	for _, slash := range []string{"", "/"} {
		f := newIssuerFixture(t)
		f.prmAS = f.srv.URL
		f.docs[wkAS] = f.srv.URL + slash
		got, waived, err := f.build(t, "iss-origin", nil)
		require.NoError(t, err)
		assert.Equal(t, f.srv.URL+wkAS, got)
		assert.False(t, waived)
	}

	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	f.docs[wkAS] = "https://evil.example"
	f.docs[wkOIDC] = f.srv.URL // never reached: a mismatch ends discovery
	_, _, err := f.build(t, "iss-origin-bad", nil)
	requireMetadataMismatch(t, err, true)
	assert.False(t, f.hit(wkOIDC), "no further candidate after a mismatch")
}

func TestDiscovery_Issuer_PRMPath(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL + "/tenant"
	f.docs[wkAS+"/tenant"] = f.srv.URL + "/tenant"
	got, _, err := f.build(t, "iss-path", nil)
	require.NoError(t, err)
	assert.Equal(t, f.srv.URL+wkAS+"/tenant", got)

	// Another tenant of the same host is another issuer.
	f = newIssuerFixture(t)
	f.prmAS = f.srv.URL + "/tenant"
	f.docs[wkAS+"/tenant"] = f.srv.URL + "/other"
	_, _, err = f.build(t, "iss-path-bad", nil)
	requireMetadataMismatch(t, err, true)
}

// A PRM path issuer never falls back to the origin's document.
func TestDiscovery_Issuer_OriginOnlyForPath(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL + "/tenant"
	f.docs[wkAS] = f.srv.URL
	url, doc, _, err := findWorkingMetadataDoc(defaultEnv(), f.prmAS, issuerPolicy{named: true}, 5*time.Second)
	require.Error(t, err)
	assert.Empty(t, url)
	assert.Nil(t, doc)
	assert.False(t, f.hit(wkAS))
}

// With no PRM the MCP URL stands for the issuer: its path form and its origin
// are both derived from it, whichever well-known URL answers.
func TestDiscovery_Issuer_Fallback(t *testing.T) {
	for name, tc := range map[string]struct {
		path, issuerPath string
		ok               bool
	}{
		"origin document":                    {wkAS, "", true},
		"path document names the MCP URL":    {wkAS + "/mcp", "/mcp", true},
		"path document names the MCP origin": {wkAS + "/mcp", "", true},
		"origin document names the MCP URL":  {wkAS, "/mcp", false},
		"path document names another path":   {wkAS + "/mcp", "/evil", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssuerFixture(t)
			f.docs[tc.path] = f.srv.URL + tc.issuerPath
			got, _, err := f.build(t, "iss-fallback", nil)
			if !tc.ok {
				requireMetadataMismatch(t, err, true)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, f.srv.URL+tc.path, got)
		})
	}
}

func TestDiscovery_Issuer_OIDCOnly(t *testing.T) {
	for _, path := range []string{wkOIDC + "/tenant", "/tenant" + wkOIDC} {
		f := newIssuerFixture(t)
		f.prmAS = f.srv.URL + "/tenant"
		f.docs[path] = f.prmAS
		got, _, err := f.build(t, "iss-oidc", nil)
		require.NoError(t, err)
		assert.Equal(t, f.srv.URL+path, got)
	}
}

func TestDiscovery_Issuer_Missing(t *testing.T) {
	skip := true
	for _, o := range []*config.OAuthConfig{nil, {SkipIssuerValidation: &skip}} {
		f := newIssuerFixture(t)
		f.prmAS = f.srv.URL
		f.docs[wkAS] = "-"
		_, _, err := f.build(t, "iss-missing", o)
		requireMetadataMismatch(t, err, false)
	}
}

func TestDiscovery_AmbiguousIssuerRefused(t *testing.T) {
	for _, bad := range []string{"/a%2Fb", "/a%2fb", "/a/../b", "/a/%2e%2e/b", "/.", "/t/.well-known/openid-configuration", "/%2ewell-known/x", "/t?x=1", "/t?", "/t#f"} {
		_, err := metadataCandidates("https://h.example"+bad, true)
		requireMetadataMismatch(t, err, false)
	}
	// An MCP URL is not an issuer anyone named: only its origin is used then.
	c, err := metadataCandidates("https://h.example/a%2Fb?token=x", false)
	require.NoError(t, err)
	require.NotEmpty(t, c)
	for _, x := range c {
		assert.Equal(t, []string{"https://h.example"}, x.issuers)
		assert.NotContains(t, x.url, "token")
	}
}

func TestDiscovery_EscapedPathSiblingNotAccepted(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL + "/a%2Fb"
	f.docs[wkAS+"/a/b"] = f.srv.URL + "/a%2Fb"
	_, _, err := f.build(t, "iss-sibling", nil)
	requireMetadataMismatch(t, err, false)
	assert.False(t, f.hit(wkAS+"/a/b"))

	c, err := metadataCandidates("https://h.example/a%20b", true)
	require.NoError(t, err)
	for _, x := range c {
		assert.Contains(t, x.url, "/a%20b")
	}
}

func TestMetadata_CrossOriginRedirectRefused(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the redirect target was contacted: %s", r.URL)
	}))
	defer other.Close()
	skip := true
	for name, o := range map[string]func(base string) *config.OAuthConfig{
		"discovered":     func(string) *config.OAuthConfig { return nil },
		"skip":           func(string) *config.OAuthConfig { return &config.OAuthConfig{SkipIssuerValidation: &skip} },
		"configured URL": func(b string) *config.OAuthConfig { return &config.OAuthConfig{AuthServerMetadataURL: b + wkAS} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssuerFixture(t)
			f.prmAS = f.srv.URL
			f.redirects[wkAS] = other.URL + wkAS
			_, _, err := f.build(t, "iss-redirect", o(f.srv.URL))
			requireMetadataMismatch(t, err, false)
		})
	}

	// A same-origin redirect is followed.
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	f.redirects[wkAS] = f.srv.URL + "/moved"
	f.docs["/moved"] = f.srv.URL
	_, _, err := f.build(t, "iss-redirect-same", nil)
	require.NoError(t, err)
}

// FR-007: one policy's cached result never answers the other's lookup.
func TestDiscovery_PolicyPartition(t *testing.T) {
	skip := true
	relaxed := &config.OAuthConfig{SkipIssuerValidation: &skip}
	for _, order := range [][]*config.OAuthConfig{{nil, relaxed, nil}, {relaxed, nil, relaxed}} {
		f := newIssuerFixture(t)
		f.prmAS = f.srv.URL
		f.docs[wkAS] = "https://evil.example"
		for _, o := range order {
			got, waived, err := f.build(t, "iss-partition", o)
			if o == nil {
				requireMetadataMismatch(t, err, true)
				continue
			}
			require.NoError(t, err)
			assert.Equal(t, f.srv.URL+wkAS, got)
			assert.True(t, waived)
		}
	}
}

// The opt-out does not mark a login whose metadata matched.
func TestSkip_MatchingMetadataIsNotWaived(t *testing.T) {
	skip := true
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	f.docs[wkAS] = f.srv.URL
	_, waived, err := f.build(t, "iss-skip-match", &config.OAuthConfig{SkipIssuerValidation: &skip})
	require.NoError(t, err)
	assert.False(t, waived)
}

func TestSkip_MetadataMismatchThenMatchingIss_NotProtected(t *testing.T) {
	exp := ExpectedIssuer{Issuer: "https://as.example", Source: IssuerSourceDiscovered}
	q := url.Values{"code": {"c"}, "iss": {"https://as.example"}}
	d, err := DecideAuthorizationResponseIssuer(q, exp, true)
	require.NoError(t, err)
	assert.True(t, d.Protected)
	exp.MetadataWaived = true
	d, err = DecideAuthorizationResponseIssuer(q, exp, true)
	require.NoError(t, err)
	assert.False(t, d.Protected)
	assert.Equal(t, "metadata_issuer", d.Waived)
}

// FR-008: a configured URL's document may name any issuer, but must name one.
func TestConfigured_IssuerUsedAsIs(t *testing.T) {
	f := newIssuerFixture(t)
	f.docs["/custom"] = "https://idp.example"
	_, waived, err := f.build(t, "iss-configured", &config.OAuthConfig{AuthServerMetadataURL: f.srv.URL + "/custom"})
	require.NoError(t, err)
	assert.False(t, waived)

	f = newIssuerFixture(t)
	f.docs["/custom"] = "-"
	_, _, err = f.build(t, "iss-configured-none", &config.OAuthConfig{AuthServerMetadataURL: f.srv.URL + "/custom"})
	requireMetadataMismatch(t, err, false)
}

// Endpoint overrides do not turn a refused document into a synthetic one.
func TestDiscovery_MismatchHasNoSyntheticFallback(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	f.docs[wkAS] = "https://evil.example"
	_, _, err := f.build(t, "iss-synth", &config.OAuthConfig{AuthorizationEndpoint: "https://login.example/a", TokenEndpoint: "https://login.example/t"})
	requireMetadataMismatch(t, err, true)
}

// A live handler keeps the document its config was built from, even after the
// shared cache was cleared and the server publishes another one.
func TestWrapper_ServesItsCapturedDocument(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	f.docs[wkAS] = f.srv.URL
	name := "iss-captured"
	stopCallbackServer(t, name)
	cfg, err := createOAuthConfigInternal(defaultEnv(), &config.ServerConfig{Name: name, URL: f.srv.URL + "/mcp"}, setupTestStorage(t), nil, zap.NewNop())
	require.NoError(t, err)

	f.docs[wkAS] = "https://evil.example"
	InvalidateDiscovery(f.srv.URL + "/mcp")
	_, doc := getJSON(t, cfg.HTTPClient.Transport, cfg.AuthServerMetadataURL)
	assert.Equal(t, f.srv.URL, doc["issuer"])
}

// A document the wrapper fetches itself is checked before it is served.
func TestDiscovery_WrapperRefillValidated(t *testing.T) {
	f := newIssuerFixture(t)
	f.docs[wkAS] = "https://evil.example"
	ov := discoveryOverrides{authz: f.srv.URL + "/a", token: f.srv.URL + "/t"}
	ep := wrapperEndpoints{serverURL: "https://mcp.example/mcp", overrides: ov, metadataURL: f.srv.URL + wkAS, issuers: []string{f.srv.URL}}
	req, err := http.NewRequest(http.MethodGet, ep.metadataURL, nil)
	require.NoError(t, err)
	resp, err := newEndpointWrapper(t, http.DefaultTransport, nil, ep).RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	requireMetadataMismatch(t, err, true)

	ep.skipIssuer = true
	w := newEndpointWrapper(t, http.DefaultTransport, nil, ep)
	resp, err = w.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.True(t, w.issuerWaived.Load())
}

// The sign-in pre-flight refuses the same document with the same reason.
func TestValidateOAuthMetadata_IssuerMismatch(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	f.docs[wkAS] = "https://evil.example"
	sc := &config.ServerConfig{Name: "iss-validate", URL: f.srv.URL + "/mcp"}
	_, err := ValidateOAuthMetadataForServer(defaultEnv(), sc, 5*time.Second)
	var me *OAuthMetadataError
	require.ErrorAs(t, err, &me)
	assert.True(t, strings.HasPrefix(me.Message, string(diagnostics.OAuthMetadataIssuerMismatch)), me.Message)
	assert.Contains(t, me.Suggestion, "skip_issuer_validation")

	skip := true
	sc.OAuth = &config.OAuthConfig{SkipIssuerValidation: &skip}
	_, err = ValidateOAuthMetadataForServer(defaultEnv(), sc, 5*time.Second)
	require.NoError(t, err)
}

// "ISSUER" decodes as the issuer too; which one counts would depend on order.
func TestDiscovery_RepeatedIssuerRefused(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	for _, name := range []string{"ISSUER", "issuer"} {
		InvalidateDiscovery(f.srv.URL + "/mcp")
		f.docs[wkAS] = fmt.Sprintf(`"issuer":"https://evil.example",%q:%q`, name, f.srv.URL)
		_, _, err := f.build(t, "iss-repeated", nil)
		requireMetadataMismatch(t, err, false)
	}
}

// An ambiguous declared issuer is refused for a configured URL and under the opt-out.
func TestDiscovery_AmbiguousDeclaredIssuerRefused(t *testing.T) {
	skip := true
	for _, declared := range []string{"https://idp.example/a%2Fb", "https://idp.example/a?x=1", "https://idp.example/a#", "not-a-url"} {
		f := newIssuerFixture(t)
		f.prmAS = f.srv.URL
		f.docs[wkAS] = declared
		_, _, err := f.build(t, "iss-amb-skip", &config.OAuthConfig{SkipIssuerValidation: &skip})
		requireMetadataMismatch(t, err, false)
		o := &config.OAuthConfig{AuthServerMetadataURL: f.srv.URL + wkAS}
		_, _, err = f.build(t, "iss-amb-conf", o)
		requireMetadataMismatch(t, err, false)
		assert.Nil(t, LastDiscovery(&config.ServerConfig{URL: f.srv.URL + "/mcp", OAuth: o}), "a refused document is not shown as discovered")
	}
}

func TestCheckMetadataIssuer_IgnoresOneTrailingSlashOnly(t *testing.T) {
	for issuer, ok := range map[string]bool{"https://h.example/t": true, "https://h.example/t/": true, "https://h.example/t//": false} {
		c, err := metadataCandidates(issuer, true)
		require.NoError(t, err)
		_, err = checkMetadataIssuer(&OAuthServerMetadata{Issuer: "https://h.example/t"}, c[0].issuers, false)
		assert.Equal(t, ok, err == nil, issuer)
	}
}

// A refusal comes before the callback server, so it leaves no listener.
func TestDiscovery_RefusalStartsNoCallbackServer(t *testing.T) {
	f := newIssuerFixture(t)
	f.prmAS = f.srv.URL
	f.docs[wkAS] = "-"
	_, _, err := f.build(t, "iss-listener", nil)
	require.Error(t, err)
	_, running := globalCallbackManager.GetCallbackServer("iss-listener")
	assert.False(t, running)
}

// The document at the URL derived from the overrides is checked with the config.
func TestDiscovery_DerivedURLCheckedBeforeHandler(t *testing.T) {
	idp := newIssuerFixture(t)
	idp.docs[wkAS] = "https://evil.example"
	f := newIssuerFixture(t)
	o := &config.OAuthConfig{TokenEndpoint: idp.srv.URL + "/t", AuthorizationEndpoint: idp.srv.URL + "/a"}
	_, _, err := f.build(t, "iss-derived", o)
	requireMetadataMismatch(t, err, true)

	skip := true
	o.SkipIssuerValidation = &skip
	got, waived, err := f.build(t, "iss-derived", o)
	require.NoError(t, err)
	assert.True(t, waived)
	assert.Equal(t, idp.srv.URL+wkAS, got)
}

// net/url lowercases a scheme; the wrapper must still recognise its URL.
func TestWrapper_RecognisesMetadataURLWithUppercaseScheme(t *testing.T) {
	doc, err := parseASMetadataDoc([]byte(`{"issuer":"https://idp.example"}`))
	require.NoError(t, err)
	w := newEndpointWrapper(t, http.DefaultTransport, nil, wrapperEndpoints{metadataURL: "HTTPS://idp.example/metadata", snapshot: doc})
	_, got := getJSON(t, w, "HTTPS://idp.example/metadata")
	assert.Equal(t, "https://idp.example", got["issuer"])
}
