package storage

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

// callToolMirror is the call_tool_* row the variant handler writes right after
// the tool_call row of the same dispatch (same request id, same work session).
func callToolMirror(ws string, offset time.Duration, variant string, mutate func(*ActivityRecord)) *ActivityRecord {
	return wsRow(ws, offset, func(r *ActivityRecord) {
		r.Type, r.ToolName = ActivityTypeInternalToolCall, variant
		r.Metadata = map[string]interface{}{"target_server": "github", "target_tool": "list_issues", "tool_variant": variant}
		if mutate != nil {
			mutate(r)
		}
	})
}

func TestIsCallToolMirror(t *testing.T) {
	assert.True(t, IsCallToolMirror(callToolMirror("ws", 0, "call_tool_read", nil)))
	assert.True(t, IsCallToolMirror(callToolMirror("ws", 0, "call_tool_destructive", nil)))
	assert.False(t, IsCallToolMirror(wsRow("ws", 0, nil)), "the upstream tool_call row is the call itself")
	assert.False(t, IsCallToolMirror(wsRow("ws", 0, func(r *ActivityRecord) {
		r.Type, r.ServerName, r.ToolName = ActivityTypeInternalToolCall, "", "retrieve_tools"
	})), "every other built-in is a row of its own")
	assert.False(t, IsCallToolMirror(wsRow("ws", 0, func(r *ActivityRecord) { r.ToolName = "call_tool_read" })),
		"an upstream tool that happens to be named call_tool_read is not a mirror")
	assert.False(t, IsCallToolMirror(nil))
}

// A dispatch through call_tool_read writes two rows: the session counts one
// attempt, and the index marks the call_tool_* row as the mirror of the
// tool_call row, so the timeline can leave it out.
func TestWorkSessionIndex_CallToolMirrorIsMarkedAndNotCounted(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	// A successful call, a failed call, and a real built-in.
	require.NoError(t, m.SaveActivity(wsRow("ws-v", 0, func(r *ActivityRecord) { r.RequestID = "req-1" })))
	require.NoError(t, m.SaveActivity(callToolMirror("ws-v", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.RequestID = "req-1" })))
	require.NoError(t, m.SaveActivity(wsRow("ws-v", time.Second, func(r *ActivityRecord) {
		r.RequestID, r.Status, r.ErrorClass, r.ErrorMessage = "req-2", ActivityStatusError, "network", "transport closed"
	})))
	require.NoError(t, m.SaveActivity(callToolMirror("ws-v", time.Second+time.Millisecond, "call_tool_write", func(r *ActivityRecord) {
		r.RequestID, r.Status, r.ErrorClass, r.ErrorMessage = "req-2", ActivityStatusError, "network", "transport closed"
	})))
	require.NoError(t, m.SaveActivity(wsRow("ws-v", 2*time.Second, func(r *ActivityRecord) {
		r.Type, r.ServerName, r.ToolName, r.RequestID = ActivityTypeInternalToolCall, "", "retrieve_tools", "req-3"
	})))

	s, err := m.GetWorkSessionSummary("ws-v")
	require.NoError(t, err)
	gh := s.Servers["github"]
	require.NotNil(t, gh)
	assert.Equal(t, 2, gh.Attempts, "one attempt per dispatch, not per row")
	assert.Equal(t, 1, gh.Failures)
	assert.Zero(t, gh.Blocks)
	assert.Equal(t, 1, s.Servers[""].Attempts, "retrieve_tools is an attempt of its own")

	refs, err := m.WorkSessionRowRefs("ws-v")
	require.NoError(t, err)
	require.Len(t, refs, 5)
	mirrors := []bool{}
	for _, r := range refs {
		mirrors = append(mirrors, r.CallToolMirror)
	}
	assert.Equal(t, []bool{false, true, false, true, false}, mirrors)

	var walked []bool
	require.NoError(t, m.WalkWorkSessionTimeline("ws-v", nil, wsBase.Add(-time.Minute), wsBase.Add(time.Minute), func(r WorkSessionRowRef) bool {
		walked = append(walked, r.CallToolMirror)
		return true
	}))
	assert.Equal(t, mirrors, walked, "the timeline walk carries the same mark")

	var counted []bool
	require.NoError(t, m.WalkWorkSessionRefs("ws-v", func(r WorkSessionRowRef) bool {
		counted = append(counted, r.CallToolMirror)
		return true
	}))
	assert.Equal(t, mirrors, counted)
}

