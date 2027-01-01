package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	upstreamtypes "github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

var ErrReviewServerNotFound = errors.New("review server not found")

func reviewConnectionReadiness(state upstreamtypes.ConnectionState) string {
	switch state {
	case upstreamtypes.StateConnecting, upstreamtypes.StateAuthenticating, upstreamtypes.StateDiscovering:
		return "connecting"
	case upstreamtypes.StatePendingAuth:
		return "auth_required"
	case upstreamtypes.StateError:
		return "error"
	default:
		return "disconnected"
	}
}

// ReviewQueue is the composed, server-level review list shared by REST, CLI,
// MCP and native clients.
type ReviewQueue struct {
	Count   int              `json:"count"`
	Servers []ReviewQueueRow `json:"servers"`
}

type ReviewQueueRow struct {
	Server      string `json:"server"`
	Kind        string `json:"kind"`
	Quarantined bool   `json:"quarantined"`
	// Enabled is the server's configured enabled state. A disabled server
	// stays in the queue (its review is still owed) but is not blocking any
	// live agent, which is how the Web UI and CLI tell it from an active
	// blocker. Always serialised, so an older core (field absent) reads as
	// "unknown" and clients treat that as enabled.
	Enabled       bool                   `json:"enabled"`
	ToolsCaptured int                    `json:"tools_captured,omitempty"`
	TierCounts    map[contracts.Tier]int `json:"tier_counts,omitempty"`
	Pending       int                    `json:"pending,omitempty"`
	Changed       int                    `json:"changed,omitempty"`
	// SkillsPending and SkillsChanged count the server's held skills (Spec
	// 125): pending or changed, not blocked, listed, on a server whose skills
	// are read. Administrator-only: the REST layer removes them, and drops a
	// skill_review row, for every scoped caller.
	// TitlesPending counts the server's tools whose title (top-level or
	// annotations.title) waits for review (Spec 137 FR-013). A title never
	// holds its tool; the item is the title text alone.
	TitlesPending int         `json:"titles_pending,omitempty"`
	SkillsPending int         `json:"skills_pending,omitempty"`
	SkillsChanged int         `json:"skills_changed,omitempty"`
	Scan          *ReviewScan `json:"scan,omitempty"`
	Since         *time.Time  `json:"since,omitempty"`
}

// Review scan coverage values (ReviewScan.Coverage). They say whether the
// latest scan verdict describes the definitions an operator is looking at.
// Precedence when several apply: not_captured > scanning > none >
// tools_not_scanned > stale > current.
const (
	// ReviewScanCoverageCurrent: the latest completed scan analysed every
	// captured definition as it is now.
	ReviewScanCoverageCurrent = "current"
	// ReviewScanCoverageStale: at least one captured definition was added or
	// changed after that scan.
	ReviewScanCoverageStale = "stale"
	// ReviewScanCoverageNotCaptured: no definitions are captured for review.
	ReviewScanCoverageNotCaptured = "not_captured"
	// ReviewScanCoverageToolsNotScanned: the scan completed but exported no
	// tool definitions (a source-only or URL scan).
	ReviewScanCoverageToolsNotScanned = "tools_not_scanned"
	// ReviewScanCoverageScanning: the newest scan job is pending or running.
	ReviewScanCoverageScanning = "scanning"
	// ReviewScanCoverageNone: there is no completed scan (never scanned, or
	// the newest job failed or was cancelled).
	ReviewScanCoverageNone = "none"
)

type ReviewScan struct {
	Verdict   string     `json:"verdict"`
	RiskScore int        `json:"risk_score"`
	ReportID  string     `json:"report_id,omitempty"`
	ScannedAt *time.Time `json:"scanned_at,omitempty"`
	// Coverage is always present; see the ReviewScanCoverage constants.
	Coverage string `json:"coverage"`
	// ToolsScanned is the number of tool definitions the covering job exported.
	ToolsScanned int `json:"tools_scanned,omitempty"`
	// UnscannedTools lists, sorted, the captured tools whose current
	// definition the scan did not cover. Set only when Coverage is "stale".
	UnscannedTools []string `json:"unscanned_tools,omitempty"`
}

type ServerReview struct {
	Server ReviewServer `json:"server"`
	Tools  []ReviewTool `json:"tools"`
}

