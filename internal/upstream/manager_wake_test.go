package upstream

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func wakeBoolPtr(v bool) *bool { return &v }

// newWakeToolUpstreamServer exposes one read-only tool "echo" whose annotation
// carries a TITLE. The StateView strips that title (Spec 137), so a post-wake
// re-check that compares against the StateView copy refuses an unchanged tool.
// The approval-contract comparison must ignore it on both sides.
func newWakeToolUpstreamServer() *mcpserver.MCPServer {
	srv := mcpserver.NewMCPServer("test-upstream", "0.0.1", mcpserver.WithToolCapabilities(true))
	tool := mcp.NewTool("echo",
		mcp.WithDescription("Echo a message"),
		mcp.WithReadOnlyHintAnnotation(true),
	)
	tool.Annotations.Title = "Echo"
	srv.AddTool(tool, func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	return srv
}

// connectWakeFixture connects one tool upstream and returns the manager, the
// client and the fresh tool definition on that connection.
func connectWakeFixture(t *testing.T) (*Manager, string, *config.ToolMetadata) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	m := newTestManager(t)
	fixture := servertest.NewTestStreamableHTTPServer(newWakeToolUpstreamServer())
	t.Cleanup(func() { closeHTTPFixture(fixture) })
	const server = "wake"
	cfg := &config.ServerConfig{Name: server, Enabled: true, Protocol: "streamable-http", URL: fixture.URL}
	require.NoError(t, m.AddServerConfig(server, cfg))
	client, ok := m.GetClient(server)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	tools, err := client.ListToolsFresh(ctx)
	require.NoError(t, err)
	require.Len(t, tools, 1)
	return m, server, tools[0]
}

// approvalRecordFor is the record a dispatch gate would have captured for the
// fresh definition: the pre-sleep contract, with the title kept out of the
// contract annotations exactly as the approval producer stores it.
func approvalRecordFor(server string, fresh *config.ToolMetadata) *storage.ToolApprovalRecord {
	annotations := fresh.Annotations
	rec := &storage.ToolApprovalRecord{
		ServerName:          server,
		ToolName:            fresh.Name,
		Status:              storage.ToolApprovalStatusApproved,
		CurrentHash:         "recorded-hash",
		CurrentDescription:  fresh.Description,
		CurrentSchema:       fresh.ParamsJSON,
		CurrentOutputSchema: fresh.OutputSchemaJSON,
	}
	if annotations != nil {
		copied := *annotations
		copied.Title = ""
		rec.CurrentAnnotations = &copied
	}
	return rec
}

// A titled tool is released on the first call after the wake: the approval
// contract never reads titles, so the StateView's title strip cannot make an
// unchanged definition look changed.
func TestIdleSleep_WakeReleasesTitledTool(t *testing.T) {
	m, server, fresh := connectWakeFixture(t)
	require.NotEmpty(t, fresh.Annotations.Title, "fixture: the upstream tool carries a title")
	client, ok := m.GetClient(server)
	require.True(t, ok)
	rec := approvalRecordFor(server, fresh)

	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == server })

	epoch, woke, err := m.WakeToolIfSleeping(context.Background(), server, fresh.Name, rec)
	require.NoError(t, err, "an unchanged titled tool must be released")
	assert.True(t, woke)
	assert.NotZero(t, epoch, "the wake returns the connection epoch to pin the dispatch")
	assert.True(t, client.IsConnected())
}

// A tool whose definition changed while the server slept is refused with the
// canonical message, on the connection the wake opened.
func TestIdleSleep_WakeRefusesChangedTool(t *testing.T) {
	m, server, fresh := connectWakeFixture(t)
	client, ok := m.GetClient(server)
	require.True(t, ok)
	rec := approvalRecordFor(server, fresh)
	rec.CurrentDescription = "the pre-sleep description"

	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == server })

	_, woke, err := m.WakeToolIfSleeping(context.Background(), server, fresh.Name, rec)
	require.True(t, woke)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed while the server was sleeping")
}

