package telemetry

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Surface identifies which client surface originated a request.
type Surface int

const (
	SurfaceMCP Surface = iota
	SurfaceCLI
	SurfaceWebUI
	SurfaceTray
	SurfaceUnknown
	// SurfaceTrayWindow is a SUBSET of SurfaceTray, not a sixth surface: a
	// macOS app request made while one of the app's windows was open is
	// counted under both. It separates window use from menu-only use
	// (issue #2140). ParseClientSurface never returns it. A heartbeat from a
	// build older than this key has no tray_window key at all, which is how
	// "not measured" differs from zero.
	SurfaceTrayWindow
	surfaceCount
)

// String returns the JSON key for a Surface.
func (s Surface) String() string {
	switch s {
	case SurfaceMCP:
		return "mcp"
	case SurfaceCLI:
		return "cli"
	case SurfaceWebUI:
		return "webui"
	case SurfaceTray:
		return "tray"
	case SurfaceTrayWindow:
		return "tray_window"
	case SurfaceUnknown:
		return "unknown"
	default:
		return "unknown"
	}
}

// ParseClientSurface maps the X-MCPProxy-Client header value to a Surface enum.
// The expected format is "<surface>/<version>"; unknown prefixes and missing
// headers map to SurfaceUnknown.
func ParseClientSurface(header string) Surface {
	if header == "" {
		return SurfaceUnknown
	}
	prefix := header
	if i := strings.IndexByte(header, '/'); i >= 0 {
		prefix = header[:i]
	}
	switch strings.ToLower(prefix) {
	case "mcp":
		return SurfaceMCP
	case "cli":
		return SurfaceCLI
	case "webui":
		return SurfaceWebUI
	case "tray":
		return SurfaceTray
	default:
		return SurfaceUnknown
	}
}

// builtinToolAllowList is the fixed set of mcpproxy-owned tool names that may
// appear in the heartbeat. Names are explicitly enumerated to prevent leakage
// of upstream tool names.
var builtinToolAllowList = map[string]struct{}{
	"retrieve_tools":        {},
	"call_tool_read":        {},
	"call_tool_write":       {},
	"call_tool_destructive": {},
	"upstream_servers":      {},
	"quarantine_security":   {},
	"code_execution":        {},
	// describe_tool has been calling recordBuiltinTool since spec 085
	// (internal/server/mcp_describe_tool.go) but was never added here, so every
	// one of those calls hit RecordBuiltinTool's unknown-name early return and
	// was silently dropped. The counter existed and always read zero.
	//
	// It matters most for spec 102: describe_tool is the escape hatch that makes
	// the deferred direct listing workable, so "are agents actually redeeming
	// lossy signatures?" is THE question about that feature — and the answer was
	// unmeasurable in exactly the way that looks like "nobody uses it".
	"describe_tool": {},
}

// IsBuiltinTool reports whether the given tool name is in the fixed enum.
func IsBuiltinTool(name string) bool {
	_, ok := builtinToolAllowList[name]
	return ok
}

// DoctorCheckResult is the minimal interface the registry needs to record a
// doctor check outcome. It is satisfied by internal/doctor.CheckResult without
// importing that package (avoiding an import cycle).
type DoctorCheckResult interface {
	GetName() string
	IsPass() bool
}

// DoctorCounts holds pass/fail counts for a single doctor check.
type DoctorCounts struct {
	Pass int64 `json:"pass"`
	Fail int64 `json:"fail"`
}

