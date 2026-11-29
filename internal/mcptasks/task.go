package mcptasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// RPCError is a JSON-RPC error object, as carried by a failed 2026-07-28 task.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Task is the era-neutral state of a task.
//
// Result is set only on a completed task, Error only on a failed one and
// InputRequests only on one in input_required. The 2025-11-25 era carries
// none of them on the wire (the result is served by tasks/result there).
type Task struct {
	ID            string
	Status        Status
	StatusMessage string
	CreatedAt     time.Time
	LastUpdatedAt time.Time
	// TTL is the time to live from creation; nil means unlimited.
	TTL *time.Duration
	// PollInterval is the suggested polling interval; nil means none given.
	PollInterval *time.Duration

	Result        json.RawMessage
	Error         *RPCError
	InputRequests map[string]json.RawMessage
}

var errNoEra = errors.New("mcptasks: no task protocol era")

// maxMillis is the largest millisecond count a time.Duration can hold.
const maxMillis = int64(math.MaxInt64 / int64(time.Millisecond))

// validate checks the fields every encoded task needs and that a payload sits
// only on the status it belongs to.
func (t Task) validate() error {
	if t.ID == "" {
		return errors.New("mcptasks: task has no id")
	}
	if !t.Status.Valid() {
		return fmt.Errorf("mcptasks: invalid task status %q", t.Status)
	}
	if len(t.Result) > 0 && t.Status != StatusCompleted {
		return fmt.Errorf("mcptasks: result on a %s task", t.Status)
	}
	if t.Error != nil && t.Status != StatusFailed {
		return fmt.Errorf("mcptasks: error on a %s task", t.Status)
	}
	if t.InputRequests != nil && t.Status != StatusInputRequired {
		return fmt.Errorf("mcptasks: input requests on a %s task", t.Status)
	}
	for _, d := range []*time.Duration{t.TTL, t.PollInterval} {
		if d != nil && *d < 0 {
			return errors.New("mcptasks: negative duration")
		}
	}
	for _, ts := range []time.Time{t.CreatedAt, t.LastUpdatedAt} {
		// RFC 3339 has four-digit years; time.Parse cannot read others back.
		if y := ts.UTC().Year(); y < 0 || y > 9999 {
			return fmt.Errorf("mcptasks: timestamp year %d out of range", y)
		}
	}
	return nil
}

// validatePayload2026 checks that a 2026-07-28 tasks/get result carries the
// payload its status requires: result on completed, error on failed,
// inputRequests on input_required.
func (t Task) validatePayload2026() error {
	switch t.Status {
	case StatusCompleted:
		if !isCallToolResult(t.Result) {
			return errors.New("mcptasks: a completed task needs a CallToolResult (an object with a content array)")
		}
	case StatusFailed:
		if t.Error == nil {
			return errors.New("mcptasks: a failed task needs an error")
		}
	case StatusInputRequired:
		if t.InputRequests == nil {
			return errors.New("mcptasks: an input_required task needs inputRequests")
		}
		for k, v := range t.InputRequests {
			f, err := decodeObject(v)
			if err != nil {
				return fmt.Errorf("mcptasks: input request %q is not an object", k)
			}
			if m, err := f.requiredStr("method"); err != nil || m == "" {
				return fmt.Errorf("mcptasks: input request %q has no method", k)
			}
			if p, ok := f["params"]; ok && !isJSONObject(p) {
				return fmt.Errorf("mcptasks: input request %q params is not an object", k)
			}
		}
	}
	return nil
}

func hasPayload(t Task) bool {
	return len(t.Result) > 0 || t.Error != nil || t.InputRequests != nil
}

