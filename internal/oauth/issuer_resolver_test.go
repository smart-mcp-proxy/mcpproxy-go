package oauth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
)

// resolverFixture is an MCP server whose well-known paths answer as the test
// says. It records requests carrying MCP-Protocol-Version: mcp-go sends that
// header on every metadata request of its own, mcpproxy never does.
type resolverFixture struct {
	srv     *httptest.Server
	prmAS   atomic.Value // string: authorization_servers entry; "" = PRM is a 404
	mu      sync.Mutex
	status  map[string]int    // path -> status of a failing document
	bodies  map[string]string // path -> document
	library []string
}

func newResolverFixture(t *testing.T) *resolverFixture {
	t.Helper()
	resetDiscoveryStateForTest(t)
	f := &resolverFixture{status: map[string]int{}, bodies: map[string]string{}}
	f.prmAS.Store("")
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("MCP-Protocol-Version") != "" {
			f.library = append(f.library, r.Method+" "+r.URL.Path)
		}
		if st := f.status[r.URL.Path]; st != 0 {
			w.WriteHeader(st)
			return
		}
		if b, ok := f.bodies[r.URL.Path]; ok {
			_, _ = w.Write([]byte(b))
			return
		}
		switch {
		case r.URL.Path == "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/.well-known/oauth-protected-resource/mcp" && f.prmAS.Load() != "":
			_, _ = fmt.Fprintf(w, `{"resource":"%s/mcp","authorization_servers":[%q]}`, f.srv.URL, f.prmAS.Load())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *resolverFixture) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *resolverFixture) doc(issuer string) string {
	return fmt.Sprintf(`{"issuer":%q,"authorization_endpoint":"%[2]s/login","token_endpoint":"%[2]s/exchange","authorization_response_iss_parameter_supported":true}`, issuer, f.srv.URL)
}

// metadata builds the OAuth config and asks mcp-go for the metadata, as a
// login or a refresh does.
func (f *resolverFixture) handler(t *testing.T, name string, o *config.OAuthConfig) (*transport.OAuthHandler, *Snapshot, func() *Snapshot) {
	t.Helper()
	stopCallbackServer(t, name)
	cfg, err := createOAuthConfigInternal(defaultEnv(), &config.ServerConfig{Name: name, URL: f.srv.URL + "/mcp", OAuth: o}, setupTestStorage(t), nil, zap.NewNop())
	require.NoError(t, err)
	h := transport.NewOAuthHandler(*cfg)
	h.SetBaseURL(f.srv.URL + "/mcp")
	return h, ConfigSnapshot(cfg), func() *Snapshot { return ConfigSnapshot(cfg) }
}

