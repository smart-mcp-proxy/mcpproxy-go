package oauth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// LastDiscovery reports what the sign-in's discovery found, sends no request
// of its own, and keeps reporting it after the cache entry expires.
func TestLastDiscovery(t *testing.T) {
	resetDiscoveryStateForTest(t)
	now := time.Now()
	globalDiscoveryCache = newDiscoveryCache(func() time.Time { return now })
	f := newDiscoveryFixture(t)
	name := "view-srv"
	stopCallbackServer(t, name)
	sc := f.serverConfig(name, nil)

	_, _, ok := LastDiscovery(sc)
	assert.False(t, ok, "nothing discovered yet")
	assert.Zero(t, f.count("GET "+f.asPath), "the view sends no request")

	_, err := createOAuthConfigInternal(defaultEnv(), sc, setupTestStorage(t), nil, zap.NewNop())
	require.NoError(t, err)
	hits := f.count("GET " + f.asPath)

	now = now.Add(2 * discoverySuccessTTL)
	metadataURL, meta, ok := LastDiscovery(sc)
	require.True(t, ok)
	assert.Equal(t, f.srv.URL+f.asPath, metadataURL)
	assert.Equal(t, f.srv.URL+"/as", meta.Issuer)
	assert.Equal(t, f.srv.URL+"/as/authorize", meta.AuthorizationEndpoint)
	assert.Equal(t, f.srv.URL+"/as/token", meta.TokenEndpoint)
	assert.Equal(t, f.srv.URL+"/as/register", meta.RegistrationEndpoint)
	assert.Equal(t, hits, f.count("GET "+f.asPath), "the view sends no request")

	// Other overrides are another discovery, not this one.
	other := f.serverConfig(name, &config.OAuthConfig{TokenEndpoint: f.srv.URL + "/elsewhere/token"})
	_, _, ok = LastDiscovery(other)
	assert.False(t, ok)
}
