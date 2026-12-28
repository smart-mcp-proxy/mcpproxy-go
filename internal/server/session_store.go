package server

import (
	"strings"
	"sync"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"go.uber.org/zap"
)

// SessionInfo holds MCP session metadata
type SessionInfo struct {
	SessionID     string
	ClientName    string
	ClientVersion string

	// Workspace is the project the client is working in, as disclosed via MCP
	// roots. Filled in asynchronously AFTER the handshake completes (see
	// Spec 082) — never during initialize, which would deadlock. Empty for
	// clients that do not disclose roots (e.g. Codex).
	Workspace string

	// Elicitation is the form elicitation capability and ProtocolVersion the
	// protocol negotiated at initialize (Spec 149 T145; legacy sessions only:
	// a 2026-07-28 request declares both per request). Informational: step 7
	// reads the capability of the request being decided, never this copy.
	Elicitation     bool
	ProtocolVersion string

	// Capabilities captured at initialize, needed when we finally persist.
	hasRoots     bool
	hasSampling  bool
	experimental []string
	startTime    time.Time

	// persisted records whether this session has been written to storage.
	//
	// Spec 082: a connection that only performs the handshake and never does any
	// work is NOT persisted. On a real machine 99 of 100 session records were
	// background agents connecting, doing nothing, and leaving — every ~15
	// minutes, around the clock. They buried the user's real sessions and
	// evicted them from the retention cap within a day.
	//
	// The in-memory entry is still created at initialize (activity records
	// resolve their client name from it), only the durable write is deferred
	// until the session does something.
	persisted bool

	// workspaceFetchStarted guards the roots request so it is attempted at most
	// once per connection.
	workspaceFetchStarted bool

	// workspaceReady is closed once the roots answer has arrived OR we have given
	// up on it. Activity waits (briefly) on this before deriving a work session,
	// so the first tool call of a connection is not filed under a workspace-less
	// key while the second lands under a workspace-keyed one — which would split
	// one connection across two work sessions.
	workspaceReady chan struct{}

	// workSessionID is resolved once per connection and then reused, so every
	// record from this connection agrees on which work session it belongs to.
	workSessionID string

	// workSessionByKey holds the work session of each credential (and run
	// name) that has used this connection (Spec 124 FR-009). One connection
	// can carry requests from different tokens, and each credential owns its
	// own work session. The first key resolved is also workSessionID, which
	// the connection's durable record carries.
	workSessionByKey map[string]string

	// provisionalByKey holds the work session of each credential key while
	// the connection has NOT been persisted (it has only read prompts so
	// far). It pins one answer for every row of such a request: the roots
	// reply can arrive between two rows and would otherwise change the
	// identity under them. When the connection is persisted the pins move
	// into workSessionByKey, so a request still in flight keeps its session.
	provisionalByKey map[string]string

	// persistDone is closed once the durable record exists. Concurrent first
	// calls wait on it rather than racing ahead to UpdateSessionStats, which
	// errors if the row is not there yet.
	persistDone chan struct{}

	// TokenName and ClientID identify the credential that authenticated this
	// session (Spec 108-c, data-model.md §6): the agent-token/client-
	// credential name and, for a client credential, its client id. Both
	// empty for an admin/anonymous session. Set once at initialize from the
	// AuthContext (SetSessionIdentity) — never re-derived per call, because
	// the credential does not change mid-connection.
	TokenName string
	ClientID  string
	// TokenPrefix is the credential's 12-char display prefix (Spec 108-j J15).
	// It is INTERNAL (never persisted or serialized): the activity funnels with
	// no request context read it back so an event carries the same ownership
	// proof the SSE renderer checks (name AND prefix).
	TokenPrefix string
	// GrantID is the browser-login grant that authenticated the session (Spec
	// 132), set once at initialize like TokenName; empty for every other
	// credential. INTERNAL: it only feeds activity attribution.
	GrantID string

	// Anonymous marks a session that presented no credential (Spec 108-f F10):
	// its base is the snapshot's anonymous_profile, read at notify time. Memory
	// only, stamped once at initialize.
	Anonymous bool

	// Profile and ProfileSource are the LATEST effective resolution for this
	// session (data-model.md §6 "latest effective, updated on each call").
	// The session's BASE (pin, bound profile or anonymous_profile) is
	// deliberately not stored here — see UpdateSessionProfile.
	Profile       string
	ProfileSource string

	// From is the latest client address of the session's requests (Spec 145
	// FR-053); nil when none is known.
	From *clientaddr.Info
	// fromWrittenAt is when From was last written through to storage.
	fromWrittenAt time.Time

	// server is the MCP server instance that serves this session (one of the
	// routing-mode servers), stamped from mcp-go's ServerFromContext at
	// initialize so a binding change can send tools/list_changed on the right
	// instance (Spec 108 FR-026, plan D18). Never persisted or serialised.
	server *mcpserver.MCPServer

	// closed marks a soft-closed session: the transport unregistered it, but the
	// entry (client name, workspace, persisted flag, work session) is kept so a
	// client that re-registers on the same id without a new initialize keeps its
	// attribution (#1205). Cleared by the next activity or register; evicted
	// after closedSessionTTL.
	closed   bool
	closedAt time.Time
}