// Index entries written before the mark existed are marked once at start;
// nothing else in the entry or the summary changes.
func TestMarkCallToolMirrorEntries(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-old", 0, func(r *ActivityRecord) { r.RequestID = "req-1" })
	mirror := callToolMirror("ws-old", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.RequestID = "req-1" })
	builtin := wsRow("ws-old", time.Second, func(r *ActivityRecord) {
		r.Type, r.ServerName, r.ToolName = ActivityTypeInternalToolCall, "", "retrieve_tools"
	})
	indexUnderOldRule(t, m, call, AttemptRoleOf(call))
	indexUnderOldRule(t, m, mirror, AttemptRoleOf(mirror))
	indexUnderOldRule(t, m, builtin, AttemptRoleOf(builtin))
	clearMirrorMarks(t, m, "ws-old")

	before, err := m.GetWorkSessionSummary("ws-old")
	require.NoError(t, err)
	refs, err := m.WorkSessionRowRefs("ws-old")
	require.NoError(t, err)
	for _, r := range refs {
		require.False(t, r.CallToolMirror, "an entry of an older build carries no mark")
	}

	n, err := m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	refs, err = m.WorkSessionRowRefs("ws-old")
	require.NoError(t, err)
	require.Len(t, refs, 3)
	assert.False(t, refs[0].CallToolMirror)
	assert.True(t, refs[1].CallToolMirror)
	assert.False(t, refs[2].CallToolMirror)
	assert.True(t, refs[0].Counted, "the role bits are untouched")
	assert.False(t, refs[1].Counted)
	assert.True(t, refs[2].Counted)

	after, err := m.GetWorkSessionSummary("ws-old")
	require.NoError(t, err)
	assert.Equal(t, before, after, "the counts do not change")

	// A start with nothing new to look at pairs nothing.
	n, err = m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	assert.Zero(t, n)

	// An older version run after this one writes a call without the mark;
	// the next start marks it.
	laterCall := wsRow("ws-later", time.Minute, func(r *ActivityRecord) { r.RequestID = "req-2" })
	laterMirror := callToolMirror("ws-later", time.Minute+time.Millisecond, "call_tool_write", func(r *ActivityRecord) { r.RequestID = "req-2" })
	indexUnderOldRule(t, m, laterCall, AttemptRoleOf(laterCall))
	indexUnderOldRule(t, m, laterMirror, AttemptRoleOf(laterMirror))
	clearMirrorMarks(t, m, "ws-later")
	n, err = m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	refs, err = m.WorkSessionRowRefs("ws-later")
	require.NoError(t, err)
	require.Len(t, refs, 2)
	assert.False(t, refs[0].CallToolMirror)
	assert.True(t, refs[1].CallToolMirror)
}

