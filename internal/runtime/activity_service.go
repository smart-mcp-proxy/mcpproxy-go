package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Default retention configuration
const (
	// DefaultRetentionMaxAge is the default max age for activity records (7 days)
	DefaultRetentionMaxAge = 7 * 24 * time.Hour
	// DefaultRetentionMaxRecords is the default max number of records (10000)
	DefaultRetentionMaxRecords = 10000
	// DefaultRetentionCheckInterval is the default interval between retention checks (1 hour)
	DefaultRetentionCheckInterval = 1 * time.Hour
	// DefaultRetentionMaxSizeBytes is the default total activity-log size cap (256MB)
	DefaultRetentionMaxSizeBytes int64 = 256 * 1024 * 1024
	// DefaultActivityMaxResponseSize is the default per-record response cap (64KB).
	// Aliased here because NewActivityService's first parameter shadows the
	// storage package inside that function body.
	DefaultActivityMaxResponseSize = storage.DefaultMaxResponseSize
)

// SensitiveDataEventEmitter provides the ability to emit sensitive data detection events.
// This interface is implemented by Runtime to enable event emission from ActivityService.
type SensitiveDataEventEmitter interface {
	// EmitSensitiveDataDetected emits an event when sensitive data is detected.
	// activityType is the type of the scanned row, so subscribers that may not
	// read rows of that type can be denied the event.
	EmitSensitiveDataDetected(activityID string, activityType storage.ActivityType, detectionCount int, maxSeverity string, detectionTypes []string, serverName string)
}

// SessionClientResolver maps an MCP session id to the client that opened it
// (clientInfo.name / clientInfo.version from the initialize handshake).
// Returns empty strings when the session is unknown.
type SessionClientResolver func(sessionID string) (name, version string)

// SessionWorkSessionResolver maps an MCP session id to the WORK session it
// belongs to (Spec 082): one client, one project, across reconnects.
//
// It returns the id cached on the connection — deliberately not a fresh
// derivation, so every record from one connection agrees on its work session.
type SessionWorkSessionResolver func(sessionID string) string

// ActivityService subscribes to activity events and persists them to storage.
// It runs as a background goroutine and handles activity recording non-blocking.
type ActivityService struct {
	storage *storage.Manager
	logger  *zap.Logger
	// createdAt is when this process's service was built: every row it
	// records is later, which tells its sessions from the previous process's.
	createdAt time.Time

	// clientResolver stamps the MCP client onto each activity record at WRITE
	// time. Read-time joining against the sessions API is not viable: the core
	// retains only the 100 most recent sessions, while activity is retained for
	// 90 days — and an IDE that reconnects every few minutes burns through 100
	// sessions in about a day. Any name resolved by lookup therefore decays back
	// to a bare session id. Denormalizing it here makes it permanent, and it
	// costs nothing: the resolver reads the in-memory session store (O(1)) and
	// the session is by definition still open when its activity is emitted.
	//
	// nil until wired via SetSessionClientResolver; the records simply carry no
	// client name in that case.
	clientResolver SessionClientResolver

	// workSessionResolver returns the WORK session a record belongs to (Spec 082):
	// one client, one project, across reconnects. Stamped at write time for the
	// same reason the client name is — a value resolved later decays once the
	// record it points at is evicted.
	workSessionResolver SessionWorkSessionResolver

	// workSessionReaper drops idle work sessions so the tracker cannot grow
	// without bound. Wired alongside the resolver.
	workSessionReaper func(time.Duration) int

	// Channel for receiving events
	eventCh chan Event

	// Shutdown coordination (Spec 080 FR-010): Runtime.Close must be able to
	// await every BBolt writer this service owns BEFORE the clean-shutdown
	// marker resolves and the DB closes. done signals the main event loop's
	// exit (the final flush-on-shutdown included); workersWG tracks the
	// background loops (retention, usage flush) and the per-event async
	// detection goroutines, all of which write to BBolt. startMu/started make
	// Stop return immediately when Start never ran (done would never close).
	// stopped is the terminal state (Spec 080, review round 5): production
	// launches Start via `go` (lifecycle.go), so a fast shutdown can run Stop
	// BEFORE the Start goroutine is scheduled — Stop marks stopped under
	// startMu and a later Start becomes a no-op instead of launching BBolt
	// writers after the shutdown-marker path began. Start's registration
	// (subscribe + every workersWG.Add) happens entirely under startMu, so a
	// Stop that loses the race blocks until registration is complete and its
	// Wait cannot miss a late worker.
	done      chan struct{}
	workersWG sync.WaitGroup
	startMu   sync.Mutex
	started   bool
	stopped   bool

	// Retention configuration
	maxAge       time.Duration
	maxRecords   int
	maxSizeBytes int64 // total activity-log size cap in bytes (0 = disabled)
	// sessionWindow is how long a work session is kept whole (Spec 124).
	sessionWindow time.Duration

	// upstreamEvents collapses upstream events into a bounded number of rows
	// (Spec 124 FR-022).
	upstreamEvents *upstreamEventCollapser
	checkInterval  time.Duration

	// maxResponseSize bounds the response text persisted on a single activity
	// record (activity_max_response_size). Applied to every record type on the
	// write path, so one huge upstream payload cannot outweigh the whole log.
	maxResponseSize int

	// Sensitive data detector (Spec 026)
	detector *security.Detector

	// Event emitter for sensitive data detection events (Spec 026)
	eventEmitter SensitiveDataEventEmitter

	// Usage aggregate (Spec 069 A2): actor-owned rollup of tool-call activity.
	// Mutated only on this goroutine via Apply; published to readers as an
	// immutable snapshot. usagePersistIntervalNs is the hot-reloadable flush
	// cadence in nanoseconds.
	usage                  *UsageStore
	usagePersistIntervalNs atomic.Int64
}

// NewActivityService creates a new activity service.
func NewActivityService(storage *storage.Manager, logger *zap.Logger) *ActivityService {
	s := &ActivityService{
		storage:       storage,
		logger:        logger,
		createdAt:     time.Now().UTC(),
		eventCh:       make(chan Event, 100), // Buffer for non-blocking event delivery
		done:          make(chan struct{}),
		maxAge:        DefaultRetentionMaxAge,
		maxRecords:    DefaultRetentionMaxRecords,
		maxSizeBytes:  DefaultRetentionMaxSizeBytes,
		checkInterval: DefaultRetentionCheckInterval,

		maxResponseSize: DefaultActivityMaxResponseSize,
		detector:        nil, // Detector is optional, set via SetDetector
		usage:           newUsageStore(),
		upstreamEvents:  newUpstreamEventCollapser(),
	}
	s.usagePersistIntervalNs.Store(int64(DefaultUsagePersistInterval))
	return s
}

// Started reports whether the activity service has registered its runtime
// event subscription. It is safe to call while Start is running.
func (s *ActivityService) Started() bool {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	return s.started
}

// SetSessionClientResolver wires the session -> MCP client lookup. Safe to leave
// unset (records then carry no client name).
func (s *ActivityService) SetSessionClientResolver(r SessionClientResolver) {
	s.clientResolver = r
}

// SetWorkSessionResolver wires the session -> work-session lookup (Spec 082).
func (s *ActivityService) SetWorkSessionResolver(r SessionWorkSessionResolver) {
	s.workSessionResolver = r
}

// SetWorkSessionReaper wires the idle-work-session sweep into the retention loop.
func (s *ActivityService) SetWorkSessionReaper(f func(time.Duration) int) {
	s.workSessionReaper = f
}

// resolveWorkSession returns the work session a record belongs to, or "" when it
// cannot be attributed (an unattributed record beats one filed under a bucket
// that means nothing).
func (s *ActivityService) resolveWorkSession(sessionID string) string {
	if sessionID == "" || s.workSessionResolver == nil {
		return ""
	}
	return s.workSessionResolver(sessionID)
}

// withClientInfo stamps client_name / client_version onto an activity record's
// metadata, so the Activity Log can name the client that made the call long
// after the session record itself has been evicted.
//
// Returns the metadata map to assign; it allocates one only when there is
// something to add, so records for sessionless events stay exactly as they were.
func (s *ActivityService) withClientInfo(metadata map[string]interface{}, sessionID string) map[string]interface{} {
	if sessionID == "" || s.clientResolver == nil {
		return metadata
	}
	name, version := s.clientResolver(sessionID)
	if name == "" {
		return metadata // unknown session (e.g. already closed) — nothing to add
	}

	if metadata == nil {
		metadata = make(map[string]interface{})
	}
	metadata["client_name"] = name
	if version != "" {
		metadata["client_version"] = version
	}
	return metadata
}

