package storage

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"strconv"
	"time"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 116: the storage side of Runtime.Commit. The live configuration is the
// only source of server membership and fields; the upstreams bucket is its
// projection, written by the commit in ONE bbolt transaction together with the
// per-row generation stamps and the commit generation.

const (
	// ConfigCommitGenerationKey (meta bucket) holds the generation G of the
	// last config commit, as a decimal string.
	ConfigCommitGenerationKey = "config_commit_generation"
	// QuarantineEnabledMetaKey (meta bucket) holds the global
	// quarantine_enabled value of the last commit ("true"/"false"), so
	// approval decisions resolve their policy from storage (Spec 116 D16).
	QuarantineEnabledMetaKey = "quarantine_enabled"
)

// ErrInvariant marks a commit batch that violates a Spec 116 invariant. It
// indicates a bug in the caller, never a user error.
var ErrInvariant = stderrors.New("config commit invariant violated")

// ServerSave is one row write. Stamp is the ServerGen that the commit's
// Prepare computed for this name. Storage writes it verbatim and never derives
// a stamp from the batch generation or from the row it replaces (review R9.3).
type ServerSave struct {
	Config *config.ServerConfig
	Stamp  commitview.ServerGen
}

// ServerCommitBatch is everything one commit writes to the upstreams bucket.
type ServerCommitBatch struct {
	// Generation is G; it is written to meta.config_commit_generation only.
	Generation int64
	// Saves are the rows the commit creates, changes or repairs.
	Saves []ServerSave
	// Removes are names whose row and whole purge set (purge.go, Spec 116
	// PR2) are deleted in this transaction.
	Removes []string
	// Replaces are names removed and re-created in this commit (review
	// R8.2): the old row and its whole purge set are deleted before the new
	// row is saved.
	Replaces []string
	// QuarantineEnabled, when non-nil, is written to
	// meta.quarantine_enabled in the same transaction (D16).
	QuarantineEnabled *bool
	// OAuthClears are names whose cached OAuth state (tokens and DCR client
	// credentials, the ClearOAuthState key set) is deleted in this
	// transaction because their OAuth configuration changed (data-model §1,
	// review round 3): the new OAuth config and the removal of the old
	// credentials commit or roll back together.
	OAuthClears []string
	// RowOnlyRemoves limits Removes to the row and its tool-call history,
	// keeping the rest of the purge set. The startup commits set it when the
	// configuration they load lists no server at all: the same guard as the
	// boot-time orphan GC (a config that came up empty must not wipe every
	// approval and credential). Replaces always purge.
	RowOnlyRemoves bool
	// Renames maps a removed name to the saved name it was renamed to: the
	// old name's trust and credential state moves to the new name in this
	// transaction instead of being purged (server_rename.go). The old name
	// must be in Removes, the new one saved and neither replaced.
	Renames map[string]string
	// TitleApprovals are tool titles a review-bound server approval approves
	// with this commit (Spec 137 FR-012).
	TitleApprovals []ToolTitleApproval
}

// ToolTitleApproval approves a tool's two live titles. Title and
// AnnotationsTitle are the live values the reviewed fingerprint covered; a
// record that no longer holds both aborts the commit. An empty or invalid
// live value approves nothing for that field.
type ToolTitleApproval struct {
	ServerName       string
	ToolName         string
	Title            string
	AnnotationsTitle string
}

