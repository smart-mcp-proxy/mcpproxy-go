package stdiobridge

import (
	"bytes"
	"encoding/json"
	"errors"
)

// maxStringID bounds a string id as encoded (FR-014).
const maxStringID = 1024

type msgKind int

const (
	kindRequest msgKind = iota + 1
	kindNotification
	kindResponse
)

// message is one parsed JSON-RPC frame. raw is the compacted serialisation;
// every other byte slice points into it.
type message struct {
	raw       []byte
	kind      msgKind
	id        []byte // raw id value (nil for a notification)
	idKey     string // canonical id for comparison ("s:<decoded>" / "n:<canonical>")
	idOffset  int    // offset of the id value in raw
	method    string
	params    []byte
	paramsOff int
	result    []byte
	errorObj  []byte
	credFound bool
}

var (
	errNotObject      = errors.New("not an object")
	errBatch          = errors.New("batch")
	errEnvelope       = errors.New("invalid envelope")
	envelopeNames     = []string{"jsonrpc", "id", "method", "params", "result", "error"}
	errorMemberNames  = []string{"code", "message", "data"}
	jsonrpcVersionRaw = []byte(`"2.0"`)
)

// parseFrame validates and compacts one JSON-RPC frame (FR-014). It returns
// errInvalidJSON for a syntax error, errBatch for an array, errNotObject for
// another non-object value and errEnvelope (or errDuplicate) for an object
// that is not a valid JSON-RPC envelope.
func parseFrame(raw []byte, cred string) (*message, error) {
	if t := bytes.TrimLeft(raw, " \t\r\n"); len(t) > 0 && t[0] == '[' {
		if _, err := validateJSON(raw, ""); errors.Is(err, errInvalidJSON) {
			return nil, errInvalidJSON
		}
		return nil, errBatch // a batch is reported as such, whatever it holds
	}
	credFound, err := validateJSON(raw, cred)
	if err != nil {
		if errors.Is(err, errDuplicate) {
			return nil, errEnvelope
		}
		return nil, errInvalidJSON
	}
	var buf bytes.Buffer
	buf.Grow(len(raw))
	if err := json.Compact(&buf, raw); err != nil {
		return nil, errInvalidJSON
	}
	compact := buf.Bytes()
	if cap(compact)-len(compact) > len(compact)/8 {
		// The buffer was sized for the uncompacted frame: keep only what the
		// queue is charged for (FR-007).
		compact = bytes.Clone(compact)
	}
	switch valueKind(compact) {
	case 'o':
	case 'a':
		return nil, errBatch
	default:
		return nil, errNotObject
	}
	members, ok := objectMembers(compact)
	if !ok || caseCollision(members, envelopeNames...) {
		return nil, errEnvelope
	}
	m := &message{raw: compact, credFound: credFound}
	if cred != "" && bytes.Contains(compact, []byte(cred)) {
		m.credFound = true
	}
	var hasID, hasMethod, hasResult, hasError, hasJSONRPC bool
	for _, mem := range members {
		switch mem.name {
		case "jsonrpc":
			hasJSONRPC = true
			if !bytes.Equal(mem.value, jsonrpcVersionRaw) {
				return nil, errEnvelope
			}
		case "id":
			hasID = true
			m.id = mem.value
			m.idOffset = mem.start
		case "method":
			hasMethod = true
			if valueKind(mem.value) != 's' {
				return nil, errEnvelope
			}
			m.method = decodeString(mem.value)
		case "params":
			if k := valueKind(mem.value); k != 'o' && k != 'a' {
				return nil, errEnvelope
			}
			m.params = mem.value
			m.paramsOff = mem.start
		case "result":
			hasResult = true
			m.result = mem.value
		case "error":
			hasError = true
			m.errorObj = mem.value
		}
	}
	if !hasJSONRPC {
		return nil, errEnvelope
	}
	switch {
	case hasMethod && !hasResult && !hasError:
		if hasID {
			m.kind = kindRequest
		} else {
			m.kind = kindNotification
		}
	case !hasMethod && hasID && hasResult != hasError && m.params == nil:
		m.kind = kindResponse
	default:
		return nil, errEnvelope
	}
	if hasID {
		key, ok := idKey(m.id, m.kind == kindResponse && hasError)
		if !ok {
			return nil, errEnvelope
		}
		m.idKey = key
	}
	if hasError && !validErrorObject(m.errorObj) {
		return nil, errEnvelope
	}
	if m.params != nil && !validParams(m.method, m.params, m.kind == kindRequest) {
		return nil, errEnvelope
	}
	return m, nil
}

