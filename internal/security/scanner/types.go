package scanner

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
)

// Scanner status constants
const (
	// ScannerStatusAvailable means the scanner is known to mcpproxy but
	// not enabled. Toggling it on moves it into ScannerStatusPulling.
	ScannerStatusAvailable = "available"
	// ScannerStatusPulling means the Docker image is currently being
	// downloaded in the background. UI should show a spinner.
	ScannerStatusPulling = "pulling"
	// ScannerStatusInstalled means the image is present locally and the
	// scanner is ready to run. No required API keys are configured yet.
	ScannerStatusInstalled = "installed"
	// ScannerStatusConfigured means the image is present AND user-supplied
	// env (e.g. API keys) have been stored.
	ScannerStatusConfigured = "configured"
	// ScannerStatusError means the last operation (typically a pull) failed.
	// ErrorMsg carries the reason. The UI should offer a "Retry" button.
	ScannerStatusError = "error"
)

// Scan job status constants
const (
	ScanJobStatusPending   = "pending"
	ScanJobStatusRunning   = "running"
	ScanJobStatusCompleted = "completed"
	ScanJobStatusFailed    = "failed"
	ScanJobStatusCancelled = "cancelled"
)

// Scan finding severity constants
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	SeverityInfo     = "info"
)

// EnvRequirement represents a required or optional environment variable for a scanner
type EnvRequirement struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Secret bool   `json:"secret"`
}

// ScannerPlugin represents a security scanner plugin
type ScannerPlugin struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Vendor      string           `json:"vendor"`
	Description string           `json:"description"`
	License     string           `json:"license"`
	Homepage    string           `json:"homepage"`
	DockerImage string           `json:"docker_image"`
	Inputs      []string         `json:"inputs"`  // "source", "mcp_connection", "container_image"
	Outputs     []string         `json:"outputs"` // "sarif"
	RequiredEnv []EnvRequirement `json:"required_env"`
	OptionalEnv []EnvRequirement `json:"optional_env"`
	Command     []string         `json:"command"`
	// ImageCommand is the command template used when the scan target is a Docker
	// image reference rather than a source directory (input "container_image").
	// The token "{{IMAGE}}" is replaced with the image reference at runtime.
	// Only consulted when the scanner declares "container_image" in Inputs.
	ImageCommand []string `json:"image_command,omitempty"`
	Timeout      string   `json:"timeout"`
	NetworkReq   bool     `json:"network_required"`
	// InProcess marks a Docker-less, built-in scanner that the engine runs
	// in-process (e.g. the tool-description TPA analyzer). Such scanners have
	// no Docker image to pull, are always "installed", and skip the
	// image-availability gate so they run even for remote servers with no
	// source/Docker (MCP-2082).
	InProcess bool `json:"in_process,omitempty"`
	// Runtime state (not in registry)
	Status      string    `json:"status"` // available, installed, configured, error
	InstalledAt time.Time `json:"installed_at,omitempty"`
	// ConfiguredEnv holds the env values an operator set for this scanner —
	// vendor API keys, in practice. RedactedForAPI() is what makes the "secrets
	// redacted in API" promise true; call it on every serialization path.
	ConfiguredEnv map[string]string `json:"configured_env,omitempty"` // Set env values (secrets redacted in API — see RedactedForAPI)
	ImageOverride string            `json:"image_override,omitempty"` // User override for DockerImage
	LastUsedAt    time.Time         `json:"last_used_at,omitempty"`
	ErrorMsg      string            `json:"error_message,omitempty"`
	Custom        bool              `json:"custom,omitempty"` // User-added (not from registry)
}

// clone returns a deep copy of the plugin.
//
// The registry hands clones (never the records it keeps) to Get/List callers so
// that reading — or freely mutating — a returned plugin can never race a
// concurrent install/pull writing Status under the registry lock. Nil slices
// and maps stay nil so the JSON shape (omitempty) is byte-identical to the
// original.
func (s *ScannerPlugin) clone() *ScannerPlugin {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Inputs = append([]string(nil), s.Inputs...)
	cp.Outputs = append([]string(nil), s.Outputs...)
	cp.Command = append([]string(nil), s.Command...)
	cp.ImageCommand = append([]string(nil), s.ImageCommand...)
	cp.RequiredEnv = append([]EnvRequirement(nil), s.RequiredEnv...)
	cp.OptionalEnv = append([]EnvRequirement(nil), s.OptionalEnv...)
	cp.ConfiguredEnv = copyEnv(s.ConfiguredEnv)
	return &cp
}

