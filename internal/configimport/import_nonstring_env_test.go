package configimport

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A number or boolean in env or headers is kept as text, whichever parser
// auto-detection picks. It must not fail the other servers in the file.
func TestImport_NonStringEnvAndHeadersAreKeptAsText(t *testing.T) {
	for name, tt := range map[string]struct {
		content string
		format  ConfigFormat
		env     map[string]string
		headers map[string]string
	}{
		"claude desktop": {
			`{"mcpServers": {"a": {"command": "npx", "env": {"PORT": 3000, "DEBUG": true, "NAME": "x"}}, "good": {"command": "uvx"}}}`,
			FormatClaudeDesktop, map[string]string{"PORT": "3000", "DEBUG": "true", "NAME": "x"}, nil,
		},
		"claude code": {
			`{"mcpServers": {"a": {"type": "stdio", "command": "npx", "env": {"ID": 12345678901234567890}}, "good": {"type": "http", "url": "https://example.com/b"}}}`,
			FormatClaudeCode, map[string]string{"ID": "12345678901234567890"}, nil,
		},
		"claude code headers": {
			`{"mcpServers": {"a": {"type": "http", "url": "https://example.com/a", "headers": {"X-Version": 2}}, "good": {"type": "http", "url": "https://example.com/b"}}}`,
			FormatClaudeCode, nil, map[string]string{"X-Version": "2"},
		},
		"cursor": {
			`{"mcpServers": {"a": {"type": "streamable-http", "url": "https://example.com/a", "headers": {"X-Trace": false}}, "good": {"command": "npx"}}}`,
			FormatCursor, nil, map[string]string{"X-Trace": "false"},
		},
		"gemini": {
			`{"mcpServers": {"a": {"httpUrl": "https://example.com/a", "headers": {"X-Version": 1.50}, "env": {"EMPTY": null}}, "good": {"command": "npx"}}}`,
			FormatGemini, map[string]string{"EMPTY": ""}, map[string]string{"X-Version": "1.50"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := Import([]byte(tt.content), nil)
			require.NoError(t, err)
			assert.Equal(t, tt.format, result.Format)
			servers := importedByName(result)
			require.Len(t, servers, 2, "failed: %v", result.Failed)
			assert.Equal(t, tt.env, servers["a"].Server.Env)
			assert.Equal(t, tt.headers, servers["a"].Server.Headers)
			assert.Empty(t, servers["a"].Warnings)
		})
	}
}

// Objects and arrays have no text form, so they are left out with a warning
// that names the field but not its value.
func TestImport_UnusableEnvAndHeadersAreWarnedAbout(t *testing.T) {
	content := []byte(`{"mcpServers": {
		"a": {"command": "npx", "env": {"TOKENS": ["hunter2"], "KEEP": "yes"}},
		"b": {"command": "npx", "env": ["KEY=hunter2"]},
		"good": {"command": "uvx", "env": {"KEEP": "yes"}}
	}}`)
	for _, format := range []ConfigFormat{FormatClaudeDesktop, FormatClaudeCode, FormatCursor, FormatGemini} {
		t.Run(string(format), func(t *testing.T) {
			result, err := Import(content, &ImportOptions{FormatHint: format})
			require.NoError(t, err)
			servers := importedByName(result)
			require.Len(t, servers, 3, "failed: %v", result.Failed)
			assert.Equal(t, map[string]string{"KEEP": "yes"}, servers["a"].Server.Env)
			assert.Equal(t, []string{`env "TOKENS" was not imported: its value is not text, a number or a boolean`}, servers["a"].Warnings)
			assert.Empty(t, servers["b"].Server.Env)
			assert.Equal(t, []string{"env was not imported: it is not an object"}, servers["b"].Warnings)
			assert.Equal(t, map[string]string{"KEEP": "yes"}, servers["good"].Server.Env)
			assert.Empty(t, servers["good"].Warnings)
		})
	}
}

func importedByName(result *ImportResult) map[string]*ImportedServer {
	servers := map[string]*ImportedServer{}
	for _, s := range result.Imported {
		servers[s.Server.Name] = s
	}
	return servers
}