type ReviewServer struct {
	Name        string            `json:"name"`
	Transport   string            `json:"transport"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	WorkingDir  string            `json:"working_dir,omitempty"`
	URL         string            `json:"url,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Quarantined bool              `json:"quarantined"`
	Enabled     bool              `json:"enabled"`
	Connected   bool              `json:"connected"`
	// Readiness is a conservative connection hint, not a callable verdict.
	// "connected" may still precede tool discovery; effective-tools supplies
	// the canonical per-tool callable projection.
	Readiness                string      `json:"readiness"`
	TrustMode                string      `json:"trust_mode"`
	SourceRegistryID         string      `json:"source_registry_id,omitempty"`
	SourceRegistryProvenance string      `json:"source_registry_provenance,omitempty"`
	Scan                     *ReviewScan `json:"scan,omitempty"`
	DefinitionsCaptured      bool        `json:"definitions_captured"`
	// LiveToolCount and LastCaptureAt are the fresh-capture proof: how many of
	// the stored records the upstream listed in its most recent capture, and
	// when that capture ran. They are separate from the stored-record
	// inventory (Tools), which retains operator decisions for absent tools.
	LiveToolCount int        `json:"live_tool_count,omitempty"`
	LastCaptureAt *time.Time `json:"last_capture_at,omitempty"`
	// Generation and Incarnation identify the committed server this review
	// shows (Spec 116 FR-017). A client echoes Incarnation back as
	// expected_incarnation on approve, block and unquarantine, so a decision
	// made on this review can never land on a server re-added under the same
	// name (409 server_replaced).
	Generation  int64 `json:"generation,omitempty"`
	Incarnation int64 `json:"incarnation,omitempty"`
}

type ReviewTool struct {
	Name           string                  `json:"name"`
	Description    string                  `json:"description"`
	InputSchema    json.RawMessage         `json:"input_schema"`
	OutputSchema   json.RawMessage         `json:"output_schema"`
	Annotations    *config.ToolAnnotations `json:"annotations"`
	Tier           contracts.Tier          `json:"tier"`
	ApprovalStatus string                  `json:"approval_status"`
	Disabled       bool                    `json:"disabled"`
	ScanVerdict    string                  `json:"scan_verdict"`
	HeldReason     string                  `json:"held_reason"`
	HeldSignals    []string                `json:"held_signals"`
	// DefaultAllowed is the review screens' fail-closed default selection
	// (D43). Always serialised, so an older core (field absent) reads as false.
	DefaultAllowed bool                `json:"default_allowed"`
	Previous       *ReviewToolPrevious `json:"previous"`
	Diff           *ReviewToolDiff     `json:"diff,omitempty"`
	// CurrentHash is the review fingerprint of this tool (Spec 117 PR-2,
	// #1566), not the storage CurrentHash: send it back in expected_hashes
	// to bind an approval to this review. Opaque; compare only with a later
	// review. The /tools/{tool}/diff payload's current_hash is a different
	// value (the storage hash).
	CurrentHash string `json:"current_hash,omitempty"`

	// Spec 137 PR-2: titles. Title / Annotations.Title are the emitted values
	// (what agents see). TitlePending is true when either title waits for
	// review. The remaining fields carry title text that may be unreviewed
	// and are administrator-only: ForScopedCaller clears them.
	Title        string `json:"title,omitempty"`
	TitlePending bool   `json:"title_pending"`
	// ConfigDenied: the tool is denied by enabled_tools / disabled_tools, so
	// its title cannot be approved (a client leaves it out of approve_titles).
	ConfigDenied bool `json:"config_denied,omitempty"`
	// TitleApprovable: the pending titles can be named in approve_titles now
	// (pending, not blocked, not config-denied, listed by the latest capture
	// of this process). Clients name only such tools.
	TitleApprovable bool `json:"title_approvable,omitempty"`
	// TitleApprovableWithServer: the server is quarantined and the pending
	// titles can be named in approve_titles of its security/approve request.
	TitleApprovableWithServer bool                       `json:"title_approvable_with_server,omitempty"`
	ApprovedTitle             string                     `json:"approved_title,omitempty"`
	PendingTitle              string                     `json:"pending_title,omitempty"`
	TitleInvalid              *storage.TitleInvalid      `json:"title_invalid,omitempty"`
	TitleEvidence             *storage.TitleHoldEvidence `json:"title_evidence,omitempty"`
	ApprovedAnnotationsTitle  string                     `json:"approved_annotations_title,omitempty"`
	PendingAnnotationsTitle   string                     `json:"pending_annotations_title,omitempty"`
	AnnotationsTitleInvalid   *storage.TitleInvalid      `json:"annotations_title_invalid,omitempty"`
	AnnotationsTitleEvidence  *storage.TitleHoldEvidence `json:"annotations_title_evidence,omitempty"`
}

