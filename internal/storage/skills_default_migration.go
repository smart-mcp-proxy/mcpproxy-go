package storage

import (
	"encoding/json"
	"fmt"
	"time"

	"go.etcd.io/bbolt"
)

// SkillsDefaultMigrationDoneKey holds the SkillsDefaultMigrationState marker
// in MetaBucket: the one-time startup step that turned enable_skills on for an
// install whose config held the "enable_skills": false that v0.74 and v0.75
// wrote on every save has run (or found nothing to change).
const SkillsDefaultMigrationDoneKey = "skills_default_migration_done"

// SkillsDefaultMigrationState records that the one-time skills default
// migration ran on this installation. Absence means it never ran here.
type SkillsDefaultMigrationState struct {
	// DoneAt is when it ran.
	DoneAt time.Time `json:"done_at"`
	// TurnedOn is true when it changed enable_skills from false to true.
	TurnedOn bool `json:"turned_on"`
}

// SaveSkillsDefaultMigrationState persists the marker. Installation-wide; no
// server purge touches it.
func (m *Manager) SaveSkillsDefaultMigrationState(state SkillsDefaultMigrationState) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.db.db.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(MetaBucket))
		if err != nil {
			return fmt.Errorf("failed to create meta bucket: %w", err)
		}
		data, err := json.Marshal(state)
		if err != nil {
			return fmt.Errorf("failed to marshal skills default migration state: %w", err)
		}
		return bucket.Put([]byte(SkillsDefaultMigrationDoneKey), data)
	})
}

// LoadSkillsDefaultMigrationState returns the marker, or (nil, nil) when the
// migration never ran here. A value that cannot be decoded is an error.
func (m *Manager) LoadSkillsDefaultMigrationState() (*SkillsDefaultMigrationState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var state *SkillsDefaultMigrationState
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(MetaBucket))
		if bucket == nil {
			return nil
		}
		data := bucket.Get([]byte(SkillsDefaultMigrationDoneKey))
		if data == nil {
			return nil
		}
		parsed := &SkillsDefaultMigrationState{}
		if err := json.Unmarshal(data, parsed); err != nil {
			return fmt.Errorf("failed to decode skills default migration state: %w", err)
		}
		state = parsed
		return nil
	})
	return state, err
}
