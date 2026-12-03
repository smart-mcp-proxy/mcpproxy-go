package runtime

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A capture that lists the tool but cannot read its record must not leave an
// earlier capture's observation in place: the stored pending title A would
// otherwise stay approvable although the latest capture listed B.
func TestTitleReview_FailedTitleRecordReadUnobservesTool(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("", "Title A"))
	inc, _ := rt.ServerIncarnation(titleTestServer)
	rt.titleGate.gate(titleTestServer).mu.RLock()
	require.True(t, rt.titleApprovableLocked(titleRecord(t, rt), inc), "precondition: pending title A is approvable")
	rt.titleGate.gate(titleTestServer).mu.RUnlock()

	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "title-read" {
			return errors.New("read failed")
		}
		return nil
	}
	titleCapture(t, rt, titleTool("", "Title B"))
	rt.testHooks.toolApprovalWriteFault = nil

	rec := titleRecord(t, rt)
	require.Equal(t, "Title A", rec.CurrentAnnotationsTitle, "the failed read stored nothing")
	rt.titleGate.gate(titleTestServer).mu.RLock()
	defer rt.titleGate.gate(titleTestServer).mu.RUnlock()
	assert.False(t, rt.titleApprovableLocked(rec, inc), "title A is no longer approvable after a capture listed B")
}

// Adding or removing a title-only annotations object is a title change, not
// an index change: absent and title-free empty annotations are the same to
// the index (review round 25).
func TestTitleReview_TitleOnlyAnnotationsAreNoIndexChange(t *testing.T) {
	ro := true
	titleOnly := &config.ToolAnnotations{Title: "Label"}
	assert.False(t, indexAnnotationsDiffer(nil, titleOnly))
	assert.False(t, indexAnnotationsDiffer(titleOnly, nil))
	assert.False(t, indexAnnotationsDiffer(&config.ToolAnnotations{Title: "A"}, &config.ToolAnnotations{Title: "B"}))
	assert.True(t, indexAnnotationsDiffer(nil, &config.ToolAnnotations{Title: "Label", ReadOnlyHint: &ro}))
	assert.True(t, indexAnnotationsDiffer(titleOnly, &config.ToolAnnotations{ReadOnlyHint: &ro}))
	// Round 26: every zero-valued object is the same as none, so a title-only
	// object becoming {} (or nil becoming {}) is no index change either.
	assert.False(t, indexAnnotationsDiffer(titleOnly, &config.ToolAnnotations{}))
	assert.False(t, indexAnnotationsDiffer(nil, &config.ToolAnnotations{}))
}

// Review round 27: a failed title-record read publishes a listing change only
// when the tool was showing a title; a tool whose titles are all withheld
// showed nothing, so dropping its observation changes no listing.
func TestTitleReview_FailedReadOfTitlelessToolPublishesNoListingChange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    config.TrustMode
		wantPub bool
	}{
		{"withheld title", config.TrustModeManual, false},
		{"emitted title", config.TrustModeAuto, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := titleRuntime(t, nil, tc.mode, storage.ToolApprovalStatusApproved)
			titleCapture(t, rt, titleTool("", "Title A"))
			count := countTitlesChanged(t, rt)
			rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
				if op == "title-read" {
					return errors.New("read failed")
				}
				return nil
			}
			titleCapture(t, rt, titleTool("", "Title A"))
			rt.testHooks.toolApprovalWriteFault = nil
			published := count() > 0
			assert.Equal(t, tc.wantPub, published)
		})
	}
}
