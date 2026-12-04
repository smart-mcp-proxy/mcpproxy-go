package cache

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RawRecordsArray must return the array's bytes exactly as the original text
// carries them: whitespace, indentation and escape sequences included. A caller
// that measures those bytes against a raw prefix of the same text cannot use a
// re-encode instead — Go rewrites whitespace and escapes.

const rawRecordsFixture = `{
  "items": [
    {"a": "\u00e9\/x"},
    {"b": 2}
  ],
  "tasks": [ {"path": ["v3", "live"]} ],
  "count": 2
}`

func TestRawRecordsArray_ReturnsExactRawSpan(t *testing.T) {
	tests := []struct {
		name    string
		content string
		path    string
		want    string
	}{
		{
			name:    "top-level key keeps indentation and escapes",
			content: rawRecordsFixture,
			path:    "items",
			want: `[
    {"a": "\u00e9\/x"},
    {"b": 2}
  ]`,
		},
		{
			name:    "nested path with an index",
			content: rawRecordsFixture,
			path:    "tasks[0].path",
			want:    `["v3", "live"]`,
		},
		{
			name:    "root array",
			content: `[ {"a": "\u00fc"}, 2 ]`,
			path:    "",
			want:    `[ {"a": "\u00fc"}, 2 ]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := RawRecordsArray([]byte(tt.content), tt.path)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(raw), "the raw span must equal the exact substring of the input")
			assert.Contains(t, tt.content, string(raw), "the raw span must be a byte-exact substring of the input")
		})
	}
}

func TestRawRecordsArray_Errors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		path    string
	}{
		{name: "parsed path", content: rawRecordsFixture, path: "text(parsed).items"},
		{name: "missing key", content: rawRecordsFixture, path: "missing"},
		{name: "index out of range", content: rawRecordsFixture, path: "tasks[5].path"},
		{name: "final value is an object", content: rawRecordsFixture, path: "tasks[0]"},
		{name: "final value is a string", content: rawRecordsFixture, path: "count"},
		{name: "root value is not an array", content: `{"items": []}`, path: ""},
		{name: "object path into an array", content: rawRecordsFixture, path: "items.key"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := RawRecordsArray([]byte(tt.content), tt.path)
			require.Error(t, err)
			assert.Nil(t, raw)
			assert.NotEmpty(t, strings.TrimSpace(err.Error()), "the error must say what went wrong")
		})
	}
}