// D0: discovery has one owner. Whatever discovery finds, mcp-go is given an
// explicit metadata URL that the wrapper answers, so the library sends no
// metadata request of its own.
func TestResolver_LibraryNeverRunsOwnCandidateLoop(t *testing.T) {
	origin := func(f *resolverFixture) string { return f.srv.URL }
	for name, tc := range map[string]struct {
		setup  func(f *resolverFixture)
		o      *config.OAuthConfig
		source IssuerSource // "" = the metadata is refused
		token  string
	}{
		"discovered":                           {func(f *resolverFixture) { f.bodies[wkAS] = f.doc(f.srv.URL) }, nil, IssuerSourceDiscovered, "/exchange"},
		"no document, no PRM":                  {func(*resolverFixture) {}, nil, IssuerSourceFallback, "/token"},
		"no document, PRM names an origin":     {func(f *resolverFixture) { f.prmAS.Store(origin(f)) }, nil, IssuerSourceFallback, "/token"},
		"no document, PRM names a path issuer": {func(f *resolverFixture) { f.prmAS.Store(origin(f) + "/tenant") }, nil, "", ""},
		"authorization server is failing":      {func(f *resolverFixture) { f.status[wkAS] = http.StatusServiceUnavailable }, nil, "", ""},
		"PRM is failing": {func(f *resolverFixture) {
			f.status["/.well-known/oauth-protected-resource/mcp"] = http.StatusBadGateway
		}, nil, "", ""},
		"incomplete document":            {func(f *resolverFixture) { f.bodies[wkAS] = fmt.Sprintf(`{"issuer":%q}`, f.srv.URL) }, nil, "", ""},
		"document of the wrong shape":    {func(f *resolverFixture) { f.bodies[wkAS] = `{"token_endpoint":7}` }, nil, "", ""},
		"MCP server is failing":          {func(f *resolverFixture) { f.status["/mcp"] = http.StatusServiceUnavailable }, nil, "", ""},
		"MCP server sends no challenge":  {func(f *resolverFixture) { f.status["/mcp"] = http.StatusBadRequest }, nil, IssuerSourceFallback, "/token"},
		"web page instead of a document": {func(f *resolverFixture) { f.bodies[wkAS] = "<html></html>" }, nil, IssuerSourceFallback, "/token"},
		"one override, no document":      {func(*resolverFixture) {}, &config.OAuthConfig{TokenEndpoint: "http://127.0.0.1:1/t"}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResolverFixture(t)
			tc.setup(f)
			h, _, snapshot := f.handler(t, "lib-"+strings.ReplaceAll(strings.ReplaceAll(name, " ", "-"), ",", ""), tc.o)
			meta, err := h.GetServerMetadata(context.Background())
			assert.Empty(t, f.library, "mcp-go sent a metadata request of its own")
			if tc.source == "" {
				require.Error(t, err)
				assert.Nil(t, snapshot())
				return
			}
			require.NoError(t, err)
			require.NotNil(t, snapshot())
			assert.Equal(t, tc.source, snapshot().Expected.Source)
			assert.Equal(t, f.srv.URL, meta.Issuer)
			assert.Equal(t, f.srv.URL+tc.token, meta.TokenEndpoint)
			assert.Equal(t, meta.TokenEndpoint, snapshot().TokenEndpoint)
			assert.Equal(t, meta.AuthorizationEndpoint, snapshot().AuthorizationEndpoint)
			assert.Equal(t, meta.RegistrationEndpoint, snapshot().RegistrationEndpoint)
		})
	}
}

// FR-004a: origin-level defaults were never authorised by a path issuer. The
// config is still built, so a stored access token that is still valid works;
// a login or a refresh fails with the discovery code.
func TestResolver_NoFallbackForPathIssuer(t *testing.T) {
	f := newResolverFixture(t)
	f.prmAS.Store(f.srv.URL + "/tenant")
	_, err := ResolveASMetadata(defaultEnv(), &config.ServerConfig{Name: "path-fb", URL: f.srv.URL + "/mcp"}, zap.NewNop())
	require.Error(t, err)
	assert.Equal(t, diagnostics.OAuthDiscoveryFailed, diagnostics.Classify(err, diagnostics.ClassifierHints{}))

	h, snap, _ := f.handler(t, "path-fb", nil)
	assert.Nil(t, snap)
	_, err = h.GetServerMetadata(context.Background())
	require.Error(t, err)
	assert.Equal(t, diagnostics.OAuthDiscoveryFailed, diagnostics.Classify(err, diagnostics.ClassifierHints{}))
}

// An outage while the config is built is not "no metadata exists": the
// handler takes its snapshot once the server answers, and keeps it.
func TestResolver_SnapshotTakenAfterOutageThenKept(t *testing.T) {
	f := newResolverFixture(t)
	f.set(func() { f.status[wkAS] = http.StatusServiceUnavailable })
	h, snap, snapshot := f.handler(t, "outage", nil)
	require.Nil(t, snap)
	_, err := h.GetServerMetadata(context.Background())
	require.Error(t, err)

	f.set(func() { delete(f.status, wkAS); f.bodies[wkAS] = f.doc(f.srv.URL) })
	globalDiscoveryCache = newDiscoveryCache(time.Now) // the failure TTL passed
	meta, err := h.GetServerMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, f.srv.URL+"/exchange", meta.TokenEndpoint)
	first := snapshot()
	require.NotNil(t, first)
	assert.True(t, first.Expected.IssSupported)

	f.set(func() { f.bodies[wkAS] = strings.ReplaceAll(f.doc(f.srv.URL), "/exchange", "/moved") })
	globalDiscoveryCache = newDiscoveryCache(time.Now)
	h.SetProtectedResourceMetadataURL("") // makes mcp-go read the metadata again
	_, err = h.GetServerMetadata(context.Background())
	require.NoError(t, err)
	assert.Same(t, first, snapshot(), "a live handler keeps its snapshot")
}

