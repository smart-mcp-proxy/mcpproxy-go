package main

import (
	"net/http"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Spec 146: `upstream instructions` CLI.

func instructionsCmdFactory() *cobra.Command { return newUpstreamInstructionsCmd() }

func instrView(t *testing.T) string {
	t.Helper()
	return mustJSON(t, contracts.InstructionsResponse{
		Server: "alpha", Incarnation: 4, Status: "changed", ApprovedHistory: []contracts.InstructionsCopy{},
		Approved: &contracts.InstructionsCopy{Text: "Old text.\n", Hash: "in1-old", ApprovedBy: "baseline"},
		Current:  &contracts.InstructionsCurrent{Text: "New text.\n", Hash: "in1-new", Bytes: 10},
	})
}

func TestInstructionsApprove_SendsTheHashAndIncarnationItPrinted(t *testing.T) {
	rec := newRESTRecorder(t, map[string]cannedResponse{
		"GET /api/v1/servers/alpha/instructions":          okResp(instrView(t)),
		"POST /api/v1/servers/alpha/instructions/approve": okResp(`{"status":"approved","changed":true}`),
	})
	out, _, err := runCLI(t, instructionsCmdFactory, "table", "approve", "alpha", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, "in1-new")
	require.Contains(t, out, "New text.")
	require.Contains(t, out, "Approved the instructions of alpha.")
	var post recordedRequest
	for _, r := range rec.all() {
		if r.Method == http.MethodPost {
			post = r
		}
	}
	body := post.jsonBody(t)
	require.Equal(t, "in1-new", body["expected_hash"])
	require.EqualValues(t, 4, body["expected_incarnation"])
}

func TestInstructionsApprove_ExpectHashMismatchSendsNothing(t *testing.T) {
	rec := newRESTRecorder(t, map[string]cannedResponse{
		"GET /api/v1/servers/alpha/instructions": okResp(instrView(t)),
	})
	_, _, err := runCLI(t, instructionsCmdFactory, "table", "approve", "alpha", "--yes", "--expect-hash", "in1-other")
	require.Error(t, err)
	for _, r := range rec.all() {
		require.NotEqual(t, http.MethodPost, r.Method)
	}
}

func TestInstructionsApprove_StaleIsARefusal(t *testing.T) {
	newRESTRecorder(t, map[string]cannedResponse{
		"GET /api/v1/servers/alpha/instructions": okResp(instrView(t)),
		"POST /api/v1/servers/alpha/instructions/approve": {http.StatusConflict,
			`{"success":false,"error":"review_out_of_date: x","error_code":"review_out_of_date","stale":{"instructions":"changed"}}`},
	})
	_, _, err := runCLI(t, instructionsCmdFactory, "table", "approve", "alpha", "--yes")
	require.ErrorContains(t, err, "changed after they were shown")
}

func TestInstructionsShowDiff(t *testing.T) {
	newRESTRecorder(t, map[string]cannedResponse{
		"GET /api/v1/servers/alpha/instructions": okResp(instrView(t)),
	})
	out, _, err := runCLI(t, instructionsCmdFactory, "table", "alpha", "--diff")
	require.NoError(t, err)
	require.Contains(t, out, "-Old text.")
	require.Contains(t, out, "+New text.")
}

func TestInstructionsBlock(t *testing.T) {
	newRESTRecorder(t, map[string]cannedResponse{
		"POST /api/v1/servers/alpha/instructions/block": okResp(`{"status":"blocked","changed":true}`),
	})
	out, _, err := runCLI(t, instructionsCmdFactory, "table", "block", "alpha")
	require.NoError(t, err)
	require.Contains(t, out, "are blocked")
}
