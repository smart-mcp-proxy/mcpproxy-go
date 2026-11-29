package mcptasks

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseToolCallResponseOrdinaryResults(t *testing.T) {
	for _, raw := range []string{
		`{"content":[],"task":null}`,
		`{"content":[{"type":"text","text":"hi"}]}`,
		`{"content":[{"type":"text","text":"bad"}],"isError":true}`,
		`{"resultType":"complete","content":[]}`,
		// MRTR is a different mechanism; it is not a task.
		`{"resultType":"input_required","inputRequests":{}}`,
		// A "task" key inside structured content is not a task handle.
		`{"content":[],"structuredContent":{"task":{"taskId":"x"}}}`,
		// A modern ordinary result with an extra top-level task member.
		`{"resultType":"complete","content":[],"task":{"taskId":"x"}}`,
		`{"resultType":"complete","content":[],"task":"x"}`,
		// Member names are exact: "Task" is not "task".
		`{"content":[],"Task":{"taskId":"x"}}`,
	} {
		for _, era := range []Era{EraNone, EraExtension2026} {
			if era == EraNone && strings.Contains(raw, `"input_required"`) {
				continue // MRTR exists only on the 2026 era (see TestParseLegacyEraNone)
			}
			got, err := ParseToolCallResponse(era, json.RawMessage(raw))
			require.NoError(t, err, raw)
			assert.Nil(t, got.Task, raw)
			assert.Equal(t, EraNone, got.Era, raw)
			if strings.Contains(raw, `"input_required"`) {
				assert.Equal(t, KindOther, got.Kind, raw)
				assert.Equal(t, "input_required", got.ResultType, raw)
			} else {
				assert.Equal(t, KindResult, got.Kind, raw)
				assert.Empty(t, got.ResultType, raw)
			}
		}
	}
}

func TestParseToolCallResponseLegacyTask(t *testing.T) {
	raw := `{"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z",
		"lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":60000,"pollInterval":1000}}`
	for _, era := range []Era{EraCore2025, EraNone} {
		got, err := ParseToolCallResponse(era, json.RawMessage(raw))
		require.NoError(t, err)
		require.NotNil(t, got.Task)
		assert.Equal(t, EraCore2025, got.Era)
		assert.Equal(t, "abc", got.Task.ID)
	}
	got, err := ParseToolCallResponse(EraCore2025, json.RawMessage(raw))
	require.NoError(t, err)
	assert.Equal(t, "abc", got.Task.ID)
	assert.Equal(t, StatusWorking, got.Task.Status)
}

func TestParseToolCallResponseExtensionTask(t *testing.T) {
	raw := `{"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z",
		"lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":60000,"pollIntervalMs":5000}`
	for _, era := range []Era{EraExtension2026, EraNone} {
		got, err := ParseToolCallResponse(era, json.RawMessage(raw))
		require.NoError(t, err)
		require.NotNil(t, got.Task)
		assert.Equal(t, EraExtension2026, got.Era)
	}
	got, err := ParseToolCallResponse(EraExtension2026, json.RawMessage(raw))
	require.NoError(t, err)
	assert.Equal(t, "abc", got.Task.ID)
}

func TestParseToolCallResponseMalformed(t *testing.T) {
	for _, raw := range []string{
		``,
		`not json`,
		`[]`,
		`"text"`,
		`{"task":"abc"}`,
		`{"task":null}`,
		`{"resultType":null}`,
		`{"task":{"status":"working"}}`,
		`{"resultType":"task"}`,
		`{"resultType":7}`,
		// A seed carries no payload.
		`{"resultType":"task","taskId":"abc","status":"completed","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1,"result":{}}`,
		// A 2025 handle without its ttl member.
		`{"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z"}}`,
		`{"resultType":"task","taskId":"abc","status":"done","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`,
	} {
		_, err := ParseToolCallResponse(EraNone, json.RawMessage(raw))
		assert.Error(t, err, raw)
	}
}

