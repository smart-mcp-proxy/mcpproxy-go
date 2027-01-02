package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// Spec 137 PR-2: display-text review of tool titles.
//
// A tool has two titles an agent can read: the top-level title and
// annotations.title. Neither is part of the contract (the approval hash, the
// contract scan, the Spec 120 structural gate); each has its own approved and
// live value on the approval record. A title is EMITTED to agents only when
// the live value is valid and equals the approved value, and the current
// process has observed the tool and is not suppressing it (FR-008). An
// unapproved title is withheld, never the tool (D2).
//
// The approval record is the only title authority. The caches (StateView,
// the search index, the direct catalog) are stripped of titles where they are
// written and every agent surface asks EmittedToolTitles when it builds a
// response, so a surface this code does not know about serves no title
// rather than an unreviewed one.

// titleFieldKind names the two title fields in activity rows.
const (
	titleFieldTop         = "title"
	titleFieldAnnotations = "annotations.title"
)

// Title approval provenance (tool_title_approved.by).
const (
	titleApprovedByAuto     = "auto"
	titleApprovedByScan     = "scan"
	titleApprovedByReviewer = "reviewer"
)

// reasonToolTitlesChanged is the servers.changed reason for a change of the
// titles agents see. emitServersChanged also reports it to the title
// republisher, so a dropped event does not lose it.
const reasonToolTitlesChanged = "tool_titles_changed"

// reasonToolListingChanged is the servers.changed reason for a change of the
// other listing extras (icons, _meta, defer_loading, task_support) of an
// otherwise unchanged server. It is delivered like a title change, so a
// dropped event does not leave agents the old values (Spec 137 SC-006).
const reasonToolListingChanged = "tool_listing_changed"

// listingExtrasChangedHeld reports whether tools carry other listing extras
// than serverName's last published inventory. A tool either side does not list
// counts as having none. Titles are not covered. The caller holds the server's
// approval lock and has not published tools yet.
func (r *Runtime) listingExtrasChangedHeld(serverName string, tools []*config.ToolMetadata) bool {
	before, _, _ := r.lastGoodSnapshotWithCapture(serverName)
	digests := make(map[string]string, len(before))
	for _, t := range before {
		if d := toollisting.ListingDigest(t.Listing); d != "" {
			digests[config.RawToolName(t)] = d
		}
	}
	for _, t := range tools {
		name := config.RawToolName(t)
		if toollisting.ListingDigest(t.Listing) != digests[name] {
			return true
		}
		delete(digests, name)
	}
	return len(digests) > 0
}

// SetTitleRepublisher installs the MCP layer's listener for title changes
// (Spec 137 FR-017a): changed is false after each fresh listing
// of the server was applied, whatever its titles. It is called with the server's approval lock held, so it
// must not block.
func (r *Runtime) SetTitleRepublisher(f func(server string, changed bool)) {
	if f == nil {
		r.titleRepublisher.Store(nil)
		return
	}
	r.titleRepublisher.Store(&f)
}

func (r *Runtime) reportTitles(server string, changed bool) {
	if f := r.titleRepublisher.Load(); f != nil {
		(*f)(server, changed)
	}
}

// titleGateState is the process-local half of FR-008/FR-010b: which tools
// this process has observed (per server incarnation) and which are suppressed
// after a failed title write. Each server has its own gate (FR-008: one
// per-server title lock): its mu is held for writing by every title record
// write and every suppression change of that server, and for reading by the
// projections across their record read, so a reader never combines an old
// record with a newer suppression state, and a long title approval on one
// server never stalls another server's discovery. A server's gate is taken
// after its approval lock, never the other way round, and never two at once.
type titleGateState struct {
	mapMu   sync.Mutex
	servers map[string]*titleServerGate
}

// titleServerGate is one server's title lock and the state it guards.
type titleServerGate struct {
	mu         sync.RWMutex
	observed   map[string]int64
	suppressed map[string]struct{}
	// showing: observed tools whose stored record had an emitted title at
	// its last title write or capture. It only decides whether withdrawing
	// an observation changes what agents see; a stale entry errs towards
	// one extra listing notification.
	showing map[string]struct{}
}

// gate returns server's gate, creating it on first use. The gate is never
// removed (a purge clears its state), so every caller locks the same mutex.
func (s *titleGateState) gate(server string) *titleServerGate {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	if s.servers == nil {
		s.servers = make(map[string]*titleServerGate)
	}
	g := s.servers[server]
	if g == nil {
		g = &titleServerGate{}
		s.servers[server] = g
	}
	return g
}

// observedLocked is server's observation map (nil when empty). Caller holds
// the server's gate.
func (s *titleGateState) observedLocked(server string) map[string]int64 {
	return s.gate(server).observed
}

// suppressedSetLocked is server's suppression set (nil when empty). Caller
// holds the server's gate.
func (s *titleGateState) suppressedSetLocked(server string) map[string]struct{} {
	return s.gate(server).suppressed
}

// clearLocked drops every observation and suppression of server. Caller
// holds the server's gate.
func (s *titleGateState) clearLocked(server string, suppressions bool) {
	g := s.gate(server)
	g.observed = nil
	g.showing = nil
	if suppressions {
		g.suppressed = nil
	}
}

func (s *titleGateState) observeLocked(server, tool string, inc int64) {
	g := s.gate(server)
	if g.observed == nil {
		g.observed = make(map[string]int64)
	}
	g.observed[tool] = inc
}

// noteShowingLocked records whether rec (just written or captured) emits a
// title. Caller holds the server's gate.
func (s *titleGateState) noteShowingLocked(rec *storage.ToolApprovalRecord) {
	g := s.gate(rec.ServerName)
	if top, ann := emittedOf(rec); top != "" || ann != "" {
		if g.showing == nil {
			g.showing = make(map[string]struct{})
		}
		g.showing[rec.ToolName] = struct{}{}
		return
	}
	delete(g.showing, rec.ToolName)
}

// unobserveLocked drops tool's observation. Caller holds the server's gate.
func (s *titleGateState) unobserveLocked(server, tool string) {
	g := s.gate(server)
	delete(g.observed, tool)
	delete(g.showing, tool)
}

// showingLocked reports whether tool's last known record emitted a title.
func (s *titleGateState) showingLocked(server, tool string) bool {
	_, ok := s.gate(server).showing[tool]
	return ok
}

func (s *titleGateState) setSuppressedLocked(server, tool string, on bool) {
	g := s.gate(server)
	if on {
		if g.suppressed == nil {
			g.suppressed = make(map[string]struct{})
		}
		g.suppressed[tool] = struct{}{}
		return
	}
	delete(g.suppressed, tool)
}

func (s *titleGateState) suppressedLocked(server, tool string) bool {
	_, ok := s.gate(server).suppressed[tool]
	return ok
}

// servableLocked: observed by this process at the server's current
// incarnation and not suppressed.
func (s *titleGateState) servableLocked(server, tool string, inc int64) bool {
	got, ok := s.gate(server).observed[tool]
	return ok && got == inc && !s.suppressedLocked(server, tool)
}