// isCallToolResult reports whether raw has the shape of a CallToolResult: an
// object with a content array of objects, a boolean isError and an object
// structuredContent when present. The raw payload itself is kept unchanged.
func isCallToolResult(raw json.RawMessage) bool {
	f, err := decodeObject(raw)
	if err != nil || !isJSONArray(f["content"]) {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(f["content"], &items) != nil {
		return false
	}
	for _, it := range items {
		if !isContentBlock(it) {
			return false
		}
	}
	if v, ok := f["isError"]; ok {
		var b bool
		if isNull(v) || json.Unmarshal(v, &b) != nil {
			return false
		}
	}
	if v, ok := f["structuredContent"]; ok && !isJSONObject(v) {
		return false
	}
	return true
}

// isContentBlock checks an MCP content block: an object with a string type
// and, for the known types, their required members (text: text; image and
// audio: data and mimeType; resource_link: uri and name; resource: a resource
// object with a uri). A block of an unknown type only needs its type, so a
// later protocol's types pass through.
func isContentBlock(raw json.RawMessage) bool {
	f, err := decodeObject(raw)
	if err != nil {
		return false
	}
	typ, ok, err := f.str("type")
	if err != nil || !ok || typ == "" {
		return false
	}
	// need requires string members; those in nonEmpty may not be "".
	need := func(nonEmpty map[string]bool, keys ...string) bool {
		for _, k := range keys {
			if s, ok, err := f.str(k); err != nil || !ok || (nonEmpty[k] && s == "") {
				return false
			}
		}
		return true
	}
	switch typ {
	case "text":
		return need(nil, "text")
	case "image", "audio":
		return need(map[string]bool{"mimeType": true}, "data", "mimeType") // "" is valid (empty) base64
	case "resource_link":
		return need(map[string]bool{"uri": true, "name": true}, "uri", "name")
	case "resource":
		// Text resource contents (uri, text) or blob resource contents (uri, blob).
		r, err := decodeObject(f["resource"])
		if err != nil {
			return false
		}
		if uri, ok, err := r.str("uri"); err != nil || !ok || uri == "" {
			return false
		}
		_, hasText, terr := r.str("text")
		_, hasBlob, berr := r.str("blob")
		return terr == nil && berr == nil && hasText != hasBlob
	default:
		return true
	}
}

func isJSONObject(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) > 0 && b[0] == '{' && json.Valid(b)
}

// wireTask2025 is the 2025-11-25 Task object (mcp-go's mcp.Task).
type wireTask2025 struct {
	TaskID        string `json:"taskId"`
	Status        Status `json:"status"`
	StatusMessage string `json:"statusMessage,omitempty"`
	CreatedAt     string `json:"createdAt"`
	LastUpdatedAt string `json:"lastUpdatedAt"`
	TTL           *int64 `json:"ttl"`
	PollInterval  *int64 `json:"pollInterval,omitempty"`
}

