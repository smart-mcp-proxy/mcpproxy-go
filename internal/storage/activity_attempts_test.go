package storage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

// The Tool calls view lists one row per call attempt (Attempts filter): a call
// a profile, token or policy refused is a blocking policy_decision with no
// tool_call row, and it must be listed beside the calls that ran. A decision
// that is not the counted row of its attempt (an allow verdict, a companion of
// a tool_call row) and every non-call row stay out.
func TestActivityFilter_Attempts_SelectsOneRowPerAttempt(t *testing.T) {
	ran := &ActivityRecord{Type: ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: ActivityStatusSuccess}
	failed := &ActivityRecord{Type: ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: ActivityStatusError}
	builtin := &ActivityRecord{Type: ActivityTypeInternalToolCall, ToolName: "retrieve_tools", Status: ActivityStatusSuccess}
	mirror := &ActivityRecord{Type: ActivityTypeInternalToolCall, ToolName: "call_tool_read", Status: ActivityStatusSuccess}
	refused := &ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: ActivityStatusBlocked}
	refusedOldSpelling := &ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: "block"}
	companion := &ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: ActivityStatusBlocked, Companion: true}
	allowed := &ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: "allow"}
	preflight := &ActivityRecord{Type: ActivityTypePreflight, Status: ActivityStatusSuccess}
	scan := &ActivityRecord{Type: ActivityTypeSecurityScan, ServerName: "everything", Status: ActivityStatusSuccess}

	f := DefaultActivityFilter()
	f.Attempts = true

	assert.True(t, f.Matches(ran))
	assert.True(t, f.Matches(failed))
	assert.True(t, f.Matches(builtin))
	assert.True(t, f.Matches(refused), "a refused attempt is the only row of its attempt")
	assert.True(t, f.Matches(refusedOldSpelling))
	assert.False(t, f.Matches(mirror), "call_tool_* mirrors stay hidden by default")
	assert.False(t, f.Matches(companion), "a companion decision duplicates its tool_call row")
	assert.False(t, f.Matches(allowed), "an allow verdict is not an attempt")
	assert.False(t, f.Matches(preflight))
	assert.False(t, f.Matches(scan))

	// With the attempts selection and a status, the status narrows the attempts.
	f.Status = ActivityStatusBlocked
	assert.True(t, f.Matches(refused))
	assert.False(t, f.Matches(companion))
	assert.False(t, f.Matches(ran))

	// Explicit types AND the attempts selection.
	g := DefaultActivityFilter()
	g.Attempts = true
	g.Types = []string{string(ActivityTypeToolCall)}
	assert.True(t, g.Matches(ran))
	assert.False(t, g.Matches(refused))
}

// The list, its total and the stream agree: one row per attempt, in time order.
func TestListActivities_Attempts_IncludesRefusedAttempts(t *testing.T) {
	mgr := newActivityTestManager(t)
	base := time.Now().Add(-time.Hour)
	save := func(r *ActivityRecord, offset int) {
		r.Timestamp = base.Add(time.Duration(offset) * time.Second)
		require.NoError(t, mgr.SaveActivity(r))
	}
	save(&ActivityRecord{Type: ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: ActivityStatusSuccess, RequestID: "r1"}, 1)
	save(&ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: ActivityStatusBlocked, RequestID: "r2"}, 2)
	save(&ActivityRecord{Type: ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: ActivityStatusError, RequestID: "r3"}, 3)
	save(&ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: ActivityStatusBlocked, RequestID: "r3", Companion: true}, 4)
	save(&ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: "allow", RequestID: "r5"}, 5)
	save(&ActivityRecord{Type: ActivityTypePreflight, Status: ActivityStatusSuccess}, 6)

	f := DefaultActivityFilter()
	f.Attempts = true
	rows, total, err := mgr.ListActivities(f)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	require.Len(t, rows, 3)
	assert.Equal(t, "r3", rows[0].RequestID)
	assert.Equal(t, ActivityTypeToolCall, rows[0].Type)
	assert.Equal(t, "r2", rows[1].RequestID)
	assert.Equal(t, ActivityTypePolicyDecision, rows[1].Type)
	assert.Equal(t, "r1", rows[2].RequestID)

	var streamed []string
	for r := range mgr.StreamActivities(context.Background(), f) {
		streamed = append(streamed, r.RequestID)
	}
	assert.Equal(t, []string{"r3", "r2", "r1"}, streamed)
}

