package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

// indexUnderOldRule stores a row and indexes it with the role an older build
// gave it, the way a summary written before the rule change looks.
func indexUnderOldRule(t *testing.T, m *Manager, r *ActivityRecord, role AttemptRole) {
	t.Helper()
	putRawActivity(t, m, r)
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		return indexActivityTx(tx, r, activityKey(r.Timestamp, r.ID), role)
	}))
}

func validationRefusal(ws string, offset time.Duration) *ActivityRecord {
	return wsRow(ws, offset, func(r *ActivityRecord) {
		r.Status, r.ErrorClass, r.FaultDomain = ActivityStatusError, ErrorClassProxyPolicy, FaultDomainClient
		r.ToolName = "echo"
	})
}

// QA of v0.76.0-rc.2 (defect B): a live validation refusal is a failure of
// its session, never a block.
func TestWorkSessionSummary_ValidationRefusalIsAFailureNotABlock(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	require.NoError(t, m.SaveActivity(validationRefusal("ws-v", 0)))
	s, err := m.GetWorkSessionSummary("ws-v")
	require.NoError(t, err)
	p := s.Servers["github"]
	require.NotNil(t, p)
	assert.Equal(t, 1, p.Failures)
	assert.Zero(t, p.Blocks)
	assert.Zero(t, p.StoredBlocks)
	assert.False(t, p.LastFailureBlock)
	assert.Equal(t, "The call's arguments did not match the tool's input schema.", p.LastReason)

	refs, err := m.WorkSessionRowRefs("ws-v")
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.True(t, refs[0].Failed)
	assert.False(t, refs[0].Block, "the timeline does not mark it a policy block")
}

// Summaries and index entries written under the old rule are corrected once
// at start; real blocks are left alone.
func TestCorrectValidationRefusalBlocks(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	oldBlock := AttemptRole{Counted: true, Failed: true, Block: true}
	policy := wsRow("ws-old", 0, func(r *ActivityRecord) {
		r.Status, r.ErrorClass, r.FaultDomain = ActivityStatusError, ErrorClassProxyPolicy, "proxy"
		r.ToolName = "create_issue"
	})
	indexUnderOldRule(t, m, policy, oldBlock)
	indexUnderOldRule(t, m, validationRefusal("ws-old", time.Second), oldBlock)
	// A validation refusal on another server that is not its last failure.
	first := validationRefusal("ws-old", 2*time.Second)
	first.ServerName = "linear"
	indexUnderOldRule(t, m, first, oldBlock)
	indexUnderOldRule(t, m, wsRow("ws-old", 3*time.Second, func(r *ActivityRecord) {
		r.ServerName, r.Status, r.ErrorClass = "linear", ActivityStatusError, "network"
	}), AttemptRole{Counted: true, Failed: true})

	before, err := m.GetWorkSessionSummary("ws-old")
	require.NoError(t, err)
	require.Equal(t, 2, before.Servers["github"].Blocks, "the old rule counted the refusal as a block")

	n, err := m.CorrectValidationRefusalBlocks()
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	s, err := m.GetWorkSessionSummary("ws-old")
	require.NoError(t, err)
	gh := s.Servers["github"]
	assert.Equal(t, 2, gh.Failures, "both stay failures")
	assert.Equal(t, 1, gh.Blocks, "the real block stays a block")
	assert.Equal(t, 1, gh.StoredBlocks)
	assert.False(t, gh.LastFailureBlock, "the last failure was the validation refusal")
	assert.Equal(t, "The call's arguments did not match the tool's input schema.", gh.LastReason)

	ln := s.Servers["linear"]
	assert.Equal(t, 2, ln.Failures)
	assert.Zero(t, ln.Blocks)
	assert.Zero(t, ln.StoredBlocks)
	assert.Equal(t, "network", ln.LastErrorClass, "the last failure of linear is untouched")

	refs, err := m.WorkSessionRowRefs("ws-old")
	require.NoError(t, err)
	blocks := 0
	for _, r := range refs {
		if r.Block {
			blocks++
		}
	}
	assert.Equal(t, 1, blocks, "only the real block keeps its index mark")

	// Once only.
	n, err = m.CorrectValidationRefusalBlocks()
	require.NoError(t, err)
	assert.Zero(t, n)

	// A rebuild from the corrected entries agrees.
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(WorkSessionsBucket)).Delete([]byte("ws-old"))
	}))
	_, err = m.RepairWorkSessionSummaries()
	require.NoError(t, err)
	s, err = m.GetWorkSessionSummary("ws-old")
	require.NoError(t, err)
	assert.Equal(t, 1, s.Servers["github"].Blocks)
	assert.Zero(t, s.Servers["linear"].Blocks)
}
