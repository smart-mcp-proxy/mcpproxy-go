package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-017a: the republisher hears of every change of the titles
// agents see, without the event bus, and of nothing else.
func TestTitleRepublisher_HearsEmittedTitleChanges(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	// A full queue: the event itself is lost.
	events := make(chan Event)
	rt.eventMu.Lock()
	rt.eventSubs[events] = struct{}{}
	rt.eventMu.Unlock()
	var got []string
	captures := 0
	rt.SetTitleRepublisher(func(server string, changed bool) {
		if changed {
			got = append(got, server)
			return
		}
		assert.Equal(t, titleTestServer, server)
		captures++
	})

	titleCapture(t, rt, titleTool("Create issue", "Create"))
	_, ann := rt.EmittedToolTitles(titleTestServer, titleTestTool)
	require.Equal(t, "Create", ann)
	assert.Equal(t, []string{titleTestServer}, got)
	assert.Zero(t, captures)

	titleCapture(t, rt, titleTool("Create issue", "Create"))
	assert.Len(t, got, 1, "an unchanged capture reports no change")
	assert.Equal(t, 1, captures, "but it reports the capture")
	rt.emitServersChanged("other", map[string]any{"server": titleTestServer})
	assert.Len(t, got, 1, "another reason reports nothing")

	rt.SetTitleRepublisher(nil)
	titleCapture(t, rt, titleTool("New issue", "New"))
	assert.Len(t, got, 1)
}
