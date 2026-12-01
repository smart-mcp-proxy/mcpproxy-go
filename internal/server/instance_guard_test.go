package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInstanceGuard covers Spec 141 FR-009c: the serving run's instance id
// is returned on MCP paths and /ready, and a request carrying another id is
// refused with 404 before the wrapped handler (auth, dispatch) runs.
func TestInstanceGuard(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	})
	id := newInstanceID()
	require.Len(t, id, 32)
	h := instanceGuard(id, next)

	for _, path := range []string{"/mcp", "/mcp/", "/mcp/all", "/mcp/s/github", "/mcp/p/work", "/ready"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		assert.Equal(t, id, rec.Header().Get(InstanceHeader), path)
		assert.Equal(t, http.StatusOK, rec.Code, path)
	}
	assert.Equal(t, 6, calls)

	// Other paths carry no header and are never refused.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	req.Header.Set(InstanceHeader, "other")
	h.ServeHTTP(rec, req)
	assert.Empty(t, rec.Header().Get(InstanceHeader))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 7, calls)

	// Matching header passes.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set(InstanceHeader, id)
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 8, calls)

	// Mismatching header on an MCP path (POST and GET) → 404, handler not called.
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(method, "/mcp/s/x", nil)
		req.Header.Set(InstanceHeader, "0123")
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, method)
		assert.Equal(t, id, rec.Header().Get(InstanceHeader), method)
		assert.JSONEq(t, `{"error":"MCPProxy restarted; start a new session"}`, rec.Body.String())
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"), method)
		assert.Contains(t, rec.Header().Values("Vary"), InstanceHeader, method)
	}
	assert.Equal(t, 8, calls)

	// An empty value, or a matching value next to a stale one, is refused.
	for _, vals := range [][]string{{""}, {"", id}, {id, "stale"}} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
		for _, v := range vals {
			req.Header.Add(InstanceHeader, v)
		}
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, vals)
	}
	assert.Equal(t, 8, calls)

	// /ready is never refused for a mismatching header (it is a probe).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/ready", nil)
	req.Header.Set(InstanceHeader, "0123")
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	// Lookalike paths are not MCP paths.
	assert.False(t, isMCPPath("/mcpx"))
	assert.False(t, isMCPPath("/api/v1/mcp"))
	assert.True(t, isMCPPath("/v1/tool_code"))

	// A new serving run gets a new id.
	assert.NotEqual(t, id, newInstanceID())
}