// CounterRegistry aggregates Tier 2 telemetry counters in memory. All methods
// are safe for concurrent use. Counters are zeroed only by Reset(), which the
// telemetry service calls after a successful heartbeat send.
type CounterRegistry struct {
	// Atomic counters (lock-free hot path).
	surfaceCounts [surfaceCount]atomic.Int64
	upstreamTotal atomic.Int64
	// Spec 044: counts anonymity-scanner rejections. Never transmitted in
	// the heartbeat (that would defeat anonymity — the payload is
	// discarded); exposed via Snapshot for observability tests + internal
	// debugging. NOT reset on heartbeat success: this is a lifetime tally
	// of the defense-in-depth scanner firing.
	anonymityViolations atomic.Int64

	// Locked maps for variable-cardinality counters.
	mu              sync.RWMutex
	trayActions     trayActions
	builtinCalls    map[string]int64
	restEndpoints   map[string]map[string]int64 // method+template -> status class -> count
	errorCategories map[ErrorCategory]int64
	doctorChecks    map[string]*DoctorCounts

	// Schema v8: TPA / security-scanner outcome counters. Counts only — the
	// scanned server's name, the scanner id, the rule id, and the finding
	// title NEVER reach the registry (the Record* methods do not accept them).
	//
	// These are plain int64 guarded by mu (NOT atomics) on purpose: the scalar
	// counters and tpaFindings are always written together and read together,
	// so a lock-free scalar would let Snapshot observe findings without the
	// scan that produced them (or a scan with its findings not yet visible).
	tpaScansCompleted    int64
	tpaScansFailed       int64
	tpaScansWithFindings int64
	// tpaFindings is keyed ONLY by the fixed severity enum (see
	// tpaSeverityKeys); unknown keys are dropped by RecordTPAScanCompleted.
	tpaFindings map[string]int64

	// Schema v9: TPA funnel counters for the two SYNCHRONOUS detection paths
	// that run for ordinary users (the trust_mode:scan tool-change gate and
	// the aggregated-prompt poisoning filter). Guarded by mu for the same
	// reason as the v8 scalars — one consistent sample per Snapshot.
	tpaToolChangeGateScans int64
	tpaPromptScans         int64

	// Schema v16: TPA bundle refresh counters (Spec 087 / Spec 101 US3). Plain
	// integers under mu, like the v8/v9 groups; they are bumped from the
	// refresher goroutine and the bundle activation observer.
	tpaBundleRefreshCycles      int64
	tpaBundleRefreshActivations int64
	tpaBundleRefreshRejections  int64
	tpaBundleRefreshUnavailable int64
	tpaBundleReprotectHits      int64

	// Schema v17 (Spec 126 FR-035, FR-036): the completion window. It has
	// its own small mutex (see outcomeWindow in upstream_outcomes.go), never
	// held across network I/O, and is read before mu is taken.
	outcomes outcomeWindow

	// Schema v18 (Spec 104 FR-026): sessions routed by auto, its own mutex too.
	auto autoWindow

	// now is the registry clock (time.Now; tests replace it).
	now func() time.Time
}

// NewCounterRegistry creates an empty registry. All counters start at zero.
func NewCounterRegistry() *CounterRegistry {
	return &CounterRegistry{
		builtinCalls:    make(map[string]int64),
		restEndpoints:   make(map[string]map[string]int64),
		errorCategories: make(map[ErrorCategory]int64),
		doctorChecks:    make(map[string]*DoctorCounts),
		tpaFindings:     make(map[string]int64),
		now:             time.Now,
		outcomes:        outcomeWindow{openedAt: time.Now().UTC()},
	}
}

// RecordSurface increments the counter for the given surface.
func (r *CounterRegistry) RecordSurface(s Surface) {
	if s < 0 || s >= surfaceCount {
		s = SurfaceUnknown
	}
	r.surfaceCounts[s].Add(1)
}

// Nil-safe convenience wrappers. Many integration points may receive a nil
// registry (telemetry not initialized yet); these helpers let callers skip
// the nil check.

// RecordSurfaceOn calls reg.RecordSurface(s) if reg is non-nil.
func RecordSurfaceOn(reg *CounterRegistry, s Surface) {
	if reg == nil {
		return
	}
	reg.RecordSurface(s)
}

// RecordBuiltinToolOn calls reg.RecordBuiltinTool(name) if reg is non-nil.
func RecordBuiltinToolOn(reg *CounterRegistry, name string) {
	if reg == nil {
		return
	}
	reg.RecordBuiltinTool(name)
}