// copyEnv duplicates a scanner env map, preserving nil.
func copyEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

// RedactedEnvValue replaces a literal scanner env value on every API
// serialization path. It is a fixed sentinel rather than a partial mask so it
// carries no information about the secret's length or shape, and it is TRUTHY
// so a client can still tell that the variable is set — which is all the Web UI
// ever needed from the value (it renders "(configured)" and gates the "needs an
// API key" badge on presence).
const RedactedEnvValue = "***"

// RedactedForAPI returns a copy of the plugin safe to serialize to an API
// client: every literal ConfiguredEnv value is replaced by RedactedEnvValue.
//
// #1166 round 10, P3. GET /api/v1/security/scanners and
// /security/scanners/{id}/status marshalled this struct straight out, so the
// vendor API keys an operator had typed into the scanner config dialog came
// back down the wire in the clear — while the field's own comment claimed they
// were "redacted in API". Redacting HERE, at the type, rather than at each
// handler is what keeps that comment true for a serialization path added later.
//
// A `${keyring:...}` value is preserved verbatim: it is a REFERENCE to a
// secret, not the secret, and the UI reads it to distinguish "stored in your
// keychain" from "stored in the config file". Preserving it also keeps the
// save path honest — the dialog re-submits only values that are neither a
// keyring reference nor the redaction sentinel, so a round-trip through this
// function can never overwrite a real secret with its own mask.
func (s *ScannerPlugin) RedactedForAPI() *ScannerPlugin {
	if s == nil {
		return nil
	}
	cp := s.clone()
	for k, v := range cp.ConfiguredEnv {
		if v == "" || strings.HasPrefix(v, "${keyring:") {
			continue
		}
		cp.ConfiguredEnv[k] = RedactedEnvValue
	}
	return cp
}

// RedactScannersForAPI applies RedactedForAPI to a whole list, allocating a new
// slice so the registry's own records are never touched.
func RedactScannersForAPI(list []*ScannerPlugin) []*ScannerPlugin {
	out := make([]*ScannerPlugin, 0, len(list))
	for _, sc := range list {
		out = append(out, sc.RedactedForAPI())
	}
	return out
}

// EffectiveImage returns ImageOverride if set, otherwise DockerImage.
func (s *ScannerPlugin) EffectiveImage() string {
	if s.ImageOverride != "" {
		return s.ImageOverride
	}
	return s.DockerImage
}

// Scan pass constants
const (
	ScanPassSecurityScan     = 1 // Fast pass: source code + lockfile scanning
	ScanPassSupplyChainAudit = 2 // Background pass: full filesystem CVE analysis
)

// Scan context limits
const (
	MaxScanLogLines   = 5000   // Max lines of stdout/stderr per scanner
	MaxScannedFiles   = 10000  // Max file entries in scanned_files list
	MaxScansPerServer = 20     // Keep last N scans per server
	MaxLogBytes       = 500000 // ~500KB max per log field
)

