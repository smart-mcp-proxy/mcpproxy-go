package runtime

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolreview"
)

// Spec 137 FR-012: the bound server approval approves the titles the request
// names, in the storage transaction that clears the quarantine.

func serverTitleTool(name, title string) *config.ToolMetadata {
	ro := true
	t := &config.ToolMetadata{
		ServerName: titleTestServer, Name: name, RawName: name,
		Description: "Does " + name, ParamsJSON: titleTestSchema, Hash: "h-" + name,
		Annotations: &config.ToolAnnotations{ReadOnlyHint: &ro},
	}
	if title != "" {
		t.Listing = &config.ToolListingExtras{Title: title}
	}
	return t
}

func serverTitleRuntime(t *testing.T, quarantined bool, tools ...*config.ToolMetadata) *Runtime {
	t.Helper()
	sc := manualStdio(titleTestServer, quarantined)
	sc.TrustMode = string(config.TrustModeManual)
	rt, _ := newSpec116Runtime(t, nil, sc)
	_, err := rt.checkToolApprovals(titleTestServer, tools)
	require.NoError(t, err)
	return rt
}

func serverTitleRecord(t *testing.T, rt *Runtime, tool string) *storage.ToolApprovalRecord {
	t.Helper()
	rec, err := rt.storageManager.GetToolApproval(titleTestServer, tool)
	require.NoError(t, err)
	return rec
}

func serverTitleHashes(t *testing.T, rt *Runtime) map[string]string {
	t.Helper()
	recs, err := rt.storageManager.ListToolApprovals(titleTestServer)
	require.NoError(t, err)
	out := map[string]string{}
	for _, r := range recs {
		out[r.ToolName] = reviewFingerprint(r)
	}
	return out
}

func serverTitleInc(t *testing.T, rt *Runtime) int64 {
	t.Helper()
	inc, ok := rt.ServerIncarnation(titleTestServer)
	require.True(t, ok)
	return inc
}

func approveServerTitles(t *testing.T, rt *Runtime, blocks, titles []string) (TitleApprovalOutcome, error) {
	t.Helper()
	return rt.CommitServerApprovalTitlesAt(titleTestServer, serverTitleInc(t, rt), blocks, serverTitleHashes(t, rt), titles, "api", func() error { return nil })
}

func TestServerApprovalTitles_NamedTitlesApprovedWithServer(t *testing.T) {
	rt := serverTitleRuntime(t, true, serverTitleTool("a", "Alpha"), serverTitleTool("b", "Beta"))
	assert.False(t, rt.TitleApprovable(serverTitleRecord(t, rt, "a")), "the per-tool door still refuses a quarantined server")
	assert.True(t, rt.TitleApprovableWithServer(serverTitleRecord(t, rt, "a")))

	// Read at the emit: the coalescer may publish it under a later reason.
	var announced atomic.Bool
	hook := func(reason string, _ map[string]any) {
		if reason == "tool_titles_changed" {
			announced.Store(true)
		}
	}
	rt.serversChangedHook.Store(&hook)
	events := rt.SubscribeEvents()
	defer rt.UnsubscribeEvents(events)
	out, err := approveServerTitles(t, rt, nil, []string{"a"})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		select {
		case ev := <-events:
			return ev.Type == EventTypeActivityToolTitleChange && ev.Payload["tool_name"] == "a"
		default:
			return false
		}
	}, 10*time.Second, time.Millisecond, "the title approval has an activity row")
	assert.True(t, announced.Load(), "the listings are told to rebuild")
	gate := rt.titleGate.gate(titleTestServer)
	gate.mu.RLock()
	assert.True(t, rt.titleGate.showingLocked(titleTestServer, "a"))
	gate.mu.RUnlock()
	assert.Equal(t, TitleApprovalOutcome{Approved: 2, TitlesApproved: 1}, out)
	assert.False(t, spec116Live(rt, titleTestServer).Quarantined)

	a, b := serverTitleRecord(t, rt, "a"), serverTitleRecord(t, rt, "b")
	assert.Equal(t, storage.ToolApprovalStatusApproved, a.Status)
	assert.Equal(t, "Alpha", a.ApprovedTitle)
	assert.Nil(t, a.TitleHeldEvidence)
	assert.Equal(t, storage.ToolApprovalStatusApproved, b.Status)
	assert.Empty(t, b.ApprovedTitle, "a title that was not named stays withheld")
	top, _ := rt.EmittedToolTitles(titleTestServer, "a")
	assert.Equal(t, "Alpha", top)
	top, _ = rt.EmittedToolTitles(titleTestServer, "b")
	assert.Empty(t, top)
	assert.False(t, rt.TitleApprovableWithServer(b), "a trusted server uses the per-tool door")
}

func TestServerApprovalTitles_NoIntentApprovesNoTitle(t *testing.T) {
	rt := serverTitleRuntime(t, true, serverTitleTool("a", "Alpha"))
	_, err := rt.CommitServerApprovalAt(titleTestServer, serverTitleInc(t, rt), nil, serverTitleHashes(t, rt), "api", func() error { return nil })
	require.NoError(t, err)
	assert.Empty(t, serverTitleRecord(t, rt, "a").ApprovedTitle)
}

