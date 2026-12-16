package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Spec 149 FR-014 / #2271: a rule decides on the arguments the upstream
// receives, and numbers keep their exact value. The dispatching doors decode
// the caller's arguments with json.Decoder.UseNumber, so a number reaches the
// matchers (and the upstream) as the literal the caller sent instead of a
// float64 that may have rounded it.

// decodeJSONObjectExact decodes one JSON object with exact numbers. A value
// that is not an object (or not JSON) returns an error.
func decodeJSONObjectExact(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	// Trailing data is an error, as json.Unmarshal answers it.
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid character after top-level value")
	}
	if err := contracts.CheckJSONNumbersInRange(out); err != nil {
		return nil, err
	}
	return out, nil
}

// exactRequestArguments is the request's argument object with exact numbers:
// decoded from the raw bytes mcp-go kept, else the decoded map (a request
// built in process, as tests and the REST bridge do).
func exactRequestArguments(request mcp.CallToolRequest) map[string]any {
	if len(request.Params.RawArguments) > 0 {
		if m, err := decodeJSONObjectExact(request.Params.RawArguments); err == nil {
			return m
		}
	}
	if m, ok := request.Params.Arguments.(map[string]any); ok {
		return m
	}
	return nil
}
