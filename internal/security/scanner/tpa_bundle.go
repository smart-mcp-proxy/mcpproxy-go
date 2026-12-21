package scanner

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
)

// bundledScannerBundle is the known-good default TPA signature database compiled
// by tpa-db (data/scanner-bundle.json, contract v0.1.0). It is embedded so the
// offline scanner always has a corpus with zero filesystem/network dependency at
// scan time (spec 086 FR-019; the embed + file I/O MUST live outside the
// import-guarded detect package — hence here in scanner).
//
//go:embed bundled/scanner-bundle.json
var bundledScannerBundle []byte

// supportedBundleMajorMinor is the bundle_version major.minor this build knows
// how to run. The loader refuses any other major/minor (fail-closed → keep
// last-known-good) rather than executing stale/forward rules; a differing PATCH
// level is accepted and unknown additive keys are ignored (contract §4).
const supportedBundleMajorMinor = "0.1"

// bundleTargetToolDescription is the only rule target with a ToolView surface in
// the offline tier for v1 (maps to ToolView.Description). Other targets
// (resource_content, server_manifest) are declared not-runnable (FR-007).
const bundleTargetToolDescription = "tool_description"

// bundleEngineRegex is the only offline-runnable engine for v1; structural_diff
// (runtime: stateful) has no prior manifest in RegistryView and is skipped
// (FR-006).
const bundleEngineRegex = "regex"

// rawBundle mirrors the tpa-db scanner-bundle.json top level. Unknown additive
// keys are ignored by encoding/json, which is exactly the forward-compat
// behavior the contract requires.
type rawBundle struct {
	BundleVersion  string `json:"bundle_version"`
	SchemaVersion  string `json:"schema_version"`
	SignatureCount int    `json:"signature_count"`
	// GeneratedAt is an OPTIONAL additive freshness stamp (the v0.1.0 format
	// does not emit one yet). When a corpus carries it, it is surfaced verbatim
	// in BundleInfo so an operator can tell a stale corpus from a fresh export.
	GeneratedAt string    `json:"generated_at"`
	Rules       []rawRule `json:"rules"`
	Skipped     []rawSkip `json:"skipped"`
	// Signatures is the OPTIONAL campaign section (spec 101 FR-001a). Absent for
	// v0.1.0 bundles; when present it is integrity-checked by validateSignatures.
	Signatures []rawSignature `json:"signatures"`

	// --- Spec 101 manifest fields. They are authenticated only when the
	// bundle's detached signature verified; an unsigned candidate's values are
	// never trusted for any decision (FR-008, FR-009). ---

	// Sequence is kept raw so a bare JSON number is detectable and refused:
	// the published grammar is a decimal STRING (parseSequence).
	Sequence json.RawMessage `json:"sequence"`
	// KeyID is the manifest's claim about its signing key; it must equal the
	// sidecar key id and the id of the key that verified (bundlesig row 13).
	KeyID string `json:"key_id"`
	// TrustEpoch is kept raw for the same reason as Sequence (parseTrustEpoch).
	TrustEpoch json.RawMessage `json:"trust_epoch"`
}

// bundleCompileHook, when non-nil, is called once per regexp.Compile the
// loader performs. It is a test seam: a compile counter of zero proves that a
// tampered candidate was refused before any pattern was compiled (FR-006).
var bundleCompileHook func()

// bundleCeilingError reports that a bundle exceeds MaxBundleRules. It is
// raised before anything is compiled and mapped to RejectCeilingExceeded.
type bundleCeilingError struct{ Rules int }

func (e *bundleCeilingError) Error() string {
	return fmt.Sprintf("rules: %d > %d", e.Rules, MaxBundleRules)
}

// checkRuleCeiling enforces FR-011's rules[] ceiling over ALL entries,
// runnable or not. Exactly MaxBundleRules loads; one more is refused whole.
func checkRuleCeiling(b *rawBundle) error {
	if len(b.Rules) > MaxBundleRules {
		return &bundleCeilingError{Rules: len(b.Rules)}
	}
	return nil
}

// sequenceGrammar is the manifest `sequence` grammar: a decimal string without
// sign, leading zero, exponent or whitespace, at most 20 digits.
var sequenceGrammar = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