// liveTitles are the two live titles of a captured tool.
type liveTitles struct {
	top, ann               string
	topInvalid, annInvalid *storage.TitleInvalid
}

// liveTitlesOf reads the captured titles. annotations.title is normalised
// again (idempotent on a value discovery already normalised) so a producer
// that skipped normalisation cannot carry an unchecked value past this point.
func liveTitlesOf(tool *config.ToolMetadata) liveTitles {
	var lt liveTitles
	if tool == nil {
		return lt
	}
	if tool.Listing != nil {
		lt.top, lt.topInvalid = tool.Listing.Title, tool.Listing.TitleInvalid
		lt.annInvalid = tool.Listing.AnnotationsTitleInvalid
		if lt.top != "" {
			lt.top, lt.topInvalid = toollisting.NormalizeTitle(lt.top, tool.Name)
		}
	}
	if tool.Annotations != nil && tool.Annotations.Title != "" {
		lt.ann, lt.annInvalid = toollisting.NormalizeTitle(tool.Annotations.Title, tool.Name)
	}
	return lt
}

// contractViewOf returns tool as the contract path sees it: annotations
// without a title (FR-010b). The approval hash never covered titles; this
// also keeps title text out of every contract comparison and contract write.
// The returned value shares everything else with tool.
func contractViewOf(tool *config.ToolMetadata) *config.ToolMetadata {
	if tool == nil || tool.Annotations == nil || tool.Annotations.Title == "" {
		return tool
	}
	view := *tool
	view.Annotations = cloneToolAnnotations(tool.Annotations)
	view.Annotations.Title = ""
	return &view
}

// titleFreeAnnotations returns a copy of a without its title (nil-safe; a is
// never mutated).
func titleFreeAnnotations(a *config.ToolAnnotations) *config.ToolAnnotations {
	if a == nil || a.Title == "" {
		return a
	}
	c := *a
	c.Title = ""
	return &c
}

// indexAnnotationsDiffer reports whether a tool's annotations changed for
// the index (Spec 137 FR-006(a)): titles are never indexed, and an
// annotations object that held only a title is the same as none, so adding
// or removing a title-only object is a title change and never an index write.
// Every zero-valued object (title-only, or an explicit {}) is treated as
// none: no hint is set either way, so dispatch derivation is the same.
func indexAnnotationsDiffer(old, cur *config.ToolAnnotations) bool {
	return !reflect.DeepEqual(indexAnnotationsOf(old), indexAnnotationsOf(cur))
}

func indexAnnotationsOf(a *config.ToolAnnotations) *config.ToolAnnotations {
	if a == nil {
		return nil
	}
	c := *a
	c.Title = ""
	if c == (config.ToolAnnotations{}) {
		return nil
	}
	return &c
}

// titleSnapshot is the title half of a record, compared before and after a
// decision to decide whether to write and what to report.
type titleSnapshot struct {
	cur, appr, curInv string
	evidence          string
}

// shown is the value an audit row shows for the snapshot: the live value,
// or the escaped preview of an invalid one.
func (s titleSnapshot) shown() string {
	if s.curInv != "" {
		_, preview, _ := strings.Cut(s.curInv, "|")
		return preview
	}
	return s.cur
}

func evidenceKey(e *storage.TitleHoldEvidence) string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s|%s|%v|%s", e.Reason, e.Verdict, e.Signals, e.ValueDigest)
}

func invalidKey(i *storage.TitleInvalid) string {
	if i == nil {
		return ""
	}
	return i.Reason + "|" + i.Preview
}

func snapTop(rec *storage.ToolApprovalRecord) titleSnapshot {
	return titleSnapshot{cur: rec.CurrentTitle, appr: rec.ApprovedTitle, curInv: invalidKey(rec.CurrentTitleInvalid), evidence: evidenceKey(rec.TitleHeldEvidence)}
}

func snapAnn(rec *storage.ToolApprovalRecord) titleSnapshot {
	return titleSnapshot{cur: rec.CurrentAnnotationsTitle, appr: rec.ApprovedAnnotationsTitle, curInv: invalidKey(rec.CurrentAnnotationsTitleInvalid), evidence: evidenceKey(rec.AnnotationsTitleHeldEvidence)}
}

// titleFieldRef addresses one title field of a record.
type titleFieldRef struct {
	name     string
	cur      *string
	curInv   **storage.TitleInvalid
	appr     *string
	evidence **storage.TitleHoldEvidence
}

func titleFields(rec *storage.ToolApprovalRecord) [2]titleFieldRef {
	return [2]titleFieldRef{
		{name: titleFieldTop, cur: &rec.CurrentTitle, curInv: &rec.CurrentTitleInvalid, appr: &rec.ApprovedTitle, evidence: &rec.TitleHeldEvidence},
		{name: titleFieldAnnotations, cur: &rec.CurrentAnnotationsTitle, curInv: &rec.CurrentAnnotationsTitleInvalid, appr: &rec.ApprovedAnnotationsTitle, evidence: &rec.AnnotationsTitleHeldEvidence},
	}
}

// titlePending reports whether a field has a valid live title that is not
// the approved one: a review item.
func (f titleFieldRef) pending() bool {
	return *f.curInv == nil && *f.cur != "" && *f.cur != *f.appr
}

