package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A whole-document apply must read enable_prompts / enable_skills exactly as
// a config file with the same bytes loads (decoded over DefaultConfig).
func TestApplyDocumentDefaultTrueBools_MatchesFileLoad(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"missing", `{"listen":"127.0.0.1:8080"}`},
		{"lower-case false", `{"enable_prompts":false,"enable_skills":false}`},
		{"lower-case true", `{"enable_prompts":true,"enable_skills":true}`},
		{"upper-case false", `{"ENABLE_PROMPTS":false,"ENABLE_SKILLS":false}`},
		{"mixed-case false", `{"Enable_Skills":false}`},
		{"duplicates, false last", `{"enable_skills":true,"ENABLE_SKILLS":false}`},
		{"duplicates, true last", `{"Enable_Skills":false,"enable_skills":true}`},
		{"null", `{"enable_prompts":null,"enable_skills":null}`},
		{"null after false", `{"enable_skills":false,"ENABLE_SKILLS":null}`},
		{"nested object with the same key", `{"telemetry":{"enable_skills":false},"docker_isolation":{"enable_prompts":false}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := DefaultConfig()
			require.NoError(t, json.Unmarshal([]byte(tc.doc), want))

			got := &Config{} // what the apply path decodes into
			_ = json.Unmarshal([]byte(tc.doc), got)
			require.NoError(t, ApplyDocumentDefaultTrueBools([]byte(tc.doc), got))
			assert.Equal(t, want.EnablePrompts, got.EnablePrompts, "enable_prompts")
			assert.Equal(t, want.EnableSkills, got.EnableSkills, "enable_skills")
		})
	}

	t.Run("not an object", func(t *testing.T) {
		got := &Config{EnableSkills: false}
		assert.Error(t, ApplyDocumentDefaultTrueBools([]byte(`[1,2]`), got))
		assert.False(t, got.EnableSkills, "left unchanged")
	})
}