// parseSequence decodes the manifest `sequence`. It must be a JSON STRING
// matching ^[1-9][0-9]{0,19}$ whose value fits in a uint64. A bare number is
// refused on purpose: a JSON number is a float64 to most parsers and loses
// precision above 2^53, so two implementations could disagree about a
// watermark. It returns the value and its canonical decimal string.
func parseSequence(raw json.RawMessage) (uint64, string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, "", errors.New("sequence is missing")
	}
	if raw[0] != '"' {
		return 0, "", errors.New(`sequence must be a JSON string (a decimal like "5"), not a bare number`)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, "", fmt.Errorf("sequence is not a JSON string: %w", err)
	}
	if !sequenceGrammar.MatchString(s) {
		return 0, "", errors.New("sequence must match ^[1-9][0-9]{0,19}$")
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, "", errors.New("sequence exceeds 18446744073709551615")
	}
	return v, s, nil
}

// parseTrustEpoch decodes the manifest `trust_epoch`: a JSON integer >= 0 with
// no sign, fraction or exponent.
func parseTrustEpoch(raw json.RawMessage) (uint64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, errors.New("trust_epoch is missing")
	}
	// A JSON integer without sign, fraction or exponent is exactly a run of
	// ASCII digits (JSON forbids leading zeros except "0" itself).
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, errors.New("trust_epoch must be a non-negative JSON integer")
		}
	}
	v, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0, errors.New("trust_epoch exceeds 18446744073709551615")
	}
	return v, nil
}

// bundleMeta is the operator-facing header of a bundle, extracted without
// re-compiling any rules.
type bundleMeta struct {
	BundleVersion  string
	SchemaVersion  string
	SignatureCount int
	GeneratedAt    string
}

// rawRule is one rule object. Only the fields the offline tier consumes are
// modeled; any other key (indicators, flags, severity, type, rule, runtime …)
// is ignored, keeping the loader forward-compatible.
type rawRule struct {
	ID         string  `json:"id"`
	Detector   string  `json:"detector"`
	Engine     string  `json:"engine"`
	Target     string  `json:"target"`
	Pattern    string  `json:"pattern"`
	Category   string  `json:"category"`
	Level      string  `json:"level"`
	Confidence float64 `json:"confidence"`
}

// rawSkip is a bundle-declared skipped detector (LLM/jsonpath tier); it is not
// runnable offline and is counted toward not-runnable coverage.
type rawSkip struct {
	ID       string `json:"id"`
	Detector string `json:"detector"`
	Reason   string `json:"reason"`
}

// compiledRule is a runnable regex rule with its pattern compiled once under
// RE2. Held pre-sorted (the bundle is emitted sorted by (id, detector)) so
// Inspect's output order is deterministic without re-sorting.
type compiledRule struct {
	id         string
	detector   string
	category   string
	level      string
	confidence float64
	re         *regexp.Regexp
	threatType string // derived once from category
}

// bundleLoadStats reports the offline-tier coverage split for a successfully
// loaded bundle. It never carries a partial load — a compile error rejects the
// whole candidate (FR-006/FR-007: not-runnable rules are counted, never treated
// as clean coverage).
type bundleLoadStats struct {
	// Runnable is the count of engine==regex AND target==tool_description rules
	// that compiled and are live in the check.
	Runnable int
	// Skipped is the count of rules[] entries that are NOT runnable offline in
	// v1 — engine==structural_diff or a target without a ToolView surface
	// (resource_content, server_manifest).
	Skipped int
	// Declared is the count of the bundle's own skipped[] detectors (LLM/jsonpath
	// tier), surfaced as un-evaluated coverage, distinct from the not-runnable
	// rules above.
	Declared int
}

// BundleCheck is the bundle-backed detect.Check (spec 086 FR-003). It holds the
// pre-compiled, pre-sorted runnable rules and emits one hard-tier Signal per
// regex hit against a tool's description. Pure, total, and deterministic per the
// detect.Check contract; regexp is allowed in any package so no detect import
// guard is violated.
type BundleCheck struct {
	rules []compiledRule
}

// ID implements detect.Check with a stable identifier.
func (*BundleCheck) ID() string { return "tpa.bundle" }

