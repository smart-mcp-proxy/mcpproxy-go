package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func TestJSONStrings(t *testing.T) {
	var js jsonStrings
	// Whole JSON, a JSON document held in a text value, and a quoted one.
	js.read(`{"n":9223372036854775807,"content":[{"type":"text","text":"{\"employee_id\":\"CORP-1\"}"},{"type":"text","text":"\"CORP-2\""}]}`, 0)
	assert.Equal(t, []string{"9223372036854775807", "text", `{"employee_id":"CORP-1"}`, "CORP-1", "text", `"CORP-2"`, "CORP-2"}, js.values, "values only, numbers as written")
	assert.Equal(t, []string{"n", "content", "type", "text", "employee_id", "type", "text"}, js.keys)
	assert.Equal(t, []string{`{"employee_id":"CORP-1"}`, `"CORP-2"`}, js.texts, "the text blocks, in order")
	// Only content[i].text of the outer object is a text block.
	js = jsonStrings{}
	js.read(`{"_meta":{"text":"m"},"content":[{"type":"text","text":"a"},{"type":"resource","resource":{"text":"r"}}],"structuredContent":{"text":"s"}}`, 0)
	assert.Equal(t, []string{"a"}, js.texts)
	assert.False(t, js.tooDeep)
	// Cut inside a value, and inside an escape.
	js = jsonStrings{}
	js.read(`{"text":"SECRET-abc`, 0)
	assert.Equal(t, []string{"SECRET-abc"}, js.values)
	js = jsonStrings{}
	js.read(`{"text":"SECRET-abc\u00`, 0)
	assert.Equal(t, []string{"SECRET-abc"}, js.values)
}

func TestCallToolResponseHoldsSensitiveData(t *testing.T) {
	cfg := config.DefaultSensitiveDataDetectionConfig()
	cfg.CustomPatterns = []config.CustomPattern{
		{Name: "corp_id", Regex: `^CORP-[0-9]{8}$`, Severity: "high"},
		{Name: "corp_id_split", Regex: `^CORP-\n[0-9]{8}$`, Severity: "high"},
		{Name: "employee_number", Regex: `^8765[0-9]{4}$`, Severity: "high"},
	}
	d := security.NewDetector(cfg)
	assert.False(t, callToolResponseHoldsSensitiveData(d, `{"content":[{"type":"text","text":"hello"}]}`))
	assert.False(t, callToolResponseHoldsSensitiveData(nil, `{"text":"CORP-12345678"}`), "no masker: nothing is masked anywhere")
	// A JSON document wrapped in more string layers than the scan reads.
	deep := `"x"`
	for i := 0; i < maxNestedJSONDepth+1; i++ {
		b, _ := json.Marshal(deep)
		deep = string(b)
	}
	b, _ := json.Marshal(map[string]interface{}{"content": []interface{}{map[string]interface{}{"type": "text", "text": deep}}})
	var js jsonStrings
	js.read(string(b), 0)
	assert.True(t, js.tooDeep)
	assert.True(t, callToolResponseHoldsSensitiveData(d, string(b)), "not looked into: withheld")

	// Too many values to check one by one: withheld unchecked.
	many := make([]string, maxScannedJSONStrings)
	for i := range many {
		many[i] = "v"
	}
	mb, _ := json.Marshal(map[string]interface{}{"content": []interface{}{}, "structuredContent": map[string]interface{}{"list": many}})
	assert.True(t, callToolResponseHoldsSensitiveData(d, string(mb)))

	for name, text := range map[string]string{
		"anchored value":              `{"content":[{"type":"text","text":"CORP-12345678"}]}`,
		"JSON held in text":           `{"content":[{"text":"{\"employee_id\":\"CORP-12345678\"}"}]}`,
		"quoted JSON in text":         `{"content":[{"text":"\"CORP-12345678\""}]}`,
		"cut after the value":         `{"content":[{"text":"CORP-12345678` + storage.ActivityResponseTruncationMarker,
		"secret in the raw text":      `{"content":[{"text":"key AKIAIOSFODNN7EXAMPLE here"}]}`,
		"number value":                `{"content":[],"structuredContent":{"employee_id":87654321}}`,
		"split value outside content": `{"content":[],"structuredContent":{"parts":["CORP-","12345678"]}}`,
		"value split across blocks":   `{"content":[{"type":"text","text":"CORP-"},{"type":"text","text":"12345678"}],"structuredContent":{"text":"summary"}}`,
		"split, and cut by storage":   `{"content":[{"type":"text","text":"CORP-"},{"type":"text","text":"12345678` + storage.ActivityResponseTruncationMarker,
		"key split across blocks":     `{"content":[{"text":"-----BEGIN RSA PRIVATE KEY-----"},{"text":"MIIEowIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7MaHcJjpCCOg5bmhjyeLsRrw+HGkN1C7zmXFSzW1pKtyMUBHcCWxnRAYvYqMJPCzDkU9UYKdQcPxD4oNqlz2ZDkX2DQaV0ETkTp3X4QjgPXsmCDbqXEFcvUUiNDp0V2+0lTSmZZCtHB3k3w5gnbHd2Wx5Zk6ZvN1vLyYvdHqW8xYQ8nT9pYw"},{"text":"-----END RSA PRIVATE KEY-----"}]}`,
	} {
		assert.True(t, callToolResponseHoldsSensitiveData(d, text), name)
	}
}

// The cut a stored response ends with is not part of its last value.
func TestWorkSessionTimeline_FoldedResponseCutByStorageIsMasked(t *testing.T) {
	f := newWSFixture(t)
	cfg := config.DefaultSensitiveDataDetectionConfig()
	cfg.CustomPatterns = []config.CustomPattern{{Name: "corp_id", Regex: `^CORP-[0-9]{8}$`, Severity: "high"}}
	f.srv.SetSensitiveMasker(security.NewDetector(cfg))
	const secret = "CORP-12345678"
	full := `{"content":[{"type":"text","text":"` + secret + `"}]}`
	cut, truncated := storage.TruncateActivityResponse(full, strings.Index(full, secret)+len(secret))
	require.True(t, truncated)
	f.row("ws-cut", "scoped-ci", f.prefix, 0, func(r *storage.ActivityRecord) { r.ID, r.RequestID = "01WSCUTCALL000000000000000", "req-c" })
	f.row("ws-cut", "scoped-ci", f.prefix, time.Millisecond, func(r *storage.ActivityRecord) {
		r.ID, r.Type, r.ToolName, r.RequestID, r.Response = "01WSCUTMIRROR0000000000000", storage.ActivityTypeInternalToolCall, "call_tool_read", "req-c", cut
	})
	rec := scopeGet(t, f.srv, "/api/v1/work-sessions/ws-cut/timeline?at="+url.QueryEscape("row:01WSCUTCALL000000000000000")+"&before=0&after=0&include_bodies=true", scopeAdminAPIKey)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var tl contracts.WorkSessionTimelineResponse
	wsData(t, rec, &tl)
	require.NotNil(t, tl.Rows[0].CallTool)
	assert.Equal(t, contracts.CallToolResponseWithheld, tl.Rows[0].CallTool.Response)
}
