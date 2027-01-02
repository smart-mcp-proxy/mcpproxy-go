package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 137 SC-006: a pass whose only difference is a listing extra tells the
// direct surfaces to rebuild, through the channel that is not dropped.
func TestListingExtrasOnlyChange_AsksForARebuild(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeAuto, storage.ToolApprovalStatusApproved)
	reasons := map[string]int{}
	hook := func(reason string, _ map[string]any) { reasons[reason]++ }
	rt.serversChangedHook.Store(&hook)
	t.Cleanup(func() { rt.serversChangedHook.Store(nil) })
	reported := 0
	rt.SetTitleRepublisher(func(_ string, changed bool) {
		if changed {
			reported++
		}
	})

	pass := func(l *config.ToolListingExtras) (events, reports int) {
		clear(reasons)
		reported = 0
		tool := titleTool("", "")
		tool.Listing = l
		tools := []*config.ToolMetadata{tool}
		held := func() error {
			rt.lastGoodToolsMu.Lock()
			defer rt.lastGoodToolsMu.Unlock()
			rt.storeLastGoodLocked(titleTestServer, tools, managed.InventoryCapture{}, 0)
			return nil
		}
		require.NoError(t, rt.applyDifferentialToolUpdateHeld(context.Background(), titleTestServer, tools, 0, held))
		return reasons[reasonToolListingChanged], reported
	}
	expect := func(what string, want int, l *config.ToolListingExtras) {
		t.Helper()
		events, reports := pass(l)
		assert.Equal(t, want, events, what)
		assert.Equal(t, want, reports, what)
	}

	icon := []toollisting.Icon{{Src: "https://example.com/i.png"}}
	expect("no extras", 0, nil)
	expect("icon added", 1, &config.ToolListingExtras{Icons: icon})
	expect("same again", 0, &config.ToolListingExtras{Icons: icon})
	assert.Zero(t, reasons["tools_changed"], "no contract change")
	expect("task support added", 1, &config.ToolListingExtras{Icons: icon, TaskSupport: "required"})
	expect("extras removed", 1, nil)

	rec, err := rt.storageManager.GetToolApproval(titleTestServer, titleTestTool)
	require.NoError(t, err)
	assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status, "an extra never holds the tool")
}
