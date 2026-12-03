package httpapi

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A call through call_tool_read / _write / _destructive writes the upstream
// tool_call row and, right after it, a call_tool_* row for the same dispatch.
// The timeline shows the call once, as server:tool; the call_tool_* row is
// not a row of it, and the positions, totals and failure numbers count the
// call once.
func TestWorkSessionTimeline_CallToolMirrorIsNotARow(t *testing.T) {
	f := newWSFixture(t)
	const (
		okCall      = "01WSCALLOK0000000000000000"
		okMirror    = "01WSCALLOKMIRROR0000000000"
		failCall    = "01WSCALLFAIL00000000000000"
		failMirror  = "01WSCALLFAILMIRROR00000000"
		retrieveRow = "01WSRETRIEVE0000000000000"
	)
	session := func(offset time.Duration, mutate func(*storage.ActivityRecord)) {
		f.row("ws-calls", "scoped-ci", f.prefix, offset, mutate)
	}
	mirror := func(id, variant, requestID string) func(*storage.ActivityRecord) {
		return func(r *storage.ActivityRecord) {
			r.ID, r.Type, r.ToolName, r.RequestID = id, storage.ActivityTypeInternalToolCall, variant, requestID
			r.Metadata = map[string]interface{}{"target_server": "alpha", "target_tool": "alpha_tool", "tool_variant": variant}
		}
	}
	failed := func(r *storage.ActivityRecord) {
		r.Status, r.ErrorClass, r.ErrorMessage = storage.ActivityStatusError, "network", "transport closed"
	}
	session(0, func(r *storage.ActivityRecord) {
		r.ID, r.RequestID = okCall, "req-ok"
		r.Metadata = map[string]interface{}{"tool_variant": "call_tool_read"}
	})
	session(time.Millisecond, func(r *storage.ActivityRecord) {
		mirror(okMirror, "call_tool_read", "req-ok")(r)
		r.DurationMs, r.Response = 49, "the full upstream response"
	})
	session(time.Second, func(r *storage.ActivityRecord) {
		r.ID, r.RequestID = failCall, "req-fail"
		failed(r)
	})
	session(time.Second+time.Millisecond, func(r *storage.ActivityRecord) {
		mirror(failMirror, "call_tool_write", "req-fail")(r)
		failed(r)
	})
	session(2*time.Second, func(r *storage.ActivityRecord) {
		r.ID, r.Type, r.ServerName, r.ToolName = retrieveRow, storage.ActivityTypeInternalToolCall, "", "retrieve_tools"
	})

	get := func(query string, key string) contracts.WorkSessionTimelineResponse {
		var tl contracts.WorkSessionTimelineResponse
		wsData(t, scopeGet(t, f.srv, "/api/v1/work-sessions/ws-calls/timeline"+query, key), &tl)
		return tl
	}

	cases := []struct {
		name, key string
		want      []string
	}{
		{"administrator", scopeAdminAPIKey, []string{okCall, failCall, retrieveRow}},
		// MCPProxy's own tools are outside a scoped token's reach.
		{"agent token", f.token, []string{okCall, failCall}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tl := get("?at=end&before=250", tc.key)
			var ids []string
			for i, row := range tl.Rows {
				assert.Equal(t, i, row.Index, "indexes have no gaps")
				if row.Activity != nil && row.Kind != contracts.TimelineKindUpstreamEvent {
					ids = append(ids, row.Activity.ID)
				}
			}
			assert.Equal(t, tc.want, ids, "one row per call, plus the real built-in")
			assert.Equal(t, len(tl.Rows), tl.TotalRows, "the total counts the rows shown, no call_tool_* row")
			assert.Equal(t, 1, tl.FailureTotal)

			// The call_tool_* row is folded into its call's row.
			byID := map[string]contracts.WorkSessionTimelineRow{}
			for _, row := range tl.Rows {
				if row.Activity != nil {
					byID[row.Activity.ID] = row
				}
			}
			require.NotNil(t, byID[okCall].CallTool)
			assert.Equal(t, okMirror, byID[okCall].CallTool.ID)
			assert.Equal(t, "call_tool_read", byID[okCall].CallTool.ToolName)
			assert.Equal(t, int64(49), byID[okCall].CallTool.DurationMs)
			assert.Empty(t, byID[okCall].CallTool.Response, "no bodies unless asked for")
			require.NotNil(t, byID[failCall].CallTool)
			assert.Equal(t, failMirror, byID[failCall].CallTool.ID)
			if tc.want[len(tc.want)-1] == retrieveRow {
				assert.Nil(t, byID[retrieveRow].CallTool, "a real built-in has none")
			}

			var bodies contracts.WorkSessionTimelineResponse
			wsData(t, scopeGet(t, f.srv, "/api/v1/work-sessions/ws-calls/timeline?at="+url.QueryEscape("row:"+okCall)+"&before=0&after=0&include_bodies=true", tc.key), &bodies)
			require.Len(t, bodies.Rows, 1)
			require.NotNil(t, bodies.Rows[0].CallTool)
			assert.Equal(t, "the full upstream response", bodies.Rows[0].CallTool.Response)
			assert.False(t, bodies.Rows[0].CallToolBodiesRemoved)

			first := get("", tc.key)
			at := positioned(t, first)
			require.Equal(t, failCall, at.Activity.ID, "the failure is the tool_call row")
			assert.Equal(t, contracts.TimelineKindCall, at.Kind)
			assert.True(t, at.Failed)
		})
	}

	// A position at a folded call_tool_* row is the position of its call's
	// row (the Activity drawer links every row to its place in the timeline).
	var atMirror contracts.WorkSessionTimelineResponse
	wsData(t, scopeGet(t, f.srv, "/api/v1/work-sessions/ws-calls/timeline?at="+url.QueryEscape("row:"+failMirror), scopeAdminAPIKey), &atMirror)
	assert.Equal(t, failCall, positioned(t, atMirror).Activity.ID)
	// The call row removed (an older version's pruner): the mirror is a row
	// of its own and the same address opens at it.
	require.NoError(t, f.store.DeleteActivity(failCall))
	var atOrphan contracts.WorkSessionTimelineResponse
	wsData(t, scopeGet(t, f.srv, "/api/v1/work-sessions/ws-calls/timeline?at="+url.QueryEscape("row:"+failMirror), scopeAdminAPIKey), &atOrphan)
	assert.Equal(t, failMirror, positioned(t, atOrphan).Activity.ID)
	rec := scopeGet(t, f.srv, "/api/v1/work-sessions/ws-calls/timeline?at="+url.QueryEscape("row:01WSNOSUCHROW0000000000000"), scopeAdminAPIKey)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// The session counts did not change: one attempt per call.
	var ws contracts.WorkSession
	wsData(t, scopeGet(t, f.srv, "/api/v1/work-sessions/ws-calls", scopeAdminAPIKey), &ws)
	assert.Equal(t, 3, ws.Attempts)
	assert.Equal(t, 1, ws.Failures)
	assert.Zero(t, ws.PolicyBlocks)
}

