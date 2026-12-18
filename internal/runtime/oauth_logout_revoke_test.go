package runtime

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Issue #2281: an explicit logout revokes the cleared token upstream.

type logoutAS struct {
	srv     *httptest.Server
	mu      sync.Mutex
	tokens  []string
	secrets []string
	onFirst func()
}

func newLogoutAS(t *testing.T) *logoutAS {
	t.Helper()
	as := &logoutAS{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                   as.srv.URL,
			"authorization_endpoint":   as.srv.URL + "/authorize",
			"token_endpoint":           as.srv.URL + "/token",
			"revocation_endpoint":      as.srv.URL + "/revoke",
			"response_types_supported": []string{"code"},
		})
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		as.mu.Lock()
		first := len(as.tokens) == 0
		as.tokens = append(as.tokens, r.PostForm.Get("token"))
		as.secrets = append(as.secrets, r.PostForm.Get("client_secret"))
		hook := as.onFirst
		as.mu.Unlock()
		if first && hook != nil {
			hook()
		}
		w.WriteHeader(http.StatusOK)
	})
	as.srv = httptest.NewServer(mux)
	t.Cleanup(as.srv.Close)
	return as
}

func (as *logoutAS) revoked() []string {
	as.mu.Lock()
	defer as.mu.Unlock()
	return append([]string(nil), as.tokens...)
}

func (as *logoutAS) serverConfig(name string) *config.ServerConfig {
	return &config.ServerConfig{
		Name:     name,
		URL:      as.srv.URL + "/mcp",
		Protocol: "http",
		Enabled:  true,
		OAuth:    &config.OAuthConfig{AuthServerMetadataURL: as.srv.URL + "/.well-known/oauth-authorization-server"},
	}
}

func saveLiveToken(t *testing.T, rt *Runtime, key, name, access, refresh string) {
	t.Helper()
	require.NoError(t, rt.storageManager.GetBoltDB().SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName:   key,
		DisplayName:  name,
		AccessToken:  access,
		RefreshToken: refresh,
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(time.Hour),
		ClientID:     "dcr-client",
		Created:      time.Now(),
		Updated:      time.Now(),
	}))
}

func storedToken(t *testing.T, rt *Runtime, key string) *storage.OAuthTokenRecord {
	t.Helper()
	rec, _ := rt.storageManager.GetOAuthToken(key)
	return rec
}

func TestTriggerOAuthLogout_RevokesTheClearedToken(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	as := newLogoutAS(t)
	sc := as.serverConfig("revoke-me")
	key := oauth.GenerateServerKey(sc.Name, sc.URL)
	saveLiveToken(t, rt, key, sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	rev, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)
	require.NotNil(t, rev)
	assert.Equal(t, contracts.TokenRevocationRevoked, rev.Status)
	assert.Equal(t, []string{"refresh-A", "access-A"}, as.revoked())
	assert.Nil(t, storedToken(t, rt, key), "the local token is gone")
}

// A key the same name left under an earlier URL is deleted but never sent:
// it belongs to whatever authorization server that URL used.
func TestTriggerOAuthLogout_DoesNotRevokeAKeyOfAnotherURL(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	as := newLogoutAS(t)
	sc := as.serverConfig("moved")
	oldKey := oauth.GenerateServerKey(sc.Name, "https://old.example.invalid/mcp")
	saveLiveToken(t, rt, oldKey, sc.Name, "old-access", "old-refresh")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	rev, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)
	assert.Equal(t, &contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: "no_token"}, rev)
	assert.Empty(t, as.revoked())
	assert.Nil(t, storedToken(t, rt, oldKey))
}

