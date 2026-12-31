package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func saveSessionless(t *testing.T, m *Manager, n int, newest time.Time) {
	t.Helper()
	for i := 0; i < n; i++ {
		require.NoError(t, m.SaveActivity(&ActivityRecord{
			ID: fmt.Sprintf("row-%03d", i), Type: ActivityTypeToolCall, ServerName: "s", ToolName: "t",
			Status: ActivityStatusSuccess, Timestamp: newest.Add(-time.Duration(n-1-i) * time.Minute),
		}))
	}
}

// The record cap removes rows that belong to no work session without a
// shortfall record; the mark still says how far the log is whole (#2435).
func TestActivityCompleteSince_SeesSessionlessRemovals(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()
	now := time.Now().UTC()

	_, known, err := m.ActivityCompleteSince()
	require.NoError(t, err)
	assert.False(t, known, "nothing is claimed before the first pass")

	policy := RetentionPolicy{Now: now, MaxRecords: 10, SessionWindow: 7 * 24 * time.Hour}
	_, err = m.RunActivityRetention(policy)
	require.NoError(t, err)
	since, known, err := m.ActivityCompleteSince()
	require.NoError(t, err)
	assert.True(t, known)
	assert.True(t, since.IsZero(), "a log empty at the first pass is whole")

	saveSessionless(t, m, 20, now)
	_, err = m.RunActivityRetention(policy)
	require.NoError(t, err)
	shortfall, err := m.GetRetentionShortfall()
	require.NoError(t, err)
	require.Nil(t, shortfall, "the case the shortfall record misses")

	since, _, err = m.ActivityCompleteSince()
	require.NoError(t, err)
	assert.True(t, since.Equal(now.Add(-9*time.Minute)), "11 of 20 rows removed, the newest of them 9 minutes old: got %s", now.Sub(since))
}

func TestActivityCompleteSince_ExistingLogIsUnknownBeforeTheMark(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()
	now := time.Now().UTC()
	saveSessionless(t, m, 2, now.Add(-time.Hour))
	_, err := m.RunActivityRetention(RetentionPolicy{Now: now})
	require.NoError(t, err)
	since, known, err := m.ActivityCompleteSince()
	require.NoError(t, err)
	assert.True(t, known)
	assert.True(t, since.Equal(now))
}

func TestStreamActivities_StartTimeBoundIsInclusive(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()
	now := time.Now().UTC()
	saveSessionless(t, m, 10, now)
	n := 0
	for range m.StreamActivities(context.Background(), ActivityFilter{StartTime: now.Add(-3 * time.Minute)}) {
		n++
	}
	assert.Equal(t, 4, n)
}
