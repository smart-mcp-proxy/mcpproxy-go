package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetTopLevelBoolInFile(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"replaces in place, keeps order and references",
			`{"listen":"127.0.0.1:8080","data_dir":"${env:X}","enable_skills":false,"mcpServers":[{"name":"a","env":{"T":"${file:/t}"}}]}`,
			"{\n  \"listen\": \"127.0.0.1:8080\",\n  \"data_dir\": \"${env:X}\",\n  \"enable_skills\": true,\n  \"mcpServers\": [\n    {\n      \"name\": \"a\",\n      \"env\": {\n        \"T\": \"${file:/t}\"\n      }\n    }\n  ]\n}\n"},
		{"appends when missing", `{"listen":"x"}`, "{\n  \"listen\": \"x\",\n  \"enable_skills\": true\n}\n"},
		{"sets every case variant", `{"ENABLE_SKILLS":false,"enable_skills":false}`, "{\n  \"ENABLE_SKILLS\": true,\n  \"enable_skills\": true\n}\n"},
		{"keeps number text", `{"n":9007199254740993,"enable_skills":false}`, "{\n  \"n\": 9007199254740993,\n  \"enable_skills\": true\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.in), 0o600))
			require.NoError(t, SetTopLevelBoolInFile(path, "enable_skills", true))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
			loaded, err := LoadFromFile(path)
			if err == nil {
				assert.True(t, loaded.EnableSkills)
			}
		})
	}

	t.Run("not an object", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp_config.json")
		require.NoError(t, os.WriteFile(path, []byte(`[]`), 0o600))
		assert.Error(t, SetTopLevelBoolInFile(path, "enable_skills", true))
		got, _ := os.ReadFile(path)
		assert.Equal(t, `[]`, string(got), "left untouched")
	})
}
