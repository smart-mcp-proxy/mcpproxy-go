package storage

import (
	"bytes"
	"time"

	"go.etcd.io/bbolt"
)

// SkillsAnnouncedBucket records, per server name, that a session of the
// server announced the skills extension (Spec 139 FR-017). It is written on
// every such handshake whether or not skills are switched on, and is part of
// the server's purge set: only removing the server clears it.
const SkillsAnnouncedBucket = "skills_announced"

// MarkSkillsAnnounced records that the server announced skills.
func (b *BoltDB) MarkSkillsAnnounced(serverName string) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bk, err := tx.CreateBucketIfNotExists([]byte(SkillsAnnouncedBucket))
		if err != nil {
			return err
		}
		if bk.Get([]byte(serverName)) != nil {
			return nil
		}
		return bk.Put([]byte(serverName), []byte(time.Now().UTC().Format(time.RFC3339Nano)))
	})
}

// HasSkillHistory reports whether the server ever announced skills or has
// any skill record stored. It stops at the first record it finds.
func (b *BoltDB) HasSkillHistory(serverName string) (bool, error) {
	found := false
	err := b.db.View(func(tx *bbolt.Tx) error {
		if bk := tx.Bucket([]byte(SkillsAnnouncedBucket)); bk != nil && bk.Get([]byte(serverName)) != nil {
			found = true
			return nil
		}
		bk := tx.Bucket([]byte(SkillApprovalBucket))
		if bk == nil {
			return nil
		}
		prefix := []byte(serverName + ":")
		c := bk.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			if skillRecordBelongsTo(k, v, serverName) {
				found = true
				return nil
			}
		}
		return nil
	})
	return found, err
}

// MarkSkillsAnnounced records that the server announced skills.
func (m *Manager) MarkSkillsAnnounced(serverName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.MarkSkillsAnnounced(serverName)
}

// HasSkillHistory reports whether the server ever announced skills or has
// any skill record stored.
func (m *Manager) HasSkillHistory(serverName string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.db.HasSkillHistory(serverName)
}
