package mcptasks

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptrDur(d time.Duration) *time.Duration { return &d }
func ptrInt(v int64) *int64                 { return &v }

var (
	created = time.Date(2025, 11, 25, 10, 30, 0, 0, time.UTC)
	updated = time.Date(2025, 11, 25, 10, 40, 0, 0, time.UTC)
)

func workingTask() Task {
	return Task{
		ID:            "786512e2-9e0d-44bd-8f29-789f320fe840",
		Status:        StatusWorking,
		StatusMessage: "The operation is now in progress.",
		CreatedAt:     created,
		LastUpdatedAt: updated,
		TTL:           ptrDur(60 * time.Second),
		PollInterval:  ptrDur(5 * time.Second),
	}
}

func TestEncodeCreateResult2025IsWrapped(t *testing.T) {
	raw, err := EncodeCreateResult(EraCore2025, workingTask())
	require.NoError(t, err)
	assert.JSONEq(t, `{"task":{
		"taskId":"786512e2-9e0d-44bd-8f29-789f320fe840","status":"working",
		"statusMessage":"The operation is now in progress.",
		"createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:40:00Z",
		"ttl":60000,"pollInterval":5000}}`, string(raw))

	// mcp-go must read what we write.
	var res mcp.CreateTaskResult
	require.NoError(t, json.Unmarshal(raw, &res))
	assert.Equal(t, "786512e2-9e0d-44bd-8f29-789f320fe840", res.Task.TaskId)
	assert.Equal(t, int64(60000), *res.Task.TTL)
}

