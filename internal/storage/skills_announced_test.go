package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Skill history is a marker or any record of exactly that server; removing
// the server clears the marker with the rest of its purge set.
func TestHasSkillHistory(t *testing.T) {
	m := setupTestStorageForEmptySlices(t)

	has, err := m.HasSkillHistory("alpha")
	require.NoError(t, err)
	assert.False(t, has)

	require.NoError(t, m.MarkSkillsAnnounced("alpha"))
	has, err = m.HasSkillHistory("alpha")
	require.NoError(t, err)
	assert.True(t, has)
	has, _ = m.HasSkillHistory("alph")
	assert.False(t, has, "a name prefix is not the server")

	now := time.Now().UTC()
	require.NoError(t, m.SaveSkillApproval(&SkillApprovalRecord{
		ServerName: "beta", SkillURI: "skill://x/SKILL.md", SkillPath: "x", Name: "x",
		Status: SkillStatusPending, Listed: true, FirstSeen: now, UpdatedAt: now,
	}))
	has, _ = m.HasSkillHistory("beta")
	assert.True(t, has)

	counts, err := m.PurgeSetCounts("alpha")
	require.NoError(t, err)
	assert.Equal(t, 1, counts[SkillsAnnouncedBucket], "the marker is in the purge set")
}