// RecordUpstreamToolOn calls reg.RecordUpstreamTool() if reg is non-nil.
func RecordUpstreamToolOn(reg *CounterRegistry) {
	if reg == nil {
		return
	}
	reg.RecordUpstreamTool()
}

// RecordRESTRequestOn calls reg.RecordRESTRequest(...) if reg is non-nil.
func RecordRESTRequestOn(reg *CounterRegistry, method, template, statusClass string) {
	if reg == nil {
		return
	}
	reg.RecordRESTRequest(method, template, statusClass)
}

// RecordErrorOn calls reg.RecordError(c) if reg is non-nil.
func RecordErrorOn(reg *CounterRegistry, c ErrorCategory) {
	if reg == nil {
		return
	}
	reg.RecordError(c)
}

// RecordTPAScanCompletedOn calls reg.RecordTPAScanCompleted(...) if reg is
// non-nil (schema v8).
func RecordTPAScanCompletedOn(reg *CounterRegistry, findingsBySeverity map[string]int) {
	if reg == nil {
		return
	}
	reg.RecordTPAScanCompleted(findingsBySeverity)
}

// RecordTPAScanFailedOn calls reg.RecordTPAScanFailed() if reg is non-nil
// (schema v8).
func RecordTPAScanFailedOn(reg *CounterRegistry) {
	if reg == nil {
		return
	}
	reg.RecordTPAScanFailed()
}

// RecordTPAToolChangeGateScanOn calls reg.RecordTPAToolChangeGateScan() if
// reg is non-nil (schema v9).
func RecordTPAToolChangeGateScanOn(reg *CounterRegistry) {
	if reg == nil {
		return
	}
	reg.RecordTPAToolChangeGateScan()
}

// RecordTPAPromptScanOn calls reg.RecordTPAPromptScan() if reg is non-nil
// (schema v9).
func RecordTPAPromptScanOn(reg *CounterRegistry) {
	if reg == nil {
		return
	}
	reg.RecordTPAPromptScan()
}

// RecordBuiltinTool increments the counter for the named built-in tool.
// Unknown names (i.e., upstream tool names) are silently dropped.
func (r *CounterRegistry) RecordBuiltinTool(name string) {
	if !IsBuiltinTool(name) {
		return
	}
	r.mu.Lock()
	r.builtinCalls[name]++
	r.mu.Unlock()
}

// RecordUpstreamTool increments the upstream tool call counter. The tool name
// itself is intentionally not accepted: only an aggregate count is recorded.
func (r *CounterRegistry) RecordUpstreamTool() {
	r.upstreamTotal.Add(1)
}

// RecordAnonymityViolation increments the anonymity-violation counter (Spec
// 044). Called by the telemetry service when ScanForPII rejects a payload.
func (r *CounterRegistry) RecordAnonymityViolation() {
	r.anonymityViolations.Add(1)
}

// AnonymityViolationsTotal returns the lifetime count of anonymity-scanner
// rejections. Not transmitted; for test + internal observability only.
func (r *CounterRegistry) AnonymityViolationsTotal() int64 {
	return r.anonymityViolations.Load()
}

// RecordRESTRequest increments the counter for the given route template and
// status class. Both inputs are expected to be from a fixed enum (Chi route
// template + "2xx"/"3xx"/"4xx"/"5xx") so no sanitization is needed here.
func (r *CounterRegistry) RecordRESTRequest(method, template, statusClass string) {
	key := method + " " + template
	r.mu.Lock()
	defer r.mu.Unlock()
	inner, ok := r.restEndpoints[key]
	if !ok {
		inner = make(map[string]int64)
		r.restEndpoints[key] = inner
	}
	inner[statusClass]++
}