// On a 2025-11-25 connection resultType has no meaning: a wrapped handle with
// an extra resultType is still a handle, and a broken task claim is an error.
func TestParseToolCallResponseUsesTheConnectionEra(t *testing.T) {
	wrapped := `{"resultType":"complete","task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z",
		"lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`
	got, err := ParseToolCallResponse(EraCore2025, json.RawMessage(wrapped))
	require.NoError(t, err)
	require.NotNil(t, got.Task)
	assert.Equal(t, "abc", got.Task.ID)

	// The same bytes on a 2026 connection are a wrong-era handle: an error,
	// never an empty result.
	_, err = ParseToolCallResponse(EraExtension2026, json.RawMessage(wrapped))
	assert.Error(t, err)

	// A flat 2026 handle means nothing on a 2025 connection without a task member.
	flat := `{"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z",
		"lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1,"content":[]}`
	got, err = ParseToolCallResponse(EraCore2025, json.RawMessage(flat))
	require.NoError(t, err)
	assert.Nil(t, got.Task)

	_, err = ParseToolCallResponse(EraCore2025, json.RawMessage(`{"resultType":"complete","task":{"taskId":"x"}}`))
	assert.Error(t, err)
	_, err = ParseToolCallResponse(EraCore2025, json.RawMessage(`{"task":null}`))
	assert.Error(t, err)
}

func TestParseToolCallResponseWrongEraHandles(t *testing.T) {
	wrapped := `{"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`
	flat := `{"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`
	_, err := ParseToolCallResponse(EraExtension2026, json.RawMessage(wrapped))
	assert.Error(t, err, "pure 2025 handle on a 2026 connection")
	_, err = ParseToolCallResponse(EraCore2025, json.RawMessage(flat))
	assert.Error(t, err, "pure 2026 handle on a 2025 connection")

	// A wrapped handle with a stray resultType on a version without tasks.
	withRT := `{"resultType":"complete","task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`
	got, err := ParseToolCallResponse(EraNone, json.RawMessage(withRT))
	require.NoError(t, err)
	require.NotNil(t, got.Task)

	// Ordinary results with extra fields stay ordinary.
	for _, era := range []Era{EraNone, EraExtension2026} {
		got, err = ParseToolCallResponse(era, json.RawMessage(`{"resultType":"complete","content":[],"task":{"taskId":"x"}}`))
		require.NoError(t, err)
		assert.Nil(t, got.Task)
	}
	got, err = ParseToolCallResponse(EraCore2025, json.RawMessage(`{"resultType":"task","content":[]}`))
	require.NoError(t, err)
	assert.Nil(t, got.Task)
}

func TestParseToolCallResponseRound4(t *testing.T) {
	handle := `"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}`

	// 2025: resultType is never validated.
	got, err := ParseToolCallResponse(EraCore2025, json.RawMessage(`{"content":[],"resultType":null}`))
	require.NoError(t, err)
	assert.Nil(t, got.Task)
	got, err = ParseToolCallResponse(EraCore2025, json.RawMessage(`{"resultType":null,`+handle+`}`))
	require.NoError(t, err)
	require.NotNil(t, got.Task)

	// EraNone: a wrapped handle with a stray resultType "task" is still found.
	got, err = ParseToolCallResponse(EraNone, json.RawMessage(`{"resultType":"task",`+handle+`}`))
	require.NoError(t, err)
	require.NotNil(t, got.Task)
	assert.Equal(t, EraCore2025, got.Era)

	// content must be an array to make a wrong-era handle ordinary.
	flat := `{"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1,"content":null}`
	_, err = ParseToolCallResponse(EraCore2025, json.RawMessage(flat))
	assert.Error(t, err)

	// Repeated top-level members are rejected, whatever their order.
	for _, era := range []Era{EraNone, EraCore2025, EraExtension2026} {
		_, err = ParseToolCallResponse(era, json.RawMessage(`{"resultType":"task","resultType":"complete","content":[]}`))
		assert.Error(t, err, era)
	}

	// 2026: a non-string resultType is an error.
	_, err = ParseToolCallResponse(EraExtension2026, json.RawMessage(`{"resultType":1,"content":[]}`))
	assert.Error(t, err)
}