// The example response of the ext-tasks 2026-07-28 spec, "Task Creation".
func TestEncodeCreateResult2026IsFlat(t *testing.T) {
	raw, err := EncodeCreateResult(EraExtension2026, workingTask())
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"resultType":"task",
		"taskId":"786512e2-9e0d-44bd-8f29-789f320fe840","status":"working",
		"statusMessage":"The operation is now in progress.",
		"createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:40:00Z",
		"ttlMs":60000,"pollIntervalMs":5000}`, string(raw))
}

func TestEncodeNullTTL(t *testing.T) {
	tk := workingTask()
	tk.TTL = nil
	tk.PollInterval = nil
	tk.StatusMessage = ""

	raw, err := EncodeGetResult(EraCore2025, tk)
	require.NoError(t, err)
	assert.JSONEq(t, `{"taskId":"786512e2-9e0d-44bd-8f29-789f320fe840","status":"working",
		"createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:40:00Z","ttl":null}`, string(raw))

	raw, err = EncodeGetResult(EraExtension2026, tk)
	require.NoError(t, err)
	assert.JSONEq(t, `{"resultType":"complete","taskId":"786512e2-9e0d-44bd-8f29-789f320fe840","status":"working",
		"createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:40:00Z","ttlMs":null}`, string(raw))
}

func TestEncodeGetResultPayloads(t *testing.T) {
	completed := workingTask()
	completed.Status = StatusCompleted
	completed.StatusMessage = ""
	completed.Result = json.RawMessage(`{"content":[{"type":"text","text":"Hello, Luca!"}],"isError":false}`)

	raw, err := EncodeGetResult(EraExtension2026, completed)
	require.NoError(t, err)
	assert.JSONEq(t, `{"resultType":"complete","taskId":"786512e2-9e0d-44bd-8f29-789f320fe840","status":"completed",
		"createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:40:00Z","ttlMs":60000,"pollIntervalMs":5000,
		"result":{"content":[{"type":"text","text":"Hello, Luca!"}],"isError":false}}`, string(raw))

	// 2025 tasks/get carries no payload: the result is served by tasks/result.
	raw, err = EncodeGetResult(EraCore2025, completed)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "result\"")
	assert.NotContains(t, string(raw), "Luca")

	failed := workingTask()
	failed.Status = StatusFailed
	failed.Error = &RPCError{Code: -32603, Message: "API rate limit exceeded"}
	raw, err = EncodeGetResult(EraExtension2026, failed)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"error":{"code":-32603,"message":"API rate limit exceeded"}`)

	input := workingTask()
	input.Status = StatusInputRequired
	input.InputRequests = map[string]json.RawMessage{"name": json.RawMessage(`{"method":"elicitation/create","params":{"mode":"form"}}`)}
	raw, err = EncodeGetResult(EraExtension2026, input)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"inputRequests":{"name":{"method":"elicitation/create","params":{"mode":"form"}}}`)
}

func TestEncodeRejects(t *testing.T) {
	_, err := EncodeCreateResult(EraNone, workingTask())
	assert.Error(t, err)

	noID := workingTask()
	noID.ID = ""
	_, err = EncodeGetResult(EraCore2025, noID)
	assert.Error(t, err)

	bad := workingTask()
	bad.Status = "done"
	_, err = EncodeGetResult(EraExtension2026, bad)
	assert.Error(t, err)

	// A payload on the wrong status is a programming error.
	wrong := workingTask()
	wrong.Result = json.RawMessage(`{}`)
	_, err = EncodeGetResult(EraExtension2026, wrong)
	assert.Error(t, err)

	// A create result is a seed state: it carries no payload in either era.
	seed := workingTask()
	seed.Status = StatusCompleted
	seed.Result = json.RawMessage(`{}`)
	_, err = EncodeCreateResult(EraExtension2026, seed)
	assert.Error(t, err)
}

// The spec's own examples decode verbatim.
func TestDecodeTaskSpecExamples(t *testing.T) {
	ext := `{"resultType":"complete","taskId":"786512e2-9e0d-44bd-8f29-789f320fe840","status":"input_required",
		"createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:50:00Z","ttlMs":3600000,"pollIntervalMs":5000,
		"inputRequests":{"name":{"method":"elicitation/create","params":{"mode":"form","message":"Please enter your name."}}}}`
	tk, err := DecodeGetResult(EraExtension2026, []byte(ext))
	require.NoError(t, err)
	assert.Equal(t, StatusInputRequired, tk.Status)
	assert.Equal(t, time.Hour, *tk.TTL)
	assert.Equal(t, 5*time.Second, *tk.PollInterval)
	assert.Contains(t, string(tk.InputRequests["name"]), "elicitation/create")

	failed := `{"resultType":"complete","taskId":"t","status":"failed","createdAt":"2025-11-25T10:30:00Z",
		"lastUpdatedAt":"2025-11-25T10:40:00Z","ttlMs":3600000,"statusMessage":"Tool execution failed",
		"error":{"code":-32603,"message":"API rate limit exceeded"}}`
	tk, err = DecodeGetResult(EraExtension2026, []byte(failed))
	require.NoError(t, err)
	require.NotNil(t, tk.Error)
	assert.Equal(t, -32603, tk.Error.Code)

	legacy := `{"taskId":"t","status":"working","statusMessage":"x","createdAt":"2025-11-25T10:30:00Z",
		"lastUpdatedAt":"2025-11-25T10:40:00Z","ttl":null,"pollInterval":2500}`
	tk, err = DecodeGetResult(EraCore2025, []byte(legacy))
	require.NoError(t, err)
	assert.Nil(t, tk.TTL)
	assert.Equal(t, 2500*time.Millisecond, *tk.PollInterval)
}

func TestDecodeTaskRejects(t *testing.T) {
	bad := []string{
		`[]`,
		`{"resultType":"task","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`,
		`{"resultType":"task","taskId":"t","status":"done","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`,
		`{"resultType":"task","taskId":"t","status":"working","createdAt":"yesterday","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1}`,
		`{"resultType":"task","taskId":"t","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":-1}`,
		`{"resultType":"task","taskId":"t","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":1,"pollIntervalMs":-5}`,
		`{"resultType":"task","taskId":"t","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttlMs":9223372036854775807}`,
		`not json`,
	}
	for _, b := range bad {
		_, err := DecodeCreateResult(EraExtension2026, []byte(b))
		assert.Error(t, err, b)
	}
	// Valid documents of both eras: only the era is wrong.
	for _, b := range []string{
		`{"taskId":"t","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}`,
		baseGet + `"status":"working"}`,
	} {
		_, err := DecodeGetResult(EraNone, []byte(b))
		assert.ErrorIs(t, err, errNoEra)
	}
	for _, b := range []string{
		`{"task":{"taskId":"t","status":"working","createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}}`,
		baseSeed + `"status":"working"}`,
	} {
		_, err := DecodeCreateResult(EraNone, []byte(b))
		assert.ErrorIs(t, err, errNoEra)
	}
	_, err := EncodeGetResult(EraNone, workingTask())
	assert.ErrorIs(t, err, errNoEra)
}

