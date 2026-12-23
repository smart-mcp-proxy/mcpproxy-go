package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 slice 2: the policy document is the source of truth for profiles
// and bindings (FR-025). The store holds the revision in force as one
// immutable PolicySnapshot behind an atomic pointer (research R8, "one
// snapshot, read once per request").

// Policy health states (contracts/rest-api.md, /status policy block).
const (
	PolicyStateOK           = "ok"
	PolicyStateInvalidFile  = "invalid_file"
	PolicyStateConflictFile = "conflict_file"
	PolicyStateMirrorEdited = "mirror_edited"
	PolicyStateNoPolicy     = "no_policy"
)

// Revision sources (FR-028).
const (
	PolicySourceFile       = "file"
	PolicySourceREST       = "rest"
	PolicySourceCLI        = "cli"
	PolicySourceMCP        = "mcp"
	PolicySourceUI         = "ui"
	PolicySourceMigration  = "migration"
	PolicySourceRollback   = "rollback"
	PolicySourceProposal   = "proposal"
	PolicySourceCredential = "credential" // slice 2: a binding written by a credential door, mirrored into the document
	PolicySourceConfig     = "config"     // slice 2: a config write that changed profiles (server rename, whole-config apply)
)

// ErrPolicyFileInvalid refuses a policy write while the file holds an
// unloaded invalid hand edit (the edit is never overwritten).
var ErrPolicyFileInvalid = errors.New("the policy file holds an invalid edit; fix or remove it before writing the policy")

// ErrPolicyConflict is a policy write whose base revision is not the head.
var ErrPolicyConflict = errors.New("policy revision conflict")

// ErrPolicyUnavailable is a policy write while the store cannot write.
var ErrPolicyUnavailable = errors.New("policy store unavailable")

// PolicySnapshot is the policy in force. It is immutable once published.
type PolicySnapshot struct {
	// Active is false when no revision exists (no policy file was ever
	// adopted): the Spec 108 config keys are in force, unchanged.
	Active bool
	// Refuse is set when the file is invalid and no revision is stored
	// (FR-027): scoped callers are refused, administrators connect.
	Refuse   bool
	Revision uint64
	Hash     string
	Document *policy.Document
	Compiled *policy.Compiled
	// Profiles and AnonymousProfile are the Spec 108 projection every
	// existing reader consumes.
	Profiles         []config.ProfileConfig
	AnonymousProfile string
	// Mirror is the legacy mirror written to mcp_config.json (FR-063).
	Mirror policy.MirrorResult
}

// PolicyHealth is the /status policy block.
type PolicyHealth struct {
	State    string `json:"state"`
	Revision uint64 `json:"revision"`
	Error    string `json:"error,omitempty"`
	Path     string `json:"path,omitempty"`
	// ConflictFile is the saved editor file of a conflict_file state.
	ConflictFile string `json:"conflict_file,omitempty"`
	// Notices are the undismissed one-time notices (administrators only; the
	// REST doors strip them for scoped callers).
	Notices []PolicyNotice `json:"notices,omitempty"`
}

// PolicyNotice is one one-time notice in the health block.
type PolicyNotice struct {
	ID       string    `json:"id"`
	Revision uint64    `json:"revision"`
	Backup   string    `json:"backup,omitempty"`
	At       time.Time `json:"at"`
}

// policyStore is the runtime's policy state. Writes are serialized by the
// binding-write lock (MutatePolicy); reads are lock-free.
type policyStore struct {
	sm     *storage.Manager
	path   string
	logger *zap.Logger

	snap atomic.Pointer[PolicySnapshot]

	mu      sync.Mutex
	health  PolicyHealth
	history map[uint64]*PolicySnapshot // recent snapshots by revision (request capture)
	order   []uint64
	// listeners run after every publish, in publish order (OnPolicyPublished).
	listeners []func(*PolicySnapshot)

	// fileHash is the raw hash of the file content the store last loaded or
	// wrote; rejectedHash that of the last edit it refused (invalid, or
	// refused by the guard), which keeps refusing writes until it changes.
	fileHash     string
	rejectedHash string

	// closedMirror, when set, is what the next config disk write puts in the
	// mirrored keys instead of the snapshot's mirror (research R8 step 4).
	closedMirror atomic.Pointer[policy.MirrorResult]

	// expected, when set, is the mirror of a policy file that is on disk and
	// not loaded yet, found in the config file (see expectMirrorOf).
	expected atomic.Pointer[expectedMirror]

	// hooks for crash-injection tests.
	testHooks *policyTestHooks

	// writeBlocked refuses every policy write (a failed migration or an
	// unusable store); the Spec 108 keys stay in force.
	writeBlocked error
	// mirrorDirty records a mirror write wanted before the config service
	// existed (startup).
	mirrorDirty atomic.Bool
	// orderHint is the profile order the last legacy write listed; the
	// projection keeps it (the document keys profiles by name).
	orderHint atomic.Pointer[[]config.ProfileConfig]
	// lastLive is the set of live credential subjects at the last binding
	// sync (binding-write lock held); nil before the first.
	lastLive map[policy.SubjectKey]bool
	// bootEdit: an edit found at startup waits for policyAfterBoot.
	bootEdit bool
}

