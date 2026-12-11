package upstream

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

func clearTokenManager(t *testing.T, sc *config.ServerConfig) (*Manager, *storage.Manager) {
	t.Helper()
	sm, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })
	require.NoError(t, sm.GetBoltDB().SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: oauth.GenerateServerKey(sc.Name, sc.URL), DisplayName: sc.Name,
		AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour),
	}))
	m := &Manager{
		clients:        make(map[string]*managed.Client),
		loggerPtr:      atomic.Pointer[zap.Logger]{},
		storage:        sm.GetBoltDB(),
		storageMgr:     sm,
		secretResolver: secret.NewResolver(),
	}
	m.loggerPtr.Store(zap.NewNop())
	c, err := managed.NewClient(sc.Name, sc, zap.NewNop(), nil, &config.Config{}, sm.GetBoltDB(), secret.NewResolver())
	require.NoError(t, err)
	m.clients[sc.Name] = c
	return m, sm
}

// A logout clears the stored token and the registered client.
func TestClearOAuthToken_RemovesTheStoredToken(t *testing.T) {
	sc := &config.ServerConfig{Name: "alpha", URL: "https://alpha.example.invalid/mcp", Protocol: "http"}
	m, sm := clearTokenManager(t, sc)

	require.NoError(t, m.ClearOAuthToken("alpha"))
	tok, err := sm.GetBoltDB().GetOAuthToken(oauth.GenerateServerKey(sc.Name, sc.URL))
	assert.Nil(t, tok, "the token must be gone")
	assert.ErrorContains(t, err, "oauth token not found", "a miss, not some other read failure")
}

// A logout with nothing stored still succeeds: ClearOAuthState treats an
// absent token as nothing to do, not as a failure.
func TestClearOAuthToken_NothingStoredSucceeds(t *testing.T) {
	sc := &config.ServerConfig{Name: "alpha", URL: "https://alpha.example.invalid/mcp", Protocol: "http"}
	m, _ := clearTokenManager(t, sc)

	require.NoError(t, m.ClearOAuthToken("alpha"))
	require.NoError(t, m.ClearOAuthToken("alpha"), "a second logout finds nothing to clear and still succeeds")
}

// A logout whose storage delete fails reports the failure: the token is
// still on disk, so the caller must not tell the user it was cleared.
func TestClearOAuthToken_ReportsAStorageFailure(t *testing.T) {
	sc := &config.ServerConfig{Name: "alpha", URL: "https://alpha.example.invalid/mcp", Protocol: "http"}
	m, sm := clearTokenManager(t, sc)
	require.NoError(t, sm.GetBoltDB().Close()) // every later transaction fails

	err := m.ClearOAuthToken("alpha")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "alpha")
}