// closedSessionTTL is how long a soft-closed session is retained. It matches the
// storage inactivity timeout (runtime.backgroundSessionCleanup).
const closedSessionTTL = 30 * time.Minute

// SessionStore manages MCP session information
type SessionStore struct {
	sessions map[string]*SessionInfo
	// activeProfiles holds the per-session active profile slug selected via the
	// set_profile MCP tool (Profiles v2 T2). Kept orthogonal to sessions so a
	// re-initialize (SetSession) never clobbers a live selection. Kept across
	// a soft close (RemoveSession) and dropped with the closed entry on eviction.
	activeProfiles map[string]string
	mu             sync.RWMutex
	logger         *zap.Logger
	storageManager *storage.Manager

	// now is the clock (test seam for closed-entry eviction); nil means time.Now.
	now func() time.Time
	// lifecycleMu serializes the storage close/reopen reconciliation so a
	// concurrent unregister and re-activity cannot leave the stored status
	// disagreeing with the in-memory one.
	lifecycleMu sync.Mutex

	// profileWriter, when non-nil, replaces the storage write-through of a
	// changed profile resolution. Test seam only (counts writes).
	profileWriter func(sessionID, profile, source string)
	// writeThroughMu serializes the storage write-throughs of profile
	// resolutions (see UpdateSessionProfile).
	writeThroughMu sync.Mutex
}

// NewSessionStore creates a new session store
func NewSessionStore(logger *zap.Logger) *SessionStore {
	return &SessionStore{
		sessions:       make(map[string]*SessionInfo),
		activeProfiles: make(map[string]string),
		logger:         logger,
	}
}

func (s *SessionStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// evictClosedLocked drops soft-closed sessions older than closedSessionTTL,
// along with their set_profile selection. Caller must hold the write lock.
func (s *SessionStore) evictClosedLocked() {
	cutoff := s.clock().Add(-closedSessionTTL)
	for id, info := range s.sessions {
		if info.closed && info.closedAt.Before(cutoff) {
			delete(s.sessions, id)
			delete(s.activeProfiles, id)
		}
	}
}

// reconcileStorage brings the stored status of a persisted session in line with
// its current in-memory open/closed state. Called only after a transition.
func (s *SessionStore) reconcileStorage(sessionID string) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.RLock()
	info, ok := s.sessions[sessionID]
	persisted, closed := ok && info.persisted, ok && info.closed
	done := (chan struct{})(nil)
	if ok {
		done = info.persistDone
	}
	mgr := s.storageManager
	s.mu.RUnlock()

	if !persisted || mgr == nil {
		return
	}
	<-done // the row may still be in flight
	if closed {
		if err := mgr.CloseSession(sessionID); err != nil {
			s.logger.Warn("failed to close session in storage",
				zap.String("session_id", sessionID), zap.Error(err))
		}
		return
	}
	if err := mgr.ReopenSession(sessionID); err != nil {
		s.logger.Debug("failed to reopen session in storage",
			zap.String("session_id", sessionID), zap.Error(err))
	}
}

// reopenLocked clears the soft-close flag. It reports whether the session was
// closed. Caller must hold the write lock.
func (s *SessionStore) reopenLocked(info *SessionInfo) bool {
	if !info.closed {
		return false
	}
	info.closed = false
	info.closedAt = time.Time{}
	return true
}

