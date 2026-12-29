package configimport

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A "type" that is not a string is ignored for its own server, whichever
// parser auto-detection picks. It must not fail the other servers in the file.
func TestImport_NonStringTypeIsIgnoredForThatServer(t *testing.T) {
	for name, tt := range map[string]struct {
		content string
		format  ConfigFormat
		want    map[string]string // server name -> protocol
	}{
		"claude code": {
			`{"mcpServers": {"bad": {"type": 42, "url": "https://example.com/a"}, "good": {"type": "http", "url": "https://example.com/b"}}}`,
			FormatClaudeCode, map[string]string{"bad": "http", "good": "http"},
		},
		"cursor": {
			`{"mcpServers": {"bad": {"type": {"a": 1}, "url": "https://example.com/a"}, "good": {"type": "streamable-http", "url": "https://example.com/b"}}}`,
			FormatCursor, map[string]string{"bad": "sse", "good": "streamable-http"},
		},
		"cursor stdio": {
			`{"mcpServers": {"bad": {"type": [1], "command": "uvx"}, "good": {"type": "stdio", "command": "npx"}}}`,
			FormatCursor, map[string]string{"bad": "stdio", "good": "stdio"},
		},
		"gemini": {
			`{"mcpServers": {"bad": {"type": 42, "url": "https://example.com/a"}, "good": {"httpUrl": "https://example.com/b"}}}`,
			FormatGemini, map[string]string{"bad": "sse", "good": "http"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := Import([]byte(tt.content), nil)
			require.NoError(t, err)
			assert.Equal(t, tt.format, result.Format)
			got := map[string]string{}
			for _, s := range result.Imported {
				got[s.Server.Name] = s.Server.Protocol
			}
			assert.Equal(t, tt.want, got, "failed: %v", result.Failed)
		})
	}
}

// A number outside the float64 range is valid JSON too.
func TestImport_HugeNumberTypeIsIgnored(t *testing.T) {
	for _, format := range []ConfigFormat{FormatClaudeCode, FormatCursor} {
		result, err := Import([]byte(`{"mcpServers": {"bad": {"type": 1e400, "url": "https://example.com/a"}, "good": {"url": "https://example.com/b"}}}`), &ImportOptions{FormatHint: format})
		require.NoError(t, err, format)
		assert.Len(t, result.Imported, 2, format)
	}
}
