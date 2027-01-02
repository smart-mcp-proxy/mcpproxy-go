package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// rotatingAuthServer issues one-time refresh tokens. Reusing a refresh token
// revokes the whole grant (every access token it issued), like providers that
// implement refresh-token rotation with reuse detection.
type rotatingAuthServer struct {
	srv           *httptest.Server
	tokenRequests atomic.Int32
	mu            sync.Mutex
	currentRT     string
	valid         map[string]bool // access tokens accepted by the resource server
	n             int
	revoked       bool
	clientIDs     []string
	metadataDown  atomic.Bool
}

func newRotatingAuthServer(t *testing.T) *rotatingAuthServer {
	as := &rotatingAuthServer{currentRT: "rt-0", valid: map[string]bool{"at-0": true}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		if as.metadataDown.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 as.srv.URL,
			"authorization_endpoint": as.srv.URL + "/authorize",
			"token_endpoint":         as.srv.URL + "/token",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		as.tokenRequests.Add(1)
		// Keep the flight in progress long enough that the concurrent
		// callers overlap it instead of all arriving after it finished.
		time.Sleep(50 * time.Millisecond)
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		as.mu.Lock()
		defer as.mu.Unlock()
		as.clientIDs = append(as.clientIDs, form.Get("client_id"))
		w.Header().Set("Content-Type", "application/json")
		if as.revoked || form.Get("refresh_token") != as.currentRT {
			as.revoked = true
			as.valid = map[string]bool{}
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		as.n++
		as.currentRT = fmt.Sprintf("rt-%d", as.n)
		at := fmt.Sprintf("at-%d", as.n)
		as.valid[at] = true
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": at, "refresh_token": as.currentRT, "token_type": "Bearer", "expires_in": 3600,
		})
	})
	as.srv = httptest.NewServer(mux)
	t.Cleanup(as.srv.Close)
	return as
}

func (as *rotatingAuthServer) accepts(authz string) bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	return strings.HasPrefix(authz, "Bearer ") && as.valid[strings.TrimPrefix(authz, "Bearer ")]
}

// newProtectedMCPServer serves a Streamable HTTP MCP server that rejects any
// request whose bearer token the AS does not currently accept.
func newProtectedMCPServer(t *testing.T, as *rotatingAuthServer) *httptest.Server {
	s := server.NewMCPServer("protected", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("pong"), nil
	})
	h := server.NewStreamableHTTPServer(s)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !as.accepts(r.Header.Get("Authorization")) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestOAuthRefreshRace_OneTokenRequestPerExpiry is Spec 113 SC-001: with an
// expired token, 50 concurrent tool calls through a real mcp-go Streamable
// HTTP client plus one concurrent proactive RefreshOAuthTokenDirect produce
// exactly one refresh request, and every call succeeds.
func TestOAuthRefreshRace_OneTokenRequestPerExpiry(t *testing.T) {
	for _, tc := range []struct {
		name            string
		handlerClientID string // what createOAuthConfigInternal loaded into the handler
		wantClientID    string
	}{
		{"handler sub-path", "dcr-client", "dcr-client"},
		{"stored DCR credentials sub-path", "", "dcr-client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			as := newRotatingAuthServer(t)
			mcpSrv := newProtectedMCPServer(t, as)

			db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })

			name := strings.ReplaceAll(t.Name(), "/", "_")
			cfg := &config.ServerConfig{Name: name, URL: mcpSrv.URL, Protocol: "streamable-http"}
			key := oauth.GenerateServerKey(cfg.Name, cfg.URL)
			require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
				ServerName: key, DisplayName: cfg.Name, AccessToken: "at-0", RefreshToken: "rt-0",
				TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), ClientID: "dcr-client",
			}))

			store := oauth.NewPersistentTokenStore(cfg.Name, cfg.URL, db)
			oauthCfg := &client.OAuthConfig{
				ClientID:              tc.handlerClientID,
				TokenStore:            store,
				PKCEEnabled:           true,
				AuthServerMetadataURL: as.srv.URL + "/.well-known/oauth-authorization-server",
			}
			gate, gatedDials := countingGate()
			mcpClient := gatedOAuthClient(t, gate, mcpSrv.URL, oauthCfg)

			c := &Client{config: cfg, storage: db, logger: zap.NewNop()}
			c.gate.Store(gate)
			c.client = mcpClient
			c.bindOAuthRefresher(oauthCfg)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			require.NoError(t, mcpClient.Start(ctx))
			t.Cleanup(func() { _ = mcpClient.Close() })
			initReq := mcp.InitializeRequest{}
			initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
			initReq.Params.ClientInfo = mcp.Implementation{Name: "race-test", Version: "1"}
			_, err = mcpClient.Initialize(ctx, initReq)
			require.NoError(t, err)
			require.Equal(t, int32(0), as.tokenRequests.Load())

			// The access token expires.
			require.NoError(t, db.UpdateOAuthToken(key, func(r *storage.OAuthTokenRecord) error {
				r.ExpiresAt = time.Now().Add(-time.Second)
				return nil
			}))

			const n = 50
			var wg sync.WaitGroup
			start := make(chan struct{})
			errs := make([]error, n+1)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					req := mcp.CallToolRequest{}
					req.Params.Name = "ping"
					_, errs[i] = mcpClient.CallTool(ctx, req)
				}(i)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[n] = c.RefreshOAuthTokenDirect(ctx)
			}()
			close(start)
			wg.Wait()

			for i, e := range errs {
				assert.NoError(t, e, "caller %d", i)
			}
			assert.Equal(t, int32(1), as.tokenRequests.Load(), "exactly one refresh request per expiry")
			assert.Positive(t, gatedDials.Load(), "the MCP and token traffic ran on the gated transport")
			as.mu.Lock()
			assert.False(t, as.revoked, "the grant was never replayed")
			assert.Equal(t, []string{tc.wantClientID}, as.clientIDs, "never an empty client_id")
			as.mu.Unlock()

			rec, err := db.GetOAuthToken(key)
			require.NoError(t, err)
			assert.Equal(t, "rt-1", rec.RefreshToken)
			assert.Equal(t, "dcr-client", rec.ClientID, "DCR registration preserved")
			assert.True(t, rec.ExpiresAt.After(time.Now()))
		})
	}
}

