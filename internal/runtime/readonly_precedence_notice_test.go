package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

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
	// A Spec 120 hold whose only cause was the old destructive -> read
	// dispatch move (both hints true, then destructiveHint dropped): the next
	// discovery pass releases it as a proven revert, so it is named too.
	require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "slack", ToolName: "held_by_dispatch", Status: storage.ToolApprovalStatusChanged,
		ApprovedHash: "h1", CurrentHash: "h1",
		PreviousAnnotations: &config.ToolAnnotations{ReadOnlyHint: &tr, DestructiveHint: &tr},
		CurrentAnnotations:  &config.ToolAnnotations{ReadOnlyHint: &tr},
	}))
	// The same hint drop alongside another change (the hash moved): the
	// dispatch move no longer holds it, so a clean scan-mode decision may
	// release it. Named too.
	require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "slack", ToolName: "held_with_other_change", Status: storage.ToolApprovalStatusChanged,
		ApprovedHash: "h1", CurrentHash: "h2",
		PreviousAnnotations: &config.ToolAnnotations{ReadOnlyHint: &tr, DestructiveHint: &tr},
		CurrentAnnotations:  &config.ToolAnnotations{ReadOnlyHint: &tr},
	}))
	// A held hint change that is still a change under the new rule
	// (readOnly true -> false) is not named.
	require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "slack", ToolName: "held_real_flip", Status: storage.ToolApprovalStatusChanged,
		ApprovedHash: "h1", CurrentHash: "h3",
		PreviousAnnotations: &config.ToolAnnotations{ReadOnlyHint: &tr, DestructiveHint: &tr},
		CurrentAnnotations:  &config.ToolAnnotations{ReadOnlyHint: &fa, DestructiveHint: &tr},
	}))

	state, err := rt.storageManager.LoadReadOnlyPrecedenceNoticeState()
	require.NoError(t, err)
	require.Nil(t, state)

	core, logs := observer.New(zapcore.WarnLevel)
	rt.logger = zap.New(core)
	rt.warnReadOnlyPrecedenceOnce()
	state, err = rt.storageManager.LoadReadOnlyPrecedenceNoticeState()
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, []string{"slack:search"}, state.Tools,
		"only approved tools whose tier moved destructive -> read are named")
	assert.Equal(t, []string{"slack:held_by_dispatch", "slack:held_with_other_change"}, state.ReleasedHolds,
		"held tools the dispatch move no longer holds are named apart")
	first := state.NoticedAt

	rt.warnReadOnlyPrecedenceOnce()
	state, err = rt.storageManager.LoadReadOnlyPrecedenceNoticeState()
	require.NoError(t, err)
	assert.Equal(t, first, state.NoticedAt, "a second start leaves the marker as it was")
	assert.Equal(t, 1, logs.FilterMessage(readOnlyPrecedenceNoticeMessage).Len(), "one notice over two starts")
	assert.Equal(t, 1, logs.FilterMessage(readOnlyPrecedenceReleaseMessage).Len(), "one release line over two starts")

	// The records themselves are untouched: no hold, no re-approval.
	recs, err := rt.storageManager.GetToolApprovals("slack", "search")
	require.NoError(t, err)
	assert.Equal(t, storage.ToolApprovalStatusApproved, recs["search"].Status)
}
