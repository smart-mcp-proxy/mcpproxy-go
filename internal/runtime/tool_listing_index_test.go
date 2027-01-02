package runtime

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

func readNoteWithExtras(meta string) *config.ToolMetadata {
	n := readNote()
	n.Listing = &config.ToolListingExtras{Meta: json.RawMessage(meta), DeferLoading: true}
	n.ListingDigest = toollisting.ListingDigest(n.Listing)
	return n
}

func indexedReadNote(t *testing.T, rt *Runtime) *config.ToolMetadata {
	t.Helper()
	tools, err := rt.indexManager.GetToolsByServer(baselineServer)
	require.NoError(t, err)
	require.Len(t, tools, 1)
	return tools[0]
}

// Spec 137 FR-006(a): a change of the extras alone rewrites the index
// document; a title-only change does not.
func TestListingExtras_ExtrasOnlyChangeReachesTheIndex(t *testing.T) {
	rt := seedApproved(t)
	require.Empty(t, indexedReadNote(t, rt).ListingDigest)

	n := readNoteWithExtras(`{"v":1}`)
	_, err := captureAt(t, rt, 2, n)
	require.NoError(t, err)
	assert.Equal(t, n.ListingDigest, indexedReadNote(t, rt).ListingDigest)

	writes := 0
	rt.testHooks.toolIndexWriteFault = func(string) error { writes++; return nil }
	titled := readNoteWithExtras(`{"v":1}`)
	titled.Listing.Title = "Read a note, titled"
	_, err = captureAt(t, rt, 3, titled)
	require.NoError(t, err)
	assert.Zero(t, writes, "a title-only change never writes the index")

	_, err = captureAt(t, rt, 4, readNote())
	require.NoError(t, err)
	assert.Equal(t, 1, writes)
	assert.Empty(t, indexedReadNote(t, rt).ListingDigest, "extras the upstream dropped leave the index")
}

// Spec 137 FR-006(a): extras can never make a tool uncallable. A failed write
// of extras alone publishes the capture and is tried again by the next pass.
func TestListingExtras_IndexWriteFailureNeverMarksServerDirty(t *testing.T) {
	rt := seedApproved(t)
	rt.testHooks.toolIndexWriteFault = func(string) error { return errInjectedWrite }
	n := readNoteWithExtras(`{"v":1}`)
	published, err := captureAt(t, rt, 2, n)
	require.NoError(t, err)
	assert.True(t, published)
	assert.False(t, rt.ToolReviewDirty(baselineServer))
	assert.Empty(t, indexedReadNote(t, rt).ListingDigest)

	healWrites(rt)
	_, err = captureAt(t, rt, 3, readNoteWithExtras(`{"v":1}`))
	require.NoError(t, err)
	assert.Equal(t, n.ListingDigest, indexedReadNote(t, rt).ListingDigest)
}

// A hint change that comes with an extras change keeps the strict rule.
func TestListingExtras_HintAndExtrasWriteFailureMarksServerDirty(t *testing.T) {
	rt := seedApproved(t)
	rt.testHooks.toolIndexWriteFault = func(string) error { return errInjectedWrite }
	n := readNoteHintSpelled()
	n.Listing = &config.ToolListingExtras{DeferLoading: true}
	_, err := captureAt(t, rt, 2, n)
	require.Error(t, err)
	assert.True(t, rt.ToolReviewDirty(baselineServer))
}

// Spec 137 FR-020: rows from the index fallback carry the stored extras.
func TestGetServerTools_IndexFallbackCarriesListingExtras(t *testing.T) {
	rt := newTestRuntime(t)
	const server = "srv"
	seedStateViewServer(t, rt, server, true, []stateview.ToolInfo{})
	require.NoError(t, rt.indexManager.BatchIndexTools([]*config.ToolMetadata{
		{Name: "rich", ServerName: server, Hash: "1", Listing: &config.ToolListingExtras{Title: "Unreviewed", TaskSupport: "optional"}},
		{Name: "plain", ServerName: server, Hash: "2"},
	}))
	tools, err := rt.GetServerTools(server)
	require.NoError(t, err)
	require.Len(t, tools, 2)
	for _, row := range tools {
		if row["name"] == "plain" {
			assert.NotContains(t, row, "listing")
			continue
		}
		assert.Equal(t, &config.ToolListingExtras{TaskSupport: "optional"}, row["listing"])
		assert.Equal(t, true, row["titles_unverified"])
	}
}
