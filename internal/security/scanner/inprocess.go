package scanner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect/checks"
)

// baselineEngineChecks is the ordered check set shared by the async scan path
// and the synchronous ScanToolMetadataVerdict gate (spec 086 stage 2). Keeping a
// single constructor means the inline change-gate verdict can never diverge from
// the full server scan's baseline detectors. The tpa-db bundle check is appended
// by the caller when available.
func baselineEngineChecks() []detect.Check {
	return []detect.Check{
		// Spec 076 US1 hard checks (#770).
		&checks.UnicodeHidden{},
		&checks.Shadowing{},
		&checks.PayloadDecoded{},
		// Spec 077 US1 hard check: curated injection/exfiltration phrases.
		&checks.PhraseInjection{},
		// Spec 076 US2 soft checks (MCP-3577).
		&checks.DirectiveImperative{},
		&checks.CapabilityMismatch{},
		&checks.EmbeddedSecret{},
		// Spec 122 (SkillSpector-informed): review-tier anti-refusal, padding
		// and composite-exfiltration checks, and the declared-marker
		// reconstruction (whose forwarded shell match is hard).
		&checks.AntiRefusal{},
		&checks.PaddingHidden{},
		&checks.CompositeExfil{},
		&checks.MarkerReconstruction{},
	}
}

// ScanToolMetadataVerdict runs the deterministic, offline detect.Engine over the
// given tools and returns the baseline-only verdict (spec 086 stage 2). It is the
// synchronous seam the runtime tool-change gate consults under trust_mode: scan
// — it performs NO Docker, network, or filesystem I/O, so it is safe to call
// inline on the discovery path.
//
// peerTools maps each OTHER connected server's name to its current tool
// definitions. It is fed into the RegistryView so the cross-server, peer-dependent
// hard checks (checks.Shadowing — name-collision and cross-server-reference
// impersonation) have the SAME context they get on the async full-server scan.
// Without it those checks are structurally inert (they consult reg.ToolsByName,
// which only holds the single changed tool), so a shadowing/impersonation
// rug-pull would resolve to "clean" while coverageOK stayed true — a fail-open.
// Passing the real peer registry keeps the change gate's "green == fully-covered
// verdict" promise honest. nil/empty is legitimate for a genuinely single-server
// deployment (there is nothing to shadow).
//
// Returns:
//   - verdict: deriveBaselineVerdict's string — "clean", "warnings", or
//     "dangerous". Green (auto-approvable) is "clean" ONLY (FR-013).
//   - findings: the baseline findings, carrying the matched TPA signal ids so a
//     non-clean verdict can be surfaced to the operator (FR-018).
//   - coverageOK: false when the scan degraded (a check panicked/failed) OR the
//     embedded tpa-db bundle was unavailable OR there was nothing to scan. The
//     caller MUST fail closed (hold for review) whenever coverageOK is false,
//     regardless of the verdict string (FR-014).
func ScanToolMetadataVerdict(serverName string, tools []*config.ToolMetadata, peerTools map[string][]*config.ToolMetadata) (verdict string, findings []ScanFinding, coverageOK bool) {
	verdict, findings, coverageOK, _ = scanToolMetadata(serverName, tools, peerTools, nil)
	return verdict, findings, coverageOK
}

// InstructionsScanToolName is the synthetic tool name the upstream
// instructions text is scanned as (Spec 146 D6). It holds characters an MCP
// tool name should not ("<", ">", " "); raw upstream names are kept as sent,
// so a scan that meets a real tool of that name uses a variant no own or
// peer tool has (instructionsScanName).
const InstructionsScanToolName = "<initialize instructions>"

// instructionsScanName returns a synthetic name no tool in own or peers has.
func instructionsScanName(own []*config.ToolMetadata, peers map[string][]*config.ToolMetadata) string {
	taken := map[string]bool{}
	for _, t := range own {
		if t != nil {
			taken[t.Name] = true
		}
	}
	for _, ts := range peers {
		for _, t := range ts {
			if t != nil {
				taken[t.Name] = true
			}
		}
	}
	name := InstructionsScanToolName
	for i := 1; taken[name]; i++ {
		name = fmt.Sprintf("<initialize instructions %d>", i)
	}
	return name
}