func titleValueDigest(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// recordTitlesPending reports whether rec has a title item for review (a
// valid live title that differs from its approved value).
func recordTitlesPending(rec *storage.ToolApprovalRecord) bool {
	for _, f := range titleFields(rec) {
		if f.pending() {
			return true
		}
	}
	return false
}

// titleEvent is one activity row to emit after a successful write.
type titleEvent struct {
	approved bool
	field    string
	before   string
	after    string
	// approvedValue is the last approved title (withholding rows).
	approvedValue string
	by            string
	reason        string
	verdict       string
	signals       []string
}

// titleScanFunc is the title-only scan (FR-009). A test seam.
type titleScanFunc func(server, title string) (clean bool, evidence *storage.TitleHoldEvidence)

func defaultTitleScan(server, title string) (bool, *storage.TitleHoldEvidence) {
	verdict, findings, coverageOK := scanner.ScanTitleVerdict(server, title)
	if coverageOK && verdict == "clean" {
		return true, nil
	}
	return false, titleEvidenceFrom(verdict, findings, coverageOK)
}

// titleEvidenceFrom builds the hold evidence of a title scan that did not
// adopt the title. An incomplete scan is always recorded as "incomplete",
// also when it reported findings (their signals are kept), so a move from a
// complete to a degraded scan changes the evidence the reviewer sees.
func titleEvidenceFrom(verdict string, findings []scanner.ScanFinding, coverageOK bool) *storage.TitleHoldEvidence {
	if !coverageOK {
		verdict = "incomplete"
	}
	var signals []string
	for _, f := range findings {
		signals = append(signals, f.Signals...)
	}
	reason := storage.TitleHeldReasonScanFindings
	if !coverageOK && len(signals) == 0 {
		reason = storage.TitleHeldReasonScanCoverage
	}
	if len(signals) > storage.MaxToolHeldSignals {
		signals = signals[:storage.MaxToolHeldSignals]
	}
	return &storage.TitleHoldEvidence{Reason: reason, Verdict: verdict, Signals: signals}
}

func (r *Runtime) titleScan(server, title string) (bool, *storage.TitleHoldEvidence) {
	if f := r.testHooks.titleScan; f != nil {
		return f(server, title)
	}
	return defaultTitleScan(server, title)
}

// decideRecordTitles applies FR-010 to both titles of rec under gate,
// mutating rec, and returns the approval events. Withholding events are
// derived by the caller from the before/after snapshots. The record's status
// is never changed here.
func (r *Runtime) decideRecordTitles(rec *storage.ToolApprovalRecord, gate toolQuarantineGate) []titleEvent {
	var events []titleEvent
	held := rec.Status == storage.ToolApprovalStatusPending || rec.Status == storage.ToolApprovalStatusChanged
	for _, f := range titleFields(rec) {
		switch {
		case *f.curInv != nil:
			*f.evidence = &storage.TitleHoldEvidence{Reason: storage.TitleHeldReasonInvalid}
			continue
		case *f.cur == "" || *f.cur == *f.appr:
			*f.evidence = nil
			continue
		}
		digest := titleValueDigest(*f.cur)
		adopt := func(by string) {
			// "clean" only for a completed clean title scan; every other
			// adoption was made without one.
			verdict := "not_scanned"
			if by == titleApprovedByScan {
				verdict = "clean"
			}
			events = append(events, titleEvent{approved: true, field: f.name, before: *f.appr, after: *f.cur, by: by, verdict: verdict})
			*f.appr = *f.cur
			*f.evidence = nil
		}
		switch {
		case !gate.globalEnabled:
			// Quarantine off: every valid title is adopted, whatever the
			// record's status, because the tool is served regardless.
			adopt(titleApprovedByAuto)
		case held:
			*f.evidence = &storage.TitleHoldEvidence{Reason: storage.TitleHeldReasonAwaitingContract, ValueDigest: digest}
		case gate.autoApproveChanges || gate.serverSkipped:
			adopt(titleApprovedByAuto)
		case gate.scanMode:
			clean, ev := r.titleScan(rec.ServerName, *f.cur)
			if clean {
				adopt(titleApprovedByScan)
				continue
			}
			ev.ValueDigest = digest
			*f.evidence = ev
		default:
			*f.evidence = &storage.TitleHoldEvidence{Reason: storage.TitleHeldReasonManual, ValueDigest: digest}
		}
	}
	return events
}

// withheldEvents derives tool_title_withheld rows: a field that is withheld
// after the decision and whose withheld state (value, validity, evidence)
// differs from before.
func withheldEvents(beforeTop, beforeAnn titleSnapshot, rec *storage.ToolApprovalRecord) []titleEvent {
	var out []titleEvent
	for i, f := range titleFields(rec) {
		before := beforeTop
		if i == 1 {
			before = beforeAnn
		}
		withheld := *f.curInv != nil || f.pending()
		if !withheld {
			continue
		}
		after := titleSnapshot{cur: *f.cur, appr: *f.appr, curInv: invalidKey(*f.curInv), evidence: evidenceKey(*f.evidence)}
		if after == before {
			continue
		}
		ev := titleEvent{field: f.name, before: before.shown(), after: *f.cur, approvedValue: *f.appr, verdict: "not_scanned"}
		if e := *f.evidence; e != nil {
			ev.reason, ev.signals = e.Reason, e.Signals
			if e.Verdict != "" {
				ev.verdict = e.Verdict
			}
		}
		if inv := *f.curInv; inv != nil {
			ev.reason = storage.TitleHeldReasonInvalid
			ev.after = inv.Preview
		}
		out = append(out, ev)
	}
	return out
}

// emittedOf returns the emitted values of rec ignoring the process gate.
func emittedOf(rec *storage.ToolApprovalRecord) (top, ann string) {
	if rec.CurrentTitleInvalid == nil && rec.CurrentTitle != "" && rec.CurrentTitle == rec.ApprovedTitle {
		top = rec.CurrentTitle
	}
	if rec.CurrentAnnotationsTitleInvalid == nil && rec.CurrentAnnotationsTitle != "" && rec.CurrentAnnotationsTitle == rec.ApprovedAnnotationsTitle {
		ann = rec.CurrentAnnotationsTitle
	}
	return top, ann
}

// writeTitlesLocked persists rec as a title-only write (no contract field is
// changed by the caller). It does not count toward the capture's write
// failures (FR-010b): on failure the tool's titles are suppressed until a
// later CAPTURE persists the latest observation (capture = true); a write
// from any other path never clears a suppression, because the record it
// writes may hold an older live value than the capture that failed. Caller
// holds the server's title gate for writing.
func (r *Runtime) writeTitlesLocked(rec *storage.ToolApprovalRecord, capture bool) error {
	// FR-010b / FR-002: the annotation snapshots stay title-free on every
	// write, so a pre-upgrade record's legacy annotations.title is not
	// written back by a title-only save (review round 29).
	rec.CurrentAnnotations = cloneToolAnnotations(titleFreeAnnotations(rec.CurrentAnnotations))
	rec.PreviousAnnotations = cloneToolAnnotations(titleFreeAnnotations(rec.PreviousAnnotations))
	var err error
	if f := r.testHooks.toolApprovalWriteFault; f != nil {
		err = f(rec.ServerName, rec.ToolName, "title")
	}
	if err == nil {
		err = r.storageManager.SaveToolApproval(rec)
	}
	if err == nil {
		r.titleGate.noteShowingLocked(rec)
	}
	switch {
	case err != nil:
		r.titleGate.setSuppressedLocked(rec.ServerName, rec.ToolName, true)
	case capture:
		r.titleGate.setSuppressedLocked(rec.ServerName, rec.ToolName, false)
	}
	return err
}

// captureTitlesHeld is the per-capture title step (FR-008, FR-010), run by
// the discovery pass after every contract decision, under the server's
// approval lock. For each listed tool with a record it stores the live
// titles, decides them, writes the record when anything changed (or when the
// tool is suppressed), and records this process's observation.
func (r *Runtime) captureTitlesHeld(serverName string, tools []*config.ToolMetadata, gate toolQuarantineGate) {
	if r.storageManager == nil {
		return
	}
	inc, _ := r.ServerIncarnation(serverName)
	reviewChanged, listingChanged := false, false
	// A lenient empty result admitted after the last definitions capture
	// (applied > definitions) is the latest observation: no tool is listed.
	// A replay of the retained snapshot then observes nothing, so titles
	// stay unobserved until a fresh listing names the tool again.
	st := r.toolApprovalServerState(serverName)
	st.titleStepRan = true
	if st.applied > st.definitions {
		tools = nil
	}
	// A tool the admitted inventory no longer lists is no longer observed:
	// its titles are neither served nor approvable until it is listed again,
	// and the process-local state stays bounded by the live inventory.
	// A tool whose contract write failed in this pass is not observed
	// either: its stored record still describes an older contract, and a
	// title decided over it would skip that contract's review. Both are
	// decided by the next capture that writes the contract.
	st.failedMu.Lock()
	failed := make(map[string]struct{}, len(st.passFailed))
	for name := range st.passFailed {
		failed[name] = struct{}{}
	}
	st.failedMu.Unlock()
	listed := make(map[string]struct{}, len(tools))
	// listedFailed: in the inventory, but its contract write failed.
	listedFailed := make(map[string]struct{})
	for _, tool := range tools {
		name := config.RawToolName(tool)
		if _, ok := failed[name]; ok {
			listedFailed[name] = struct{}{}
			continue
		}
		listed[name] = struct{}{}
	}
	r.titleGate.gate(serverName).mu.Lock()
	var unobserved []string
	wasServed := make(map[string]bool)
	for name := range r.titleGate.observedLocked(serverName) {
		if _, ok := listed[name]; !ok {
			wasServed[name] = r.titleGate.servableLocked(serverName, name, inc)
			r.titleGate.unobserveLocked(serverName, name)
			// A tool still listed whose contract write failed keeps its
			// suppression: only a successful title write or a real
			// unlisting ends it (FR-010b).
			if _, stillListed := listedFailed[name]; !stillListed {
				r.titleGate.setSuppressedLocked(serverName, name, false)
			}
			unobserved = append(unobserved, name)
		}
	}
	// A suppression outlives its observation only while the tool is still
	// listed (a failed contract write); a really unlisted tool keeps none.
	for name := range r.titleGate.suppressedSetLocked(serverName) {
		_, isListed := listed[name]
		_, isFailed := listedFailed[name]
		if !isListed && !isFailed {
			r.titleGate.setSuppressedLocked(serverName, name, false)
		}
	}
	r.titleGate.gate(serverName).mu.Unlock()
	// A pending title whose tool is no longer listed stops being approvable
	// (the review queue hears of it); a title agents saw is gone from the
	// listing.
	for _, name := range unobserved {
		rec, err := r.storageManager.GetToolApproval(serverName, name)
		if err != nil {
			continue
		}
		if recordTitlesPending(rec) {
			reviewChanged = true
		}
		if top, ann := emittedOf(rec); wasServed[name] && (top != "" || ann != "") {
			listingChanged = true
		}
	}
	for _, tool := range tools {
		toolName := config.RawToolName(tool)
		if _, ok := listed[toolName]; !ok {
			continue
		}
		rec, err := r.storageManager.GetToolApproval(serverName, toolName)
		if f := r.testHooks.toolApprovalWriteFault; f != nil && err == nil {
			err = f(serverName, toolName, "title-read")
		}
		if err != nil {
			// No record, or it could not be read: this capture observed
			// nothing for the tool, so an earlier observation must not
			// keep the stored (older) titles servable or approvable. A
			// suppression is kept; a later capture that reads the record
			// observes it again.
			g := r.titleGate.gate(serverName)
			g.mu.Lock()
			_, had := r.titleGate.observedLocked(serverName)[toolName]
			wasShowing := r.titleGate.servableLocked(serverName, toolName, inc) && r.titleGate.showingLocked(serverName, toolName)
			r.titleGate.unobserveLocked(serverName, toolName)
			g.mu.Unlock()
			if had {
				reviewChanged = true
				// Only a title agents could see makes the listing change.
				if wasShowing {
					listingChanged = true
				}
			}
			continue
		}
		beforeTop, beforeAnn := snapTop(rec), snapAnn(rec)
		lt := liveTitlesOf(tool)
		rec.CurrentTitle, rec.CurrentTitleInvalid = lt.top, lt.topInvalid
		rec.CurrentAnnotationsTitle, rec.CurrentAnnotationsTitleInvalid = lt.ann, lt.annInvalid
		approvals, release, scanErr := r.decideRecordTitlesBound(rec, gate)
		withheld := withheldEvents(beforeTop, beforeAnn, rec)
		changed := snapTop(rec) != beforeTop || snapAnn(rec) != beforeAnn

		r.titleGate.gate(serverName).mu.Lock()
		wasServable := r.titleGate.servableLocked(serverName, toolName, inc)
		var werr error
		if changed || r.titleGate.suppressedLocked(serverName, toolName) {
			werr = r.writeTitlesLocked(rec, true)
		}
		r.titleGate.observeLocked(serverName, toolName, inc)
		if werr == nil {
			r.titleGate.noteShowingLocked(rec)
		}
		nowServable := r.titleGate.servableLocked(serverName, toolName, inc)
		r.titleGate.gate(serverName).mu.Unlock()
		release()
		if scanErr != nil {
			r.logger.Debug("Tool title not decided; the next capture or scan decides it",
				zap.String("server", serverName), zap.String("tool", toolName), zap.Error(scanErr))
		}

		// A suppression that starts or ends moves a pending title in or out
		// of the review queue.
		if wasServable != nowServable && recordTitlesPending(rec) {
			reviewChanged = true
		}
		if werr != nil {
			// The suppression just taken may have removed the stored
			// record's pending title from the queue.
			reviewChanged = true
			r.logger.Warn("Tool title write failed; titles withheld until a later capture persists them",
				zap.String("server", serverName), zap.String("tool", toolName), zap.Error(werr))
			// Only a title agents could see makes the listing change.
			if wasServable && (beforeTop.emitted() != "" || beforeAnn.emitted() != "") {
				listingChanged = true
			}
			continue
		}
		// The listing changes only when the text agents see changes.
		var bt, ba, at, aa string
		if wasServable {
			bt, ba = beforeTop.emitted(), beforeAnn.emitted()
		}
		if nowServable {
			at, aa = emittedOf(rec)
		}
		if bt != at || ba != aa {
			listingChanged = true
		}
		if changed {
			reviewChanged = true
		}
		for _, ev := range append(approvals, withheld...) {
			r.emitToolTitleEvent(serverName, toolName, ev)
		}
	}
	if reviewChanged {
		r.emitReviewChanged(serverName)
	}
	if listingChanged {
		r.emitServersChanged(reasonToolTitlesChanged, map[string]any{"server": serverName})
	}
}

// dropTitleObservationsIfSkippedHeld forgets every title observation of
// serverName when the latest admitted capture did not reach the title step
// (FR-008: a title is served only after the current process admitted and
// persisted its observation). A later capture that runs the title step
// observes the tools again. tools is the admitted inventory: a suppression
// of a tool it omits ends here, as in the title step (FR-010b: a really
// unlisted tool keeps none), and one of a tool it lists is kept (review
// round 30). Caller holds the server's approval lock.
func (r *Runtime) dropTitleObservationsIfSkippedHeld(serverName string, tools []*config.ToolMetadata) {
	st := r.toolApprovalServerState(serverName)
	if st.titleStepRan || r.storageManager == nil {
		return
	}
	inc, _ := r.ServerIncarnation(serverName)
	r.titleGate.gate(serverName).mu.Lock()
	wasServed := make(map[string]bool, len(r.titleGate.observedLocked(serverName)))
	for name := range r.titleGate.observedLocked(serverName) {
		wasServed[name] = r.titleGate.servableLocked(serverName, name, inc)
	}
	r.titleGate.clearLocked(serverName, false)
	if sup := r.titleGate.suppressedSetLocked(serverName); len(sup) > 0 {
		listed := make(map[string]struct{}, len(tools))
		for _, tool := range tools {
			listed[config.RawToolName(tool)] = struct{}{}
		}
		for name := range sup {
			if _, ok := listed[name]; !ok {
				r.titleGate.setSuppressedLocked(serverName, name, false)
			}
		}
	}
	r.titleGate.gate(serverName).mu.Unlock()
	reviewChanged, listingChanged := false, false
	for name, served := range wasServed {
		rec, err := r.storageManager.GetToolApproval(serverName, name)
		if err != nil {
			continue
		}
		if recordTitlesPending(rec) {
			reviewChanged = true
		}
		if top, ann := emittedOf(rec); served && (top != "" || ann != "") {
			listingChanged = true
		}
	}
	if reviewChanged {
		r.emitReviewChanged(serverName)
	}
	if listingChanged {
		r.emitServersChanged(reasonToolTitlesChanged, map[string]any{"server": serverName})
	}
}

// emitted is the emitted value of a snapshot ignoring the process gate.
func (s titleSnapshot) emitted() string {
	if s.curInv == "" && s.cur != "" && s.cur == s.appr {
		return s.cur
	}
	return ""
}

// reevaluateTitlesHeld re-decides the titles of the named records from their
// stored live values (no rediscovery): after a contract approval, so a
// now-approved record's titles follow FR-010. Caller holds the server's
// approval lock. Records this process has not observed are decided too; the
// observation gate still keeps them off agent surfaces until a capture.
//
// The error joins the titles that could not be written or decided.
func (r *Runtime) reevaluateTitlesHeld(serverName string, names []string) error {
	if r.storageManager == nil || len(names) == 0 {
		return nil
	}
	var errs []error
	gate := r.resolveToolQuarantineGate(serverName)
	inc, _ := r.ServerIncarnation(serverName)
	reviewChanged, listingChanged := false, false
	for _, name := range names {
		rec, err := r.storageManager.GetToolApproval(serverName, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("read titles of %s/%s: %w", serverName, name, err))
			continue
		}
		// A suppressed tool's stored live titles may be older than the
		// capture whose write failed (FR-010b): nothing is decided for it
		// until a capture persists the latest observation.
		r.titleGate.gate(serverName).mu.RLock()
		suppressed := r.titleGate.suppressedLocked(serverName, name)
		r.titleGate.gate(serverName).mu.RUnlock()
		if suppressed {
			continue
		}
		beforeTop, beforeAnn := snapTop(rec), snapAnn(rec)
		wasPending := recordTitlesPending(rec)
		bt, ba := emittedOf(rec)
		approvals, release, scanErr := r.decideRecordTitlesBound(rec, gate)
		withheld := withheldEvents(beforeTop, beforeAnn, rec)
		if scanErr != nil {
			errs = append(errs, fmt.Errorf("decide titles of %s/%s: %w", serverName, name, scanErr))
		}
		if snapTop(rec) == beforeTop && snapAnn(rec) == beforeAnn {
			release()
			continue
		}
		r.titleGate.gate(serverName).mu.Lock()
		// The text agents see changes only for a servable tool; compare the
		// gated values before and after the write (a failed write suppresses
		// the tool and so withdraws whatever it served).
		wasServable := r.titleGate.servableLocked(serverName, name, inc)
		err = r.writeTitlesLocked(rec, false)
		nowServable := r.titleGate.servableLocked(serverName, name, inc)
		r.titleGate.gate(serverName).mu.Unlock()
		release()
		if !wasServable {
			bt, ba = "", ""
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("write titles of %s/%s: %w", serverName, name, err))
			r.logger.Warn("Tool title write failed after a re-evaluation",
				zap.String("server", serverName), zap.String("tool", name), zap.Error(err))
			if wasPending {
				reviewChanged = true
			}
			if bt != "" || ba != "" {
				listingChanged = true
			}
			continue
		}
		reviewChanged = true
		at, aa := "", ""
		if nowServable {
			at, aa = emittedOf(rec)
		}
		if at != bt || aa != ba {
			listingChanged = true
		}
		for _, ev := range append(approvals, withheld...) {
			r.emitToolTitleEvent(serverName, name, ev)
		}
	}
	if reviewChanged {
		r.emitReviewChanged(serverName)
	}
	if listingChanged {
		r.emitServersChanged(reasonToolTitlesChanged, map[string]any{"server": serverName})
	}
	err := errors.Join(errs...)
	if err != nil {
		r.logger.Debug("Some tool titles were not re-decided", zap.String("server", serverName), zap.Error(err))
	}
	return err
}

