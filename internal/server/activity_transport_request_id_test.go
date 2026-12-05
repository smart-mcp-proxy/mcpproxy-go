package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A REST call answers with X-Request-Id, and the docs promise that
// `mcpproxy activity list --request-id <that id>` finds what the call did.
// The tool_call row's request_id is the attempt id the dispatch minted (Spec
// 124 D2: several attempts can share one HTTP request), so the HTTP id is
// stored beside it as transport_request_id and the request_id filter matches
// either.
func TestActivity_RESTToolCallFindableByXRequestID(t *testing.T) {
	f := newProfilesV3RESTFixture(t, nil)
	key := f.mint("ci-bot", "work-readonly")

	const reqID = "rest-correlation-xrid-1"
	rec := f.callTool(key, "call_tool_read", map[string]interface{}{"name": "github:list_issues", "args_json": "{}"}, reqID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, reqID, rec.Header().Get("X-Request-Id"))

	var call *storage.ActivityRecord
	require.Eventually(t, func() bool {
		records, _, err := f.rt.StorageManager().ListActivities(storage.ActivityFilter{RequestID: reqID, Limit: 100})
		require.NoError(t, err)
		for _, r := range records {
			if r.Type == storage.ActivityTypeToolCall && r.ServerName == "github" && r.ToolName == "list_issues" {
				call = r
				return true
			}
		}
		return false
	}, attributionWait, 10*time.Millisecond, "the tool_call row is found by the response's X-Request-Id")

	assert.Equal(t, reqID, call.TransportRequestID)
	assert.NotEqual(t, reqID, call.RequestID, "request_id stays the attempt id")
	assert.NotEmpty(t, call.RequestID)

	// The attempt id still finds the row (and only rows of that attempt).
	byAttempt, _, err := f.rt.StorageManager().ListActivities(storage.ActivityFilter{RequestID: call.RequestID, Limit: 100})
	require.NoError(t, err)
	require.NotEmpty(t, byAttempt)
	for _, r := range byAttempt {
		assert.Equal(t, call.RequestID, r.RequestID)
	}

	// The REST read door the CLI uses answers the same, for the administrator
	// and for the token that made the call, and shows the field.
	for _, caller := range []string{restV3AdminKey, key} {
		list := f.do(http.MethodGet, "/api/v1/activity?request_id="+reqID+"&type=tool_call", caller, nil, "")
		require.Equal(t, http.StatusOK, list.Code, list.Body.String())
		var body struct {
			Data struct {
				Activities []contracts.ActivityRecord `json:"activities"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(list.Body.Bytes(), &body), list.Body.String())
		require.Len(t, body.Data.Activities, 1, list.Body.String())
		assert.Equal(t, reqID, body.Data.Activities[0].TransportRequestID)
		assert.Equal(t, call.RequestID, body.Data.Activities[0].RequestID)
	}
}

// A refused REST call is correlated the same way: the blocked row carries the
// HTTP request id too.
func TestActivity_RESTRefusedCallFindableByXRequestID(t *testing.T) {
	f := newProfilesV3RESTFixture(t, nil)
	key := f.mint("ci-bot", "work-readonly")

	const reqID = "rest-correlation-xrid-refused"
	rec := f.callTool(key, "call_tool_read", map[string]interface{}{"name": "no-such-server:nothing", "args_json": "{}"}, reqID)
	require.NotEqual(t, http.StatusOK, rec.Code, "the call is refused: %s", rec.Body.String())
	require.Equal(t, reqID, rec.Header().Get("X-Request-Id"), "the refusal answers with the id the docs tell the caller to look up")

	require.Eventually(t, func() bool {
		records, _, err := f.rt.StorageManager().ListActivities(storage.ActivityFilter{RequestID: reqID, Limit: 100})
		require.NoError(t, err)
		for _, r := range records {
			if r.Status != storage.ActivityStatusSuccess && r.TransportRequestID == reqID {
				return true
			}
		}
		return false
	}, attributionWait, 10*time.Millisecond, "the refused call's row is found by the response's X-Request-Id")
}

// An MCP dispatch has no X-Request-Id (the /mcp chain installs none), so its
// rows carry no transport request id, even when something on the way put a
// request id in the context: only the REST mount's id is the response header.
func TestActivity_MCPToolCallHasNoTransportRequestID(t *testing.T) {
	f := newProfilesV3RESTFixture(t, nil)
	registerAttributionSession(f, "s-xrid", "Claude Code", "", "")
	ctx := reqcontext.WithRequestMeta(sessionCtx(adminCtx(), "s-xrid"), reqcontext.RequestMeta{Mount: reqcontext.MountMCP})
	ctx = reqcontext.WithRequestID(ctx, "mcp-ctx-request-id")
	result, err := f.proxy.handleCallToolVariant(ctx, auditCallToolRequest("github:list_issues", nil), contracts.ToolVariantRead)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(t, result))

	rec := waitToolCallFor(t, f, "s-xrid", "github", "list_issues")
	assert.Empty(t, rec.TransportRequestID)
}

// A credential-shaped X-Request-Id (the audit line masks it) is not copied
// onto the activity row, where list, detail and exports would show it whole.
func TestActivity_CredentialShapedXRequestIDNotRecorded(t *testing.T) {
	f := newProfilesV3RESTFixture(t, nil)
	registerAttributionSession(f, "s-xrid-cred", "Claude Code", "", "")
	ctx := reqcontext.WithRequestMeta(sessionCtx(adminCtx(), "s-xrid-cred"), reqcontext.RequestMeta{Mount: reqcontext.MountAPI})
	ctx = reqcontext.WithRequestID(ctx, "mcp_agt_"+strings.Repeat("a1B2", 8))
	result, err := f.proxy.handleCallToolVariant(ctx, auditCallToolRequest("github:list_issues", nil), contracts.ToolVariantRead)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(t, result))

	rec := waitToolCallFor(t, f, "s-xrid-cred", "github", "list_issues")
	assert.Empty(t, rec.TransportRequestID)
	assert.NotContains(t, rec.RequestID, "mcp_agt_")
}
