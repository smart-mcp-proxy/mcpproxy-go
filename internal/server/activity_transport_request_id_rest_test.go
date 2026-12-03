package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/limiter"
)

// restActivityByRequestID reads GET /api/v1/activity?request_id=<id> as the
// given credential, the way `mcpproxy activity list --request-id` does.
func (f *restV3Fixture) restActivityByRequestID(key, query string) []contracts.ActivityRecord {
	f.t.Helper()
	rec := f.do(http.MethodGet, "/api/v1/activity?"+query, key, nil, "")
	require.Equal(f.t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Data struct {
			Activities []contracts.ActivityRecord `json:"activities"`
		} `json:"data"`
	}
	require.NoError(f.t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return body.Data.Activities
}

// waitRESTActivity polls the REST read door until want rows match.
func (f *restV3Fixture) waitRESTActivity(key, query string, want int) []contracts.ActivityRecord {
	f.t.Helper()
	var rows []contracts.ActivityRecord
	require.Eventually(f.t, func() bool {
		rows = f.restActivityByRequestID(key, query)
		return len(rows) >= want
	}, attributionWait, 10*time.Millisecond, "expected %d rows for %s", want, query)
	return rows
}

// limitTokenCalls gives every agent token a budget of n calls and installs the
// runtime's own shed observer on the proxy's upstream manager: the fixture's
// proxy owns a separate manager, so the runtime does not install it there.
func (f *restV3Fixture) limitTokenCalls(n int) {
	f.t.Helper()
	um := f.proxy.upstreamManager
	um.Limiters().TokenRates().SetDefault(limiter.RateSpec{PerMinute: n, Burst: n})
	um.SetRejectionObserver(f.rt.RejectionObserver())
}

// A REST call refused by a per-token rate limit answers 429 with an
// X-Request-Id, and looking that id up as the calling credential finds exactly
// one rejected row: its request_id is the attempt id, its
// transport_request_id is the HTTP id.
func TestActivity_TransportRequestIDREST_LimiterRejection(t *testing.T) {
	t.Setenv("CI", "")
	f := newProfilesV3RESTFixture(t, nil)
	f.limitTokenCalls(1)
	key := f.mint("limited-bot", "work-readonly")
	args := map[string]interface{}{"name": "github:list_issues", "args_json": "{}"}

	first := f.callTool(key, "call_tool_read", args, "")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())

	rec := f.callTool(key, "call_tool_read", args, "")
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	reqID := rec.Header().Get("X-Request-Id")
	require.NotEmpty(t, reqID)

	var rows []contracts.ActivityRecord
	require.Eventually(t, func() bool {
		rows = rows[:0]
		for _, r := range f.restActivityByRequestID(key, "request_id="+reqID+"&type=tool_call") {
			if r.Status == storage.ActivityStatusRejected {
				rows = append(rows, r)
			}
		}
		return len(rows) == 1
	}, attributionWait, 10*time.Millisecond, "one rejected row is found by the 429's X-Request-Id")

	assert.Equal(t, reqID, rows[0].TransportRequestID)
	assert.NotEmpty(t, rows[0].RequestID)
	assert.NotEqual(t, reqID, rows[0].RequestID, "request_id stays the per-attempt id")
	assert.Equal(t, "github", rows[0].ServerName)
	assert.Equal(t, "list_issues", rows[0].ToolName)

	// Only that one request's rows: the first (successful) call is not in it.
	all := f.restActivityByRequestID(key, "request_id="+reqID)
	for _, r := range all {
		assert.Equal(t, reqID, r.TransportRequestID)
	}

	// Once everything queued is persisted, the attempt is one row, by either
	// id and with no status filter: no extra error row for the same attempt.
	f.settle()
	for _, q := range []string{"request_id=" + reqID, "request_id=" + rows[0].RequestID} {
		got := f.restActivityByRequestID(key, q+"&type=tool_call")
		require.Len(t, got, 1, q)
		assert.Equal(t, storage.ActivityStatusRejected, got[0].Status, q)
		assert.Equal(t, rows[0].ID, got[0].ID, q)
	}
}

// A caller-sent X-Request-Id that contains the credential the same request
// presents is replaced by ingress. The row is found by the response id, never
// by the submitted value. The key is a plain one (no credential shape), sent
// over TCP, so only the same-request check can catch it.
func TestActivity_TransportRequestIDREST_CredentialReplaced(t *testing.T) {
	f := newProfilesV3RESTFixture(t, nil)
	key := restV3AdminKey
	sent := "trace-" + key
	require.True(t, reqcontext.IsValidRequestID(sent), "the submitted id is otherwise a valid request id")
	require.False(t, audit.LooksLikeCredential(sent), "and has no credential shape")

	rec := f.callTool(key, "call_tool_read", map[string]interface{}{"name": "github:list_issues", "args_json": "{}"}, sent)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := rec.Header().Get("X-Request-Id")
	require.NotEmpty(t, got)
	require.NotEqual(t, sent, got, "ingress replaces an id that carries the request's own credential")
	assert.NotContains(t, got, key)

	rows := f.waitRESTActivity(key, "request_id="+got+"&type=tool_call", 1)
	require.Len(t, rows, 1)
	assert.Equal(t, got, rows[0].TransportRequestID)
	assert.NotEqual(t, got, rows[0].RequestID)

	// Make sure everything queued is persisted before the "finds nothing" check.
	f.settle()
	assert.Empty(t, f.restActivityByRequestID(key, "request_id="+sent))
	assert.Empty(t, f.restActivityByRequestID(restV3AdminKey, "request_id="+sent))
	stored, _, err := f.rt.StorageManager().ListActivities(storage.ActivityFilter{RequestID: sent, Limit: 100})
	require.NoError(t, err)
	assert.Empty(t, stored)
	for _, r := range f.activities() {
		assert.NotContains(t, r.TransportRequestID, key)
		assert.NotContains(t, r.RequestID, key)
	}
}