// EmittedToolTitles returns the titles agents may see for a tool (FR-008):
// each is the record's live value when it is valid and approved, and the
// current process has observed the tool at the server's current incarnation
// and is not suppressing it; "" otherwise. A missing record or a read error
// yields "" for both. toolName is the exact raw upstream name.
func (r *Runtime) EmittedToolTitles(serverName, toolName string) (top, ann string) {
	if r == nil || r.storageManager == nil {
		return "", ""
	}
	inc, _ := r.ServerIncarnation(serverName)
	r.titleGate.gate(serverName).mu.RLock()
	defer r.titleGate.gate(serverName).mu.RUnlock()
	if !r.titleGate.servableLocked(serverName, toolName, inc) {
		return "", ""
	}
	rec, err := r.storageManager.GetToolApproval(serverName, toolName)
	if err != nil || rec == nil {
		return "", ""
	}
	return emittedOf(rec)
}

// EmittedToolTitlesLive is EmittedToolTitles for a response that already
// holds rendered values (the direct surfaces): each rendered value is served
// only when it equals the emitted value (FR-017a).
func (r *Runtime) EmittedToolTitlesLive(serverName, toolName, renderedTop, renderedAnn string) (top, ann string) {
	et, ea := r.EmittedToolTitles(serverName, toolName)
	if renderedTop != "" && renderedTop == et {
		top = renderedTop
	}
	if renderedAnn != "" && renderedAnn == ea {
		ann = renderedAnn
	}
	return top, ann
}

