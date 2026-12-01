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
	t.Cleanup(func() { globalDiscoveryCache = newDiscoveryCache(nil) })
	f := newDiscoveryFixture(t)
	name := "view-srv"
	stopCallbackServer(t, name)
	sc := f.serverConfig(name, nil)

	assert.Nil(t, LastDiscovery(sc), "nothing discovered yet")
	assert.Zero(t, f.count("GET "+f.asPath), "the view sends no request")

	_, err := createOAuthConfigInternal(defaultEnv(), sc, setupTestStorage(t), nil, zap.NewNop())
	require.NoError(t, err)
	hits := f.count("GET " + f.asPath)

	now = now.Add(2 * discoverySuccessTTL)
	assert.Equal(t, map[string]interface{}{
		"metadata_url":           f.srv.URL + f.asPath,
		"issuer":                 f.srv.URL + "/as",
		"authorization_endpoint": f.srv.URL + "/as/authorize",
		"token_endpoint":         f.srv.URL + "/as/token",
		"registration_endpoint":  f.srv.URL + "/as/register",
	}, LastDiscovery(sc))
	assert.Equal(t, hits, f.count("GET "+f.asPath), "the view sends no request")

	// Other overrides are another discovery, not this one.
	other := f.serverConfig(name, &config.OAuthConfig{TokenEndpoint: f.srv.URL + "/elsewhere/token"})
	assert.Nil(t, LastDiscovery(other))
}

// A configured auth_server_metadata_url replaces discovery; the view reports
// the document read from it.
func TestLastDiscovery_ConfiguredMetadataURL(t *testing.T) {
	resetDiscoveryStateForTest(t)
	f := newDiscoveryFixture(t)
	name := "view-configured"
	stopCallbackServer(t, name)
	sc := f.serverConfig(name, &config.OAuthConfig{AuthServerMetadataURL: f.srv.URL + f.asPath})

	_, err := createOAuthConfigInternal(defaultEnv(), sc, setupTestStorage(t), nil, zap.NewNop())
	require.NoError(t, err)
	got := LastDiscovery(sc)
	require.NotNil(t, got)
	assert.Equal(t, f.srv.URL+f.asPath, got["metadata_url"])
	assert.Equal(t, f.srv.URL+"/as/token", got["token_endpoint"])
}