// wireTask2026 is the 2026-07-28 Task object with its status payload, and the
// resultType of the result it is sent in.
type wireTask2026 struct {
	ResultType     string                      `json:"resultType"`
	TaskID         string                      `json:"taskId"`
	Status         Status                      `json:"status"`
	StatusMessage  string                      `json:"statusMessage,omitempty"`
	CreatedAt      string                      `json:"createdAt"`
	LastUpdatedAt  string                      `json:"lastUpdatedAt"`
	TTLMs          *int64                      `json:"ttlMs"`
	PollIntervalMs *int64                      `json:"pollIntervalMs,omitempty"`
	Result         json.RawMessage             `json:"result,omitempty"`
	Error          *RPCError                   `json:"error,omitempty"`
	InputRequests  *map[string]json.RawMessage `json:"inputRequests,omitempty"`
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func toMillis(d *time.Duration) *int64 {
	if d == nil {
		return nil
	}
	ms := d.Milliseconds()
	return &ms
}

func toWire2025(t Task) wireTask2025 {
	return wireTask2025{
		TaskID:        t.ID,
		Status:        t.Status,
		StatusMessage: t.StatusMessage,
		CreatedAt:     formatTime(t.CreatedAt),
		LastUpdatedAt: formatTime(t.LastUpdatedAt),
		TTL:           toMillis(t.TTL),
		PollInterval:  toMillis(t.PollInterval),
	}
}

func toWire2026(t Task, resultType string, withPayload bool) wireTask2026 {
	w := wireTask2026{
		ResultType:     resultType,
		TaskID:         t.ID,
		Status:         t.Status,
		StatusMessage:  t.StatusMessage,
		CreatedAt:      formatTime(t.CreatedAt),
		LastUpdatedAt:  formatTime(t.LastUpdatedAt),
		TTLMs:          toMillis(t.TTL),
		PollIntervalMs: toMillis(t.PollInterval),
	}
	if withPayload {
		w.Result, w.Error = t.Result, t.Error
		if t.InputRequests != nil {
			m := t.InputRequests
			w.InputRequests = &m // an empty map is kept as {}
		}
	}
	return w
}

// EncodeCreateResult encodes the result of a tools/call that created task t:
// {"task": {...}} in the 2025-11-25 era, a flat task with resultType "task"
// in the 2026-07-28 era. A create result is a seed state and carries no
// payload.
func EncodeCreateResult(era Era, t Task) ([]byte, error) {
	if err := t.validate(); err != nil {
		return nil, err
	}
	if hasPayload(t) {
		return nil, errors.New("mcptasks: a create result carries no payload")
	}
	switch era {
	case EraCore2025:
		return json.Marshal(struct {
			Task wireTask2025 `json:"task"`
		}{toWire2025(t)})
	case EraExtension2026:
		return json.Marshal(toWire2026(t, ResultTypeTask, false))
	default:
		return nil, errNoEra
	}
}

// EncodeGetResult encodes a tasks/get result for t. The 2025-11-25 result is
// the bare task without payload; the 2026-07-28 result has resultType
// "complete" and the payload its status requires.
func EncodeGetResult(era Era, t Task) ([]byte, error) {
	if err := t.validate(); err != nil {
		return nil, err
	}
	switch era {
	case EraCore2025:
		return json.Marshal(toWire2025(t))
	case EraExtension2026:
		if err := t.validatePayload2026(); err != nil {
			return nil, err
		}
		return json.Marshal(toWire2026(t, ResultTypeComplete, true))
	default:
		return nil, errNoEra
	}
}

// DecodeCreateResult decodes a CreateTaskResult of the era: a 2025-11-25
// result whose "task" member is the task, or a flat 2026-07-28 result with
// resultType "task" and no payload.
func DecodeCreateResult(era Era, raw []byte) (Task, error) {
	f, err := decodeObject(raw)
	if err != nil {
		return Task{}, err
	}
	switch era {
	case EraCore2025:
		inner, ok := f["task"]
		if !ok {
			return Task{}, errors.New("mcptasks: create result has no task member")
		}
		tf, err := decodeObject(inner)
		if err != nil {
			return Task{}, fmt.Errorf("mcptasks: task member: %w", err)
		}
		return decodeFields(EraCore2025, tf)
	case EraExtension2026:
		if err := expectResultType(f, ResultTypeTask); err != nil {
			return Task{}, err
		}
		for _, k := range []string{"result", "error", "inputRequests"} {
			if _, ok := f[k]; ok {
				return Task{}, fmt.Errorf("mcptasks: a create result carries no %s", k)
			}
		}
		return decodeFields(EraExtension2026, f)
	default:
		return Task{}, errNoEra
	}
}

// DecodeGetResult decodes a tasks/get result of the era: the bare 2025-11-25
// task, or a 2026-07-28 task with resultType "complete" and the payload its
// status requires.
func DecodeGetResult(era Era, raw []byte) (Task, error) {
	f, err := decodeObject(raw)
	if err != nil {
		return Task{}, err
	}
	switch era {
	case EraCore2025:
		return decodeFields(EraCore2025, f)
	case EraExtension2026:
		if err := expectResultType(f, ResultTypeComplete); err != nil {
			return Task{}, err
		}
		t, err := decodeFields(EraExtension2026, f)
		if err != nil {
			return Task{}, err
		}
		if err := t.validatePayload2026(); err != nil {
			return Task{}, err
		}
		return t, nil
	default:
		return Task{}, errNoEra
	}
}

// fields is a JSON object by its exact member names (encoding/json matches
// struct fields case-insensitively; the protocol does not).
type fields map[string]json.RawMessage

func decodeObject(raw []byte) (fields, error) {
	if !isJSONObject(raw) {
		return nil, errors.New("mcptasks: not a JSON object")
	}
	if err := uniqueKeys(raw); err != nil {
		return nil, fmt.Errorf("mcptasks: %w", err)
	}
	var f fields
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("mcptasks: decode: %w", err)
	}
	return f, nil
}