// SetDetector sets the sensitive data detector for async scanning (Spec 026).
// If set, tool call arguments and responses will be scanned for sensitive data.
func (s *ActivityService) SetDetector(detector *security.Detector) {
	s.detector = detector
}

// SetEventEmitter sets the event emitter for sensitive data detection events (Spec 026).
// If set, events will be emitted when sensitive data is detected in tool calls.
func (s *ActivityService) SetEventEmitter(emitter SensitiveDataEventEmitter) {
	s.eventEmitter = emitter
}

// SetRetentionConfig updates the retention configuration.
// maxAge: maximum age for records (0 = no age limit)
// maxRecords: maximum number of records (0 = no count limit)
// checkInterval: how often to run retention cleanup
func (s *ActivityService) SetRetentionConfig(maxAge time.Duration, maxRecords int, checkInterval time.Duration, maxSizeBytes int64) {
	if maxAge > 0 {
		s.maxAge = maxAge
	}
	if maxRecords > 0 {
		s.maxRecords = maxRecords
	}
	if checkInterval > 0 {
		s.checkInterval = checkInterval
	}
	// maxSizeBytes may be explicitly set to 0 to DISABLE the size cap, so a
	// negative sentinel (-1) means "leave unchanged"; >= 0 is applied verbatim.
	if maxSizeBytes >= 0 {
		s.maxSizeBytes = maxSizeBytes
	}
}

// DefaultSessionWindow is the work-session retention window when none is set.
const DefaultSessionWindow = 7 * 24 * time.Hour

// SetSessionWindow sets how long a work session is listed and kept whole
// (Spec 124 FR-031). Values <= 0 are ignored.
func (s *ActivityService) SetSessionWindow(d time.Duration) {
	if d > 0 {
		s.sessionWindow = d
	}
}

// RetentionShortfall returns the current shortfall record and the settings
// that produced it, for `mcpproxy doctor` (Spec 124 FR-035). The record is nil
// when the caps hold the whole window.
func (s *ActivityService) RetentionShortfall() (shortfall *storage.RetentionShortfall, window time.Duration, err error) {
	window = s.sessionWindow
	if window <= 0 {
		window = DefaultSessionWindow
	}
	shortfall, err = s.storage.GetRetentionShortfall()
	return shortfall, window, err
}

// SetMaxResponseSize sets the per-record response size cap in bytes.
// Values <= 0 are ignored, leaving the current cap in place; truncateForStorage
// falls back to storage.DefaultMaxResponseSize if it is ever unset.
func (s *ActivityService) SetMaxResponseSize(maxResponseSize int) {
	if maxResponseSize > 0 {
		s.maxResponseSize = maxResponseSize
	}
}

// truncateForStorage caps the response text persisted on an activity record.
//
// This is the only thing bounding a single record's size: retention prunes the
// log by age, count and total bytes, but nothing else limits one record, so a
// multi-megabyte upstream response was previously stored whole.
//
// The returned bool is OR-ed into ActivityRecord.ResponseTruncated for tool_call
// and prompt_get, where the field means "cut on the way into the log, ResponseBytes
// still honest" — the same direction as a storage cut.
//
// It is deliberately NOT applied to internal_tool_call. There the flag carries the
// Spec 103 meaning "the agent received LESS than ResponseBytes", which two cost
// consumers read as "exclude this row from delivered traffic"
// (truncatedBuiltinOverstatesDelivery and bench/replaycorpus). A built-in cut only
// for storage was still delivered whole, so setting the flag would silently erase
// it from the usage timeline. The "...[truncated]" suffix still marks the text.
func (s *ActivityService) truncateForStorage(response string) (string, bool) {
	return storage.TruncateActivityResponse(response, s.maxResponseSize)
}

// Start begins listening for activity events and persisting them.
// It should be called as a goroutine: go svc.Start(ctx, runtime)
func (s *ActivityService) Start(ctx context.Context, rt *Runtime) {
	// Registration runs entirely under startMu (Spec 080 FR-010, review round
	// 5). If Stop already ran (fast shutdown beat this goroutine — production
	// launches Start via `go`), the service is terminally stopped: return
	// without subscribing or launching any BBolt-writing worker. Otherwise
	// mark started so Stop knows the done channel WILL close, and refuse a
	// second Start (the done/WaitGroup bookkeeping is single-shot). Holding
	// startMu through every workersWG.Add below means a concurrent Stop
	// blocks until registration is complete — its Wait cannot miss a worker.
	s.startMu.Lock()
	if s.stopped {
		s.startMu.Unlock()
		s.logger.Debug("Activity service Start called after Stop; not starting")
		return
	}
	if s.started {
		s.startMu.Unlock()
		s.logger.Warn("Activity service Start called twice; ignoring")
		return
	}
	// Subscribe to runtime events
	eventCh := rt.subscribeInternalEvents()
	s.started = true

	// Start retention loop in a separate goroutine. Tracked in workersWG: it
	// prunes activity records (BBolt writes), so Stop must await it.
	s.workersWG.Add(1)
	go func() {
		defer s.workersWG.Done()
		s.runRetentionLoop(ctx)
	}()

	// Spec 069 A2: load/rebuild the usage aggregate before processing events,
	// then start the periodic snapshot flush loop (tracked: it writes BBolt).
	s.initUsageFromStorage()
	s.workersWG.Add(1)
	go func() {
		defer s.workersWG.Done()
		s.runUsageFlushLoop(ctx)
	}()
	s.startMu.Unlock()

	defer rt.UnsubscribeEvents(eventCh)

	s.logger.Info("Activity service started")

	for {
		select {
		case <-ctx.Done():
			s.logger.Info("Activity service shutting down")
			// Events already queued before the shutdown (an approval's
			// activity row, Spec 146) are still recorded.
			s.drainQueued(eventCh)
			// Flush-on-shutdown: persist the final usage snapshot (Spec 069 A2).
			s.persistUsage()
			close(s.done)
			return
		case evt, ok := <-eventCh:
			if !ok {
				s.logger.Info("Activity service event channel closed")
				s.persistUsage()
				close(s.done)
				return
			}
			s.handleEvent(evt)
		}
	}
}

// drainQueued handles the events already buffered in eventCh, without
// waiting for more.
func (s *ActivityService) drainQueued(eventCh <-chan Event) {
	for {
		select {
		case evt, ok := <-eventCh:
			if !ok {
				return
			}
			s.handleEvent(evt)
		default:
			return
		}
	}
}

// runRetentionLoop periodically cleans up old activity records.
func (s *ActivityService) runRetentionLoop(ctx context.Context) {
	s.prepareWorkSessions(ctx)
	if ctx.Err() != nil {
		// Stopped during preparation: the backfill may be half done, and a
		// cleanup over half-indexed sessions could remove the indexed part
		// of one and leave the rest to be rebuilt as a different session.
		return
	}

	// Run initial cleanup
	s.runRetentionCleanup()

	ticker := time.NewTicker(s.checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.logger.Debug("Activity retention loop stopping")
			return
		case <-ticker.C:
			s.runRetentionCleanup()
			s.reapWorkSessions()
		}
	}
}

// workSessionReapAfter is how long a work session may sit idle before the
// tracker forgets it. Comfortably past the 30-minute idle window, so an entry is
// only dropped once it can no longer be continued.
const workSessionReapAfter = 4 * time.Hour

// reapWorkSessions stops the tracker growing without bound on a long-lived
// daemon: one map entry per distinct identity, forever, is a slow leak.
func (s *ActivityService) reapWorkSessions() {
	if s.workSessionReaper == nil {
		return
	}
	if n := s.workSessionReaper(workSessionReapAfter); n > 0 {
		s.logger.Debug("reaped idle work sessions", zap.Int("count", n))
	}
}

