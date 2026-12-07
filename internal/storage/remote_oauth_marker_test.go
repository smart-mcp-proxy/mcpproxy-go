package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 145 FR-025a: the marker is absent until written, a read writes
// nothing, headers merge case-insensitively, and reset removes it.
func TestRemoteOAuthMarker_Lifecycle(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	before := dumpDB(t, m)
	mk, err := m.RemoteOAuthMarker()
	require.NoError(t, err)
	assert.Nil(t, mk)
	assert.Equal(t, before, dumpDB(t, m), "a read must not write")
	require.NoError(t, m.DeleteRemoteOAuthMarker(), "deleting a missing marker is fine")

	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	mk, err = m.EnsureRemoteOAuthMarker(nil, t0)
	require.NoError(t, err)
	assert.Equal(t, t0, mk.FirstEnabledAt)
	assert.Empty(t, mk.ClientIPHeaders)

	mk, err = m.EnsureRemoteOAuthMarker([]string{"CF-Connecting-IP"}, t0.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, t0, mk.FirstEnabledAt, "first time is kept")
	assert.Equal(t, []string{"cf-connecting-ip"}, mk.ClientIPHeaders)

	mk, err = m.EnsureRemoteOAuthMarker([]string{"cf-connecting-ip", "X-Visitor"}, t0)
	require.NoError(t, err)
	assert.Equal(t, []string{"cf-connecting-ip", "x-visitor"}, mk.ClientIPHeaders)

	got, err := m.RemoteOAuthMarker()
	require.NoError(t, err)
	assert.Equal(t, mk, got)

	require.NoError(t, m.DeleteRemoteOAuthMarker())
	got, err = m.RemoteOAuthMarker()
	require.NoError(t, err)
	assert.Nil(t, got)
}
