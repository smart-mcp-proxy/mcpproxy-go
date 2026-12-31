package storage

import (
	"bytes"
	"fmt"
	"time"

	"go.etcd.io/bbolt"
)

// Retention keeps a mark of how far into the log it has removed rows, so a
// reader that counts a time window can say whether the window is whole
// (#2435). The shortfall record cannot answer that: it covers work sessions,
// and a row outside every session is removed without one.
const (
	// activityRemovedThroughKey holds the key time (20 digits) of the newest
	// row retention removed.
	activityRemovedThroughKey = "activity_removed_through"
	// activityRemovalTrackedKey holds the time the mark started. A removal
	// before it is unknown, but it took only rows older than this. All zeros
	// when the log was empty then.
	activityRemovalTrackedKey = "activity_removal_tracked_since"

	activityKeyTimeLen = 20
)

func activityKeyTimeBytes(t time.Time) []byte {
	return []byte(fmt.Sprintf("%020d", t.UnixNano()))
}

// startRemovalTracking begins the mark, once per database.
func (m *Manager) startRemovalTracking(now time.Time) error {
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists([]byte(MetaBucket))
		if err != nil {
			return err
		}
		if meta.Get([]byte(activityRemovalTrackedKey)) != nil {
			return nil
		}
		since := activityKeyTimeBytes(now)
		empty := true
		if acts := tx.Bucket([]byte(ActivityRecordsBucket)); acts != nil {
			k, _ := acts.Cursor().First()
			empty = k == nil
		}
		if empty {
			since = bytes.Repeat([]byte("0"), activityKeyTimeLen)
		}
		return meta.Put([]byte(activityRemovalTrackedKey), since)
	})
}

// noteActivityRemovedTx moves the mark to a removed row's key time.
func noteActivityRemovedTx(tx *bbolt.Tx, key []byte) error {
	if len(key) < activityKeyTimeLen {
		return nil
	}
	meta, err := tx.CreateBucketIfNotExists([]byte(MetaBucket))
	if err != nil {
		return err
	}
	at := key[:activityKeyTimeLen]
	if bytes.Compare(at, meta.Get([]byte(activityRemovedThroughKey))) <= 0 {
		return nil
	}
	return meta.Put([]byte(activityRemovedThroughKey), append([]byte(nil), at...))
}

// ActivityCompleteSince returns the time after which retention has removed no
// activity row; zero when it never removed one. known is false until the first
// retention pass has started the mark.
func (m *Manager) ActivityCompleteSince() (since time.Time, known bool, err error) {
	err = m.db.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		tracked := meta.Get([]byte(activityRemovalTrackedKey))
		if tracked == nil {
			return nil
		}
		known = true
		newest := tracked
		if removed := meta.Get([]byte(activityRemovedThroughKey)); bytes.Compare(removed, newest) > 0 {
			newest = removed
		}
		if len(bytes.Trim(newest, "0")) > 0 {
			since = activityKeyTime(newest)
		}
		return nil
	})
	return since, known, err
}