// The lazily taken snapshot does not depend on the context the config was
// built in, which ends with the connection attempt.
func TestResolver_LateSnapshotIgnoresBuildContext(t *testing.T) {
	f := newResolverFixture(t)
	tenantDoc := wkAS + "/tenant"
	f.prmAS.Store(f.srv.URL + "/tenant")
	f.status["/mcp"] = http.StatusBadRequest // no 401, so only the well-known PRM names the issuer
	f.status[tenantDoc] = http.StatusServiceUnavailable
	stopCallbackServer(t, "late-ctx")
	ctx, cancel := context.WithCancel(context.Background())
	cfg, err := createOAuthConfigInternal(Env{Ctx: ctx}, &config.ServerConfig{Name: "late-ctx", URL: f.srv.URL + "/mcp"}, setupTestStorage(t), nil, zap.NewNop())
	require.NoError(t, err)
	cancel()
	f.set(func() { delete(f.status, tenantDoc); f.bodies[tenantDoc] = f.doc(f.srv.URL + "/tenant") })
	globalDiscoveryCache = newDiscoveryCache(time.Now)
	_, err = transport.NewOAuthHandler(*cfg).GetServerMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, IssuerSourceDiscovered, ConfigSnapshot(cfg).Expected.Source)
}

// Endpoint overrides are applied once, before the snapshot is frozen, and the
// served document and the snapshot agree.
func TestResolver_OverridesAreInTheSnapshot(t *testing.T) {
	f := newResolverFixture(t)
	f.bodies[wkAS] = f.doc(f.srv.URL)
	h, snap, _ := f.handler(t, "ov-snap", &config.OAuthConfig{TokenEndpoint: "https://login.example/t"})
	require.NotNil(t, snap)
	assert.Equal(t, IssuerSourceDiscovered, snap.Expected.Source)
	assert.Equal(t, "https://login.example/t", snap.TokenEndpoint)
	assert.Equal(t, f.srv.URL+"/login", snap.AuthorizationEndpoint)
	meta, err := h.GetServerMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, snap.TokenEndpoint, meta.TokenEndpoint)
}

// A document built from both overrides is final for its handler: the real one
// appearing later does not replace it.
func TestResolver_SyntheticIsFrozen(t *testing.T) {
	f := newResolverFixture(t)
	o := &config.OAuthConfig{AuthorizationEndpoint: f.srv.URL + "/a", TokenEndpoint: f.srv.URL + "/t"}
	h, snap, _ := f.handler(t, "synth", o)
	require.NotNil(t, snap)
	assert.Equal(t, IssuerSourceSynthetic, snap.Expected.Source)
	f.set(func() { f.bodies[wkAS] = f.doc(f.srv.URL) })
	globalDiscoveryCache = newDiscoveryCache(time.Now)
	meta, err := h.GetServerMetadata(context.Background())
	require.NoError(t, err)
	assert.False(t, meta.AuthorizationResponseIssParameterSupported, "still the synthetic document")
}

