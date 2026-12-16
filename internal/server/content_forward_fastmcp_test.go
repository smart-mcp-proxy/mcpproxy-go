package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/truncate"
)

// Issue #2280: FastMCP wraps a non-object return value. structuredContent is
// {"result": <value>}, the result carries _meta.fastmcp.wrap_result = true,
// and the text block holds the bare value: compact JSON for a list or an
// object, the plain string for a str, the JSON literal for a number or bool.
// For a wrapped list or object withholdOversizeStructured must recognise that
// text as the same data and not append the structured result a second time.
// A wrapped str or scalar keeps the JSON copy: plain text is truncated without
// a read_cache handle, so dropping the copy would lose the rest. Without the signal, or
// when the wrapper holds anything besides "result", it must keep appending:
// sending the data twice is better than losing it.

func fastmcpWrapMeta(v any) *mcp.Meta {
	return &mcp.Meta{AdditionalFields: map[string]any{
		"fastmcp": map[string]any{"wrap_result": v},
	}}
}

func fastmcpList() []any {
	items := make([]any, 0, 10)
	for i := 0; i < 10; i++ {
		items = append(items, map[string]any{"i": float64(i), "pad": strings.Repeat("x", 100)})
	}
	return items
}

func TestWithholdOversizeStructured_FastMCPWrapper(t *testing.T) {
	list := fastmcpList()
	listJSON := string(mustJSONAny(t, list))
	other := fastmcpList()
	other[3].(map[string]any)["i"] = float64(99)
	bigString := strings.Repeat("s", 700)

	cases := []struct {
		name       string
		text       string
		structured map[string]any
		meta       *mcp.Meta
		limit      int
		wantAdded  int
	}{
		{"wrapped list with signal", listJSON, map[string]any{"result": list}, fastmcpWrapMeta(true), 500, 0},
		{"wrapped list pretty-printed text", string(mustIndentJSON(t, list)), map[string]any{"result": list}, fastmcpWrapMeta(true), 500, 0},
		{"wrapper without signal", listJSON, map[string]any{"result": list}, nil, 500, 2},
		{"signal false", listJSON, map[string]any{"result": list}, fastmcpWrapMeta(false), 500, 2},
		{"signal not a bool", listJSON, map[string]any{"result": list}, fastmcpWrapMeta("true"), 500, 2},
		{"other _meta only", listJSON, map[string]any{"result": list}, &mcp.Meta{AdditionalFields: map[string]any{"wrap_result": true}}, 500, 2},
		{"extra keys beside result", listJSON, map[string]any{"result": list, "next": "cursor"}, fastmcpWrapMeta(true), 500, 2},
		{"different data", listJSON, map[string]any{"result": other}, fastmcpWrapMeta(true), 500, 2},
		{"plain object, text equal", string(mustJSONAny(t, map[string]any{"items": list})), map[string]any{"items": list}, nil, 500, 0},
		{"plain object with signal, text equal", string(mustJSONAny(t, map[string]any{"items": list})), map[string]any{"items": list}, fastmcpWrapMeta(true), 500, 0},
		{"plain object, text differs", "Found 10 items.", map[string]any{"items": list}, nil, 500, 2},
		// A str is written as plain text, which is truncated without a
		// read_cache handle: the JSON copy stays so the rest can be paged.
		{"wrapped string as plain text keeps the JSON copy", bigString, map[string]any{"result": bigString}, fastmcpWrapMeta(true), 500, 2},
		{"wrapped string, text is the whole wrapper", string(mustJSONAny(t, map[string]any{"result": bigString})), map[string]any{"result": bigString}, fastmcpWrapMeta(true), 500, 0},
		{"wrapped string, text differs", bigString + "!", map[string]any{"result": bigString}, fastmcpWrapMeta(true), 500, 2},
		{"wrapped string without signal", bigString, map[string]any{"result": bigString}, nil, 500, 2},
		{"wrapped JSON-looking string is not the list", listJSON, map[string]any{"result": "[1]"}, fastmcpWrapMeta(true), 5, 2},
		{"wrapped number keeps the JSON copy", "42", map[string]any{"result": float64(42)}, fastmcpWrapMeta(true), 5, 2},
		{"wrapped number, text differs", "43", map[string]any{"result": float64(42)}, fastmcpWrapMeta(true), 5, 2},
		{"wrapped bool keeps the JSON copy", "true", map[string]any{"result": true}, fastmcpWrapMeta(true), 5, 2},
		{"wrapped number quoted text", `"42"`, map[string]any{"result": float64(42)}, fastmcpWrapMeta(true), 5, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &mcp.CallToolResult{
				Result:               mcp.Result{Meta: tc.meta},
				Content:              []mcp.Content{mcp.NewTextContent(tc.text)},
				StructuredContent:    tc.structured,
				RawStructuredContent: mustJSONAny(t, tc.structured),
			}
			w := withholdOversizeStructured(upstream, tc.limit, nil, "wrapdemo:items")
			require.NotNil(t, w.value, "control: the structured result is oversize and withheld")
			assert.Equal(t, tc.wantAdded, w.added)
			assert.Len(t, upstream.Content, 1+tc.wantAdded)
			assert.Nil(t, upstream.StructuredContent)
			assert.Nil(t, upstream.RawStructuredContent)
			// Validation and size accounting still see the upstream's value.
			assert.Equal(t, tc.structured, outputValidationView(upstream, w).StructuredContent)
			view := upstreamSizeView(upstream, w).(*mcp.CallToolResult)
			assert.Len(t, view.Content, 1)
		})
	}
}

