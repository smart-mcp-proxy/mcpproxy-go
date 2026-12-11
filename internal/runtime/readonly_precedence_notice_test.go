package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// TestReadOnlyPrecedenceNotice_OncePerInstallation (#2231): the upgrade that
// makes readOnlyHint=true outrank destructiveHint=true moves already-approved
// tools from the destructive tier to read without a review (their approval
// hash and hints are unchanged). The first start names exactly those tools
// once and writes a marker; later starts are silent.
func TestReadOnlyPrecedenceNotice_OncePerInstallation(t *testing.T) {
	rt := setupQuarantineRuntime(t, nil, []*config.ServerConfig{{Name: "slack", Enabled: true}})
	tr, fa := true, false
	save := func(tool string, status string, ann *config.ToolAnnotations) {
		require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "slack", ToolName: tool, Status: status, CurrentAnnotations: ann,
		}))
	}
	save("search", storage.ToolApprovalStatusApproved, &config.ToolAnnotations{ReadOnlyHint: &tr, DestructiveHint: &tr})
	save("history", storage.ToolApprovalStatusApproved, &config.ToolAnnotations{ReadOnlyHint: &tr})
	save("archive", storage.ToolApprovalStatusApproved, &config.ToolAnnotations{ReadOnlyHint: &fa, DestructiveHint: &tr})
	save("pending_search", storage.ToolApprovalStatusPending, &config.ToolAnnotations{ReadOnlyHint: &tr, DestructiveHint: &tr})
	save("legacy", storage.ToolApprovalStatusApproved, nil)

	state, err := rt.storageManager.LoadReadOnlyPrecedenceNoticeState()
	require.NoError(t, err)
	require.Nil(t, state)

	rt.warnReadOnlyPrecedenceOnce()
	state, err = rt.storageManager.LoadReadOnlyPrecedenceNoticeState()
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, []string{"slack:search"}, state.Tools,
		"only approved tools whose tier moved destructive -> read are named")
	first := state.NoticedAt

	rt.warnReadOnlyPrecedenceOnce()
	state, err = rt.storageManager.LoadReadOnlyPrecedenceNoticeState()
	require.NoError(t, err)
	assert.Equal(t, first, state.NoticedAt, "a second start leaves the marker as it was")

	// The records themselves are untouched: no hold, no re-approval.
	recs, err := rt.storageManager.GetToolApprovals("slack", "search")
	require.NoError(t, err)
	assert.Equal(t, storage.ToolApprovalStatusApproved, recs["search"].Status)
}