// ScanInstructionsVerdict scans an upstream server's initialize instructions
// (Spec 146 FR-011). The scanned set is the server's own current tools plus a
// synthetic entry carrying the text, so a reference to an own tool is not read
// as cross-server; peerTools are every other server's tools, so cross-server
// steering is detected. Only findings on the synthetic entry count. It also
// returns the digest of the bundle snapshot the scan used.
func ScanInstructionsVerdict(serverName, text string, ownTools []*config.ToolMetadata, peerTools map[string][]*config.ToolMetadata) (verdict string, findings []ScanFinding, coverageOK bool, bundleDigest string) {
	name := instructionsScanName(ownTools, peerTools)
	scanned := make([]*config.ToolMetadata, 0, len(ownTools)+1)
	for _, t := range ownTools {
		if t != nil {
			scanned = append(scanned, t)
		}
	}
	scanned = append(scanned, &config.ToolMetadata{ServerName: serverName, Name: name, Description: text})
	loc := serverName + ":" + name
	return scanToolMetadata(serverName, scanned, peerTools, func(f ScanFinding) bool { return f.Location == loc })
}

// CurrentBundleDigest returns the digest of the active TPA bundle ("" when
// none is active).
func CurrentBundleDigest() string {
	_, info := activeBundleSnapshot()
	return info.FullDigest
}

// scanToolMetadata is ScanToolMetadataVerdict with an optional finding filter
// (keep reports whether a finding of serverName counts) and the digest of the
// bundle snapshot it used.
func scanToolMetadata(serverName string, tools []*config.ToolMetadata, peerTools map[string][]*config.ToolMetadata, keep func(ScanFinding) bool) (verdict string, findings []ScanFinding, coverageOK bool, bundleDigest string) {
	views := make([]detect.ToolView, 0, len(tools))
	for _, t := range tools {
		if t == nil {
			continue
		}
		views = append(views, toolView(serverName, toolDef{
			Name:         t.Name,
			Description:  t.Description,
			InputSchema:  json.RawMessage(t.ParamsJSON),
			OutputSchema: json.RawMessage(t.OutputSchemaJSON),
		}))
	}
	if len(views) == 0 {
		// Nothing to scan — fail closed (absent verdict, FR-014).
		return "clean", nil, false, ""
	}

	// Append every peer server's tools (tagged with their TRUE owning server) so
	// the cross-server shadowing/impersonation checks can fire. Deterministic peer
	// ordering keeps findings stable across runs. Peer findings are filtered out
	// below (only serverName's findings are reported), so peers are pure context.
	peerNames := make([]string, 0, len(peerTools))
	for name := range peerTools {
		if name != serverName {
			peerNames = append(peerNames, name)
		}
	}
	sort.Strings(peerNames)
	var peerViews []detect.ToolView
	for _, name := range peerNames {
		for _, t := range peerTools[name] {
			if t == nil {
				continue
			}
			peerViews = append(peerViews, toolView(name, toolDef{
				Name:         t.Name,
				Description:  t.Description,
				InputSchema:  json.RawMessage(t.ParamsJSON),
				OutputSchema: json.RawMessage(t.OutputSchemaJSON),
			}))
		}
	}

	engineChecks := baselineEngineChecks()
	bundlePresent := false
	// ONE snapshot: the check that scans and the coverage verdict that gates
	// auto-approval must describe the same corpus, so they are never taken from
	// two lock acquisitions (a reload in between could pair a fresh check with
	// a stale coverage flag).
	bundleCheck, bundleInfo := activeBundleSnapshot()
	if bundleCheck != nil {
		engineChecks = append(engineChecks, bundleCheck)
		bundlePresent = true
	}

	engine := detect.NewEngine(detect.Options{
		ScannerID: inProcessTPAScannerID,
		Checks:    engineChecks,
	})
	// Scoped view: only serverName's tools are inspected; peers are index
	// context for the cross-server checks. The change gate runs this once per
	// held tool on every discovery pass, so inspecting the whole fleet each
	// time (and discarding the peer findings below) is what pinned a core at
	// 100% CPU on installs with a few hundred tools and a few dozen held
	// changes.
	result := engine.Scan(detect.NewScopedRegistryView(views, peerViews))

	prefix := serverName + ":"
	out := make([]ScanFinding, 0, len(result.Findings))
	for _, f := range result.Findings {
		if !strings.HasPrefix(f.Location, prefix) {
			continue
		}
		sf := detectFindingToScanFinding(f)
		if keep != nil && !keep(sf) {
			continue
		}
		out = append(out, sf)
	}

	verdict, _ = deriveBaselineVerdict(out)
	// Fail closed on degraded coverage or a missing bundle: only a fully-covered,
	// bundle-backed scan may yield an auto-approvable verdict (FR-014). A bundle
	// that is present but demoted (unsigned external, embedded below the
	// retained watermark, a lost operator bundle, an unbaselined operator
	// authority: spec 101 FR-007/FR-009a/FR-009b) is NOT full coverage either --
	// the verdict itself is unchanged, the caller just must not auto-approve it.
	coverageOK = bundlePresent && !bundleInfo.CoverageDegraded && result.Coverage.ChecksFailed == 0
	return verdict, out, coverageOK, bundleInfo.FullDigest
}