func TestRoundTripAcrossEras(t *testing.T) {
	for _, tk := range []Task{workingTask(), func() Task { x := workingTask(); x.TTL = nil; x.PollInterval = nil; return x }()} {
		raw, err := EncodeGetResult(EraCore2025, tk)
		require.NoError(t, err)
		back, err := DecodeGetResult(EraCore2025, raw)
		require.NoError(t, err)
		assert.Equal(t, tk, back)

		raw, err = EncodeGetResult(EraExtension2026, back)
		require.NoError(t, err)
		again, err := DecodeGetResult(EraExtension2026, raw)
		require.NoError(t, err)
		assert.Equal(t, tk, again)
	}
}

func TestLegacyConversion(t *testing.T) {
	tk := workingTask()
	legacy := ToLegacy(tk)
	assert.Equal(t, mcp.Task{
		TaskId:        tk.ID,
		Status:        mcp.TaskStatusWorking,
		StatusMessage: tk.StatusMessage,
		CreatedAt:     "2025-11-25T10:30:00Z",
		LastUpdatedAt: "2025-11-25T10:40:00Z",
		TTL:           ptrInt(60000),
		PollInterval:  ptrInt(5000),
	}, legacy)

	back, err := FromLegacy(legacy)
	require.NoError(t, err)
	assert.Equal(t, tk, back)

	_, err = FromLegacy(mcp.Task{TaskId: "x", Status: "nope", CreatedAt: "2025-11-25T10:30:00Z", LastUpdatedAt: "2025-11-25T10:30:00Z"})
	assert.Error(t, err)
}

const (
	ts2026   = `"createdAt":"2025-11-25T10:30:00Z","lastUpdatedAt":"2025-11-25T10:40:00Z"`
	baseGet  = `{"resultType":"complete","taskId":"t",` + ts2026 + `,"ttlMs":1000,`
	baseSeed = `{"resultType":"task","taskId":"t",` + ts2026 + `,"ttlMs":1000,`
)

// A 2026 tasks/get must carry the payload its status requires, in its shape.
func TestDecodeGetResult2026Payloads(t *testing.T) {
	valid := []string{
		baseGet + `"status":"completed","result":{"content":[]}}`,
		baseGet + `"status":"failed","error":{"code":-32603,"message":"boom","data":{"x":1}}}`,
		baseGet + `"status":"input_required","inputRequests":{}}`,
		baseGet + `"status":"input_required","inputRequests":{"a":{"method":"elicitation/create"}}}`,
		baseGet + `"status":"working"}`,
		baseGet + `"status":"cancelled"}`,
	}
	for _, b := range valid {
		_, err := DecodeGetResult(EraExtension2026, []byte(b))
		assert.NoError(t, err, b)
	}
	invalid := []string{
		baseGet + `"status":"completed"}`,                                                // no result
		baseGet + `"status":"completed","result":null}`,                                  // null result
		baseGet + `"status":"completed","result":42}`,                                    // not an object
		baseGet + `"status":"failed"}`,                                                   // no error
		baseGet + `"status":"failed","error":{}}`,                                        // no code or message
		baseGet + `"status":"failed","error":{"code":"x","message":"m"}}`,                // code not an integer
		baseGet + `"status":"failed","error":{"code":1}}`,                                // no message
		baseGet + `"status":"input_required"}`,                                           // no inputRequests
		baseGet + `"status":"input_required","inputRequests":[]}`,                        // not an object
		baseGet + `"status":"input_required","inputRequests":{"a":1}}`,                   // entry not an object
		baseGet + `"status":"working","result":{}}`,                                      // payload on the wrong status
		`{"taskId":"t",` + ts2026 + `,"ttlMs":1000,"status":"working"}`,                  // no resultType
		`{"resultType":"task","taskId":"t",` + ts2026 + `,"ttlMs":1,"status":"working"}`, // wrong resultType
	}
	for _, b := range invalid {
		_, err := DecodeGetResult(EraExtension2026, []byte(b))
		assert.Error(t, err, b)
	}
}