// clearMirrorMarks makes a session's index entries look like an older build
// wrote them: no pairing bits, no link.
func clearMirrorMarks(t *testing.T, m *Manager, ws string) {
	t.Helper()
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(WorkSessionRowsBucket))
		prefix := workSessionRowPrefix(ws)
		type kv struct{ k, v []byte }
		var all []kv
		c := b.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			flags, server := parseIndexValue(v)
			all = append(all, kv{append([]byte(nil), k...), indexValue(flags&^(rowFlagCallToolMirror|rowFlagPairingChecked), server)})
		}
		links := tx.Bucket([]byte(WorkSessionMirrorLinksBucket))
		for _, e := range all {
			if err := b.Put(e.k, e.v); err != nil {
				return err
			}
			if links != nil {
				if err := links.Delete(e.k); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

// A mirror whose tool_call row was never stored (the event bus dropped it
// under load) is the only record of its call: it is not paired. One whose
// tool_call row retention removed is no longer paired either. Concurrent calls
// on one server are paired by request id.
func TestWorkSessionIndex_CallToolMirrorIsPairedByRequestID(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	callA := wsRow("ws-p", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-a", "req-a" })
	callB := wsRow("ws-p", time.Millisecond, func(r *ActivityRecord) { r.ID, r.RequestID = "call-b", "req-b" })
	mirrorA := callToolMirror("ws-p", 2*time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-a", "req-a" })
	mirrorB := callToolMirror("ws-p", 3*time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-b", "req-b" })
	lonely := callToolMirror("ws-p", time.Second, "call_tool_write", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-lonely", "req-dropped" })
	for _, r := range []*ActivityRecord{callA, callB, mirrorA, mirrorB, lonely} {
		require.NoError(t, m.SaveActivity(r))
	}
	mirrors := func() map[string]bool {
		refs, err := m.WorkSessionRowRefs("ws-p")
		require.NoError(t, err)
		out := map[string]bool{}
		for _, r := range refs {
			out[activityKeyID(r.ActivityKey)] = r.CallToolMirror
		}
		return out
	}
	assert.Equal(t, map[string]bool{"call-a": false, "call-b": false, "mirror-a": true, "mirror-b": true, "mirror-lonely": false}, mirrors())

	// Retention takes call A's row: mirror A is the record of call A now.
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		_, _, err := deleteRowTx(tx, newTxSummaries(tx), activityKey(callA.Timestamp, callA.ID), tx.Bucket([]byte(ActivityRecordsBucket)).Get(activityKey(callA.Timestamp, callA.ID)))
		return err
	}))
	assert.Equal(t, map[string]bool{"call-b": false, "mirror-a": false, "mirror-b": true, "mirror-lonely": false}, mirrors())
}

func activityKeyID(key []byte) string {
	if len(key) < 22 {
		return ""
	}
	return string(key[21:])
}

// The index value keeps the layout older versions read (flags, then the
// server); the link lives in its own bucket and goes with its entry.
func TestWorkSessionIndex_MirrorLinkKeepsTheIndexValueLayout(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-l", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-l", "req-l" })
	mirror := callToolMirror("ws-l", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-l", "req-l" })
	require.NoError(t, m.SaveActivity(call))
	require.NoError(t, m.SaveActivity(mirror))

	mk := workSessionRowKey("ws-l", activityKey(mirror.Timestamp, mirror.ID))
	require.NoError(t, m.db.db.View(func(tx *bbolt.Tx) error {
		v := tx.Bucket([]byte(WorkSessionRowsBucket)).Get(mk)
		assert.Equal(t, "github", string(v[1:]), "flags byte, then the server name and nothing else")
		assert.NotZero(t, v[0]&rowFlagCallToolMirror)
		assert.Equal(t, activityKey(call.Timestamp, call.ID), tx.Bucket([]byte(WorkSessionMirrorLinksBucket)).Get(mk))
		return nil
	}))

	// A link whose entry is gone is dropped at start.
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(WorkSessionRowsBucket)).Delete(mk)
	}))
	_, err := m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	require.NoError(t, m.db.db.View(func(tx *bbolt.Tx) error {
		assert.Nil(t, tx.Bucket([]byte(WorkSessionMirrorLinksBucket)).Get(mk))
		return nil
	}))
}

// A clock that stepped back between the two writes puts the mirror before its
// tool_call row; they are still paired.
func TestWorkSessionIndex_MirrorBeforeItsCallRowIsPaired(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	require.NoError(t, m.SaveActivity(wsRow("ws-c", time.Second, func(r *ActivityRecord) { r.ID, r.RequestID = "call-c", "req-c" })))
	require.NoError(t, m.SaveActivity(callToolMirror("ws-c", 0, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-c", "req-c" })))
	refs, err := m.WorkSessionRowRefs("ws-c")
	require.NoError(t, err)
	require.Len(t, refs, 2)
	assert.Equal(t, "mirror-c", activityKeyID(refs[0].ActivityKey))
	assert.True(t, refs[0].CallToolMirror)
}

// Retention removes a paired mirror's link with its entry.
func TestWorkSessionIndex_RetentionRemovesTheLink(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-r", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-r", "req-r" })
	mirror := callToolMirror("ws-r", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-r", "req-r" })
	require.NoError(t, m.SaveActivity(call))
	require.NoError(t, m.SaveActivity(mirror))
	key := activityKey(mirror.Timestamp, mirror.ID)
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		_, _, err := deleteRowTx(tx, newTxSummaries(tx), key, tx.Bucket([]byte(ActivityRecordsBucket)).Get(key))
		return err
	}))
	require.NoError(t, m.db.db.View(func(tx *bbolt.Tx) error {
		assert.Nil(t, tx.Bucket([]byte(WorkSessionMirrorLinksBucket)).Get(workSessionRowKey("ws-r", key)))
		return nil
	}))
}