// prepareWorkSessions runs once at start, before the first cleanup, on the
// retention goroutine so it never delays the core from serving (FR-014).
//
//   - Work-session ids do not survive a restart, so every summary still open
//     gets its last activity as its end.
//   - A summary that is missing while its index entries remain is rebuilt
//     (FR-013).
//   - Rows written before Spec 124 are indexed and summarised, once.
//   - Validation refusals counted as policy blocks before v0.76.0 are
//     corrected, once.
func (s *ActivityService) prepareWorkSessions(ctx context.Context) {
	// Only sessions of the previous process: writers are already admitted,
	// and a session this process opened meanwhile must stay open.
	if _, err := s.storage.CloseOpenWorkSessionsAtStart(s.createdAt); err != nil {
		s.logger.Warn("Failed to close open work sessions at start", zap.Error(err))
	}
	// A session removal that a crash interrupted is finished first, so that
	// no half-removed session is repaired or shown.
	if n, err := s.storage.ResumeSessionRemovals(); err != nil {
		s.logger.Warn("Failed to finish interrupted work-session removals", zap.Error(err))
	} else if n > 0 {
		s.logger.Info("Finished interrupted work-session removals", zap.Int("count", n))
	}
	if n, err := s.storage.RepairWorkSessionSummaries(); err != nil {
		s.logger.Warn("Failed to repair work-session summaries", zap.Error(err))
	} else if n > 0 {
		s.logger.Info("Rebuilt missing work-session summaries", zap.Int("count", n))
	}
	if _, err := s.storage.BackfillWorkSessions(ctx.Done()); err != nil {
		s.logger.Warn("Failed to build work-session summaries for existing rows", zap.Error(err))
	}
	// Once, after the repair and the backfill so that what they built is
	// corrected too: summaries written before v0.76.0 counted a validation
	// refusal (invalid arguments) as a policy block.
	if n, err := s.storage.CorrectValidationRefusalBlocks(); err != nil {
		s.logger.Warn("Failed to correct work-session counts of validation refusals", zap.Error(err))
	} else if n > 0 {
		s.logger.Info("Corrected work-session counts of validation refusals", zap.Int("rows", n))
	}
	// Entries indexed without the call_tool_* mirror mark (by an older
	// version) get it, so the timeline shows such a call once, as its
	// tool_call row. Each start reads only entries newer than the last pass.
	if n, err := s.storage.MarkCallToolMirrorEntries(ctx.Done()); err != nil {
		s.logger.Warn("Failed to pair call_tool_* rows in work-session indexes", zap.Error(err))
	} else if n > 0 {
		s.logger.Info("Paired call_tool_* rows with their tool_call rows in work-session indexes", zap.Int("rows", n))
	}
	// The summaries the repair and the backfill just built belong to the
	// previous process too, and were not there for the first closing.
	if _, err := s.storage.CloseOpenWorkSessionsAtStart(s.createdAt); err != nil {
		s.logger.Warn("Failed to close rebuilt work sessions at start", zap.Error(err))
	}
}

// runRetentionCleanup performs the actual retention cleanup.
//
// Spec 124 D4: one session-aware pass replaces the three independent prunes.
// The caps are the same; the pass decides what to remove so that a work
// session inside the retention window stays whole for as long as they allow.
func (s *ActivityService) runRetentionCleanup() {
	window := s.sessionWindow
	if window <= 0 {
		window = DefaultSessionWindow
	}
	s.logger.Debug("Running activity retention cleanup",
		zap.Duration("max_age", s.maxAge),
		zap.Int("max_records", s.maxRecords),
		zap.Duration("session_window", window))

	// A session is over once its idle window has closed (FR-015).
	if _, err := s.storage.MarkWorkSessionsEnded(time.Now().UTC().Add(-DefaultWorkSessionIdleWindow)); err != nil {
		s.logger.Warn("Failed to record ended work sessions", zap.Error(err))
	}

	// Client addresses are kept no longer than activity rows (Spec 145 FR-054).
	if s.maxAge > 0 {
		if n, err := s.storage.ExpireClientAddresses(time.Now().Add(-s.maxAge)); err != nil {
			s.logger.Warn("Failed to remove expired client addresses", zap.Error(err))
		} else if n > 0 {
			s.logger.Info("Removed expired client addresses", zap.Int("addresses", n))
		}
	}

	res, err := s.storage.RunActivityRetention(storage.RetentionPolicy{
		Now:           time.Now().UTC(),
		MaxAge:        s.maxAge,
		MaxRecords:    s.maxRecords,
		MaxBytes:      s.maxSizeBytes,
		SessionWindow: window,
	})
	if err != nil {
		s.logger.Error("Activity retention cleanup failed", zap.Error(err))
		return
	}
	if res.RowsAged+res.BodiesStripped+res.RowsOutsideWindow+res.SessionsRemoved+res.RowsTrimmed+res.SummariesExpired > 0 {
		s.logger.Info("Activity retention cleanup",
			zap.Int("rows_aged", res.RowsAged),
			zap.Int("bodies_removed", res.BodiesStripped),
			zap.Int("rows_outside_window", res.RowsOutsideWindow),
			zap.Int("sessions_removed", res.SessionsRemoved),
			zap.Int("rows_trimmed", res.RowsTrimmed),
			zap.Int("summaries_expired", res.SummariesExpired))
	}
	if res.ShortfallCause != "" {
		s.logger.Warn("The activity caps cannot hold the whole work-session retention window; a session inside it lost rows. Run `mcpproxy doctor` for the settings to raise.",
			zap.String("cause", res.ShortfallCause),
			zap.Duration("session_window", window))
	}
}

// Stop gracefully shuts down the activity service, waiting for every BBolt
// writer it owns to finish: the main event loop (including its final
// flush-on-shutdown of the usage snapshot), the retention and usage-flush
// loops, and any in-flight async detection goroutines (Spec 080 FR-010: no
// activity write may land after Runtime.Close resolves the clean-shutdown
// marker or closes the DB).
//
// Callers must cancel the context passed to Start FIRST — the final usage
// flush runs on ctx.Done inside the event loop, and Stop waits for it, so the
// flush is captured before the marker resolves. Idempotent, and returns
// immediately when Start never ran.
//
// Stop is also terminal (Spec 080, review round 5): it marks stopped under
// startMu, so a Start that has not yet registered (production starts the
// service via `go` in lifecycle.go) becomes a no-op instead of launching
// retention/usage/persist loops after the shutdown-marker path began. If
// Start is mid-registration, acquiring startMu here blocks until every
// workersWG.Add has happened, so the Wait below cannot miss a worker.
func (s *ActivityService) Stop() {
	s.startMu.Lock()
	s.stopped = true
	started := s.started
	s.startMu.Unlock()

	// Main loop exit (closes done AFTER the shutdown flush). All workersWG.Add
	// calls happen before done closes — the loop goroutines are registered at
	// the top of Start and detection goroutines are only spawned from the event
	// loop — so Wait below cannot race an Add.
	if started {
		<-s.done
	}
	// Waited unconditionally: writes admitted through enterWrite run on OTHER
	// goroutines (a shed records its activity row inline, spec 093 FR-012) and
	// exist whether or not the event loop was ever started. Any such writer that
	// passed the stopped check above is already registered here; one arriving
	// later is turned away, so this returns only when the DB has no writer left.
	s.workersWG.Wait()

	// FR-015: the end of every session still open is recorded when the core
	// stops. No writer is left, so nothing can reopen one after this.
	if s.storage != nil {
		if _, err := s.storage.CloseOpenWorkSessions(); err != nil {
			s.logger.Warn("Failed to record work-session ends at stop", zap.Error(err))
		}
	}
}