// FR-006: a refused document ends every path that reads it. No consumer goes
// on to other endpoints, and the config build stops.
func TestResolver_ScopeAndLoginValidatorPathsTerminal(t *testing.T) {
	f := newResolverFixture(t)
	f.prmAS.Store(f.srv.URL)
	f.bodies[wkAS] = f.doc("https://evil.example")
	sc := &config.ServerConfig{Name: "terminal", URL: f.srv.URL + "/mcp"}

	_, err := ResolveASMetadata(defaultEnv(), sc, zap.NewNop())
	requireMetadataMismatch(t, err, true)
	_, err = discoverASScopesCached(defaultEnv(), sc, overridesFromConfig(sc), f.srv.URL, zap.NewNop())
	requireMetadataMismatch(t, err, true)
	_, err = ValidateOAuthMetadataForServer(defaultEnv(), sc, 5*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), string(diagnostics.OAuthMetadataIssuerMismatch))
	stopCallbackServer(t, sc.Name)
	cfg, err := createOAuthConfigInternal(defaultEnv(), sc, setupTestStorage(t), nil, zap.NewNop())
	requireMetadataMismatch(t, err, true)
	assert.Nil(t, cfg)
}

// An SSE server does not answer the POST probe with 401 and sends its challenge
// on GET, as the transport will see it. The metadata it names there is used,
// not a guess.
func TestResolver_ChallengeOnGetOnlyServer(t *testing.T) {
	for _, postStatus := range []int{http.StatusMethodNotAllowed, http.StatusInternalServerError} {
		t.Run(http.StatusText(postStatus), func(t *testing.T) {
			resetDiscoveryStateForTest(t)
			var base string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/sse" && r.Method == http.MethodGet:
					w.Header().Add("WWW-Authenticate", `Basic realm="x"`)
					w.Header().Add("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/custom-prm"`, base))
					w.WriteHeader(http.StatusUnauthorized)
				case r.URL.Path == "/sse":
					w.WriteHeader(postStatus)
				case r.URL.Path == "/custom-prm":
					_, _ = fmt.Fprintf(w, `{"resource":"%[1]s/sse","authorization_servers":["%[1]s/tenant"]}`, base)
				case r.URL.Path == wkAS+"/tenant":
					_, _ = fmt.Fprintf(w, `{"issuer":"%[1]s/tenant","authorization_endpoint":"%[1]s/a","token_endpoint":"%[1]s/t"}`, base)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			base = srv.URL
			snap, err := ResolveASMetadata(defaultEnv(), &config.ServerConfig{Name: "sse-get", URL: base + "/sse"}, zap.NewNop())
			require.NoError(t, err)
			assert.Equal(t, IssuerSourceDiscovered, snap.Expected.Source)
			assert.Equal(t, base+"/t", snap.TokenEndpoint)
		})
	}
}

// Another origin's challenge says nothing about this server: the GET probe does
// not follow a redirect there, and the endpoints are not guessed either.
func TestResolver_GetProbeStaysOnOrigin(t *testing.T) {
	resetDiscoveryStateForTest(t)
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sse" && r.Method == http.MethodGet:
			http.Redirect(w, r, other.URL+"/sse", http.StatusTemporaryRedirect)
		case r.URL.Path == "/sse":
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	snap, err := ResolveASMetadata(defaultEnv(), &config.ServerConfig{Name: "sse-redirect", URL: srv.URL + "/sse"}, zap.NewNop())
	require.Error(t, err)
	assert.Nil(t, snap)
	assert.Zero(t, hits.Load())
}

// RFC 9728 §3.3: metadata advertised on the GET probe is used only when it is
// about this server, as mcp-go required when it read that challenge itself.
func TestResolver_GetProbeMetadataForAnotherResource(t *testing.T) {
	resetDiscoveryStateForTest(t)
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sse" && r.Method == http.MethodGet:
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/custom-prm"`, base))
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/sse":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case r.URL.Path == "/custom-prm":
			_, _ = fmt.Fprintf(w, `{"resource":"https://other.example/sse","authorization_servers":["%s/tenant"]}`, base)
		case r.URL.Path == wkAS+"/tenant":
			_, _ = fmt.Fprintf(w, `{"issuer":"%[1]s/tenant","authorization_endpoint":"%[1]s/a","token_endpoint":"%[1]s/t"}`, base)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	base = srv.URL
	snap, err := ResolveASMetadata(defaultEnv(), &config.ServerConfig{Name: "sse-other", URL: base + "/sse"}, zap.NewNop())
	require.Error(t, err)
	assert.Nil(t, snap)
}