// Reopen revives a soft-closed session (the transport re-registered the same id
// without a new initialize). A no-op for unknown or already-open sessions.
func (s *SessionStore) Reopen(sessionID string) {
	s.mu.Lock()
	info, ok := s.sessions[sessionID]
	revived := ok && s.reopenLocked(info)
	s.mu.Unlock()
	if revived {
		s.reconcileStorage(sessionID)
	}
}

// SetStorageManager sets the storage manager for persistence
func (s *SessionStore) SetStorageManager(manager *storage.Manager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storageManager = manager
}

// SetSession registers a session in memory at initialize time.
//
// Spec 082: it deliberately does NOT write to storage. A connection earns a
// durable record by doing something (see EnsurePersisted); one that only shakes
// hands and leaves — which is what background agents do, every ~15 minutes,
// around the clock — leaves no trace.
//
// The in-memory entry is still created here, immediately: activity records
// resolve their client name from this map (SetSessionClientResolver), so
// deferring it would strip the identity from the very first thing a session does.
func (s *SessionStore) SetSession(sessionID, clientName, clientVersion string, hasRoots, hasSampling bool, experimental []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	info := &SessionInfo{
		SessionID:      sessionID,
		ClientName:     clientName,
		ClientVersion:  clientVersion,
		hasRoots:       hasRoots,
		hasSampling:    hasSampling,
		experimental:   experimental,
		startTime:      time.Now(),
		workspaceReady: make(chan struct{}),
		persistDone:    make(chan struct{}),
	}
	// A client that cannot report roots will never make us wait for them.
	if !hasRoots {
		close(info.workspaceReady)
	}
	s.sessions[sessionID] = info
	s.evictClosedLocked()

	s.logger.Debug("session registered (not yet persisted — awaiting first activity)",
		zap.String("session_id", sessionID),
		zap.String("client_name", clientName),
		zap.String("client_version", clientVersion),
		zap.Bool("has_roots", hasRoots),
		zap.Bool("has_sampling", hasSampling),
	)
}

// SetSessionElicitation records the session's form elicitation capability
// and negotiated protocol version (Spec 149 T145).
func (s *SessionStore) SetSessionElicitation(sessionID string, form bool, protocolVersion string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.sessions[sessionID]; ok {
		info.Elicitation, info.ProtocolVersion = form, protocolVersion
	}
}

// SetWorkspace records the project this session is working in, discovered by
// asking the client for its MCP roots after the handshake completed.
//
// If the session has already been persisted (it did some work before the roots
// answer arrived — a real race, the roots round-trip is not instant), the stored
// record is updated too, so the project is not lost.
func (s *SessionStore) SetWorkspace(sessionID, workspaceRoot string) {
	s.mu.Lock()
	info, ok := s.sessions[sessionID]
	if !ok {
		s.mu.Unlock()
		return
	}
	info.Workspace = workspaceRoot
	persisted := info.persisted
	mgr := s.storageManager
	s.signalWorkspaceReadyLocked(info)
	s.mu.Unlock()

	s.logger.Debug("session workspace resolved",
		zap.String("session_id", sessionID),
		zap.String("workspace", workspaceRoot),
	)

	if persisted && mgr != nil {
		if err := mgr.SetSessionWorkspace(sessionID, workspaceRoot); err != nil {
			s.logger.Debug("failed to backfill workspace on persisted session",
				zap.String("session_id", sessionID), zap.Error(err))
		}
	}
}

// EnsurePersisted writes the session to storage the first time it does something
// real, and blocks concurrent callers until that row exists.
//
// The blocking matters. UpdateSessionStats requires the row and errors if it is
// missing, so if a second concurrent first-call merely saw "someone else is
// persisting" and raced on, its stats would be dropped with a warning. It waits
// instead.
//
// Returns the work-session id this connection belongs to. It is resolved ONCE
// per connection and reused, so every record from this connection agrees.
func (s *SessionStore) EnsurePersisted(sessionID string, resolveWorkSession func(*SessionInfo) string) string {
	var keyed KeyedWorkSessionResolver
	if resolveWorkSession != nil {
		keyed = func(info *SessionInfo, _ func(string) (string, bool)) (string, string) {
			return resolveWorkSession(info), ""
		}
	}
	return s.EnsurePersistedKeyed(sessionID, "", keyed)
}