// Inspect ranges the pre-sorted runnable rules and emits one hard-tier Signal
// for each regex that matches the tool's description. Order follows the bundle's
// (id, detector) sort, so output is byte-stable across calls.
func (c *BundleCheck) Inspect(tool detect.ToolView, _ detect.RegistryView) []detect.Signal {
	if tool.Description == "" || len(c.rules) == 0 {
		return nil
	}
	var sigs []detect.Signal
	for i := range c.rules {
		r := &c.rules[i]
		if r.re == nil {
			// An explicit panic, contained by the engine like any other. The
			// nil dereference it replaces is a hardware fault, and recovering
			// from one can corrupt the Go heap on Windows (golang/go#81238).
			panic("tpa bundle rule " + r.id + " has no compiled pattern")
		}
		loc := r.re.FindStringIndex(tool.Description)
		if loc == nil {
			continue
		}
		checkID := "tpa." + r.id + "." + r.detector
		// detect.CapEvidence is the render-safe contract every other check
		// honors: it escapes control / zero-width / bidi runes to a visible
		// \uXXXX form AND caps to MaxEvidenceLen. The bundle's dot-all regexes
		// can match such runes from an attacker-controlled description, so the
		// raw span must never land verbatim in Signal.Evidence — nor in the
		// span's Snippet, which is the same value reused as the UI's staleness
		// checksum.
		evidence := detect.CapEvidence(tool.Description[loc[0]:loc[1]])
		sigs = append(sigs, detect.Signal{
			CheckID:    checkID,
			Tier:       detect.TierHard,
			ThreatType: r.threatType,
			Confidence: r.confidence,
			Evidence:   evidence,
			Detail:     fmt.Sprintf("bundle rule %s (%s, level=%s) matched tool description", r.id, r.detector, r.level),
			// The regex already handed us the match location; converting it here
			// is the whole cost of the inline highlight. Offsets that will not
			// convert cleanly to UTF-16 yield no span rather than a wrong one,
			// and a match longer than the snippet can pin down is CLAMPED to the
			// verified prefix — these dot-all rules routinely match far more than
			// MaxEvidenceLen runes, and an unverified tail is exactly how a mark
			// ends up on prose no rule matched. See detect.DescriptionSpan.
			Spans: detect.DescriptionSpan(checkID, detect.TierHard, tool.Description, loc[0], loc[1]),
		})
	}
	return sigs
}

// bundleCategoryToThreatType maps a bundle rule.category onto the detect threat
// vocabulary. Unknown categories fall back to uncategorized rather than failing
// the load (forward-compat: a new campaign category still produces a finding).
func bundleCategoryToThreatType(category string) string {
	switch category {
	case "rug-pull":
		return detect.ThreatRugPull
	case "prompt-injection", "hidden-instructions":
		return detect.ThreatPromptInjection
	case "tool-shadowing", "cross-server-shadowing":
		return detect.ThreatToolPoisoning
	case "exfiltration":
		return detect.ThreatExfiltration
	default:
		return detect.ThreatUncategorized
	}
}

// loadEmbeddedBundleCheck loads the compiled-in default bundle. This is the
// expected happy path at scanner construction.
func loadEmbeddedBundleCheck() (*BundleCheck, bundleLoadStats, error) {
	return loadBundleCheck(bundledScannerBundle)
}

// defaultBundleCheck returns the ACTIVE bundle check — the corpus installed by
// ConfigureBundle (configured path, else the embedded default). It returns nil
// only when no corpus could be loaded at all, in which case callers continue
// scanning WITHOUT bundle-backed checks; a bundle problem must never break the
// scanner (spec 086 FR-005), and the trust_mode:scan gate independently fails
// closed when the bundle is absent (FR-014).
//
// Configuration/logging live in tpa_bundle_source.go so this file stays about
// parsing and matching.
func defaultBundleCheck() *BundleCheck {
	check, _ := activeBundleSnapshot()
	return check
}

// defaultBundleCheckOr is the pinned snapshot's check when one is supplied,
// else the active bundle check.
func defaultBundleCheckOr(pin *pinnedBundle) *BundleCheck {
	if pin != nil {
		return pin.check
	}
	return defaultBundleCheck()
}

