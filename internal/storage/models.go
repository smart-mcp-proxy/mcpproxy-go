package storage

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// ErrToolApprovalNotFound is returned by GetToolApproval when no record
// exists for the requested server+tool key. Callers that want to distinguish
// "first time we've seen this tool" from a real read error (corrupt JSON,
// closed DB, mmap remap during compaction) MUST use errors.Is, not a generic
// `err != nil` check — a transient decode error must not be misread as
// "missing", which would otherwise silently overwrite a pending/changed
// record with a synthesized approved one.
var ErrToolApprovalNotFound = errors.New("tool approval not found")

// ErrUpstreamNotFound is returned by GetUpstream/GetUpstreamServer when no
// record exists for the requested server name. Callers that decide policy from
// the record MUST use errors.Is to tell it apart from a real read failure
// (corrupt record, closed DB, mmap remap): "no such server" is a verdict the
// caller can state, while an unreadable record means the caller knows nothing
// and must fail closed rather than answer "not configured".
var ErrUpstreamNotFound = errors.New("upstream not found")

// Bucket names for bbolt database
const (
	UpstreamsBucket       = "upstreams"
	ToolStatsBucket       = "toolstats"
	ToolHashBucket        = "toolhash"
	ToolApprovalBucket    = "tool_approvals"
	PromptApprovalBucket  = "prompt_approvals" // spec 100: per-prompt rug-pull baseline
	SkillApprovalBucket   = "skill_approvals"  // spec 125: per-skill review records
	SkillFileBucket       = "skill_files"      // spec 125: content-addressed text files of skills
	OAuthTokenBucket      = "oauth_tokens"     //nolint:gosec // bucket name, not a credential
	OAuthCompletionBucket = "oauth_completion"
	MetaBucket            = "meta"
	CacheBucket           = "cache"
	CacheStatsBucket      = "cache_stats"
	// SessionsBucket holds MCP transport/work session records.
	//
	// It is NOT "sessions". The server edition stores USER LOGIN sessions in a
	// bucket of that name, on the same BBolt database, and the two were silently
	// destroying each other:
	//
	//   - enforceSessionRetention (here) keeps the 100 newest keys and deletes the
	//     rest by raw key order, with no type check — evicting user auth sessions
	//     and logging people out at random.
	//   - the server edition's CleanupExpiredSessions unmarshals every value as an
	//     auth session; an MCP record has no expires_at, so its zero time reads as
	//     long expired and the record is deleted.
	//
	// Namespacing the bucket is what makes each side's sweep safe.
	SessionsBucket = "mcp_sessions"

	// LegacySessionsBucket is the pre-namespacing bucket. In the personal edition
	// it holds only MCP records; in the server edition it holds a mix of those and
	// user login sessions. migrateLegacySessions moves the MCP records out and
	// leaves the auth sessions where they are, so nobody is logged out.
	LegacySessionsBucket = "sessions"

	// Security scanner buckets (Spec 039)
	ScannersBucket           = "security_scanners"
	ScanJobsBucket           = "security_scan_jobs"
	ScanJobIndexBucket       = "security_scan_job_index" // lightweight ScanJobMeta index (MCP-2205)
	ScanReportsBucket        = "security_reports"
	IntegrityBaselinesBucket = "integrity_baselines"

	// ToolBaselineDecisionsBucket holds one marker per server stating that the
	// server's tool baseline has been decided (Spec 117 FR-020, #1567). Created
	// on first write; removed per server only together with its tool-approval
	// records.
	ToolBaselineDecisionsBucket = "tool_baseline_decisions"

	// TPABundleStateBucket holds the installation-wide Spec 101 anti-downgrade
	// state of the signed TPA bundle: key "state" (scanner.TPABundleState) and a
	// nested "history" bucket of activation rows. It is keyed by signing
	// authority, not by server, so server removal never purges it. Created
	// lazily on the first write, never by a read.
	TPABundleStateBucket = "tpa_bundle_state"

	// Onboarding wizard bucket (Spec 046)
	OnboardingBucket = "onboarding"
)

// Onboarding state keys (Spec 046)
const (
	OnboardingStateKey = "wizard_state"
)

// Onboarding step-status values (Spec 046; enum widened by Spec 080 FR-001).
const (
	// StepStatusCompleted means the user completed the step inside the wizard.
	StepStatusCompleted = "completed"
	// StepStatusCompletedExternal means the wizard's connect step was never
	// advanced, but at dismissal time the install showed positive evidence of
	// a connection made outside the wizard (a supported client currently
	// connected, or an MCP client has ever handshaked). Connect step only
	// (Spec 080 FR-002).
	StepStatusCompletedExternal = "completed_external"
	// StepStatusSkipped means the wizard was dismissed with the step
	// untouched and no external-connection evidence was established.
	StepStatusSkipped = "skipped"
)