// KeyedWorkSessionResolver resolves the work session of one credential key
// and returns it with the key it was actually filed under. The effective key
// differs from the requested one only when the resolver dropped the run name
// (the credential is over its bound of named sessions); the store then caches
// under the effective key, never under the rejected one.
//
// cached looks a key up in the connection's own cache. The resolver calls it
// with the effective key BEFORE it opens a session: when the connection
// already holds that key's session, that is the answer, and opening a new one
// would leave an unused competing session behind.
type KeyedWorkSessionResolver func(info *SessionInfo, cached func(key string) (string, bool)) (workSessionID, effectiveKey string)

// EnsurePersistedKeyed is EnsurePersisted for a request made under one
// credential key (principal and run name). The connection is persisted once;
// the work session is resolved once PER KEY, so two tokens that share a
// connection get two work sessions and each keeps its own for the life of the
// connection (Spec 124 FR-006, FR-009).
func (s *SessionStore) EnsurePersistedKeyed(sessionID, key string, resolveWorkSession KeyedWorkSessionResolver) string {
	if sessionID == "" {
		return ""
	}

	s.mu.Lock()
	info, ok := s.sessions[sessionID]
	if !ok || s.storageManager == nil {
		s.mu.Unlock()
		return ""
	}

	revived := s.reopenLocked(info)
	if info.persisted {
		workSessionID := s.workSessionForKeyLocked(info, key, resolveWorkSession)
		done := info.persistDone
		s.mu.Unlock()
		if revived {
			s.reconcileStorage(sessionID)
		}
		<-done // the row may still be in flight; stats callers need it to exist
		return workSessionID
	}

	// We are the one who persists. Resolve THIS credential's work session
	// now, under the lock, and cache it for every later record of that
	// credential on this connection. The connection's durable record carries
	// the first one resolved (info.workSessionID); a retry after a failed
	// write, possibly by another credential, keeps that record id but still
	// resolves its own session, never inheriting the first credential's.
	info.persisted = true
	// A session pinned while the connection was unpersisted (it had only read
	// prompts) is kept: a request that is still writing rows must not move to
	// another session because a concurrent call persisted the connection.
	for k, id := range info.provisionalByKey {
		if _, ok := info.workSessionByKey[k]; !ok {
			if info.workSessionByKey == nil {
				info.workSessionByKey = make(map[string]string)
			}
			info.workSessionByKey[k] = id
			if info.workSessionID == "" && k == key {
				info.workSessionID = id
			}
		}
	}
	info.provisionalByKey = nil
	requestWorkSessionID := s.workSessionForKeyLocked(info, key, resolveWorkSession)

	record := &storage.SessionRecord{
		ID:            info.SessionID,
		ClientName:    info.ClientName,
		ClientVersion: info.ClientVersion,
		Status:        "active",
		StartTime:     info.startTime,
		LastActivity:  time.Now(),
		HasRoots:      info.hasRoots,
		HasSampling:   info.hasSampling,
		Experimental:  info.experimental,
		WorkspaceRoot: info.Workspace,
		WorkspaceName: workspaceDisplayName(info.Workspace),
		WorkSessionID: info.workSessionID,
		// Spec 108 FR-033: the credential and the latest resolution so far.
		TokenName:     info.TokenName,
		ClientID:      info.ClientID,
		Profile:       info.Profile,
		ProfileSource: info.ProfileSource,
		From:          info.From,
	}
	workSessionID := requestWorkSessionID
	done := info.persistDone
	mgr := s.storageManager
	s.mu.Unlock()

	err := mgr.CreateSession(record)

	s.mu.Lock()
	if err != nil {
		s.logger.Warn("failed to persist session to storage",
			zap.String("session_id", sessionID),
			zap.Error(err),
		)
		// Let a later activity retry rather than silently never persisting. The
		// waiters are released either way — a blocked caller is worse than a
		// caller that finds no row.
		if cur, ok := s.sessions[sessionID]; ok {
			cur.persisted = false
		}
	}
	select {
	case <-done:
	default:
		close(done)
	}
	s.mu.Unlock()

	return workSessionID
}

// maxConnectionWorkSessionKeys bounds the work sessions one connection pins
// (one per credential and run name) over its whole life.
const maxConnectionWorkSessionKeys = 4096

