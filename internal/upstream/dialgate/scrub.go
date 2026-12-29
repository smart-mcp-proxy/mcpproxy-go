package dialgate

import (
	"bytes"
	"encoding/json"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// scrubResponse returns resp with its error text scrubbed: a JSON-RPC error,
// or a tool result marked isError. A successful result is the caller's data
// and is returned untouched. resp itself is not modified.
func scrubResponse(method string, resp *transport.JSONRPCResponse, scrub func(string) string) *transport.JSONRPCResponse {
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
	if method != string(mcp.MethodToolsCall) || json.Unmarshal(resp.Result, &head) != nil || !head.IsError {
		return resp
	}
	dec := json.NewDecoder(bytes.NewReader(resp.Result))
	dec.UseNumber() // numbers keep their exact text
	var v map[string]any
	if dec.Decode(&v) != nil {
		return resp
	}
	changed := false
	for k, e := range v {
		var ch bool
		if k == "content" {
			e, ch = scrubContent(e, scrub)
		} else {
			e, ch = scrubValue(e, scrub)
		}
		v[k], changed = e, changed || ch
	}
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

// scrubContent scrubs the content blocks of a tool result. The protocol's own
// words, the field names and the block type, are kept: a header value from
// ${env:} may be an ordinary word such as "text", and replacing it there would
// make mcp-go reject the whole result.
func scrubContent(v any, scrub func(string) string) (any, bool) {
	blocks, ok := v.([]any)
	if !ok {
		return scrubValue(v, scrub)
	}
	out, changed := make([]any, len(blocks)), false
	for i, b := range blocks {
		block, ok := b.(map[string]any)
		if !ok {
			c, ch := scrubValue(b, scrub)
			out[i], changed = c, changed || ch
			continue
		}
		clean := make(map[string]any, len(block))
		for k, e := range block {
			if k == "type" && isContentType(e) {
				clean[k] = e
				continue
			}
			if inner, ok := e.(map[string]any); ok && k == "resource" {
				res := make(map[string]any, len(inner))
				for rk, re := range inner {
					c, ch := scrubValue(re, scrub)
					res[rk], changed = c, changed || ch
				}
				clean[k] = res
				continue
			}
			c, ch := scrubValue(e, scrub)
			clean[k], changed = c, changed || ch
		}
		out[i] = clean
	}
	return out, changed
}

func isContentType(v any) bool {
	switch v {
	case mcp.ContentTypeText, mcp.ContentTypeImage, mcp.ContentTypeAudio, mcp.ContentTypeLink, mcp.ContentTypeResource:
		return true
	}
	return false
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