// ToolTitleReview is the administrator view of a tool's titles.
type ToolTitleReview struct {
	// Title / AnnotationsTitle are the emitted values (what agents see).
	Title            string
	AnnotationsTitle string
	// Approved* are the last approved values.
	ApprovedTitle            string
	ApprovedAnnotationsTitle string
	// Pending* are valid live values awaiting approval ("" when none).
	PendingTitle            string
	PendingAnnotationsTitle string
	TitleInvalid            *storage.TitleInvalid
	AnnotationsTitleInvalid *storage.TitleInvalid
	TitleEvidence           *storage.TitleHoldEvidence
	AnnotationsEvidence     *storage.TitleHoldEvidence
}

// titleApprovableLocked reports whether rec's pending titles can be approved
// now (FR-012 target rules): pending, not blocked, observed by this process at
// the current incarnation and not suppressed. Config denial is checked by the
// caller. Caller holds the server's title gate.
func (r *Runtime) titleApprovableLocked(rec *storage.ToolApprovalRecord, inc int64) bool {
	return recordTitlesPending(rec) && !rec.Disabled && r.titleGate.servableLocked(rec.ServerName, rec.ToolName, inc)
}

// TitleApprovable reports whether rec's pending titles can be named in
// approve_titles now.
func (r *Runtime) TitleApprovable(rec *storage.ToolApprovalRecord) bool {
	if rec == nil {
		return false
	}
	inc, _ := r.ServerIncarnation(rec.ServerName)
	r.titleGate.gate(rec.ServerName).mu.RLock()
	ok := r.titleApprovableLocked(rec, inc)
	r.titleGate.gate(rec.ServerName).mu.RUnlock()
	// Decision G: the title intent is refused on a quarantined server, so
	// its review offers no title.
	// The same filter check as the approval path: the published config and
	// the durable server row (a commit may have written a deny rule it has
	// not published yet).
	return ok && !r.toolConfigDeniedHeld(rec.ServerName, rec.ToolName) && !r.serverQuarantinedInStorage(rec.ServerName)
}