// ScanJob represents a scan execution job
type ScanJob struct {
	ID          string    `json:"id"`
	ServerName  string    `json:"server_name"`
	Status      string    `json:"status"`    // pending, running, completed, failed, cancelled
	ScanPass    int       `json:"scan_pass"` // 1 = security scan (fast), 2 = supply chain audit (background)
	Scanners    []string  `json:"scanners"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
	Error       string    `json:"error,omitempty"`
	DryRun      bool      `json:"dry_run,omitempty"`
	// Per-scanner status
	ScannerStatuses []ScannerJobStatus `json:"scanner_statuses"`
	// Scan context — what was scanned and how
	ScanContext *ScanContext `json:"scan_context,omitempty"`
	// Incarnation is the incarnation of the server this job scans (Spec 116
	// FR-014a): its saves are conditional on the server still having it, so
	// a scan that outlives a remove and re-add leaves nothing for the
	// replacement. 0 for a job started without a committed view.
	Incarnation int64 `json:"incarnation,omitempty"`
	// Admission is the in-process baseline evidence of this run. In memory
	// only: an admission is decided when the job completes.
	Admission *AdmissionEvidence `json:"-"`
	// AdmissionRescans is how many scans in a row were out of date before
	// this one was started to replace them. In memory only.
	AdmissionRescans int `json:"-"`

	// done is closed by the engine once the scan goroutine has returned (after
	// the terminal callback). Snapshots share the channel. Nil for a job that
	// did not come from Engine.startScan.
	done chan struct{}
}

// Done returns a channel that is closed when the engine's scan goroutine for
// this job has returned, completion callback included. It is nil for a job
// that carries no completion handle (a nil channel blocks forever in a select).
func (j *ScanJob) Done() <-chan struct{} {
	if j == nil {
		return nil
	}
	return j.done
}

// TrackCompletion attaches a completion handle to a job that is not yet shared
// and returns the idempotent function that closes it. The engine calls it for
// every job it starts; test doubles of the scan service use it to hand a
// caller a handle they control.
func (j *ScanJob) TrackCompletion() (finish func()) {
	ch := make(chan struct{})
	j.done = ch
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// clone returns a snapshot copy of the job.
//
// The engine owns the live *ScanJob for as long as the scan runs and mutates it
// (Status, CompletedAt, ScannerStatuses) under Engine.mu; everything handed
// outside — GetActiveJob results, scan callbacks, the job returned by StartScan
// — is a clone, so a reader can never observe a torn write.
//
// ScanContext is shared by pointer on purpose: it is fully populated by the
// caller before the job is created and is never written again.
func (j *ScanJob) clone() *ScanJob {
	if j == nil {
		return nil
	}
	cp := *j
	cp.Scanners = append([]string(nil), j.Scanners...)
	cp.ScannerStatuses = append([]ScannerJobStatus(nil), j.ScannerStatuses...)
	return &cp
}

// ScanJobMeta is a lightweight projection of a scan job, persisted in a
// dedicated index bucket so that companion-job lookups during report
// aggregation never deserialize the full job payload (whose ScannerStatuses can
// carry large stdout/stderr blobs). This keeps report latency independent of a
// server's scan history. See MCP-2205.
type ScanJobMeta struct {
	ID          string    `json:"id"`
	ServerName  string    `json:"server_name"`
	Status      string    `json:"status"`
	ScanPass    int       `json:"scan_pass"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
	// DryRun marks a display-only job. It is meaningful only when
	// IndexVersion is current: an entry written before the field existed, or
	// by an older binary after a downgrade, does not carry it.
	DryRun       bool `json:"dry_run,omitempty"`
	IndexVersion int  `json:"index_version,omitempty"`
}

// ScanJobMetaVersion is the version of the index entries this binary writes.
const ScanJobMetaVersion = 1

// LatestDecisionMetas picks the newest Pass-1 and Pass-2 jobs that may decide
// something about a server: approval, admission, review and the verdict shown
// with them (Spec 137 FR-010). A dry run is display history and is never
// picked. An index entry without the current version cannot say whether its job
// was a dry run, so load is asked for the full job. A job that cannot be read
// is picked, not skipped: skipping it could hide a newer real verdict, while
// the caller's own load of it fails closed. Pass 0 is a legacy Pass-1 job.
func LatestDecisionMetas(metas []*ScanJobMeta, load func(id string) (*ScanJob, error)) (pass1, pass2 *ScanJobMeta) {
	sorted := make([]*ScanJobMeta, 0, len(metas))
	for _, m := range metas {
		if m != nil {
			sorted = append(sorted, m)
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].StartedAt.After(sorted[j].StartedAt) })
	for _, m := range sorted {
		slot := &pass1
		switch m.ScanPass {
		case ScanPassSecurityScan, 0:
		case ScanPassSupplyChainAudit:
			slot = &pass2
		default:
			continue
		}
		if *slot != nil {
			continue
		}
		dryRun := m.DryRun
		if m.IndexVersion != ScanJobMetaVersion {
			if job, err := load(m.ID); err == nil && job != nil {
				dryRun = job.DryRun
			}
		}
		if !dryRun {
			*slot = m
		}
	}
	return pass1, pass2
}

// ScanJobSummary is a lightweight view of a scan job for history listing
type ScanJobSummary struct {
	ID            string    `json:"id"`
	ServerName    string    `json:"server_name"`
	Status        string    `json:"status"`
	ScanPass      int       `json:"scan_pass"`
	StartedAt     time.Time `json:"started_at"`
	CompletedAt   time.Time `json:"completed_at,omitempty"`
	FindingsCount int       `json:"findings_count"`
	RiskScore     int       `json:"risk_score"`
	Scanners      []string  `json:"scanners"`
	// DryRun marks a run that never affects the server's verdict or approval.
	DryRun bool `json:"dry_run,omitempty"`
}

