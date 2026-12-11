package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
	"go.uber.org/zap"
)

// A database without the OAuth bucket holds no OAuth state, so clearing it is
// nothing to do, not an error. The error used to say "bucket not found", and
// the REST logout handler maps any "not found" to a 404 for the server, which
// exists (#2220).
func TestClearOAuthState_MissingBucketIsNothingToClear(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		return tx.DeleteBucket([]byte(OAuthTokenBucket))
	}))

	require.NoError(t, m.ClearOAuthState("alpha"))
}