// handleEvent processes an activity event and persists it to storage.
func (s *ActivityService) handleEvent(evt Event) {
	switch evt.Type {
	case EventTypeActivityToolCallCompleted:
		s.handleToolCallCompleted(evt)
	case EventTypeActivityToolCallRejected:
		// Persisted synchronously by RecordToolCallRejected at the rejection
		// site (spec 093 FR-012): the bus copy exists only for live subscribers,
		// and handling it here too would write the row twice.
	case EventTypeActivityPolicyDecision:
		s.handlePolicyDecision(evt)
	case EventTypeActivityQuarantineChange:
		s.handleQuarantineChange(evt)
	case EventTypeActivityToolCallStarted:
		// Started events are logged but not persisted - we wait for completion
		s.logger.Debug("Activity tool call started",
			zap.String("server_name", getStringPayload(evt.Payload, "server_name")),
			zap.String("tool_name", getStringPayload(evt.Payload, "tool_name")),
			zap.String("session_id", getStringPayload(evt.Payload, "session_id")),
			zap.String("request_id", getStringPayload(evt.Payload, "request_id")))
	// Spec 024: System lifecycle events
	case EventTypeActivitySystemStart:
		s.handleSystemStart(evt)
	case EventTypeActivitySystemStop:
		s.handleSystemStop(evt)
	case EventTypeActivityInternalToolCall:
		s.handleInternalToolCall(evt)
	case EventTypeActivityConfigChange:
		s.handleConfigChange(evt)
	case EventTypeActivityPromptGet:
		s.handlePromptGet(evt)
	case EventTypeActivityResourceRead:
		s.handleResourceRead(evt)
	case EventTypeActivityClientRequest:
		s.handleClientRequest(evt)
	// Spec 032: Tool-level quarantine events
	case EventTypeActivityToolQuarantineChange:
		s.handleToolQuarantineChange(evt)
	case EventTypeActivitySkillQuarantineChange:
		s.handleSkillQuarantineChange(evt)
	case EventTypeActivityInstructionsChange:
		s.handleInstructionsChange(evt)
	case EventTypeActivityToolTitleChange:
		s.handleToolTitleChange(evt)
	case EventTypeActivitySkillAccess:
		s.handleSkillAccess(evt)
	// Spec 077 US4: one settled activity record per server per scan replaces the
	// former per-scanner started/completed/failed storm (Spec 039).
	case EventTypeSecurityScanSettled:
		s.handleSecurityScanSettled(evt)
	default:
		// Ignore other event types
	}
}

// enterWrite admits a BBolt write that runs on a caller's goroutine rather than
// on one of this service's own loops. It reports false once shutdown has begun.
//
// The stopped check and the workersWG.Add MUST happen under the same lock Stop
// takes, and in that order: Stop marks stopped under startMu and only then
// waits on workersWG, so a writer that got in first is registered before the
// wait starts, and one that arrives later sees stopped and never touches the
// DB. Checking and registering separately would leave exactly the window where
// Stop returns — and the DB closes — with a write in flight.
//
// Callers must defer workersWG.Done() when this returns true.
func (s *ActivityService) enterWrite() bool {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.stopped {
		return false
	}
	s.workersWG.Add(1)
	return true
}

// RecordToolCallRejected persists a concurrency-limiter shed as a tool_call
// record with the dedicated "rejected" status (spec 093 FR-012). It is a
// separate path from handleToolCallCompleted because a shed has no upstream
// response, no token metrics and no intent envelope — only the rejection
// metadata an operator needs to right-size the limits.
//
// It runs SYNCHRONOUSLY on the rejecting goroutine rather than on the activity
// event loop: the event bus drops events for a subscriber that falls behind,
// and a shed burst is exactly when it does. The cost is one BBolt write on an
// error path that is already returning without calling the upstream.
//
// Spec 080 FR-010: because the write lives on someone else's goroutine, it must
// join the same shutdown barrier as every other BBolt writer this service owns.
// enterWrite registers it in workersWG under the lock Stop coordinates with, so
// a write either happens entirely before Stop returns or does not happen at all
// — it can never straddle the DB close.
func (s *ActivityService) RecordToolCallRejected(evt Event) {
	if s == nil || s.storage == nil {
		return
	}
	if !s.enterWrite() {
		return
	}
	defer s.workersWG.Done()

	serverName := getStringPayload(evt.Payload, "server_name")
	toolName := getStringPayload(evt.Payload, "tool_name")
	source := getStringPayload(evt.Payload, "source")

	activitySource := storage.ActivitySourceMCP
	if source != "" {
		activitySource = storage.ActivitySource(source)
	}

	metadata := map[string]interface{}{
		storage.MetadataKeyRejectionReason: getStringPayload(evt.Payload, "reason"),
		storage.MetadataKeyRejectionScope:  getStringPayload(evt.Payload, "scope"),
	}
	if limit := getInt64Payload(evt.Payload, "limit"); limit > 0 {
		metadata[storage.MetadataKeyRejectionLimit] = limit
	}
	if retryAfter := getInt64Payload(evt.Payload, "retry_after_ms"); retryAfter > 0 {
		metadata[storage.MetadataKeyRejectionRetryAfterMs] = retryAfter
	}

	record := &storage.ActivityRecord{
		Type:         storage.ActivityTypeToolCall,
		Source:       activitySource,
		ServerName:   serverName,
		ToolName:     toolName,
		Status:       storage.ActivityStatusRejected,
		ErrorMessage: getStringPayload(evt.Payload, "message"),
		DurationMs:   getInt64Payload(evt.Payload, "duration_ms"),
		Timestamp:    evt.Timestamp,
		RequestID:    getStringPayload(evt.Payload, "request_id"),
		Metadata:     metadata,
		// Spec 113-c FR-041: a limiter shed is mcpproxy's own refusal; nothing
		// reached the upstream. Same values callerr.Classify gives a
		// limiter.LimitError.
		ErrorClass:  "proxy_policy",
		FaultDomain: "proxy",
	}
	// A rate_limited rejection names the agent token that ran out of budget
	// (issue #1699); the concurrency sheds carry no caller and stay as they were.
	if attr := attributionFromPayload(evt.Payload); !attr.IsZero() {
		applyAttribution(record, attr)
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save rejected activity record",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.String("tool_name", toolName))
		return
	}
	if s.usage != nil {
		s.usage.Apply(record)
	}
}

