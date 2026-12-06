package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test names here avoid the substring "MCP" (see protocol_era_test.go): the
// race suite skips on it.

// remoteGateFixture serves the remote method gate in front of the same
// era-pinned transport chain the remote address uses (clientFacingEraGuard +
// clientFacingStreamableOptions), with one tool. methods records every method
// that reached the MCP server.
type remoteGateFixture struct {
	srv     *httptest.Server
	mu      sync.Mutex
	methods []string
}

func (f *remoteGateFixture) reached() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...)
}

func newRemoteGateFixture(t *testing.T) *remoteGateFixture {
	t.Helper()
	f := &remoteGateFixture{}
	hooks := &mcpserver.Hooks{}
	hooks.AddBeforeAny(func(_ context.Context, _ any, method mcp.MCPMethod, _ any) {
		f.mu.Lock()
		f.methods = append(f.methods, string(method))
		f.mu.Unlock()
	})
	srv := mcpserver.NewMCPServer("remote-gate-probe", "1.0.0",
		mcpserver.WithToolCapabilities(true), mcpserver.WithLogging(),
		mcpserver.WithPromptCapabilities(true), mcpserver.WithHooks(hooks))
	srv.AddTool(mcp.NewTool("retrieve_tools", mcp.WithDescription("probe tool")),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("found"), nil
		})
	srv.AddPrompt(mcp.NewPrompt("secret_prompt"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{}, nil
	})
	next := clientFacingEraGuard(mcpserver.NewStreamableHTTPServer(srv, clientFacingStreamableOptions(nil)...))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && !remoteMethodGate(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { closeHTTPFixture(f.srv) })
	return f
}