// TestOAuthRefreshRace_LateProactiveAfterReactiveFlight is the deterministic
// form of the ordering that broke SC-001 in CI (shuffle run 37307361769): the
// proactive timer fires for the old expiry, but its RefreshOAuthTokenDirect
// only reads the record after the reactive flight already rotated the token.
// Observing the new refresh token, it used to start a second flight and
// rotate the just-minted grant again. A proactive refresh within
// oauth.MinRefreshInterval of a saved token must not reach the network.
func TestOAuthRefreshRace_LateProactiveAfterReactiveFlight(t *testing.T) {
	for _, tc := range []struct {
		name            string
		handlerClientID string
	}{
		{"handler sub-path", "dcr-client"},
		{"stored DCR credentials sub-path", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			as := newRotatingAuthServer(t)
			mcpSrv := newProtectedMCPServer(t, as)

			db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })

			name := strings.ReplaceAll(t.Name(), "/", "_")
			cfg := &config.ServerConfig{Name: name, URL: mcpSrv.URL, Protocol: "streamable-http"}
			key := oauth.GenerateServerKey(cfg.Name, cfg.URL)
			require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
				ServerName: key, DisplayName: cfg.Name, AccessToken: "at-0", RefreshToken: "rt-0",
				TokenType: "Bearer", ExpiresAt: time.Now().Add(-time.Second), ClientID: "dcr-client",
			}))

			store := oauth.NewPersistentTokenStore(cfg.Name, cfg.URL, db)
			oauthCfg := &client.OAuthConfig{
				ClientID:              tc.handlerClientID,
				TokenStore:            store,
				PKCEEnabled:           true,
				AuthServerMetadataURL: as.srv.URL + "/.well-known/oauth-authorization-server",
			}
			gate, gatedDials := countingGate()
			mcpClient := gatedOAuthClient(t, gate, mcpSrv.URL, oauthCfg)
			c := &Client{config: cfg, storage: db, logger: zap.NewNop()}
			c.gate.Store(gate)
			c.client = mcpClient
			c.bindOAuthRefresher(oauthCfg)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			// Reactive: the token store refreshes the expired token.
			tok, err := store.GetToken(ctx)
			require.NoError(t, err)
			require.Equal(t, "at-1", tok.AccessToken)
			require.Equal(t, int32(1), as.tokenRequests.Load())

			// The proactive timer for the old expiry lands afterwards.
			require.NoError(t, c.RefreshOAuthTokenDirect(ctx))
			assert.Equal(t, int32(1), as.tokenRequests.Load(), "exactly one refresh request per expiry")
			assert.Positive(t, gatedDials.Load(), "the token request ran on the gated transport")

			rec, err := db.GetOAuthToken(key)
			require.NoError(t, err)
			assert.Equal(t, "rt-1", rec.RefreshToken)
		})
	}
}

