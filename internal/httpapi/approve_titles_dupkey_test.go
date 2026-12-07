package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 PR-2 review round 23: a repeated approval-control field (at any
// depth) is ambiguous; encoding/json would merge or keep earlier values, so
// a binding sent once could survive a later empty one. The request is
// refused with 400 before dispatch.
func TestApproveTools_DuplicateFieldsAre400(t *testing.T) {
	for _, body := range []string{
		`{"tools":["t1"],"approve_titles":["t1"],"expected_hashes":{"t1":"rv3-a"},"expected_hashes":{}}`,
		`{"tools":["t1"],"expected_hashes":{"t1":"rv3-a","t1":"rv3-b"}}`,
		`{"tools":["t1"],"tools":["t2"],"expected_hashes":{"t1":"rv3-a"}}`,
		// Round 24 P1: encoding/json matches struct fields case-insensitively.
		`{"tools":["t1"],"approve_titles":["t1"],"expected_hashes":{"t1":"rv3-a"},"EXPECTED_HASHES":{}}`,
		// Unicode simple folding: U+017F (long s) matches 's'.
		"{\"tools\":[\"t1\"],\"expected_hashes\":{\"t1\":\"rv3-a\"},\"expected_ha\u017fhes\":{}}",
		// Round 22 P1: a repeated approve_titles must not keep "t1".
		`{"tools":["t1"],"expected_hashes":{"t1":"rv1-a"},"approve_titles":["t1"],"approve_titles":[null]}`,
		// Round 28 P1: a number beyond float64 in an unknown field must not
		// end the walk before a later duplicate (encoding/json skips it).
		`{"tools":["t1"],"approve_titles":["t1"],"expected_hashes":{"t1":"rv3-a"},"unused":1e1000,"expected_hashes":{}}`,
		`{"tools":["t1"],"expected_hashes":{"t1":"rv3-a","x":[1e1000],"t1":"rv3-b"}}`,
	} {
		ctrl := &mockToolQuarantineController{approvals: []*storage.ToolApprovalRecord{{ServerName: "github", ToolName: "t1", Status: storage.ToolApprovalStatusPending}}}
		w := postJSON(t, toolApproveServer(t, ctrl), "/api/v1/servers/github/tools/approve", body)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", body, w.Body.String())
		assert.Contains(t, w.Body.String(), "duplicate field", body)
		assert.Nil(t, ctrl.reviewedTools, body)
		assert.Nil(t, ctrl.approvedTools, body)
	}
}

// Review round 25: duplicate detection is linear per object (a bulk review
// with many distinct expected_hashes entries must not cost quadratic time),
// keeps case-folded matching at the top level and exact matching for tool
// names, and the body is bounded.
func TestJSONDuplicateKey_LinearAndFolded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"expected_hashes":{`)
	const n = 200000
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"tool_%d":"h"`, i)
	}
	b.WriteString(`}}`)
	start := time.Now()
	_, dup, err := jsonDuplicateKey([]byte(b.String()))
	require.NoError(t, err)
	assert.False(t, dup)
	assert.Less(t, time.Since(start), 5*time.Second, "duplicate detection must not be quadratic")

	// Tool names are exact: case variants are distinct tools.
	_, dup, _ = jsonDuplicateKey([]byte(`{"expected_hashes":{"Tool":"a","tool":"b"}}`))
	assert.False(t, dup)
	key, dup, _ := jsonDuplicateKey([]byte("{\"tools\":[],\"TOOLſ\":[]}"))
	assert.True(t, dup)
	assert.Equal(t, "TOOLſ", key)
}

func TestApproveTools_OversizedBodyIs400(t *testing.T) {
	ctrl := &mockToolQuarantineController{}
	body := `{"tools":["` + strings.Repeat("a", approveToolsBodyMaxBytes) + `"]}`
	w := postJSON(t, toolApproveServer(t, ctrl), "/api/v1/servers/github/tools/approve", body)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "larger than")
	assert.Nil(t, ctrl.approvedTools)
}

// Review round 29: a deeply nested ignored field is refused with 400 before
// the duplicate walk recurses through it, and nothing is dispatched.
func TestApproveTools_DeepNestingIs400(t *testing.T) {
	const depth = 200000
	body := `{"tools":["t1"],"x":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + `}`
	ctrl := &mockToolQuarantineController{approvals: []*storage.ToolApprovalRecord{{ServerName: "github", ToolName: "t1", Status: storage.ToolApprovalStatusPending}}}
	w := postJSON(t, toolApproveServer(t, ctrl), "/api/v1/servers/github/tools/approve", body)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Nil(t, ctrl.reviewedTools)
	assert.Nil(t, ctrl.approvedTools)
	_, _, err := jsonDuplicateKey([]byte(body))
	require.Error(t, err)
}
