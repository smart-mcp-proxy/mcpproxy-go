package runtime

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/supervisor"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 137 FR-008 (review round 22): the background verification of a
// re-quarantined server admits an empty tools/list as an observation, so a
// title observed from an earlier listing is no longer served (inspect
// surfaces read EmittedToolTitles) while the retained contract records stay.
func TestTitleReview_QuarantinedEmptyListingUnobservesTitles(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	mcpSrv := mcpserver.NewMCPServer("stage", "0.0.1", mcpserver.WithToolCapabilities(true))
	handler := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	}
	mcpSrv.AddTool(mcp.NewTool("calendar_get_events", mcp.WithDescription("Lists calendar events."), mcp.WithTitleAnnotation("Calendar")), handler)
	upstream := httptest.NewServer(mcpserver.NewStreamableHTTPServer(mcpSrv))
	t.Cleanup(upstream.Close)

	cfg := &config.ServerConfig{Name: "quarantined", URL: upstream.URL, Protocol: "streamable-http", Enabled: true, Quarantined: true, TrustMode: string(config.TrustModeManual)}
	rt, err := New(&config.Config{DataDir: t.TempDir(), Listen: "127.0.0.1:0", Servers: []*config.ServerConfig{cfg}}, "", zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	seedRT05Approval(t, rt)
	rec, err := rt.storageManager.GetToolApproval("quarantined", "calendar_get_events")
	require.NoError(t, err)
	rec.CurrentAnnotationsTitle, rec.ApprovedAnnotationsTitle = "Calendar", "Calendar"
	require.NoError(t, rt.storageManager.SaveToolApproval(rec))

	rt.StartBackgroundInitialization()
	settleQuarantinedCapture(t, rt, "quarantined", upstream.URL)
	require.Eventually(t, func() bool {
		_, ann := rt.EmittedToolTitles("quarantined", "calendar_get_events")
		return ann == "Calendar"
	}, 10*time.Second, 20*time.Millisecond, "precondition: the verified listing observes the approved title")

	mcpSrv.DeleteTools("calendar_get_events")
	require.NoError(t, rt.onUpstreamToolsListChanged(context.Background(), "quarantined"))

	require.Eventually(t, func() bool {
		_, ann := rt.EmittedToolTitles("quarantined", "calendar_get_events")
		return ann == ""
	}, 10*time.Second, 20*time.Millisecond, "the empty listing leaves no title observed")
	rec, err = rt.storageManager.GetToolApproval("quarantined", "calendar_get_events")
	require.NoError(t, err, "the retained contract record is not pruned")
	assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
}

// Review round 24: an empty listing from a client that is no longer the
// current one is reported superseded, so verification re-lists the
// replacement instead of treating the stale result as done.
func TestTitleReview_QuarantinedEmptyListingFromReplacedClientIsSuperseded(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeAuto, storage.ToolApprovalStatusApproved)
	require.NotNil(t, rt.upstreamManager)
	superseded := rt.observeQuarantinedEmptyListing(titleTestServer, &managed.Client{}, supervisor.DiscoveryCapture{}, 0, managed.InventoryCapture{Seq: 1})
	assert.True(t, superseded, "a replaced client's empty listing must be re-listed")
}