// approveToolTitlesTx writes only the title fields of each named record.
func approveToolTitlesTx(tx *bbolt.Tx, approvals []ToolTitleApproval) error {
	if len(approvals) == 0 {
		return nil
	}
	bucket := tx.Bucket([]byte(ToolApprovalBucket))
	if bucket == nil {
		return ErrToolApprovalNotFound
	}
	for _, a := range approvals {
		key := []byte(ToolApprovalKey(a.ServerName, a.ToolName))
		data := bucket.Get(key)
		if data == nil {
			return fmt.Errorf("approve titles of %s: %w", key, ErrToolApprovalNotFound)
		}
		rec := &ToolApprovalRecord{}
		if err := rec.UnmarshalBinary(data); err != nil {
			return fmt.Errorf("approve titles of %s: %w", key, err)
		}
		if rec.CurrentTitle != a.Title || rec.CurrentAnnotationsTitle != a.AnnotationsTitle {
			return fmt.Errorf("%w: the titles of %s changed inside the approval", ErrInvariant, key)
		}
		if rec.CurrentTitleInvalid == nil && rec.CurrentTitle != "" {
			rec.ApprovedTitle, rec.TitleHeldEvidence = rec.CurrentTitle, nil
		}
		if rec.CurrentAnnotationsTitleInvalid == nil && rec.CurrentAnnotationsTitle != "" {
			rec.ApprovedAnnotationsTitle, rec.AnnotationsTitleHeldEvidence = rec.CurrentAnnotationsTitle, nil
		}
		out, err := rec.MarshalBinary()
		if err != nil {
			return err
		}
		if err := bucket.Put(key, out); err != nil {
			return err
		}
	}
	return nil
}

// StoredServer is one upstreams row as a config entry plus its stamp.
type StoredServer struct {
	Config *config.ServerConfig
	Stamp  commitview.ServerGen
}

// ApplyServerCommit is ApplyServerCommitWithReport without the purge report.
func (m *Manager) ApplyServerCommit(b *ServerCommitBatch) error {
	_, err := m.ApplyServerCommitWithReport(b)
	return err
}