// An approved tool whose only open item is its title: the contract is not
// re-approved, on a re-quarantined and on an already trusted server.
func TestServerApprovalTitles_ApprovedToolTitleOnly(t *testing.T) {
	for _, quarantined := range []bool{true, false} {
		rt := serverTitleRuntime(t, true, serverTitleTool("a", "Alpha"))
		_, err := approveServerTitles(t, rt, nil, nil)
		require.NoError(t, err)
		if quarantined {
			_, err := rt.Commit("quarantine", func(tx *CommitTx) error { return tx.SetQuarantined(titleTestServer, true) })
			require.NoError(t, err)
			_, err = rt.checkToolApprovals(titleTestServer, []*config.ToolMetadata{serverTitleTool("a", "Alpha")})
			require.NoError(t, err)
		}
		before := serverTitleRecord(t, rt, "a")
		require.Equal(t, storage.ToolApprovalStatusApproved, before.Status)
		out, err := approveServerTitles(t, rt, nil, []string{"a"})
		require.NoError(t, err)
		assert.Equal(t, TitleApprovalOutcome{TitlesApproved: 1}, out)
		after := serverTitleRecord(t, rt, "a")
		assert.Equal(t, "Alpha", after.ApprovedTitle)
		assert.Equal(t, before.ApprovedAt, after.ApprovedAt)
		assert.Equal(t, before.ApprovedBy, after.ApprovedBy)
		assert.Equal(t, before.ApprovedHash, after.ApprovedHash)
	}
}

// A commit that fails after the approval hook approves no title, and the
// same request succeeds when it is sent again.
func TestServerApprovalTitles_FailedCommitApprovesNoTitle(t *testing.T) {
	for _, stage := range []string{"disk", "storage"} {
		t.Run(stage, func(t *testing.T) {
			rt := serverTitleRuntime(t, true, serverTitleTool("a", "Alpha"))
			hashes := serverTitleHashes(t, rt)
			inject := func(string) error { return errors.New("injected " + stage) }
			if stage == "disk" {
				rt.testHooks.diskWriteFault = inject
			} else {
				rt.testHooks.storageFault = inject
			}
			_, err := approveServerTitles(t, rt, nil, []string{"a"})
			require.ErrorContains(t, err, "injected "+stage)
			rec := serverTitleRecord(t, rt, "a")
			assert.Empty(t, rec.ApprovedTitle)
			assert.NotNil(t, rec.TitleHeldEvidence)
			assert.True(t, spec116Live(rt, titleTestServer).Quarantined)
			top, _ := rt.EmittedToolTitles(titleTestServer, "a")
			assert.Empty(t, top)

			rt.testHooks.diskWriteFault, rt.testHooks.storageFault = nil, nil
			_, err = rt.CommitServerApprovalTitlesAt(titleTestServer, serverTitleInc(t, rt), nil, hashes, []string{"a"}, "api", func() error { return nil })
			require.NoError(t, err)
			assert.Equal(t, "Alpha", serverTitleRecord(t, rt, "a").ApprovedTitle)
		})
	}
}

// Every named tool is checked before anything is written.
func TestServerApprovalTitles_BadTargetRefusesWholeApproval(t *testing.T) {
	cases := []struct {
		name    string
		titles  []string
		blocks  []string
		prepare func(t *testing.T, rt *Runtime, hashes map[string]string)
		invalid bool
	}{
		{name: "unknown tool", titles: []string{"a", "gone"}},
		{name: "no pending title", titles: []string{"plain"}},
		{name: "blocked by this request", titles: []string{"a"}, blocks: []string{"a"}, invalid: true},
		{name: "fingerprint moved", titles: []string{"a"}, prepare: func(_ *testing.T, _ *Runtime, h map[string]string) { h["a"] = "rv3-old" }},
		{name: "not in the review", titles: []string{"a"}, prepare: func(_ *testing.T, _ *Runtime, h map[string]string) { delete(h, "a") }},
		{name: "changed contract", titles: []string{"a"}, prepare: func(t *testing.T, rt *Runtime, h map[string]string) {
			rec := serverTitleRecord(t, rt, "a")
			rec.Status = storage.ToolApprovalStatusChanged
			require.NoError(t, rt.storageManager.SaveToolApproval(rec))
			h["a"] = reviewFingerprint(rec)
		}},
		{name: "blocked earlier", titles: []string{"a"}, prepare: func(t *testing.T, rt *Runtime, h map[string]string) {
			rec := serverTitleRecord(t, rt, "a")
			rec.Status, rec.Disabled = storage.ToolApprovalStatusApproved, true
			require.NoError(t, rt.storageManager.SaveToolApproval(rec))
			h["a"] = reviewFingerprint(rec)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := serverTitleRuntime(t, true, serverTitleTool("a", "Alpha"), serverTitleTool("plain", ""))
			hashes := serverTitleHashes(t, rt)
			if tc.prepare != nil {
				tc.prepare(t, rt, hashes)
			}
			saved := false
			_, err := rt.CommitServerApprovalTitlesAt(titleTestServer, serverTitleInc(t, rt), tc.blocks, hashes, tc.titles, "api", func() error { saved = true; return nil })
			var stale *toolreview.StaleToolReviewError
			if tc.invalid {
				require.ErrorIs(t, err, ErrTitleIntentInvalid)
			} else {
				require.ErrorAs(t, err, &stale)
			}
			assert.False(t, saved, "nothing is committed")
			assert.True(t, spec116Live(rt, titleTestServer).Quarantined)
			assert.Empty(t, serverTitleRecord(t, rt, "a").ApprovedTitle)
			assert.Equal(t, storage.ToolApprovalStatusPending, serverTitleRecord(t, rt, "plain").Status)
		})
	}
}

func TestServerApprovalTitles_UnboundRefused(t *testing.T) {
	rt := serverTitleRuntime(t, true, serverTitleTool("a", "Alpha"))
	_, err := rt.CommitServerApprovalTitlesAt(titleTestServer, serverTitleInc(t, rt), nil, nil, []string{"a"}, "api", func() error { return nil })
	require.ErrorIs(t, err, ErrTitleIntentInvalid)
	assert.True(t, spec116Live(rt, titleTestServer).Quarantined)
}