// handleToolCallCompleted persists a tool call completion event.
func (s *ActivityService) handleToolCallCompleted(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	toolName := getStringPayload(evt.Payload, "tool_name")
	sessionID := getStringPayload(evt.Payload, "session_id")
	requestID := getStringPayload(evt.Payload, "request_id")
	source := getStringPayload(evt.Payload, "source")
	status := getStringPayload(evt.Payload, "status")
	errorMsg := getStringPayload(evt.Payload, "error_message")
	arguments := getMapPayload(evt.Payload, "arguments")
	response := getStringPayload(evt.Payload, "response")
	responseTruncated := getBoolPayload(evt.Payload, "response_truncated")
	// Spec 026 must keep scanning the response the agent actually received, not
	// the shortened copy that lands on the record. Truncating first would narrow
	// the detector's window from sensitive_data_detection.max_payload_size_kb
	// (1024KB by default) to activity_max_response_size (64KB), so a secret past
	// the storage cut would stop being detected with nothing to say the window
	// had moved. The detector applies its own, much larger cap to this string.
	detectionSource := response
	response, storageTruncated := s.truncateForStorage(response)
	responseTruncated = responseTruncated || storageTruncated
	durationMs := getInt64Payload(evt.Payload, "duration_ms")

	// Extract intent metadata if present (Spec 018)
	toolVariant := getStringPayload(evt.Payload, "tool_variant")
	intent := getMapPayload(evt.Payload, "intent")
	// Extract content trust metadata if present (Spec 035)
	contentTrust := getStringPayload(evt.Payload, "content_trust")
	// Spec 057 FR-011: profile slug for tool calls from a /mcp/p/<slug> URL.
	profileSlug := getStringPayload(evt.Payload, "profile")
	// Spec 084 FR-010: per-block TOON encoding decisions (nil when the feature
	// did not run, so off-mode records carry no toon_output key).
	toonOutput := getMapPayload(evt.Payload, "toon_output")
	// Spec 084 FR-007b: pre-encoding detection scan input; empty means "scan
	// response as before".
	detectionText := getStringPayload(evt.Payload, "detection_text")
	// Correlation id of the parent code_execution call (empty for a top-level
	// dispatch). First-class on the record so ?parent_id= can filter on it.
	parentID := getStringPayload(evt.Payload, "parent_id")
	// Spec 108 FR-029: typed cause of a profile-refused code_execution
	// sub-call (T166); empty for every other completion.
	blockReason := getStringPayload(evt.Payload, storage.MetadataKeyBlockReason)
	// Default source to "mcp" if not specified (backwards compatibility)
	activitySource := storage.ActivitySourceMCP
	if source != "" {
		activitySource = storage.ActivitySource(source)
	}

	// Build metadata with intent information if present
	var metadata map[string]interface{}
	if toolVariant != "" || intent != nil || contentTrust != "" || profileSlug != "" || toonOutput != nil || blockReason != "" {
		metadata = make(map[string]interface{})
		if toolVariant != "" {
			metadata["tool_variant"] = toolVariant
		}
		if intent != nil {
			metadata["intent"] = intent
		}
		// Spec 035: Tag activity with content trust level based on openWorldHint
		if contentTrust != "" {
			metadata["content_trust"] = contentTrust
		}
		// Spec 057 FR-011: top-level profile slug (NOT nested under intent), so
		// operators can correlate activity to the profile it came from.
		if profileSlug != "" {
			metadata["profile"] = profileSlug
		}
		// Spec 084 FR-010: the per-text-block encoding decision record.
		if toonOutput != nil {
			metadata["toon_output"] = toonOutput
		}
		// Both the metadata key and the first-class field, for one release,
		// the same rule handlePolicyDecision follows (data-model.md, T062).
		if blockReason != "" {
			metadata[storage.MetadataKeyBlockReason] = blockReason
		}
	}
	// The end-to-end time of the call_tool_* call that carried this dispatch
	// (ActivityCallOutcome.VariantDuration): the timeline shows this row and
	// leaves the call_tool_* mirror out, so the row keeps what it would add.
	if us, ok := evt.Payload[payloadKeyVariantDurationUs]; ok {
		if metadata == nil {
			metadata = make(map[string]interface{})
		}
		metadata[payloadKeyVariantDurationMs] = getInt64Payload(evt.Payload, payloadKeyVariantDurationMs)
		metadata[payloadKeyVariantDurationUs] = us
	}
	// Name the MCP client on the record itself, so it survives session eviction.
	metadata = s.withClientInfo(metadata, sessionID)

	// Spec 069 A1: byte sizes measured pre-truncation by the emitter.
	requestBytes := int(getInt64Payload(evt.Payload, "request_bytes"))
	responseBytes := int(getInt64Payload(evt.Payload, "response_bytes"))

	record := &storage.ActivityRecord{
		Type:              storage.ActivityTypeToolCall,
		Source:            activitySource,
		ServerName:        serverName,
		ToolName:          toolName,
		Arguments:         arguments,
		Response:          response,
		ResponseTruncated: responseTruncated,
		Status:            status,
		ErrorMessage:      errorMsg,
		DurationMs:        durationMs,
		DurationUs:        getDurationUsPayload(evt.Payload),
		Timestamp:         evt.Timestamp,
		SessionID:         sessionID,
		WorkSessionID:     s.resolveWorkSession(sessionID),
		RequestID:         requestID,
		ParentID:          parentID,
		BlockReason:       blockReason,
		Metadata:          metadata,
		RequestBytes:      requestBytes,
		ResponseBytes:     responseBytes,
		// Spec 113-c FR-044: call-error taxonomy (empty on success).
		ErrorClass:         getStringPayload(evt.Payload, payloadKeyErrorClass),
		FaultDomain:        getStringPayload(evt.Payload, payloadKeyFaultDomain),
		UpstreamHTTPStatus: int(getInt64Payload(evt.Payload, payloadKeyUpstreamHTTPStatus)),
		PolicyAdmission:    policyAdmissionFromPayload(evt.Payload),
	}
	// Spec 108 FR-029: the profile/client/token in effect when the call ran.
	applyAttribution(record, attributionFromPayload(evt.Payload))

	// Extract user identity from auth metadata injected into arguments (server edition)
	if arguments != nil {
		if userID, ok := arguments["_auth_user_id"].(string); ok && userID != "" {
			record.UserID = userID
		}
		if userEmail, ok := arguments["_auth_user_email"].(string); ok && userEmail != "" {
			record.UserEmail = userEmail
		}
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save activity record",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.String("tool_name", toolName))
	} else {
		s.logger.Debug("Activity record saved",
			zap.String("id", record.ID),
			zap.String("server_name", serverName),
			zap.String("tool_name", toolName),
			zap.String("status", status))

		// Fold the persisted call into the usage aggregate (Spec 069 A2). Done
		// only on save success so the in-memory rollup stays consistent with a
		// cold-start rebuild that re-scans persisted records.
		if s.usage != nil {
			s.usage.Apply(record)
		}

		// Run async sensitive data detection (Spec 026). Tracked in workersWG:
		// it updates the record's metadata in BBolt, so Stop must await it.
		// Spec 084 FR-007b: when the TOON seam supplied a pre-encoding
		// detection_text, scan THAT instead of the (possibly TOON-encoded)
		// agent-facing response — finding parity with the feature off. Empty
		// detection_text (feature off, non-call_tool_* paths) keeps today's
		// behavior byte-for-byte.
		if s.detector != nil {
			scanText := detectionSource
			if detectionText != "" {
				scanText = detectionText
			}
			s.workersWG.Add(1)
			go func() {
				defer s.workersWG.Done()
				s.runAsyncDetection(record, arguments, scanText)
			}()
		}
	}
}

// handlePolicyDecision persists a policy decision event.
func (s *ActivityService) handlePolicyDecision(evt Event) {
	if evt.Payload[payloadKeyPersisted] == true {
		// A rule refusal: RecordPolicyRuleRefusal wrote the row before the
		// event (Spec 149 R10); the event is for live subscribers only.
		return
	}
	serverName := getStringPayload(evt.Payload, "server_name")
	toolName := getStringPayload(evt.Payload, "tool_name")
	sessionID := getStringPayload(evt.Payload, "session_id")
	decision := getStringPayload(evt.Payload, "decision")
	reason := getStringPayload(evt.Payload, "reason")

	metadata := map[string]interface{}{
		"decision": decision,
		"reason":   reason,
	}
	blockReason := getStringPayload(evt.Payload, storage.MetadataKeyBlockReason)
	if blockReason != "" {
		metadata[storage.MetadataKeyBlockReason] = blockReason
	}
	record := &storage.ActivityRecord{
		Type:       storage.ActivityTypePolicyDecision,
		ServerName: serverName,
		ToolName:   toolName,
		Status:     decision,
		Metadata:   s.withClientInfo(metadata, sessionID),
		Timestamp:  evt.Timestamp,
		SessionID:  sessionID,
		// Copied straight from the event so the persisted record and the SSE
		// event a client already saw share one identity (spec 090). Absent on
		// pre-090 payloads, which stays absent rather than becoming "".
		RequestID:     getStringPayload(evt.Payload, "request_id"),
		WorkSessionID: s.resolveWorkSession(sessionID),
		// Spec 108 T062: first-class beside the metadata key (both written for
		// one release). Display only; no filter reads it.
		BlockReason: blockReason,
	}
	applyAttribution(record, attributionFromPayload(evt.Payload))

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save policy decision activity",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.String("decision", decision))
		return
	}

	// Fold blocked attempts into the usage aggregate (Spec 069 A2). Apply
	// ignores non-blocked decisions, so passing every policy decision is safe.
	// Done only on save success so the in-memory rollup stays consistent with a
	// cold-start rebuild that re-scans persisted records.
	if s.usage != nil {
		s.usage.Apply(record)
	}
}

// handleQuarantineChange persists a quarantine change event.
func (s *ActivityService) handleQuarantineChange(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	quarantined := getBoolPayload(evt.Payload, "quarantined")
	reason := getStringPayload(evt.Payload, "reason")

	status := "enabled"
	if quarantined {
		status = "quarantined"
	}

	metadata := map[string]interface{}{
		"quarantined": quarantined,
		"reason":      reason,
	}
	copyActorMetadata(evt.Payload, metadata)

	record := &storage.ActivityRecord{
		Type:       storage.ActivityTypeQuarantineChange,
		ServerName: serverName,
		Status:     status,
		Metadata:   metadata,
		Timestamp:  evt.Timestamp,
		RequestID:  getStringPayload(evt.Payload, "request_id"),
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save quarantine change activity",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.Bool("quarantined", quarantined))
	}
}

// handleSystemStart persists a system start event (Spec 024).
func (s *ActivityService) handleSystemStart(evt Event) {
	version := getStringPayload(evt.Payload, "version")
	listenAddress := getStringPayload(evt.Payload, "listen_address")
	startupDurationMs := getInt64Payload(evt.Payload, "startup_duration_ms")
	configPath := getStringPayload(evt.Payload, "config_path")

	record := &storage.ActivityRecord{
		Type:   storage.ActivityTypeSystemStart,
		Source: storage.ActivitySourceAPI, // System events come from the API server
		Status: "success",
		Metadata: map[string]interface{}{
			"version":             version,
			"listen_address":      listenAddress,
			"startup_duration_ms": startupDurationMs,
			"config_path":         configPath,
		},
		Timestamp: evt.Timestamp,
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save system start activity",
			zap.Error(err),
			zap.String("version", version))
	} else {
		s.logger.Info("System start activity recorded",
			zap.String("id", record.ID),
			zap.String("version", version),
			zap.Int64("startup_duration_ms", startupDurationMs))
	}
}

