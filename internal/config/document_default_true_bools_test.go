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

			// Whatever the handler's own decode left in the two fields, the
			// helper must set them: seeded both ways, so a helper that does
			// nothing fails one of the two.
			for _, seed := range []bool{true, false} {
				got := &Config{EnablePrompts: seed, EnableSkills: seed}
				ApplyDocumentDefaultTrueBools([]byte(tc.doc), got)
				assert.Equal(t, want.EnablePrompts, got.EnablePrompts, "enable_prompts, seeded %v", seed)
				assert.Equal(t, want.EnableSkills, got.EnableSkills, "enable_skills, seeded %v", seed)
			}
		})
	}

	// Never a new error, and anything the helper cannot read leaves the two
	// fields as the primary decode set them.
	for _, tc := range []struct{ name, doc string }{
		{"not an object", `[1,2]`},
		{"top-level null", `null`},
		{"wrong type first, valid duplicate later", `{"enable_skills":"yes","enable_skills":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := &Config{EnablePrompts: false, EnableSkills: false}
			ApplyDocumentDefaultTrueBools([]byte(tc.doc), got)
			assert.False(t, got.EnablePrompts, "left unchanged")
			assert.False(t, got.EnableSkills, "left unchanged")
		})
	}
	t.Run("only the first JSON value is read", func(t *testing.T) {
		got := &Config{}
		ApplyDocumentDefaultTrueBools([]byte(`{"enable_skills":false} {"enable_skills":true}`), got)
		assert.False(t, got.EnableSkills)
		assert.True(t, got.EnablePrompts)
	})
}
