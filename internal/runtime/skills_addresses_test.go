package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills/skillstest"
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

// Spec 139 FR-017: the records count as complete only after a clean skills
// refresh of an exposed server with the feature on.
func TestSkillExclusion_CompleteOnlyAfterCleanRefresh(t *testing.T) {
	g := newSkillsRig(t, skillsRigOpts{enable: true})
	g.fx.AddSkill(skillstest.Skill{Path: "pdf"})

	v, err := g.rt.SkillExclusion(skillsSrv)
	require.NoError(t, err)
	assert.False(t, v.Complete, "no refresh has run yet")

	require.NoError(t, g.refresh(t))
	v, err = g.rt.SkillExclusion(skillsSrv)
	require.NoError(t, err)
	assert.True(t, v.Complete)
	assert.NotEmpty(t, v.Addrs)
	assert.False(t, v.RefreshedAt.IsZero())

	g.rt.skills.mu.Lock()
	st := g.rt.skills.status[skillsSrv]
	st.Truncated = true
	g.rt.skills.status[skillsSrv] = st
	g.rt.skills.mu.Unlock()
	v, err = g.rt.SkillExclusion(skillsSrv)
	require.NoError(t, err)
	assert.False(t, v.Complete, "a truncated listing does not name every file")

	g.rt.skills.mu.Lock()
	st.Truncated = false
	st.Epoch--
	g.rt.skills.status[skillsSrv] = st
	g.rt.skills.mu.Unlock()
	v, err = g.rt.SkillExclusion(skillsSrv)
	require.NoError(t, err)
	assert.False(t, v.Complete, "records read from an earlier connection are not trusted")
}