// RecordError increments the counter for the given error category. Unknown
// categories are silently dropped.
func (r *CounterRegistry) RecordError(c ErrorCategory) {
	if !IsValidErrorCategory(c) {
		return
	}
	r.mu.Lock()
	r.errorCategories[c]++
	r.mu.Unlock()
}

// RecordTPAScanCompleted records one terminal, successful security scan
// (schema v8). findingsBySeverity is the per-severity finding count for that
// scan; only the fixed severity enum (critical/high/medium/low/info) is
// aggregated — any other key is silently dropped so scanner-specific or
// user-controlled strings can never inflate the payload's cardinality.
//
// A scan whose summary contains at least one POSITIVE count also increments
// the scans-with-findings counter. Nothing identifying the scanned server, the
// scanner, or the finding itself is accepted by this method.
func (r *CounterRegistry) RecordTPAScanCompleted(findingsBySeverity map[string]int) {
	// Filter to the fixed enum first so the lock is held only for real work.
	var filtered map[string]int64
	for sev, n := range findingsBySeverity {
		if n <= 0 || !IsTPASeverity(sev) {
			continue
		}
		if filtered == nil {
			filtered = make(map[string]int64, len(tpaSeverityKeys))
		}
		filtered[sev] += int64(n)
	}

	// One critical section for the whole sample: a concurrent Snapshot must
	// never see the findings without the scan, or vice versa.
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tpaScansCompleted++
	if len(filtered) == 0 {
		return
	}
	r.tpaScansWithFindings++
	for sev, n := range filtered {
		r.tpaFindings[sev] += n
	}
}

// RecordTPAScanFailed records one terminal security-scan failure (schema v8).
// The error message, scanner id, and server name are intentionally not
// accepted: only an aggregate count is recorded.
func (r *CounterRegistry) RecordTPAScanFailed() {
	r.mu.Lock()
	r.tpaScansFailed++
	r.mu.Unlock()
}

// RecordTPAToolChangeGateScan records ONE synchronous trust_mode:scan
// tool-change gate scan (schema v9). Invocation count only: the server, the
// tool, the verdict, and the matched check ids are never accepted here — the
// gate's outcome stays local (it is already visible to the operator on the
// tool-approval record).
func (r *CounterRegistry) RecordTPAToolChangeGateScan() {
	r.mu.Lock()
	r.tpaToolChangeGateScans++
	r.mu.Unlock()
}

// recordTPABundleRefresh counts one refresh cycle of the given class (schema
// v16). bundle_refresh_cycles always moves; exactly one class counter moves with
// it for activated, rejected and unavailable. Unchanged cycles and any class this
// build does not know count as a cycle alone, so the class string can never
// become a key or a value on the wire.
func (r *CounterRegistry) recordTPABundleRefresh(class TPABundleRefreshClass) {
	r.mu.Lock()
	r.tpaBundleRefreshCycles++
	switch class {
	case TPABundleRefreshActivated:
		r.tpaBundleRefreshActivations++
	case TPABundleRefreshRejected:
		r.tpaBundleRefreshRejections++
	case TPABundleRefreshUnavailable:
		r.tpaBundleRefreshUnavailable++
	}
	r.mu.Unlock()
}

// recordTPABundleReprotectHit counts one server whose re-protection scan had at
// least one hard finding (schema v16).
func (r *CounterRegistry) recordTPABundleReprotectHit() {
	r.mu.Lock()
	r.tpaBundleReprotectHits++
	r.mu.Unlock()
}

// RecordTPAPromptScan records ONE aggregated-upstream-prompt poisoning scan
// (schema v9), counted per prompt scanned. Invocation count only — never the
// prompt name, the server name, or whether the prompt was dropped.
func (r *CounterRegistry) RecordTPAPromptScan() {
	r.mu.Lock()
	r.tpaPromptScans++
	r.mu.Unlock()
}