// ForScopedCaller returns the agent-safe projection of a review (Spec 137
// FR-013a, FR-013c): emitted titles and the title_pending flag only, no
// pending or invalid title text, no title_approvable and no fingerprint (an unsalted digest over
// the hidden title would let a caller confirm a guessed one).
func (sr *ServerReview) ForScopedCaller() *ServerReview {
	if sr == nil {
		return nil
	}
	out := *sr
	out.Tools = make([]ReviewTool, len(sr.Tools))
	for i, t := range sr.Tools {
		// The emitted top-level title is administrator-only until the
		// re-emission release; the emitted annotations.title stays.
		t.Title, t.ApprovedTitle, t.PendingTitle, t.TitleInvalid, t.TitleEvidence = "", "", "", nil, nil
		t.ApprovedAnnotationsTitle, t.PendingAnnotationsTitle, t.AnnotationsTitleInvalid, t.AnnotationsTitleEvidence = "", "", nil, nil
		// Whether this process has observed the title is administrator
		// state, not something the scoped caller's listing shows.
		t.TitleApprovable, t.TitleApprovableWithServer = false, false
		t.CurrentHash = ""
		out.Tools[i] = t
	}
	return &out
}

type ReviewToolPrevious struct {
	Description  string                  `json:"description"`
	InputSchema  json.RawMessage         `json:"input_schema"`
	OutputSchema json.RawMessage         `json:"output_schema"`
	Annotations  *config.ToolAnnotations `json:"annotations"`
}

type ReviewToolDiff struct {
	Description  string `json:"description"`
	InputSchema  string `json:"input_schema"`
	OutputSchema string `json:"output_schema"`
	Annotations  string `json:"annotations"`
}

// GetReviewQueue composes one row for each quarantined server, each trusted
// server with pending or changed tool definitions, and (Spec 125) each server
// with held skills. A server with held tools keeps its kind and also carries
// its skill counts; a server whose only owed review is held skills gets a
// skill_review row.
func (r *Runtime) GetReviewQueue(ctx context.Context) (*ReviewQueue, error) {
	return r.GetReviewQueueWithSkills(ctx, true)
}

// GetReviewQueueWithSkills composes the queue with or without held skills.
// Without them (a caller that may not see held skills, FR-019a) no skill
// approval is read at all, so the cost of a scoped caller's request does not
// depend on how many skills are held.
func (r *Runtime) GetReviewQueueWithSkills(ctx context.Context, includeSkills bool) (*ReviewQueue, error) {
	cfg, err := r.GetConfig()
	if err != nil {
		return nil, err
	}
	queue := &ReviewQueue{Servers: make([]ReviewQueueRow, 0)}
	for i := range cfg.Servers {
		server := cfg.Servers[i]
		if server == nil {
			continue
		}
		records, err := r.storageManager.ListToolApprovals(server.Name)
		if err != nil {
			return nil, fmt.Errorf("list tool reviews for %q: %w", server.Name, err)
		}
		row := ReviewQueueRow{Server: server.Name, Quarantined: server.Quarantined, Enabled: server.Enabled}
		if server.Quarantined {
			row.ToolsCaptured = len(records)
		}
		row.TierCounts = make(map[contracts.Tier]int, 5)
		for _, tier := range []contracts.Tier{contracts.TierRead, contracts.TierWrite, contracts.TierDestructive, contracts.TierUnannotated, contracts.TierUnknown} {
			row.TierCounts[tier] = 0
		}
		for _, record := range records {
			row.TierCounts[reviewTier(record.CurrentAnnotations)]++
			switch record.Status {
			case storage.ToolApprovalStatusPending:
				row.Pending++
			case storage.ToolApprovalStatusChanged:
				row.Changed++
			}
			// Only titles that can be approved now are review items
			// (a retained record of an unlisted tool is not one).
			if r.TitleApprovable(record) {
				row.TitlesPending++
			}
			if since := reviewOwedSince(record); !since.IsZero() && (row.Since == nil || since.Before(*row.Since)) {
				row.Since = &since
			}
		}
		var skillsPending, skillsChanged int
		var skillsSince time.Time
		if includeSkills {
			skillsPending, skillsChanged, skillsSince, err = r.heldSkills(cfg, server)
		}
		if err != nil {
			// A failed skills read must not fail the whole queue: that would
			// be a 500 for every caller, which a scoped caller could observe
			// (FR-019a). Count no skills for this server, as the attention
			// subscriber does; the next read tries again.
			if r.logger != nil {
				r.logger.Warn("Review queue: cannot read skill records; counting none",
					zap.String("server", server.Name), zap.Error(err))
			}
			skillsPending, skillsChanged, skillsSince = 0, 0, time.Time{}
		}
		row.SkillsPending, row.SkillsChanged = skillsPending, skillsChanged
		heldTools := row.Pending+row.Changed+row.TitlesPending > 0
		if !server.Quarantined && !heldTools && skillsPending+skillsChanged == 0 {
			continue
		}
		switch {
		case server.Quarantined:
			row.Kind = "server_review"
		case heldTools:
			row.Kind = "tool_review"
			row.TierCounts = nil
		default:
			row.Kind = ReviewKindSkillReview
			row.TierCounts = nil
			if !skillsSince.IsZero() {
				row.Since = &skillsSince
			}
		}
		if server.Quarantined {
			row.Scan, _, _ = r.reviewScanFor(ctx, server.Name, true, records)
		}
		queue.Servers = append(queue.Servers, row)
	}
	sort.Slice(queue.Servers, func(i, j int) bool { return queue.Servers[i].Server < queue.Servers[j].Server })
	queue.Count = len(queue.Servers)
	return queue, nil
}

