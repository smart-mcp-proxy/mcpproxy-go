package dialgate

import (
	"bytes"
	"encoding/json"

	"github.com/mark3labs/mcp-go/client/transport"
)

// scrubResponse returns resp with its error text scrubbed: a JSON-RPC error,
// or a tool result marked isError. A successful result is the caller's data
// and is returned untouched. resp itself is not modified.
func scrubResponse(resp *transport.JSONRPCResponse, scrub func(string) string) *transport.JSONRPCResponse {
	if resp == nil {
		return nil
	}
	if resp.Error != nil {
		c, e := *resp, *resp.Error
		e.Message = scrub(e.Message)
		e.Data, _ = scrubValue(e.Data, scrub)
		c.Error = &e
		return &c
	}
	var head struct {
		IsError bool `json:"isError"`
	}
	if !bytes.Contains(resp.Result, []byte(`"isError"`)) ||
		json.Unmarshal(resp.Result, &head) != nil || !head.IsError {
		return resp
	}
	dec := json.NewDecoder(bytes.NewReader(resp.Result))
	dec.UseNumber() // numbers keep their exact text
	var v any
	if dec.Decode(&v) != nil {
		return resp
	}
	v, changed := scrubValue(v, scrub)
	if !changed {
		return resp
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return resp
	}
	c := *resp
	c.Result = raw
	return &c
}

// scrubValue scrubs every string of a decoded JSON value, map keys included,
// and reports whether anything changed. Containers are copied, not modified.
func scrubValue(v any, scrub func(string) string) (any, bool) {
	switch x := v.(type) {
	case string:
		s := scrub(x)
		return s, s != x
	case json.Number:
		if s := scrub(x.String()); s != x.String() {
			return s, true
		}
	case []any:
		out, changed := make([]any, len(x)), false
		for i, e := range x {
			c, ch := scrubValue(e, scrub)
			out[i], changed = c, changed || ch
		}
		return out, changed
	case map[string]any:
		out, changed := make(map[string]any, len(x)), false
		for k, e := range x {
			c, ch := scrubValue(e, scrub)
			nk := scrub(k)
			out[nk], changed = c, changed || ch || nk != k
		}
		return out, changed
	}
	return v, false
}