// handleSystemStop persists a system stop event (Spec 024).
func (s *ActivityService) handleSystemStop(evt Event) {
	reason := getStringPayload(evt.Payload, "reason")
	signal := getStringPayload(evt.Payload, "signal")
	uptimeSeconds := getInt64Payload(evt.Payload, "uptime_seconds")
	errorMsg := getStringPayload(evt.Payload, "error_message")

	status := "success"
	if errorMsg != "" {
		status = "error"
	}

	record := &storage.ActivityRecord{
		Type:         storage.ActivityTypeSystemStop,
		Source:       storage.ActivitySourceAPI,
		Status:       status,
		ErrorMessage: errorMsg,
		Metadata: map[string]interface{}{
			"reason":         reason,
			"signal":         signal,
			"uptime_seconds": uptimeSeconds,
		},
		Timestamp: evt.Timestamp,
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save system stop activity",
			zap.Error(err),
			zap.String("reason", reason))
	} else {
		s.logger.Info("System stop activity recorded",
			zap.String("id", record.ID),
			zap.String("reason", reason),
			zap.Int64("uptime_seconds", uptimeSeconds))
	}
}

// handleInternalToolCall persists an internal tool call event (Spec 024).
func (s *ActivityService) handleInternalToolCall(evt Event) {
	internalToolName := getStringPayload(evt.Payload, "internal_tool_name")
	targetServer := getStringPayload(evt.Payload, "target_server")
	targetTool := getStringPayload(evt.Payload, "target_tool")
	toolVariant := getStringPayload(evt.Payload, "tool_variant")
	sessionID := getStringPayload(evt.Payload, "session_id")
	requestID := getStringPayload(evt.Payload, "request_id")
	status := getStringPayload(evt.Payload, "status")
	errorMsg := getStringPayload(evt.Payload, "error_message")
	durationMs := getInt64Payload(evt.Payload, "duration_ms")
	intent := getMapPayload(evt.Payload, "intent")
	arguments := getMapPayload(evt.Payload, "arguments")

	// Extract response - can be various types, convert to string
	var responseStr string
	if resp := evt.Payload["response"]; resp != nil {
		switch r := resp.(type) {
		case string:
			responseStr = r
		default:
			// Convert to JSON for other types
			if jsonBytes, err := json.Marshal(r); err == nil {
				responseStr = string(jsonBytes)
			}
		}
	}

	// Extract content trust metadata if present (Spec 035)
	contentTrust := getStringPayload(evt.Payload, "content_trust")

	// Spec 103: the recorded response can be larger than the one the agent
	// received (retrieve_tools stores the full pre-truncation text). Carry the
	// flag onto the record so a cost recomputation can exclude it instead of
	// tokenizing text the agent never paid for.
	responseTruncated := getBoolPayload(evt.Payload, "response_truncated")
	// Truncate the stored text but deliberately do NOT touch responseTruncated.
	// On an internal record that flag has one specific meaning for cost:
	// "the agent received LESS than ResponseBytes, so exclude the row"
	// (truncatedBuiltinOverstatesDelivery, and bench/replaycorpus). A built-in
	// that was cut only on the way into the log was still delivered whole with
	// an honest ResponseBytes, so setting the flag here would drop it from
	// delivered traffic. The "...[truncated]" suffix still marks the stored text.
	detectionSource := responseStr
	responseStr, _ = s.truncateForStorage(responseStr)

	// Spec 103: pre-truncation sizes, emitted for built-ins as well as upstream
	// dispatches. 0 stays UNKNOWN rather than free.
	internalRequestBytes := int(getInt64Payload(evt.Payload, "request_bytes"))
	internalResponseBytes := int(getInt64Payload(evt.Payload, "response_bytes"))

	metadata := map[string]interface{}{
		"internal_tool_name": internalToolName,
	}
	if targetServer != "" {
		metadata["target_server"] = targetServer
	}
	if targetTool != "" {
		metadata["target_tool"] = targetTool
	}
	if toolVariant != "" {
		metadata["tool_variant"] = toolVariant
	}
	if intent != nil {
		metadata["intent"] = intent
	}
	// Spec 035: Tag activity with content trust level based on openWorldHint
	if contentTrust != "" {
		metadata["content_trust"] = contentTrust
	}
	// Name the MCP client on the record itself, so it survives session eviction.
	// retrieve_tools calls arrive here, and they are the bulk of session-bearing
	// activity — without this they would be the rows left showing a bare id.
	metadata = s.withClientInfo(metadata, sessionID)

	record := &storage.ActivityRecord{
		Type:              storage.ActivityTypeInternalToolCall,
		Source:            storage.ActivitySourceMCP,
		ToolName:          internalToolName,
		ServerName:        targetServer,
		Arguments:         arguments,
		Response:          responseStr,
		Status:            status,
		ErrorMessage:      errorMsg,
		DurationMs:        durationMs,
		DurationUs:        getDurationUsPayload(evt.Payload),
		Metadata:          metadata,
		Timestamp:         evt.Timestamp,
		SessionID:         sessionID,
		WorkSessionID:     s.resolveWorkSession(sessionID),
		RequestID:         requestID,
		ResponseTruncated: responseTruncated,
		RequestBytes:      internalRequestBytes,
		ResponseBytes:     internalResponseBytes,
	}
	applyAttribution(record, attributionFromPayload(evt.Payload))

	// Extract user identity from auth metadata injected into arguments (server edition)
	if arguments != nil {
		if userID, ok := arguments["_auth_user_id"].(string); ok && userID != "" {
			record.UserID = userID
		}
		if userEmail, ok := arguments["_auth_user_email"].(string); ok && userEmail != "" {
			record.UserEmail = userEmail
		}
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save internal tool call activity",
			zap.Error(err),
			zap.String("internal_tool_name", internalToolName))
	} else {
		s.logger.Debug("Internal tool call activity recorded",
			zap.String("id", record.ID),
			zap.String("internal_tool_name", internalToolName),
			zap.String("status", status))

		// Fold into the usage aggregate so the timeline matches the glance.
		// Without this the LIVE aggregate skipped every built-in call while a
		// cold-start rebuild (which re-scans persisted records through the same
		// Apply) counted them — so the histogram silently changed shape on
		// restart. Apply itself decides what is admissible: call_tool_* records
		// are dropped there, because the direct dispatch already emitted a
		// paired tool_call.
		if s.usage != nil {
			s.usage.Apply(record)
		}
		// A script can receive or generate sensitive data without any upstream
		// call. Scan its parent record too, using the pre-storage response.
		if internalToolName == "code_execution" && s.detector != nil {
			s.workersWG.Add(1)
			go func() {
				defer s.workersWG.Done()
				s.runAsyncDetection(record, arguments, detectionSource)
			}()
		}
	}
}