// post sends body the way ChatGPT's MCP client (openai-mcp/1.0.0) does.
func (f *remoteGateFixture) post(t *testing.T, body string, hdr map[string]string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.srv.URL, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer mcp_rat_probe")
	req.Header.Set("User-Agent", "openai-mcp/1.0.0")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// The exact request a signed-in ChatGPT connector sends first (2026-12-05
// tunnel test). It used to be refused with HTTP 403 by the remote gate, which
// ChatGPT reports as "Couldn't connect". It must get the answer every
// legacy-era server gives: JSON-RPC method-not-found carrying its id, so the
// client falls back to initialize.
func TestRemoteMethodGate_ServerDiscoverGetsLegacyAnswer(t *testing.T) {
	f := newRemoteGateFixture(t)
	status, out := f.post(t, `{"jsonrpc":"2.0","id":0,"method":"server/discover","params":{}}`,
		map[string]string{"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "server/discover"})
	require.Equal(t, http.StatusOK, status, "server/discover must not be refused at the HTTP layer: %v", out)
	assert.EqualValues(t, 0, out["id"], "the answer carries the request id")
	errObj, _ := out["error"].(map[string]any)
	require.NotNil(t, errObj, "server/discover is not served on the legacy-pinned surface: %v", out)
	assert.EqualValues(t, mcp.METHOD_NOT_FOUND, errObj["code"])
	assert.Nil(t, out["result"], "no server description is disclosed")
}

// Without a modern version header the probe passes the gate and reaches
// mcp-go, which never serves it on the legacy-pinned transport: no server
// description is disclosed.
func TestRemoteMethodGate_ServerDiscoverWithoutVersionHeader(t *testing.T) {
	f := newRemoteGateFixture(t)
	for _, hdr := range []map[string]string{nil, {"Mcp-Protocol-Version": "2025-06-18"}} {
		status, out := f.post(t, `{"jsonrpc":"2.0","id":"d1","method":"server/discover"}`, hdr)
		assert.NotEqual(t, http.StatusForbidden, status, "the gate lets server/discover through: %v", out)
		assert.GreaterOrEqual(t, status, 400, "%v", out)
		assert.Nil(t, out["result"], "%v", out)
	}
}

// A modern-first client (mcp-go, unpinned, the same probe-then-fall-back
// behaviour as ChatGPT's) connects through the remote gate, lists and calls a
// tool. Asserted for a client pinned to either era: one asking for 2026-07-28
// must be served by negotiating down, not refused.
func TestRemoteMethodGate_ModernFirstClientListsAndCallsTools(t *testing.T) {
	f := newRemoteGateFixture(t)
	forEachEra(t, func(t *testing.T, era protocolEra) {
		httpTransport, err := transport.NewStreamableHTTP(f.srv.URL)
		require.NoError(t, err)
		c := client.NewClient(httpTransport, era.options...)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, c.Start(ctx))
		defer func() { _ = c.Close() }()
		_, err = c.Initialize(ctx, mcp.InitializeRequest{})
		require.NoError(t, err, "a %s-era client must connect through the remote gate", era.name)
		assert.Equal(t, legacyProtocolEra, c.ProtocolVersion())

		tools, err := c.ListTools(ctx, mcp.ListToolsRequest{})
		require.NoError(t, err)
		require.Len(t, tools.Tools, 1)
		req := mcp.CallToolRequest{}
		req.Params.Name = "retrieve_tools"
		res, err := c.CallTool(ctx, req)
		require.NoError(t, err)
		require.Len(t, res.Content, 1)
		assert.Equal(t, "found", res.Content[0].(mcp.TextContent).Text)
	})
	for _, m := range f.reached() {
		assert.Contains(t, []string{"initialize", "notifications/initialized", "tools/list", "tools/call", "ping", "server/discover"}, m,
			"only allow-listed methods reach the MCP server")
	}
}

// A method outside the allow-list is still never dispatched. A single
// request is answered as a server without the method answers it (JSON-RPC
// method-not-found with its id, HTTP 200), so a client that tries an
// advertised optional capability (logging/setLevel, prompts/list) degrades
// instead of failing the connection; anything else is refused with 403.
func TestRemoteMethodGate_RefusedMethodsNeverDispatched(t *testing.T) {
	f := newRemoteGateFixture(t)
	modern := map[string]string{"Mcp-Protocol-Version": "2026-07-28"}
	for _, m := range []string{"prompts/list", "prompts/get", "logging/setLevel", "resources/list", "resources/read",
		"completion/complete", "subscriptions/listen", "tasks/get", "tasks/list", "skills/list", "Server/Discover"} {
		for _, hdr := range []map[string]string{nil, modern} {
			status, out := f.post(t, `{"jsonrpc":"2.0","id":7,"method":"`+m+`","params":{}}`, hdr)
			assert.Equal(t, http.StatusOK, status, "%s: %v", m, out)
			assert.EqualValues(t, 7, out["id"], m)
			errObj, _ := out["error"].(map[string]any)
			require.NotNil(t, errObj, "%s: %v", m, out)
			assert.EqualValues(t, mcp.METHOD_NOT_FOUND, errObj["code"], m)
			assert.Equal(t, "method not available on the remote address", errObj["message"], m)
		}
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`,                               // notification: no id to answer
		`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"prompts/list"}]`, // batch
		`{"jsonrpc":"2.0","id":null,"method":"prompts/list"}`,
		`{"id":7,"method":"prompts/list"}`,                                           // no jsonrpc member
		`{"jsonrpc":"1.0","id":7,"method":"prompts/list"}`,                           // wrong version                                         // null id
		`{"jsonrpc":"2.0","id":{"x":1},"method":"prompts/list"}`,                     // object id
		`{"jsonrpc":"2.0","id":1,"method":"ping","Method":"prompts/list"}`,           // case-variant member
		`{"jsonrpc":"2.0","id":1,"method":"ping","method":"prompts/list"}`,           // duplicate member
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","METHOD":"prompts/get"}`, // smuggled behind discover
		`not json`,
	} {
		status, out := f.post(t, body, modern)
		assert.Equal(t, http.StatusForbidden, status, "%s: %v", body, out)
	}
	assert.Empty(t, f.reached(), "no refused message reaches the MCP server")
}
