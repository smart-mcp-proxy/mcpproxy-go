package storage

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

func mintAudited(t *testing.T, m *Manager, id string, typed bool) *auth.AgentToken {
	t.Helper()
	raw, err := auth.GenerateClientToken()
	require.NoError(t, err)
	tok, err := m.MintClientCredentialWith(id, raw, testHMACKey, ClientMintOptions{
		Mode: auth.ProfileModeSwitchable, ExpiresAt: time.Now().Add(time.Hour), IDTyped: typed})
	require.NoError(t, err)
	require.True(t, auth.ValidAuditRef(tok.AuditRef))
	require.False(t, tok.CommittedAt.IsZero())
	return tok
}

// The ref and the id's origin belong to the client: they survive a revoke, a
// new key and the permanent delete of the key record.
func TestClientAudit_BelongsToTheClient(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	first := mintAudited(t, m, "dev-laptop", true)
	require.True(t, first.ClientAudit.IDExplicit)
	revoked, err := m.ForgetClientCredential("dev-laptop")
	require.NoError(t, err)
	require.Equal(t, first.AuditRef, revoked.AuditRef)
	require.False(t, revoked.ClientAudit.PriorRevoked)
	again, err := m.ForgetClientCredential("dev-laptop")
	require.NoError(t, err)
	require.True(t, again.ClientAudit.PriorRevoked, "a second revoke is not a transition")
	require.NoError(t, m.DeleteAgentToken("client-dev-laptop"))
	// An untyped mint does not take the recorded origin away.
	second := mintAudited(t, m, "dev-laptop", false)
	require.Equal(t, first.AuditRef, second.AuditRef)
	require.True(t, second.ClientAudit.IDExplicit)
}

// Typing the id of a client that already left a trace proves nothing about
// where that id came from.
func TestClientAudit_UnknownOriginStaysUnknown(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	first := mintAudited(t, m, "from-a-name", false)
	require.False(t, first.ClientAudit.IDExplicit)
	_, err := m.ForgetClientCredential("from-a-name")
	require.NoError(t, err)
	require.False(t, mintAudited(t, m, "from-a-name", true).ClientAudit.IDExplicit)
	// Nor does it after the key record is gone.
	require.NoError(t, m.DeleteAgentToken("client-from-a-name"))
	require.False(t, mintAudited(t, m, "from-a-name", true).ClientAudit.IDExplicit)
}

// A client from before audit refs has neither a client_audit entry nor a ref on
// its record: the first change gives it one, and its id stays withheld.
func TestClientAudit_PreUpgradeRecord(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	mintAudited(t, m, "old-laptop", true)
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		if err := tx.DeleteBucket([]byte(ClientAuditBucket)); err != nil {
			return err
		}
		hash, tok, err := findClientTokenRecordLocked(tx, "old-laptop")
		if err != nil {
			return err
		}
		tok.AuditRef = ""
		data, err := json.Marshal(tok)
		if err != nil {
			return err
		}
		return tx.Bucket([]byte(AgentTokensBucket)).Put(hash, data)
	}))
	revoked, err := m.ForgetClientCredential("old-laptop")
	require.NoError(t, err)
	require.True(t, auth.ValidAuditRef(revoked.AuditRef))
	require.False(t, revoked.ClientAudit.IDExplicit)
	require.Equal(t, revoked.AuditRef, mintAudited(t, m, "old-laptop", true).AuditRef)
}

func TestClientAudit_UnreadableEntryNeverBlocksARevoke(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	first := mintAudited(t, m, "dev-laptop", true)
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(ClientAuditBucket)).Put([]byte("dev-laptop"), []byte("{broken"))
	}))
	revoked, err := m.ForgetClientCredential("dev-laptop")
	require.NoError(t, err)
	require.Equal(t, first.AuditRef, revoked.AuditRef)
	require.False(t, revoked.ClientAudit.IDExplicit)
}

// A forget reports what it deleted: the key, every browser login and their
// binding, also for a client that never had a key.
func TestForgetClientReport_CountsLogins(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	twoLoginClient(t, m)
	rec, audited, err := m.ForgetClientReport("cursor")
	require.NoError(t, err)
	require.Same(t, rec, audited)
	require.Equal(t, 2, audited.ClientAudit.Logins)
	require.True(t, audited.ClientAudit.BindingDeleted)
	require.False(t, audited.ClientAudit.PriorRevoked)
	require.False(t, audited.CommittedAt.IsZero())

	rec, audited, err = m.ForgetClientReport("bystander") // only a browser login
	require.NoError(t, err)
	require.Nil(t, rec)
	require.True(t, auth.ValidAuditRef(audited.AuditRef))
	require.Equal(t, 1, audited.ClientAudit.Logins)
	require.True(t, audited.ClientAudit.PriorRevoked, "there was no key to revoke")
	require.False(t, audited.ClientAudit.IDExplicit)
}

// The legacy token-name revoke and delete keep the client's ref and origin.
func TestClientAudit_TokenNameDoors(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	first := mintAudited(t, m, "dev-laptop", true)
	_, after, err := m.RevokeAgentTokenReport("", "client-dev-laptop")
	require.NoError(t, err)
	require.Equal(t, first.AuditRef, after.AuditRef)
	require.True(t, after.ClientAudit.IDExplicit)
	require.False(t, after.ClientAudit.PriorRevoked)
	deleted, err := m.DeleteAgentTokenReport("", "client-dev-laptop")
	require.NoError(t, err)
	require.Equal(t, first.AuditRef, deleted.AuditRef)
	require.True(t, deleted.ClientAudit.IDExplicit)
}

// A client revoke reports only the logins it revoked itself, with or without
// an API key, all under the client's one ref.
func TestRevokeClientReport_NamesTheLoginsItRevoked(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	twoLoginClient(t, m)
	now := time.Now().UTC()
	commitNew(t, m, "reg-x", "grant-x", "two-live", "", auth.ProfileModeSwitchable, now)
	rev, err := m.ClientBindingRevision("two-live")
	require.NoError(t, err)
	require.NoError(t, m.CreateOAuthRegistration(newTestReg("reg-y", now)))
	_, err = m.CommitOAuthLogin(CommitLoginInput{
		Grant: newTestGrant("grant-y", "reg-y", "two-live", now), Client: "two-live", ExpectedBindingRevision: rev, Now: now,
	})
	require.NoError(t, err)

	first, err := m.RevokeOAuthGrantReport("grant-cursor", OAuthRevokeAdmin, now)
	require.NoError(t, err)
	require.False(t, first.CommittedAt.IsZero())
	again, err := m.RevokeOAuthGrantReport("grant-cursor", OAuthRevokeAdmin, now)
	require.NoError(t, err)
	require.Nil(t, again)

	key, logins, err := m.RevokeClientReport("cursor", now)
	require.NoError(t, err)
	require.Len(t, logins, 1, "grant-cursor was revoked before")
	require.Equal(t, "grant-cursor-2", logins[0].GrantID)
	require.Equal(t, first.ClientRef, logins[0].ClientRef)
	require.Equal(t, key.AuditRef, logins[0].ClientRef)

	key, logins, err = m.RevokeClientReport("two-live", now)
	require.NoError(t, err)
	require.Nil(t, key)
	require.Len(t, logins, 2)
	require.Equal(t, logins[0].ClientRef, logins[1].ClientRef)
}
