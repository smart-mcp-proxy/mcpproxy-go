package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Issue #2281: the standalone `mcpproxy auth logout` (no daemon) revokes the
// token it deleted, after closing config.db.

var lastSecret atomic.Value

func standaloneAS(t *testing.T, dataDir string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var tokens []string
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                   srv.URL,
			"authorization_endpoint":   srv.URL + "/authorize",
			"token_endpoint":           srv.URL + "/token",
			"revocation_endpoint":      srv.URL + "/revoke",
			"response_types_supported": []string{"code"},
		})
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		lastSecret.Store(r.PostForm.Get("client_secret"))
		// config.db is closed by now: another process can open it.
		db, err := storage.NewBoltDB(dataDir, zap.NewNop().Sugar())
		if assert.NoError(t, err, "the revocation must not hold config.db") {
			_ = db.Close()
		}
		_ = r.ParseForm()
		mu.Lock()
		tokens = append(tokens, r.PostForm.Get("token"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), tokens...)
	}
}

func standaloneConfig(dataDir, url string) (*config.Config, *config.ServerConfig) {
	sc := &config.ServerConfig{
		Name:     "standalone",
		URL:      url + "/mcp",
		Protocol: "http",
		Enabled:  true,
		OAuth:    &config.OAuthConfig{AuthServerMetadataURL: url + "/.well-known/oauth-authorization-server"},
	}
	return &config.Config{DataDir: dataDir, Servers: []*config.ServerConfig{sc}}, sc
}

func TestClearOAuthTokenStandalone_RevokesAfterClosingTheDatabase(t *testing.T) {
	dataDir := t.TempDir()
	srv, revoked := standaloneAS(t, dataDir)
	cfg, sc := standaloneConfig(dataDir, srv.URL)
	key := oauth.GenerateServerKey(sc.Name, sc.URL)

	db, err := storage.NewBoltDB(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: key, DisplayName: sc.Name, AccessToken: "access-S", RefreshToken: "refresh-S",
		ExpiresAt: time.Now().Add(time.Hour), ClientID: "dcr-client",
	}))
	require.NoError(t, db.Close())

	rev, err := ClearOAuthTokenStandalone(cfg, sc.Name, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NotNil(t, rev)
	assert.Equal(t, contracts.TokenRevocationRevoked, rev.Status)
	assert.Equal(t, []string{"refresh-S", "access-S"}, revoked())

	db, err = storage.NewBoltDB(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer db.Close()
	_, err = db.GetOAuthToken(key)
	assert.Error(t, err, "the token is deleted")
}

func TestClearOAuthTokenStandalone_UnreadableRowIsDeletedNotRevoked(t *testing.T) {
	dataDir := t.TempDir()
	srv, revoked := standaloneAS(t, dataDir)
	cfg, sc := standaloneConfig(dataDir, srv.URL)
	key := oauth.GenerateServerKey(sc.Name, sc.URL)

	db, err := storage.NewBoltDB(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NoError(t, db.Close())
	raw, err := bbolt.Open(filepath.Join(dataDir, "config.db"), 0o600, nil)
	require.NoError(t, err)
	require.NoError(t, raw.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(storage.OAuthTokenBucket)).Put([]byte(key), []byte("enc:v1:otherkid:AAAAAAAAAAAAAAAAAAAAAAAA"))
	}))
	require.NoError(t, raw.Close())

	rev, err := ClearOAuthTokenStandalone(cfg, sc.Name, zap.NewNop().Sugar())
	require.NoError(t, err)
	assert.Equal(t, &contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: "token_unreadable"}, rev)
	assert.Empty(t, revoked())
}

// A static oauth.client_secret held as a reference is sent as its value.
func TestClearOAuthTokenStandalone_ResolvesStaticClientSecret(t *testing.T) {
	t.Setenv("REVOKE_TEST_CLIENT_SECRET", "resolved-secret")
	dataDir := t.TempDir()
	srv, revoked := standaloneAS(t, dataDir)
	cfg, sc := standaloneConfig(dataDir, srv.URL)
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = "${env:REVOKE_TEST_CLIENT_SECRET}"
	key := oauth.GenerateServerKey(sc.Name, sc.URL)

	db, err := storage.NewBoltDB(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: key, DisplayName: sc.Name, RefreshToken: "refresh-S",
	}))
	require.NoError(t, db.Close())

	rev, err := ClearOAuthTokenStandalone(cfg, sc.Name, zap.NewNop().Sugar())
	require.NoError(t, err)
	assert.Equal(t, contracts.TokenRevocationRevoked, rev.Status)
	assert.Equal(t, []string{"refresh-S"}, revoked())
	assert.Equal(t, "resolved-secret", lastSecret.Load())
	assert.Equal(t, "${env:REVOKE_TEST_CLIENT_SECRET}", sc.OAuth.ClientSecret, "the caller's config is not mutated")
}

// Issue #2292: the login client stores the token under the URL with its
// references resolved, so the logout must look there. Keyed on the configured
// text it found nothing, deleted nothing and still reported success.
func TestClearOAuthTokenStandalone_FindsTheTokenOfAURLWithAReference(t *testing.T) {
	t.Setenv("STANDALONE_LOGOUT_TENANT", "team-a")
	dataDir := t.TempDir()
	srv, revoked := standaloneAS(t, dataDir)
	cfg, sc := standaloneConfig(dataDir, srv.URL)
	sc.URL = srv.URL + "/${env:STANDALONE_LOGOUT_TENANT}/mcp"
	key := oauth.GenerateServerKey(sc.Name, srv.URL+"/team-a/mcp")

	db, err := storage.NewBoltDB(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: key, DisplayName: sc.Name, AccessToken: "access-S", RefreshToken: "refresh-S",
		ExpiresAt: time.Now().Add(time.Hour), ClientID: "dcr-client",
	}))
	require.NoError(t, db.Close())
	assert.Equal(t, key, StoredOAuthServerKey(cfg, sc))

	rev, err := ClearOAuthTokenStandalone(cfg, sc.Name, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NotNil(t, rev)
	assert.Equal(t, contracts.TokenRevocationRevoked, rev.Status)
	assert.Equal(t, []string{"refresh-S", "access-S"}, revoked())

	db, err = storage.NewBoltDB(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer db.Close()
	_, err = db.GetOAuthToken(key)
	assert.Error(t, err, "the token is deleted")
}