// GetServerReview returns a caller-independent review view. Server command,
// URL, environment, header, and argument values are redacted unconditionally.
func (r *Runtime) GetServerReview(ctx context.Context, serverName string) (*ServerReview, error) {
	// Spec 116 FR-017 (review round 1): the displayed configuration and the
	// incarnation come from ONE committed snapshot. Reading them separately
	// lets a same-name remove/re-add land in between, and the review would
	// show the old server's command or URL with the replacement's
	// incarnation, which the client echoes back as expected_incarnation.
	server, gen, hasGen, err := r.committedServerView(serverName)
	if err != nil {
		return nil, err
	}
	if server == nil {
		return nil, fmt.Errorf("%w: %q", ErrReviewServerNotFound, serverName)
	}
	if hook := r.testHooks.serverViewAfterRead; hook != nil {
		hook()
	}
	contractServer := contracts.Server{
		Name: server.Name, Protocol: server.Protocol, Command: server.Command,
		Args: append([]string(nil), server.Args...), WorkingDir: server.WorkingDir,
		URL: server.URL, Env: copyStringMap(server.Env), Headers: copyStringMap(server.Headers),
	}
	// Redaction.Argv treats a whole `sh -c "<command line>"` element as one leaf,
	// so a low-entropy secret inside it survives. The review payload is display
	// only (never echoed back through a write door), so it can afford the
	// token-level command-string rule that the shared read doors must not take.
	// It runs on the RAW element, before the generic pass: that pass can cut a
	// quoted inline value (--password='a b') mid-quote, leaving unbalanced
	// quoting that the token splitter then cannot group.
	for i, arg := range contractServer.Args {
		// Every element, not only whitespace-bearing ones: `API_KEY=@x;npx` is a
		// whole command line with no whitespace in it.
		contractServer.Args[i] = oauth.LiveRedaction.CommandString(arg)
	}
	oauth.RedactServerSecretFields(&contractServer)
	reviewServer := ReviewServer{
		Name: contractServer.Name, Transport: reviewTransport(server.Protocol),
		Command: contractServer.Command, Args: contractServer.Args, WorkingDir: contractServer.WorkingDir,
		URL: contractServer.URL, Env: contractServer.Env, Headers: contractServer.Headers,
		Quarantined: server.Quarantined, Enabled: server.Enabled, TrustMode: string(server.EffectiveTrustMode()),
		SourceRegistryID: server.SourceRegistryID, SourceRegistryProvenance: server.SourceRegistryProvenance,
	}
	if hasGen {
		reviewServer.Generation, reviewServer.Incarnation = gen.Gen, gen.Incarnation
	}
	// Approval commits policy; it does not wait for an upstream connection or
	// discovery. Keep readiness separate so an approved review never promises an
	// immediately successful call.
	switch {
	case !server.Enabled:
		reviewServer.Readiness = "disabled"
	case server.Quarantined:
		reviewServer.Readiness = "quarantined"
	default:
		reviewServer.Readiness = "disconnected"
		if r.upstreamManager != nil {
			if client, ok := r.upstreamManager.GetClient(serverName); ok && client != nil {
				if client.IsConnected() {
					reviewServer.Connected = true
					reviewServer.Readiness = "connected"
				} else {
					reviewServer.Readiness = reviewConnectionReadiness(client.GetConnectionInfo().State)
				}
			}
		}
	}
	// Stored records and the live capture state are published by different
	// writers. A capture holds captureSnapLock for persist + prune + stamp, so
	// reading both under the read lock yields one generation, never a mix.
	unlockCapture := r.rlockCaptureSnap(serverName)
	records, err := r.storageManager.ListToolApprovals(serverName)
	if err != nil {
		unlockCapture()
		return nil, fmt.Errorf("list tool reviews for %q: %w", serverName, err)
	}
	if hook := r.reviewAfterRecords; hook != nil {
		hook()
	}
	r.lastGoodToolsMu.RLock()
	if stamp, ok := r.lastCaptureAt[serverName]; ok {
		at := stamp
		reviewServer.LastCaptureAt = &at
	}
	liveNames := make(map[string]struct{}, len(r.lastGoodTools[serverName]))
	for _, t := range r.lastGoodTools[serverName] {
		liveNames[config.RawToolName(t)] = struct{}{}
	}
	r.lastGoodToolsMu.RUnlock()
	unlockCapture()
	for _, rec := range records {
		if _, ok := liveNames[rec.ToolName]; ok {
			reviewServer.LiveToolCount++
		}
	}
	reviewServer.DefinitionsCaptured = len(records) > 0
	reviewScan, scanFindings, covered := r.reviewScanFor(ctx, serverName, server.Quarantined, records)
	reviewServer.Scan = reviewScan
	result := &ServerReview{Server: reviewServer, Tools: make([]ReviewTool, 0, len(records))}
	if !reviewServer.DefinitionsCaptured {
		return result, nil
	}
	for _, record := range records {
		tool := ReviewTool{
			Name: record.ToolName, Description: record.CurrentDescription,
			InputSchema: rawSchema(record.CurrentSchema), OutputSchema: rawSchema(record.CurrentOutputSchema),
			Annotations: cloneToolAnnotations(record.CurrentAnnotations), Tier: reviewTier(record.CurrentAnnotations),
			ApprovalStatus: record.Status, Disabled: record.Disabled,
			ScanVerdict: reviewToolScanVerdict(scanFindings, serverName, record, covered[record.ToolName]),
			HeldReason:  record.HeldReason, HeldSignals: append([]string(nil), record.HeldSignals...),
		}
		tool.DefaultAllowed = reviewDefaultAllowed(tool)
		tool.CurrentHash = reviewFingerprint(record)
		// Spec 137: titles come from the record's title fields only. A
		// title an older binary left in an annotations snapshot is never
		// shown; the emitted annotations.title takes its place.
		// The row, its fingerprint and its titles come from one record
		// snapshot; the emitted titles are given only while that snapshot
		// is still the stored record under the title gate.
		titles := r.titleReviewForSnapshot(record, reviewServer.Incarnation)
		tool.Title = titles.Title
		if tool.Annotations != nil {
			// The diff below compares title-free snapshots; the emitted
			// annotations.title is set after it.
			tool.Annotations.Title = ""
		}
		tool.TitlePending = titles.Pending()
		tool.ConfigDenied = r.IsToolConfigDenied(serverName, record.ToolName)
		tool.TitleApprovable = r.TitleApprovable(record)
		tool.TitleApprovableWithServer = r.TitleApprovableWithServer(record)
		tool.ApprovedTitle, tool.PendingTitle, tool.TitleInvalid, tool.TitleEvidence = titles.ApprovedTitle, titles.PendingTitle, titles.TitleInvalid, titles.TitleEvidence
		tool.ApprovedAnnotationsTitle, tool.PendingAnnotationsTitle, tool.AnnotationsTitleInvalid, tool.AnnotationsTitleEvidence = titles.ApprovedAnnotationsTitle, titles.PendingAnnotationsTitle, titles.AnnotationsTitleInvalid, titles.AnnotationsEvidence
		if record.PreviousDescription != "" || record.PreviousSchema != "" || record.PreviousOutputSchema != "" || record.PreviousAnnotations != nil {
			prevAnn := cloneToolAnnotations(record.PreviousAnnotations)
			if prevAnn != nil {
				prevAnn.Title = ""
			}
			tool.Previous = &ReviewToolPrevious{
				Description: record.PreviousDescription, InputSchema: rawSchema(record.PreviousSchema),
				OutputSchema: rawSchema(record.PreviousOutputSchema), Annotations: prevAnn,
			}
		}
		if tool.Previous != nil {
			tool.Diff = buildReviewDiff(*tool.Previous, tool)
		}
		if tool.Annotations != nil {
			tool.Annotations.Title = titles.AnnotationsTitle
		}
		result.Tools = append(result.Tools, tool)
	}
	return result, nil
}

