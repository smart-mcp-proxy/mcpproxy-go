package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A staged title is written only over the exact live titles it was reviewed
// with; otherwise the whole commit is rolled back (Spec 137 FR-012).
func TestApplyServerCommit_TitleApprovals(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	rec := &ToolApprovalRecord{ServerName: "s", ToolName: "t", Status: ToolApprovalStatusApproved, CurrentTitle: "Live", CurrentAnnotationsTitle: "Ann",
		ApprovedAnnotationsTitle: "Old", TitleHeldEvidence: &TitleHoldEvidence{Reason: "manual"}, AnnotationsTitleHeldEvidence: &TitleHoldEvidence{Reason: "manual"}}
	require.NoError(t, m.SaveToolApproval(rec))

	err = m.ApplyServerCommit(&ServerCommitBatch{Generation: 5, TitleApprovals: []ToolTitleApproval{{ServerName: "s", ToolName: "t", Title: "Other", AnnotationsTitle: "Ann"}}})
	require.Error(t, err)
	seed, _, err := m.ConfigCommitState()
	require.NoError(t, err)
	assert.Zero(t, seed, "the commit rolled back")
	got, err := m.GetToolApproval("s", "t")
	require.NoError(t, err)
	assert.Empty(t, got.ApprovedTitle)

	require.Error(t, m.ApplyServerCommit(&ServerCommitBatch{Generation: 5, TitleApprovals: []ToolTitleApproval{{ServerName: "s", ToolName: "gone", Title: "x"}}}))

	require.NoError(t, m.ApplyServerCommit(&ServerCommitBatch{Generation: 5, TitleApprovals: []ToolTitleApproval{{ServerName: "s", ToolName: "t", Title: "Live", AnnotationsTitle: "Ann"}}}))
	got, err = m.GetToolApproval("s", "t")
	require.NoError(t, err)
	assert.Equal(t, "Live", got.ApprovedTitle)
	assert.Equal(t, "Ann", got.ApprovedAnnotationsTitle)
	assert.Nil(t, got.TitleHeldEvidence)
	assert.Nil(t, got.AnnotationsTitleHeldEvidence)
}
