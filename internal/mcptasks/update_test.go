package mcptasks

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The example tasks/update of the ext-tasks 2026-07-28 spec.
func TestUpdateParamsSpecExample(t *testing.T) {
	raw := `{"taskId":"786512e2-9e0d-44bd-8f29-789f320fe840","inputResponses":{"name":{"action":"accept","content":{"input":"Luca"}}}}`
	u, err := DecodeUpdateParams([]byte(raw))
	require.NoError(t, err)
	assert.Equal(t, "786512e2-9e0d-44bd-8f29-789f320fe840", u.TaskID)
	assert.JSONEq(t, `{"action":"accept","content":{"input":"Luca"}}`, string(u.InputResponses["name"]))
	back, err := EncodeUpdateParams(u)
	require.NoError(t, err)
	assert.JSONEq(t, raw, string(back))
}

func TestUpdateParamsRejects(t *testing.T) {
	for _, raw := range []string{
		`[]`,
		`{"inputResponses":{}}`,
		`{"taskId":"","inputResponses":{}}`,
		`{"taskId":"t"}`,
		`{"taskId":"t","inputResponses":[]}`,
		`{"taskId":"t","inputResponses":{"a":1}}`,
		`{"taskId":"t","inputResponses":{"a":{},"a":{}}}`,
		`{"TaskId":"t","inputResponses":{}}`,
	} {
		_, err := DecodeUpdateParams([]byte(raw))
		assert.Error(t, err, raw)
	}
	_, err := EncodeUpdateParams(UpdateParams{TaskID: "t"})
	assert.Error(t, err)
	_, err = EncodeUpdateParams(UpdateParams{TaskID: "t", InputResponses: map[string]json.RawMessage{"a": json.RawMessage(`1`)}})
	assert.Error(t, err)
	// An empty set of responses is a valid (no-op) update.
	_, err = DecodeUpdateParams([]byte(`{"taskId":"t","inputResponses":{}}`))
	assert.NoError(t, err)
}

func TestAck(t *testing.T) {
	assert.JSONEq(t, `{"resultType":"complete"}`, string(EncodeAck()))
	assert.NoError(t, DecodeAck(EncodeAck()))
	assert.NoError(t, DecodeAck([]byte(`{"resultType":"complete","_meta":{"x":1}}`)))
	for _, raw := range []string{`{}`, `{"resultType":"task"}`, `{"resultType":null}`, `[]`, `{"resultType":"complete","_meta":1}`,
		`{"resultType":"complete","taskId":"t","status":"completed","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1,"result":{"content":[]}}`} {
		assert.Error(t, DecodeAck([]byte(raw)), raw)
	}
}

// The era of a connection comes from the negotiated version, not from what
// the peer advertised: a modern upstream without the extension is still
// classified with modern rules.
func TestEraOf(t *testing.T) {
	assert.Equal(t, EraExtension2026, EraOf("2026-07-28"))
	assert.Equal(t, EraCore2025, EraOf("2025-11-25"))
	assert.Equal(t, EraNone, EraOf("2025-06-18"))
	assert.Equal(t, EraNone, EraOf(""))

	assert.Equal(t, Support{}, DetectSupport(capsFromJSON(t, `{}`), "2026-07-28"))
	got, err := ParseOrdinaryResponse(EraOf("2026-07-28"), json.RawMessage(`{"resultType":"input_required","inputRequests":{},"content":[]}`))
	require.NoError(t, err)
	assert.Equal(t, KindOther, got.Kind)
}