// OnboardingState records whether the user has engaged with the first-run
// wizard, and which steps they completed or skipped. Persisted under
// OnboardingBucket / OnboardingStateKey. Absence of the record means
// "wizard has never been shown to this installation".
type OnboardingState struct {
	// Engaged is true once the wizard was shown and the user completed or
	// skipped it. Once true, the wizard does not auto-show again, even if
	// state regresses (e.g. user disconnects all clients).
	Engaged bool `json:"engaged"`

	// FirstShownAt is the timestamp of first wizard render.
	FirstShownAt *time.Time `json:"first_shown_at,omitempty"`

	// EngagedAt is the timestamp of completion or explicit skip.
	EngagedAt *time.Time `json:"engaged_at,omitempty"`

	// ConnectStepStatus is one of: "", "completed", "completed_external",
	// "skipped" (Spec 080 FR-001). "completed_external" records a dismissal
	// where the connect step was untouched but the install was already
	// connected outside the wizard (CLI, ConnectModal, manual config).
	ConnectStepStatus string `json:"connect_step_status,omitempty"`

	// ServerStepStatus is one of: "", "completed", "skipped".
	ServerStepStatus string `json:"server_step_status,omitempty"`

	// ClientConnectedAt records, per client id from the fixed connect client
	// registry (internal/connect.GetAllClients — never user input), the last
	// time a connect write succeeded for that client (Spec 109-b FR-042).
	// Written by the connect success path through UpdateOnboardingState so a
	// concurrent onboarding/mark write can never drop it. Consumed by the
	// Verify step / presence layer to tell "connected, never seen" apart from
	// "connected seconds ago, hasn't reconnected yet".
	ClientConnectedAt map[string]time.Time `json:"client_connected_at,omitempty"`

	// ClientLastSeen records the latest MCP initialize for a recognised client
	// alias. It is intentionally kept with onboarding state: presence is a
	// local UI concern and must still work when telemetry is disabled.
	ClientLastSeen       map[string]time.Time `json:"client_last_seen,omitempty"`
	ClientDisconnectedAt map[string]time.Time `json:"client_disconnected_at,omitempty"`

	// ClientLastFrom is the address of the ClientLastSeen sighting, under the
	// same keys (Spec 145 FR-053). Personal data: it is shown only by the
	// clients read doors, never by the onboarding document or telemetry.
	ClientLastFrom map[string]ClientAddressSighting `json:"client_last_from,omitempty"`

	// ClientCredentialObserved records, per client id, the LAST credential
	// classification an on-demand read produced (Spec 108-f FR-025, F11): what
	// the client's config held (client | admin_key | none | revoked | expired)
	// and when it was read. The stat-only GET /clients listing never reads a
	// config (Spec 075: no macOS App-Data prompt from a list), so this is how
	// it still reports a client that holds the admin key across restarts. It is
	// written only when the classification CHANGES, by every on-demand read
	// (GET /clients/{id}, GET /connect/{client}, the admin-key upgrade preview,
	// a connect write) and deleted on disconnect. Additive: an older binary
	// ignores it, and a record without it reads as "unknown".
	ClientCredentialObserved map[string]ClientCredentialObservation `json:"client_credential_observed,omitempty"`
}

// ClientAddressSighting is where a client connected from and when.
type ClientAddressSighting struct {
	clientaddr.Info
	At time.Time `json:"at"`
}

// ClientCredentialObservation is one on-demand credential classification of a
// client's config (see OnboardingState.ClientCredentialObserved).
type ClientCredentialObservation struct {
	State string    `json:"state"`
	At    time.Time `json:"at"`
}

// Meta keys
const (
	SchemaVersionKey       = "schema"
	DockerRecoveryStateKey = "docker_recovery_state"
	// BaselineSweepDoneKey marks that the one-shot informational baseline scan
	// sweep has already run on this installation. Presence of the record — not
	// its contents — is what suppresses a re-run, so the sweep stays one-shot
	// across restarts and upgrades.
	BaselineSweepDoneKey = "baseline_sweep_done"
	// OAuthSealCompactAdvisedKey (Spec 123 FR-016) is set, to the RFC3339
	// time of the first such write, by any write that replaced a plaintext
	// oauth_tokens value with an envelope, in that write's transaction: bbolt
	// does not zero freed pages, so the old plaintext can survive in the file
	// until it is compacted. Cleared only by a compaction that keeps no
	// backup.
	OAuthSealCompactAdvisedKey = "oauth_seal_compact_advised"
)

// BaselineSweepState records the outcome of the one-shot informational baseline
// scan sweep (the post-upgrade catch-up that scans pre-existing servers which
// have never been scanned). Stored in MetaBucket under BaselineSweepDoneKey.
// Absence of the record means "the sweep has never completed here".
type BaselineSweepState struct {
	// Version is the mcpproxy build version that completed the sweep. Recorded
	// for diagnostics; the sweep does not re-run on a version change.
	Version string `json:"version,omitempty"`
	// CompletedAt is when the sweep finished.
	CompletedAt time.Time `json:"completed_at"`
	// ServersScanned is how many servers the sweep actually scanned.
	ServersScanned int `json:"servers_scanned"`
	// Findings is the total number of findings the sweep's scans produced.
	Findings int `json:"findings"`
}

// ScanDefaultNoticeDoneKey holds the ScanDefaultNoticeState marker in
// MetaBucket (spec 120 FR-011): the one-time startup notice that servers with
// no trust_mode now run under scan has been logged (or found nothing to say).
const ScanDefaultNoticeDoneKey = "scan_default_notice_done"

