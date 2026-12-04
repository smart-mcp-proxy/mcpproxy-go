package cache

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// RawRecordsArray returns the bytes of the record array at path in content,
// exactly as the original text carries them: whitespace, indentation and escape
// sequences are preserved. It follows the same path syntax as
// extractRecordsArray — object keys and [n] indexes — but decodes each level
// into json.RawMessage, so a caller that measures the array against a raw
// prefix of the same text sees the real bytes. Re-encoding would answer in a
// different size space: Go rewrites whitespace and escape sequences, writing
// \uXXXX as UTF-8 and <, > and & as six bytes each.
//
// Path "" addresses the whole document, which must itself be an array. A
// "(parsed)" segment is refused, because the array then lives inside a string
// whose escaped length is not comparable with its decoded length.
//
// The returned bytes are a copy: they do not alias content.
func RawRecordsArray(content []byte, path string) (json.RawMessage, error) {
	current := bytes.TrimSpace(content)
	if len(current) == 0 {
		return nil, fmt.Errorf("raw record path %q: content is empty", path)
	}

	for _, segment := range parsePathSegments(path) {
		switch segment.Type {
		case "object":
			var object map[string]json.RawMessage
			if err := json.Unmarshal(current, &object); err != nil {
				return nil, fmt.Errorf("raw record path %q: expected an object for key %q", path, segment.Key)
			}
			value, ok := object[segment.Key]
			if !ok {
				return nil, fmt.Errorf("raw record path %q: key %q not found", path, segment.Key)
			}
			current = bytes.TrimSpace(value)

		case "array":
			var array []json.RawMessage
			if err := json.Unmarshal(current, &array); err != nil {
				return nil, fmt.Errorf("raw record path %q: expected an array for index %d", path, segment.Index)
			}
			if segment.Index < 0 || segment.Index >= len(array) {
				return nil, fmt.Errorf("raw record path %q: array index %d out of range", path, segment.Index)
			}
			current = bytes.TrimSpace(array[segment.Index])

		case "parsed":
			return nil, fmt.Errorf("raw record path %q: (parsed) segments are not supported", path)

		default:
			return nil, fmt.Errorf("raw record path %q: unsupported segment type %q", path, segment.Type)
		}
	}

	if len(current) == 0 || current[0] != '[' {
		return nil, fmt.Errorf("raw record path %q: value is not an array", path)
	}

	raw := make([]byte, len(current))
	copy(raw, current)
	return json.RawMessage(raw), nil
}
