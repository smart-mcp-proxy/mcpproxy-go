package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 137 FR-017a: the republisher hears of every change of the titles
// agents see without the event bus, and of each fresh listing, which shows
// that the server can be listed. A re-applied snapshot shows nothing.
func TestTitleRepublisher_HearsTitleChangesAndFreshListings(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	// A full queue: the event itself is lost.
	events := make(chan Event)
	rt.eventMu.Lock()
	rt.eventSubs[events] = struct{}{}
	rt.eventMu.Unlock()
	var got []bool
	rt.SetTitleRepublisher(func(server string, changed bool) {
		assert.Equal(t, titleTestServer, server)
		got = append(got, changed)
	})
	apply := func(title string, seq uint64, mode inventoryMode) {
		t.Helper()
		got = nil
		require.NoError(t, rt.applyInventoryGuarded(context.Background(), titleTestServer,
			[]*config.ToolMetadata{titleTool("Create issue", title)}, rt.committedGenForTest(titleTestServer),
			inventoryRef{capture: managed.InventoryCapture{Seq: seq}, mode: mode}, nil, nil))
	}

	apply("Create", 1, inventoryDefinitions)
	_, ann := rt.EmittedToolTitles(titleTestServer, titleTestTool)
	require.Equal(t, "Create", ann)
	assert.Equal(t, []bool{true, false}, got, "the change, then the listing")

	apply("Create", 1, inventoryReconcile)
	assert.Empty(t, got, "a re-applied snapshot is not a listing")

	apply("Create", 2, inventoryDefinitions)
	assert.Equal(t, []bool{false}, got, "a listing without a change")

	got = nil
	rt.emitServersChanged("other", map[string]any{"server": titleTestServer})
	assert.Empty(t, got)
	rt.SetTitleRepublisher(nil)
	apply("New", 3, inventoryDefinitions)
	assert.Empty(t, got)
}
