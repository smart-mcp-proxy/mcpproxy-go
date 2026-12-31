package configimport

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A server that is off in the client's file stays off after the import.
func TestImport_KeepsServerOff(t *testing.T) {
	const stdio = `{"mcpServers": {
		"disabled": {"command": "npx", "disabled": true},
		"not enabled": {"command": "npx", "enabled": false},
		"on": {"command": "npx", "disabled": false, "enabled": true},
		"unset": {"command": "npx"},
		"other type": {"command": "npx", "disabled": "yes", "enabled": 0}
	}}`
	const remote = `{"mcpServers": {
		"disabled": {"type": "http", "url": "https://example.com/a", "disabled": true},
		"not enabled": {"type": "http", "url": "https://example.com/b", "enabled": false},
		"on": {"type": "http", "url": "https://example.com/c", "disabled": false, "enabled": true},
		"unset": {"type": "http", "url": "https://example.com/d"},
		"other type": {"type": "http", "url": "https://example.com/e", "disabled": "yes", "enabled": 0}
	}}`
	want := map[string]bool{"disabled": false, "not enabled": false, "on": true, "unset": true, "other type": true}

	for name, tt := range map[string]struct {
		content string
		hint    ConfigFormat
	}{
		"detected stdio":  {content: stdio},
		"detected remote": {content: remote},
		"claude desktop":  {stdio, FormatClaudeDesktop},
		"claude code":     {remote, FormatClaudeCode},
		"cursor":          {remote, FormatCursor},
		"gemini":          {remote, FormatGemini},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := Import([]byte(tt.content), &ImportOptions{FormatHint: tt.hint})
			require.NoError(t, err)
			got := map[string]bool{}
			for _, s := range result.Imported {
				got[s.OriginalName] = s.Server.Enabled
				assert.True(t, s.Server.Quarantined, s.OriginalName)
			}
			assert.Equal(t, want, got, "failed: %v", result.Failed)
		})
	}
}