// RecordDoctorRun aggregates the structured doctor check results into the
// registry's doctor counter. Each result increments either Pass or Fail for
// its check name.
func (r *CounterRegistry) RecordDoctorRun(results []DoctorCheckResult) {
	if len(results) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, res := range results {
		name := res.GetName()
		if name == "" {
			continue
		}
		dc, ok := r.doctorChecks[name]
		if !ok {
			dc = &DoctorCounts{}
			r.doctorChecks[name] = dc
		}
		if res.IsPass() {
			dc.Pass++
		} else {
			dc.Fail++
		}
	}
}

// RegistrySnapshot is an immutable view of the registry built by Snapshot().
// It is safe to mutate the maps in a snapshot — they are copies.
type RegistrySnapshot struct {
	SurfaceCounts               map[string]int64            `json:"surface_requests"`
	BuiltinToolCalls            map[string]int64            `json:"builtin_tool_calls"`
	UpstreamToolCallCountBucket string                      `json:"upstream_tool_call_count_bucket"`
	RESTEndpointCalls           map[string]map[string]int64 `json:"rest_endpoint_calls"`
	ErrorCategoryCounts         map[string]int64            `json:"error_category_counts"`
	DoctorChecks                map[string]DoctorCounts     `json:"doctor_checks"`

	// Schema v8: TPA / security-scanner outcome counters. TPAFindings always
	// carries exactly the fixed severity keys (zeros included), mirroring the
	// SurfaceCounts convention.
	TPAScansCompleted    int64            `json:"tpa_scans_completed"`
	TPAScansFailed       int64            `json:"tpa_scans_failed"`
	TPAScansWithFindings int64            `json:"tpa_scans_with_findings"`
	TPAFindings          map[string]int64 `json:"tpa_findings"`

	// Schema v9: TPA funnel counters for the two synchronous detection paths.
	TPAToolChangeGateScans int64 `json:"tpa_tool_change_gate_scans"`
	TPAPromptScans         int64 `json:"tpa_prompt_scans"`

	// Schema v16 (Spec 087 / Spec 101 US3): TPA bundle refresh counters. Integer
	// counts only; see RecordTPABundleRefreshOn.
	TPABundleRefreshCycles      int64 `json:"tpa_bundle_refresh_cycles"`
	TPABundleRefreshActivations int64 `json:"tpa_bundle_refresh_activations"`
	TPABundleRefreshRejections  int64 `json:"tpa_bundle_refresh_rejections"`
	TPABundleRefreshUnavailable int64 `json:"tpa_bundle_refresh_unavailable"`
	TPABundleReprotectHits      int64 `json:"tpa_bundle_reprotect_hits"`

	// Schema v17 (Spec 126 FR-035, FR-036): the completion window, bucketed,
	// with the window's own coverage flag and opening age.
	UpstreamOutcomes UpstreamOutcomes `json:"upstream_outcomes"`

	// Schema v18 (Spec 104 FR-026): nil unless /mcp serves auto.
	AutoRouting *AutoRouting `json:"auto_routing,omitempty"`
}

// TPAScannerStats projects the schema-v8 scanner counters out of the snapshot,
// or returns nil when every counter is zero so the heartbeat can omit the
// sub-object entirely (same posture as Diagnostics).
func (s RegistrySnapshot) TPAScannerStats() *TPAScannerStats {
	stats := &TPAScannerStats{
		ScansCompleted:      s.TPAScansCompleted,
		ScansFailed:         s.TPAScansFailed,
		ScansWithFindings:   s.TPAScansWithFindings,
		ToolChangeGateScans: s.TPAToolChangeGateScans,
		PromptScans:         s.TPAPromptScans,

		BundleRefreshCycles:      s.TPABundleRefreshCycles,
		BundleRefreshActivations: s.TPABundleRefreshActivations,
		BundleRefreshRejections:  s.TPABundleRefreshRejections,
		BundleRefreshUnavailable: s.TPABundleRefreshUnavailable,
		BundleReprotectHits:      s.TPABundleReprotectHits,
	}
	for sev, n := range s.TPAFindings {
		if n == 0 {
			continue
		}
		if stats.Findings == nil {
			stats.Findings = make(map[string]int64, len(tpaSeverityKeys))
		}
		stats.Findings[sev] = n
	}
	if stats.isZero() {
		return nil
	}
	return stats
}

