package storage

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// Spec 149 T021: revisions, head, next id, pending and the migrated marker.

func stagePolicy(t *testing.T, m *Manager, hash string, pins []PolicyPinWrite) uint64 {
	t.Helper()
	id, err := m.StagePolicyRevision(&PolicyPending{
		Revision: PolicyRevision{Hash: hash, Source: "rest", Time: time.Now().UTC(), YAML: []byte("version: x\n"), FileHash: "f-" + hash},
		Pins:     pins,
	})
	require.NoError(t, err)
	return id
}

func commitPolicy(t *testing.T, m *Manager, hash string) uint64 {
	t.Helper()
	id := stagePolicy(t, m, hash, nil)
	rev, err := m.CommitPolicyPending()
	require.NoError(t, err)
	require.Equal(t, id, rev.ID)
	return id
}

func TestPolicyRevisions_PutGetListNewestFirst(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	head, err := m.PolicyHead()
	require.NoError(t, err)
	assert.Zero(t, head, "no head before the first revision")

	ids := []uint64{commitPolicy(t, m, "pr1-a"), commitPolicy(t, m, "pr1-b"), commitPolicy(t, m, "pr1-c")}
	assert.Equal(t, []uint64{1, 2, 3}, ids)

	head, err = m.PolicyHead()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), head)

	rev, err := m.GetPolicyRevision(2)
	require.NoError(t, err)
	require.NotNil(t, rev)
	assert.Equal(t, "pr1-b", rev.Hash)
	assert.Equal(t, "f-pr1-b", rev.FileHash)
	assert.Equal(t, uint64(1), rev.Base, "base is the head the revision was staged on")

	list, err := m.ListPolicyRevisions(0)
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, uint64(3), list[0].ID)
	assert.Equal(t, uint64(1), list[2].ID)

	missing, err := m.GetPolicyRevision(99)
	require.NoError(t, err)
	assert.Nil(t, missing)
}

func TestPolicyRevisions_IDsNeverReusedAfterPruneOrRollback(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	for i := 0; i < PolicyRevisionsKept+7; i++ {
		commitPolicy(t, m, "pr1-x")
	}
	list, err := m.ListPolicyRevisions(0)
	require.NoError(t, err)
	assert.Len(t, list, PolicyRevisionsKept, "prune keeps 50")
	assert.Equal(t, uint64(PolicyRevisionsKept+7), list[0].ID)
	assert.Equal(t, uint64(8), list[len(list)-1].ID)

	// A rolled-back stage consumes its id.
	staged := stagePolicy(t, m, "pr1-rolled", nil)
	require.NoError(t, m.RollbackPolicyPending())
	next := commitPolicy(t, m, "pr1-after")
	assert.Greater(t, next, staged, "ids only grow")

	pending, err := m.GetPolicyPending()
	require.NoError(t, err)
	assert.Nil(t, pending)
}

func TestPolicyRevisions_MetaKeys(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	commitPolicy(t, m, "pr1-a")
	migrated, _, err := m.PolicyMigrated()
	require.NoError(t, err)
	assert.False(t, migrated)
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	require.NoError(t, m.SetPolicyMigrated(at))
	migrated, when, err := m.PolicyMigrated()
	require.NoError(t, err)
	assert.True(t, migrated)
	assert.True(t, when.Equal(at))

	require.NoError(t, m.GetDB().View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		for _, k := range []string{PolicyHeadKey, PolicyNextIDKey, PolicyMigratedKey} {
			assert.NotNil(t, meta.Get([]byte(k)), k)
		}
		assert.NotNil(t, tx.Bucket([]byte(PolicyRevisionsBucket)))
		assert.NotNil(t, tx.Bucket([]byte(PolicyProposalsBucket)))
		return nil
	}))
}

func TestPolicyRevisions_StageSentinelCommitFinalRollbackPrior(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	tok := auth.AgentToken{Name: "ci", ProfilePin: "narrow", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, m.CreateAgentToken(tok, "mcp_agt_policy_test_raw", []byte("k")))

	pins := []PolicyPinWrite{{Kind: "token", Name: "ci", Pin: "wide"}}
	stagePolicy(t, m, "pr1-a", pins)
	got, err := m.GetAgentTokenByName("ci")
	require.NoError(t, err)
	assert.Equal(t, PolicyPendingPin, got.ProfilePin, "staged pins are the sentinel")

	pending, err := m.GetPolicyPending()
	require.NoError(t, err)
	require.NotNil(t, pending)
	require.Len(t, pending.PriorPins, 1)
	assert.Equal(t, "narrow", pending.PriorPins[0].Pin)

	require.NoError(t, m.RollbackPolicyPending())
	got, _ = m.GetAgentTokenByName("ci")
	assert.Equal(t, "narrow", got.ProfilePin, "rollback restores the prior pin")

	stagePolicy(t, m, "pr1-b", pins)
	_, err = m.CommitPolicyPending()
	require.NoError(t, err)
	got, _ = m.GetAgentTokenByName("ci")
	assert.Equal(t, "wide", got.ProfilePin, "commit writes the final pin")
}

func TestPolicyRevisions_StageRefusesSecondPending(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	stagePolicy(t, m, "pr1-a", nil)
	_, err := m.StagePolicyRevision(&PolicyPending{Revision: PolicyRevision{Hash: "pr1-b"}})
	assert.ErrorIs(t, err, ErrPolicyPendingExists)
}

func TestPolicyRevisions_SummaryRoundTrips(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	_, err := m.StagePolicyRevision(&PolicyPending{Revision: PolicyRevision{Hash: "pr1-a", Summary: json.RawMessage(`{"text":"x"}`)}})
	require.NoError(t, err)
	rev, err := m.CommitPolicyPending()
	require.NoError(t, err)
	got, err := m.GetPolicyRevision(rev.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"text":"x"}`, string(got.Summary))
}

func TestPolicyNotice_RecordedWithMigrationMarker(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	require.NoError(t, m.RecordPolicyMigration(at, &PolicyNotice{ID: PolicyNoticeMigration, Revision: 1, Backup: "/x/cfg.bak"}))

	migrated, _, err := m.PolicyMigrated()
	require.NoError(t, err)
	assert.True(t, migrated)
	ns, err := m.PolicyNotices()
	require.NoError(t, err)
	require.Len(t, ns, 1)
	assert.Equal(t, PolicyNoticeMigration, ns[0].ID)
	assert.Equal(t, uint64(1), ns[0].Revision)
	assert.Equal(t, "/x/cfg.bak", ns[0].Backup)
	assert.True(t, ns[0].At.Equal(at))
	assert.False(t, ns[0].Dismissed)
}

func TestPolicyNotice_NoNoticeWhenNilAndDismissIdempotent(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	require.NoError(t, m.RecordPolicyMigration(time.Now(), nil))
	ns, err := m.PolicyNotices()
	require.NoError(t, err)
	assert.Empty(t, ns)

	found, err := m.DismissPolicyNotice(PolicyNoticeMigration)
	require.NoError(t, err)
	assert.False(t, found, "unknown id")

	require.NoError(t, m.RecordPolicyMigration(time.Now(), &PolicyNotice{ID: PolicyNoticeMigration, Revision: 1}))
	for i := 0; i < 2; i++ {
		found, err = m.DismissPolicyNotice(PolicyNoticeMigration)
		require.NoError(t, err)
		assert.True(t, found, "idempotent")
	}
	ns, _ = m.PolicyNotices()
	require.Len(t, ns, 1)
	assert.True(t, ns[0].Dismissed)
}
