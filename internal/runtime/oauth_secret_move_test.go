package runtime

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Moving oauth.client_secret into a secret reference (config-to-secret, or the
// same edit by hand) keeps the server signed in when the reference resolves to
// the old value, and still clears the grant when it resolves to anything else.
func TestCommit_OAuthClientSecretMovedToReferenceKeepsGrant(t *testing.T) {
	t.Setenv("OAUTHMOVE_TEST_OAUTH_SECRET", "s3cret")
	t.Setenv("OAUTHMOVE_TEST_OTHER_SECRET", "different")

	for _, tc := range []struct {
		name, from, secret string
		keep               bool
	}{
		{"same value", "s3cret", "${env:OAUTHMOVE_TEST_OAUTH_SECRET}", true},
		{"different value", "s3cret", "${env:OAUTHMOVE_TEST_OTHER_SECRET}", false},
		{"unresolvable", "s3cret", "${env:OAUTHMOVE_TEST_MISSING_SECRET}", false},
		{"no secret to an unresolvable one", "", "${env:OAUTHMOVE_TEST_MISSING_SECRET}", false},
		{"different literal", "s3cret", "other-literal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := oauthHTTP("o", "read")
			sc.OAuth.ClientID = "static-client"
			sc.OAuth.ClientSecret = tc.from
			rt, _ := newSpec116Runtime(t, nil, sc)
			seedOAuth(t, rt, "o")

			_, err := rt.Commit("update", func(tx *CommitTx) error {
				return tx.UpdateServer("o", func(cur *config.ServerConfig) error {
					cur.OAuth.ClientSecret = tc.secret
					return nil
				})
			})
			require.NoError(t, err)
			require.Equal(t, tc.secret, spec116Stored(t, rt, "o").OAuth.ClientSecret)

			if tc.keep {
				assert.Len(t, oauthKeysPresent(t, rt, "o"), 2, "the same resolved secret keeps the tokens")
			} else {
				assert.Empty(t, oauthKeysPresent(t, rt, "o"), "a different secret signs the server out")
			}
		})
	}
}

// A secret move combined with any other credential change still clears.
func TestCommit_OAuthClientSecretMoveWithOtherChangeClears(t *testing.T) {
	t.Setenv("OAUTHMOVE_TEST_OAUTH_SECRET", "s3cret")
	sc := oauthHTTP("o", "read")
	sc.OAuth.ClientSecret = "s3cret"
	rt, _ := newSpec116Runtime(t, nil, sc)
	seedOAuth(t, rt, "o")

	_, err := rt.Commit("update", func(tx *CommitTx) error {
		return tx.UpdateServer("o", func(cur *config.ServerConfig) error {
			cur.OAuth.ClientSecret = "${env:OAUTHMOVE_TEST_OAUTH_SECRET}"
			cur.OAuth.Scopes = []string{"admin"}
			return nil
		})
	})
	require.NoError(t, err)
	assert.Empty(t, oauthKeysPresent(t, rt, "o"))
}

// A secret moved to a reference while the daemon was stopped reaches the boot
// commit only through the stored-row comparison: the base already holds the
// reference. The same resolved value keeps the grant there too.
func TestCommit_OAuthClientSecretMovedWhileStoppedKeepsGrant(t *testing.T) {
	t.Setenv("OAUTHMOVE_TEST_OAUTH_SECRET", "s3cret")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp_config.json")
	initial := config.DefaultConfig()
	initial.DataDir = dir
	initial.Listen = "127.0.0.1:0"
	sc := oauthHTTP("o", "read")
	sc.OAuth.ClientSecret = "s3cret"
	initial.Servers = []*config.ServerConfig{sc}
	require.NoError(t, config.SaveConfig(initial, cfgPath))
	boot := func() *Runtime {
		cfg, err := config.LoadFromFile(cfgPath)
		require.NoError(t, err)
		rt, err := New(cfg, cfgPath, zap.NewNop())
		require.NoError(t, err)
		rt.gateInitialConfig()
		require.NoError(t, rt.bootReconcile())
		return rt
	}
	rt := boot()
	seedOAuth(t, rt, "o")
	require.NoError(t, rt.Close())

	onDisk, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	onDisk.Servers[0].OAuth.ClientSecret = "${env:OAUTHMOVE_TEST_OAUTH_SECRET}"
	require.NoError(t, config.SaveConfig(onDisk, cfgPath))

	rt2 := boot()
	t.Cleanup(func() { _ = rt2.Close() })
	assert.Equal(t, "${env:OAUTHMOVE_TEST_OAUTH_SECRET}", spec116Stored(t, rt2, "o").OAuth.ClientSecret)
	assert.Len(t, oauthKeysPresent(t, rt2, "o"), 2, "the same resolved secret keeps the tokens")
}
