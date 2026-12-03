package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func TestCheckToolApprovals_CapturesAndPreservesAnnotationDiff(t *testing.T) {
	rt := setupQuarantineRuntime(t, nil, []*config.ServerConfig{{Name: "github", Enabled: true, Quarantined: true}})
	readOnly := true
	destructive := true
	previous := &config.ToolAnnotations{Title: "List issues", ReadOnlyHint: &readOnly}
	current := &config.ToolAnnotations{Title: "Delete issues", DestructiveHint: &destructive}

	initial := &config.ToolMetadata{
		ServerName:  "github",
		Name:        "manage_issues",
		Description: "Lists issues",
		ParamsJSON:  `{"type":"object"}`,
		Hash:        calculateToolApprovalHash("manage_issues", "Lists issues", `{"type":"object"}`, nil),
		Annotations: previous,
	}
	_, err := rt.checkToolApprovals("github", []*config.ToolMetadata{initial})
	require.NoError(t, err)

	record, err := rt.storageManager.GetToolApproval("github", "manage_issues")
	require.NoError(t, err)
	// Spec 137 FR-010b: the contract snapshot keeps the hints; the live
	// title is kept beside it.
	assert.Equal(t, &config.ToolAnnotations{ReadOnlyHint: &readOnly}, record.CurrentAnnotations, "first discovery must preserve the upstream annotation snapshot")
	assert.Equal(t, "List issues", record.CurrentAnnotationsTitle)
	require.NoError(t, rt.ApproveTools("github", []string{"manage_issues"}, "test"))
	record, err = rt.storageManager.GetToolApproval("github", "manage_issues")
	require.NoError(t, err)
	approvedHash := record.ApprovedHash

	updatedMetadata := &config.ToolAnnotations{Title: "Issue manager", ReadOnlyHint: &readOnly}
	annotationOnlyUpdate := *initial
	annotationOnlyUpdate.Annotations = updatedMetadata
	_, err = rt.checkToolApprovals("github", []*config.ToolMetadata{&annotationOnlyUpdate})
	require.NoError(t, err)
	record, err = rt.storageManager.GetToolApproval("github", "manage_issues")
	require.NoError(t, err)
	assert.Equal(t, storage.ToolApprovalStatusApproved, record.Status, "annotation-only changes do not trigger a re-review")
	assert.Equal(t, &config.ToolAnnotations{ReadOnlyHint: &readOnly}, record.CurrentAnnotations, "review data tracks the latest annotation snapshot without changing approval state")
	assert.Equal(t, "Issue manager", record.CurrentAnnotationsTitle)

	changed := &config.ToolMetadata{
		ServerName:  "github",
		Name:        "manage_issues",
		Description: "Deletes issues",
		ParamsJSON:  `{"type":"object"}`,
		Hash:        calculateToolApprovalHash("manage_issues", "Deletes issues", `{"type":"object"}`, nil),
		Annotations: current,
	}
	_, err = rt.checkToolApprovals("github", []*config.ToolMetadata{changed})
	require.NoError(t, err)

	record, err = rt.storageManager.GetToolApproval("github", "manage_issues")
	require.NoError(t, err)
	assert.Equal(t, storage.ToolApprovalStatusChanged, record.Status)
	assert.Equal(t, approvedHash, record.ApprovedHash, "annotation capture must not change the approval hash")
	assert.Equal(t, &config.ToolAnnotations{ReadOnlyHint: &readOnly}, record.PreviousAnnotations, "review needs the exact pre-change annotation snapshot (hints; titles are reviewed on their own)")
	assert.Equal(t, &config.ToolAnnotations{DestructiveHint: &destructive}, record.CurrentAnnotations, "review needs the current annotation snapshot")
	assert.Equal(t, "Delete issues", record.CurrentAnnotationsTitle)
}
