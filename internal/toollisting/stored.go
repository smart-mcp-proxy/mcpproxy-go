package toollisting

import (
	"bytes"
	"encoding/json"
)

// Stored copies of tool metadata (Spec 137 FR-013b). History keeps past
// renderings of tool entries, and a title in one may never have been
// approved, or may have been withheld since. A caller that is not an
// administrator reads them without any title.

// titleKeys are the fields of a rendered tool entry that carry title text.
var titleKeys = map[string]bool{
	"title":                      true,
	"approved_title":             true,
	"pending_title":              true,
	"title_invalid":              true,
	"title_evidence":             true,
	"approved_annotations_title": true,
	"pending_annotations_title":  true,
	"annotations_title_invalid":  true,
	"annotations_title_evidence": true,
}

// schemaKeys hold a tool's own schemas, where "title" is a JSON Schema
// keyword or a parameter name: reviewed contract text, never a tool title.
var schemaKeys = map[string]bool{
	"inputSchema":   true,
	"outputSchema":  true,
	"input_schema":  true,
	"output_schema": true,
}

// WithoutTitles returns a copy of v, a decoded rendering of tool entries,
// without any tool title and without annotation diffs (FR-013d), which are
// text built from whole annotation objects. v is not modified; values that
// cannot hold a title are shared.
func WithoutTitles(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			switch {
			case titleKeys[k]:
			case schemaKeys[k]:
				out[k] = e
			case k == "diff":
				out[k] = withoutAnnotationDiff(e)
			default:
				out[k] = WithoutTitles(e)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = WithoutTitles(e)
		}
		return out
	default:
		return v
	}
}

func withoutAnnotationDiff(v any) any {
	d, ok := v.(map[string]any)
	if !ok {
		return nil // not a shape this can project
	}
	out := make(map[string]any, len(d))
	for k, e := range d {
		if k != "annotations" {
			out[k] = e
		}
	}
	return out
}

// TextWithoutTitles is WithoutTitles for a stored JSON body. ok is false when
// body is not one JSON object or array (a body cut by the storage limit, plain
// text): it cannot be projected, so the caller must withhold it.
func TextWithoutTitles(body string) (out string, ok bool) {
	v, ok := decodeBody(body)
	if !ok {
		return "", false
	}
	raw, err := marshalPlain(WithoutTitles(v))
	if err != nil {
		return "", false
	}
	return raw, true
}

func decodeBody(body string) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader([]byte(body)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return nil, false
	}
	switch v.(type) {
	case map[string]any, []any:
		return v, true
	}
	return nil, false
}

func marshalPlain(v any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return string(bytes.TrimSuffix(b.Bytes(), []byte("\n"))), nil
}

// Page types of a read_cache entry (FR-013b): what the cached payload is.
const (
	// PageRetrieveToolsFull is a retrieve_tools listing whose entries may
	// carry an emitted title.
	PageRetrieveToolsFull = "retrieve_tools_full"
	// PageRetrieveToolsCompact is a listing without titles by construction.
	PageRetrieveToolsCompact = "retrieve_tools_compact"
	// PageToolResult is the result of an upstream tool: application data,
	// never altered.
	PageToolResult = "tool_result"
)

// IsListingPage reports whether pageType is a proxy listing page.
func IsListingPage(pageType string) bool {
	return pageType == PageRetrieveToolsFull || pageType == PageRetrieveToolsCompact
}

// KnownPage reports whether pageType is one this version writes.
func KnownPage(pageType string) bool {
	return pageType == PageToolResult || IsListingPage(pageType)
}

// OmittedBody replaces a stored body that is withheld from a scoped caller.
func OmittedBody(reason string) string {
	raw, _ := marshalPlain(map[string]string{"omitted": reason})
	return raw
}

// StoredBuiltinBody projects the stored response body of a built-in discovery
// or inspection call for a caller that is not an administrator. operation is
// the call's "operation" argument. A body of any other tool is returned as is.
func StoredBuiltinBody(tool, operation, body string) string {
	if body == "" {
		return body
	}
	switch tool {
	case "retrieve_tools", "describe_tool":
	case "quarantine_security":
		// Only inspect_tools renders tool entries. The other operations may
		// quote scanner input, which could hold a title, and their rows do
		// not say otherwise.
		if operation != "inspect_tools" {
			return OmittedBody("no_provenance")
		}
	case "read_cache":
		v, ok := decodeBody(body)
		if !ok {
			return OmittedBody("undecodable")
		}
		page, _ := v.(map[string]any)
		pageType, _ := page["page_type"].(string)
		switch {
		case pageType == PageToolResult:
			return body
		case !IsListingPage(pageType):
			return OmittedBody("no_provenance")
		}
	default:
		return body
	}
	out, ok := TextWithoutTitles(body)
	if !ok {
		return OmittedBody("undecodable")
	}
	return out
}

// WithheldBuiltinError replaces a stored error text that is withheld from a
// scoped caller.
const WithheldBuiltinError = "operation_failed"

// StoredBuiltinError is StoredBuiltinBody for the error text of the row: a
// failed scan may quote the upstream or a scanner (FR-020a). policyRefusal says
// that MCPProxy itself refused the call, so the text is its own.
func StoredBuiltinError(tool, operation, text string, policyRefusal bool) string {
	if text == "" || policyRefusal || tool != "quarantine_security" || operation == "inspect_tools" {
		return text
	}
	return WithheldBuiltinError
}

// annotationSnapshotKeys are the metadata keys of a tool_quarantine_change
// row that hold an annotation set, as JSON text or as an object.
var annotationSnapshotKeys = []string{"old_annotations", "new_annotations", "annotations"}

// MetadataWithoutTitles returns m without titles in its annotation snapshots
// (FR-010a), whatever version wrote them. m is returned itself when it holds
// none and is never modified.
func MetadataWithoutTitles(m map[string]any) map[string]any {
	var out map[string]any
	for _, k := range annotationSnapshotKeys {
		v, ok := m[k]
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]any, len(m))
			for mk, mv := range m {
				out[mk] = mv
			}
		}
		switch t := v.(type) {
		case string:
			if text, ok := TextWithoutTitles(t); ok {
				out[k] = text
			} else {
				delete(out, k)
			}
		case map[string]any:
			out[k] = WithoutTitles(t)
		case nil:
		default:
			delete(out, k)
		}
	}
	if out == nil {
		return m
	}
	return out
}