// idKey returns the canonical comparison key of a raw id: strings by decoded
// value, numbers by exact decimal value. null is allowed only on an error
// response (key "").
func idKey(raw []byte, nullAllowed bool) (string, bool) {
	switch valueKind(raw) {
	case 's':
		if len(raw) > maxStringID {
			return "", false
		}
		str, ok := decodeStringExact(raw)
		if !ok {
			return "", false // an unpaired surrogate makes the id invalid
		}
		return "s:" + str, true
	case 'n':
		c, ok := canonicalNumber(raw)
		if !ok {
			return "", false
		}
		return "n:" + c, true
	case 'z':
		return "", nullAllowed
	}
	return "", false
}

func validErrorObject(v []byte) bool {
	members, ok := objectMembers(v)
	if !ok || caseCollision(members, errorMemberNames...) {
		return false
	}
	code := lookup(members, "code")
	msg := lookup(members, "message")
	if code == nil || msg == nil || valueKind(msg) != 's' {
		return false
	}
	return isInteger(code)
}

func isInteger(v []byte) bool {
	if len(v) == 0 {
		return false
	}
	i := 0
	if v[0] == '-' {
		i++
	}
	if i >= len(v) {
		return false
	}
	for ; i < len(v); i++ {
		if !isDigit(v[i]) {
			return false
		}
	}
	return true
}

// paramNames lists the member names the bridge interprets in the params of
// these methods; a case-insensitive alias of one makes the frame invalid
// (FR-014). Members inside tool arguments are never inspected.
var paramNames = map[string][]string{
	"initialize":              {"protocolVersion", "capabilities", "clientInfo", "_meta"},
	"notifications/cancelled": {"requestId", "reason", "_meta"},
	"notifications/progress":  {"progressToken", "progress", "total", "message", "_meta"},
	"logging/setLevel":        {"level", "_meta"},
	"resources/subscribe":     {"uri", "_meta"},
	"resources/unsubscribe":   {"uri", "_meta"},
	"tools/call":              {"name", "arguments", "_meta"},
}

// validParams checks the members the bridge reads: the listed params of
// interpreted methods, and _meta (its progress token) of every request.
// Other notifications' params are opaque.
func validParams(method string, params []byte, request bool) bool {
	if valueKind(params) != 'o' {
		return true
	}
	members, ok := objectMembers(params)
	if !ok {
		return false
	}
	names, interpreted := paramNames[method]
	if interpreted {
		if caseCollision(members, names...) {
			return false
		}
	} else if !request {
		return true
	} else if caseAlias(members, "_meta") {
		// Opaque params: only an alias of _meta, which the bridge reads.
		return false
	}
	if meta := lookup(members, "_meta"); meta != nil && valueKind(meta) == 'o' {
		mm, ok := objectMembers(meta)
		if !ok || caseCollision(mm, "progressToken") {
			return false
		}
	}
	return true
}

// paramMember returns the named member of an object-valued params, or nil.
func paramMember(params []byte, name string) []byte {
	if valueKind(params) != 'o' {
		return nil
	}
	members, ok := objectMembers(params)
	if !ok {
		return nil
	}
	return lookup(members, name)
}

// progressTokenSpan returns the raw params._meta.progressToken value and its
// offset within raw, or nil.
func progressTokenSpan(m *message) (tok []byte, offset int) {
	if m.params == nil || valueKind(m.params) != 'o' {
		return nil, 0
	}
	members, ok := objectMembers(m.params)
	if !ok {
		return nil, 0
	}
	paramsOff := m.paramsOff
	for _, mem := range members {
		if mem.name != "_meta" || valueKind(mem.value) != 'o' {
			continue
		}
		mm, ok := objectMembers(mem.value)
		if !ok {
			return nil, 0
		}
		for _, t := range mm {
			if t.name == "progressToken" {
				return t.value, paramsOff + mem.start + t.start
			}
		}
	}
	return nil, 0
}

// replaceSpan returns a copy of raw with raw[off:off+oldLen] replaced by repl.
func replaceSpan(raw []byte, off, oldLen int, repl []byte) []byte {
	out := make([]byte, 0, len(raw)-oldLen+len(repl))
	out = append(out, raw[:off]...)
	out = append(out, repl...)
	out = append(out, raw[off+oldLen:]...)
	return out
}

// withID returns m's serialisation with its top-level id replaced by id.
func withID(m *message, id []byte) []byte {
	return replaceSpan(m.raw, m.idOffset, len(m.id), id)
}