// ScanDefaultNoticeState records that the one-time scan-default startup notice
// ran on this installation. Absence means "never evaluated with at least one
// configured server": a fresh install with no servers leaves it unset so the
// first start that has servers still gets the notice.
type ScanDefaultNoticeState struct {
	// NoticedAt is when the notice ran.
	NoticedAt time.Time `json:"noticed_at"`
	// Servers names the enabled servers that were running under the scan
	// default at that time (empty when there was nothing to warn about).
	Servers []string `json:"servers,omitempty"`
}

// ReadOnlyPrecedenceNoticeDoneKey holds the ReadOnlyPrecedenceNoticeState
// marker in MetaBucket (#2231): the one-time startup notice naming approved
// tools that moved from the destructive tier to read when readOnlyHint=true
// started to outrank destructiveHint=true has run.
const ReadOnlyPrecedenceNoticeDoneKey = "readonly_precedence_notice_done"

// ReadOnlyPrecedenceNoticeState records that the one-time #2231 notice ran on
// this installation. Absence means it never ran.
type ReadOnlyPrecedenceNoticeState struct {
	// NoticedAt is when the notice ran.
	NoticedAt time.Time `json:"noticed_at"`
	// Tools names ("server:tool") the approved tools whose tier moved from
	// destructive to read (empty when there were none).
	Tools []string `json:"tools,omitempty"`
	// ReleasedHolds names ("server:tool") the held (changed) tools held for
	// the old destructive -> read dispatch move, which no longer holds them.
	ReleasedHolds []string `json:"released_holds,omitempty"`
}

// BundleReprotectDoneKey holds the BundleReprotectState marker in MetaBucket.
const BundleReprotectDoneKey = "tpa_bundle_reprotect_done"

// BundleReprotectState records the last TPA bundle for which the post-activation
// re-protection sweep (Spec 101 FR-019, tasks B17) completed with zero failures.
// Stored in MetaBucket under BundleReprotectDoneKey. Absence (the zero value)
// means "no sweep has completed here". It is installation-wide state and is not
// touched by server purge.
type BundleReprotectState struct {
	// FullDigest is the full SHA-256 of the bundle the sweep covered.
	FullDigest string `json:"full_digest"`
	// CompletedAt is when the sweep finished.
	CompletedAt time.Time `json:"completed_at"`
}

// Current schema version
const CurrentSchemaVersion = 3

// OutputSchemaHashSchemaVersion is the schema version that starts including
// MCP outputSchema in the tool approval hash baseline.
const OutputSchemaHashSchemaVersion = 3

// AnnotationHashSchemaVersion is the per-record HashSchemaVersion that starts
// folding the safety-relevant tool annotation hints (readOnlyHint,
// destructiveHint, idempotentHint, openWorldHint) into the tool approval hash
// (red-team RT-03). Tools whose effective hints are the MCP defaults keep a
// byte-identical hash, so only tools with non-default hints get a new hash;
// records below this version are migrated by the formula-change path in
// runtime.checkToolApprovals without re-review when their stored contract
// still matches.
const AnnotationHashSchemaVersion = 4

// UnambiguousHashSchemaVersion is the per-record HashSchemaVersion whose tool
// approval hash encodes every field length-prefixed, with an explicit marker
// for an absent output schema (issue #1606). The v4 formula joined the fields
// with an unescaped '|' and left an absent output schema out, so
// (D, I, O) and (D+"|"+I, O, none) shared one hash. Records below this version
// are re-baselined by the formula-migration path in runtime.checkToolApprovals
// only when their v4 ApprovedHash covers the stored contract and that contract
// is still the one the server serves; any other contract is marked changed.
const UnambiguousHashSchemaVersion = 5

// ToolApprovalHashSchemaVersion is the HashSchemaVersion stamped on every tool
// approval record whose hashes this binary computes.
const ToolApprovalHashSchemaVersion = UnambiguousHashSchemaVersion