// handlePromptGet persists an upstream prompts/get completion (Finding F10).
// Mirrors handleInternalToolCall (server + prompt name, arguments, response,
// status, duration, request-id) and additionally runs the sensitive-data
// detector over the prompt arguments and returned content, which — being
// upstream-controlled — carry the same injection/secret risk a tool response does.
func (s *ActivityService) handlePromptGet(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	promptName := getStringPayload(evt.Payload, "prompt_name")
	sessionID := getStringPayload(evt.Payload, "session_id")
	requestID := getStringPayload(evt.Payload, "request_id")
	status := getStringPayload(evt.Payload, "status")
	errorMsg := getStringPayload(evt.Payload, "error_message")
	durationMs := getInt64Payload(evt.Payload, "duration_ms")
	arguments := getMapPayload(evt.Payload, "arguments")

	// Response can be a *mcp.GetPromptResult (or any type) — marshal to JSON,
	// exactly as handleInternalToolCall does.
	var responseStr string
	if resp := evt.Payload["response"]; resp != nil {
		switch r := resp.(type) {
		case string:
			responseStr = r
		default:
			if jsonBytes, err := json.Marshal(r); err == nil {
				responseStr = string(jsonBytes)
			}
		}
	}

	// Name the MCP client on the record so it survives session eviction.
	metadata := s.withClientInfo(nil, sessionID)

	// Same as the tool path: scan before the storage cut, or the detector's
	// window shrinks to activity_max_response_size.
	detectionSource := responseStr
	responseStr, promptTruncated := s.truncateForStorage(responseStr)

	record := &storage.ActivityRecord{
		Type:              storage.ActivityTypePromptGet,
		Source:            storage.ActivitySourceMCP,
		ServerName:        serverName,
		ToolName:          promptName,
		Arguments:         arguments,
		Response:          responseStr,
		ResponseTruncated: promptTruncated,
		Status:            status,
		ErrorMessage:      errorMsg,
		DurationMs:        durationMs,
		DurationUs:        getDurationUsPayload(evt.Payload),
		Timestamp:         evt.Timestamp,
		SessionID:         sessionID,
		WorkSessionID:     s.resolveWorkSession(sessionID),
		RequestID:         requestID,
		Metadata:          metadata,
	}
	applyAttribution(record, attributionFromPayload(evt.Payload))

	// Server-edition identity, mirroring the tool path.
	if arguments != nil {
		if userID, ok := arguments["_auth_user_id"].(string); ok && userID != "" {
			record.UserID = userID
		}
		if userEmail, ok := arguments["_auth_user_email"].(string); ok && userEmail != "" {
			record.UserEmail = userEmail
		}
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save prompt get activity",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.String("prompt_name", promptName))
		return
	}
	s.logger.Debug("Prompt get activity recorded",
		zap.String("id", record.ID),
		zap.String("server_name", serverName),
		zap.String("prompt_name", promptName),
		zap.String("status", status))

	// Sensitive-data detection (Spec 026), tracked in workersWG like the tool path.
	if s.detector != nil {
		s.workersWG.Add(1)
		go func() {
			defer s.workersWG.Done()
			s.runAsyncDetection(record, arguments, detectionSource)
		}()
	}
}

// handleConfigChange persists a config change event (Spec 024).
func (s *ActivityService) handleConfigChange(evt Event) {
	action := getStringPayload(evt.Payload, "action")
	affectedEntity := getStringPayload(evt.Payload, "affected_entity")
	source := getStringPayload(evt.Payload, "source")

	var activitySource storage.ActivitySource
	switch source {
	case "cli":
		activitySource = storage.ActivitySourceCLI
	case "mcp":
		activitySource = storage.ActivitySourceMCP
	default:
		activitySource = storage.ActivitySourceAPI
	}

	metadata := map[string]interface{}{
		"action":          action,
		"affected_entity": affectedEntity,
	}
	if changedFields := getSlicePayload(evt.Payload, "changed_fields"); len(changedFields) > 0 {
		metadata["changed_fields"] = changedFields
	}
	if prevValues := getMapPayload(evt.Payload, "previous_values"); prevValues != nil {
		metadata["previous_values"] = prevValues
	}
	if newValues := getMapPayload(evt.Payload, "new_values"); newValues != nil {
		metadata["new_values"] = newValues
	}
	// Spec 116 PR2: a removal records what its purge deleted.
	if purged := getMapPayload(evt.Payload, "purged"); purged != nil {
		metadata["purged"] = purged
	}
	copyActorMetadata(evt.Payload, metadata)

	record := &storage.ActivityRecord{
		Type:       storage.ActivityTypeConfigChange,
		Source:     activitySource,
		ServerName: affectedEntity,
		Status:     "success",
		Metadata:   metadata,
		Timestamp:  evt.Timestamp,
		RequestID:  getStringPayload(evt.Payload, "request_id"),
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save config change activity",
			zap.Error(err),
			zap.String("action", action),
			zap.String("affected_entity", affectedEntity))
	} else {
		s.logger.Info("Config change activity recorded",
			zap.String("id", record.ID),
			zap.String("action", action),
			zap.String("affected_entity", affectedEntity))
	}
}

// copyActorMetadata copies the caller identity an administrative event carries
// (issue #1698; stamped by stampActor) into the record's metadata under the
// profile_change keys. A payload without an actor leaves the metadata as it
// was, so rows written before this change and rows for changes with no caller
// (file reload, admission gate) keep their shape.
func copyActorMetadata(payload, metadata map[string]interface{}) {
	for _, key := range []string{"actor_kind", "actor_name", "surface"} {
		if v := getStringPayload(payload, key); v != "" {
			metadata[key] = v
		}
	}
}

// Helper functions to extract payload values safely