// TitleApprovableWithServer reports whether rec's pending titles can be named
// in approve_titles of a quarantined server's bound approval now. A changed
// tool is not: a server approval never approves its contract.
func (r *Runtime) TitleApprovableWithServer(rec *storage.ToolApprovalRecord) bool {
	if rec == nil || rec.Status == storage.ToolApprovalStatusChanged {
		return false
	}
	inc, _ := r.ServerIncarnation(rec.ServerName)
	r.titleGate.gate(rec.ServerName).mu.RLock()
	ok := r.titleApprovableLocked(rec, inc)
	r.titleGate.gate(rec.ServerName).mu.RUnlock()
	return ok && !r.toolConfigDeniedHeld(rec.ServerName, rec.ToolName) && r.serverQuarantinedInStorage(rec.ServerName)
}

// Pending reports whether either title is awaiting review.
func (v ToolTitleReview) Pending() bool {
	return v.PendingTitle != "" || v.PendingAnnotationsTitle != ""
}

// ToolTitlesAt is the REST projection of one tool's titles (Spec 137 FR-020):
// the emitted values and the administrator fields from ONE read of the
// approval record, taken under the title gate, so a response never pairs an
// emitted value with a pending one from another read. incarnation (when
// non-zero) is the server incarnation the response's rows were read at; a
// server replaced since yields no titles.
func (r *Runtime) ToolTitlesAt(serverName, toolName string, incarnation int64) ToolTitleReview {
	if r == nil || r.storageManager == nil {
		return ToolTitleReview{}
	}
	inc, _ := r.ServerIncarnation(serverName)
	if incarnation != 0 && inc != incarnation {
		return ToolTitleReview{}
	}
	r.titleGate.gate(serverName).mu.RLock()
	defer r.titleGate.gate(serverName).mu.RUnlock()
	rec, err := r.storageManager.GetToolApproval(serverName, toolName)
	if err != nil || rec == nil {
		return ToolTitleReview{}
	}
	// A replacement may have landed between the incarnation check and the
	// read: verify again and discard everything on a mismatch.
	if after, _ := r.ServerIncarnation(serverName); after != inc {
		return ToolTitleReview{}
	}
	return titleReviewFromRecord(rec, r.titleGate.servableLocked(serverName, toolName, inc))
}

// titleReviewForSnapshot projects an already-read record (the snapshot a
// review row and its fingerprint were built from). Under the title gate the
// record is read again: when it no longer matches the snapshot (its
// fingerprint or approved titles moved, or the incarnation changed), no
// emitted title is returned, so a row never shows a title that is not the
// one its fingerprint binds or that the gate no longer allows.
func (r *Runtime) titleReviewForSnapshot(snap *storage.ToolApprovalRecord, incarnation int64) ToolTitleReview {
	if snap == nil || r.storageManager == nil {
		return ToolTitleReview{}
	}
	inc, _ := r.ServerIncarnation(snap.ServerName)
	r.titleGate.gate(snap.ServerName).mu.RLock()
	defer r.titleGate.gate(snap.ServerName).mu.RUnlock()
	servable := r.titleGate.servableLocked(snap.ServerName, snap.ToolName, inc)
	if incarnation != 0 && inc != incarnation {
		servable = false
	}
	if servable {
		cur, err := r.storageManager.GetToolApproval(snap.ServerName, snap.ToolName)
		if err != nil || cur == nil || reviewFingerprint(cur) != reviewFingerprint(snap) ||
			cur.ApprovedTitle != snap.ApprovedTitle || cur.ApprovedAnnotationsTitle != snap.ApprovedAnnotationsTitle {
			servable = false
		}
	}
	return titleReviewFromRecord(snap, servable)
}

// titleReviewFromRecord projects one record; servable is the process gate.
func titleReviewFromRecord(rec *storage.ToolApprovalRecord, servable bool) ToolTitleReview {
	var v ToolTitleReview
	if servable {
		v.Title, v.AnnotationsTitle = emittedOf(rec)
	}
	v.ApprovedTitle, v.ApprovedAnnotationsTitle = rec.ApprovedTitle, rec.ApprovedAnnotationsTitle
	fields := titleFields(rec)
	if fields[0].pending() {
		v.PendingTitle = rec.CurrentTitle
		v.TitleEvidence = rec.TitleHeldEvidence
	}
	if fields[1].pending() {
		v.PendingAnnotationsTitle = rec.CurrentAnnotationsTitle
		v.AnnotationsEvidence = rec.AnnotationsTitleHeldEvidence
	}
	v.TitleInvalid, v.AnnotationsTitleInvalid = rec.CurrentTitleInvalid, rec.CurrentAnnotationsTitleInvalid
	return v
}

// ErrTitleIntentInvalid is a malformed title intent (a client error, HTTP
// 400): on an unbound request (only a review-bound approval can approve a
// title, FR-012), or naming a tool the request does not approve.
var ErrTitleIntentInvalid = errors.New("invalid approve_titles")

var errTitleIntentUnbound = fmt.Errorf("%w: it requires expected_hashes; only a review-bound approval can approve titles", ErrTitleIntentInvalid)