// UpstreamRecord represents an upstream server record in storage
type UpstreamRecord struct {
	ID             string                  `json:"id"`
	Name           string                  `json:"name"`
	URL            string                  `json:"url,omitempty"`
	Protocol       string                  `json:"protocol,omitempty"` // stdio, http, sse, streamable-http, auto
	Command        string                  `json:"command,omitempty"`
	Args           []string                `json:"args,omitempty"`
	WorkingDir     string                  `json:"working_dir,omitempty"` // Working directory for stdio servers
	Env            map[string]string       `json:"env,omitempty"`
	Headers        map[string]string       `json:"headers,omitempty"` // For HTTP authentication
	OAuth          *config.OAuthConfig     `json:"oauth,omitempty"`   // OAuth configuration
	Enabled        bool                    `json:"enabled"`
	Quarantined    bool                    `json:"quarantined"` // Security quarantine status
	Created        time.Time               `json:"created"`
	Updated        time.Time               `json:"updated"`
	Isolation      *config.IsolationConfig `json:"isolation,omitempty"`        // Per-server isolation settings
	ReconnectOnUse bool                    `json:"reconnect_on_use,omitempty"` // Attempt reconnection on tool call
	// AutoApproveToolChanges (MCP-2930/MCP-2940) is the per-server intent to
	// auto-approve new/changed tools past the trust baseline. Tri-state *bool.
	// Persisted to BBolt because SaveConfiguration rebuilds the JSON config's
	// server list from these records — a field absent here is wiped on the
	// next mutation, so REST/UI toggling (MCP-2932) and runtime enforcement
	// (MCP-2931) would not survive a save/restart without it.
	AutoApproveToolChanges *bool `json:"auto_approve_tool_changes,omitempty"`
	// TrustMode (spec 086) is the per-server trust tier (auto|scan|manual) that
	// governs new-server admission and tool-change approval. Persisted to BBolt
	// for the same reason as AutoApproveToolChanges: SaveConfiguration rebuilds
	// the JSON server list from these records, so a REST/UI/MCP-set trust_mode
	// would be wiped on the next save without it.
	TrustMode             string          `json:"trust_mode,omitempty"`
	ToolArgumentErrorMode string          `json:"tool_argument_error_mode,omitempty"`
	LauncherWaitTimeout   config.Duration `json:"launcher_wait_timeout,omitempty"` // Spec 046: max wait for locally-launched HTTP/SSE upstream URL to become reachable
	EnabledTools          []string        `json:"enabled_tools,omitempty"`         // Allowlist: only these tools are exposed
	DisabledTools         []string        `json:"disabled_tools,omitempty"`        // Denylist: these tools are hidden
	// MCP-866: persist a server's registry origin + provenance so the
	// approval/quarantine view and the custom-origin skip_quarantine guard
	// survive a restart.
	SourceRegistryID         string `json:"source_registry_id,omitempty"`
	SourceRegistryProvenance string `json:"source_registry_provenance,omitempty"`
	// Spec 074: per-server discovery/health-check interval overrides, persisted
	// so REST-API/UI-set overrides survive a restart. *Duration tri-state:
	// nil = inherit, pointer-to-0s = disabled, positive = interval.
	HealthCheckInterval   *config.Duration `json:"health_check_interval,omitempty"`
	ToolDiscoveryInterval *config.Duration `json:"tool_discovery_interval,omitempty"`
	// MCP-3322: per-server MCP `initialize` handshake deadline override,
	// persisted so a REST/UI/CLI-set init_timeout survives a restart.
	InitTimeout *config.Duration `json:"init_timeout,omitempty"`
	// Spec 084: per-server toon_output override ("" = inherit global),
	// persisted so the override survives a restart and a SaveConfiguration
	// rebuild of the JSON server list.
	ToonOutput string `json:"toon_output,omitempty"`
	// Spec 093: per-server concurrency-limit overrides, persisted for the same
	// reason as the interval overrides above — SaveConfiguration rebuilds the
	// JSON server list from these records, so a REST/UI-set limit would be
	// wiped on the next save without them. Tri-state: nil = inherit the
	// per-server default set, 0 = opt out, positive = override.
	MaxConcurrentRequests *int             `json:"max_concurrent_requests,omitempty"`
	QueueSize             *int             `json:"queue_size,omitempty"`
	QueueTimeout          *config.Duration `json:"queue_timeout,omitempty"`
	// ExposePrompts is the per-server override for exposing upstream prompts
	// through mcpproxy's aggregated prompts/list and prompts/get.
	ExposePrompts *bool `json:"expose_prompts,omitempty"`
	// ExposeSkills is the per-server override for reading the server's skills
	// (Spec 125): nil follows enable_skills, false excludes the server.
	ExposeSkills *bool `json:"expose_skills,omitempty"`
	// UpstreamInstructions is the per-server Spec 146 switch ("review"|"off").
	UpstreamInstructions string `json:"upstream_instructions,omitempty"`
	// ExposeResources is the per-server override for aggregating upstream
	// resources (Spec 139): nil follows the capability, false excludes.
	ExposeResources *bool `json:"expose_resources,omitempty"`
	// ClientFeatures lists which of the calling client's elicitation, sampling
	// and roots this server may use (#1964).
	ClientFeatures []string `json:"client_features,omitempty"`
	// ForwardHeaders (Spec 112) is the per-server allowlist of inbound MCP
	// client header NAMES to forward on tools/call. Names only, never values.
	// Persisted here because SaveConfiguration rebuilds the JSON server list
	// from these records: a field absent here is wiped on the next mutation.
	ForwardHeaders []string `json:"forward_headers,omitempty"`
	// DependsOn names the services the server waits for; persisted for the
	// same reason as ForwardHeaders.
	DependsOn []string `json:"depends_on,omitempty"`

	// Generation and Incarnation are the committed ServerGen of the config
	// commit that last wrote this row (Spec 116). A row written before Spec
	// 116 reads as zero; the next commit that writes it stamps it.
	Generation  int64 `json:"generation,omitempty"`
	Incarnation int64 `json:"incarnation,omitempty"`
	// OAuthEpoch is the generation of the commit that created the row or
	// last cleared its OAuth state (Spec 116 PR2b, #1607). OAuth token,
	// client and completion writes bound to {Incarnation, OAuthEpoch} land
	// only while the row still carries both. 0 on a row written before PR2b.
	OAuthEpoch int64 `json:"oauth_epoch,omitempty"`
}

// ToolStatRecord represents tool usage statistics
type ToolStatRecord struct {
	ToolName string    `json:"tool_name"`
	Count    uint64    `json:"count"`
	LastUsed time.Time `json:"last_used"`
}