func TestDecodeGetResult2026KeepsEmptyInputRequests(t *testing.T) {
	tk, err := DecodeGetResult(EraExtension2026, []byte(baseGet+`"status":"input_required","inputRequests":{}}`))
	require.NoError(t, err)
	require.NotNil(t, tk.InputRequests)
	raw, err := EncodeGetResult(EraExtension2026, tk)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"inputRequests":{}`)
}

func TestDecodeCreateResult2026(t *testing.T) {
	tk, err := DecodeCreateResult(EraExtension2026, []byte(baseSeed+`"status":"working"}`))
	require.NoError(t, err)
	assert.Equal(t, "t", tk.ID)
	for _, b := range []string{
		baseSeed + `"status":"completed","result":{}}`, // a seed carries no payload
		baseSeed + `"status":"input_required","inputRequests":{}}`,
		baseGet + `"status":"working"}`,                                 // resultType complete
		`{"taskId":"t",` + ts2026 + `,"ttlMs":1000,"status":"working"}`, // no resultType
	} {
		_, err := DecodeCreateResult(EraExtension2026, []byte(b))
		assert.Error(t, err, b)
	}
}

// The TTL member is required in both eras (null means unlimited), and each
// era reads only its own member name.
func TestDecodeRequiresEraTTLKey(t *testing.T) {
	_, err := DecodeGetResult(EraCore2025, []byte(`{"taskId":"t","status":"working",`+ts2026+`}`))
	assert.Error(t, err, "2025 without ttl")
	_, err = DecodeGetResult(EraCore2025, []byte(`{"taskId":"t","status":"working",`+ts2026+`,"ttlMs":5}`))
	assert.Error(t, err, "2025 with the 2026 name only")
	tk, err := DecodeGetResult(EraCore2025, []byte(`{"taskId":"t","status":"working",`+ts2026+`,"ttl":null}`))
	require.NoError(t, err)
	assert.Nil(t, tk.TTL)

	_, err = DecodeGetResult(EraExtension2026, []byte(`{"resultType":"complete","taskId":"t","status":"working",`+ts2026+`}`))
	assert.Error(t, err, "2026 without ttlMs")
	_, err = DecodeGetResult(EraExtension2026, []byte(`{"resultType":"complete","taskId":"t","status":"working",`+ts2026+`,"ttl":5}`))
	assert.Error(t, err, "2026 with the 2025 name only")
	tk, err = DecodeGetResult(EraExtension2026, []byte(`{"resultType":"complete","taskId":"t","status":"working",`+ts2026+`,"ttlMs":null}`))
	require.NoError(t, err)
	assert.Nil(t, tk.TTL)
}

// Member names are matched exactly, unlike encoding/json struct decoding.
func TestDecodeIsCaseSensitive(t *testing.T) {
	_, err := DecodeGetResult(EraCore2025, []byte(`{"TaskId":"t","status":"working",`+ts2026+`,"ttl":null}`))
	assert.Error(t, err)
	_, err = DecodeCreateResult(EraCore2025, []byte(`{"Task":{"taskId":"t","status":"working",`+ts2026+`,"ttl":null}}`))
	assert.Error(t, err)
}

func TestEncodeGetResult2026RequiresPayload(t *testing.T) {
	for _, tk := range []Task{
		func() Task { x := workingTask(); x.Status = StatusCompleted; return x }(),
		func() Task {
			x := workingTask()
			x.Status = StatusCompleted
			x.Result = json.RawMessage(`42`)
			return x
		}(),
		func() Task { x := workingTask(); x.Status = StatusFailed; return x }(),
		func() Task { x := workingTask(); x.Status = StatusInputRequired; return x }(),
	} {
		_, err := EncodeGetResult(EraExtension2026, tk)
		assert.Error(t, err, tk.Status)
		// The 2025 get carries no payload, so it needs none.
		_, err = EncodeGetResult(EraCore2025, tk)
		assert.NoError(t, err, tk.Status)
	}
}

func TestEncodeRejectsUnreadableTimestamps(t *testing.T) {
	tk := workingTask()
	tk.CreatedAt = time.Date(9999, 12, 31, 23, 0, 0, 0, time.UTC).Add(2 * time.Hour) // year 10000
	_, err := EncodeGetResult(EraCore2025, tk)
	assert.Error(t, err)
	_, err = EncodeCreateResult(EraExtension2026, tk)
	assert.Error(t, err)
}

func TestDecodePollIntervalNullability(t *testing.T) {
	tk, err := DecodeGetResult(EraCore2025, []byte(`{"taskId":"t","status":"working",`+ts2026+`,"ttl":null}`))
	require.NoError(t, err)
	assert.Nil(t, tk.PollInterval, "omitted")
	_, err = DecodeGetResult(EraCore2025, []byte(`{"taskId":"t","status":"working",`+ts2026+`,"ttl":null,"pollInterval":null}`))
	assert.Error(t, err, "null")
	_, err = DecodeGetResult(EraExtension2026, []byte(baseGet+`"status":"working","pollIntervalMs":null}`))
	assert.Error(t, err)
}

func TestDecodeTimestampsAreRFC3339(t *testing.T) {
	ok := []string{"2025-11-25T10:30:00Z", "2025-11-25T10:30:00.123456+02:00", "2025-11-25T10:30:00-23:59", "2025-11-25t10:30:00z"}
	for _, ts := range ok {
		_, err := DecodeGetResult(EraCore2025, []byte(`{"taskId":"t","status":"working","createdAt":"`+ts+`","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}`))
		assert.NoError(t, err, ts)
	}
	bad := []string{"2016-12-31T23:59:60Z", "2025-11-25T10:30:00+24:00", "2025-11-25T10:30:00+05:60", "2025-11-25 10:30:00Z", "2025-11-25T10:30:00"}
	for _, ts := range bad {
		_, err := DecodeGetResult(EraCore2025, []byte(`{"taskId":"t","status":"working","createdAt":"`+ts+`","lastUpdatedAt":"2025-11-25T10:30:00Z","ttl":null}`))
		assert.Error(t, err, ts)
	}
}

