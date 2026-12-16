package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/stretchr/testify/require"
)

type toolCallEnvelopeProbe struct {
	*baseController
	wantsEnvelope bool
}

func (p *toolCallEnvelopeProbe) GetCurrentConfig() *config.Config { return nil }

func (p *toolCallEnvelopeProbe) CallTool(ctx context.Context, _ string, _ map[string]interface{}) (interface{}, error) {
	p.wantsEnvelope = reqcontext.ToolResultEnvelope(ctx)
	return []interface{}{map[string]interface{}{"type": "text", "text": "ok"}}, nil
}

func TestToolCallResultEnvelopeHeaderIsOptIn(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		want         bool
	}{
		{"ordinary REST", "", false},
		{"CLI opt-in", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &toolCallEnvelopeProbe{baseController: &baseController{}}
			srv := &Server{controller: probe}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/tools/call", strings.NewReader(`{"tool_name":"call_tool_read","arguments":{}}`))
			if tc.header != "" {
				req.Header.Set("X-MCPProxy-Result-Envelope", tc.header)
			}
			w := httptest.NewRecorder()
			srv.handleCallTool(w, req)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, tc.want, probe.wantsEnvelope)
		})
	}
}

type toolCallArgsProbe struct {
	*baseController
	args map[string]interface{}
}

func (p *toolCallArgsProbe) GetCurrentConfig() *config.Config { return nil }

func (p *toolCallArgsProbe) CallTool(_ context.Context, _ string, args map[string]interface{}) (interface{}, error) {
	p.args = args
	return []interface{}{map[string]interface{}{"type": "text", "text": "ok"}}, nil
}

// Built-in tools read numeric options as float64 (read_cache offset/limit):
// REST /tools/call must hand them numbers, not json.Number.
func TestToolCall_NumericArgumentsStayFloat64(t *testing.T) {
	probe := &toolCallArgsProbe{baseController: &baseController{}}
	srv := &Server{controller: probe}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tools/call", strings.NewReader(`{"tool_name":"read_cache","arguments":{"key":"k","offset":50,"limit":10}}`))
	w := httptest.NewRecorder()
	srv.handleCallTool(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.IsType(t, float64(0), probe.args["offset"])
	require.Equal(t, float64(10), probe.args["limit"])

	// The upstream arguments of call_tool_* keep every digit.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/tools/call", strings.NewReader(`{"tool_name":"call_tool_write","arguments":{"name":"a:b","args":{"id":9007199254740993},"limit":3}}`))
	w = httptest.NewRecorder()
	srv.handleCallTool(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, json.Number("9007199254740993"), probe.args["args"].(map[string]interface{})["id"])
	require.Equal(t, json.Number("3"), probe.args["limit"], "a call_tool_* argument keeps every digit, flattened too")

	req = httptest.NewRequest(http.MethodPost, "/api/v1/tools/call", strings.NewReader(`{"tool_name":"call_tool_write","arguments":{"name":"a:b","id":9007199254740993}}`))
	w = httptest.NewRecorder()
	srv.handleCallTool(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, json.Number("9007199254740993"), probe.args["id"])

	req = httptest.NewRequest(http.MethodPost, "/api/v1/tools/call", strings.NewReader(`{"tool_name":"call_tool_write","arguments":{"name":"a:b","args":{"amount":1e400}}}`))
	w = httptest.NewRecorder()
	srv.handleCallTool(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code, "a number no float64 holds is refused")
}