// ToolHashRecord represents a tool hash for change detection
type ToolHashRecord struct {
	ToolName string    `json:"tool_name"`
	Hash     string    `json:"hash"`
	Updated  time.Time `json:"updated"`
}

// ToolApprovalStatus constants for tool-level quarantine
const (
	ToolApprovalStatusApproved = "approved"
	ToolApprovalStatusPending  = "pending"
	ToolApprovalStatusChanged  = "changed"
)

// Tool hold reasons (spec 086, FR-018). They explain why the trust_mode: scan
// gate refused to auto-approve a tool and left it for human review, so the
// tool-approval surfaces can show WHY a tool is held, not merely THAT it is.
// Empty on records held for any other reason (manual mode, plain quarantine) and
// on every record written before this field existed — back-compat by omission.
const (
	// ToolHeldReasonScanFindings: the offline TPA scan returned a non-clean
	// verdict. HeldSignals names the matched check ids.
	ToolHeldReasonScanFindings = "scan_findings"
	// ToolHeldReasonScanCoverage: the scan itself could not be trusted (a check
	// failed, or the signature bundle was unavailable), so the gate failed closed
	// with no findings to show.
	ToolHeldReasonScanCoverage = "scan_coverage"
	// ToolHeldReasonAwaitingReview: the in-process scan of the tool's current
	// definition came back clean (HeldVerdict "clean", no signals), yet the tool
	// stays held — a changed or newly pending contract is always reviewed by an
	// operator in manual and scan trust modes (RT-02), and a clean verdict never
	// approves it. Evidence only: it is neither a threat nor a precaution.
	ToolHeldReasonAwaitingReview = "awaiting_review"
)

// MaxToolHeldSignals caps how many matched check ids are persisted on an
// approval record. The evidence is a review hint, not an audit log (the full
// finding set lives on the scan report), so a small deterministic prefix keeps
// records compact.
const MaxToolHeldSignals = 16

// ToolApprovalRecord represents a tool's approval status for tool-level quarantine.
// When a tool is first discovered, it starts as "pending". Once approved, it becomes "approved".
// If the tool's description or schema changes after approval, it becomes "changed".
type ToolApprovalRecord struct {
	ServerName        string `json:"server_name"`
	ToolName          string `json:"tool_name"`
	ApprovedHash      string `json:"approved_hash"`
	CurrentHash       string `json:"current_hash"`
	HashSchemaVersion uint64 `json:"hash_schema_version,omitempty"`
	// CurrentHashSchemaVersion is the hash formula version CurrentHash was
	// computed with, stamped by every runtime write that recomputes
	// CurrentHash. Zero means unknown (a record written before this field
	// existed). ApproveCurrentHash uses it so an approval that copies
	// CurrentHash into ApprovedHash carries the version of the hash it copied
	// (red-team RT-03, Sol r4 P1). Additive and omitted when zero.
	CurrentHashSchemaVersion uint64                  `json:"current_hash_schema_version,omitempty"`
	Status                   string                  `json:"status"` // "approved", "pending", "changed"
	ApprovedAt               time.Time               `json:"approved_at"`
	ApprovedBy               string                  `json:"approved_by"`
	PreviousDescription      string                  `json:"previous_description,omitempty"`
	CurrentDescription       string                  `json:"current_description,omitempty"`
	PreviousAnnotations      *config.ToolAnnotations `json:"previous_annotations,omitempty"`
	CurrentAnnotations       *config.ToolAnnotations `json:"current_annotations,omitempty"`
	PreviousSchema           string                  `json:"previous_schema,omitempty"`
	CurrentSchema            string                  `json:"current_schema,omitempty"`
	PreviousOutputSchema     string                  `json:"previous_output_schema,omitempty"`
	CurrentOutputSchema      string                  `json:"current_output_schema,omitempty"`
	Disabled                 bool                    `json:"disabled,omitempty"`

	// DefinitionChangedAt is when the stored CurrentDescription,
	// CurrentSchema or CurrentOutputSchema last differed from the prior
	// record. BoltDB.SaveToolApproval stamps it inside its write transaction
	// (one seam for every writer) and carries the prior value otherwise. A
	// brand-new record stays zero: first capture is not a change, so a scan
	// that preceded capture is not made stale by it. Annotations are
	// excluded, like the approval hash. It is never part of the hash. The
	// review composer compares it with the scan start to decide whether a
	// scan covers the current definition. Additive and omitted when zero.
	DefinitionChangedAt time.Time `json:"definition_changed_at,omitzero"`

	// PendingSince is when the tool began waiting as pending. BoltDB.
	// SaveToolApproval stamps it (one seam for every writer): a pending record
	// with no prior pending record gets now, a prior pending record's value is
	// carried, and any other status clears it. Records filed before this field
	// existed stay zero: their age is unknown and the review queue reports
	// them undated. Additive and omitted when zero.
	PendingSince time.Time `json:"pending_since,omitzero"`

	// HeldReason, HeldVerdict and HeldSignals carry the scan evidence that made
	// the trust_mode: scan gate hold this tool for human review (spec 086
	// FR-018). They are set ONLY on the pass that performs the hold and cleared
	// whenever the record leaves the held state, so they always describe the
	// CURRENT hold. All three are additive and omitempty: records written before
	// this field existed (and every record held for a non-scan reason) decode
	// with them empty and render as they always did.
	//
	// HeldReason is one of the ToolHeldReason* constants.
	HeldReason string `json:"held_reason,omitempty"`
	// HeldVerdict is the offline scanner's baseline verdict at hold time
	// ("dangerous" / "warnings"; "clean" when only coverage failed).
	HeldVerdict string `json:"held_verdict,omitempty"`
	// HeldSignals lists the deterministic check ids that matched, e.g.
	// "tpa.TPA-2026-0001.hidden_instruction" or "phrase.injection". Deduplicated,
	// order-stable, capped at MaxToolHeldSignals.
	HeldSignals []string `json:"held_signals,omitempty"`

	// IdentityKeyed marks a record written by a Spec 105 (FR-009) binary,
	// which keys every record by the tool's exact RAW upstream name. Every
	// post-105 writer stamps it (internal/runtime/tool_quarantine.go
	// saveToolApproval: the discovery producer, ApproveTools, BlockTools, the
	// user toggle). A record WITHOUT the stamp was written by a pre-105
	// binary, whose discovery producer filed a raw "ns:erase" under the
	// COLLAPSED key "erase" — so only an unstamped record can be the collapsed
	// sibling of a namespaced tool, and only unstamped siblings are consulted
	// by the legacy carry-over in checkToolApprovals and the legacy
	// re-admission in internal/server/tool_gate.go readToolApprovalRecord.
	// The stamp bounds that migration logic to the upgrade: once a store has
	// been rewritten by a post-105 binary, a sibling record is a genuine
	// sibling and lends nothing to another raw name (FR-009: a record can
	// neither inherit nor disturb the record of a sibling). Additive and
	// omitempty: pre-105 records decode with it false.
	IdentityKeyed bool `json:"identity_keyed,omitempty"`

	// Spec 137 PR-2: display-text review of the two titles (the top-level
	// title and annotations.title). A title is never part of the contract,
	// the approval hash or the scan of the contract: these fields hold its
	// own approved/live pair. The live annotations.title is kept here, not in
	// CurrentAnnotations, so that the contract path never reads or writes
	// title text (FR-010b). All additive and omitempty: an older binary drops
	// them on its next write, and the next capture decides the titles again
	// (FR-016, fail-closed).
	//
	// CurrentTitle / CurrentAnnotationsTitle are the live, valid, normalised
	// values ("" = absent or invalid); *Invalid carry the FR-002 reason and
	// preview when the live value is invalid. ApprovedTitle /
	// ApprovedAnnotationsTitle are the last approved values ("" = none).
	CurrentTitle                   string             `json:"current_title,omitempty"`
	CurrentTitleInvalid            *TitleInvalid      `json:"current_title_invalid,omitempty"`
	ApprovedTitle                  string             `json:"approved_title,omitempty"`
	CurrentAnnotationsTitle        string             `json:"current_annotations_title,omitempty"`
	CurrentAnnotationsTitleInvalid *TitleInvalid      `json:"current_annotations_title_invalid,omitempty"`
	ApprovedAnnotationsTitle       string             `json:"approved_annotations_title,omitempty"`
	TitleHeldEvidence              *TitleHoldEvidence `json:"title_held_evidence,omitempty"`
	AnnotationsTitleHeldEvidence   *TitleHoldEvidence `json:"annotations_title_held_evidence,omitempty"`
}