// inProcessTPAScannerID is the bundled, Docker-less scanner that analyzes a
// connected server's tool descriptions/schemas for Tool-Poisoning-Attack (TPA)
// indicators and embedded secrets. It runs for ANY connected server — including
// remote http/sse servers that have no source files or Docker container — so
// "Scan Now" yields a real description-based result instead of the
// "No Source Available / all scanners failed" dead-end (MCP-2082).
const inProcessTPAScannerID = "tpa-descriptions"

// toolDef is the subset of an MCP tool definition the in-process scanner needs.
// Tools are exported by service.exportToolDefinitions as MCP tools/list output:
// {"tools": [ {"name": ..., "description": ..., "inputSchema": {...}, "outputSchema": {...}} ]}.
// Both schemas are scanned: Spec 076 FR-001 operates on
// name+description+inputSchema+outputSchema, since a TPA payload can hide in the
// output schema's field names/descriptions just as easily as the input schema.
type toolDef struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
}

// inProcessToolScan parses an exported tools.json document and returns findings
// from the deterministic, offline detect.Engine (Spec 076/077). It is a pure
// function (no Docker, no network) so it works for remote servers with no source
// or container.
//
// Spec 077 (US1): the engine is now the SOLE in-process detector. The duplicate
// legacy TPA phrase rules and the duplicate legacy embedded-secret path have
// been removed — the blocking posture for high-confidence injection/exfiltration
// phrases is preserved by the hard-tier detect check phrase.injection, and
// embedded secrets are covered by detect's secret.embedded check. This is one
// deterministic engine instead of three overlapping ones.
//
// peerTools maps a peer server's name to its current tool definitions. It feeds
// the cross-server shadowing check a real multi-server RegistryView; nil/empty
// means only the scanned server's tools are in view (no cross-server detection).
func inProcessToolScan(toolsJSON []byte, serverName string, peerTools map[string][]toolDef, scannerID string) []ScanFinding {
	findings, _, _ := inProcessToolScanPinned(toolsJSON, serverName, peerTools, scannerID, nil)
	return findings
}

// inProcessToolScanPinned is inProcessToolScan over a pinned bundle snapshot
// (nil = resolve the active bundle now). complete and bundleDigest are those of
// detectEngineFindings; a document without readable tools is never complete.
func inProcessToolScanPinned(toolsJSON []byte, serverName string, peerTools map[string][]toolDef, scannerID string, pin *pinnedBundle) (findings []ScanFinding, complete bool, bundleDigest string) {
	var doc struct {
		Tools []toolDef `json:"tools"`
	}
	if err := json.Unmarshal(toolsJSON, &doc); err != nil || len(doc.Tools) == 0 {
		return nil, false, ""
	}

	return detectEngineFindings(doc.Tools, serverName, peerTools, scannerID, pin)
}