// A mirror indexed before its tool_call row (the backfill indexes in key
// order, and a clock that stepped back puts the mirror first) is paired at
// the next start.
func TestMarkCallToolMirrorEntries_PairsAMirrorIndexedBeforeItsCall(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	require.NoError(t, m.SaveActivity(callToolMirror("ws-b", 0, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-b", "req-b" })))
	require.NoError(t, m.SaveActivity(wsRow("ws-b", time.Millisecond, func(r *ActivityRecord) { r.ID, r.RequestID = "call-b", "req-b" })))
	refs, err := m.WorkSessionRowRefs("ws-b")
	require.NoError(t, err)
	require.False(t, refs[0].CallToolMirror, "not paired yet")

	n, err := m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	refs, err = m.WorkSessionRowRefs("ws-b")
	require.NoError(t, err)
	assert.True(t, refs[0].CallToolMirror)
}

// Every retention path that drops an index entry drops its link with it:
// here an expired summary whose index entries go while the rows stay.
func TestRetention_ExpiredSummaryDropsMirrorLinks(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	require.NoError(t, m.SaveActivity(wsRow("ws-x", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-x", "req-x" })))
	require.NoError(t, m.SaveActivity(callToolMirror("ws-x", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-x", "req-x" })))
	links := func() int {
		n := 0
		require.NoError(t, m.db.db.View(func(tx *bbolt.Tx) error {
			return tx.Bucket([]byte(WorkSessionMirrorLinksBucket)).ForEach(func(_, _ []byte) error { n++; return nil })
		}))
		return n
	}
	require.Equal(t, 2, links(), "one link each way")
	_, err := m.MarkWorkSessionsEnded(wsBase.Add(time.Hour))
	require.NoError(t, err)

	_, err = m.RunActivityRetention(RetentionPolicy{Now: wsBase.Add(30 * 24 * time.Hour), SessionWindow: time.Hour})
	require.NoError(t, err)
	s, err := m.GetWorkSessionSummary("ws-x")
	require.NoError(t, err)
	require.Nil(t, s, "the summary expired")
	refs, err := m.WorkSessionRowRefs("ws-x")
	require.NoError(t, err)
	require.Empty(t, refs)
	assert.Zero(t, links())
}

// The timeline walk folds a paired mirror into its tool_call row. A tool_call
// row whose record an older version deleted (leaving the index entry) no
// longer hides its mirror: the mirror is then the only record of the call.
func TestWalkWorkSessionTimeline_FoldsTheMirrorIntoItsCall(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-f", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-f", "req-f" })
	mirror := callToolMirror("ws-f", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-f", "req-f" })
	require.NoError(t, m.SaveActivity(call))
	require.NoError(t, m.SaveActivity(mirror))

	type seen struct {
		id     string
		mirror bool
		folded string
	}
	walk := func() []seen {
		var out []seen
		require.NoError(t, m.WalkWorkSessionTimeline("ws-f", nil, wsBase.Add(-time.Minute), wsBase.Add(time.Minute), func(r WorkSessionRowRef) bool {
			out = append(out, seen{activityKeyID(r.ActivityKey), r.CallToolMirror, activityKeyID(r.FoldedMirror)})
			return true
		}))
		return out
	}
	assert.Equal(t, []seen{{"call-f", false, "mirror-f"}, {"mirror-f", true, ""}}, walk())

	// An older version's pruner deletes the tool_call record, not its entry.
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(ActivityRecordsBucket)).Delete(activityKey(call.Timestamp, call.ID))
	}))
	assert.Equal(t, []seen{{"call-f", false, "mirror-f"}, {"mirror-f", false, ""}}, walk())
}

// Removing the tool_call row removes both links of the pair: the mirror is
// unpaired and no dead link is left to count against the byte cap.
func TestWorkSessionIndex_RemovingTheCallRowRemovesBothLinks(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-d", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-d", "req-d" })
	mirror := callToolMirror("ws-d", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-d", "req-d" })
	require.NoError(t, m.SaveActivity(call))
	require.NoError(t, m.SaveActivity(mirror))
	key := activityKey(call.Timestamp, call.ID)
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		_, _, err := deleteRowTx(tx, newTxSummaries(tx), key, tx.Bucket([]byte(ActivityRecordsBucket)).Get(key))
		return err
	}))
	n := 0
	require.NoError(t, m.db.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(WorkSessionMirrorLinksBucket)).ForEach(func(_, _ []byte) error { n++; return nil })
	}))
	assert.Zero(t, n)
	refs, err := m.WorkSessionRowRefs("ws-d")
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.False(t, refs[0].CallToolMirror, "the mirror is the record of the call now")
}