// reviewDefaultAllowed is the default selection of the review screens (D43.2).
// An already blocked tool stays blocked; an approved tool stays allowed; a
// pending or changed tool starts allowed only when it is read-only, the scan
// verified its current definition as clean and nothing holds it. Everything
// else (write, destructive, unannotated, unknown, not scanned, warnings,
// dangerous, held by a scan finding or coverage failure) starts unchecked.
func reviewDefaultAllowed(tool ReviewTool) bool {
	if tool.Disabled {
		return false
	}
	if tool.ApprovalStatus == storage.ToolApprovalStatusApproved {
		return true
	}
	// Spec 118: a held_reason of awaiting_review (the in-process scan came back
	// clean) is deliberately NOT cleared here. That scan is evidence only and
	// defeatable by paraphrase (RT-02), so it must not widen what the screens
	// pre-check: before it was recorded such a tool read "not_scanned" and
	// started unchecked, and it still does.
	return tool.Tier == contracts.TierRead && tool.ScanVerdict == "clean" && tool.HeldReason == ""
}

func reviewTier(annotations *config.ToolAnnotations) contracts.Tier {
	if annotations == nil {
		return contracts.TierUnknown
	}
	return contracts.AnnotationTier(annotations)
}

func reviewTransport(protocol string) string {
	if strings.EqualFold(protocol, "stdio") || protocol == "" {
		return "stdio"
	}
	return "http"
}

