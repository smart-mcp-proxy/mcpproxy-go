package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetTopLevelBoolInFile(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MCPX_SET_KEY_DATADIR", dataDir)
	for _, tc := range []struct {
		name, in, want string
	}{
		{"replaces in place, keeps everything else",
			`{"listen":"127.0.0.1:8080","data_dir":"${env:MCPX_SET_KEY_DATADIR}","enable_skills":false,"mcpServers":[{"name":"a","command":"echo","protocol":"stdio","env":{"T":"${env:MCPX_SET_KEY_DATADIR}"}}]}`,
			`{"listen":"127.0.0.1:8080","data_dir":"${env:MCPX_SET_KEY_DATADIR}","enable_skills":true,"mcpServers":[{"name":"a","command":"echo","protocol":"stdio","env":{"T":"${env:MCPX_SET_KEY_DATADIR}"}}]}`},
		{"appends inline to a one-line file", `{"listen":"127.0.0.1:8080","data_dir":"${env:MCPX_SET_KEY_DATADIR}"}`,
			`{"listen":"127.0.0.1:8080","data_dir":"${env:MCPX_SET_KEY_DATADIR}", "enable_skills": true}`},
		{"appends on its own line, keeps comments", "{\n    // where data lives\n    \"data_dir\": \"${env:MCPX_SET_KEY_DATADIR}\", // env\n}\n",
			"{\n    // where data lives\n    \"data_dir\": \"${env:MCPX_SET_KEY_DATADIR}\", // env\n    \"enable_skills\": true\n}\n"},
		{"sets every case variant", `{"data_dir":"${env:MCPX_SET_KEY_DATADIR}","ENABLE_SKILLS":false,"enable_skills":false}`,
			`{"data_dir":"${env:MCPX_SET_KEY_DATADIR}","ENABLE_SKILLS":true,"enable_skills":true}`},
		{"keeps number text", `{"data_dir":"${env:MCPX_SET_KEY_DATADIR}","tool_response_limit":9007199254740993,"enable_skills":false}`,
			`{"data_dir":"${env:MCPX_SET_KEY_DATADIR}","tool_response_limit":9007199254740993,"enable_skills":true}`},
		{"keeps the original text of other keys", `{"data_dir":"${env:MCPX_SET_KEY_DATADIR}", "listen" : "127.0.0.1:8080","enable_skills":false}`,
			`{"data_dir":"${env:MCPX_SET_KEY_DATADIR}", "listen" : "127.0.0.1:8080","enable_skills":true}`},
		{"trailing white space is fine", "{\"data_dir\":\"${env:MCPX_SET_KEY_DATADIR}\",\"enable_skills\":false}\n\n",
			"{\"data_dir\":\"${env:MCPX_SET_KEY_DATADIR}\",\"enable_skills\":true}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.in), 0o600))
			_, err := LoadFromFile(path)
			require.NoError(t, err, "fixture loads before")
			require.NoError(t, SetTopLevelBoolInFile(path, "enable_skills", true))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
			loaded, err := LoadFromFile(path)
			require.NoError(t, err, "and after")
			assert.True(t, loaded.EnableSkills)
		})
	}

	// What the file loader rejects, the rewriter must not repair: the file is
	// left untouched.
	for _, bad := range []string{`[]`, `null`, "{\"enable_skills\":false}\n{}", `{"enable_skills":false} x`, `{"enable_skills":false`} {
		t.Run("rejects "+bad, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			require.NoError(t, os.WriteFile(path, []byte(bad), 0o600))
			assert.Error(t, SetTopLevelBoolInFile(path, "enable_skills", true))
			got, _ := os.ReadFile(path)
			assert.Equal(t, bad, string(got), "left untouched")
		})
	}
}
