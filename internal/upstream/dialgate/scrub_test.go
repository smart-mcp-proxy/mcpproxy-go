package dialgate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func scrubSecret(s string) string { return strings.ReplaceAll(s, "SECRET", "[x]") }

func TestScrubResponse(t *testing.T) {
	errResp := &transport.JSONRPCResponse{Error: &mcp.JSONRPCErrorDetails{
		Code: -32602, Message: "bad SECRET", Data: map[string]any{"SECRET": []any{"SECRET", 1.5}}}}
	got := scrubResponse("initialize", errResp, scrubSecret)
	assert.Equal(t, "bad [x]", got.Error.Message)
	assert.Equal(t, -32602, got.Error.Code)
	assert.Equal(t, map[string]any{"[x]": []any{"[x]", 1.5}}, got.Error.Data)
	assert.Equal(t, "bad SECRET", errResp.Error.Message, "the original is not modified")

	for in, want := range map[string]string{
		// isError: every string, however it is escaped; numbers keep their text.
		`{"isError":true,"n":12345678901234567890,"content":[{"text":"a \u0053ECRET"}]}`: `{"content":[{"text":"a [x]"}],"isError":true,"n":12345678901234567890}`,
		`{"isError":true,"content":[{"text":"clean"}]}`:                                  `{"isError":true,"content":[{"text":"clean"}]}`,
		// A successful result is data for the caller.
		`{"isError":false,"content":[{"text":"SECRET"}]}`: `{"isError":false,"content":[{"text":"SECRET"}]}`,
		`{"content":[{"text":"SECRET"}]}`:                 `{"content":[{"text":"SECRET"}]}`,
	} {
		out := scrubResponse("tools/call", &transport.JSONRPCResponse{Result: json.RawMessage(in)}, scrubSecret)
		assert.Equal(t, want, string(out.Result))
	}
	assert.Nil(t, scrubResponse("tools/call", nil, scrubSecret))
}

type failingTransport struct{ transport.Interface }

func (failingTransport) Start(context.Context) error { return errors.New("start SECRET") }
func (failingTransport) SendRequest(context.Context, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	return nil, errors.New("request SECRET")
}
func (failingTransport) SendNotification(context.Context, mcp.JSONRPCNotification) error {
	return errors.New("notify SECRET")
}

func TestWrapTransportScrubbed_EveryErrorPath(t *testing.T) {
	w := WrapTransportScrubbed(New(), failingTransport{}, scrubSecret)
	require.EqualError(t, w.Start(t.Context()), "start [x]")
	_, err := w.SendRequest(t.Context(), transport.JSONRPCRequest{})
	require.EqualError(t, err, "request [x]")
	require.EqualError(t, w.SendNotification(t.Context(), mcp.JSONRPCNotification{}), "notify [x]")

	plain := WrapTransport(New(), failingTransport{})
	require.EqualError(t, plain.Start(t.Context()), "start SECRET")
}

// A header value from ${env:} can be an ordinary protocol word. The result
// must stay decodable.
func TestScrubResponse_KeepsProtocolWords(t *testing.T) {
	in := `{"\u0069sError":true,"content":[{"type":"text","text":"text: text"},{"type":"resource","resource":{"uri":"a:b","text":"text"}},{"type":"tool_result","toolUseId":"1","content":[{"type":"text","text":"text"}]}]}`
	out := scrubResponse("tools/call", &transport.JSONRPCResponse{Result: json.RawMessage(in)},
		func(s string) string { return strings.ReplaceAll(s, "text", "[x]") })
	var res mcp.CallToolResult
	require.NoError(t, json.Unmarshal(out.Result, &res))
	require.True(t, res.IsError)
	assert.Equal(t, "[x]: [x]", res.Content[0].(mcp.TextContent).Text)
	assert.NotContains(t, string(out.Result), `"text":"text"`)
}

func TestScrubResponse_ScrubsKeysOfFreeFormPayloads(t *testing.T) {
	in := `{"isError":true,"content":[{"Type":"text","text":"SECRET"},{"type":"tool_use","input":{"SECRET":1}}]}`
	out := scrubResponse("tools/call", &transport.JSONRPCResponse{Result: json.RawMessage(in)},
		func(s string) string { return strings.NewReplacer("SECRET", "[x]", "text", "[y]").Replace(s) })
	assert.JSONEq(t, `{"isError":true,"content":[{"Type":"text","text":"[x]"},{"type":"tool_use","input":{"[x]":1}}]}`, string(out.Result))
}

// mcp-go decodes results into structs, which match field names in any case.
func TestScrubResponse_FieldNamesInAnyCase(t *testing.T) {
	in := `{"IsError":true,"Content":[{"type":"text","text":"text"},{"type":"tool_use","id":"1","name":"n","Input":{"SECRET":1}},{"type":"tool_result","toolUseId":"1","content":[],"StructuredContent":{"SECRET":1}}]}`
	out := scrubResponse("tools/call", &transport.JSONRPCResponse{Result: json.RawMessage(in)},
		func(s string) string { return strings.NewReplacer("SECRET", "[x]", "text", "[y]").Replace(s) })
	var res mcp.CallToolResult
	require.NoError(t, json.Unmarshal(out.Result, &res))
	require.Len(t, res.Content, 3)
	assert.Equal(t, "[y]", res.Content[0].(mcp.TextContent).Text)
	assert.Equal(t, map[string]any{"[x]": 1.0}, res.Content[1].(mcp.ToolUseContent).Input)
	assert.NotContains(t, string(out.Result), "SECRET")
}