// Snapshot returns an immutable view of all counters. The registry is NOT
// reset; call Reset() after a successful flush.
func (r *CounterRegistry) Snapshot() RegistrySnapshot {
	snap := RegistrySnapshot{
		SurfaceCounts:               make(map[string]int64, surfaceCount),
		BuiltinToolCalls:            make(map[string]int64),
		UpstreamToolCallCountBucket: bucketUpstream(r.upstreamTotal.Load()),
		RESTEndpointCalls:           make(map[string]map[string]int64),
		ErrorCategoryCounts:         make(map[string]int64),
		DoctorChecks:                make(map[string]DoctorCounts),
		TPAFindings:                 make(map[string]int64, len(tpaSeverityKeys)),
	}

	// TPA findings: every severity key is always present, even if zero.
	for _, sev := range tpaSeverityKeys {
		snap.TPAFindings[sev] = 0
	}

	// Surface counts: every key is always present, even if zero.
	for s := Surface(0); s < surfaceCount; s++ {
		snap.SurfaceCounts[s.String()] = r.surfaceCounts[s].Load()
	}

	outcomes := r.outcomes.view()
	snap.AutoRouting = r.auto.view(false)

	r.mu.RLock()
	defer r.mu.RUnlock()
	r.trayActions.writeTo(snap.SurfaceCounts)

	for k, v := range r.builtinCalls {
		snap.BuiltinToolCalls[k] = v
	}
	for k, inner := range r.restEndpoints {
		copied := make(map[string]int64, len(inner))
		for sc, c := range inner {
			copied[sc] = c
		}
		snap.RESTEndpointCalls[k] = copied
	}
	for k, v := range r.errorCategories {
		snap.ErrorCategoryCounts[string(k)] = v
	}
	for k, v := range r.doctorChecks {
		snap.DoctorChecks[k] = *v
	}
	// TPA scalars are read under the same lock as tpaFindings so the sample is
	// internally consistent (see the field comment on tpaScansCompleted).
	snap.TPAScansCompleted = r.tpaScansCompleted
	snap.TPAScansFailed = r.tpaScansFailed
	snap.TPAScansWithFindings = r.tpaScansWithFindings
	snap.TPAToolChangeGateScans = r.tpaToolChangeGateScans
	snap.TPAPromptScans = r.tpaPromptScans
	snap.TPABundleRefreshCycles = r.tpaBundleRefreshCycles
	snap.TPABundleRefreshActivations = r.tpaBundleRefreshActivations
	snap.TPABundleRefreshRejections = r.tpaBundleRefreshRejections
	snap.TPABundleRefreshUnavailable = r.tpaBundleRefreshUnavailable
	snap.TPABundleReprotectHits = r.tpaBundleReprotectHits
	snap.UpstreamOutcomes = outcomes
	for k, v := range r.tpaFindings {
		snap.TPAFindings[k] = v
	}

	return snap
}