// TitleInvalid is why a live title was refused (FR-002) plus a bounded,
// escaped preview. The raw value is never stored.
type TitleInvalid = toollisting.InvalidTitle

// Title hold reasons (Spec 137 FR-010): why a live title is withheld.
const (
	// TitleHeldReasonScanFindings: the title-only scan reported a tiered
	// finding.
	TitleHeldReasonScanFindings = "scan_findings"
	// TitleHeldReasonScanCoverage: the title-only scan could not be trusted.
	TitleHeldReasonScanCoverage = "scan_coverage"
	// TitleHeldReasonManual: trust_mode manual; a reviewer approves titles.
	TitleHeldReasonManual = "manual"
	// TitleHeldReasonInvalid: the live title failed FR-002.
	TitleHeldReasonInvalid = "invalid"
	// TitleHeldReasonAwaitingContract: the record is pending or changed; its
	// titles are approved together with its contract.
	TitleHeldReasonAwaitingContract = "awaiting_contract"
)

// TitleHoldEvidence explains why one title field is withheld. ValueDigest is
// the SHA-256 of the withheld live value, so evidence is never shown for a
// value it was not computed on.
type TitleHoldEvidence struct {
	Reason      string   `json:"reason"`
	Verdict     string   `json:"verdict,omitempty"`
	Signals     []string `json:"signals,omitempty"`
	ValueDigest string   `json:"value_digest,omitempty"`
}