// ScanContext describes what was scanned and how the source was resolved.
// This gives users full transparency into what the scanners actually checked.
type ScanContext struct {
	SourceMethod    string            `json:"source_method"`              // "docker_extract", "working_dir", "local_path", "url", "none"
	SourcePath      string            `json:"source_path"`                // Actual path/URL that was scanned
	DockerIsolation bool              `json:"docker_isolation"`           // Whether server runs in Docker
	ContainerID     string            `json:"container_id,omitempty"`     // Docker container ID (if applicable)
	ContainerOwner  string            `json:"container_owner,omitempty"`  // Server name that owns ContainerID (verified via com.mcpproxy.server label)
	ContainerImage  string            `json:"container_image,omitempty"`  // Docker image used
	ServerProtocol  string            `json:"server_protocol"`            // stdio, http, sse
	ServerCommand   string            `json:"server_command,omitempty"`   // Command used to start server
	ToolsExported   int               `json:"tools_exported,omitempty"`   // Number of tool definitions exported for scanning
	ToolsExportedAt time.Time         `json:"tools_exported_at,omitzero"` // When the exported definitions were read; a definition changed after this was not analysed
	ToolNames       []string          `json:"tool_names,omitempty"`       // Sorted, de-duplicated names of the exported tool definitions (Pass 1)
	ToolHashes      map[string]string `json:"tool_hashes,omitempty"`      // Exported tool name -> hash.ToolDefinitionDigest of the definition analysed; absent on legacy scans
	// ToolContractDigests maps each analysed tool name to the
	// hash.ToolContractDigest (description, input AND output schema) of EVERY
	// contract the scan analysed under that name — the live export and each
	// divergent ingested contract (RT-06). Absent on scans recorded before
	// output schemas were exported; review then treats ToolHashes as
	// output-unaware.
	ToolContractDigests map[string][]string `json:"tool_contract_digests,omitempty"`
	// BundleDigest is the full SHA-256 of the TPA signature bundle whose
	// activation triggered this scan. Set only on a post-activation
	// re-protection scan (Spec 101 FR-019), which analyses cached contracts
	// rather than a fresh export.
	BundleDigest   string   `json:"bundle_digest,omitempty"`
	ScannedFiles   []string `json:"scanned_files,omitempty"` // List of files that were scanned (capped at MaxScannedFiles)
	TotalFiles     int      `json:"total_files"`             // Total file count (may be > len(ScannedFiles) if capped)
	TotalSizeBytes int64    `json:"total_size_bytes"`        // Total size of scanned source
	// SourceMayDiffer is true when the server runs its own copy of the package,
	// which may differ from the scanned one.
	SourceMayDiffer bool `json:"source_may_differ,omitempty"`
}