// Retention removes a session's rows oldest first, so it can remove the
// tool_call row of a call and keep the call_tool_* row written right after
// it. That row is then the only record of the call and stays on the
// timeline. Calls on one server can interleave: a mirror is matched to its
// own tool_call row by request id, not to any earlier call row.
func TestWorkSessionTimeline_CallToolMirrorWithoutItsCallRowStays(t *testing.T) {
	f := newWSFixture(t)
	const (
		callA   = "01WSCALLA00000000000000000"
		callB   = "01WSCALLB00000000000000000"
		mirrorA = "01WSMIRRORA000000000000000"
		mirrorB = "01WSMIRRORB000000000000000"
		callC   = "01WSCALLC00000000000000000"
		mirrorC = "01WSMIRRORC000000000000000"
	)
	// Ten minutes after the fixture's base, so the fixture's own rows are
	// older and the age cap below removes them first.
	start := 10 * time.Minute
	session := func(offset time.Duration, mutate func(*storage.ActivityRecord)) {
		f.row("ws-orphan", "scoped-ci", f.prefix, start+offset, mutate)
	}
	call := func(id, requestID string) func(*storage.ActivityRecord) {
		return func(r *storage.ActivityRecord) { r.ID, r.RequestID = id, requestID }
	}
	mirror := func(id, requestID string) func(*storage.ActivityRecord) {
		return func(r *storage.ActivityRecord) {
			r.ID, r.Type, r.ToolName, r.RequestID = id, storage.ActivityTypeInternalToolCall, "call_tool_read", requestID
			r.Metadata = map[string]interface{}{"target_server": "alpha", "target_tool": "alpha_tool", "tool_variant": "call_tool_read"}
		}
	}
	// Two concurrent calls on alpha: A's rows and B's rows interleave.
	session(0, call(callA, "req-a"))
	session(time.Millisecond, call(callB, "req-b"))
	session(2*time.Millisecond, mirror(mirrorA, "req-a"))
	session(3*time.Millisecond, mirror(mirrorB, "req-b"))
	session(time.Second, call(callC, "req-c"))
	session(time.Second+time.Millisecond, mirror(mirrorC, "req-c"))

	get := func() []string {
		var tl contracts.WorkSessionTimelineResponse
		wsData(t, scopeGet(t, f.srv, "/api/v1/work-sessions/ws-orphan/timeline?at=end&before=250", scopeAdminAPIKey), &tl)
		var ids []string
		for _, row := range tl.Rows {
			if row.Activity != nil && row.Kind != contracts.TimelineKindUpstreamEvent {
				ids = append(ids, row.Activity.ID)
			}
		}
		return ids
	}
	require.Equal(t, []string{callA, callB, callC}, get(), "every mirror is left out while its call row is stored")

	// The age cap takes A's tool_call row only.
	_, err := f.store.RunActivityRetention(storage.RetentionPolicy{
		Now: f.base.Add(start + time.Hour), MaxAge: time.Hour - 500*time.Microsecond, SessionWindow: 7 * 24 * time.Hour,
	})
	require.NoError(t, err)

	assert.Equal(t, []string{callB, mirrorA, callC}, get(),
		"A's mirror is now the record of call A; B's call row does not stand for it")

	// The kept mirror is a row like any other: a position.
	rec := scopeGet(t, f.srv, "/api/v1/work-sessions/ws-orphan/timeline?at="+url.QueryEscape("row:"+mirrorA), scopeAdminAPIKey)
	assert.Equal(t, http.StatusOK, rec.Code)
}