// workSessionForKeyLocked returns the work session of one credential key on
// a connection, resolving and caching it the first time the key is seen.
// Caller holds s.mu.
func (s *SessionStore) workSessionForKeyLocked(info *SessionInfo, key string, resolve KeyedWorkSessionResolver) string {
	if id, ok := info.workSessionByKey[key]; ok {
		return id
	}
	if len(info.workSessionByKey) == 0 && info.workSessionID != "" {
		// A connection whose id was set before keys were tracked (restored by
		// a test): its one id belongs to whoever asks first.
		info.workSessionByKey = map[string]string{key: info.workSessionID}
		return info.workSessionID
	}
	if resolve == nil {
		return info.workSessionID
	}
	cp := *info
	id, effectiveKey := resolve(&cp, func(k string) (string, bool) {
		existing, ok := info.workSessionByKey[k]
		return existing, ok
	})
	if id == "" {
		return ""
	}
	if existing, ok := info.workSessionByKey[effectiveKey]; ok {
		// The run name was dropped and the credential's unnamed session on
		// this connection is the answer (FR-006). Nothing is cached under
		// the rejected name.
		return existing
	}
	if len(info.workSessionByKey) >= maxConnectionWorkSessionKeys {
		// A connection open for many days can use the daily allowance of run
		// names every day. Past the bound nothing more is pinned: the id
		// comes from the tracker on each call, as it does for a request
		// with no connection. Ids already pinned are kept.
		return id
	}
	if info.workSessionByKey == nil {
		info.workSessionByKey = make(map[string]string)
	}
	info.workSessionByKey[effectiveKey] = id
	if info.workSessionID == "" {
		info.workSessionID = id
	}
	return id
}

// WorkSessionForKey returns the work session of one credential key on a
// connection, resolving it on first use.
//
// On a persisted connection this is the credential's cached session. On one
// that has not been persisted (it has only read prompts) the answer is pinned
// provisionally, so that every row of a request agrees, and is adopted as the
// credential's session when the connection's first tool call persists it. It returns "" only for an
// unknown connection, and the caller then derives the session from the
// request alone.
func (s *SessionStore) WorkSessionForKey(sessionID, key string, resolve KeyedWorkSessionResolver) string {
	if sessionID == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.sessions[sessionID]
	if !ok {
		return ""
	}
	if info.persisted {
		return s.workSessionForKeyLocked(info, key, resolve)
	}
	if id, ok := info.provisionalByKey[key]; ok {
		return id
	}
	if resolve == nil {
		return ""
	}
	cp := *info
	id, effectiveKey := resolve(&cp, func(k string) (string, bool) {
		existing, ok := info.provisionalByKey[k]
		return existing, ok
	})
	if id == "" {
		return ""
	}
	if existing, ok := info.provisionalByKey[effectiveKey]; ok {
		return existing
	}
	if len(info.provisionalByKey) >= maxConnectionWorkSessionKeys {
		return id
	}
	if info.provisionalByKey == nil {
		info.provisionalByKey = make(map[string]string)
	}
	info.provisionalByKey[effectiveKey] = id
	return id
}

// WorkSessionID returns the work session this connection belongs to, if it has
// been resolved yet.
func (s *SessionStore) WorkSessionID(sessionID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if info, ok := s.sessions[sessionID]; ok {
		return info.workSessionID
	}
	return ""
}

// TryClaimWorkspaceFetch returns true exactly once per session, for the caller
// that should go and ask the client for its roots. Returns false if there is
// nothing to fetch (no roots capability, already known) or someone already went.
func (s *SessionStore) TryClaimWorkspaceFetch(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	info, ok := s.sessions[sessionID]
	if !ok || info.workspaceFetchStarted || info.Workspace != "" || !info.hasRoots {
		return false
	}
	info.workspaceFetchStarted = true
	return true
}

// GetSession returns a COPY of the session info.
//
// It must be a copy: the roots goroutine writes Workspace under the lock while
// callers (the workspace resolver, the activity path) read it, and handing out
// the live pointer is a data race.
func (s *SessionStore) GetSession(sessionID string) *SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	info, ok := s.sessions[sessionID]
	if !ok {
		return nil
	}
	cp := *info
	return &cp
}

// signalWorkspaceReadyLocked closes the readiness channel exactly once.
// Caller must hold the write lock.
func (s *SessionStore) signalWorkspaceReadyLocked(info *SessionInfo) {
	select {
	case <-info.workspaceReady:
		// already closed
	default:
		close(info.workspaceReady)
	}
}