func TestEncodeGetResult2026RequiresInputMethods(t *testing.T) {
	tk := workingTask()
	tk.Status = StatusInputRequired
	tk.InputRequests = map[string]json.RawMessage{"a": json.RawMessage(`{}`)}
	_, err := EncodeGetResult(EraExtension2026, tk)
	assert.Error(t, err)
}

func TestDecodeRejectsDuplicateInputRequestKeys(t *testing.T) {
	raw := baseGet + `"status":"input_required","inputRequests":{"name":{"method":"elicitation/create"},"name":{"method":"sampling/createMessage"}}}`
	_, err := DecodeGetResult(EraExtension2026, []byte(raw))
	assert.Error(t, err)
}

func TestDecodeIntegralNumbers(t *testing.T) {
	tk, err := DecodeGetResult(EraExtension2026, []byte(`{"resultType":"complete","taskId":"t","status":"working",`+ts2026+`,"ttlMs":6e4,"pollIntervalMs":5000.0}`))
	require.NoError(t, err)
	assert.Equal(t, time.Minute, *tk.TTL)
	assert.Equal(t, 5*time.Second, *tk.PollInterval)
	for _, v := range []string{"1.5", "-1", "1e400", "1e-400", "1e999999999", "9223372036854775807", `"5"`, "1" + strings.Repeat("0", 60)} {
		_, err := DecodeGetResult(EraExtension2026, []byte(`{"resultType":"complete","taskId":"t","status":"working",`+ts2026+`,"ttlMs":`+v+`}`))
		assert.Error(t, err, v)
	}
}

