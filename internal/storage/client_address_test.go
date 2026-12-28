package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
)

// Spec 145 FR-054: addresses older than the cutoff go, their rows stay.
func TestExpireClientAddresses(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	now := time.Now()
	old, fresh := now.Add(-48*time.Hour), now.Add(-time.Hour)
	from := func() *clientaddr.Info {
		return &clientaddr.Info{Kind: clientaddr.KindNetwork, Address: "192.168.1.20"}
	}
	require.NoError(t, m.CreateSession(&SessionRecord{ID: "old", ClientName: "a", StartTime: old, LastActivity: old, From: from()}))
	require.NoError(t, m.CreateSession(&SessionRecord{ID: "fresh", ClientName: "b", StartTime: old, LastActivity: fresh, From: from()}))
	require.NoError(t, m.SaveOnboardingState(&OnboardingState{
		Engaged:        true,
		ClientLastSeen: map[string]time.Time{"a": old, "b": fresh},
		ClientLastFrom: map[string]ClientAddressSighting{"a": {Info: *from(), At: old}, "b": {Info: *from(), At: fresh}},
	}))

	n, err := m.ExpireClientAddresses(now.Add(-24 * time.Hour))
	require.NoError(t, err)
	require.Equal(t, 2, n)

	rec, err := m.GetSessionByID("old")
	require.NoError(t, err)
	require.Nil(t, rec.From)
	require.Equal(t, "a", rec.ClientName)
	rec, err = m.GetSessionByID("fresh")
	require.NoError(t, err)
	require.Equal(t, from(), rec.From)

	st, err := m.GetOnboardingState()
	require.NoError(t, err)
	require.True(t, st.Engaged)
	require.Len(t, st.ClientLastSeen, 2)
	require.NotContains(t, st.ClientLastFrom, "a")
	require.Equal(t, *from(), st.ClientLastFrom["b"].Info)

	n, err = m.ExpireClientAddresses(now.Add(-24 * time.Hour))
	require.NoError(t, err)
	require.Zero(t, n)
}