// Restricts reports whether the record carries a fact that binds the tool
// beyond a plain approval: a quarantine lock (pending / changed) or the
// user's Disabled block. It is the shared reader rule for a pre-Spec-105
// COLLAPSED record — a raw "ns:erase" that an older binary filed under
// "erase": such a record may approve only the exact raw name it stores, but
// its lock or block must keep binding the namespaced name it may have been
// filed for while no exact record exists (internal/server/tool_gate.go
// readToolApprovalRecord). The discovery producer
// (internal/runtime/tool_quarantine.go checkToolApprovals) carries the
// user's Disabled block onto the new exact record and, under an active gate,
// adopts the lock with its evidence — only from an unstamped sibling
// (IdentityKeyed) — and its end-of-pass stamping leaves a restricting orphan
// unstamped so it can be consulted once when its tool reappears.
func (r *ToolApprovalRecord) Restricts() bool {
	if r == nil {
		return false
	}
	if r.Disabled {
		return true
	}
	switch r.Status {
	case ToolApprovalStatusPending, ToolApprovalStatusChanged:
		return true
	default:
		return false
	}
}

// SetScanHold records the evidence of a trust_mode: scan hold on the record.
// Signals are deduplicated in first-seen order and capped at MaxToolHeldSignals.
func (r *ToolApprovalRecord) SetScanHold(reason, verdict string, signals []string) {
	seen := make(map[string]bool, len(signals))
	out := make([]string, 0, len(signals))
	for _, s := range signals {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) == MaxToolHeldSignals {
			break
		}
	}
	r.HeldReason = reason
	r.HeldVerdict = verdict
	if len(out) == 0 {
		r.HeldSignals = nil
		return
	}
	r.HeldSignals = out
}

// ApproveCurrentHash copies CurrentHash into ApprovedHash. HashSchemaVersion
// follows the copied hash: it takes CurrentHashSchemaVersion when that is known
// and is kept otherwise. A legacy hint-free CurrentHash must not be stamped as
// the hint-aware version (Sol r2 P1), and a CurrentHash this binary recomputed
// must not keep a legacy version whose unknown-hints wildcard would let a later
// annotation flip match it unchecked (Sol r4 P1).
func (r *ToolApprovalRecord) ApproveCurrentHash() {
	r.ApprovedHash = r.CurrentHash
	if r.CurrentHashSchemaVersion != 0 {
		r.HashSchemaVersion = r.CurrentHashSchemaVersion
	}
}

// ClearScanHold drops any scan-hold evidence. Called on every transition out of
// the held state so an approved record never renders a stale TPA badge.
func (r *ToolApprovalRecord) ClearScanHold() {
	r.HeldReason = ""
	r.HeldVerdict = ""
	r.HeldSignals = nil
}

// ErrPromptApprovalNotFound is returned by GetPromptApproval when no record
// exists (wrapped so callers can errors.Is it). A real read/decode failure
// returns a different error and MUST NOT be treated as "missing".
var ErrPromptApprovalNotFound = errors.New("prompt approval not found")

// PromptApprovalRecord is the per-(server, prompt) rug-pull baseline for
// aggregated upstream prompts (spec 100). It is the prompt analogue of
// ToolApprovalRecord, deliberately parallel — NOT a shared bucket — because the
// server:tool and server:prompt key spaces would collide and the tool record
// carries schema/scan fields prompts never use.
//
// It baselines ADVERTISED LIST METADATA ONLY (name + description + arguments);
// get-time prompts/get message content is out of scope and not baselineable
// here (spec 100 Non-Goals). Previous* fields are retained so a metadata revert
// is detectable (server swaps a description back → auto re-approve).
type PromptApprovalRecord struct {
	ServerName          string    `json:"server_name"`
	PromptName          string    `json:"prompt_name"`
	ApprovedHash        string    `json:"approved_hash"`
	CurrentHash         string    `json:"current_hash"`
	HashSchemaVersion   uint64    `json:"hash_schema_version,omitempty"`
	Status              string    `json:"status"` // "approved", "pending", "changed"
	ApprovedAt          time.Time `json:"approved_at"`
	ApprovedBy          string    `json:"approved_by"`
	PreviousDescription string    `json:"previous_description,omitempty"`
	CurrentDescription  string    `json:"current_description,omitempty"`
	PreviousArguments   string    `json:"previous_arguments,omitempty"`
	CurrentArguments    string    `json:"current_arguments,omitempty"`
	Disabled            bool      `json:"disabled,omitempty"`
}

// PromptApprovalKey returns the storage key for a prompt approval record.
func PromptApprovalKey(serverName, promptName string) string {
	return serverName + ":" + promptName
}

// Key returns the storage key for this prompt approval record.
func (r *PromptApprovalRecord) Key() string {
	return PromptApprovalKey(r.ServerName, r.PromptName)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (r *PromptApprovalRecord) MarshalBinary() ([]byte, error) {
	return json.Marshal(r)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (r *PromptApprovalRecord) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, r)
}

// ToolApprovalKey returns the storage key for a tool approval record.
func ToolApprovalKey(serverName, toolName string) string {
	return serverName + ":" + toolName
}

// Key returns the storage key for this tool approval record.
func (r *ToolApprovalRecord) Key() string {
	return ToolApprovalKey(r.ServerName, r.ToolName)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (r *ToolApprovalRecord) MarshalBinary() ([]byte, error) {
	return json.Marshal(r)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (r *ToolApprovalRecord) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, r)
}