// A login that stores a new token while the revocation is in flight keeps
// it: the logout revokes only the record it removed.
func TestTriggerOAuthLogout_ConcurrentReloginIsNotRevoked(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	as := newLogoutAS(t)
	sc := as.serverConfig("relogin")
	key := oauth.GenerateServerKey(sc.Name, sc.URL)
	saveLiveToken(t, rt, key, sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))
	as.onFirst = func() {
		// The local clear has happened before any revocation request.
		assert.Nil(t, storedToken(t, rt, key), "the clear precedes the revocation")
		saveLiveToken(t, rt, key, sc.Name, "access-B", "refresh-B")
	}

	rev, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)
	assert.Equal(t, contracts.TokenRevocationRevoked, rev.Status)
	assert.Equal(t, []string{"refresh-A", "access-A"}, as.revoked())
	rec := storedToken(t, rt, key)
	require.NotNil(t, rec, "the new login's token survives")
	assert.Equal(t, "refresh-B", rec.RefreshToken)
}

// #2292: the record handed back for revocation is the one of the instance the
// logout resolved. When the server was given another URL meanwhile, the new
// URL's token is deleted and never paired with the old instance's provider.
func TestClearOAuthTokenForLogoutOf_ReturnsTheResolvedInstancesToken(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	asA, asB := newLogoutAS(t), newLogoutAS(t)
	scA, scB := asA.serverConfig("moved-mid-logout"), asB.serverConfig("moved-mid-logout")
	keyA, keyB := oauth.GenerateServerKey(scA.Name, scA.URL), oauth.GenerateServerKey(scB.Name, scB.URL)
	require.NotEqual(t, keyA, keyB)
	require.NoError(t, rt.upstreamManager.AddServerConfig(scA.Name, scA))
	resolved, ok := rt.upstreamManager.GetClient(scA.Name)
	require.True(t, ok)

	// The URL changes after the logout resolved its instance.
	require.NoError(t, rt.upstreamManager.AddServerConfig(scB.Name, scB))
	now, ok := rt.upstreamManager.GetClient(scB.Name)
	require.True(t, ok)
	require.Equal(t, scB.URL, now.GetConfig().URL)
	saveLiveToken(t, rt, keyA, scA.Name, "access-A", "refresh-A")
	saveLiveToken(t, rt, keyB, scB.Name, "access-B", "refresh-B")

	taken, err := rt.upstreamManager.ClearOAuthTokenForLogoutOf(scA.Name, resolved)
	require.NoError(t, err)
	require.NotNil(t, taken.Record)
	assert.Equal(t, "refresh-A", taken.Record.RefreshToken, "the token of the instance that is revoked with its own configuration")
	assert.Nil(t, storedToken(t, rt, keyA))
	assert.Nil(t, storedToken(t, rt, keyB), "the replacement's token is deleted too")

	// Without a resolved instance the current one is used, as before.
	saveLiveToken(t, rt, keyB, scB.Name, "access-B2", "refresh-B2")
	taken, err = rt.upstreamManager.ClearOAuthTokenForLogout(scB.Name)
	require.NoError(t, err)
	require.NotNil(t, taken.Record)
	assert.Equal(t, "refresh-B2", taken.Record.RefreshToken)
}

// The token store keys on the URL with its references resolved: a logout
// finds, and revokes, the token of a server whose URL holds one.
func TestTriggerOAuthLogout_RevokesTheTokenOfAURLWithAReference(t *testing.T) {
	t.Setenv("REVOKE_RT_TENANT", "team-a")
	rt := newStaleTokenRuntime(t)
	as := newLogoutAS(t)
	sc := as.serverConfig("url-ref")
	sc.URL = as.srv.URL + "/${env:REVOKE_RT_TENANT}/mcp"
	key := oauth.GenerateServerKey(sc.Name, as.srv.URL+"/team-a/mcp")
	saveLiveToken(t, rt, key, sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	rev, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)
	assert.Equal(t, contracts.TokenRevocationRevoked, rev.Status)
	assert.Equal(t, []string{"refresh-A", "access-A"}, as.revoked())
	assert.Nil(t, storedToken(t, rt, key))
}