// A blocking decision written before Spec 124 carries no Companion mark; the
// work-session backfill paired it with its tool_call row and indexed it as not
// counted. The attempts selection reads that verdict, so the legacy pair is one
// row too.
func TestListActivities_Attempts_LegacyCompanionFromIndex(t *testing.T) {
	mgr := newActivityTestManager(t)
	base := time.Now().Add(-time.Hour)
	call := &ActivityRecord{Type: ActivityTypeToolCall, ServerName: "everything", ToolName: "echo", Status: ActivityStatusError, RequestID: "r1", WorkSessionID: "ws-1", Timestamp: base}
	decision := &ActivityRecord{Type: ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo", Status: ActivityStatusBlocked, RequestID: "r1", WorkSessionID: "ws-1", Timestamp: base.Add(time.Second)}
	require.NoError(t, mgr.SaveActivity(call))
	require.NoError(t, mgr.SaveActivity(decision))

	// Rewrite the decision's index entry the way the backfill writes a
	// legacy companion: present, not counted.
	require.NoError(t, mgr.db.db.Update(func(tx *bbolt.Tx) error {
		acts := tx.Bucket([]byte(ActivityRecordsBucket))
		rows := tx.Bucket([]byte(WorkSessionRowsBucket))
		c := acts.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var r ActivityRecord
			require.NoError(t, r.UnmarshalBinary(v))
			if r.Type != ActivityTypePolicyDecision {
				continue
			}
			ik := workSessionRowKey(r.WorkSessionID, k)
			flags, server := parseIndexValue(rows.Get(ik))
			require.NotZero(t, flags&rowFlagCounted, "fixture: the decision starts counted")
			if err := rows.Put(ik, indexValue(flags&^(rowFlagCounted|rowFlagFailed|rowFlagBlock), server)); err != nil {
				return err
			}
		}
		return nil
	}))

	f := DefaultActivityFilter()
	f.Attempts = true
	rows, total, err := mgr.ListActivities(f)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, rows, 1)
	assert.Equal(t, ActivityTypeToolCall, rows[0].Type)

	var n int
	for range mgr.StreamActivities(context.Background(), f) {
		n++
	}
	assert.Equal(t, 1, n)
}

// The summary streams all rows and the tenant view filters a regular list
// client-side. Both need the backfill's verdict even without Attempts set.
func TestActivityReads_LegacyCompanionFromBackfill(t *testing.T) {
	mgr := newActivityTestManager(t)
	putRawActivity(t, mgr, wsRow("ws-old", 0, func(r *ActivityRecord) {
		r.RequestID, r.Status = "paired", ActivityStatusError
	}))
	decision := wsRow("ws-old", time.Second, func(r *ActivityRecord) {
		r.RequestID, r.Type, r.Status = "paired", ActivityTypePolicyDecision, ActivityStatusBlocked
	})
	putRawActivity(t, mgr, decision)
	putRawActivity(t, mgr, wsRow("ws-old", 2*time.Second, func(r *ActivityRecord) {
		r.RequestID, r.Type, r.Status = "refused", ActivityTypePolicyDecision, ActivityStatusBlocked
	}))
	putRawActivity(t, mgr, wsRow("ws-old", 3*time.Second, func(r *ActivityRecord) {
		r.Type, r.Status = ActivityTypePolicyDecision, "allow"
	}))
	_, err := mgr.BackfillWorkSessions(nil)
	require.NoError(t, err)

	f := DefaultActivityFilter()
	rows, _, err := mgr.ListActivities(f)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	for _, row := range rows {
		assert.Equal(t, row.ID == decision.ID, row.Companion, "row %s", row.ID)
	}

	var calls int
	for row := range mgr.StreamActivities(context.Background(), f) {
		if counted, _ := CountsAsCall(row); counted {
			calls++
		}
	}
	assert.Equal(t, 2, calls, "one call and one standalone refusal")

	got, err := mgr.GetActivity(decision.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.True(t, got.Companion)
}

// A companion decision is not a call of its own: its tool_call row is.
func TestCountsAsCall_CompanionDecisionIsNotACall(t *testing.T) {
	counted, _ := CountsAsCall(&ActivityRecord{Type: ActivityTypePolicyDecision, ToolName: "echo", Status: ActivityStatusBlocked, Companion: true})
	assert.False(t, counted)
	counted, isErr := CountsAsCall(&ActivityRecord{Type: ActivityTypePolicyDecision, ToolName: "echo", Status: ActivityStatusBlocked})
	assert.True(t, counted)
	assert.True(t, isErr)
}