// A clock correction of minutes between the two writes does not split a pair.
func TestWorkSessionIndex_PairsAcrossAClockStep(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	require.NoError(t, m.SaveActivity(wsRow("ws-k", 3*time.Minute, func(r *ActivityRecord) { r.ID, r.RequestID = "call-k", "req-k" })))
	require.NoError(t, m.SaveActivity(callToolMirror("ws-k", 0, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-k", "req-k" })))
	refs, err := m.WorkSessionRowRefs("ws-k")
	require.NoError(t, err)
	require.Len(t, refs, 2)
	assert.True(t, refs[0].CallToolMirror)
}

// A server name with a NUL byte is paired at start like any other.
func TestMarkCallToolMirrorEntries_PairsAnyServerName(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-n", 0, func(r *ActivityRecord) { r.ID, r.RequestID, r.ServerName = "call-n", "req-n", "odd\x00name" })
	mirror := callToolMirror("ws-n", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID, r.ServerName = "mirror-n", "req-n", "odd\x00name" })
	indexUnderOldRule(t, m, call, AttemptRoleOf(call))
	indexUnderOldRule(t, m, mirror, AttemptRoleOf(mirror))
	clearMirrorMarks(t, m, "ws-n")
	n, err := m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// A link whose other row an older version deleted (keeping its entry) is
// dropped at start, both ways.
func TestMarkCallToolMirrorEntries_DropsLinksToADeletedRow(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-o", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-o", "req-o" })
	require.NoError(t, m.SaveActivity(call))
	require.NoError(t, m.SaveActivity(callToolMirror("ws-o", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-o", "req-o" })))
	require.NoError(t, m.db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(ActivityRecordsBucket)).Delete(activityKey(call.Timestamp, call.ID))
	}))
	_, err := m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	n := 0
	require.NoError(t, m.db.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(WorkSessionMirrorLinksBucket)).ForEach(func(_, _ []byte) error { n++; return nil })
	}))
	assert.Zero(t, n)
}

// The start pass looks at maxMirrorPairLookback entries after an indexed
// mirror, not counting the mirror itself.
func TestMarkCallToolMirrorEntries_ForwardBoundExcludesTheMirror(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	mirror := callToolMirror("ws-fb", 0, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-fb", "req-fb" })
	indexUnderOldRule(t, m, mirror, AttemptRoleOf(mirror))
	for i := 0; i < maxMirrorPairLookback-1; i++ {
		other := wsRow("ws-fb", time.Duration(i+1)*time.Millisecond, func(r *ActivityRecord) {
			r.ID, r.RequestID, r.ServerName = fmt.Sprintf("other-%03d", i), fmt.Sprintf("req-o%03d", i), "linear"
		})
		indexUnderOldRule(t, m, other, AttemptRoleOf(other))
	}
	call := wsRow("ws-fb", time.Second, func(r *ActivityRecord) { r.ID, r.RequestID = "call-fb", "req-fb" })
	indexUnderOldRule(t, m, call, AttemptRoleOf(call))
	clearMirrorMarks(t, m, "ws-fb")

	n, err := m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// A closed stop channel ends the pass before it reads anything.
func TestMarkCallToolMirrorEntries_Stops(t *testing.T) {
	m, cleanup := setupTestStorageForActivity(t)
	defer cleanup()

	call := wsRow("ws-s", 0, func(r *ActivityRecord) { r.ID, r.RequestID = "call-s", "req-s" })
	mirror := callToolMirror("ws-s", time.Millisecond, "call_tool_read", func(r *ActivityRecord) { r.ID, r.RequestID = "mirror-s", "req-s" })
	indexUnderOldRule(t, m, call, AttemptRoleOf(call))
	indexUnderOldRule(t, m, mirror, AttemptRoleOf(mirror))
	clearMirrorMarks(t, m, "ws-s")
	stop := make(chan struct{})
	close(stop)
	n, err := m.MarkCallToolMirrorEntries(stop)
	require.NoError(t, err)
	assert.Zero(t, n)
	n, err = m.MarkCallToolMirrorEntries(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the next start does the work")
}