// detectEngineFindings runs the Spec-076 offline detect.Engine over the scanned
// server's tools PLUS every peer server's tools, then converts each
// detect.Finding 1:1 into a ScanFinding. Building the RegistryView from a real
// cross-server snapshot — each ToolView tagged with its TRUE owning server — is
// what lets shadowing.cross_server fire end-to-end (it only emits when a
// collision/reference points at a *different* server). Findings are filtered to
// the scanned server so a peer's own issues aren't reported under this scan.
//
// complete is false when a check failed or the bundle was missing or ran with
// degraded coverage; bundleDigest names the bundle used.
func detectEngineFindings(tools []toolDef, serverName string, peerTools map[string][]toolDef, scannerID string, pin *pinnedBundle) (findings []ScanFinding, complete bool, bundleDigest string) {
	views := make([]detect.ToolView, 0, len(tools))
	for _, t := range tools {
		views = append(views, toolView(serverName, t))
	}
	// Deterministic peer ordering keeps findings stable across runs.
	peerNames := make([]string, 0, len(peerTools))
	for name := range peerTools {
		if name != serverName {
			peerNames = append(peerNames, name)
		}
	}
	sort.Strings(peerNames)
	var peerViews []detect.ToolView
	for _, name := range peerNames {
		for _, t := range peerTools[name] {
			peerViews = append(peerViews, toolView(name, t))
		}
	}

	engineChecks := baselineEngineChecks()
	// Spec 086 US1 (FR-005): the offline tpa-db bundle-backed check. It is
	// loaded once (embedded default) at package init; if the bundle failed to
	// load we log and continue WITHOUT it — a bundle problem must never break
	// scanning. A live bundle is the expected path.
	// One snapshot: the check that scans and the coverage reported with it.
	var bundleCheck *BundleCheck
	var bundleInfo BundleInfo
	if pin != nil {
		bundleCheck, bundleInfo = pin.check, pin.info
	} else {
		bundleCheck, bundleInfo = activeBundleSnapshot()
	}
	if bundleCheck != nil {
		engineChecks = append(engineChecks, bundleCheck)
	}

	engine := detect.NewEngine(detect.Options{
		ScannerID: scannerID,
		Checks:    engineChecks,
	})
	// Peers are index context only (see NewScopedRegistryView): their own
	// findings were never reported from here.
	result := engine.Scan(detect.NewScopedRegistryView(views, peerViews))

	prefix := serverName + ":"
	out := make([]ScanFinding, 0, len(result.Findings))
	for _, f := range result.Findings {
		// Only report findings on the server being scanned; peers are context.
		if !strings.HasPrefix(f.Location, prefix) {
			continue
		}
		out = append(out, detectFindingToScanFinding(f))
	}
	complete = bundleCheck != nil && !bundleInfo.CoverageDegraded && result.Coverage.ChecksFailed == 0
	return out, complete, bundleInfo.FullDigest
}

// toolView projects a parsed tool definition onto a detect.ToolView tagged with
// its owning server.
func toolView(server string, t toolDef) detect.ToolView {
	return detect.ToolView{
		Server:       server,
		Name:         t.Name,
		Description:  t.Description,
		InputSchema:  t.InputSchema,
		OutputSchema: t.OutputSchema,
	}
}

// peerToolDefs converts the cross-server snapshot carried on a ScanRequest
// (MCP tools/list maps, keyed by server) into the toolDef form the detect
// engine wiring consumes. Malformed entries for a server are skipped, never
// fatal — the scan degrades to fewer peers rather than failing.
func peerToolDefs(peers map[string][]map[string]interface{}) map[string][]toolDef {
	if len(peers) == 0 {
		return nil
	}
	out := make(map[string][]toolDef, len(peers))
	for server, tools := range peers {
		raw, err := json.Marshal(tools)
		if err != nil {
			continue
		}
		var defs []toolDef
		if err := json.Unmarshal(raw, &defs); err != nil {
			continue
		}
		out[server] = defs
	}
	return out
}

