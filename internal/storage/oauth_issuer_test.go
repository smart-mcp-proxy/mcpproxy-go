package storage

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tokenseal"
)

// Spec 135 T025/T026 (FR-011–FR-013): the issuer fields of an oauth_tokens
// row and the transaction that binds a legacy row on its first use.

var (
	issuerA = OAuthIssuerBinding{Issuer: "https://as-a.example", Target: "https://as-a.example/", Source: "discovered"}
	issuerB = OAuthIssuerBinding{Issuer: "https://as-b.example", Target: "https://as-b.example/", Source: "discovered"}
	noCred  = commitview.CredentialBinding{} // a database without config commits
)

// A record without the fields has the bytes it had before they existed.
func TestRecordJSONUnchangedWithoutIssuer(t *testing.T) {
	at := time.Date(2026, 12, 1, 2, 3, 4, 0, time.UTC)
	rec := &OAuthTokenRecord{
		ServerName: "k", DisplayName: "n", AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer",
		ExpiresAt: at, Scopes: []string{"s"}, Created: at, Updated: at, ClientID: "cid", ClientSecret: "cs",
		CallbackPort: 1, RedirectURI: "r", OAuthEpoch: 2, Revision: 3,
	}
	got, err := rec.MarshalBinary()
	require.NoError(t, err)
	assert.Equal(t, `{"server_name":"k","display_name":"n","access_token":"at","refresh_token":"rt","token_type":"Bearer",`+
		`"expires_at":"2026-12-01T02:03:04Z","scopes":["s"],"created":"2026-12-01T02:03:04Z","updated":"2026-12-01T02:03:04Z",`+
		`"client_id":"cid","client_secret":"cs","callback_port":1,"redirect_uri":"r","oauth_epoch":2,"revision":3}`, string(got))
}

func TestOAuthTokenRecord_IssuerBinding(t *testing.T) {
	rec := &OAuthTokenRecord{}
	b, err := rec.IssuerBinding()
	require.NoError(t, err)
	assert.True(t, b.IsZero(), "a legacy row is unbound")

	rec.MixUpProtected = true
	rec.Issuer, rec.DiscoveryTarget, rec.IssuerSource = issuerA.Issuer, issuerA.Target, issuerA.Source
	b, err = rec.IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, issuerA, b)

	for name, partial := range map[string]*OAuthTokenRecord{
		"issuer only":    {Issuer: issuerA.Issuer},
		"target only":    {DiscoveryTarget: issuerA.Target},
		"source only":    {IssuerSource: issuerA.Source},
		"source missing": {Issuer: issuerA.Issuer, DiscoveryTarget: issuerA.Target},
	} {
		_, err := partial.IssuerBinding()
		assert.ErrorIs(t, err, ErrOAuthIssuerBindingPartial, name)
	}

	rec.ClearIssuerBinding()
	assert.Equal(t, &OAuthTokenRecord{}, rec)
}

func seedLegacyOAuthRow(t *testing.T, db *BoltDB) *OAuthTokenRecord {
	t.Helper()
	require.NoError(t, db.SaveOAuthToken(&OAuthTokenRecord{
		ServerName: sealKey, DisplayName: sealSrv, AccessToken: "at", RefreshToken: "rt", ClientID: "cid", ClientSecret: "cs",
	}))
	rec, err := db.GetOAuthToken(sealKey)
	require.NoError(t, err)
	return rec
}

func TestBindOAuthIssuer_BindsALegacyRow(t *testing.T) {
	for name, k := range map[string]*tokenseal.Key{"plain": nil, "sealed": sealTestKey(t, 1)} {
		t.Run(name, func(t *testing.T) {
			db := newSealTestDB(t, k)
			before := seedLegacyOAuthRow(t, db)

			bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, before.Revision, issuerA, OAuthStaticSecrets{})
			require.NoError(t, err)
			require.True(t, bound)

			after, err := db.GetOAuthToken(sealKey)
			require.NoError(t, err)
			got, err := after.IssuerBinding()
			require.NoError(t, err)
			assert.Equal(t, issuerA, got)
			assert.False(t, after.MixUpProtected, "no callback was checked for this grant")
			assert.Greater(t, after.Revision, before.Revision)

			raw := string(rawOAuthValue(t, db.db, sealKey))
			assert.Equal(t, k == nil, strings.Contains(raw, issuerA.Issuer), "the binding is sealed with the rest")

			after.ClearIssuerBinding()
			after.Revision = before.Revision
			assert.Equal(t, before, after, "nothing else of the row changes")
		})
	}
}

// A row written before records had a revision, and one whose stray flag claims
// a callback check nobody made.
func TestBindOAuthIssuer_RowWithoutRevision(t *testing.T) {
	db := newSealTestDB(t, nil)
	putRawOAuthValue(t, db.db, sealKey, []byte(`{"server_name":"`+sealKey+`","access_token":"at","mix_up_protected":true}`))
	bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, 0, issuerA, OAuthStaticSecrets{})
	require.NoError(t, err)
	require.True(t, bound)
	rec, err := db.GetOAuthToken(sealKey)
	require.NoError(t, err)
	assert.Equal(t, "at", rec.AccessToken)
	assert.Equal(t, issuerA.Issuer, rec.Issuer)
	assert.False(t, rec.MixUpProtected)
}

