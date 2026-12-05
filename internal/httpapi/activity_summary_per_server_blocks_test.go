package httpapi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// QA of v0.76.0-rc.2 (defect B): a server's 24 h line counted a call that
// MCPProxy's policy refused (here: a quarantined server) as an error. A
// policy block is counted apart, by the rule the work sessions use; a call
// whose arguments failed validation is an ordinary error.
func TestActivitySummaryPerServer_BlocksAreNotErrors(t *testing.T) {
	ts := time.Now().UTC().Add(-time.Minute)
	records := []*storage.ActivityRecord{
		// Quarantined: the call is refused by a sole blocking decision.
		{Type: storage.ActivityTypePolicyDecision, ServerName: "quarantined", ToolName: "echo", Status: storage.ActivityStatusBlocked, Timestamp: ts},
		// An output policy that withheld a result: status error, proxy_policy.
		{Type: storage.ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: storage.ActivityStatusError,
			ErrorClass: storage.ErrorClassProxyPolicy, FaultDomain: "proxy", Timestamp: ts},
		// Invalid arguments: proxy_policy in the client domain, an error.
		{Type: storage.ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: storage.ActivityStatusError,
			ErrorClass: storage.ErrorClassProxyPolicy, FaultDomain: storage.FaultDomainClient, Timestamp: ts},
		// An upstream failure and a success.
		{Type: storage.ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: storage.ActivityStatusError,
			ErrorClass: "tool_error", FaultDomain: "upstream", Timestamp: ts},
		{Type: storage.ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: storage.ActivityStatusSuccess, Timestamp: ts},
	}
	srv := NewServer(&callParityController{activities: records, snap: buildUsageSnapshot(records...)}, zap.NewNop().Sugar(), nil)

	summary := getSummary(t, srv)
	byName := map[string]contracts.ActivityPerServer{}
	for _, ps := range summary.PerServer {
		byName[ps.Name] = ps
	}

	q := byName["quarantined"]
	assert.Equal(t, 1, q.Calls)
	assert.Equal(t, 0, q.Errors, "a call refused by quarantine is not an error")
	assert.Equal(t, 1, q.Blocked)

	e := byName["everything"]
	assert.Equal(t, 4, e.Calls)
	assert.Equal(t, 2, e.Errors, "the validation refusal and the upstream failure")
	assert.Equal(t, 1, e.Blocked, "the output-policy refusal")

	// The totals are unchanged: call_error_count still counts every failed
	// call, blocks included.
	assert.Equal(t, 5, summary.CallCount)
	assert.Equal(t, 4, summary.CallErrorCount)
}
