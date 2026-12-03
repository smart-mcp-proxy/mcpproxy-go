package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// An admitted capture that aborts before its title step (here: the baseline
// marker cannot be read) is the latest observation, but its titles were never
// checked: the server's titles stop being served until a capture runs the
// title step again (FR-008: a title is served only after the current process
// admitted AND persisted its observation).
func TestTitleReview_AbortedCaptureWithdrawsObservedTitles(t *testing.T) {
	rt := newBaselineRuntime(t, t.TempDir(), false)
	require.NoError(t, commitTools(t, rt, readNoteRetitled()))
	rec := approvalOf(t, rt, "read_note")
	require.NotNil(t, rec)
	rec.ApprovedAnnotationsTitle = "Read a note (renamed)"
	require.NoError(t, rt.storageManager.SaveToolApproval(rec))
	require.NoError(t, commitTools(t, rt, readNoteRetitled()))
	_, ann := rt.EmittedToolTitles(baselineServer, "read_note")
	require.Equal(t, "Read a note (renamed)", ann, "precondition: the approved title is served")

	other := readNote()
	other.Annotations = &config.ToolAnnotations{Title: "Something else"}
	failBaseline(rt, "read")
	require.ErrorIs(t, commitTools(t, rt, other), errBaselineMarker)
	healBaseline(rt)
	_, ann = rt.EmittedToolTitles(baselineServer, "read_note")
	assert.Empty(t, ann, "the aborted capture's titles were never checked")

	require.NoError(t, commitTools(t, rt, readNoteRetitled()))
	_, ann = rt.EmittedToolTitles(baselineServer, "read_note")
	assert.Equal(t, "Read a note (renamed)", ann, "a complete capture observes the title again")
}

// The review does not offer a title on a quarantined server: the title intent
// is refused there (decision G).
func TestTitleReview_NotApprovableOnQuarantinedServer(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	require.True(t, rt.TitleApprovable(titleRecord(t, rt)))
	sc, err := rt.storageManager.GetUpstreamServer(titleTestServer)
	if err != nil || sc == nil {
		sc = &config.ServerConfig{Name: titleTestServer, Enabled: true}
	}
	sc.Quarantined = true
	require.NoError(t, rt.storageManager.SaveUpstreamServer(sc))
	assert.False(t, rt.TitleApprovable(titleRecord(t, rt)))
}

// Review eligibility reads the durable tool filter too, as the approval path
// does, so the review never offers a title the approval would refuse.
func TestTitleReview_NotApprovableWhenDurableFilterDenies(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
	require.NoError(t, rt.LoadConfiguredServers(nil), "commit the server rows")
	require.NoError(t, rt.storageManager.QuarantineUpstreamServer(titleTestServer, false), "fixture: a trusted server")
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	require.True(t, rt.TitleApprovable(titleRecord(t, rt)))
	row, err := rt.storageManager.GetStoredServer(titleTestServer)
	require.NoError(t, err)
	cfg := *row.Config
	cfg.DisabledTools = []string{titleTestTool}
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&cfg))
	require.False(t, rt.serverQuarantinedInStorage(titleTestServer), "fixture: still trusted")
	require.False(t, rt.IsToolConfigDenied(titleTestServer, titleTestTool), "fixture: the published config still allows the tool")
	assert.False(t, rt.TitleApprovable(titleRecord(t, rt)))
}