// WorkspaceSettled blocks until the client's roots have arrived, or we have
// given up waiting, or the deadline passes — whichever comes first.
//
// This exists so the FIRST piece of activity on a connection is not attributed
// before we know the project. Without it, the first tool call resolves a
// workspace-less work session and the second (roots having landed in between)
// resolves a workspace-keyed one: a single connection would split across two
// work sessions, which is exactly the thing this feature exists to prevent.
func (s *SessionStore) WorkspaceSettled(sessionID string, wait time.Duration) {
	s.mu.RLock()
	info, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return
	}

	select {
	case <-info.workspaceReady:
	case <-time.After(wait):
		// The client is not going to answer in time. Give up for good, so we do
		// not pay this wait on every subsequent call and do not later change our
		// mind about which work session this connection belongs to.
		s.mu.Lock()
		if cur, ok := s.sessions[sessionID]; ok {
			s.signalWorkspaceReadyLocked(cur)
		}
		s.mu.Unlock()
	}
}

// AbandonWorkspaceFetch marks the roots answer as never coming, unblocking
// anything waiting on it.
func (s *SessionStore) AbandonWorkspaceFetch(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.sessions[sessionID]; ok {
		s.signalWorkspaceReadyLocked(info)
	}
}

// RemoveSession soft-closes a session (#1205).
//
// The entry is KEPT, marked closed: a client that re-registers on the same id
// (e.g. a GET stream ending and being re-opened) sends no new initialize, so
// dropping the entry would lose its client name, workspace, persisted flag and
// work session for good. The next activity or Reopen revives it; otherwise it is
// evicted after closedSessionTTL.
//
// Only sessions that were actually persisted are closed in storage. A session
// that never did any work has no stored record (Spec 082), and asking storage to
// close it would return "session not found" on every idle disconnect.
func (s *SessionStore) RemoveSession(sessionID string) {
	s.mu.Lock()
	info, ok := s.sessions[sessionID]
	wasPersisted := ok && info.persisted
	transition := ok && !info.closed
	if ok {
		info.closed = true
		if transition {
			info.closedAt = s.clock()
		}
	} else {
		delete(s.activeProfiles, sessionID)
	}
	s.evictClosedLocked()
	s.mu.Unlock()

	if transition && wasPersisted {
		s.reconcileStorage(sessionID)
	}

	s.logger.Debug("session soft-closed",
		zap.String("session_id", sessionID),
		zap.Bool("was_persisted", wasPersisted),
	)
}

// UpdateSessionStats updates token usage for a session.
//
// Callers MUST have called EnsurePersisted first: storage refuses to update the
// stats of a row that does not exist, and under Spec 082 the row is not created
// until the session does its first piece of work. We skip the write for a
// never-persisted session rather than logging a warning for it.
func (s *SessionStore) UpdateSessionStats(sessionID string, tokens int) {
	s.mu.Lock()
	persisted, revived := false, false
	if info, ok := s.sessions[sessionID]; ok {
		persisted = info.persisted
		revived = s.reopenLocked(info)
	}
	mgr := s.storageManager
	s.mu.Unlock()
	if revived {
		s.reconcileStorage(sessionID)
	}

	if !persisted || mgr == nil {
		return
	}
	if err := mgr.UpdateSessionStats(sessionID, tokens); err != nil {
		s.logger.Warn("failed to update session stats in storage",
			zap.String("session_id", sessionID),
			zap.Int("tokens", tokens),
			zap.Error(err),
		)
	}
}

// UpdateActivity updates the last activity timestamp for a session without
// incrementing stats. A never-persisted session has no row to touch — and must
// not gain one here, since merely exchanging MCP messages is not "work"
// (Spec 082): that is exactly what the handshake-only agents do.
func (s *SessionStore) UpdateActivity(sessionID string) {
	s.mu.Lock()
	persisted, revived := false, false
	if info, ok := s.sessions[sessionID]; ok {
		persisted = info.persisted
		revived = s.reopenLocked(info)
	}
	mgr := s.storageManager
	s.mu.Unlock()
	if revived {
		s.reconcileStorage(sessionID)
	}

	if !persisted || mgr == nil {
		return
	}
	_ = mgr.UpdateSessionActivity(sessionID)
}

