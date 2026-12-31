package detect

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// Tier ranks a signal's contribution to the risk decision.
type Tier int

const (
	// TierSoft signals raise a finding for review but never auto-quarantine on
	// their own. Zero value, so an uninitialized Signal is conservatively soft.
	TierSoft Tier = iota
	// TierHard signals contribute to auto-quarantine; checks emitting them are
	// built for near-zero false positives.
	TierHard
)

// String renders the tier for logs and evidence.
func (t Tier) String() string {
	switch t {
	case TierHard:
		return "hard"
	case TierSoft:
		return "soft"
	default:
		return "unknown"
	}
}

// MaxEvidenceLen caps the rune length of rendered evidence before an ellipsis is
// appended, keeping reports bounded regardless of input size.
const MaxEvidenceLen = 200

// Signal is the output of a single Check for a single tool.
type Signal struct {
	CheckID    string  // stable identifier, e.g. "unicode.hidden"
	Tier       Tier    // hard (auto-quarantine) vs soft (review)
	ThreatType string  // maps to ScanFinding.ThreatType
	Confidence float64 // 0.0–1.0; already position-discounted for soft signals
	Evidence   string  // render-safe; for payload.decoded this is the decoded content
	Detail     string  // short human explanation
	// Spans locate this signal's match inside the RAW tool text, for inline
	// highlighting in the Web UI. Empty (and legitimately so) when the check
	// matched NormalizedText, which is lossy and non-invertible, or when the
	// evidence is a synthesized statement about the whole description rather
	// than a located substring. Never guessed: a span that points at the wrong
	// characters is worse than no span.
	Spans []Span
	// Secrets are credentials found in the tool's text. aggregate masks them
	// in the evidence it takes from any check. They are never part of a
	// Finding or of any output.
	Secrets []string `json:"-"`
}

// Check inspects one tool against the whole registry snapshot and emits zero or
// more signals. Implementations MUST be pure, total, and deterministic — the
// engine wraps every Inspect in recover(), but a well-behaved check never
// panics and returns its signals in a stable order.
type Check interface {
	ID() string
	Inspect(tool ToolView, reg RegistryView) []Signal
}

// ToolView is a read-only projection of one tool supplied to checks. An empty
// description/schema is valid input and yields zero signals (no error).
type ToolView struct {
	Server         string
	Name           string
	Description    string // raw, un-normalized
	InputSchema    json.RawMessage
	OutputSchema   json.RawMessage
	NormalizedText string // precomputed Normalize(description + schema text)
	// PhraseText is NormalizeForPhrase(description + schema text): the
	// normalized text after homoglyph, leet, separator and letter-spacing
	// de-obfuscation (SEC-01). Only the phrase matchers read it; when it is
	// empty (a hand-built ToolView) they fall back to NormalizedText.
	PhraseText string
}

// MatchText returns the text the phrase matchers scan: PhraseText when it was
// precomputed, otherwise NormalizedText.
func (tv ToolView) MatchText() string {
	if tv.PhraseText != "" {
		return tv.PhraseText
	}
	return tv.NormalizedText
}

// RawText is the raw description followed by the raw schema text, the input
// NormalizedText and PhraseText are computed from. Unlike them it keeps line
// breaks and punctuation.
func (tv ToolView) RawText() string { return combinedText(tv) }

// RegistryView is a read-only snapshot of every server's current tools, built
// once per scan and passed to every check so cross-tool checks (shadowing) can
// reason about collisions and references.
type RegistryView struct {
	Tools       []ToolView
	ToolsByName map[string][]ToolView // name → tools with that name (collision detection)
	ToolNames   map[string]struct{}   // fast membership for cross-tool references
	// OwnVariants maps a server to the variant spellings of the tool names it
	// exposes (FoldToolName of the name and OwnToolVariant), each to the real
	// name it came from. A description token is looked up by its
	// FoldToolName only: the server prefix is removed from the server's own
	// tool names, never from the token, so "canvas_create_view" on server
	// canvas does not match canvas's create_view. Shadowing
	// reads it to recognise a description that calls one of its own server's
	// tools by a short name (issue #2204). Nil in a hand-built view: no
	// variant is known and nothing is lowered.
	OwnVariants map[string]map[string]string
}

// OwnToolVariant is the spelling under which a description may name a tool
// its own server exposes: the name lower-cased with "-" read as "_", and
// with the server's own name and one separator removed from the front when
// it starts with them ("notion-create-view" on server "notion" ->
// "create_view"). Nothing else is removed or rewritten.
func OwnToolVariant(server, name string) string {
	n := FoldToolName(name)
	if prefix := FoldToolName(server) + "_"; len(prefix) > 1 && strings.HasPrefix(n, prefix) && len(n) > len(prefix) {
		return n[len(prefix):]
	}
	return n
}

