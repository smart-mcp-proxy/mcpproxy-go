//go:build server

package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-013b/FR-020a on the server edition's raw activity rows.
func TestWithoutStoredTitles(t *testing.T) {
	const marker = "UNREVIEWED"
	for name, row := range map[string]*storage.ActivityRecord{
		"listing": {Type: storage.ActivityTypeInternalToolCall, ToolName: "retrieve_tools", Response: `{"tools":[{"title":"UNREVIEWED"}]}`},
		"failed scan call": {Type: storage.ActivityTypeInternalToolCall, ToolName: "quarantine_security", ErrorMessage: marker,
			Arguments: map[string]interface{}{"operation": "scan_server"}},
		"scan": {Type: storage.ActivityTypeSecurityScan, ErrorMessage: "stderr " + marker,
			Metadata: map[string]interface{}{"findings_summary": map[string]interface{}{marker: float64(1)}}},
	} {
		c := *row
		withoutStoredTitles(&c)
		raw, err := json.Marshal(c)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), marker, name)
		raw, err = json.Marshal(row)
		require.NoError(t, err)
		assert.Contains(t, string(raw), marker, "%s: the stored row is not modified", name)
	}
}
