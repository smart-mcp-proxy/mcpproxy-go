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

// mcpproxy's own shape (detected by "protocol") is read by its own parser,
// which must keep "enabled": false too and not list the key as skipped.
func TestImport_KeepsServerOff_NativeShape(t *testing.T) {
	const native = `{"mcpServers": {
		"not enabled": {"command": "npx", "protocol": "stdio", "enabled": false},
		"disabled": {"command": "npx", "protocol": "stdio", "disabled": true},
		"on": {"command": "npx", "protocol": "stdio", "enabled": true},
		"unset": {"command": "npx", "protocol": "stdio"}
	}}`
	want := map[string]bool{"not enabled": false, "disabled": false, "on": true, "unset": true}

	result, err := Import([]byte(native), nil)
	require.NoError(t, err)
	require.Equal(t, FormatMCPProxy, result.Format)
	got := map[string]bool{}
	for _, s := range result.Imported {
		got[s.OriginalName] = s.Server.Enabled
		assert.NotContains(t, s.FieldsSkipped, "enabled", s.OriginalName)
		assert.NotContains(t, s.FieldsSkipped, "disabled", s.OriginalName)
	}
	assert.Equal(t, want, got, "failed: %v", result.Failed)
}

// When the two keys disagree, the one that turns the server off wins.
func TestImport_KeepsServerOff_KeysDisagree(t *testing.T) {
	const content = `{"mcpServers": {
		"a": {"command": "npx", "disabled": true, "enabled": true},
		"b": {"command": "npx", "disabled": false, "enabled": false}
	}}`
	result, err := Import([]byte(content), nil)
	require.NoError(t, err)
	require.Len(t, result.Imported, 2)
	for _, s := range result.Imported {
		assert.False(t, s.Server.Enabled, s.OriginalName)
	}
}
