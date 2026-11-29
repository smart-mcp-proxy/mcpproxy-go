package mcptasks

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
)

// The 2025-11-25 names must match mcp-go's, so the two can never drift.
func TestLegacyNamesMatchMCPGo(t *testing.T) {
	assert.Equal(t, string(mcp.MethodTasksGet), MethodGet)
	assert.Equal(t, string(mcp.MethodTasksResult), MethodResult)
	assert.Equal(t, string(mcp.MethodTasksList), MethodList)
	assert.Equal(t, string(mcp.MethodTasksCancel), MethodCancel)
	assert.Equal(t, mcp.MethodNotificationTasksStatus, NotificationStatusLegacy)

	assert.Equal(t, string(mcp.TaskStatusWorking), string(StatusWorking))
	assert.Equal(t, string(mcp.TaskStatusInputRequired), string(StatusInputRequired))
	assert.Equal(t, string(mcp.TaskStatusCompleted), string(StatusCompleted))
	assert.Equal(t, string(mcp.TaskStatusFailed), string(StatusFailed))
	assert.Equal(t, string(mcp.TaskStatusCancelled), string(StatusCancelled))
}

func TestExtensionConstants(t *testing.T) {
	assert.Equal(t, "io.modelcontextprotocol/tasks", ExtensionID)
	assert.Equal(t, "io.modelcontextprotocol/related-task", RelatedTaskMetaKey)
	assert.Equal(t, "io.modelcontextprotocol/clientCapabilities", ClientCapabilitiesMetaKey)
	assert.Equal(t, "tasks/update", MethodUpdate)
	assert.Equal(t, "notifications/tasks", NotificationTasks)
	assert.Equal(t, -32021, CodeMissingRequiredClientCapability)
	assert.Equal(t, "task", ResultTypeTask)
}

func TestEraMethods(t *testing.T) {
	assert.Equal(t, []string{MethodGet, MethodResult, MethodList, MethodCancel}, EraCore2025.Methods())
	assert.Equal(t, []string{MethodGet, MethodUpdate, MethodCancel}, EraExtension2026.Methods())
	assert.Empty(t, EraNone.Methods())

	assert.Equal(t, "none", EraNone.String())
	assert.Equal(t, "2025-11-25", EraCore2025.String())
	assert.Equal(t, "2026-07-28", EraExtension2026.String())
}

func TestStatus(t *testing.T) {
	cases := []struct {
		s        Status
		valid    bool
		terminal bool
	}{
		{StatusWorking, true, false},
		{StatusInputRequired, true, false},
		{StatusCompleted, true, true},
		{StatusFailed, true, true},
		{StatusCancelled, true, true},
		{"", false, false},
		{"done", false, false},
		{"Completed", false, false},
	}
	for _, c := range cases {
		assert.Equal(t, c.valid, c.s.Valid(), "valid %q", c.s)
		assert.Equal(t, c.terminal, c.s.IsTerminal(), "terminal %q", c.s)
	}
}