// Drain atomically detaches the current reset-on-accept counter window and
// returns it as an immutable snapshot. Events recorded after each atomic swap
// or while the map lock is held land in the next window, so an in-flight send
// can never erase work that happened after its payload was built.
//
// The caller owns retry policy. On a failed send it keeps this snapshot and
// retries it unchanged; on success it discards it. Unlike Reset, Drain does not
// require a second destructive operation after network I/O.
func (r *CounterRegistry) Drain() RegistrySnapshot {
	snap := RegistrySnapshot{
		SurfaceCounts:       make(map[string]int64, surfaceCount),
		BuiltinToolCalls:    make(map[string]int64),
		RESTEndpointCalls:   make(map[string]map[string]int64),
		ErrorCategoryCounts: make(map[string]int64),
		DoctorChecks:        make(map[string]DoctorCounts),
		TPAFindings:         make(map[string]int64, len(tpaSeverityKeys)),
	}
	for s := Surface(0); s < surfaceCount; s++ {
		snap.SurfaceCounts[s.String()] = r.surfaceCounts[s].Swap(0)
	}
	upstream := r.upstreamTotal.Swap(0)
	snap.UpstreamToolCallCountBucket = bucketUpstream(upstream)
	// Schema v17: swap the completion window atomically under its own
	// mutex; the next window opens now (window_age).
	snap.UpstreamOutcomes = r.outcomes.drain(r.now().UTC())
	snap.AutoRouting = r.auto.view(true)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.trayActions.writeTo(snap.SurfaceCounts)
	r.trayActions = trayActions{}
	for k, v := range r.builtinCalls {
		snap.BuiltinToolCalls[k] = v
	}
	for k, inner := range r.restEndpoints {
		copied := make(map[string]int64, len(inner))
		for status, count := range inner {
			copied[status] = count
		}
		snap.RESTEndpointCalls[k] = copied
	}
	for k, v := range r.errorCategories {
		snap.ErrorCategoryCounts[string(k)] = v
	}
	for k, v := range r.doctorChecks {
		snap.DoctorChecks[k] = *v
	}
	snap.TPAScansCompleted = r.tpaScansCompleted
	snap.TPAScansFailed = r.tpaScansFailed
	snap.TPAScansWithFindings = r.tpaScansWithFindings
	snap.TPAToolChangeGateScans = r.tpaToolChangeGateScans
	snap.TPAPromptScans = r.tpaPromptScans
	snap.TPABundleRefreshCycles = r.tpaBundleRefreshCycles
	snap.TPABundleRefreshActivations = r.tpaBundleRefreshActivations
	snap.TPABundleRefreshRejections = r.tpaBundleRefreshRejections
	snap.TPABundleRefreshUnavailable = r.tpaBundleRefreshUnavailable
	snap.TPABundleReprotectHits = r.tpaBundleReprotectHits
	for _, sev := range tpaSeverityKeys {
		snap.TPAFindings[sev] = r.tpaFindings[sev]
	}

	r.builtinCalls = make(map[string]int64)
	r.restEndpoints = make(map[string]map[string]int64)
	r.errorCategories = make(map[ErrorCategory]int64)
	r.doctorChecks = make(map[string]*DoctorCounts)
	r.tpaScansCompleted = 0
	r.tpaScansFailed = 0
	r.tpaScansWithFindings = 0
	r.tpaFindings = make(map[string]int64)
	r.tpaToolChangeGateScans = 0
	r.tpaPromptScans = 0
	r.tpaBundleRefreshCycles = 0
	r.tpaBundleRefreshActivations = 0
	r.tpaBundleRefreshRejections = 0
	r.tpaBundleRefreshUnavailable = 0
	r.tpaBundleReprotectHits = 0

	return snap
}

