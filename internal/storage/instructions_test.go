package storage_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage/purgetest"
)

// Spec 146 FR-003: exact bytes, domain separated, in1- prefix.
func TestInstructionsHash(t *testing.T) {
	assert.Equal(t, "", storage.InstructionsHash(""))
	h := storage.InstructionsHash("use search")
	assert.True(t, strings.HasPrefix(h, "in1-"))
	assert.Len(t, h, 4+64)
	assert.NotEqual(t, h, storage.InstructionsHash("use search\n"), "a trailing newline is a change")
	// Golden: changing the domain string or encoding must fail here.
	assert.Equal(t, "in1-46d9a5388243a2a5ceb6d1469a894aabf2b22c6de76e2760e837382a8af6c244", storage.InstructionsHash("hello"))
}

func TestInstructionsRecord_RoundTripAndExactKey(t *testing.T) {
	m := newPurgeTestManager(t)
	_, err := m.GetInstructionsRecord("acme")
	assert.True(t, errors.Is(err, storage.ErrInstructionsNotFound))

	a := "approved"
	require.NoError(t, m.SaveInstructionsRecord(&storage.InstructionsRecord{
		ServerName: "acme", Status: storage.InstructionsStatusChanged, Current: "new", CurrentHash: storage.InstructionsHash("new"),
		Approved: &a, ApprovedHash: storage.InstructionsHash(a), ApprovedBy: "baseline",
	}))
	require.NoError(t, m.SaveInstructionsRecord(&storage.InstructionsRecord{ServerName: "acme_x", Status: storage.InstructionsStatusAbsent}))

	got, err := m.GetInstructionsRecord("acme")
	require.NoError(t, err)
	assert.Equal(t, "new", got.Current)
	require.True(t, got.HasApproved())
	assert.Equal(t, "approved", *got.Approved)
	assert.True(t, got.AutomaticallyApproved())

	all, err := m.ListInstructionsRecords()
	require.NoError(t, err)
	assert.Len(t, all, 2)

	// Removal purges exactly acme, never acme_x.
	seedRows(t, m, 1, "acme", "acme_x")
	purgetest.Seed(t, m, "acme")
	require.NoError(t, m.ApplyServerCommit(&storage.ServerCommitBatch{Generation: 2, Removes: []string{"acme"}}))
	_, err = m.GetInstructionsRecord("acme")
	assert.True(t, errors.Is(err, storage.ErrInstructionsNotFound))
	_, err = m.GetInstructionsRecord("acme_x")
	assert.NoError(t, err)
}