// SetActiveProfile records the active profile slug for a session (Profiles v2
// T2, set_profile). An empty slug clears the selection (back to all-servers).
func (s *SessionStore) SetActiveProfile(sessionID, profileSlug string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if profileSlug == "" {
		delete(s.activeProfiles, sessionID)
		return
	}
	s.activeProfiles[sessionID] = profileSlug
}

// SetSessionIdentity records the credential that authenticated a session
// (Spec 108-c, data-model.md §6): the agent-token/client-credential name and
// its client id (empty for a regular agent token or an admin/anonymous
// session). Called once at initialize, from the request's AuthContext — the
// credential never changes mid-connection, so this is never called again for
// the same sessionID.
func (s *SessionStore) SetSessionIdentity(sessionID, tokenName, clientID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.sessions[sessionID]; ok {
		info.TokenName = tokenName
		info.ClientID = clientID
	}
}

// SetSessionTokenPrefix records the display prefix of the credential that
// authenticated a session (Spec 108-j J15), next to SetSessionIdentity.
func (s *SessionStore) SetSessionTokenPrefix(sessionID, prefix string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.sessions[sessionID]; ok {
		info.TokenPrefix = prefix
	}
}

// SetSessionAnonymous records whether a session presented no credential.
func (s *SessionStore) SetSessionAnonymous(sessionID string, anonymous bool) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.sessions[sessionID]; ok {
		info.Anonymous = anonymous
	}
}

// SessionsMatching returns every live session for which pred is true, with its
// serving instance (the FR-027 fan-out seam). pred runs under the store's read
// lock and must not call back into the store.
func (s *SessionStore) SessionsMatching(pred func(*SessionInfo) bool) []sessionTarget {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []sessionTarget
	for id, info := range s.sessions {
		if !info.closed && pred(info) {
			out = append(out, sessionTarget{ID: id, Server: info.server})
		}
	}
	return out
}

// RenameSelection rewrites every stored set_profile selection of profile
// `from` to `to` (a profile rename must not strand a session on a name that
// no longer exists).
func (s *SessionStore) RenameSelection(from, to string) {
	if from == "" || to == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sel := range s.activeProfiles {
		if sel == from {
			s.activeProfiles[id] = to
		}
	}
}

// ClearSelection drops every stored set_profile selection of the named
// profile (it was deleted): those sessions fall back to their base.
func (s *SessionStore) ClearSelection(name string) {
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sel := range s.activeProfiles {
		if sel == name {
			delete(s.activeProfiles, id)
		}
	}
}

// SetSessionServer records the MCP server instance serving a session (the
// session -> server-instance map, data-model.md §6). Called once at initialize.
func (s *SessionStore) SetSessionServer(sessionID string, srv *mcpserver.MCPServer) {
	if sessionID == "" || srv == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.sessions[sessionID]; ok {
		info.server = srv
	}
}

// sessionTarget is one live session of a token, with the server instance that
// serves it (nil when it was not recorded).
type sessionTarget struct {
	ID     string
	Server *mcpserver.MCPServer
}

// NotifyTargets returns every live session authenticated by tokenName with its
// serving instance — the FR-026 fan-out seam behind SessionsForToken.
func (s *SessionStore) NotifyTargets(tokenName string) []sessionTarget {
	if tokenName == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []sessionTarget
	for id, info := range s.sessions {
		if !info.closed && info.TokenName == tokenName {
			out = append(out, sessionTarget{ID: id, Server: info.server})
		}
	}
	return out
}