// HasPendingCounters reports whether anything has been recorded since the last
// Reset — i.e. whether a heartbeat would carry usage data that has not yet been
// accepted by the endpoint.
//
// The counter set inspected here is EXACTLY the set Reset zeroes: those are the
// counters whose window is "since the last accepted send", so they are the ones
// that would be lost if the process exited without transmitting. Lifetime
// tallies that Reset deliberately preserves (anonymityViolations) are excluded —
// they are never transmitted and must not, on their own, justify a send.
//
// Used by the graceful-shutdown flush to skip a final heartbeat that would carry
// no new information.
func (r *CounterRegistry) HasPendingCounters() bool {
	if r == nil {
		return false
	}
	for i := range r.surfaceCounts {
		if r.surfaceCounts[i].Load() > 0 {
			return true
		}
	}
	if r.upstreamTotal.Load() > 0 {
		return true
	}
	// Schema v17: an outcome alone is unsent usage data (a window can hold
	// outcomes with a zero dispatch count only in theory, but the shutdown
	// flush must never skip one).
	if r.outcomes.pending() || r.auto.pending() {
		return true
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.trayActions.measured || len(r.builtinCalls) > 0 || len(r.restEndpoints) > 0 ||
		len(r.errorCategories) > 0 || len(r.doctorChecks) > 0 {
		return true
	}
	if r.tpaScansCompleted > 0 || r.tpaScansFailed > 0 || r.tpaScansWithFindings > 0 ||
		r.tpaToolChangeGateScans > 0 || r.tpaPromptScans > 0 {
		return true
	}
	if r.tpaBundleRefreshCycles > 0 || r.tpaBundleRefreshActivations > 0 || r.tpaBundleRefreshRejections > 0 ||
		r.tpaBundleRefreshUnavailable > 0 || r.tpaBundleReprotectHits > 0 {
		return true
	}
	for _, v := range r.tpaFindings {
		if v > 0 {
			return true
		}
	}
	return false
}

// Reset zeros all counters. Kept for tests and explicit registry consumers;
// the network sender uses Drain so events recorded while a request is in
// flight cannot be swallowed by a later reset.
//
// Deliberate, registry-wide trade-off: an event recorded between Snapshot()
// (payload build) and this Reset() (2xx received) is zeroed without ever
// being transmitted. The window is the seconds a daily send is in flight,
// the stats are anonymous aggregates, and the alternative — drain-and-restore
// on failure — buys nothing worth its complexity here. Every counter in this
// registry shares this semantic; do not "fix" it for one field.
func (r *CounterRegistry) Reset() {
	for i := range r.surfaceCounts {
		r.surfaceCounts[i].Store(0)
	}
	r.upstreamTotal.Store(0)
	r.outcomes.reset(r.now().UTC())
	r.auto.reset()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.trayActions = trayActions{}
	r.builtinCalls = make(map[string]int64)
	r.restEndpoints = make(map[string]map[string]int64)
	r.errorCategories = make(map[ErrorCategory]int64)
	r.doctorChecks = make(map[string]*DoctorCounts)
	r.tpaScansCompleted = 0
	r.tpaScansFailed = 0
	r.tpaScansWithFindings = 0
	r.tpaFindings = make(map[string]int64)
	r.tpaToolChangeGateScans = 0
	r.tpaPromptScans = 0
	r.tpaBundleRefreshCycles = 0
	r.tpaBundleRefreshActivations = 0
	r.tpaBundleRefreshRejections = 0
	r.tpaBundleRefreshUnavailable = 0
	r.tpaBundleReprotectHits = 0
}

// bucketUpstream maps an upstream tool call count to its log bucket label.
func bucketUpstream(n int64) string {
	switch {
	case n <= 0:
		return "0"
	case n <= 10:
		return "1-10"
	case n <= 100:
		return "11-100"
	case n <= 1000:
		return "101-1000"
	default:
		return "1000+"
	}
}

// SortedOAuthProviderTypes returns a sorted, deduplicated list. Helper used
// by feature_flags.go but defined here to avoid an extra file.
func SortedOAuthProviderTypes(types []string) []string {
	if len(types) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(types))
	out := make([]string, 0, len(types))
	for _, t := range types {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Keep all deltas together across heartbeat drains. A zero batch identifies
// a capable app, whereas older clients leave all three keys absent.
type trayActions struct {
	measured             bool
	menu, main, settings int64
}

// RecordTrayActions adds a fixed batch from the macOS app.
func (r *CounterRegistry) RecordTrayActions(menu, main, settings uint16) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trayActions.measured = true
	r.trayActions.menu += int64(menu)
	r.trayActions.main += int64(main)
	r.trayActions.settings += int64(settings)
}

func (a trayActions) writeTo(counts map[string]int64) {
	if a.measured {
		counts["tray_menu_opened"] = a.menu
		counts["main_window_opened"] = a.main
		counts["settings_window_opened"] = a.settings
	}
}