// setOrderHint records the profile order of a legacy write (names only).
func (s *policyStore) setOrderHint(profiles []config.ProfileConfig) {
	names := make([]config.ProfileConfig, len(profiles))
	for i, p := range profiles {
		names[i] = config.ProfileConfig{Name: p.Name}
	}
	s.orderHint.Store(&names)
}

// orderFor is the order the projection follows: the last legacy write's
// order, then the config's own.
func (s *policyStore) orderFor(cfg []config.ProfileConfig) []config.ProfileConfig {
	h := s.orderHint.Load()
	if h == nil {
		return cfg
	}
	return append(append([]config.ProfileConfig(nil), (*h)...), cfg...)
}

func (s *policyStore) setRejected(h string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectedHash = h
}

func (s *policyStore) rejected() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejectedHash
}

func (s *policyStore) blocked() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeBlocked
}

// expectedMirror is the mirror of the policy file content with hash fileHash,
// found while revision base was in force.
type expectedMirror struct {
	mirror   policy.MirrorResult
	fileHash string
	base     uint64
}

// expectMirrorOf reports whether the mirrored keys of cfg, as read from the
// config file, are the mirror of a valid policy file that is not loaded yet.
// Two files that arrive together (a git pull) are read one after the other:
// between the two the mirror differs from the policy in force without being a
// hand edit. Until that file is loaded or refused, config writes keep its
// mirror (mirrorForDisk), so the shared config does not go back and forth.
// Nothing here puts the file in force: its own load does, with every check.
func (s *policyStore) expectMirrorOf(cfg *config.Config, opt policy.MirrorOptions) bool {
	data, exists, err := s.readPolicyFile()
	if err != nil || !exists {
		return false
	}
	h := policyFileHash(data)
	s.mu.Lock()
	known, rejected := s.fileHash, s.rejectedHash
	s.mu.Unlock()
	if h == known || h == rejected {
		return false
	}
	doc, err := loadDocument(data)
	if err != nil {
		return false
	}
	m := mirrorOf(doc, opt)
	if config.MirrorEdited(cfg, m.Profiles, m.AnonymousProfile) {
		return false
	}
	s.setOrderHint(cfg.Profiles)
	s.expected.Store(&expectedMirror{mirror: m, fileHash: h, base: s.Snapshot().Revision})
	return true
}

// mirrorForDisk is the mirror the next config write holds: the closed one of
// a staged write, that of a policy file still to be loaded, or the one of the
// policy in force.
func (s *policyStore) mirrorForDisk(snap *PolicySnapshot) policy.MirrorResult {
	if closed := s.closedMirror.Load(); closed != nil {
		return *closed
	}
	if e := s.expected.Load(); e != nil && e.base == snap.Revision && e.fileHash != s.rejected() {
		if h, ok, err := fileHashOf(s.path); err == nil && ok && h == e.fileHash {
			return e.mirror
		}
	}
	return snap.Mirror
}

// takeMirrorDirty reports and clears a pending startup mirror write.
func (s *policyStore) takeMirrorDirty() bool { return s != nil && s.mirrorDirty.Swap(false) }

// markMirrorEdited reports a hand edit of the mirrored config keys.
func (s *policyStore) markMirrorEdited() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.health.State == PolicyStateOK || s.health.State == PolicyStateNoPolicy {
		s.health.State = PolicyStateMirrorEdited
		s.health.Error = "the profiles or anonymous_profile in the config file were edited; they are generated from the policy file and were rewritten"
	}
}

// policyTestHooks inject failures at the staged-commit steps.
type policyTestHooks struct {
	afterStage        func() error
	afterClosedMirror func() error
	afterExchange     func() error
	afterCommit       func() error
}

const policySnapshotHistory = 8

func newPolicyStore(sm *storage.Manager, path string, logger *zap.Logger) *policyStore {
	if logger == nil {
		logger = zap.NewNop()
	}
	s := &policyStore{sm: sm, path: path, logger: logger, history: map[uint64]*PolicySnapshot{}}
	s.snap.Store(&PolicySnapshot{})
	s.health = PolicyHealth{State: PolicyStateNoPolicy, Path: path}
	return s
}

// Snapshot returns the policy in force (never nil).
func (s *policyStore) Snapshot() *PolicySnapshot {
	if s == nil {
		return &PolicySnapshot{}
	}
	return s.snap.Load()
}

