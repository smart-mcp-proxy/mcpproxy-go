package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
)

// An allowed_system_vars list an earlier release saved as its default gets
// the current default on load; a list the user changed is kept.
func TestLoad_FormerDefaultAllowedSystemVarsGetTheCurrentDefault(t *testing.T) {
	// v0.40.0's Windows default, as an install of that release saved it.
	v040Windows := []string{"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SHELL", "TERM", "LANG", "USER", "USERNAME",
		"USERPROFILE", "APPDATA", "LOCALAPPDATA", "PROGRAMFILES", "SYSTEMROOT", "COMSPEC",
		"LC_ALL", "LC_CTYPE", "LC_NUMERIC", "LC_TIME", "LC_COLLATE", "LC_MONETARY", "LC_MESSAGES", "LC_PAPER",
		"LC_NAME", "LC_ADDRESS", "LC_TELEPHONE", "LC_MEASUREMENT", "LC_IDENTIFICATION",
		"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY",
		"NVM_DIR", "ASDF_DIR", "PYENV_ROOT", "VOLTA_HOME", "HOMEBREW_PREFIX", "COLIMA_HOME"}
	// v0.39's Unix default.
	v039Unix := []string{"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SHELL", "TERM", "LANG", "USER", "USERNAME",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR",
		"LC_ALL", "LC_CTYPE", "LC_NUMERIC", "LC_TIME", "LC_COLLATE", "LC_MONETARY", "LC_MESSAGES", "LC_PAPER",
		"LC_NAME", "LC_ADDRESS", "LC_TELEPHONE", "LC_MEASUREMENT", "LC_IDENTIFICATION"}
	reordered := slices.Clone(v040Windows)
	slices.Reverse(reordered)
	current := secureenv.DefaultEnvConfig().AllowedSystemVars

	for _, tc := range []struct {
		name  string
		saved []string
		want  []string
	}{
		{"v0.40 Windows default", v040Windows, current},
		{"v0.39 Unix default", v039Unix, current},
		{"reordered", reordered, current},
		{"trimmed", slices.DeleteFunc(slices.Clone(v040Windows), func(v string) bool { return v == "LANG" }), nil},
		{"custom", append(slices.Clone(v040Windows), "MY_TOOL_HOME"), nil},
		{"current default", current, current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			b, err := json.Marshal(map[string]any{"environment": map[string]any{
				"inherit_system_safe": true, "allowed_system_vars": tc.saved}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, b, 0o600))

			cfg, err := LoadFromFile(path)
			require.NoError(t, err)
			want := tc.want
			if want == nil {
				want = tc.saved
			}
			assert.Equal(t, want, cfg.Environment.AllowedSystemVars)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, b, after, "loading must not rewrite the file")
		})
	}
	assert.Contains(t, current, "MISE_DATA_DIR")
	if runtime.GOOS == "windows" {
		assert.Contains(t, current, "PATHEXT")
	}
}
