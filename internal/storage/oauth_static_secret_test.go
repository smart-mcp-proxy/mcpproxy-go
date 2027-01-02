package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
)

// Spec 135 T028 (FR-012): which authorization server a configured client
// secret was first sent to.

func staticSecretKeys(t *testing.T, db *BoltDB) []string {
	t.Helper()
	var keys []string
	require.NoError(t, db.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(OAuthStaticClientBindingsBucket)).ForEach(func(k, v []byte) error {
			assert.NotContains(t, string(k)+string(v), "s1")
			keys = append(keys, string(k))
			return nil
		})
	}))
	return keys
}

func TestOAuthStaticSecrets_FirstUseWinsAndSurvivesTheSignIn(t *testing.T) {
	db := newSealTestDB(t, nil)
	got, err := db.OAuthStaticSecretIssuers(sealKey, sealSrv, noCred, []string{"s1"})
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{{}}, got)
	assert.Empty(t, staticSecretKeys(t, db), "a check records nothing")

	got, err = db.BindOAuthStaticSecrets(sealKey, sealSrv, noCred, []string{"s1"}, issuerA)
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{issuerA}, got)
	got, err = db.BindOAuthStaticSecrets(sealKey, sealSrv, noCred, []string{"s1"}, issuerB)
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{issuerA}, got, "the first server stays")
	sum := sha256.Sum256([]byte("s1"))
	assert.Equal(t, []string{sealSrv + ":" + hex.EncodeToString(sum[:])}, staticSecretKeys(t, db))

	seedLegacyOAuthRow(t, db)
	require.NoError(t, db.DeleteOAuthToken(sealKey))
	got, err = db.OAuthStaticSecretIssuers(sealKey, sealSrv, noCred, []string{"s1"})
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{issuerA}, got)

	_, err = db.BindOAuthStaticSecrets(sealKey, sealSrv, noCred, []string{"s9"}, OAuthIssuerBinding{Issuer: "i"})
	assert.ErrorIs(t, err, ErrOAuthIssuerBindingPartial)
}

// Recording a new value forgets the ones that are no longer configured, and
// keeps one that still is.
func TestOAuthStaticSecrets_RotationForgetsTheOldValue(t *testing.T) {
	db := newSealTestDB(t, nil)
	_, err := db.BindOAuthStaticSecrets(sealKey, sealSrv, noCred, []string{"s1", "s2"}, issuerA)
	require.NoError(t, err)
	_, err = db.BindOAuthStaticSecrets("other_0123456789abcdef", "other", noCred, []string{"s1"}, issuerA)
	require.NoError(t, err)
	got, err := db.BindOAuthStaticSecrets(sealKey, sealSrv, noCred, []string{"s2", "s3"}, issuerB)
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{issuerA, issuerB}, got)
	keys := staticSecretKeys(t, db)
	assert.Len(t, keys, 3)
	got, err = db.OAuthStaticSecretIssuers(sealKey, sealSrv, noCred, []string{"s1"})
	require.NoError(t, err)
	assert.True(t, got[0].IsZero(), "s1 is no longer known for this server")
}

// A sign-in bound before this bucket existed says where its secret was used;
// once anything is recorded, the row says nothing about a new value.
func TestOAuthStaticSecrets_SeededFromABoundRow(t *testing.T) {
	db := newSealTestDB(t, sealTestKey(t, 1))
	rec := seedLegacyOAuthRow(t, db)
	_, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rec.Revision, issuerA)
	require.NoError(t, err)
	got, err := db.BindOAuthStaticSecrets(sealKey, sealSrv, noCred, []string{"s1"}, issuerB)
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{issuerA}, got)
	got, err = db.BindOAuthStaticSecrets(sealKey, sealSrv, noCred, []string{"s2"}, issuerB)
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{issuerB}, got)
}

// FR-011: the first use of a legacy row records its secret in the same write.
func TestBindOAuthIssuer_RecordsTheStaticSecrets(t *testing.T) {
	db := newSealTestDB(t, nil)
	rec := seedLegacyOAuthRow(t, db)
	bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rec.Revision+1, issuerA, "s1")
	require.NoError(t, err)
	require.False(t, bound)
	assert.Empty(t, staticSecretKeys(t, db))
	bound, err = db.BindOAuthIssuer(sealKey, sealSrv, noCred, rec.Revision, issuerA, "s1")
	require.NoError(t, err)
	require.True(t, bound)
	assert.Len(t, staticSecretKeys(t, db), 1)
}

// A replaced instance records nothing.
func TestOAuthStaticSecrets_NeedTheCredentialBinding(t *testing.T) {
	m := newCommitTestManager(t)
	commitAcme(t, m, 7, bstamp(7, 7, 1), nil)
	for _, stale := range []commitview.CredentialBinding{{Incarnation: 6, OAuthEpoch: 1}, {Incarnation: 7, OAuthEpoch: 2}} {
		_, err := m.db.BindOAuthStaticSecrets(bindKey, "acme", stale, []string{"s1"}, issuerA)
		assert.ErrorIs(t, err, ErrOAuthBindingSuperseded)
	}
	_, err := m.db.BindOAuthStaticSecrets(bindKey, "acme", commitview.CredentialBinding{Incarnation: 7, OAuthEpoch: 1}, []string{"s1"}, issuerA)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(staticSecretKeys(t, m.db)[0], "acme:"))
}

// An OAuth edit that clears the sign-in (another client id or scope) keeps the
// secret with its server.
func TestOAuthStaticSecrets_SurviveAConfigClear(t *testing.T) {
	m := newCommitTestManager(t)
	commitAcme(t, m, 7, bstamp(7, 7, 1), nil)
	cur := commitview.CredentialBinding{Incarnation: 7, OAuthEpoch: 1}
	require.True(t, saveBoundToken(t, m, cur, "at"))
	_, err := m.db.BindOAuthStaticSecrets(bindKey, "acme", cur, []string{"s1"}, issuerA)
	require.NoError(t, err)
	commitAcme(t, m, 8, bstamp(8, 7, 8), func(b *ServerCommitBatch) { b.OAuthClears = []string{"acme"} })
	require.Nil(t, rawOAuthRecord(t, m, bindKey))
	got, err := m.db.BindOAuthStaticSecrets(bindKey, "acme", commitview.CredentialBinding{Incarnation: 7, OAuthEpoch: 8}, []string{"s1"}, issuerB)
	require.NoError(t, err)
	assert.Equal(t, []OAuthIssuerBinding{issuerA}, got)
}
