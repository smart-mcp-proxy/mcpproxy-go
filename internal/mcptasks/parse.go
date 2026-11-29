package mcptasks

import (
	"bytes"
	"encoding/json"
	"errors"
)

// ResponseKind is what a tools/call response turned out to be.
type ResponseKind int

const (
	// KindResult is an ordinary CallToolResult: a content array of objects, a
	// boolean isError and an object structuredContent when present. (A bare
	// content array only marks a response result-shaped for the wrong-era
	// handle rules.)
	KindResult ResponseKind = iota
	// KindTask is a CreateTaskResult; Task and Era are set.
	KindTask
	// KindOther is another result type of the 2026 extension era (ResultType
	// is set, for example an MRTR "input_required" result); its consumer
	// validates it.
	KindOther
)

// ToolCallResponse is a classified tools/call response.
type ToolCallResponse struct {
	Kind       ResponseKind
	Task       *Task
	Era        Era
	ResultType string
}

// ErrWrongEraHandle is returned for a decodable task handle of the other era
// on a response that has no content.
var ErrWrongEraHandle = errors.New("mcptasks: task handle of the other protocol era")

// ParseToolCallResponse classifies the response to a task-augmented
// tools/call on a connection of the given era (EraOf of the negotiated
// version, not the advertised support), by exact member names. A shape
// counts as a handle only when it decodes as one:
//
//   - EraCore2025: a non-null "task" member is the handle and must decode;
//     resultType has no meaning in that era and is never validated.
//   - EraExtension2026: resultType "task" is the handle and must decode.
//   - EraNone: whichever shape decodes is the handle (both is ambiguous).
//
// A decodable handle of the other era without content is ErrWrongEraHandle.
// What is left is KindOther (off the 2025 era, a resultType other than
// "task" and "complete") or KindResult (a content array); anything else, a
// repeated top-level member, or a claimed task that does not decode is an
// error, never an empty result.
func ParseToolCallResponse(era Era, raw json.RawMessage) (ToolCallResponse, error) {
	return classify(era, raw, era == EraNone)
}

// ParseOrdinaryResponse classifies the response to an ordinary (not
// task-augmented) tools/call on a connection of the given era. Both handle
// shapes are probed whatever the era, so any decodable handle comes back as
// KindTask, which the caller rejects as unsolicited (Spec 138 FR-014); the
// era still decides whether resultType means anything.
func ParseOrdinaryResponse(era Era, raw json.RawMessage) (ToolCallResponse, error) {
	return classify(era, raw, true)
}

func classify(era Era, raw json.RawMessage, probeBoth bool) (ToolCallResponse, error) {
	f, err := decodeObject(raw)
	if err != nil {
		return ToolCallResponse{}, errors.New("mcptasks: tools/call result is not a JSON object")
	}
	// resultType is a discriminator only on the 2026-07-28 era; on 2025-11-25
	// and on versions without tasks (EraNone) it is a stray member, used only
	// to probe a flat handle.
	rtMeaningful := era == EraExtension2026
	var rt string
	rtRaw, hasRT := f["resultType"]
	if hasRT {
		if rtMeaningful && !isJSONString(rtRaw) {
			return ToolCallResponse{}, errors.New("mcptasks: resultType is not a string")
		}
		_ = json.Unmarshal(rtRaw, &rt) // off 2026 a non-string is just not "task"
	}
	inner, hasTask := f["task"]
	wrappedClaim := hasTask && !isNull(inner)
	content := isJSONArray(f["content"])
	// An ordinary result must have the full CallToolResult shape; a content
	// array alone only marks the response as result-shaped for the handle
	// rules above.
	validResult := isCallToolResult(raw)

	flat := func() (ToolCallResponse, error) { return decodeHandle(EraExtension2026, raw) }
	wrapped := func() (ToolCallResponse, error) { return decodeWrapped(raw, inner) }

	if probeBoth {
		ferr, werr := errNotTried, errNotTried
		var fr, wr ToolCallResponse
		if rt == ResultTypeTask {
			fr, ferr = flat()
		}
		if wrappedClaim {
			wr, werr = wrapped()
		}
		switch {
		case ferr == nil && werr == nil:
			return ToolCallResponse{}, errors.New("mcptasks: tools/call result is both a 2025-11-25 and a 2026-07-28 task handle")
		case ferr == nil:
			return fr, nil
		case werr == nil:
			return wr, nil
		case rtMeaningful && rt == ResultTypeTask:
			// resultType "task" claims a task off the 2025 era, content or not.
			return ToolCallResponse{}, ferr
		case era == EraNone && wrappedClaim && !content:
			return ToolCallResponse{}, werr
		}
	} else {
		switch era {
		case EraCore2025:
			if wrappedClaim {
				return wrapped()
			}
			if rt == ResultTypeTask && !content {
				if _, err := flat(); err == nil {
					return ToolCallResponse{}, ErrWrongEraHandle
				}
			}
		case EraExtension2026:
			if rt == ResultTypeTask {
				return flat()
			}
			if wrappedClaim && !content {
				if _, err := wrapped(); err == nil {
					return ToolCallResponse{}, ErrWrongEraHandle
				}
			}
		}
	}
	if rtMeaningful && hasRT && rt != ResultTypeTask && rt != ResultTypeComplete {
		if rt == "" {
			return ToolCallResponse{}, errors.New("mcptasks: empty resultType")
		}
		return ToolCallResponse{Kind: KindOther, ResultType: rt}, nil
	}
	if validResult {
		return ToolCallResponse{Kind: KindResult}, nil
	}
	return ToolCallResponse{}, errors.New("mcptasks: tools/call result is neither a task handle nor a CallToolResult")
}

var errNotTried = errors.New("mcptasks: not tried")

func isJSONArray(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) > 0 && b[0] == '[' && json.Valid(b)
}

func isJSONString(raw json.RawMessage) bool {
	var s string
	return !isNull(raw) && json.Unmarshal(raw, &s) == nil
}

func decodeWrapped(raw, inner json.RawMessage) (ToolCallResponse, error) {
	if !isJSONObject(inner) {
		return ToolCallResponse{}, errors.New("mcptasks: tools/call result has a task member that is not an object")
	}
	return decodeHandle(EraCore2025, raw)
}

func decodeHandle(era Era, raw json.RawMessage) (ToolCallResponse, error) {
	t, err := DecodeCreateResult(era, raw)
	if err != nil {
		return ToolCallResponse{}, err
	}
	return ToolCallResponse{Kind: KindTask, Task: &t, Era: era}, nil
}