// Whatever happened to the row since the caller read it, the loser writes
// nothing and has to reload.
func TestBindOAuthIssuer_RevisionRace(t *testing.T) {
	refuses := func(t *testing.T, db *BoltDB, rev uint64, b OAuthIssuerBinding) {
		t.Helper()
		before := rawOAuthValue(t, db.db, sealKey)
		bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rev, b, OAuthStaticSecrets{})
		require.NoError(t, err)
		assert.False(t, bound)
		assert.Equal(t, before, rawOAuthValue(t, db.db, sealKey), "nothing is written")
	}

	t.Run("rewritten", func(t *testing.T) {
		db := newSealTestDB(t, nil)
		rev := seedLegacyOAuthRow(t, db).Revision
		seedLegacyOAuthRow(t, db)
		refuses(t, db, rev, issuerA)
	})
	t.Run("deleted", func(t *testing.T) {
		db := newSealTestDB(t, nil)
		rev := seedLegacyOAuthRow(t, db).Revision
		require.NoError(t, db.DeleteOAuthToken(sealKey))
		refuses(t, db, rev, issuerA)
	})
	t.Run("bound meanwhile", func(t *testing.T) {
		db := newSealTestDB(t, nil)
		rev := seedLegacyOAuthRow(t, db).Revision
		bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rev, issuerA, OAuthStaticSecrets{})
		require.NoError(t, err)
		require.True(t, bound)
		refuses(t, db, rev, issuerB)

		rec, err := db.GetOAuthToken(sealKey)
		require.NoError(t, err)
		refuses(t, db, rec.Revision, issuerB) // also at the current revision
	})
	t.Run("partly bound", func(t *testing.T) {
		db := newSealTestDB(t, nil)
		require.NoError(t, db.SaveOAuthToken(&OAuthTokenRecord{ServerName: sealKey, AccessToken: "at", Issuer: issuerA.Issuer}))
		rec, err := db.GetOAuthToken(sealKey)
		require.NoError(t, err)
		before := rawOAuthValue(t, db.db, sealKey)
		bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rec.Revision, issuerB, OAuthStaticSecrets{})
		assert.ErrorIs(t, err, ErrOAuthIssuerBindingPartial)
		assert.False(t, bound)
		assert.Equal(t, before, rawOAuthValue(t, db.db, sealKey))
	})
}

// An instance a commit replaced, or whose OAuth config changed, binds nothing.
func TestBindOAuthIssuer_NeedsTheCredentialBinding(t *testing.T) {
	m := newCommitTestManager(t)
	commitAcme(t, m, 7, bstamp(7, 7, 1), nil)
	cur := commitview.CredentialBinding{Incarnation: 7, OAuthEpoch: 1}
	require.True(t, saveBoundToken(t, m, cur, "at"))
	rec, err := m.db.GetOAuthTokenBound(bindKey, cur)
	require.NoError(t, err)

	for name, stale := range map[string]commitview.CredentialBinding{
		"other incarnation": {Incarnation: 6, OAuthEpoch: 1},
		"other epoch":       {Incarnation: 7, OAuthEpoch: 2},
	} {
		bound, err := m.db.BindOAuthIssuer(bindKey, "acme", stale, rec.Revision, issuerA, OAuthStaticSecrets{})
		require.NoError(t, err, name)
		assert.False(t, bound, name)
	}
	bound, err := m.db.BindOAuthIssuer(bindKey, "acme", cur, rec.Revision, issuerA, OAuthStaticSecrets{})
	require.NoError(t, err)
	assert.True(t, bound)
}

func TestBindOAuthIssuer_Refusals(t *testing.T) {
	t.Run("incomplete binding", func(t *testing.T) {
		db := newSealTestDB(t, nil)
		rev := seedLegacyOAuthRow(t, db).Revision
		for _, b := range []OAuthIssuerBinding{{}, {Issuer: "i", Target: "t"}, {Issuer: "i", Source: "s"}, {Target: "t", Source: "s"}} {
			bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rev, b, OAuthStaticSecrets{})
			assert.ErrorIs(t, err, ErrOAuthIssuerBindingPartial)
			assert.False(t, bound)
		}
	})
	t.Run("undecryptable row", func(t *testing.T) {
		dir := t.TempDir()
		db := openSealTestDB(t, dir, sealTestKey(t, 1))
		rev := seedLegacyOAuthRow(t, db).Revision
		require.NoError(t, db.Close())
		db = openSealTestDB(t, dir, sealTestKey(t, 2))
		before := rawOAuthValue(t, db.db, sealKey)
		bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rev, issuerA, OAuthStaticSecrets{})
		assert.ErrorIs(t, err, ErrOAuthTokenUndecryptableSentinel)
		assert.False(t, bound)
		assert.Equal(t, before, rawOAuthValue(t, db.db, sealKey))
	})
	// FR-011a: the row stays unbound and sealed.
	t.Run("over the seal limit", func(t *testing.T) {
		db := newSealTestDB(t, sealTestKey(t, 1))
		rec := &OAuthTokenRecord{ServerName: sealKey, AccessToken: "at"}
		size, err := json.Marshal(rec)
		require.NoError(t, err)
		rec.AccessToken += strings.Repeat("x", tokenseal.MaxPlaintextLen-len(size)-80)
		require.NoError(t, db.SaveOAuthToken(rec))
		before := rawOAuthValue(t, db.db, sealKey)
		bound, err := db.BindOAuthIssuer(sealKey, sealSrv, noCred, rec.Revision, issuerA, OAuthStaticSecrets{})
		assert.True(t, errors.Is(err, tokenseal.ErrPlaintextTooLarge), "got %v", err)
		assert.False(t, bound)
		assert.Equal(t, before, rawOAuthValue(t, db.db, sealKey))
	})
}