// ApplyServerCommitWithReport writes one commit's batch in a single bbolt
// Update transaction: the purges of Removes and Replaces first, then the OAuth
// clears, then the saves with their stamps, then the meta keys. Any invariant
// violation or write error aborts the whole transaction and nothing changes.
// It returns one PurgeReport per removed or replaced name.
func (m *Manager) ApplyServerCommitWithReport(b *ServerCommitBatch) (map[string]PurgeReport, error) {
	if b == nil {
		return nil, fmt.Errorf("%w: nil batch", ErrInvariant)
	}
	if b.Generation <= 0 {
		return nil, fmt.Errorf("%w: generation %d", ErrInvariant, b.Generation)
	}
	deleted := make(map[string]bool, len(b.Removes)+len(b.Replaces))
	replaced := make(map[string]bool, len(b.Replaces))
	for _, n := range b.Replaces {
		replaced[n] = true
		deleted[n] = true
	}
	for _, n := range b.Removes {
		if replaced[n] {
			return nil, fmt.Errorf("%w: %q is both removed and replaced", ErrInvariant, n)
		}
		deleted[n] = true
	}
	saved := make(map[string]bool, len(b.Saves))
	for _, s := range b.Saves {
		if s.Config == nil || s.Config.Name == "" {
			return nil, fmt.Errorf("%w: save without a server name", ErrInvariant)
		}
		name := s.Config.Name
		if saved[name] {
			return nil, fmt.Errorf("%w: %q is saved twice", ErrInvariant, name)
		}
		saved[name] = true
		if deleted[name] && !replaced[name] {
			return nil, fmt.Errorf("%w: %q is both removed and saved", ErrInvariant, name)
		}
		if s.Stamp.Gen <= 0 || s.Stamp.Incarnation <= 0 {
			return nil, fmt.Errorf("%w: %q has a zero stamp %+v", ErrInvariant, name, s.Stamp)
		}
		if s.Stamp.Gen > b.Generation || s.Stamp.Incarnation > b.Generation || s.Stamp.OAuthEpoch > b.Generation || s.Stamp.OAuthEpoch < 0 {
			return nil, fmt.Errorf("%w: %q stamp %+v is above the commit generation %d", ErrInvariant, name, s.Stamp, b.Generation)
		}
	}
	for n := range replaced {
		if !saved[n] {
			return nil, fmt.Errorf("%w: replaced %q has no new row", ErrInvariant, n)
		}
	}
	for _, n := range b.OAuthClears {
		if !saved[n] {
			return nil, fmt.Errorf("%w: OAuth clear for %q without a row save", ErrInvariant, n)
		}
	}
	renameSaves := make(map[string]ServerSave, len(b.Renames))
	renameTargets := make(map[string]bool, len(b.Renames))
	for from, to := range b.Renames {
		if !deleted[from] || replaced[from] || b.RowOnlyRemoves {
			return nil, fmt.Errorf("%w: renamed %q is not a plain removal", ErrInvariant, from)
		}
		if !saved[to] || replaced[to] || deleted[to] || renameTargets[to] {
			return nil, fmt.Errorf("%w: rename target %q is not a plain new row", ErrInvariant, to)
		}
		renameTargets[to] = true
		for _, s := range b.Saves {
			if s.Config.Name == to {
				renameSaves[from] = s
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var reports map[string]PurgeReport
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(UpstreamsBucket))
		if bucket == nil {
			return fmt.Errorf("upstreams bucket not found")
		}
		// Spec 116 PR2: a removed or replaced name loses its whole purge set
		// in this transaction, so a removal never commits without its purge
		// and a re-add (in this commit or later) inherits nothing.
		reports = make(map[string]PurgeReport, len(deleted))
		for _, name := range sortedPurgeNames(b) {
			if b.RowOnlyRemoves && !replaced[name] {
				if err := bucket.Delete([]byte(name)); err != nil {
					return err
				}
				if err := deleteToolCallHistoryForNameTx(tx, name); err != nil {
					return fmt.Errorf("delete tool call history for %s: %w", name, err)
				}
				continue
			}
			if to, ok := b.Renames[name]; ok {
				if bucket.Get([]byte(to)) != nil {
					return fmt.Errorf("rename %s: a row is already stored under %q: %w", name, to, ErrRenameTargetReferenced)
				}
				s := renameSaves[name]
				rep, err := renameServerTx(tx, m.db.oauthKey, name, to, s.Config, s.Stamp)
				if err != nil {
					return fmt.Errorf("rename %s to %s: %w", name, to, err)
				}
				reports[name] = rep
				continue
			}
			rep, err := purgeServerTx(tx, name)
			if err != nil {
				return fmt.Errorf("purge %s: %w", name, err)
			}
			reports[name] = rep
		}
		// Before the saves, so any later failure in this transaction rolls
		// the clear back together with the rows.
		if len(b.OAuthClears) > 0 {
			if tokens := tx.Bucket([]byte(OAuthTokenBucket)); tokens != nil {
				for _, name := range b.OAuthClears {
					if _, err := clearOAuthStateTx(tokens, name); err != nil {
						return fmt.Errorf("clear OAuth state for %s: %w", name, err)
					}
				}
			}
		}
		for _, s := range b.Saves {
			record := upstreamRecordFromConfig(s.Config)
			record.Updated = now
			record.Generation = s.Stamp.Gen
			record.Incarnation = s.Stamp.Incarnation
			record.OAuthEpoch = s.Stamp.OAuthEpoch
			if !replaced[record.ID] {
				// The SaveUpstreamKeepingQuarantine invariant. The commit's
				// admission step has already put the kept value into the
				// config, so a refusal here is a bug, not a policy decision.
				if prevData := bucket.Get([]byte(record.ID)); prevData != nil && !record.Quarantined && !s.Config.QuarantineExplicitlySet() {
					prev := &UpstreamRecord{}
					if prev.UnmarshalBinary(prevData) == nil && prev.Quarantined {
						return fmt.Errorf("%w: %q would lower a recorded quarantine without an explicit decision", ErrInvariant, record.ID)
					}
				}
			}
			data, err := record.MarshalBinary()
			if err != nil {
				return err
			}
			if err := bucket.Put([]byte(record.ID), data); err != nil {
				return err
			}
		}
		if err := approveToolTitlesTx(tx, b.TitleApprovals); err != nil {
			return err
		}
		meta, err := tx.CreateBucketIfNotExists([]byte(MetaBucket))
		if err != nil {
			return err
		}
		if err := meta.Put([]byte(ConfigCommitGenerationKey), []byte(strconv.FormatInt(b.Generation, 10))); err != nil {
			return err
		}
		if b.QuarantineEnabled != nil {
			if err := meta.Put([]byte(QuarantineEnabledMetaKey), []byte(strconv.FormatBool(*b.QuarantineEnabled))); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return reports, nil
}

// ListStoredServers returns every upstreams row with its stamp, keyed by name.
func (m *Manager) ListStoredServers() (map[string]*StoredServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	records, err := m.db.ListUpstreams()
	if err != nil {
		return nil, err
	}
	out := make(map[string]*StoredServer, len(records))
	for _, rec := range records {
		out[rec.Name] = &StoredServer{
			Config: serverConfigFromRecord(rec),
			Stamp:  commitview.ServerGen{Gen: rec.Generation, Incarnation: rec.Incarnation, OAuthEpoch: rec.OAuthEpoch},
		}
	}
	return out, nil
}

// GetStoredServer returns one row with its stamp, or ErrUpstreamNotFound.
func (m *Manager) GetStoredServer(name string) (*StoredServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, err := m.db.GetUpstream(name)
	if err != nil {
		return nil, err
	}
	return &StoredServer{
		Config: serverConfigFromRecord(rec),
		Stamp:  commitview.ServerGen{Gen: rec.Generation, Incarnation: rec.Incarnation, OAuthEpoch: rec.OAuthEpoch},
	}, nil
}

// ConfigCommitState reports the generation to seed the config service with
// (the larger of meta.config_commit_generation and every row's Generation)
// and whether a Spec 116 commit has ever written this database.
func (m *Manager) ConfigCommitState() (seed int64, committed bool, err error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	err = m.db.db.View(func(tx *bbolt.Tx) error {
		if meta := tx.Bucket([]byte(MetaBucket)); meta != nil {
			if v := meta.Get([]byte(ConfigCommitGenerationKey)); v != nil {
				n, perr := strconv.ParseInt(string(v), 10, 64)
				if perr != nil {
					return fmt.Errorf("decode %s: %w", ConfigCommitGenerationKey, perr)
				}
				seed, committed = n, true
			}
		}
		if bucket := tx.Bucket([]byte(UpstreamsBucket)); bucket != nil {
			return bucket.ForEach(func(_, v []byte) error {
				rec := &UpstreamRecord{}
				if rec.UnmarshalBinary(v) == nil && rec.Generation > seed {
					seed = rec.Generation
				}
				return nil
			})
		}
		return nil
	})
	return seed, committed, err
}

// ConfigCommitted reports whether a Spec 116 config commit has written this
// database (meta.config_commit_generation is present). One key read; callers
// on hot paths use it instead of ConfigCommitState.
func (m *Manager) ConfigCommitted() (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	committed := false
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		if meta := tx.Bucket([]byte(MetaBucket)); meta != nil {
			committed = meta.Get([]byte(ConfigCommitGenerationKey)) != nil
		}
		return nil
	})
	return committed, err
}

// StoredQuarantineEnabled returns meta.quarantine_enabled. ok is false when no
// commit has recorded it.
func (m *Manager) StoredQuarantineEnabled() (enabled, ok bool, err error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	err = m.db.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		v := meta.Get([]byte(QuarantineEnabledMetaKey))
		if v == nil {
			return nil
		}
		b, perr := strconv.ParseBool(string(v))
		if perr != nil {
			return perr
		}
		enabled, ok = b, true
		return nil
	})
	return enabled, ok, err
}

// ServerRowMatches reports whether a stored row describes the same projection
// of a server as cfg: the persisted fields compared, Created and Updated and
// the stamps ignored. Config-only fields (Shared, AuthBroker, the explicit
// quarantine bit) are not part of the projection.
func ServerRowMatches(cfg, stored *config.ServerConfig) bool {
	if cfg == nil || stored == nil {
		return cfg == stored
	}
	a := upstreamRecordFromConfig(cfg)
	b := upstreamRecordFromConfig(stored)
	for _, r := range []*UpstreamRecord{a, b} {
		r.Created = time.Time{}
		r.Updated = time.Time{}
	}
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}