// UpdateSessionProfile records the LATEST effective profile resolution for a
// session (data-model.md §6), called after resolving a request's
// ProfileResolution. The session's BASE is deliberately not stored: it
// changes on reassignment and rename, so every consumer derives it at use
// time from TokenName -> the token's current profile_pin, or, for a session
// with no TokenName, from the snapshot's anonymous_profile — never from a
// value cached here.
//
// Spec 108 FR-033: a CHANGED resolution of a persisted session is written
// through to its row (one small write per change, never per call), so
// /sessions?profile= filters on the latest effective profile. A session that
// is not persisted yet is copied at EnsurePersisted instead.
func (s *SessionStore) UpdateSessionProfile(sessionID, profileName, source string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	info, ok := s.sessions[sessionID]
	if !ok {
		s.mu.Unlock()
		return
	}
	changed := info.Profile != profileName || info.ProfileSource != source
	info.Profile = profileName
	info.ProfileSource = source
	persisted := info.persisted
	done := info.persistDone
	mgr := s.storageManager
	writer := s.profileWriter
	s.mu.Unlock()

	if !changed || !persisted {
		return
	}
	// The row may still be in flight (EnsurePersisted flips persisted before
	// CreateSession returns); wait so the write lands on an existing row.
	<-done

	// Concurrent updates of one session must not persist an older resolution
	// after a newer one: serialize the write-throughs and persist the CURRENT
	// in-memory value at write time, so the last writer always leaves the
	// latest resolution behind.
	s.writeThroughMu.Lock()
	defer s.writeThroughMu.Unlock()
	s.mu.RLock()
	if cur, ok := s.sessions[sessionID]; ok {
		profileName, source = cur.Profile, cur.ProfileSource
	}
	s.mu.RUnlock()
	if writer != nil {
		writer(sessionID, profileName, source)
		return
	}
	if mgr == nil {
		return
	}
	if err := mgr.SetSessionProfile(sessionID, profileName, source); err != nil {
		s.logger.Debug("failed to write session profile through to storage",
			zap.String("session_id", sessionID), zap.Error(err))
	}
}

// sessionAddressRefresh is how often an unchanged address is written again.
const sessionAddressRefresh = time.Hour

// UpdateSessionAddress records where a session's latest request came from
// (Spec 145 FR-053). Like UpdateSessionProfile it writes a persisted row only
// when the value changed, or after sessionAddressRefresh, so that an address the
// retention pass removed from an idle session comes back when it is used again.
// A nil address (stdio) changes nothing.
func (s *SessionStore) UpdateSessionAddress(sessionID string, from *clientaddr.Info) {
	if sessionID == "" || from == nil {
		return
	}
	s.mu.Lock()
	info, ok := s.sessions[sessionID]
	if !ok || (clientaddr.Equal(info.From, from) &&
		(!info.persisted || time.Since(info.fromWrittenAt) < sessionAddressRefresh)) {
		s.mu.Unlock()
		return
	}
	info.From = from
	persisted := info.persisted
	done := info.persistDone
	mgr := s.storageManager
	if persisted {
		info.fromWrittenAt = time.Now()
	}
	s.mu.Unlock()

	if !persisted || mgr == nil {
		return
	}
	<-done // the row may still be in flight

	// Serialized, and the current value is what is written, so concurrent
	// requests from two addresses leave the later one behind.
	s.writeThroughMu.Lock()
	defer s.writeThroughMu.Unlock()
	s.mu.RLock()
	if cur, ok := s.sessions[sessionID]; ok {
		from = cur.From
	}
	s.mu.RUnlock()
	if err := mgr.SetSessionAddress(sessionID, from); err != nil {
		s.logger.Debug("failed to write session address through to storage",
			zap.String("session_id", sessionID), zap.Error(err))
	}
}

// SessionsForToken returns the ids of every live session currently
// authenticated by the named token — the FR-026/FR-027 notification
// fan-out seam ("send notifications/tools/list_changed to every live MCP
// session authenticated by that credential"). Order is unspecified.
func (s *SessionStore) SessionsForToken(tokenName string) []string {
	if tokenName == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ids []string
	for id, info := range s.sessions {
		if !info.closed && info.TokenName == tokenName {
			ids = append(ids, id)
		}
	}
	return ids
}

// GetActiveProfile returns the active profile slug for a session, or "" when the
// session has no active profile selection.
func (s *SessionStore) GetActiveProfile(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeProfiles[sessionID]
}

// Count returns the number of open (not soft-closed) sessions
func (s *SessionStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := 0
	for _, info := range s.sessions {
		if !info.closed {
			n++
		}
	}
	return n
}

// workspaceDisplayName is the basename of a workspace root. Only the basename is
// ever shown — the full path is a local filesystem path and stays local.
func workspaceDisplayName(root string) string {
	root = strings.TrimSpace(root)
	root = strings.TrimPrefix(root, "file://")
	root = strings.TrimRight(root, "/")
	if root == "" {
		return ""
	}
	if i := strings.LastIndex(root, "/"); i >= 0 {
		return root[i+1:]
	}
	return root
}