func TestLegacyOutcomeTranslation(t *testing.T) {
	snap := workingTask()

	done := snap
	done.Status = StatusCompleted
	res := json.RawMessage(`{"content":[{"type":"text","text":"bad"}],"isError":true}`)
	tk, err := AttachLegacyOutcome(done, res, nil)
	require.NoError(t, err)
	raw, err := EncodeGetResult(EraExtension2026, tk)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"isError":true`)
	back, rpcErr, err := LegacyOutcome(tk)
	require.NoError(t, err)
	assert.Nil(t, rpcErr)
	assert.JSONEq(t, string(res), string(back))

	failed := snap
	failed.Status = StatusFailed
	tk, err = AttachLegacyOutcome(failed, nil, &RPCError{Code: -32000, Message: "boom", Data: json.RawMessage(`{"k":1}`)})
	require.NoError(t, err)
	_, rpcErr, err = LegacyOutcome(tk)
	require.NoError(t, err)
	assert.Equal(t, -32000, rpcErr.Code)
	assert.JSONEq(t, `{"k":1}`, string(rpcErr.Data))

	cancelled := snap
	cancelled.Status = StatusCancelled
	tk, err = AttachLegacyOutcome(cancelled, nil, nil)
	require.NoError(t, err)
	_, rpcErr, err = LegacyOutcome(tk)
	require.NoError(t, err)
	assert.Equal(t, -32800, rpcErr.Code)

	// Mismatched outcomes are refused.
	_, err = AttachLegacyOutcome(done, nil, &RPCError{Code: 1, Message: "x"})
	assert.Error(t, err)
	_, err = AttachLegacyOutcome(failed, res, nil)
	assert.Error(t, err)
	_, err = AttachLegacyOutcome(snap, res, nil)
	assert.Error(t, err)
	_, _, err = LegacyOutcome(snap)
	assert.Error(t, err)
}

func TestDecodeIntegralErrorCodes(t *testing.T) {
	for _, c := range []string{"-32603", "-32603.0", "-32603e0", "-3.2603e4"} {
		tk, err := DecodeGetResult(EraExtension2026, []byte(baseGet+`"status":"failed","error":{"code":`+c+`,"message":"m"}}`))
		require.NoError(t, err, c)
		assert.Equal(t, -32603, tk.Error.Code, c)
	}
	for _, c := range []string{"1.5", `"1"`, "null", "1e40", "99999999999999999999"} {
		_, err := DecodeGetResult(EraExtension2026, []byte(baseGet+`"status":"failed","error":{"code":`+c+`,"message":"m"}}`))
		assert.Error(t, err, c)
	}
}

// Every outcome fixture round-trips through the 2026 codec and back to the
// 2025 tasks/result reply.
func TestLegacyOutcomeRoundTripThrough2026(t *testing.T) {
	snap := workingTask()
	type fixture struct {
		status  Status
		result  json.RawMessage
		rpcErr  *RPCError
		wantErr *RPCError
	}
	for _, fx := range []fixture{
		{StatusCompleted, json.RawMessage(`{"content":[{"type":"text","text":"ok"}]}`), nil, nil},
		{StatusCompleted, json.RawMessage(`{"content":[],"isError":true}`), nil, nil},
		{StatusFailed, nil, &RPCError{Code: 2147483648, Message: "boom", Data: json.RawMessage(`{"k":1}`)}, &RPCError{Code: 2147483648, Message: "boom", Data: json.RawMessage(`{"k":1}`)}},
		{StatusCancelled, nil, nil, &RPCError{Code: -32800, Message: "task was cancelled"}},
	} {
		in := snap
		in.Status = fx.status
		tk, err := AttachLegacyOutcome(in, fx.result, fx.rpcErr)
		require.NoError(t, err, fx.status)
		raw, err := EncodeGetResult(EraExtension2026, tk)
		require.NoError(t, err, fx.status)
		decoded, err := DecodeGetResult(EraExtension2026, raw)
		require.NoError(t, err, fx.status)
		res, rpcErr, err := LegacyOutcome(decoded)
		require.NoError(t, err, fx.status)
		if fx.wantErr == nil {
			assert.Nil(t, rpcErr)
			assert.JSONEq(t, string(fx.result), string(res))
		} else {
			assert.Nil(t, res)
			require.NotNil(t, rpcErr)
			assert.Equal(t, fx.wantErr.Code, rpcErr.Code)
			assert.Equal(t, fx.wantErr.Message, rpcErr.Message)
			if fx.wantErr.Data != nil {
				assert.JSONEq(t, string(fx.wantErr.Data), string(rpcErr.Data))
			}
		}
	}
}

func TestCompletedOutcomeMustBeCallToolResult(t *testing.T) {
	done := workingTask()
	done.Status = StatusCompleted
	for _, r := range []string{`{"isError":true}`, `{"content":{}}`, `{"content":null}`, `{"content":[],"isError":"true"}`, `{"content":[],"isError":null}`, `{"content":[1]}`, `{"content":[],"structuredContent":[]}`} {
		_, err := AttachLegacyOutcome(done, json.RawMessage(r), nil)
		assert.Error(t, err, r)
		bad := done
		bad.Result = json.RawMessage(r)
		_, _, err = LegacyOutcome(bad)
		assert.Error(t, err, r)
		_, err = DecodeGetResult(EraExtension2026, []byte(baseGet+`"status":"completed","result":`+r+`}`))
		assert.Error(t, err, r)
		_, err = EncodeGetResult(EraExtension2026, bad)
		assert.Error(t, err, r)
	}
}

func TestAttachLegacyOutcomeCancelledReply(t *testing.T) {
	c := workingTask()
	c.Status = StatusCancelled
	_, rpcErr, err := LegacyOutcome(c)
	require.NoError(t, err)
	tk, err := AttachLegacyOutcome(c, nil, rpcErr)
	require.NoError(t, err, "its own -32800 reply")
	assert.Nil(t, tk.Error)
	_, err = AttachLegacyOutcome(c, nil, nil)
	require.NoError(t, err, "no reply fetched")
	_, err = AttachLegacyOutcome(c, nil, &RPCError{Code: -32603, Message: "x"})
	assert.Error(t, err)
	_, err = AttachLegacyOutcome(c, json.RawMessage(`{"content":[]}`), nil)
	assert.Error(t, err)
}

func TestErrorCodeFullIntRange(t *testing.T) {
	for _, code := range []int{math.MinInt, math.MaxInt} {
		f := workingTask()
		f.Status = StatusFailed
		f.Error = &RPCError{Code: code, Message: "m"}
		raw, err := EncodeGetResult(EraExtension2026, f)
		require.NoError(t, err)
		back, err := DecodeGetResult(EraExtension2026, raw)
		require.NoError(t, err, code)
		assert.Equal(t, code, back.Error.Code)
	}
}

func TestContentBlocksAreValidated(t *testing.T) {
	ok := []string{
		`{"content":[{"type":"text","text":""}]}`,
		`{"content":[{"type":"image","data":"AA==","mimeType":"image/png"}]}`,
		`{"content":[{"type":"audio","data":"AA==","mimeType":"audio/wav"}]}`,
		`{"content":[{"type":"resource_link","uri":"file:///a","name":"a"}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"file:///a","text":"x"}}]}`,
		`{"content":[{"type":"future_kind","anything":1}]}`,
		`{"content":[{"type":"image","data":"","mimeType":"image/png"}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"file:///a","blob":"AA=="}}]}`,
	}
	bad := []string{
		`{"content":[{"type":"text"}]}`,
		`{"content":[{"type":"text","text":1}]}`,
		`{"content":[{"type":"image","data":"AA=="}]}`,
		`{"content":[{"type":"resource_link","uri":"file:///a"}]}`,
		`{"content":[{"type":"resource","resource":{}}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"file:///a"}}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"file:///a","text":1}}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"file:///a","blob":null}}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"file:///a","text":"x","blob":"AA=="}}]}`,
		`{"content":[{"text":"no type"}]}`,
		`{"content":[{"type":""}]}`,
	}
	done := workingTask()
	done.Status = StatusCompleted
	for _, r := range ok {
		got, err := ParseOrdinaryResponse(EraCore2025, json.RawMessage(r))
		require.NoError(t, err, r)
		assert.Equal(t, KindResult, got.Kind, r)
		_, err = AttachLegacyOutcome(done, json.RawMessage(r), nil)
		assert.NoError(t, err, r)
	}
	for _, r := range bad {
		_, err := ParseOrdinaryResponse(EraCore2025, json.RawMessage(r))
		assert.Error(t, err, r)
		_, err = AttachLegacyOutcome(done, json.RawMessage(r), nil)
		assert.Error(t, err, r)
	}
}