// SnapshotAt returns a recent snapshot by revision, or nil.
func (s *policyStore) SnapshotAt(rev uint64) *PolicySnapshot {
	if s == nil {
		return nil
	}
	if cur := s.snap.Load(); cur != nil && cur.Revision == rev {
		return cur
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.history[rev]
}

// Health returns the store's health block.
func (s *policyStore) Health() PolicyHealth {
	if s == nil {
		return PolicyHealth{State: PolicyStateNoPolicy}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.health
	h.Revision = s.snap.Load().Revision
	if s.sm != nil {
		if ns, err := s.sm.PolicyNotices(); err == nil {
			for _, n := range ns {
				if !n.Dismissed {
					h.Notices = append(h.Notices, PolicyNotice{ID: n.ID, Revision: n.Revision, Backup: n.Backup, At: n.At})
				}
			}
		}
	}
	return h
}

func (s *policyStore) setHealth(state, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == PolicyStateOK && s.health.State == PolicyStateConflictFile && errMsg == "" {
		// A conflict stays reported until an operator looks at it: it means an
		// editor's save was moved aside.
		return
	}
	s.health.State, s.health.Error, s.health.Path = state, errMsg, s.path
}

func (s *policyStore) setConflict(file string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.health.State = PolicyStateConflictFile
	s.health.ConflictFile = file
	s.health.Error = fmt.Sprintf("an edit of the policy file was saved as %s", file)
}

// publish makes snap the policy in force.
func (s *policyStore) publish(snap *PolicySnapshot) {
	s.mu.Lock()
	if prev := s.snap.Load(); prev != nil && prev.Active {
		s.history[prev.Revision] = prev
		s.order = append(s.order, prev.Revision)
		for len(s.order) > policySnapshotHistory {
			delete(s.history, s.order[0])
			s.order = s.order[1:]
		}
	}
	listeners := append([]func(*PolicySnapshot){}, s.listeners...)
	s.mu.Unlock()
	s.snap.Store(snap)
	for _, fn := range listeners {
		fn(snap)
	}
}

// onPublish registers fn to run after every publish.
func (s *policyStore) onPublish(fn func(*PolicySnapshot)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listeners = append(s.listeners, fn)
}

// buildSnapshot compiles doc as revision rev.
func buildSnapshot(doc *policy.Document, rev uint64, hash string, opt policy.MirrorOptions) (*PolicySnapshot, error) {
	compiled, err := policy.Compile(doc, rev, hash)
	if err != nil {
		return nil, err
	}
	proj := policy.Project(doc)
	return &PolicySnapshot{
		Active:           true,
		Revision:         rev,
		Hash:             compiled.Hash,
		Document:         doc,
		Compiled:         compiled,
		Profiles:         proj.Profiles,
		AnonymousProfile: proj.AnonymousProfile,
		Mirror:           mirrorOf(doc, opt),
	}, nil
}

// mirrorOf is the legacy mirror of doc as it is written to the config file. It
// depends on what the document means, not on the order its lists were written
// in, so a machine that wrote the document and one that loaded it give the
// same bytes (Spec 152 FR-003).
func mirrorOf(doc *policy.Document, opt policy.MirrorOptions) policy.MirrorResult {
	m := policy.Mirror(doc, opt)
	m.Profiles = config.CanonicalProfiles(m.Profiles)
	return m
}

// fileHash returns the hex SHA-256 of raw file bytes (research R3).
func policyFileHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readPolicyFile reads the policy file (bounded). ok is false when absent.
func (s *policyStore) readPolicyFile() (data []byte, ok bool, err error) {
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err = io.ReadAll(io.LimitReader(f, policyFileReadLimit))
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// policyFileReadLimit is one byte above the parser's 1 MiB limit, so an
// oversized file is read far enough to be refused by Parse.
const policyFileReadLimit = 1<<20 + 1

// loadDocument parses and validates file bytes.
func loadDocument(data []byte) (*policy.Document, error) {
	doc, errs, _ := policy.Load(data, nil)
	if len(errs) > 0 {
		msg := errs[0].String()
		if len(errs) > 1 {
			msg = fmt.Sprintf("%s (and %d more)", msg, len(errs)-1)
		}
		return nil, fmt.Errorf("%s", msg)
	}
	if doc == nil {
		return nil, fmt.Errorf("empty policy document")
	}
	return doc, nil
}

// headRevision returns the stored head revision and its document, or nils.
func (s *policyStore) headRevision() (*storage.PolicyRevision, *policy.Document, error) {
	head, err := s.sm.PolicyHead()
	if err != nil || head == 0 {
		return nil, nil, err
	}
	rev, err := s.sm.GetPolicyRevision(head)
	if err != nil || rev == nil {
		return nil, nil, err
	}
	doc, _ := policy.Parse(rev.Canonical)
	if doc == nil {
		return rev, nil, fmt.Errorf("stored policy revision %d does not parse", head)
	}
	// A revision an older build stored keeps its meaning: a "*" servers
	// entry without the all_servers feature matched no server (#2315).
	if legacy := policy.LegacyDocumentBeforeAllServers(doc); legacy != nil {
		doc = legacy
	}
	return rev, doc, nil
}

// takeBootEdit reports (once) whether an edit found at startup waits to be
// loaded. The binding-write lock is held.
func (s *policyStore) takeBootEdit() bool {
	v := s.bootEdit
	s.bootEdit = false
	return v
}