// Review round 1: a client id configured only through oauth.extra_params is
// injected into token requests by oauth.OAuthTransportWrapper; such a grant
// must stay refreshable instead of failing with ErrNoClientCredentials.
func TestOAuthRefresh_ExtraParamsClientID(t *testing.T) {
	as := newRotatingAuthServer(t)
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	name := strings.ReplaceAll(t.Name(), "/", "_")
	srvURL := "https://mcp.example.invalid/mcp"
	extra := map[string]string{"client_id": "xp-client"}
	cfg := &config.ServerConfig{Name: name, URL: srvURL, Protocol: "streamable-http", OAuth: &config.OAuthConfig{ExtraParams: extra}}
	key := oauth.GenerateServerKey(cfg.Name, cfg.URL)
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: key, DisplayName: cfg.Name, AccessToken: "at-0", RefreshToken: "rt-0",
		TokenType: "Bearer", ExpiresAt: time.Now().Add(-time.Second),
	}))
	store := oauth.NewPersistentTokenStore(cfg.Name, cfg.URL, db)
	oauthCfg := &client.OAuthConfig{
		TokenStore:            store,
		PKCEEnabled:           true,
		AuthServerMetadataURL: as.srv.URL + "/.well-known/oauth-authorization-server",
		HTTPClient:            &http.Client{Transport: oauth.NewOAuthTransportWrapper(nil, extra, zap.NewNop())},
	}
	tr, err := transport.NewStreamableHTTP(srvURL, transport.WithHTTPOAuth(*oauthCfg))
	require.NoError(t, err)
	c := &Client{config: cfg, storage: db, logger: zap.NewNop()}
	c.client = client.NewClient(tr)
	c.bindOAuthRefresher(oauthCfg)

	tok, err := store.GetToken(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "at-1", tok.AccessToken)
	as.mu.Lock()
	defer as.mu.Unlock()
	assert.Equal(t, []string{"xp-client"}, as.clientIDs)
}