func rawSchema(value string) json.RawMessage {
	if value == "" || !json.Valid([]byte(value)) {
		return nil
	}
	return json.RawMessage(value)
}

func copyStringMap(value map[string]string) map[string]string {
	if value == nil {
		return nil
	}
	copy := make(map[string]string, len(value))
	for key, item := range value {
		copy[key] = item
	}
	return copy
}

// reviewScanFor composes the scan summary for a server's review: the verdict
// of the newest baseline job, its coverage of the captured definitions, the
// findings, and a per-tool map of which records that scan covers.
func (r *Runtime) reviewScanFor(ctx context.Context, serverName string, quarantined bool, records []*storage.ToolApprovalRecord) (*ReviewScan, []scanner.ScanFinding, map[string]bool) {
	scan, findings, job := r.reviewScanAndFindings(ctx, serverName)
	covered := make(map[string]bool, len(records))
	for _, record := range records {
		covered[record.ToolName] = reviewToolCovered(job, quarantined, serverName, record)
	}
	scan.Coverage, scan.ToolsScanned, scan.UnscannedTools = reviewCoverage(job, records, covered)
	return scan, findings, covered
}

// reviewCoverage derives the coverage value for the newest baseline job.
func reviewCoverage(job *scanner.ScanJob, records []*storage.ToolApprovalRecord, covered map[string]bool) (string, int, []string) {
	toolsScanned := 0
	if job != nil && job.ScanContext != nil {
		toolsScanned = job.ScanContext.ToolsExported
	}
	switch {
	case len(records) == 0:
		return ReviewScanCoverageNotCaptured, 0, nil
	case job != nil && (job.Status == scanner.ScanJobStatusPending || job.Status == scanner.ScanJobStatusRunning):
		return ReviewScanCoverageScanning, 0, nil
	case job == nil || job.Status != scanner.ScanJobStatusCompleted:
		return ReviewScanCoverageNone, 0, nil
	case toolsScanned == 0:
		return ReviewScanCoverageToolsNotScanned, 0, nil
	}
	var unscanned []string
	for _, record := range records {
		if !covered[record.ToolName] {
			unscanned = append(unscanned, record.ToolName)
		}
	}
	if len(unscanned) == 0 {
		return ReviewScanCoverageCurrent, toolsScanned, nil
	}
	sort.Strings(unscanned)
	return ReviewScanCoverageStale, toolsScanned, unscanned
}