// validateTitleTargetsHeld checks every explicit approve_titles target before
// any write (FR-012): present, its fingerprint matched, has a pending valid
// title, observed by this process at the current incarnation, not suppressed
// and not blocked. One failure refuses the whole request as out of date.
func (r *Runtime) validateTitleTargetsHeld(serverName string, titles []string, expected map[string]string) (map[string]*storage.ToolApprovalRecord, error) {
	inc, _ := r.ServerIncarnation(serverName)
	out := make(map[string]*storage.ToolApprovalRecord, len(titles))
	var changed, unreviewed []string
	r.titleGate.gate(serverName).mu.RLock()
	defer r.titleGate.gate(serverName).mu.RUnlock()
	for _, name := range titles {
		if _, dup := out[name]; dup {
			continue
		}
		rec, err := r.storageManager.GetToolApproval(serverName, name)
		if err != nil {
			if errors.Is(err, storage.ErrToolApprovalNotFound) {
				changed = append(changed, name)
				continue
			}
			return nil, fmt.Errorf("read tool approval %s:%s: %w", serverName, name, err)
		}
		want, ok := expected[name]
		switch {
		case !ok || want == "":
			unreviewed = append(unreviewed, name)
		case want != reviewFingerprint(rec),
			rec.Disabled,
			r.toolConfigDeniedHeld(serverName, name),
			!recordTitlesPending(rec),
			!r.titleGate.servableLocked(serverName, name, inc):
			changed = append(changed, name)
		default:
			out[name] = rec
		}
	}
	sort.Strings(changed)
	sort.Strings(unreviewed)
	if err := r.staleReviewError(serverName, changed, unreviewed, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// toolConfigDeniedHeld reports whether the tool is denied by the server's
// enabled_tools / disabled_tools, by the published config OR by the durable
// server row: a config commit writes the row under the approval lock before
// it publishes the config, so a caller holding that lock reads the row too
// (Spec 116 D16). Either denial refuses.
func (r *Runtime) toolConfigDeniedHeld(serverName, toolName string) bool {
	if r.IsToolConfigDenied(serverName, toolName) {
		return true
	}
	if r.storageManager == nil {
		return false
	}
	if committed, err := r.storageManager.ConfigCommitted(); err != nil || !committed {
		return false
	}
	row, err := r.storageManager.GetStoredServer(serverName)
	if err != nil || row == nil || row.Config == nil {
		return false
	}
	return !row.Config.IsToolAllowedByConfig(toolName)
}

// approveRecordTitles sets both approved titles of rec from its valid live
// values and returns the approval events (the caller writes rec).
func approveRecordTitles(rec *storage.ToolApprovalRecord) []titleEvent {
	var events []titleEvent
	for _, f := range titleFields(rec) {
		if !f.pending() {
			continue
		}
		// The audit row records the evidence the reviewer approved over.
		verdict, reason := "not_scanned", ""
		if e := *f.evidence; e != nil {
			reason = e.Reason
			if e.Verdict != "" {
				verdict = e.Verdict
			}
		}
		events = append(events, titleEvent{approved: true, field: f.name, before: *f.appr, after: *f.cur, by: titleApprovedByReviewer, verdict: verdict, reason: reason})
		*f.appr = *f.cur
		*f.evidence = nil
	}
	return events
}

// ApproveToolsReviewedWithTitlesAt is ApproveToolsReviewedAt with the title
// intent of FR-012: titles names the tools whose titles the client showed in
// this confirmation; each must also be in toolNames. Their valid pending
// titles are approved in the same record write as their contract; a named
// tool that is already approved gets a title-only write (its contract is not
// re-approved). An empty titles list is exactly ApproveToolsReviewedAt.
func (r *Runtime) ApproveToolsReviewedWithTitlesAt(serverName string, toolNames []string, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64) (int, error) {
	if len(titles) == 0 {
		return r.ApproveToolsReviewedAt(serverName, toolNames, expected, approvedBy, expectedIncarnation)
	}
	if expected == nil {
		return 0, errTitleIntentUnbound
	}
	inNames := make(map[string]bool, len(toolNames))
	for _, n := range toolNames {
		inNames[n] = true
	}
	for _, n := range titles {
		if !inNames[n] {
			return 0, fmt.Errorf("%w: it names %q, which is not in tools", ErrTitleIntentInvalid, n)
		}
	}
	out, err := r.approveToolsReviewedTitles(serverName, toolNames, expected, titles, approvedBy, expectedIncarnation, false)
	return out.Approved, err
}

// ApproveAllToolsReviewedWithTitlesAt is ApproveAllToolsReviewedAt with the
// title intent: the candidates are every pending and changed record plus the
// approved records named in titles (FR-013).
func (r *Runtime) ApproveAllToolsReviewedWithTitlesAt(serverName string, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64) (int, error) {
	if len(titles) == 0 {
		return r.ApproveAllToolsReviewedAt(serverName, expected, approvedBy, expectedIncarnation)
	}
	if expected == nil {
		return 0, errTitleIntentUnbound
	}
	out, err := r.approveToolsReviewedTitles(serverName, nil, expected, titles, approvedBy, expectedIncarnation, true)
	return out.Approved, err
}

// TitleApprovalOutcome is what a bound approval with the title intent
// committed, counted under the approval lock: contracts promoted, and tools
// whose titles were approved.
type TitleApprovalOutcome struct {
	Approved       int
	TitlesApproved int
}

// ApproveToolsReviewedWithTitlesOutcomeAt is ApproveToolsReviewedWithTitlesAt
// reporting the committed title count too. allTools selects the approve-all
// candidates (toolNames is then ignored).
func (r *Runtime) ApproveToolsReviewedWithTitlesOutcomeAt(serverName string, toolNames []string, allTools bool, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64) (TitleApprovalOutcome, error) {
	if len(titles) == 0 || expected == nil {
		var n int
		var err error
		if allTools {
			n, err = r.ApproveAllToolsReviewedWithTitlesAt(serverName, expected, titles, approvedBy, expectedIncarnation)
		} else {
			n, err = r.ApproveToolsReviewedWithTitlesAt(serverName, toolNames, expected, titles, approvedBy, expectedIncarnation)
		}
		return TitleApprovalOutcome{Approved: n}, err
	}
	if !allTools {
		inNames := make(map[string]bool, len(toolNames))
		for _, n := range toolNames {
			inNames[n] = true
		}
		for _, n := range titles {
			if !inNames[n] {
				return TitleApprovalOutcome{}, fmt.Errorf("%w: it names %q, which is not in tools", ErrTitleIntentInvalid, n)
			}
		}
		return r.approveToolsReviewedTitles(serverName, toolNames, expected, titles, approvedBy, expectedIncarnation, false)
	}
	return r.approveToolsReviewedTitles(serverName, nil, expected, titles, approvedBy, expectedIncarnation, true)
}

func (r *Runtime) approveToolsReviewedTitles(serverName string, toolNames []string, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64, all bool) (TitleApprovalOutcome, error) {
	if r.storageManager == nil {
		return TitleApprovalOutcome{}, nil
	}
	inc, err := r.CaptureApprovalIncarnation(serverName, expectedIncarnation)
	if err != nil {
		return TitleApprovalOutcome{}, err
	}
	unlock := r.lockToolApprovals(serverName)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	if err := r.checkApprovalIncarnationHeld(serverName, inc); err != nil {
		return TitleApprovalOutcome{}, err
	}
	if err := r.reviewBindingDirtyHeld(serverName); err != nil {
		return TitleApprovalOutcome{}, err
	}
	if err := r.reviewNotRecordedHeld(serverName); err != nil {
		return TitleApprovalOutcome{}, err
	}
	// Decision G: titles are approved only on a trusted server's review. The
	// durable quarantine state is read under the approval lock, so a server
	// quarantined after the client built its request is refused as out of
	// date (fail closed on a read error).
	if len(titles) > 0 && r.serverQuarantinedInStorage(serverName) {
		return TitleApprovalOutcome{}, r.staleReviewError(serverName, append([]string(nil), titles...), nil, nil)
	}
	titleSet := make(map[string]bool, len(titles))
	for _, n := range titles {
		titleSet[n] = true
	}

	// Contract candidates: the requested names (one each), or every pending
	// and changed record for approve-all.
	var candidates []*storage.ToolApprovalRecord
	if all {
		records, err := r.storageManager.ListToolApprovals(serverName)
		if err != nil {
			return TitleApprovalOutcome{}, err
		}
		for _, rec := range records {
			if rec.Status == storage.ToolApprovalStatusPending || rec.Status == storage.ToolApprovalStatusChanged {
				candidates = append(candidates, rec)
			}
		}
	} else {
		seen := make(map[string]bool, len(toolNames))
		for _, name := range toolNames {
			if seen[name] {
				continue
			}
			seen[name] = true
			rec, err := r.storageManager.GetToolApproval(serverName, name)
			if err != nil {
				if errors.Is(err, storage.ErrToolApprovalNotFound) {
					continue
				}
				return TitleApprovalOutcome{}, fmt.Errorf("read tool approval %s:%s: %w", serverName, name, err)
			}
			candidates = append(candidates, rec)
		}
	}
	changed, unreviewed := reviewBindingMismatch(candidates, expected)
	if err := r.staleReviewError(serverName, changed, unreviewed, nil); err != nil {
		return TitleApprovalOutcome{}, err
	}
	targets, err := r.validateTitleTargetsHeld(serverName, titles, expected)
	if err != nil {
		return TitleApprovalOutcome{}, err
	}
	if h := r.testHooks.reviewBindingValidated; h != nil {
		h(serverName)
	}

	// One write per record: contract promotion and title approval together.
	approved := 0
	var approvedNames []string
	var titleOnly []*storage.ToolApprovalRecord
	contractNames := make(map[string]bool, len(candidates))
	for _, rec := range candidates {
		// FR-012: a request with the title intent promotes the contract of
		// pending and changed records only; an approved record is never
		// re-approved (named title targets get a title-only write below).
		if rec.Status == storage.ToolApprovalStatusApproved {
			continue
		}
		contractNames[rec.ToolName] = true
	}
	for name, rec := range targets {
		if !contractNames[name] && rec.Status == storage.ToolApprovalStatusApproved {
			titleOnly = append(titleOnly, rec)
		}
	}
	sort.Slice(titleOnly, func(i, j int) bool { return titleOnly[i].ToolName < titleOnly[j].ToolName })

	type pendingEvents struct {
		tool   string
		events []titleEvent
	}
	var emitted []pendingEvents
	var writeErr error
	for _, rec := range candidates {
		if !contractNames[rec.ToolName] {
			continue
		}
		var titleEvents []titleEvent
		n, err := r.approveOneToolLocked(serverName, rec.ToolName, approvedBy, func(fresh *storage.ToolApprovalRecord) {
			if titleSet[fresh.ToolName] {
				titleEvents = approveRecordTitles(fresh)
			}
		})
		if err != nil {
			writeErr = err
			break
		}
		if n > 0 {
			approved++
			approvedNames = append(approvedNames, rec.ToolName)
			emitted = append(emitted, pendingEvents{tool: rec.ToolName, events: titleEvents})
		}
	}
	titlesWritten, lostEmitted := 0, false
	for _, rec := range titleOnly {
		if writeErr != nil {
			break
		}
		hadEmitted := snapTop(rec).emitted() != "" || snapAnn(rec).emitted() != ""
		events := approveRecordTitles(rec)
		r.titleGate.gate(serverName).mu.Lock()
		werr := r.writeTitlesLocked(rec, false)
		r.titleGate.gate(serverName).mu.Unlock()
		if werr != nil {
			writeErr = werr
			// The failure suppressed the tool: a title agents saw is gone.
			lostEmitted = hadEmitted
			break
		}
		titlesWritten++
		emitted = append(emitted, pendingEvents{tool: rec.ToolName, events: events})
	}
	// Records approved without a title intent follow FR-010.
	var others []string
	for _, n := range approvedNames {
		if !titleSet[n] {
			others = append(others, n)
		}
	}
	_ = r.reevaluateTitlesHeld(serverName, others) // logged there
	unlock()
	unlock = nil

	// Every write that landed is published and audited, also when a later
	// write of the same request failed. A failed title write suppressed its
	// tool, which takes its pending title out of the queue.
	if writeErr != nil {
		r.emitReviewChanged(serverName)
	}
	for _, pe := range emitted {
		for _, ev := range pe.events {
			r.emitToolTitleEvent(serverName, pe.tool, ev)
		}
	}
	if titlesWritten > 0 || len(emitted) > 0 {
		r.emitReviewChanged(serverName)
	}
	titleTools := 0
	for _, pe := range emitted {
		if len(pe.events) > 0 {
			titleTools++
		}
	}
	// A contract-only promotion changes no title agents see.
	if titlesWritten > 0 || titleTools > 0 || lostEmitted {
		r.emitServersChanged(reasonToolTitlesChanged, map[string]any{"server": serverName})
	}
	r.notifyToolsApproved(serverName, approved, approvedBy)
	return TitleApprovalOutcome{Approved: approved, TitlesApproved: titleTools}, writeErr
}

// emitToolTitleEvent publishes one administrator-only title activity row
// (FR-010a): tool_title_approved or tool_title_withheld. The raw title text
// appears only in these rows.
func (r *Runtime) emitToolTitleEvent(serverName, toolName string, ev titleEvent) {
	activity := string(storage.ActivityTypeToolTitleWithheld)
	if ev.approved {
		activity = string(storage.ActivityTypeToolTitleApproved)
	}
	metadata := map[string]any{
		"field":         ev.field,
		"before_digest": digestOrEmpty(ev.before),
		"after_digest":  digestOrEmpty(ev.after),
		"before":        ev.before,
		"after":         ev.after,
	}
	if ev.by != "" {
		metadata["by"] = ev.by
	}
	if !ev.approved {
		metadata["approved"] = ev.approvedValue
	}
	if ev.reason != "" {
		metadata["reason"] = ev.reason
	}
	if ev.verdict != "" {
		metadata["verdict"] = ev.verdict
	}
	if len(ev.signals) > 0 {
		metadata["signals"] = ev.signals
	}
	r.publishEvent(newEvent(EventTypeActivityToolTitleChange, map[string]any{
		"server_name":   serverName,
		"tool_name":     toolName,
		"activity_type": activity,
		"metadata":      metadata,
	}))
}

func digestOrEmpty(v string) string {
	if v == "" {
		return ""
	}
	return titleValueDigest(v)
}