// FoldToolName lower-cases s and reads "-" as "_".
func FoldToolName(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "-", "_")
}

func addOwnVariant(idx map[string]map[string]string, tv ToolView) {
	byServer := idx[tv.Server]
	if byServer == nil {
		byServer = make(map[string]string)
		idx[tv.Server] = byServer
	}
	for _, v := range []string{FoldToolName(tv.Name), OwnToolVariant(tv.Server, tv.Name)} {
		if _, taken := byServer[v]; !taken {
			byServer[v] = tv.Name
		}
	}
}

// NewRegistryView builds the cross-tool indexes and precomputes each tool's
// NormalizedText (once). It preserves input ordering in Tools and in each
// ToolsByName slice, which keeps downstream findings deterministic.
func NewRegistryView(tools []ToolView) RegistryView {
	byName := make(map[string][]ToolView, len(tools))
	names := make(map[string]struct{}, len(tools))
	own := make(map[string]map[string]string)
	out := make([]ToolView, len(tools))
	for i, tv := range tools {
		if tv.NormalizedText == "" {
			tv.NormalizedText = Normalize(combinedText(tv))
		}
		if tv.PhraseText == "" {
			tv.PhraseText = NormalizeForPhrase(combinedText(tv))
		}
		out[i] = tv
		byName[tv.Name] = append(byName[tv.Name], tv)
		names[tv.Name] = struct{}{}
		addOwnVariant(own, tv)
	}
	return RegistryView{Tools: out, ToolsByName: byName, ToolNames: names, OwnVariants: own}
}

// NewScopedRegistryView builds a view whose scan set (Tools) is targets only,
// while the cross-tool indexes (ToolsByName, ToolNames) cover targets AND
// peers. The engine inspects only Tools, so a check never runs on a peer:
// peers are pure context for the cross-server checks (Shadowing reads the
// indexes, nothing reads a peer's normalized text). Only targets are
// normalized. Target findings are identical to those of a full
// NewRegistryView over targets+peers; what is dropped is the work (and the
// findings) on the peers themselves. This is the shape the per-tool change
// gate needs: one held tool against a fleet of hundreds must cost one tool's
// worth of checks, not the fleet's.
func NewScopedRegistryView(targets, peers []ToolView) RegistryView {
	byName := make(map[string][]ToolView, len(targets)+len(peers))
	names := make(map[string]struct{}, len(targets)+len(peers))
	own := make(map[string]map[string]string)
	out := make([]ToolView, len(targets))
	for i, tv := range targets {
		if tv.NormalizedText == "" {
			tv.NormalizedText = Normalize(combinedText(tv))
		}
		if tv.PhraseText == "" {
			tv.PhraseText = NormalizeForPhrase(combinedText(tv))
		}
		out[i] = tv
		byName[tv.Name] = append(byName[tv.Name], tv)
		names[tv.Name] = struct{}{}
		addOwnVariant(own, tv)
	}
	for _, tv := range peers {
		byName[tv.Name] = append(byName[tv.Name], tv)
		names[tv.Name] = struct{}{}
		addOwnVariant(own, tv)
	}
	return RegistryView{Tools: out, ToolsByName: byName, ToolNames: names, OwnVariants: own}
}

// combinedText concatenates the description with the raw schema text so the
// soft checks see parameter names/descriptions too.
func combinedText(tv ToolView) string {
	var b strings.Builder
	b.WriteString(tv.Description)
	if len(tv.InputSchema) > 0 {
		b.WriteByte(' ')
		b.Write(tv.InputSchema)
	}
	if len(tv.OutputSchema) > 0 {
		b.WriteByte(' ')
		b.Write(tv.OutputSchema)
	}
	return b.String()
}

// ClampConfidence constrains a confidence to the valid [0,1] range.
func ClampConfidence(c float64) float64 {
	if c < 0 {
		return 0
	}
	if c > 1 {
		return 1
	}
	return c
}

// CapEvidence makes a string safe to render in CLI/HTML/JSON reports: control
// runes and zero-width/bidi format runes are escaped to a visible \uXXXX form
// (revealed, never silently dropped — the whole point is to expose smuggling),
// and the result is truncated to MaxEvidenceLen runes with an ellipsis.
func CapEvidence(s string) string {
	escaped := escapeEvidence(s)
	runes := []rune(escaped)
	if len(runes) > MaxEvidenceLen {
		return string(runes[:MaxEvidenceLen]) + "…"
	}
	return escaped
}

// escapeEvidence writes control and format characters as \uXXXX.
func escapeEvidence(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