// Spec 123: a row that cannot be decoded is cleared as before and reported
// as not revocable.
func TestTriggerOAuthLogout_UndecryptableRowStillLogsOut(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	as := newLogoutAS(t)
	sc := as.serverConfig("sealed")
	key := oauth.GenerateServerKey(sc.Name, sc.URL)
	require.NoError(t, rt.storageManager.GetDB().Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(storage.OAuthTokenBucket)).Put([]byte(key), []byte("enc:v1:otherkid:AAAAAAAAAAAAAAAAAAAAAAAAAAAA"))
	}))
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	rev, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)
	assert.Equal(t, &contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: "token_unreadable"}, rev)
	assert.Empty(t, as.revoked())
	var raw []byte
	require.NoError(t, rt.storageManager.GetDB().View(func(tx *bbolt.Tx) error {
		raw = tx.Bucket([]byte(storage.OAuthTokenBucket)).Get([]byte(key))
		return nil
	}))
	assert.Nil(t, raw, "the unreadable row is deleted")
}

// Clears that are not a user logout (OAuth config change, server removal,
// the manager's plain clear) never reach the revocation endpoint.
func TestNonLogoutOAuthClearsDoNotRevoke(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	as := newLogoutAS(t)
	sc := as.serverConfig("not-a-logout")
	key := oauth.GenerateServerKey(sc.Name, sc.URL)
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	saveLiveToken(t, rt, key, sc.Name, "a1", "r1")
	require.NoError(t, rt.storageManager.ClearOAuthState(sc.Name))
	saveLiveToken(t, rt, key, sc.Name, "a2", "r2")
	require.NoError(t, rt.upstreamManager.ClearOAuthToken(sc.Name))
	assert.Empty(t, as.revoked())
}

// The revocation has exactly two production callers, both explicit logout
// doors: the daemon's (REST, bulk, tray and Web UI all reach it) and the
// standalone CLI's. A new caller must be an explicit user logout.
func TestRevokeLoggedOutTokenCallers(t *testing.T) {
	if testing.Short() {
		t.Skip("walks the module source")
	}
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	found := map[string]bool{}
	fset := token.NewFileSet()
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			base := d.Name()
			if rel != "." && (strings.HasPrefix(base, ".") || base == "node_modules" || base == "vendor" ||
				base == "testdata" || base == "frontend" || base == "website" || base == "native") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				t := fn.Recv.List[0].Type
				if st, ok := t.(*ast.StarExpr); ok {
					t = st.X
				}
				if id, ok := t.(*ast.Ident); ok {
					name = id.Name + "." + name
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if x.Sel.Name == "RevokeLoggedOutToken" {
						found[rel+":"+name] = true
					}
				case *ast.Ident:
					if x.Name == "RevokeLoggedOutToken" && rel != "internal/oauth/revoke.go" {
						found[rel+":"+name] = true
					}
				}
				return true
			})
		}
		return nil
	}))
	var got []string
	for k := range found {
		got = append(got, k)
	}
	sort.Strings(got)
	assert.Equal(t, []string{
		"internal/runtime/runtime.go:Runtime.TriggerOAuthLogout",
		"internal/upstream/cli/client.go:ClearOAuthTokenStandalone",
	}, got, "only an explicit user logout may revoke the upstream token (issue #2281)")
}

// A static oauth.client_secret held as a reference is sent resolved: the
// runtime revokes with the core client's resolved config, not the raw one.
func TestTriggerOAuthLogout_SendsResolvedStaticClientSecret(t *testing.T) {
	t.Setenv("REVOKE_RT_CLIENT_SECRET", "resolved-secret")
	rt := newStaleTokenRuntime(t)
	as := newLogoutAS(t)
	sc := as.serverConfig("static-ref")
	sc.OAuth.ClientID = "static-client"
	sc.OAuth.ClientSecret = "${env:REVOKE_RT_CLIENT_SECRET}"
	key := oauth.GenerateServerKey(sc.Name, sc.URL)
	saveLiveToken(t, rt, key, sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	rev, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)
	assert.Equal(t, contracts.TokenRevocationRevoked, rev.Status)
	as.mu.Lock()
	defer as.mu.Unlock()
	assert.Equal(t, []string{"resolved-secret", "resolved-secret"}, as.secrets)
}
