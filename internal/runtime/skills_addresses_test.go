package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 139 FR-017: every address a stored skill names, held or approved,
// current or approved copy, is reported for the server it belongs to.
func TestSkillAddresses_EveryStoredSkillAddress(t *testing.T) {
	rt := newTestRuntime(t)
	held := &storage.SkillApprovalRecord{
		ServerName: "docs", SkillURI: "file:///skills/held/SKILL.md", SkillPath: "held",
		Current: storage.SkillContent{Files: []storage.SkillFile{{RelPath: "notes.md", URI: "file:///skills/held/notes.md"}}},
	}
	approved := &storage.SkillApprovalRecord{
		ServerName: "docs", SkillURI: "skill://ok/SKILL.md", SkillPath: "ok",
		Current:  storage.SkillContent{Files: []storage.SkillFile{{RelPath: "new.md", URI: "file:///ok/new.md"}}},
		Approved: &storage.SkillContent{Files: []storage.SkillFile{{RelPath: "old.md", URI: "file:///ok/old.md"}}},
	}
	other := &storage.SkillApprovalRecord{ServerName: "other", SkillURI: "file:///other/SKILL.md", SkillPath: "x"}
	for _, r := range []*storage.SkillApprovalRecord{held, approved, other} {
		require.NoError(t, rt.storageManager.SaveSkillApproval(r))
	}

	got, err := rt.SkillAddresses("docs")
	require.NoError(t, err)
	want := []string{"file:///skills/held/SKILL.md", "file:///skills/held/notes.md", "skill://ok/SKILL.md", "file:///ok/new.md", "file:///ok/old.md"}
	assert.Len(t, got, len(want))
	for _, u := range want {
		assert.Contains(t, got, u)
	}
	assert.NotContains(t, got, "file:///other/SKILL.md")

	empty, err := rt.SkillAddresses("")
	require.NoError(t, err)
	assert.Empty(t, empty, "an empty server name must not read every server's records")
}