func getStringPayload(payload map[string]any, key string) string {
	if v, ok := payload[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func getBoolPayload(payload map[string]any, key string) bool {
	if v, ok := payload[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

func getInt64Payload(payload map[string]any, key string) int64 {
	if v, ok := payload[key]; ok {
		switch n := v.(type) {
		case int64:
			return n
		case int:
			return int64(n)
		case float64:
			return int64(n)
		}
	}
	return 0
}

// getSeverityCountsPayload reads a {severity: count} rollup out of an event
// payload, whichever concrete map the producer used: map[string]int (the
// in-process path, from scanCallbackAdapter.OnScanCompleted) or the
// map[string]interface{} a JSON round-trip would produce, with numbers arriving
// as float64. ok reports whether the KEY was present, which is a different
// question from whether the rollup is empty — an empty rollup is a clean scan,
// an absent one is silence.
func getSeverityCountsPayload(payload map[string]any, key string) (map[string]interface{}, bool) {
	raw, present := payload[key]
	if !present || raw == nil {
		return nil, false
	}

	switch counts := raw.(type) {
	case map[string]int:
		out := make(map[string]interface{}, len(counts))
		for severity, count := range counts {
			out[severity] = count
		}
		return out, true
	case map[string]interface{}:
		return counts, true
	default:
		return nil, false
	}
}

func getMapPayload(payload map[string]any, key string) map[string]interface{} {
	if v, ok := payload[key]; ok {
		if m, ok := v.(map[string]interface{}); ok {
			return m
		}
		// Also handle map[string]any which is an alias
		if m, ok := v.(map[string]any); ok {
			return m
		}
	}
	return nil
}

func getSlicePayload(payload map[string]any, key string) []string {
	if v, ok := payload[key]; ok {
		if s, ok := v.([]string); ok {
			return s
		}
		// Also handle []interface{} and convert to []string
		if arr, ok := v.([]interface{}); ok {
			result := make([]string, 0, len(arr))
			for _, item := range arr {
				if str, ok := item.(string); ok {
					result = append(result, str)
				}
			}
			return result
		}
		if arr, ok := v.([]any); ok {
			result := make([]string, 0, len(arr))
			for _, item := range arr {
				if str, ok := item.(string); ok {
					result = append(result, str)
				}
			}
			return result
		}
	}
	return nil
}

// runAsyncDetection performs sensitive data detection asynchronously (Spec 026).
// It scans tool call arguments and responses for sensitive data, then updates
// the activity record metadata with the detection results and emits an event.
func (s *ActivityService) runAsyncDetection(record *storage.ActivityRecord, arguments map[string]interface{}, response string) {
	if s.detector == nil {
		return
	}
	recordID := record.ID

	// Convert arguments to JSON string for scanning
	var argsStr string
	if arguments != nil {
		if argsBytes, err := json.Marshal(arguments); err == nil {
			argsStr = string(argsBytes)
		}
	}

	// Run the detection scan
	result := s.detector.Scan(argsStr, response)

	// Only update the record if something was detected
	if result.Detected {
		s.logger.Info("Sensitive data detected in tool call",
			zap.String("record_id", recordID),
			zap.Int("detection_count", len(result.Detections)),
			zap.Int64("scan_duration_ms", result.ScanDurationMs))

		// Convert result to metadata format
		detectionMeta := map[string]interface{}{
			"sensitive_data_detection": map[string]interface{}{
				"detected":         result.Detected,
				"detection_count":  len(result.Detections),
				"detections":       result.Detections,
				"scan_duration_ms": result.ScanDurationMs,
				"truncated":        result.Truncated,
			},
		}

		// Update the activity record metadata
		if err := s.storage.UpdateActivityMetadata(recordID, detectionMeta); err != nil {
			s.logger.Error("Failed to update activity metadata with detection results",
				zap.Error(err),
				zap.String("record_id", recordID))
		}

		// Emit sensitive_data.detected event (Spec 026)
		if s.eventEmitter != nil {
			// Extract max severity and unique detection types
			maxSeverity := s.extractMaxSeverity(result.Detections)
			detectionTypes := s.extractDetectionTypes(result.Detections)

			s.eventEmitter.EmitSensitiveDataDetected(
				recordID,
				record.Type,
				len(result.Detections),
				maxSeverity,
				detectionTypes,
				record.ServerName,
			)
		}
	} else {
		s.logger.Debug("No sensitive data detected in tool call",
			zap.String("record_id", recordID),
			zap.Int64("scan_duration_ms", result.ScanDurationMs))
	}
}

// extractMaxSeverity returns the highest severity level from a list of detections.
// Severity order: critical > high > medium > low
func (s *ActivityService) extractMaxSeverity(detections []security.Detection) string {
	severityOrder := map[string]int{
		"critical": 4,
		"high":     3,
		"medium":   2,
		"low":      1,
	}

	maxSeverity := ""
	maxOrder := 0

	for _, d := range detections {
		order, exists := severityOrder[d.Severity]
		if exists && order > maxOrder {
			maxOrder = order
			maxSeverity = d.Severity
		}
	}

	if maxSeverity == "" && len(detections) > 0 {
		// Fallback to first detection's severity if none matched
		maxSeverity = detections[0].Severity
	}

	return maxSeverity
}

// handleToolQuarantineChange persists a tool quarantine state change event (Spec 032).
func (s *ActivityService) handleToolQuarantineChange(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	toolName := getStringPayload(evt.Payload, "tool_name")
	action := getStringPayload(evt.Payload, "action")
	metadataStr := getStringPayload(evt.Payload, "metadata")

	// Parse metadata from JSON string
	var metadata map[string]interface{}
	if metadataStr != "" {
		if err := json.Unmarshal([]byte(metadataStr), &metadata); err != nil {
			s.logger.Debug("Failed to parse tool quarantine metadata",
				zap.Error(err))
			metadata = map[string]interface{}{
				"action":    action,
				"tool_name": toolName,
			}
		}
	} else {
		metadata = map[string]interface{}{
			"action":    action,
			"tool_name": toolName,
		}
	}

	record := &storage.ActivityRecord{
		Type:       storage.ActivityTypeToolQuarantineChange,
		ServerName: serverName,
		ToolName:   toolName,
		Status:     action,
		Metadata:   metadata,
		Timestamp:  evt.Timestamp,
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save tool quarantine activity",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.String("tool_name", toolName),
			zap.String("action", action))
	}
}

// handleToolTitleChange persists a tool title decision (Spec 137 FR-010a):
// tool_title_approved or tool_title_withheld, administrator-only.
func (s *ActivityService) handleToolTitleChange(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	toolName := getStringPayload(evt.Payload, "tool_name")
	activityType := storage.ActivityType(getStringPayload(evt.Payload, "activity_type"))
	if activityType != storage.ActivityTypeToolTitleApproved && activityType != storage.ActivityTypeToolTitleWithheld {
		return
	}
	metadata, _ := evt.Payload["metadata"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
	}
	status := "withheld"
	if activityType == storage.ActivityTypeToolTitleApproved {
		status = "approved"
	}
	record := &storage.ActivityRecord{
		Type:       activityType,
		ServerName: serverName,
		ToolName:   toolName,
		Status:     status,
		Metadata:   metadata,
		Timestamp:  evt.Timestamp,
	}
	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save tool title activity",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.String("tool_name", toolName))
	}
}

// handleSkillQuarantineChange persists a skill approval state change (Spec 125).
func (s *ActivityService) handleSkillQuarantineChange(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	action := getStringPayload(evt.Payload, "action")
	metadata := map[string]interface{}{
		"action":        action,
		"skill":         getStringPayload(evt.Payload, "skill"),
		"skill_uri":     getStringPayload(evt.Payload, "skill_uri"),
		"previous_hash": getStringPayload(evt.Payload, "previous_hash"),
		"current_hash":  getStringPayload(evt.Payload, "current_hash"),
		"reason":        getStringPayload(evt.Payload, "reason"),
		"approved_by":   getStringPayload(evt.Payload, "approved_by"),
	}
	copyActorMetadata(evt.Payload, metadata)

	record := &storage.ActivityRecord{
		Type:       storage.ActivityTypeSkillQuarantineChange,
		ServerName: serverName,
		Status:     action,
		Metadata:   metadata,
		Timestamp:  evt.Timestamp,
		RequestID:  getStringPayload(evt.Payload, "request_id"),
	}
	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save skill quarantine activity",
			zap.Error(err),
			zap.String("server_name", serverName),
			zap.String("skill", getStringPayload(evt.Payload, "skill")),
			zap.String("action", action))
	}
}

// handleInstructionsChange persists an upstream instructions change (Spec 146).
func (s *ActivityService) handleInstructionsChange(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	action := getStringPayload(evt.Payload, "action")
	metadata := map[string]interface{}{
		"action":        action,
		"previous_hash": getStringPayload(evt.Payload, "previous_hash"),
		"current_hash":  getStringPayload(evt.Payload, "current_hash"),
		"reason":        getStringPayload(evt.Payload, "reason"),
		"approved_by":   getStringPayload(evt.Payload, "approved_by"),
	}
	copyActorMetadata(evt.Payload, metadata)
	record := &storage.ActivityRecord{
		Type:       storage.ActivityTypeInstructionsChange,
		ServerName: serverName,
		Status:     action,
		Metadata:   metadata,
		Timestamp:  evt.Timestamp,
		RequestID:  getStringPayload(evt.Payload, "request_id"),
	}
	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save instructions activity", zap.Error(err),
			zap.String("server_name", serverName), zap.String("action", action))
	}
}

// handleSecurityScanStarted records a security scan start event (Spec 039).
// handleSecurityScanSettled records the single settled scan result per server
// per scan (Spec 077 US4, MCP-2207). It replaces the former started/completed/
// failed handlers so the activity log carries one entry per scan instead of a
// per-scanner storm.
func (s *ActivityService) handleSecurityScanSettled(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	scanStatus := getStringPayload(evt.Payload, "status")
	errMsg := getStringPayload(evt.Payload, "error")

	metadata := map[string]interface{}{}
	// The producer (Runtime.publishScanSettled) puts a map[string]int in the
	// payload, so the map[string]interface{} assertion getMapPayload does never
	// matched and the summary was dropped from EVERY scan record ever written.
	// Nothing noticed because nothing rendered it; the Activity drawer for a
	// scan row now does (audit finding F25, #1046), and it distinguishes an
	// EMPTY summary — a scan that genuinely found nothing — from an ABSENT one,
	// which is not evidence of anything. Getting that distinction right requires
	// the empty map to survive, so this reads the concrete type and keeps the
	// key even when there is nothing in it.
	if findingsSummary, ok := getSeverityCountsPayload(evt.Payload, "findings_summary"); ok {
		metadata["findings_summary"] = findingsSummary
	}

	if errMsg != "" {
		// Provenance of the error text (Spec 137 FR-020a). Absent = unmarked.
		metadata["job_id"] = getStringPayload(evt.Payload, "job_id")
		titleFree, _ := evt.Payload["input_title_free"].(bool)
		metadata["input_title_free"] = titleFree
	}

	// Map the scan's terminal state onto the activity record status.
	status := "success"
	if scanStatus == "failed" {
		status = "error"
	}

	record := &storage.ActivityRecord{
		Type:         storage.ActivityTypeSecurityScan,
		Source:       storage.ActivitySourceInternal,
		ServerName:   serverName,
		ToolName:     "security_scan",
		Status:       status,
		ErrorMessage: errMsg,
		Timestamp:    evt.Timestamp,
		Metadata:     metadata,
	}

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save settled security scan activity",
			zap.String("server", serverName),
			zap.Error(err))
	}
}

// extractDetectionTypes returns a unique list of detection types from a list of detections.
func (s *ActivityService) extractDetectionTypes(detections []security.Detection) []string {
	seen := make(map[string]struct{})
	types := make([]string, 0, len(detections))

	for _, d := range detections {
		if _, exists := seen[d.Type]; !exists {
			seen[d.Type] = struct{}{}
			types = append(types, d.Type)
		}
	}

	return types
}