// A REST code_execution: its script's sub-calls share the HTTP request, so the
// response's X-Request-Id finds both (one dispatched, one shed at admission by
// the token's rate budget), each with its own attempt id. parent_id=<the run's
// request_id> returns only the linked, dispatched child.
func TestActivity_TransportRequestIDREST_CodeExecutionSubCalls(t *testing.T) {
	t.Setenv("CI", "")
	f := newProfilesV3RESTFixture(t, func(cfg *config.Config) { cfg.EnableCodeExecution = true })
	f.limitTokenCalls(1)
	key := f.mint("script-bot", "work-full")

	code := `var a = call_tool("github", "list_issues", {}); var b = call_tool("github", "list_issues", {}); ({ a: a.ok, b: b.ok })`
	rec := f.do(http.MethodPost, "/api/v1/code/exec", key, map[string]interface{}{"code": code}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	reqID := rec.Header().Get("X-Request-Id")
	require.NotEmpty(t, reqID)
	assertSubCallOutcomes(t, rec)

	var calls []contracts.ActivityRecord
	require.Eventually(t, func() bool {
		calls = calls[:0]
		for _, r := range f.restActivityByRequestID(key, "request_id="+reqID+"&type=tool_call") {
			if r.ServerName == "github" && r.ToolName == "list_issues" {
				calls = append(calls, r)
			}
		}
		return len(calls) >= 2
	}, attributionWait, 10*time.Millisecond, "both sub-calls are found by the response's X-Request-Id")
	require.Len(t, calls, 2)

	var dispatched, shed *contracts.ActivityRecord
	for i := range calls {
		assert.Equal(t, reqID, calls[i].TransportRequestID)
		switch calls[i].Status {
		case storage.ActivityStatusSuccess:
			dispatched = &calls[i]
		case storage.ActivityStatusRejected:
			shed = &calls[i]
		}
	}
	require.NotNil(t, dispatched, "one sub-call dispatched: %+v", calls)
	require.NotNil(t, shed, "one sub-call was shed at admission: %+v", calls)
	assert.NotEqual(t, dispatched.RequestID, shed.RequestID, "each attempt has its own id")
	assert.NotEqual(t, reqID, dispatched.RequestID)
	assert.NotEqual(t, reqID, shed.RequestID)

	// The run's own row carries the transport id too; its request_id is the
	// parent of the linked child.
	require.NotEmpty(t, dispatched.ParentID, "the dispatched child links to the run")
	children := f.restActivityByRequestID(key, "parent_id="+dispatched.ParentID)
	var got []string
	for _, c := range children {
		got = append(got, c.RequestID)
	}
	assert.Equal(t, []string{dispatched.RequestID}, got, "parent_id returns only the dispatched (linked) child")
	assert.Empty(t, shed.ParentID, "the shed sub-call is not linked to the run")

	// The run's own row has no server, so only an administrator lists it.
	runs := f.waitRESTActivity(restV3AdminKey, "request_id="+reqID+"&type=internal_tool_call&tool=code_execution", 1)
	require.Len(t, runs, 1)
	assert.Equal(t, dispatched.ParentID, runs[0].RequestID, "the run's request_id is the child's parent_id")
	assert.Equal(t, reqID, runs[0].TransportRequestID)
}

func assertSubCallOutcomes(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var out restV3CodeExec
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	require.True(t, out.OK, rec.Body.String())
	var v struct{ A, B bool }
	require.NoError(t, json.Unmarshal(out.Result, &v), string(out.Result))
	assert.True(t, v.A, "first sub-call dispatches")
	assert.False(t, v.B, "second sub-call is shed")
}

// A successful REST call_tool_read stores a call_tool_read wrapper row beside
// its tool_call row, with the same transport id. The request-id lookup hides
// the wrapper by default and shows it with include_call_tool=true.
func TestActivity_TransportRequestIDREST_WrapperOnlyWithIncludeCallTool(t *testing.T) {
	f := newProfilesV3RESTFixture(t, nil)
	key := restV3AdminKey
	rec := f.callTool(key, "call_tool_read", map[string]interface{}{"name": "github:list_issues", "args_json": "{}"}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	reqID := rec.Header().Get("X-Request-Id")
	require.NotEmpty(t, reqID)

	calls := f.waitRESTActivity(key, "request_id="+reqID+"&type=tool_call", 1)
	require.Len(t, calls, 1)
	f.waitRESTActivity(key, "request_id="+reqID+"&include_call_tool=true&type=internal_tool_call", 1)
	f.settle()

	isWrapper := func(r contracts.ActivityRecord) bool {
		return string(r.Type) == string(storage.ActivityTypeInternalToolCall) && r.ToolName == "call_tool_read"
	}
	for _, r := range f.restActivityByRequestID(key, "request_id="+reqID) {
		assert.False(t, isWrapper(r), "the default lookup hides the wrapper: %+v", r)
	}
	var wrappers []contracts.ActivityRecord
	for _, r := range f.restActivityByRequestID(key, "request_id="+reqID+"&include_call_tool=true") {
		if isWrapper(r) {
			wrappers = append(wrappers, r)
		}
	}
	require.Len(t, wrappers, 1, "include_call_tool=true shows the wrapper")
	assert.Equal(t, reqID, wrappers[0].TransportRequestID)
	assert.Equal(t, calls[0].RequestID, wrappers[0].RequestID, "the wrapper shares the call's attempt id")
	assert.NotEqual(t, calls[0].ID, wrappers[0].ID)
}