// loadBundleCheck parses, version-checks, and compiles a scanner bundle into a
// BundleCheck. It:
//   - refuses an unsupported bundle_version major/minor (do not run stale rules),
//   - compiles every engine==regex rule's pattern once under RE2 and rejects the
//     WHOLE candidate on any compile error (never partially loads),
//   - counts engine!=regex or non-tool_description rules as not-runnable/skipped
//     (never failing the load), and
//   - ignores unknown additive keys (forward-compat).
func loadBundleCheck(data []byte) (*BundleCheck, bundleLoadStats, error) {
	b, err := parseBundleManifest(data)
	if err != nil {
		return nil, bundleLoadStats{}, err
	}
	return compileBundle(b)
}

// parseBundleManifest is the ONE JSON parse of a candidate's bytes. The
// pipeline calls it on the buffer that was verified, so the bytes parsed are
// the bytes authenticated (FR-006).
func parseBundleManifest(data []byte) (*rawBundle, error) {
	var b rawBundle
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parse scanner bundle: %w", err)
	}
	return &b, nil
}

// compileBundle version-checks and compiles a parsed manifest, all or nothing.
// The rule-count ceiling is enforced first so an oversized rule list never
// reaches regexp.Compile.
func compileBundle(b *rawBundle) (*BundleCheck, bundleLoadStats, error) {
	if err := checkRuleCeiling(b); err != nil {
		return nil, bundleLoadStats{}, err
	}

	if err := checkBundleVersion(b.BundleVersion); err != nil {
		return nil, bundleLoadStats{}, err
	}

	var (
		compiled []compiledRule
		stats    bundleLoadStats
	)
	// Bundle-declared skipped detectors (LLM/jsonpath tier) are un-evaluated
	// coverage, tracked separately from not-runnable rules[] entries.
	stats.Declared = len(b.Skipped)

	for i := range b.Rules {
		r := &b.Rules[i]
		// Only engine==regex against target==tool_description runs offline in v1.
		// structural_diff (stateful) and other targets are not-runnable — count,
		// never fail the load.
		if r.Engine != bundleEngineRegex || r.Target != bundleTargetToolDescription {
			stats.Skipped++
			continue
		}
		if bundleCompileHook != nil {
			bundleCompileHook()
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			// A single un-compilable pattern rejects the whole candidate so we
			// never activate a partially-loaded corpus (FR-001).
			return nil, bundleLoadStats{}, fmt.Errorf("compile rule %s/%s pattern: %w", r.ID, r.Detector, err)
		}
		compiled = append(compiled, compiledRule{
			id:         r.ID,
			detector:   r.Detector,
			category:   r.Category,
			level:      r.Level,
			confidence: r.Confidence,
			re:         re,
			threatType: bundleCategoryToThreatType(r.Category),
		})
	}
	stats.Runnable = len(compiled)

	// A corpus that contributes NO runnable rule is an empty corpus, not a
	// working one. Accepting it produced a non-nil BundleCheck with no rules,
	// which made the scan gate's bundlePresent (and therefore coverageOK) true
	// while zero signatures were actually being matched — a trust_mode:scan
	// server could then be auto-approved on a rug-pulled description with the
	// scanner effectively switched off. Fail the load instead, so the fail-closed
	// fallback in ConfigureBundle keeps the last-known-good corpus live and the
	// reason reaches BundleInfo.LoadError (FR-005/FR-014).
	if stats.Runnable == 0 {
		return nil, bundleLoadStats{}, fmt.Errorf(
			"scanner bundle: no runnable rules (%d rules declared, %d not runnable offline, %d bundle-declared skipped)",
			len(b.Rules), stats.Skipped, stats.Declared)
	}

	if err := validateSignatures(b); err != nil {
		return nil, bundleLoadStats{}, err
	}

	return &BundleCheck{rules: compiled}, stats, nil
}

// checkBundleVersion enforces the contract §4 version-compat rule: the loader
// runs a bundle only when its major.minor matches this build's supported
// major.minor. A differing major/minor is refused (fail-closed); a differing
// PATCH is accepted.
func checkBundleVersion(version string) error {
	if version == "" {
		return fmt.Errorf("scanner bundle: missing bundle_version")
	}
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return fmt.Errorf("scanner bundle: malformed bundle_version %q", version)
	}
	majorMinor := parts[0] + "." + parts[1]
	if majorMinor != supportedBundleMajorMinor {
		return fmt.Errorf("scanner bundle: unsupported bundle_version %q (this build supports %s.x)", version, supportedBundleMajorMinor)
	}
	return nil
}
