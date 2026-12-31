package httpapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-010a/FR-013b/FR-013d: history is read without titles by a
// scoped caller, whatever version wrote the row, and as written by an
// administrator.
func TestStoredTitles_ScopedReadsCarryNone(t *testing.T) {
	const title = "UNREVIEWED"
	rows := map[string]*storage.ActivityRecord{
		"listing": {Type: storage.ActivityTypeInternalToolCall, ToolName: "retrieve_tools",
			Response: `{"tools":[{"name":"a:x","annotations":{"title":"UNREVIEWED"}}]}`},
		"inspect diff": {Type: storage.ActivityTypeInternalToolCall, ToolName: "quarantine_security", ServerName: "p",
			Arguments: map[string]interface{}{"operation": "inspect_tools"},
			Response:  `{"tools":[{"tool_name":"x","diff":{"description":"d","annotations":"+{\"title\":\"UNREVIEWED\"}"}}]}`},
		"cut body": {Type: storage.ActivityTypeInternalToolCall, ToolName: "describe_tool",
			Response: `{"tools":[{"title":"UNREVIEWED"` + storage.ActivityResponseTruncationMarker},
		"contract change": {Type: storage.ActivityTypeToolQuarantineChange, ServerName: "p", ToolName: "x",
			Metadata: map[string]interface{}{"old_annotations": `{"title":"UNREVIEWED"}`, "new_annotations": `{"title":"UNREVIEWED"}`}},
	}
	srv := &Server{}
	scoped := agentCtxFor("scoped-ci", "p")
	for name, row := range rows {
		t.Run(name, func(t *testing.T) {
			admin := storageToContractActivity(row)
			redactForeignIdentity(context.Background(), row, &admin)
			raw, err := json.Marshal(admin)
			require.NoError(t, err)
			assert.Contains(t, string(raw), title, "an administrator reads history as written")

			record := storageToContractActivity(row)
			redactForeignIdentity(scoped, row, &record)
			raw, err = json.Marshal(record)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), title)

			raw, err = json.Marshal(srv.ActivityProjector()(row))
			require.NoError(t, err)
			assert.NotContains(t, string(raw), title, "the server edition's user door")

			export := storageToContractActivityForExport(row, true)
			redactForeignIdentity(scoped, row, &export)
			raw, err = json.Marshal(export)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), title)

			stored, err := json.Marshal(row)
			require.NoError(t, err)
			assert.Contains(t, string(stored), title, "the stored row is not modified")
		})
	}
}

func TestStoredTitles_LiveEvents(t *testing.T) {
	srv := &Server{}
	scoped := agentCtxFor("scoped-ci", "p")
	for name, evt := range map[string]internalRuntime.Event{
		"contract change": {Type: internalRuntime.EventTypeActivityToolQuarantineChange, Payload: map[string]interface{}{
			"server_name": "p", "metadata": `{"old_annotations":"{\"title\":\"UNREVIEWED\"}","action":"approved"}`}},
		"undecodable metadata": {Type: internalRuntime.EventTypeActivityToolQuarantineChange, Payload: map[string]interface{}{
			"server_name": "p", "metadata": `{"old_annotations":"{\"title\":\"UNREVIEWED`}},
		"inspect": {Type: internalRuntime.EventTypeActivityInternalToolCall, Payload: map[string]interface{}{
			"target_server": "p", "internal_tool_name": "quarantine_security", "arguments": map[string]interface{}{"operation": "inspect_tools"},
			"response": map[string]interface{}{"tools": []interface{}{map[string]interface{}{"title": "UNREVIEWED"}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(srv.renderEventPayloadForCaller(scoped, evt))
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "UNREVIEWED")
			assert.Contains(t, string(raw), `"p"`)

			if name == "inspect" {
				_, walkable := srv.renderEventPayloadForCaller(scoped, evt)["response"].(map[string]interface{})
				assert.True(t, walkable, "the sensitive-data masker walks values, not raw JSON")
			}

			raw, err = json.Marshal(srv.renderEventPayloadForCaller(context.Background(), evt))
			require.NoError(t, err)
			assert.Contains(t, string(raw), "UNREVIEWED", "an administrator gets the event as published")
		})
	}
}

func TestStoredTitles_ToolCallHistory(t *testing.T) {
	srv := &Server{}
	readOnly := true
	call := &contracts.ToolCallRecord{ID: "1", ServerName: "p", Annotations: &contracts.ToolAnnotation{Title: "UNREVIEWED", ReadOnlyHint: &readOnly}}
	got := srv.convertToolCallPointers(agentCtxFor("scoped-ci", "p"), []*contracts.ToolCallRecord{call})
	require.Len(t, got, 1)
	assert.Empty(t, got[0].Annotations.Title)
	assert.Equal(t, &readOnly, got[0].Annotations.ReadOnlyHint)
	assert.Equal(t, "UNREVIEWED", call.Annotations.Title, "the shared record is not modified")
	got = srv.convertToolCallPointers(context.Background(), []*contracts.ToolCallRecord{call})
	assert.Equal(t, "UNREVIEWED", got[0].Annotations.Title)
}