// ScannerJobStatus tracks a single scanner's execution within a scan job
type ScannerJobStatus struct {
	ScannerID     string    `json:"scanner_id"`
	Status        string    `json:"status"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	CompletedAt   time.Time `json:"completed_at,omitempty"`
	DurationMs    int64     `json:"duration_ms"` // Wall-clock execution time in ms; 0 when timing is unavailable
	Error         string    `json:"error,omitempty"`
	FindingsCount int       `json:"findings_count"`
	Stdout        string    `json:"stdout,omitempty"` // Scanner stdout (for log viewing)
	Stderr        string    `json:"stderr,omitempty"` // Scanner stderr (for log viewing)
	ExitCode      int       `json:"exit_code"`
	// InputTitleFree is ScanReport.InputTitleFree for this scanner's error
	// and logs.
	InputTitleFree bool `json:"input_title_free,omitempty"`
}

// Duration returns the scanner's wall-clock execution time, or 0 when the
// start/complete timestamps are unavailable or inconsistent (e.g. the scanner
// is still running, never started, or the completion clock skewed earlier than
// the start).
func (s ScannerJobStatus) Duration() time.Duration {
	if s.StartedAt.IsZero() || s.CompletedAt.IsZero() || s.CompletedAt.Before(s.StartedAt) {
		return 0
	}
	return s.CompletedAt.Sub(s.StartedAt)
}

// User-facing threat category constants
const (
	ThreatToolPoisoning   = "tool_poisoning"   // Hidden instructions in tool descriptions
	ThreatPromptInjection = "prompt_injection" // Malicious payloads in tool responses
	ThreatRugPull         = "rug_pull"         // Tool definitions changed after approval
	ThreatSupplyChain     = "supply_chain"     // Known CVEs in dependencies
	ThreatMaliciousCode   = "malicious_code"   // Malware, backdoors, suspicious code
	ThreatUncategorized   = "uncategorized"    // Other findings
)

// User-facing severity levels (simpler than CVSS)
const (
	ThreatLevelDangerous = "dangerous" // Blocks approval: tool poisoning, active injection
	ThreatLevelWarning   = "warning"   // Rug pull, high CVEs
	ThreatLevelInfo      = "info"      // Low CVEs, informational
)

// Finding tiers (Spec 077). A hard-tier baseline finding gates approval
// (auto-quarantine / dangerous verdict); a soft-tier finding is review-only.
// The tier mirrors detect.TierHard/TierSoft and is set from detect output when
// a finding comes from the deterministic baseline engine (see
// detectFindingToScanFinding). Empty for findings that predate the two-tier
// model (legacy/external scanners) — those keep their existing threat_level
// semantics.
const (
	TierHard = "hard"
	TierSoft = "soft"
)

// ScanFinding represents an individual security finding
type ScanFinding struct {
	RuleID           string  `json:"rule_id"`
	Severity         string  `json:"severity"`     // critical, high, medium, low, info
	Category         string  `json:"category"`     // SARIF category
	ThreatType       string  `json:"threat_type"`  // User-facing: tool_poisoning, prompt_injection, rug_pull, supply_chain
	ThreatLevel      string  `json:"threat_level"` // User-facing: dangerous, warning, info
	Title            string  `json:"title"`
	Description      string  `json:"description"`
	Location         string  `json:"location,omitempty"`
	Scanner          string  `json:"scanner"`
	HelpURI          string  `json:"help_uri,omitempty"`          // Link to CVE/advisory details
	CVSSScore        float64 `json:"cvss_score,omitempty"`        // CVSS severity score (0-10)
	PackageName      string  `json:"package_name,omitempty"`      // Affected package
	InstalledVersion string  `json:"installed_version,omitempty"` // Current version
	FixedVersion     string  `json:"fixed_version,omitempty"`     // Version with fix
	ScanPass         int     `json:"scan_pass,omitempty"`         // 1 = security scan, 2 = supply chain audit
	Evidence         string  `json:"evidence,omitempty"`          // The text/content that triggered the finding
	// SupplyChainAudit marks findings that belong in the "Supply Chain Audit (CVEs)"
	// UI section regardless of which pass produced them. True only for real CVE/package
	// vulnerabilities (CVE-prefixed rule ID or a populated PackageName). AI scanner and
	// other non-package findings stay false so the UI can route them to their proper
	// threat_type group instead of the CVE section.
	SupplyChainAudit bool `json:"supply_chain_audit,omitempty"`
	// Confidence is the combined 0.0–1.0 confidence of the deterministic
	// tool-scanner (Spec 076). Independent signals on a tool add (capped at
	// 1.0), so agreement raises it. Zero/omitted for findings produced by
	// scanners that do not emit confidence. Additive — see detect.Engine.
	Confidence float64 `json:"confidence,omitempty"`
	// Signals lists the deterministic check IDs that contributed to this
	// finding (e.g. "unicode.hidden", "directive.imperative"), giving operators
	// transparency into why a tool was flagged (Spec 076, FR-010). Additive.
	Signals []string `json:"signals,omitempty"`
	// Tier is "hard" or "soft" (Spec 077). A hard baseline finding gates
	// approval and drives a "dangerous" verdict; a soft finding is review-only.
	// Set from detect output for baseline findings; empty for legacy/external
	// findings that predate the two-tier model. Additive, back-compat.
	Tier string `json:"tier,omitempty"`
	// Sources lists the contributing scanner ids for this finding (e.g.
	// "tpa-descriptions", "cisco-mcp-scanner"). When two scanners agree on the
	// same issue the merged finding lists both (Spec 077 FR-013). ≥1 for
	// findings produced under Spec 077; empty for legacy findings. Additive.
	Sources []string `json:"sources,omitempty"`
	// Spans locate the exact words in the tool's raw text that tripped each
	// contributing check, so the Web UI can highlight them inline in the tool
	// list instead of stranding the operator on a scan-report page with a prose
	// sentence. Offsets are UTF-16 code units (JavaScript string indices) —
	// see detect.Span. Omitted entirely for findings whose checks match
	// normalized text, and for external scanners (Docker/SARIF), which report
	// no offsets at all; a missing key means "no highlight", never "clean".
	// Additive, back-compat.
	Spans []detect.Span `json:"spans,omitempty"`
	// SARIFKind is the SARIF result.kind the external scanner reported (fail,
	// pass, notApplicable, informational, review, open), exactly as sent.
	// Empty when the result had none, and for every non-SARIF finding.
	SARIFKind string `json:"sarif_kind,omitempty"`
	// Informational marks a SARIF result the scanner itself says is not a
	// problem to fix (#2217): effective level "none", or kind pass /
	// notApplicable / informational. review / open count only when they carry
	// no level; with a stated level they score like any result. It stays in the report at info level but adds nothing to the
	// risk score, the scan-completed counts or telemetry, and is never
	// classified above info. Set only by NormalizeFindings; never accepted off
	// the wire from a generic-JSON scanner report.
	Informational bool `json:"informational,omitempty"`

	// withheld marks a finding whose text a scoped projection removed: it is
	// already classified, and its empty text must not classify it again.
	withheld bool
}

// ScanReport represents aggregated scan results for a server
type ScanReport struct {
	ID         string          `json:"id"`
	JobID      string          `json:"job_id"`
	ServerName string          `json:"server_name"`
	ScannerID  string          `json:"scanner_id"`
	Findings   []ScanFinding   `json:"findings"`
	RiskScore  int             `json:"risk_score"` // 0-100
	SarifRaw   json.RawMessage `json:"sarif_raw,omitempty"`
	ScannedAt  time.Time       `json:"scanned_at"`
	// Incarnation is the incarnation of the scanned server (Spec 116
	// FR-014a), copied from the job.
	Incarnation int64 `json:"incarnation,omitempty"`
	// InputTitleFree says that this scanner run read nothing but tool
	// definitions verified to hold no tool title (Spec 137 FR-020a), so its
	// output cannot quote one. Absent on every other output: a caller that is
	// not an administrator then gets counts and severities only.
	InputTitleFree bool `json:"input_title_free,omitempty"`

	// admission is set by the in-process baseline scanner; the engine copies
	// it to the job.
	admission *AdmissionEvidence
}

// AggregatedReport combines results from all scanners for a single scan job
type AggregatedReport struct {
	JobID      string        `json:"job_id"`
	ServerName string        `json:"server_name"`
	Findings   []ScanFinding `json:"findings"`
	RiskScore  int           `json:"risk_score"`
	// Summary carries the RAW threat-level / severity counts across ALL
	// findings (baseline + deep-scan/external) for transparency. It is NOT a
	// verdict — verdict-bearing UI must read Verdict/FindingCounts below.
	Summary ReportSummary `json:"summary"`
	// Verdict is the tier-driven, baseline-only verdict for this report
	// (Spec 077 FR-014): "dangerous" (≥1 hard-tier baseline finding),
	// "warnings" (≥1 soft-tier baseline finding), else "clean". It is derived
	// by the SAME predicate as the server-list summary (GetScanSummary), so
	// the report page can never disagree with the server verdict — a tierless
	// deep-scan/external finding never moves it, regardless of threat_level.
	Verdict string `json:"verdict"`
	// FindingCounts buckets findings identically to ScanSummary.FindingCounts
	// (hard-tier → dangerous; tierless "dangerous" → warning: informs, never
	// gates), keeping the report page consistent with the server list.
	FindingCounts  *FindingCounts `json:"finding_counts,omitempty"`
	ScannedAt      time.Time      `json:"scanned_at"`
	Reports        []ScanReport   `json:"reports"`
	ScannersRun    int            `json:"scanners_run"`    // How many scanners actually produced results
	ScannersFailed int            `json:"scanners_failed"` // How many scanners failed
	ScannersTotal  int            `json:"scanners_total"`  // Total scanners attempted
	ScanComplete   bool           `json:"scan_complete"`   // True only if at least one scanner succeeded
	EmptyScan      bool           `json:"empty_scan"`      // True when scanners ran but had no files to analyze
	// DryRun marks a run that never affects the server's verdict or approval.
	DryRun bool `json:"dry_run,omitempty"`
	// Two-pass scan tracking
	Pass1Complete bool `json:"pass1_complete"` // Security scan (fast) done
	Pass2Complete bool `json:"pass2_complete"` // Supply chain audit done
	Pass2Running  bool `json:"pass2_running"`  // Supply chain audit in progress
	// Scan context from the primary job (for report page display)
	ScanContext     *ScanContext       `json:"scan_context,omitempty"`
	ScannerStatuses []ScannerJobStatus `json:"scanner_statuses,omitempty"` // Per-scanner execution logs
	// DeepScan is the opt-in heavy-layer availability descriptor (Spec 077 US3),
	// mirrored from ScanSummary so the report page can render the informational
	// deep-scan banner. Informational only — a failed or unavailable deep scanner
	// never changes the baseline verdict. nil/omitted when deep scan is disabled.
	DeepScan *DeepScanDescriptor `json:"deep_scan,omitempty"`
}

// ReportSummary provides counts by severity and threat level
type ReportSummary struct {
	Critical  int `json:"critical"`
	High      int `json:"high"`
	Medium    int `json:"medium"`
	Low       int `json:"low"`
	Info      int `json:"info"`
	Total     int `json:"total"`
	Dangerous int `json:"dangerous"`  // Threat level: tool poisoning, prompt injection
	Warnings  int `json:"warnings"`   // Threat level: rug pull, high CVEs
	InfoLevel int `json:"info_level"` // Threat level: low CVEs, informational
}

// IntegrityBaseline represents the approved integrity state for a server
type IntegrityBaseline struct {
	ServerName    string            `json:"server_name"`
	ImageDigest   string            `json:"image_digest"`
	SourceHash    string            `json:"source_hash"`
	LockfileHash  string            `json:"lockfile_hash"`
	DiffManifest  []string          `json:"diff_manifest,omitempty"`
	ToolHashes    map[string]string `json:"tool_hashes,omitempty"`
	ScanReportIDs []string          `json:"scan_report_ids,omitempty"`
	ApprovedAt    time.Time         `json:"approved_at"`
	ApprovedBy    string            `json:"approved_by"`
}

// ToolApprovalBlock describes the approval fields needed to persist a block
// alongside the server integrity baseline in one storage transaction.
type ToolApprovalBlock struct {
	ToolName   string
	ApprovedAt time.Time
	ApprovedBy string
}

// SecurityOverview provides dashboard aggregate stats
type SecurityOverview struct {
	TotalScans         int           `json:"total_scans"`
	ActiveScans        int           `json:"active_scans"`
	FindingsBySeverity ReportSummary `json:"findings_by_severity"`
	ScannersInstalled  int           `json:"scanners_installed"`
	ScannersEnabled    int           `json:"scanners_enabled"` // Subset of installed that the engine will run (status installed or configured)
	ServersScanned     int           `json:"servers_scanned"`
	LastScanAt         time.Time     `json:"last_scan_at,omitempty"`
	DockerAvailable    bool          `json:"docker_available"`
	// SignatureBundle describes the offline TPA signature corpus the scanner is
	// actually running: source (embedded vs a configured file), version,
	// freshness stamp, fingerprint, and the runnable/skipped rule split
	// (spec 086 FR-019, GH #938 finding 2). Before this, a years-stale corpus
	// was indistinguishable from a fresh export on every operator surface.
	SignatureBundle *BundleInfo `json:"signature_bundle,omitempty"`
}

// MarshalBinary implements encoding.BinaryMarshaler
func (s *ScannerPlugin) MarshalBinary() ([]byte, error) {
	return json.Marshal(s)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (s *ScannerPlugin) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, s)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (j *ScanJob) MarshalBinary() ([]byte, error) {
	return json.Marshal(j)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (j *ScanJob) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, j)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (r *ScanReport) MarshalBinary() ([]byte, error) {
	return json.Marshal(r)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (r *ScanReport) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, r)
}

// MarshalBinary implements encoding.BinaryMarshaler
func (b *IntegrityBaseline) MarshalBinary() ([]byte, error) {
	return json.Marshal(b)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler
func (b *IntegrityBaseline) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, b)
}