func TestParseToolCallResponseRound5(t *testing.T) {
	for _, era := range []Era{EraNone, EraCore2025, EraExtension2026} {
		for _, raw := range []string{`{}`, `{"content":null}`, `{"content":{}}`, `{"isError":true}`} {
			_, err := ParseToolCallResponse(era, json.RawMessage(raw))
			assert.Error(t, err, "%v %s", era, raw)
		}
	}
	// MRTR stays ordinary on the 2026 era.
	for _, era := range []Era{EraExtension2026} {
		got, err := ParseToolCallResponse(era, json.RawMessage(`{"resultType":"input_required","inputRequests":{}}`))
		require.NoError(t, err)
		assert.Nil(t, got.Task)
	}
	// EraNone: resultType "task", a valid wrapped handle and content: the
	// wrapped handle is found even though the flat decode fails.
	mixed := `{"resultType":"task","content":[],"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`
	got, err := ParseToolCallResponse(EraNone, json.RawMessage(mixed))
	require.NoError(t, err)
	require.NotNil(t, got.Task)
	assert.Equal(t, EraCore2025, got.Era)
}

func TestParseToolCallResponseRound6(t *testing.T) {
	// MRTR with a stray task member stays ordinary on the 2026 era.
	for _, era := range []Era{EraExtension2026} {
		got, err := ParseToolCallResponse(era, json.RawMessage(`{"resultType":"input_required","inputRequests":{},"task":"extra"}`))
		require.NoError(t, err, era)
		assert.Nil(t, got.Task)
	}
	// EraNone: a valid wrapped handle with content and a stray resultType
	// "complete" is still a handle.
	h := `"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}`
	got, err := ParseToolCallResponse(EraNone, json.RawMessage(`{"resultType":"complete","content":[],`+h+`}`))
	require.NoError(t, err)
	require.NotNil(t, got.Task)
	// ... but an extra task member that does not decode leaves it ordinary.
	got, err = ParseToolCallResponse(EraNone, json.RawMessage(`{"resultType":"complete","content":[],"task":{"taskId":"x"}}`))
	require.NoError(t, err)
	assert.Nil(t, got.Task)
	// Both shapes decoding is ambiguous.
	both := `{"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1,` + h + `}`
	_, err = ParseToolCallResponse(EraNone, json.RawMessage(both))
	assert.Error(t, err)
}

// An ordinary call classifies with EraNone: a decodable handle of either
// shape is unsolicited even next to a content array.
func TestParseToolCallResponseUnsolicitedWithContent(t *testing.T) {
	for _, raw := range []string{
		`{"content":[],"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`,
		`{"content":[],"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`,
	} {
		got, err := ParseToolCallResponse(EraNone, json.RawMessage(raw))
		require.NoError(t, err, raw)
		assert.NotNil(t, got.Task, raw)
	}
}

func TestParseOrdinaryResponse(t *testing.T) {
	// 2025: resultType is meaningless, also on the ordinary path.
	got, err := ParseOrdinaryResponse(EraCore2025, json.RawMessage(`{"content":[],"resultType":null}`))
	require.NoError(t, err)
	assert.Equal(t, KindResult, got.Kind)
	// ...but a decodable 2026 handle is still found (unsolicited).
	flat := `{"content":[],"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`
	got, err = ParseOrdinaryResponse(EraCore2025, json.RawMessage(flat))
	require.NoError(t, err)
	assert.Equal(t, KindTask, got.Kind)
	// A decodable 2025 handle on a 2026 connection with content.
	wrapped := `{"content":[],"task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`
	got, err = ParseOrdinaryResponse(EraExtension2026, json.RawMessage(wrapped))
	require.NoError(t, err)
	assert.Equal(t, KindTask, got.Kind)
}

