package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A call through call_tool_read is stored as the upstream tool_call row and a
// call_tool_* mirror of it, with one request id and one work session. The
// tool_call row is the one the timeline shows, so it carries what the mirror
// would add: the variant and the variant's end-to-end duration.
func TestCallToolVariant_ToolCallRowCarriesTheVariantAndItsDuration(t *testing.T) {
	f := newProfilesV3RESTFixture(t, nil)
	key := f.mint("variant-row", "")

	rec := f.callTool(key, "call_tool_read", map[string]interface{}{"name": "github:list_issues", "args_json": "{}"}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var call, mirror *storage.ActivityRecord
	require.Eventually(t, func() bool {
		call, mirror = nil, nil
		for _, r := range f.activities() {
			if r.TokenName != "variant-row" {
				continue
			}
			switch {
			case r.Type == storage.ActivityTypeToolCall:
				call = r
			case storage.IsCallToolMirror(r):
				mirror = r
			}
		}
		return call != nil && mirror != nil
	}, attributionWait, 10*time.Millisecond)

	assert.Equal(t, call.RequestID, mirror.RequestID, "one dispatch, one request id")
	assert.Equal(t, call.WorkSessionID, mirror.WorkSessionID)
	assert.NotEmpty(t, call.WorkSessionID)
	assert.True(t, strings.HasPrefix(mirror.ToolName, storage.InternalCallToolPrefix))
	assert.Equal(t, "call_tool_read", call.Metadata["tool_variant"])
	us, ok := call.Metadata["variant_duration_us"]
	require.True(t, ok, "the tool_call row carries the variant's end-to-end duration: %v", call.Metadata)
	require.NotNil(t, mirror.DurationUs)
	assert.EqualValues(t, *mirror.DurationUs, us, "the same duration the mirror row records")
	assert.False(t, storage.AttemptRoleOf(mirror).Counted)
	assert.True(t, storage.AttemptRoleOf(call).Counted)
}