// OAuthTokenRecord represents stored OAuth tokens for a server
type OAuthTokenRecord struct {
	ServerName   string    `json:"server_name"`            // Storage key (serverName_hash format)
	DisplayName  string    `json:"display_name,omitempty"` // Actual server name (for RefreshManager lookup)
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type"`
	ExpiresAt    time.Time `json:"expires_at"`
	Scopes       []string  `json:"scopes,omitempty"`
	Created      time.Time `json:"created"`
	Updated      time.Time `json:"updated"`
	// ClientID and ClientSecret are persisted for DCR (Dynamic Client Registration)
	// These are required for token refresh when using DCR-obtained credentials
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	// CallbackPort and RedirectURI are persisted for OAuth redirect URI port persistence (Spec 022)
	// These ensure re-authentication uses the same port registered during DCR
	CallbackPort int    `json:"callback_port,omitempty"` // Port used during DCR for redirect_uri
	RedirectURI  string `json:"redirect_uri,omitempty"`  // Full redirect URI registered with DCR
	// OAuthEpoch is the credential binding epoch the record was written
	// under (Spec 116 PR2b, #1607): the OAuthEpoch of the server's row when a
	// bound writer saved it. A bound reader ignores a record of another
	// epoch. 0 on a record written before PR2b, which only a binding with
	// epoch 0 reads.
	OAuthEpoch int64 `json:"oauth_epoch,omitempty"`
	// Revision is set from the oauth_tokens bucket's sequence on every write
	// of the record (review R7.3). A binding-conditional clear acts only on
	// the exact revision its caller inspected, so a parked clear never
	// erases a record somebody rewrote meanwhile.
	Revision uint64 `json:"revision,omitempty"`
	// Issuer, DiscoveryTarget and IssuerSource are the authorization server
	// the credentials belong to (Spec 135 FR-013); read them together through
	// IssuerBinding. All empty on a row written before Spec 135.
	// MixUpProtected is set when the login that wrote the grant checked the
	// callback's issuer.
	Issuer          string `json:"issuer,omitempty"`
	DiscoveryTarget string `json:"discovery_target,omitempty"`
	IssuerSource    string `json:"issuer_source,omitempty"`
	MixUpProtected  bool   `json:"mix_up_protected,omitempty"`
}

// GetServerName returns the actual server name for RefreshManager lookup.
// Falls back to ServerName if DisplayName is not set (for backward compatibility).
func (r *OAuthTokenRecord) GetServerName() string {
	if r.DisplayName != "" {
		return r.DisplayName
	}
	return r.ServerName
}

// OAuthCompletionEvent represents an OAuth completion event for cross-process notification
type OAuthCompletionEvent struct {
	ServerName  string     `json:"server_name"`
	CompletedAt time.Time  `json:"completed_at"`
	ProcessedAt *time.Time `json:"processed_at,omitempty"` // Nil if not yet processed by server
	// Incarnation and OAuthEpoch are the credential binding of the instance
	// that completed the login (Spec 116 PR2b, T055c). The consumer drops
	// an event whose binding is not the registered instance's. Zero on an
	// event written by an unbound caller or before PR2b.
	Incarnation int64 `json:"incarnation,omitempty"`
	OAuthEpoch  int64 `json:"oauth_epoch,omitempty"`
}

// DockerRecoveryState represents the persistent state of Docker recovery
// This allows recovery to resume after application restart
type DockerRecoveryState struct {
	LastAttempt      time.Time `json:"last_attempt"`
	FailureCount     int       `json:"failure_count"`
	DockerAvailable  bool      `json:"docker_available"`
	RecoveryMode     bool      `json:"recovery_mode"`
	LastError        string    `json:"last_error,omitempty"`
	AttemptsSinceUp  int       `json:"attempts_since_up"` // Attempts since Docker was last available
	LastSuccessfulAt time.Time `json:"last_successful_at,omitempty"`
}

// MarshalBinary implements encoding.BinaryMarshaler
func (u *UpstreamRecord) MarshalBinary() ([]byte, error) {
	return json.Marshal(u)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (u *UpstreamRecord) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, u)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (t *ToolStatRecord) MarshalBinary() ([]byte, error) {
	return json.Marshal(t)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (t *ToolStatRecord) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, t)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (h *ToolHashRecord) MarshalBinary() ([]byte, error) {
	return json.Marshal(h)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (h *ToolHashRecord) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, h)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (o *OAuthTokenRecord) MarshalBinary() ([]byte, error) {
	return json.Marshal(o)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (o *OAuthTokenRecord) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, o)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (e *OAuthCompletionEvent) MarshalBinary() ([]byte, error) {
	return json.Marshal(e)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (e *OAuthCompletionEvent) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, e)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (d *DockerRecoveryState) MarshalBinary() ([]byte, error) {
	return json.Marshal(d)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (d *DockerRecoveryState) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, d)
}

// stripLegacyAnnotationTitles clears a pre-upgrade annotations.title from
// both annotation snapshots (Spec 137 FR-010b: a write persists title-free
// snapshots; the dedicated title fields are the title authority and stay as
// they are). Safety hints are kept.
func (r *ToolApprovalRecord) stripLegacyAnnotationTitles() {
	if a := r.CurrentAnnotations; a != nil && a.Title != "" {
		c := *a
		c.Title = ""
		r.CurrentAnnotations = &c
	}
	if a := r.PreviousAnnotations; a != nil && a.Title != "" {
		c := *a
		c.Title = ""
		r.PreviousAnnotations = &c
	}
}