// Review round 2: the stored-DCR request removes the credentials it sent
// from the error detail even when the AS echoes them without a key=value
// shape the pattern scrubber would recognise.
func TestRefreshWithStoredCredentials_RedactsEchoedCredentials(t *testing.T) {
	const rt, secret = "opaque-rt-4711", "opaque&secret<0815>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		// The secret comes back JSON-escaped (\u0026, \u003c) and URL-escaped.
		_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"rejected `+rt+
			` for client with opaque\u0026secret\u003c0815\u003e (`+url.QueryEscape(secret)+`)"}`)
	}))
	t.Cleanup(srv.Close)
	c := &Client{config: &config.ServerConfig{Name: "s"}, logger: zap.NewNop()}
	_, err := c.refreshTokenWithStoredCredentials(context.Background(), srv.URL,
		&storage.OAuthTokenRecord{RefreshToken: rt, ClientID: "cid", ClientSecret: secret})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), rt)
	assert.NotContains(t, err.Error(), secret)
	assert.NotContains(t, err.Error(), "0815", "no spelling of the secret survives")

	// A plain JSON encoder escapes only the quote: the decoded description
	// is what gets redacted.
	const quoted = `opaque"secret-4242`
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"bad opaque\"secret-4242"}`)
	}))
	t.Cleanup(srv2.Close)
	_, err = c.refreshTokenWithStoredCredentials(context.Background(), srv2.URL,
		&storage.OAuthTokenRecord{RefreshToken: rt, ClientID: "cid", ClientSecret: quoted})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "4242")
	cls, _ := oauth.ClassifyRefreshError(err)
	assert.Equal(t, oauth.RefreshClassInvalidClient, cls)
}

// Review round 3: the error code field is redacted too, and a non-JSON body
// longer than the detail cap still classifies by its RFC 6749 code.
func TestRefreshWithStoredCredentials_CodeRedactedAndLongBodyClassified(t *testing.T) {
	const rt = "opaque-rt-4711"
	body := `{"error":"` + rt + `"}`
	status := http.StatusBadRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c := &Client{config: &config.ServerConfig{Name: "s"}, logger: zap.NewNop()}
	rec := &storage.OAuthTokenRecord{RefreshToken: rt, ClientID: "cid"}
	_, err := c.refreshTokenWithStoredCredentials(context.Background(), srv.URL, rec)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), rt)

	body = "<html>" + strings.Repeat("z", 2000) + " invalid_grant</html>"
	_, err = c.refreshTokenWithStoredCredentials(context.Background(), srv.URL, rec)
	cls, _ := oauth.ClassifyRefreshError(err)
	assert.Equal(t, oauth.RefreshClassInvalidGrant, cls)

	// A 5xx gateway page that mentions a code stays transient.
	status = http.StatusBadGateway
	_, err = c.refreshTokenWithStoredCredentials(context.Background(), srv.URL, rec)
	cls, _ = oauth.ClassifyRefreshError(err)
	assert.Equal(t, oauth.RefreshClassServerError, cls)
}

// countingGate returns an open dial gate and a count of the connections it
// dialed (Spec 116 PR4, T4.17 (b)): the race tests run over the production
// wrapped transports, so their MCP and token traffic must be gated.
func countingGate() (*dialgate.Gate, *atomic.Int64) {
	g := dialgate.New()
	var n atomic.Int64
	g.SetHooks(&dialgate.Hooks{BeforeTrack: func() { n.Add(1) }})
	return g, &n
}

// gatedOAuthClient builds the mcp-go client the way
// transport.CreateHTTPClient does for an OAuth streamable-HTTP upstream with
// a gate: the OAuth HTTP client and the MCP HTTP client run on the gate's
// transport, and the mcp-go transport is wrapped by dialgate.WrapTransport.
func gatedOAuthClient(t *testing.T, g *dialgate.Gate, url string, oauthCfg *client.OAuthConfig) *client.Client {
	t.Helper()
	oc := *oauthCfg
	oc.HTTPClient = g.HTTPClient(30 * time.Second)
	tr, err := transport.NewStreamableHTTP(url, transport.WithHTTPOAuth(oc), transport.WithHTTPBasicClient(g.HTTPClient(0)))
	require.NoError(t, err)
	return client.NewClient(dialgate.WrapTransport(g, tr))
}

// Sol r4 (#1621): the stored-DCR refresh persists through
// UpdateOAuthTokenIfBound and must report the revision it wrote to the
// flight. A same-binding replacement that rewrites the record with the SAME
// access token between that persist and the coordinator's final read is a
// later write: the old store must not adopt its revision, so the old store's
// 5xx-recovery ClearToken erases nothing.
func TestRefreshWithStoredCredentials_ClearKeepsSameAccessTokenReplacement(t *testing.T) {
	as := newRotatingAuthServer(t)
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	name := strings.ReplaceAll(t.Name(), "/", "_")
	srvURL := "https://mcp.example.invalid/mcp"
	cfg := &config.ServerConfig{Name: name, URL: srvURL, Protocol: "streamable-http"}
	key := oauth.GenerateServerKey(cfg.Name, cfg.URL)
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: key, DisplayName: cfg.Name, AccessToken: "at-0", RefreshToken: "rt-0",
		TokenType: "Bearer", ExpiresAt: time.Now().Add(-time.Second), ClientID: "dcr-client",
	}))
	store := oauth.NewPersistentTokenStore(cfg.Name, cfg.URL, db)
	oauthCfg := &client.OAuthConfig{
		TokenStore:            store,
		PKCEEnabled:           true,
		AuthServerMetadataURL: as.srv.URL + "/.well-known/oauth-authorization-server",
	}
	tr, err := transport.NewStreamableHTTP(srvURL, transport.WithHTTPOAuth(*oauthCfg))
	require.NoError(t, err)
	c := &Client{config: cfg, storage: db, logger: zap.NewNop()}
	c.client = client.NewClient(tr)
	c.bindOAuthRefresher(oauthCfg)

	var replacedRev uint64
	afterStoredDCRPersistHook = func(server string) {
		if server != name {
			return
		}
		require.NoError(t, db.UpdateOAuthToken(key, func(r *storage.OAuthTokenRecord) error {
			r.RefreshToken = "rt-replacement"
			return nil
		}))
		rec, err := db.GetOAuthToken(key)
		require.NoError(t, err)
		require.Equal(t, "at-1", rec.AccessToken, "the replacement keeps the access token")
		replacedRev = rec.Revision
	}
	t.Cleanup(func() { afterStoredDCRPersistHook = nil })

	tok, err := store.GetToken(context.Background())
	require.NoError(t, err)
	require.Equal(t, "at-1", tok.AccessToken)
	require.NotZero(t, replacedRev)
	as.mu.Lock()
	require.Equal(t, []string{"dcr-client"}, as.clientIDs, "the stored-DCR branch ran")
	as.mu.Unlock()

	require.NoError(t, store.(*oauth.PersistentTokenStore).ClearToken())
	rec, err := db.GetOAuthToken(key)
	require.NoError(t, err, "the replacement's record must survive the old store's clear")
	assert.Equal(t, "rt-replacement", rec.RefreshToken)
	assert.Equal(t, replacedRev, rec.Revision)
}