// reviewToolCovered reports whether a completed scan analysed the tool's
// CURRENT definition. A wrong "covered" is the dangerous direction for a
// security banner, so every unknown resolves to not covered.
//
//   - A scan that exported no definitions covers nothing.
//   - A definition added or changed after the scan read its definitions
//     (DefinitionChangedAt after ScanContext.ToolsExportedAt, or StartedAt
//     for a scan that recorded no export time) is not covered.
//   - A scan that recorded per-tool definition digests (ToolHashes) covers a
//     tool only when its digest equals the digest of the record's current
//     definition, so a definition swapped inside the timing window is not
//     covered. Scans without digests (legacy) use the rules below unchanged.
//   - A scan that recorded its tool names covers exactly those tools.
//   - A legacy scan (no recorded names, ToolsExported > 0) covers approved
//     records, and pending records of a quarantined server (its whole toolset
//     was listed at admission). It does not cover a pending record of a
//     trusted server (a tool added after the baseline) or a changed record
//     with no change stamp (the change time is unknown).
func reviewToolCovered(job *scanner.ScanJob, quarantined bool, serverName string, record *storage.ToolApprovalRecord) bool {
	if job == nil || job.Status != scanner.ScanJobStatusCompleted || job.ScanContext == nil || job.ScanContext.ToolsExported == 0 {
		return false
	}
	// The scan analysed the definitions as exported, which can be well before
	// the engine stamps StartedAt (scanner resolution, image checks). Legacy
	// jobs carry no export time and fall back to StartedAt.
	analysedAt := job.StartedAt
	if !job.ScanContext.ToolsExportedAt.IsZero() {
		analysedAt = job.ScanContext.ToolsExportedAt
	}
	if !record.DefinitionChangedAt.IsZero() && record.DefinitionChangedAt.After(analysedAt) {
		return false
	}
	if len(job.ScanContext.ToolContractDigests) > 0 {
		// Output-aware scan: covered when ANY contract the scan analysed
		// under this name — the live export or a divergent ingested
		// contract (RT-06) — is the record's CURRENT contract, output
		// schema included (Sol r7 P2).
		digests, ok := job.ScanContext.ToolContractDigests[record.ToolName]
		if !ok {
			digests, ok = job.ScanContext.ToolContractDigests[serverName+":"+record.ToolName]
		}
		if !ok || (record.CurrentDescription == "" && record.CurrentSchema == "") {
			return false
		}
		return slices.Contains(digests, hash.ToolContractDigest(record.CurrentDescription, record.CurrentSchema, record.CurrentOutputSchema))
	}
	// Every scan below predates output-aware coverage: hash-bound (ToolHashes,
	// a description/input-only digest), name-only and count-only legacy jobs
	// never exported an output schema, so none of them analysed one. A record
	// whose current contract has one is not covered by any of them
	// (Sol r7/r8 P2).
	if reviewHasOutputSchema(record.CurrentOutputSchema) {
		return false
	}
	if len(job.ScanContext.ToolHashes) > 0 {
		// Hash-bound scan: the analysed definition must be the record's
		// CURRENT one. A record with no stored definition cannot be
		// compared, so it is not covered.
		scanned, ok := job.ScanContext.ToolHashes[record.ToolName]
		if !ok {
			scanned, ok = job.ScanContext.ToolHashes[serverName+":"+record.ToolName]
		}
		if !ok || (record.CurrentDescription == "" && record.CurrentSchema == "") {
			return false
		}
		return scanned == hash.ToolDefinitionDigest(record.CurrentDescription, record.CurrentSchema)
	}
	if len(job.ScanContext.ToolNames) > 0 {
		for _, name := range job.ScanContext.ToolNames {
			if name == record.ToolName || name == serverName+":"+record.ToolName {
				return true
			}
		}
		return false
	}
	switch record.Status {
	case storage.ToolApprovalStatusApproved:
		return true
	case storage.ToolApprovalStatusPending:
		return quarantined
	case storage.ToolApprovalStatusChanged:
		return !record.DefinitionChangedAt.IsZero()
	}
	return false
}

// reviewHasOutputSchema reports whether a stored output schema is present
// (absent, empty and JSON null all mean none).
func reviewHasOutputSchema(outputSchemaJSON string) bool {
	switch strings.TrimSpace(outputSchemaJSON) {
	case "", "null":
		return false
	}
	return true
}