func TestParseKinds(t *testing.T) {
	got, err := ParseToolCallResponse(EraExtension2026, json.RawMessage(`{"resultType":"input_required","inputRequests":{}}`))
	require.NoError(t, err)
	assert.Equal(t, KindOther, got.Kind)
	assert.Equal(t, "input_required", got.ResultType)

	got, err = ParseToolCallResponse(EraExtension2026, json.RawMessage(`{"resultType":"complete","content":[]}`))
	require.NoError(t, err)
	assert.Equal(t, KindResult, got.Kind)

	_, err = ParseToolCallResponse(EraExtension2026, json.RawMessage(`{"resultType":""}`))
	assert.Error(t, err)
	_, err = ParseToolCallResponse(EraExtension2026, json.RawMessage(`{"resultType":"","content":[]}`))
	assert.Error(t, err)
}

// The wrong-era probe is what rejects these: without it the stray
// input_required would make the first one KindOther.
func TestParseWrongEraHandleSentinel(t *testing.T) {
	wrapped := `{"resultType":"input_required","task":{"taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`
	_, err := ParseToolCallResponse(EraExtension2026, json.RawMessage(wrapped))
	assert.ErrorIs(t, err, ErrWrongEraHandle)
	flat := `{"resultType":"task","taskId":"abc","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`
	_, err = ParseToolCallResponse(EraCore2025, json.RawMessage(flat))
	assert.ErrorIs(t, err, ErrWrongEraHandle)
}

func TestParseOrdinaryResponseMalformedModernClaim(t *testing.T) {
	_, err := ParseOrdinaryResponse(EraExtension2026, json.RawMessage(`{"resultType":"task","content":[]}`))
	assert.Error(t, err)
	// On 2025 and older a stray resultType is not a discriminator.
	for _, era := range []Era{EraCore2025, EraNone} {
		got, err := ParseOrdinaryResponse(era, json.RawMessage(`{"resultType":"task","content":[]}`))
		require.NoError(t, err, era)
		assert.Equal(t, KindResult, got.Kind)
	}
}

// EraNone is a legacy connection (a version without tasks): resultType is a
// stray member there, while both handle shapes are still probed.
func TestParseLegacyEraNone(t *testing.T) {
	for _, raw := range []string{`{"content":[],"resultType":null}`, `{"content":[],"resultType":"whatever"}`, `{"content":[],"resultType":7}`} {
		got, err := ParseOrdinaryResponse(EraNone, json.RawMessage(raw))
		require.NoError(t, err, raw)
		assert.Equal(t, KindResult, got.Kind, raw)
	}
	_, err := ParseOrdinaryResponse(EraNone, json.RawMessage(`{"resultType":"input_required","inputRequests":{}}`))
	assert.Error(t, err, "no MRTR before 2026")
}

func TestParseRound12(t *testing.T) {
	// A stray resultType does not change the wrapped-handle error on EraNone.
	_, e1 := ParseToolCallResponse(EraNone, json.RawMessage(`{"task":{"taskId":"x"}}`))
	_, e2 := ParseToolCallResponse(EraNone, json.RawMessage(`{"resultType":"unrelated","task":{"taskId":"x"}}`))
	require.Error(t, e1)
	require.Error(t, e2)
	assert.Equal(t, e1.Error(), e2.Error())
	// KindResult needs a valid CallToolResult, not just a content array.
	for _, era := range []Era{EraNone, EraCore2025, EraExtension2026} {
		_, err := ParseOrdinaryResponse(era, json.RawMessage(`{"content":[null]}`))
		assert.Error(t, err, era)
		_, err = ParseOrdinaryResponse(era, json.RawMessage(`{"content":[],"isError":"yes"}`))
		assert.Error(t, err, era)
		got, err := ParseOrdinaryResponse(era, json.RawMessage(`{"content":[{"type":"text","text":"ok"}]}`))
		require.NoError(t, err, era)
		assert.Equal(t, KindResult, got.Kind)
	}
}
