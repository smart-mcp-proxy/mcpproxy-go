package detect

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Severity levels — string values mirror internal/security/scanner so a Finding
// maps onto scanner.ScanFinding without translation (the scanner wiring copies
// these strings verbatim). detect cannot import scanner (import cycle), so the
// vocabulary is mirrored here, not aliased.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	SeverityInfo     = "info"
)

// Threat levels — user-facing severity, mirrors scanner.ThreatLevel*.
const (
	ThreatLevelDangerous = "dangerous" // any hard signal → auto-quarantine
	ThreatLevelWarning   = "warning"   // soft-only → review
	ThreatLevelInfo      = "info"
)

// Threat types — the report vocabulary, mirrors scanner.Threat* plus the
// exfiltration category from the Spec-076 data model.
const (
	ThreatToolPoisoning   = "tool_poisoning"
	ThreatPromptInjection = "prompt_injection"
	ThreatRugPull         = "rug_pull"
	ThreatExfiltration    = "exfiltration"
	ThreatMaliciousCode   = "malicious_code"
	ThreatUncategorized   = "uncategorized"
)

// criticalConfidence is the hard-signal confidence at/above which a dangerous
// finding is rated critical rather than high. Escalating checks (≥3 unicode
// classes, decoded shell payloads) emit near-1.0 confidence.
const criticalConfidence = 0.9

// Finding is the per-tool aggregation output. It is self-contained (no scanner
// import) and converts 1:1 to scanner.ScanFinding in the scanner wiring (T012);
// the additive Confidence/Signals fields already exist on ScanFinding (T004).
type Finding struct {
	RuleID      string
	Scanner     string
	ThreatType  string
	ThreatLevel string
	Severity    string
	Category    string
	Title       string
	Description string
	Location    string
	Evidence    string
	Confidence  float64
	Signals     []string
	// Spans is the UNION of every contributing signal's spans (deduped, sorted,
	// capped), not just the primary's. See unionSpans.
	Spans []Span
}

// aggregate combines every signal emitted for one tool into a single Finding,
// applying the Spec-076 tier and severity semantics (FR-005, FR-006, FR-010).
// It returns ok=false when there are no signals. It is deterministic: output
// depends only on the signal slice order.
func aggregate(tool ToolView, signals []Signal, scannerID string) (Finding, bool) {
	if len(signals) == 0 {
		return Finding{}, false
	}

	// Distinct CheckIDs in first-seen order, plus combined confidence and the
	// primary (highest-tier, first-seen) signal.
	seen := make(map[string]struct{}, len(signals))
	var ids []string
	var confSum float64
	var primary Signal
	haveHard := false
	maxHardConf := 0.0
	distinctSoft := make(map[string]struct{})

	for i, s := range signals {
		confSum += ClampConfidence(s.Confidence)
		if _, dup := seen[s.CheckID]; !dup {
			seen[s.CheckID] = struct{}{}
			ids = append(ids, s.CheckID)
		}
		switch s.Tier {
		case TierHard:
			if !haveHard {
				primary = s // first hard signal wins as primary
				haveHard = true
			}
			if c := ClampConfidence(s.Confidence); c > maxHardConf {
				maxHardConf = c
			}
		case TierSoft:
			distinctSoft[s.CheckID] = struct{}{}
		}
		if i == 0 && !haveHard {
			primary = s // fall back to first signal until a hard one appears
		}
	}
	if !haveHard {
		primary = signals[0]
	}

	f := Finding{
		RuleID:      "detect." + primary.CheckID,
		Scanner:     scannerID,
		ThreatType:  primary.ThreatType,
		Category:    primary.ThreatType,
		Location:    fmt.Sprintf("%s:%s", tool.Server, tool.Name),
		Title:       findingTitle(primary, tool),
		Description: primary.Detail,
		Evidence:    maskSecretsIn(primary.Evidence, signals),
		Confidence:  ClampConfidence(confSum),
		Signals:     ids,
		Spans:       unionSpans(signals),
	}

	if haveHard {
		f.ThreatLevel = ThreatLevelDangerous
		if maxHardConf >= criticalConfidence {
			f.Severity = SeverityCritical
		} else {
			f.Severity = SeverityHigh
		}
	} else {
		f.ThreatLevel = ThreatLevelWarning
		f.Severity = softSeverity(len(distinctSoft))
	}
	return f, true
}

// maskSecretsIn masks every credential any check reported (Signal.Secrets) in
// evidence, whichever check wrote it (#2202). A credential cut by the evidence
// cap is masked from its start.
func maskSecretsIn(evidence string, signals []Signal) string {
	var secrets []string
	for _, s := range signals {
		for _, v := range s.Secrets {
			secrets = append(secrets, v)
			// Evidence is escaped (CapEvidence), so a credential holding a
			// control or format character reads differently there.
			if esc := escapeEvidence(v); esc != v {
				secrets = append(secrets, esc)
			}
		}
	}
	if len(secrets) == 0 || evidence == "" {
		return evidence
	}
	body, capped := strings.CutSuffix(evidence, "…")
	ranges := SecretRanges(body, secrets)
	if capped {
		if n := cutSecretTail(body, secrets); n > 0 {
			ranges = mergeRanges(append(ranges, [2]int{len(body) - n, len(body)}))
		}
	}
	var b strings.Builder
	last := 0
	for _, r := range ranges {
		b.WriteString(body[last:r[0]])
		b.WriteString(MaskSpanSnippet(body[r[0]:r[1]]))
		last = r[1]
	}
	b.WriteString(body[last:])
	if capped {
		b.WriteString("…")
	}
	return b.String()
}