// The call_tool_* row is never scanned for sensitive data itself (its
// tool_call row is), so the folded copy of a response is always masked: the
// secret masked in activity.response must not come back raw in
// call_tool.response.
func TestWorkSessionTimeline_FoldedCallToolBodiesAreMasked(t *testing.T) {
	f := newWSFixture(t)
	f.srv.SetSensitiveMasker(security.NewDetector(nil))
	const (
		call   = "01WSMASKCALL00000000000000"
		mirror = "01WSMASKMIRROR000000000000"
		secret = "AKIAIOSFODNN7EXAMPLE"
	)
	f.row("ws-mask", "scoped-ci", f.prefix, 0, func(r *storage.ActivityRecord) {
		r.ID, r.RequestID, r.Response = call, "req-m", "Echo: "+secret
		r.Metadata = map[string]interface{}{"sensitive_data_detection": map[string]interface{}{"detected": true,
			"detections": []interface{}{map[string]interface{}{"type": "aws_access_key", "severity": "critical", "location": "response"}}}}
	})
	f.row("ws-mask", "scoped-ci", f.prefix, time.Millisecond, func(r *storage.ActivityRecord) {
		r.ID, r.Type, r.ToolName, r.RequestID = mirror, storage.ActivityTypeInternalToolCall, "call_tool_read", "req-m"
		r.Response = `{"content":[{"type":"text","text":"Echo: ` + secret + `"}]}`
		r.Arguments = map[string]interface{}{"name": "alpha:alpha_tool", "args_json": `{"key":"` + secret + `"}`}
	})

	rec := scopeGet(t, f.srv, "/api/v1/work-sessions/ws-mask/timeline?at="+url.QueryEscape("row:"+call)+"&before=0&after=0&include_bodies=true", scopeAdminAPIKey)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), secret)
	var tl contracts.WorkSessionTimelineResponse
	wsData(t, rec, &tl)
	require.Len(t, tl.Rows, 1)
	require.NotNil(t, tl.Rows[0].CallTool)
	assert.Equal(t, contracts.CallToolResponseWithheld, tl.Rows[0].CallTool.Response)
	assert.False(t, tl.Rows[0].CallTool.HasSensitiveData, "its own flag is not changed")
}

// A rule anchored to a whole value masks it inside the call_tool_* row's
// JSON envelope too.
func TestWorkSessionTimeline_FoldedCallToolResponseIsMaskedValueByValue(t *testing.T) {
	f := newWSFixture(t)
	cfg := config.DefaultSensitiveDataDetectionConfig()
	cfg.CustomPatterns = []config.CustomPattern{{Name: "corp_id", Regex: `^CORP-[0-9]{8}$`, Severity: "high"}}
	f.srv.SetSensitiveMasker(security.NewDetector(cfg))
	const (
		call   = "01WSANCHORCALL000000000000"
		mirror = "01WSANCHORMIRROR0000000000"
		secret = "CORP-12345678"
	)
	f.row("ws-anchor", "scoped-ci", f.prefix, 0, func(r *storage.ActivityRecord) { r.ID, r.RequestID, r.Response = call, "req-a", secret })
	f.row("ws-anchor", "scoped-ci", f.prefix, time.Millisecond, func(r *storage.ActivityRecord) {
		r.ID, r.Type, r.ToolName, r.RequestID = mirror, storage.ActivityTypeInternalToolCall, "call_tool_read", "req-a"
		r.Response = `{"content":[{"type":"text","text":"` + secret + `"}]}`
	})
	rec := scopeGet(t, f.srv, "/api/v1/work-sessions/ws-anchor/timeline?at="+url.QueryEscape("row:"+call)+"&before=0&after=0&include_bodies=true", scopeAdminAPIKey)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var tl contracts.WorkSessionTimelineResponse
	wsData(t, rec, &tl)
	require.NotNil(t, tl.Rows[0].CallTool)
	assert.Equal(t, contracts.CallToolResponseWithheld, tl.Rows[0].CallTool.Response, "withheld, not served half-masked")
}

// positioned is the row a page is positioned at.
func positioned(t *testing.T, tl contracts.WorkSessionTimelineResponse) contracts.WorkSessionTimelineRow {
	t.Helper()
	for _, row := range tl.Rows {
		if row.Index == tl.Position {
			return row
		}
	}
	t.Fatalf("no row at position %d", tl.Position)
	return contracts.WorkSessionTimelineRow{}
}