// reviewScanAndFindings returns the newest baseline scan, its findings, and
// the job that supplied them (nil when there is none).
func (r *Runtime) reviewScanAndFindings(ctx context.Context, serverName string) (*ReviewScan, []scanner.ScanFinding, *scanner.ScanJob) {
	metas, err := r.storageManager.ListScanJobMetas(serverName)
	if err != nil {
		return &ReviewScan{Verdict: "not_scanned"}, nil, nil
	}
	// Dry runs are history only: the per-tool verdicts and what a confirmation
	// makes callable rest on the scan the approval gate reads.
	latest, latestPass2 := scanner.LatestDecisionMetas(metas, r.storageManager.GetScanJob)
	if latest == nil && latestPass2 == nil {
		return &ReviewScan{Verdict: "not_scanned"}, nil, nil
	}
	if latest == nil {
		latest = latestPass2
	}
	job, err := r.storageManager.GetScanJob(latest.ID)
	if err != nil || job == nil {
		return &ReviewScan{Verdict: "not_scanned", ReportID: latest.ID}, nil, nil
	}
	reports, err := r.storageManager.ListScanReportsByJob(job.ID)
	if err != nil {
		return &ReviewScan{Verdict: "not_scanned", ReportID: job.ID}, nil, job
	}
	primaryPass := scanner.ScanPassSecurityScan
	if latest == latestPass2 {
		primaryPass = scanner.ScanPassSupplyChainAudit
	}
	for _, report := range reports {
		for i := range report.Findings {
			report.Findings[i].ScanPass = primaryPass
		}
	}
	// The approval gate merges the newest completed supply-chain pass with the
	// baseline pass. Review must show the same findings and risk score rather
	// than presenting a clean baseline while the gate sees Pass 2 warnings.
	if latestPass2 != nil && latestPass2 != latest {
		if pass2, pass2Err := r.storageManager.GetScanJob(latestPass2.ID); pass2Err == nil && pass2 != nil && pass2.Status == scanner.ScanJobStatusCompleted {
			if pass2Reports, reportsErr := r.storageManager.ListScanReportsByJob(pass2.ID); reportsErr == nil {
				for _, report := range pass2Reports {
					for i := range report.Findings {
						report.Findings[i].ScanPass = scanner.ScanPassSupplyChainAudit
					}
				}
				reports = append(reports, pass2Reports...)
			}
		}
	}
	reports = deduplicateReviewPass2Findings(reports)
	aggregated := scanner.AggregateReportsWithJobStatus(job.ID, serverName, reports, job)
	if aggregated == nil {
		return &ReviewScan{Verdict: "not_scanned", ReportID: job.ID, ScannedAt: reviewTimestamp(job.CompletedAt)}, nil, job
	}
	verdict := aggregated.Verdict
	if verdict == "" {
		verdict = "not_scanned"
	}
	return &ReviewScan{Verdict: verdict, RiskScore: aggregated.RiskScore, ReportID: job.ID, ScannedAt: reviewTimestamp(aggregated.ScannedAt)}, aggregated.Findings, job
}

func deduplicateReviewPass2Findings(reports []*scanner.ScanReport) []*scanner.ScanReport {
	pass1 := make(map[string]struct{})
	for _, report := range reports {
		for _, finding := range report.Findings {
			if finding.ScanPass == scanner.ScanPassSecurityScan && !finding.Informational {
				pass1[finding.Scanner+"|"+finding.RuleID+"|"+finding.Title] = struct{}{}
			}
		}
	}
	for _, report := range reports {
		filtered := report.Findings[:0]
		for _, finding := range report.Findings {
			if finding.ScanPass == scanner.ScanPassSupplyChainAudit {
				if _, duplicate := pass1[finding.Scanner+"|"+finding.RuleID+"|"+finding.Title]; duplicate {
					continue
				}
			}
			filtered = append(filtered, finding)
		}
		report.Findings = filtered
	}
	return reports
}

func reviewTimestamp(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

// reviewToolScanVerdict is the per-tool scan verdict. covered says the latest
// scan analysed this tool's CURRENT definition: only then do its findings
// apply, and absence of findings means "clean". A tool the scan did not cover
// shows its held verdict (the Spec 086 in-process check of the current
// definition) or "not_scanned"; findings of an older scan describe an older
// definition and are not applied.
func reviewToolScanVerdict(findings []scanner.ScanFinding, serverName string, record *storage.ToolApprovalRecord, covered bool) string {
	verdict := ""
	if covered {
		for _, finding := range findings {
			if !reviewFindingMatchesTool(finding.Location, serverName, record.ToolName) {
				continue
			}
			if finding.ThreatLevel == scanner.ThreatLevelDangerous {
				return "dangerous"
			}
			if finding.ThreatLevel == scanner.ThreatLevelWarning {
				verdict = "warnings"
			}
		}
	}
	if verdict == "" {
		verdict = record.HeldVerdict
	}
	if verdict == "" {
		if covered {
			return "clean"
		}
		return "not_scanned"
	}
	return verdict
}

func reviewFindingMatchesTool(location, serverName, toolName string) bool {
	return location == "tool:"+toolName || location == serverName+":"+toolName
}

// reviewOwedSince is when a pending or changed tool started waiting for review.
// A changed tool keeps the ApprovedAt of its previous approval, so the change
// stamp is the honest time; a pending tool uses PendingSince. A tool with no
// stamp (a record filed before the stamps existed) reports none rather than an
// approval time that predates it.
func reviewOwedSince(record *storage.ToolApprovalRecord) time.Time {
	switch record.Status {
	case storage.ToolApprovalStatusChanged:
		return record.DefinitionChangedAt
	case storage.ToolApprovalStatusPending:
		return record.PendingSince
	}
	return time.Time{}
}