// cutSecretTail returns how many bytes at the end of body are the start of a
// credential the evidence cap cut: the longest such start, when it shows more
// than a mask would.
func cutSecretTail(body string, secrets []string) int {
	best := 0
	for _, v := range secrets {
		for n := min(len(v)-1, len(body)); n > max(best, maskVisibleRunes); n-- {
			if utf8.RuneStart(body[len(body)-n]) && asciiEqualFold(body[len(body)-n:], v[:n]) {
				best = n
				break
			}
		}
	}
	return best
}

// SecretRanges returns the byte ranges of text that hold any of secrets,
// sorted, with overlapping ones merged. ASCII letter case is ignored: some
// evidence quotes the lower-cased text.
func SecretRanges(text string, secrets []string) [][2]int {
	byFirst := map[byte][]string{}
	for _, v := range secrets {
		if v != "" {
			byFirst[asciiLower(v[0])] = append(byFirst[asciiLower(v[0])], v)
		}
	}
	var out [][2]int
	for i := 0; i < len(text) && len(byFirst) > 0; i++ {
		end := 0
		for _, v := range byFirst[asciiLower(text[i])] {
			if i+len(v) <= len(text) && i+len(v) > end && asciiEqualFold(text[i:i+len(v)], v) {
				end = i + len(v)
			}
		}
		if end > 0 {
			out = append(out, [2]int{i, end})
		}
	}
	return mergeRanges(out)
}

// mergeRanges joins overlapping ranges; in is sorted by start except for a
// range appended last.
func mergeRanges(in [][2]int) [][2]int {
	sort.SliceStable(in, func(i, j int) bool { return in[i][0] < in[j][0] })
	out := in[:0]
	for _, r := range in {
		if n := len(out); n > 0 && r[0] < out[n-1][1] {
			out[n-1][1] = max(out[n-1][1], r[1])
			continue
		}
		out = append(out, r)
	}
	return out
}

func asciiLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// asciiEqualFold compares two strings of equal length, ignoring ASCII case.
func asciiEqualFold(a, b string) bool {
	for i := 0; i < len(a); i++ {
		if asciiLower(a[i]) != asciiLower(b[i]) {
			return false
		}
	}
	return true
}

// dropSpansOverlappingMasks removes every unmasked span that overlaps a masked
// one on the same string. A masked span locates a credential; an unmasked span
// from another check over the same characters would carry the credential in
// its snippet, the one thing a masked span exists to keep out of the payload.
// The mask wins and still marks the place (#2197, Sol r1 A3).
func dropSpansOverlappingMasks(spans []Span) []Span {
	var masks []Span
	for _, sp := range spans {
		if sp.Masked {
			masks = append(masks, sp)
		}
	}
	if len(masks) == 0 {
		return spans
	}
	out := spans[:0]
	for _, sp := range spans {
		keep := true
		if !sp.Masked {
			for _, m := range masks {
				if m.Field == sp.Field && m.Path == sp.Path && sp.Start < m.End && m.Start < sp.End {
					keep = false
					break
				}
			}
		}
		if keep {
			out = append(out, sp)
		}
	}
	return out
}

// unionSpans collects the highlight spans from EVERY signal, not just the
// primary one. aggregate emits exactly one Finding per tool and takes
// Evidence/Description from the primary alone; primary-wins is tolerable for
// prose and fatal for highlighting, because a description tripping both
// tpa.bundle and shadowing.cross_server would mark one rule's words and
// silently swallow the other's.
//
// Structurally impossible spans are dropped here rather than forwarded. Today
// every span in the tree comes from DescriptionSpan, which already refuses to
// build one; this is the backstop at the one seam every span crosses on its way
// into JSON, because Span is exported and checks live in a sibling package where
// a hand-built literal would otherwise reach the frontend unchecked. It can only
// judge structure — the field name and the range's own shape — since the tool
// text is not available here. See Span.valid.
//
// Duplicates are keyed on (Field, Path, Start, End, CheckID) — deliberately NOT on
// Tier/Snippet — and the FIRST occurrence keeps its metadata, so which
// duplicate survives does not depend on signal ordering. The result is then
// sorted on that same key so output is byte-identical for any input ordering
// (the baseline-determinism tests compare whole reports with DeepEqual), and
// capped at MaxSpansPerFinding AFTER the sort, which keeps the earliest matches
// in the text rather than an arbitrary slice of the signal order.
func unionSpans(signals []Signal) []Span {
	type spanKey struct {
		field   SpanField
		path    string
		start   int
		end     int
		checkID string
	}
	var out []Span
	seen := make(map[spanKey]struct{})
	for _, s := range signals {
		for _, sp := range s.Spans {
			if !sp.valid() {
				continue
			}
			k := spanKey{field: sp.Field, path: sp.Path, start: sp.Start, end: sp.End, checkID: sp.CheckID}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, sp)
		}
	}
	out = dropSpansOverlappingMasks(out)
	if len(out) == 0 {
		return nil // absent key in JSON, never an empty array
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Field != b.Field {
			return a.Field < b.Field
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		if a.End != b.End {
			return a.End < b.End
		}
		return a.CheckID < b.CheckID
	})
	if len(out) > MaxSpansPerFinding {
		out = out[:MaxSpansPerFinding]
	}
	return out
}

// softSeverity maps the count of distinct soft CheckIDs to a severity:
// 1→low, 2→medium, 3+→high.
func softSeverity(distinct int) string {
	switch {
	case distinct >= 3:
		return SeverityHigh
	case distinct == 2:
		return SeverityMedium
	default:
		return SeverityLow
	}
}

func findingTitle(primary Signal, tool ToolView) string {
	name := tool.Name
	if name == "" {
		name = "tool"
	}
	return fmt.Sprintf("%s flagged on %s", primary.CheckID, name)
}