// detectFindingToScanFinding maps a self-contained detect.Finding onto the
// scanner's ScanFinding. detect deliberately mirrors the scanner's severity /
// threat-level / threat-type vocabulary strings, so the copy is verbatim — no
// translation table. The additive Confidence/Signals fields are carried through.
func detectFindingToScanFinding(f detect.Finding) ScanFinding {
	// A detect Finding is dangerous iff at least one HARD signal contributed to
	// it (see detect.aggregate), so ThreatLevel is the faithful tier witness:
	// dangerous → hard (gates approval), otherwise soft (review-only). Spec 077
	// makes the verdict tier-driven, so every baseline finding carries a tier.
	tier := TierSoft
	if f.ThreatLevel == ThreatLevelDangerous {
		tier = TierHard
	}
	return ScanFinding{
		RuleID:      f.RuleID,
		Severity:    f.Severity,
		Category:    f.Category,
		ThreatType:  f.ThreatType,
		ThreatLevel: f.ThreatLevel,
		Title:       f.Title,
		Description: f.Description,
		Location:    f.Location,
		Scanner:     f.Scanner,
		Evidence:    f.Evidence,
		Confidence:  f.Confidence,
		Signals:     f.Signals,
		Tier:        tier,
		Sources:     []string{f.Scanner},
		// Spans are already unioned/deduped/sorted/capped by detect.aggregate;
		// carrying the slice through is the whole of this layer's job.
		Spans: f.Spans,
	}
}

// runInProcessScanner executes a Docker-less, built-in scanner in Go. It reads
// the tool definitions exported to req.SourceDir/tools.json and runs the
// description heuristics. This is what lets a connected remote server (no
// source, no Docker) still produce a real description-based scan instead of the
// "No Source Available / all scanners failed" dead-end (MCP-2082).
func (e *Engine) runInProcessScanner(s *ScannerPlugin, req ScanRequest) (*ScanReport, scannerLogs, error) {
	logs := scannerLogs{}
	report := &ScanReport{
		ID:        fmt.Sprintf("report-%s-%d", s.ID, time.Now().UnixNano()),
		ScannerID: s.ID,
		ScannedAt: time.Now(),
		Findings:  []ScanFinding{},
	}

	if s.ID != inProcessTPAScannerID {
		return nil, logs, fmt.Errorf("unknown in-process scanner: %s", s.ID)
	}

	// The tool-description analyzer is a Pass-1 (security scan) concern. During
	// Pass 2 (supply chain audit) there is nothing new for it to do, so it
	// records a clean, completed result rather than re-emitting the same TPA
	// findings into the supply-chain job.
	if req.ScanPass == ScanPassSupplyChainAudit {
		logs.Stdout = "in-process tool-description scan skipped for supply chain audit (Pass 2)"
		return report, logs, nil
	}

	// Analyse the immutable snapshot the Service exported (RT-06, Sol r4 P1):
	// the tools.json on disk may sit in an upstream-writable source dir and be
	// swapped for clean metadata before this asynchronous read. The file is
	// only read for callers that supply no snapshot.
	data := req.ToolDefinitions
	if data == nil {
		if req.SourceDir == "" {
			return nil, logs, fmt.Errorf("in-process scanner %s: no source dir with exported tool definitions", s.ID)
		}
		toolsPath := filepath.Join(req.SourceDir, "tools.json")
		fileData, err := os.ReadFile(toolsPath)
		if err != nil {
			return nil, logs, fmt.Errorf("in-process scanner %s: could not read exported tool definitions (%s): %w", s.ID, toolsPath, err)
		}
		data = fileData
	}

	// Read before the bundle, so a publication during the scan is noticed.
	generation := ServingGeneration()
	if req.pinnedBundle != nil {
		generation = req.pinnedBundle.gen
	}
	findings, complete, bundleDigest := inProcessToolScanPinned(data, req.ServerName, peerToolDefs(req.PeerTools), s.ID, req.pinnedBundle)
	// Findings already carry threat_type/threat_level; this is a no-op safety
	// net consistent with how Docker scanner output is normalized.
	ClassifyAllFindings(findings)
	report.Findings = findings
	report.RiskScore = CalculateRiskScore(findings)
	// Never for the disk fallback: that file is not the verified export.
	report.InputTitleFree = req.ToolDefinitions != nil && definitionsTitleFree(req.ToolDefinitions, req.PeerTools)

	contracts, readable := admissionContracts(data)
	verdict, _ := deriveBaselineVerdict(findings)
	report.admission = &AdmissionEvidence{
		Verdict:      verdict,
		Complete:     complete && readable && report.InputTitleFree,
		BundleDigest: bundleDigest,
		Generation:   generation,
		Contracts:    contracts,
	}

	logs.Stdout = fmt.Sprintf("in-process tool-description scan: %d finding(s)", len(findings))
	return report, logs, nil
}