// resources/read wakes a sleeping server through the same helper.
func TestIdleSleep_ResourceReadWakesSleepingServer(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "r", &config.ServerConfig{Name: "res-srv", Enabled: true}, 1)
	client, ok := m.GetClient("r")
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == "res-srv" })

	_, err := m.ReadResource(context.Background(), "res-srv", "file:///doc0.md")
	require.NoError(t, err)
	assert.True(t, client.IsConnected(), "resources/read must wake a sleeping server")
}

// A server that is down (not sleeping) with reconnect_on_use=false keeps its
// old refusal and never stamps the idle clock.
func TestIdleSleep_DownServerWithoutReconnectOnUseStillRefused(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("down", false))
	client.StateManager.SetError(context.DeadlineExceeded)
	m.SetSleepingChecker(func(string) bool { return false })

	_, err := m.CallTool(context.Background(), "down:any_tool", nil)
	require.Error(t, err, "reconnect_on_use keeps its old meaning for a non-sleeping server")
	assert.True(t, client.LastActivity().IsZero(), "no wake was attempted, so nothing stamped the clock")
	assert.False(t, client.IsConnected())
}

// The reconnect budget is 15 s for every wake and every non-sleeping
// reconnect_on_use recovery (spec 144 "Kept for v1": that flag's budget is
// unchanged).
func TestDispatchReconnectTimeoutIs15s(t *testing.T) {
	ctx, cancel := wakeContext(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	assert.InDelta(t, 15*time.Second, time.Until(deadline), float64(time.Second))
}

// approvalContractMatchesFresh is the release rule: it must answer exactly as
// the v5 approval hash would, with titles excluded on both sides.
func TestApprovalContractMatchesFresh(t *testing.T) {
	fresh := func() *config.ToolMetadata {
		return &config.ToolMetadata{
			Name:        "echo",
			Description: "Echo",
			ParamsJSON:  `{"type":"object","properties":{"text":{"type":"string"}}}`,
			Annotations: &config.ToolAnnotations{
				Title:        "Echo",
				ReadOnlyHint: wakeBoolPtr(true),
			},
		}
	}
	record := func() *storage.ToolApprovalRecord {
		return &storage.ToolApprovalRecord{
			ServerName:         "s",
			ToolName:           "echo",
			Status:             storage.ToolApprovalStatusApproved,
			CurrentHash:        "h",
			CurrentDescription: "Echo",
			CurrentSchema:      `{"properties":{"text":{"type":"string"}},"type":"object"}`,
			CurrentAnnotations: &config.ToolAnnotations{ReadOnlyHint: wakeBoolPtr(true)},
		}
	}

	assert.True(t, approvalContractMatchesFresh(record(), fresh()),
		"key order and the title do not change the contract")

	changed := fresh()
	changed.Description = "Echo v2"
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a changed description is refused")

	changed = fresh()
	changed.ParamsJSON = `{"type":"object","properties":{"n":{"type":"number"}}}`
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a changed input schema is refused")

	changed = fresh()
	changed.OutputSchemaJSON = `{"type":"string"}`
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a new output schema is refused")

	changed = fresh()
	changed.Annotations = &config.ToolAnnotations{ReadOnlyHint: wakeBoolPtr(false)}
	assert.False(t, approvalContractMatchesFresh(record(), changed), "a flipped safety hint is refused")

	titleOnly := fresh()
	titleOnly.Annotations = &config.ToolAnnotations{Title: "Renamed", ReadOnlyHint: wakeBoolPtr(true)}
	assert.True(t, approvalContractMatchesFresh(record(), titleOnly), "a title-only change is never a contract change")

	assert.False(t, approvalContractMatchesFresh(nil, fresh()), "no record cannot certify a definition")

	empty := &storage.ToolApprovalRecord{ServerName: "s", ToolName: "echo"}
	assert.True(t, approvalContractMatchesFresh(empty, fresh()),
		"a record with no contract snapshot cannot contradict the fresh definition")

	legacy := record()
	legacy.CurrentAnnotations = nil
	legacy.HashSchemaVersion = 0
	assert.True(t, approvalContractMatchesFresh(legacy, fresh()),
		"a pre-annotation record keeps the upgrade leniency")
}