func expectResultType(f fields, want string) error {
	got, ok, err := f.str("resultType")
	if err != nil {
		return err
	}
	if !ok || got != want {
		return fmt.Errorf("mcptasks: resultType %q, want %q", got, want)
	}
	return nil
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// str reads an optional string member; an explicit null is an error
// (encoding/json would silently leave the zero value).
func (f fields) str(key string) (string, bool, error) {
	raw, ok := f[key]
	if !ok {
		return "", false, nil
	}
	var s string
	if isNull(raw) || json.Unmarshal(raw, &s) != nil {
		return "", true, fmt.Errorf("mcptasks: %s is not a string", key)
	}
	return s, true, nil
}

func (f fields) requiredStr(key string) (string, error) {
	s, ok, err := f.str(key)
	if err != nil {
		return "", err
	}
	if !ok || s == "" {
		return "", fmt.Errorf("mcptasks: missing %s", key)
	}
	return s, nil
}

// millis reads a millisecond count. Absent is nil with present false; an
// explicit null is nil with present true when nullable, an error otherwise.
func (f fields) millis(key string, nullable bool) (d *time.Duration, present bool, err error) {
	raw, ok := f[key]
	if !ok {
		return nil, false, nil
	}
	if isNull(raw) {
		if !nullable {
			return nil, true, fmt.Errorf("mcptasks: %s is null", key)
		}
		return nil, true, nil
	}
	ms, err := integralMillis(raw)
	if err != nil {
		return nil, true, fmt.Errorf("mcptasks: %s: %w", key, err)
	}
	v := time.Duration(ms) * time.Millisecond
	return &v, true, nil
}

// rfc3339 is the RFC 3339 date-time grammar; time.Parse alone also accepts
// some spellings outside it (such as a +24:00 offset). Leap seconds (":60")
// match the grammar but cannot be represented by time.Time and are rejected.
var rfc3339 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

// integralMillis reads a JSON number that has an integral value (6e4 and
// 5000.0 are integers too) within 0..maxMillis, exactly.
func integralMillis(raw json.RawMessage) (int64, error) {
	v, err := integralNumber(raw)
	if err != nil {
		return 0, err
	}
	if v < 0 || v > maxMillis {
		return 0, fmt.Errorf("out of range: %d", v)
	}
	return v, nil
}

// integralNumber reads a JSON number with an integral value that fits an
// int64, exactly. To bound the work, numbers longer than 40 characters or
// with an exponent beyond ±30 are refused even when their value would fit.
func integralNumber(raw json.RawMessage) (int64, error) {
	if b := bytes.TrimSpace(raw); len(b) == 0 || b[0] == '"' { // json.Number also takes a string
		return 0, errors.New("not a number")
	}
	// Bound the work before exact arithmetic: a short number can carry a
	// huge exponent.
	if len(bytes.TrimSpace(raw)) > 40 {
		return 0, errors.New("number too long")
	}
	if i := bytes.IndexAny(raw, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(string(bytes.TrimSpace(raw[i+1:])), "+"))
		if err != nil || exp > 30 || exp < -30 {
			return 0, errors.New("exponent out of range")
		}
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		return 0, errors.New("not a number")
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok || !r.IsInt() {
		return 0, errors.New("not an integer")
	}
	v := r.Num()
	if !v.IsInt64() {
		return 0, fmt.Errorf("out of range: %s", n)
	}
	return v.Int64(), nil
}

func parseTime(field, s string) (time.Time, error) {
	if !rfc3339.MatchString(s) {
		return time.Time{}, fmt.Errorf("mcptasks: invalid %s %q", field, s)
	}
	// RFC 3339 allows lower-case t and z; time.Parse does not.
	t, err := time.Parse(time.RFC3339Nano, strings.ToUpper(s))
	if err != nil {
		return time.Time{}, fmt.Errorf("mcptasks: invalid %s %q", field, s)
	}
	return t.UTC(), nil
}

// decodeFields reads a task object of the era. The TTL member is required
// (null means unlimited); each era reads only its own member names.
func decodeFields(era Era, f fields) (Task, error) {
	ttlKey, pollKey := "ttl", "pollInterval"
	if era == EraExtension2026 {
		ttlKey, pollKey = "ttlMs", "pollIntervalMs"
	}
	var t Task
	var err error
	if t.ID, err = f.requiredStr("taskId"); err != nil {
		return Task{}, err
	}
	status, err := f.requiredStr("status")
	if err != nil {
		return Task{}, err
	}
	t.Status = Status(status)
	if t.StatusMessage, _, err = f.str("statusMessage"); err != nil {
		return Task{}, err
	}
	for _, ts := range []struct {
		key string
		dst *time.Time
	}{{"createdAt", &t.CreatedAt}, {"lastUpdatedAt", &t.LastUpdatedAt}} {
		s, err := f.requiredStr(ts.key)
		if err != nil {
			return Task{}, err
		}
		if *ts.dst, err = parseTime(ts.key, s); err != nil {
			return Task{}, err
		}
	}
	var present bool
	if t.TTL, present, err = f.millis(ttlKey, true); err != nil {
		return Task{}, err
	}
	if !present {
		return Task{}, fmt.Errorf("mcptasks: missing %s", ttlKey)
	}
	if t.PollInterval, _, err = f.millis(pollKey, false); err != nil {
		return Task{}, err
	}
	if era == EraExtension2026 {
		if raw, ok := f["result"]; ok {
			t.Result = raw
		}
		if raw, ok := f["error"]; ok {
			if t.Error, err = decodeRPCError(raw); err != nil {
				return Task{}, err
			}
		}
		if raw, ok := f["inputRequests"]; ok {
			var m map[string]json.RawMessage
			if !isJSONObject(raw) || json.Unmarshal(raw, &m) != nil {
				return Task{}, errors.New("mcptasks: inputRequests is not an object")
			}
			if err := uniqueKeys(raw); err != nil {
				return Task{}, fmt.Errorf("mcptasks: inputRequests: %w", err)
			}
			if m == nil {
				m = map[string]json.RawMessage{}
			}
			t.InputRequests = m
		}
	}
	if err := t.validate(); err != nil {
		return Task{}, err
	}
	return t, nil
}

// uniqueKeys reports an error when the JSON object raw repeats a member
// name (json.Unmarshal into a map keeps only the last).
func uniqueKeys(raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil { // {
		return err
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := tok.(string)
		if seen[key] {
			return fmt.Errorf("duplicate key %q", key)
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	return nil
}

// decodeRPCError requires an object with an integer code and a string message.
func decodeRPCError(raw json.RawMessage) (*RPCError, error) {
	f, err := decodeObject(raw)
	if err != nil {
		return nil, errors.New("mcptasks: error is not an object")
	}
	var e RPCError
	codeRaw, ok := f["code"]
	if !ok {
		return nil, errors.New("mcptasks: error needs an integer code")
	}
	code, err := integralNumber(codeRaw)
	if err != nil || int64(int(code)) != code {
		return nil, errors.New("mcptasks: error needs an integer code")
	}
	e.Code = int(code)
	msg, ok, err := f.str("message")
	if err != nil || !ok {
		return nil, errors.New("mcptasks: error needs a string message")
	}
	e.Message = msg
	if d, ok := f["data"]; ok {
		e.Data = d
	}
	return &e, nil
}

// AttachLegacyOutcome combines a 2025-11-25 task snapshot with its
// tasks/result reply (a CallToolResult, or a JSON-RPC error) into a detailed
// task: a completed task takes the result, a failed one the error. A cancelled
// task takes neither and accepts no reply or its -32800 reply. Other statuses
// have no outcome yet.
func AttachLegacyOutcome(t Task, result json.RawMessage, rpcErr *RPCError) (Task, error) {
	if hasPayload(t) {
		return Task{}, errors.New("mcptasks: task already carries a payload")
	}
	switch t.Status {
	case StatusCompleted:
		if rpcErr != nil || !isCallToolResult(result) {
			return Task{}, errors.New("mcptasks: a completed task's outcome is a CallToolResult")
		}
		t.Result = result
	case StatusFailed:
		if rpcErr == nil || len(result) > 0 {
			return Task{}, errors.New("mcptasks: a failed task's outcome is a JSON-RPC error")
		}
		e := *rpcErr
		t.Error = &e
	case StatusCancelled:
		// Its tasks/result reply is -32800 (or none was fetched); neither is
		// stored as a payload.
		if len(result) > 0 || (rpcErr != nil && rpcErr.Code != mcp.REQUEST_INTERRUPTED) {
			return Task{}, errors.New("mcptasks: a cancelled task's reply is -32800 or none")
		}
	default:
		if rpcErr != nil || len(result) > 0 {
			return Task{}, fmt.Errorf("mcptasks: a %s task has no outcome", t.Status)
		}
	}
	if err := t.validate(); err != nil {
		return Task{}, err
	}
	return t, nil
}

// LegacyOutcome is the 2025-11-25 tasks/result reply for a detailed task: the
// result of a completed task (isError kept), the error of a failed one, or
// -32800 for a cancelled one. A task that has not ended has none.
func LegacyOutcome(t Task) (json.RawMessage, *RPCError, error) {
	if err := t.validate(); err != nil {
		return nil, nil, err
	}
	switch t.Status {
	case StatusCompleted:
		if !isCallToolResult(t.Result) {
			return nil, nil, errors.New("mcptasks: completed task without a CallToolResult")
		}
		return t.Result, nil, nil
	case StatusFailed:
		if t.Error == nil {
			return nil, nil, errors.New("mcptasks: failed task without an error")
		}
		e := *t.Error
		return nil, &e, nil
	case StatusCancelled:
		return nil, &RPCError{Code: mcp.REQUEST_INTERRUPTED, Message: "task was cancelled"}, nil
	default:
		return nil, nil, fmt.Errorf("mcptasks: a %s task has no outcome yet", t.Status)
	}
}

// ToLegacy converts t to mcp-go's 2025-11-25 Task. The payload is dropped.
func ToLegacy(t Task) mcp.Task {
	w := toWire2025(t)
	return mcp.Task{
		TaskId:        w.TaskID,
		Status:        mcp.TaskStatus(w.Status),
		StatusMessage: w.StatusMessage,
		CreatedAt:     w.CreatedAt,
		LastUpdatedAt: w.LastUpdatedAt,
		TTL:           w.TTL,
		PollInterval:  w.PollInterval,
	}
}

// FromLegacy converts mcp-go's 2025-11-25 Task, validating it.
func FromLegacy(lt mcp.Task) (Task, error) {
	raw, err := json.Marshal(lt)
	if err != nil {
		return Task{}, fmt.Errorf("mcptasks: encode legacy task: %w", err)
	}
	return DecodeGetResult(EraCore2025, raw)
}