// The reported shape end to end: one truncated block with one read_cache
// handle, not two copies each cut with its own handle.
func TestWithholdOversizeStructured_FastMCPListForwardedOnce(t *testing.T) {
	list := fastmcpList()
	upstream := &mcp.CallToolResult{
		Result:               mcp.Result{Meta: fastmcpWrapMeta(true)},
		Content:              []mcp.Content{mcp.NewTextContent(string(mustJSONAny(t, list)))},
		StructuredContent:    map[string]any{"result": list},
		RawStructuredContent: mustJSONAny(t, map[string]any{"result": list}),
	}
	store := &captureStore{}
	tr := truncate.NewTruncator(500)
	w := withholdOversizeStructured(upstream, tr.Limit(), nil, "wrapdemo:items")
	require.NotNil(t, w.value)

	forwarded, _, wasTruncated := forwardContentResult(upstream, tr, store, nil, "wrapdemo:items", map[string]interface{}{})
	require.True(t, wasTruncated)
	blocks := textBlocks(forwarded)
	require.Len(t, blocks, 1)
	assert.NotContains(t, blocks[0], "structuredContent withheld")
	assert.Len(t, store.calls, 1, "one read_cache handle")
}

// The flag survives the real tools/call decoding, as FastMCP 4.2.10 sends it.
func TestFastmcpWrapResult_FromWire(t *testing.T) {
	wire := `{"_meta":{"fastmcp":{"wrap_result":true},"io.modelcontextprotocol/serverInfo":{"name":"w","version":"4.2.10"}},` +
		`"content":[{"type":"text","text":"[{\"i\":1}]"}],"structuredContent":{"result":[{"i":1}]},"isError":false}`
	ctr, err := mcp.ParseCallToolResult(ptrRaw(json.RawMessage(wire)))
	require.NoError(t, err)
	assert.True(t, fastmcpWrapResult(ctr))

	plain, err := mcp.ParseCallToolResult(ptrRaw(json.RawMessage(`{"content":[{"type":"text","text":"{}"}],"structuredContent":{}}`)))
	require.NoError(t, err)
	assert.False(t, fastmcpWrapResult(plain))
}

func ptrRaw(r json.RawMessage) *json.RawMessage { return &r }

func mustJSONAny(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func mustIndentJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	require.NoError(t, err)
	return b
}
