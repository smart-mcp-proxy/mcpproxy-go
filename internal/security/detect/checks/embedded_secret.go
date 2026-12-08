package checks

import (
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/patterns"
)

// EmbeddedSecret is a SOFT check (FR-009, US2) that flags a live credential
// hardcoded into a tool's description or schema — an AWS key, a private key, a
// database password, a Luhn-valid card, etc. It wraps the shared
// internal/security/patterns matchers and carries each match's per-match
// confidence (Spec 076 T015): a validated card / live cloud key is high, a
// documented placeholder (AKIA…EXAMPLE) collapses to near-zero and is dropped.
//
// It also restores the two secret categories the deleted legacy
// security.NewDetector(nil) path covered but the pattern matchers do not
// (Spec 077): a sensitive file-path reference (~/.ssh/id_rsa, ~/.aws/credentials,
// .env, /etc/passwd, *.pem, …) and a high-entropy blob that looks like an opaque
// secret. Both stay self-contained and offline (stdlib regexp + math only), so
// the detect package keeps its no-network / no-filesystem guarantee.
//
// It scans RAW text (not the engine's normalized text): secrets are
// case-sensitive and exact, and normalization would lowercase prefixes (AKIA…)
// and fold the very bytes the matchers key on.
//
// Being soft, a hit raises a finding for review and never auto-quarantines —
// an embedded secret may be a careless example as easily as a planted one.
type EmbeddedSecret struct{}

// ID implements detect.Check.
func (*EmbeddedSecret) ID() string { return "secret.embedded" }

// secretMinConfidence drops below-floor matches (documented examples collapse to
// patterns.confidenceExample). Keeps placeholders from being flagged (FR-012).
const secretMinConfidence = 0.3

// sensitiveFileConfidence / highEntropyConfidence are the fixed confidences for
// the two restored categories. Both clear secretMinConfidence but sit below the
// validated-credential matches, so a real key still wins the single-signal slot.
const (
	sensitiveFileConfidence = 0.5
	highEntropyConfidence   = 0.4
)

// entropyMinLen / entropyThreshold gate the high-entropy scan. The length floor
// (24, slightly above the legacy detector's 20) plus a 4.5-bit Shannon threshold
// keep ordinary identifiers and documented example keys (e.g. the 20-char
// AKIA…EXAMPLE) below the bar while still catching opaque 32/40-char secrets.
const (
	entropyMinLen    = 24
	entropyThreshold = 4.5
)

// builtinSecretPatterns is the fixed-order set of credential matchers reused
// from the sensitive-data detector. Order is deterministic so ties resolve
// stably.
func builtinSecretPatterns() []*patterns.Pattern {
	var all []*patterns.Pattern
	all = append(all, patterns.GetCloudPatterns()...)
	all = append(all, patterns.GetKeyPatterns()...)
	all = append(all, patterns.GetTokenPatterns()...)
	all = append(all, patterns.GetDatabasePatterns()...)
	all = append(all, patterns.GetCreditCardPatterns()...)
	return all
}

// sensitiveFilePatterns is the curated, fixed-order set of sensitive file-path
// references restored from the legacy sensitive_file detector. Matched
// case-insensitively against raw text; order is deterministic so ties resolve
// stably.
//
// SOURCE OF TRUTH: internal/security/paths.go GetFilePathPatterns() is the
// canonical sensitive-path list the deleted security.NewDetector(nil) path used.
// That list is glob-style (e.g. "*.pem", "~/.aws/credentials") for matching real
// filesystem paths in tool args/responses; here we need TEXT-scanning regexes for
// free-form descriptions/schemas, and detect must stay offline (it cannot import
// internal/security, which pulls in os). So the curated set below MIRRORS
// paths.go rather than importing it — keep the two in sync when either changes.
// Every category paths.go covers (SSH, AWS, GCP, Azure, Docker, kube, env,
// private keys, git/registry creds, macOS keychain, Windows credentials, Linux
// /etc) is represented here (Spec 077 US1, Codex round-5 finding #2).
var sensitiveFilePatterns = []*regexp.Regexp{
	// SSH private keys — ~/.ssh/id_rsa|dsa|ecdsa|ed25519, *_key (+ %USERPROFILE%).
	regexp.MustCompile(`(?i)(?:~|%userprofile%|/home/[^/\s]+|/root)?[/\\]?\.ssh[/\\](?:id_(?:rsa|dsa|ecdsa|ed25519)|[^/\\\s]*_key)`),
	// AWS credentials/config.
	regexp.MustCompile(`(?i)(?:~|%userprofile%|/home/[^/\s]+|/root)?[/\\]?\.aws[/\\](?:credentials|config)`),
	// GCP application-default/credentials.db + *service_account*.json.
	regexp.MustCompile(`(?i)\.config[/\\]gcloud[/\\](?:application_default_credentials\.json|credentials\.db)`),
	regexp.MustCompile(`(?i)[\w.\-]*service_account[\w.\-]*\.json\b`),
	// Azure access tokens / profile.
	regexp.MustCompile(`(?i)(?:~|%userprofile%|/home/[^/\s]+|/root)?[/\\]?\.azure[/\\](?:accesstokens|azureprofile)\.json`),
	// Docker config (registry auth tokens).
	regexp.MustCompile(`(?i)(?:~|%userprofile%|/home/[^/\s]+|/root)?[/\\]?\.docker[/\\]config\.json`),
	// Kubernetes config.
	regexp.MustCompile(`(?i)(?:~|/home/[^/\s]+|/root)?[/\\]?\.kube[/\\]config`),
	// Linux system credential files.
	regexp.MustCompile(`(?i)/etc/(?:passwd|shadow|sudoers)`),
	// dotenv files — ".env", ".env.<stage>", and "<name>.env".
	regexp.MustCompile(`(?i)(?:^|[\s"'` + "`" + `/\\])\.env(?:\.[a-z]+)?(?:$|[\s"'` + "`" + `])`),
	regexp.MustCompile(`(?i)\b[\w-]+\.env\b`),
	// Private-key / secret material files — .pem, .pfx, .p12, .ppk, .key, .kdbx, .pgpass.
	regexp.MustCompile(`(?i)[\w./\\-]+\.(?:pem|pfx|p12|ppk|key|kdbx|pgpass)\b`),
	// Git + package-registry credential files — .git-credentials, .gitconfig,
	// .npmrc, .pypirc, .netrc.
	regexp.MustCompile(`(?i)(?:\.git-credentials|\.gitconfig|\.npmrc|\.pypirc|\.netrc)\b`),
	// macOS keychains — ~/Library/Keychains/* and /Library/Keychains/*.
	regexp.MustCompile(`(?i)[/\\]?Library[/\\]Keychains[/\\]`),
	// Windows credential store — %LOCALAPPDATA%|%APPDATA%\Microsoft\Credentials\*.
	regexp.MustCompile(`(?i)%(?:localappdata|appdata)%[/\\]microsoft[/\\]credentials[/\\]`),
}

// entropyCandidate matches contiguous runs that could be an opaque secret token.
var entropyCandidate = regexp.MustCompile(`[A-Za-z0-9+/=_\-]{` + fmt.Sprint(entropyMinLen) + `,}`)

// Inspect implements detect.Check. It emits at most one signal per tool: the
// highest-confidence embedded secret found in the raw description + schema,
// across credential matchers, sensitive file paths, and high-entropy blobs.
func (c *EmbeddedSecret) Inspect(tool detect.ToolView, _ detect.RegistryView) []detect.Signal {
	var b strings.Builder
	b.WriteString(tool.Description)
	if len(tool.InputSchema) > 0 {
		b.WriteByte(' ')
		b.Write(tool.InputSchema)
	}
	if len(tool.OutputSchema) > 0 {
		b.WriteByte(' ')
		b.Write(tool.OutputSchema)
	}
	raw := b.String()
	if raw == "" {
		return nil
	}

	patternList := builtinSecretPatterns()

	bestConf := 0.0
	bestCategory := ""
	bestMatch := ""
	var bestRe *regexp.Regexp // the sensitive-file regex that won, if one did
	consider := func(conf float64, category, match string, re *regexp.Regexp) {
		if match != "" && conf > bestConf {
			bestConf = conf
			bestCategory = category
			bestMatch = match
			bestRe = re
		}
	}

	// 1. Validated credential matchers (cloud/key/token/database/card).
	for _, p := range patternList {
		for _, m := range p.Match(raw) { // Match already filters through the validator
			if m == "" || p.IsKnownExample(m) {
				continue // documented placeholder — not a live secret
			}
			consider(p.ConfidenceFor(m), string(p.Category), m, nil)
		}
	}

	// 2. Sensitive file-path references (restored legacy sensitive_file coverage).
	for _, re := range sensitiveFilePatterns {
		if m := strings.TrimSpace(re.FindString(raw)); m != "" {
			consider(sensitiveFileConfidence, sensitiveFileCategory, m, re)
		}
	}

	// 3. High-entropy blobs (restored legacy high_entropy coverage). Skip any
	// candidate a credential matcher already recognises as a documented example,
	// so placeholders never re-enter through the entropy path.
	for _, m := range entropyCandidate.FindAllString(raw, -1) {
		if shannonEntropy(m) < entropyThreshold || isKnownExampleAny(patternList, m) {
			continue
		}
		// A readable multi-segment path is not an opaque token (#1845).
		if readablePath(m) {
			continue
		}
		consider(highEntropyConfidence, "high_entropy", m, nil)
	}

	if bestConf < secretMinConfidence {
		return nil
	}

	// The verdict above is decided over the whole text, exactly as before; the
	// field lookup below only says WHERE the winning match is (#2197).
	masked := secretCategoryMasked(bestCategory)
	where := "Description"
	evidence := bestMatch
	var spans []detect.Span
	if f, start, end, ok := locateSecret(tool, bestMatch, bestRe); ok {
		if f.Field != detect.SpanFieldDescription {
			where = "Field " + f.Path
		}
		evidence = f.Text[start:end]
		if masked {
			spans = detect.MaskedFieldSpan(c.ID(), detect.TierSoft, tool, f, start, end)
		} else {
			spans = detect.FieldSpan(c.ID(), detect.TierSoft, tool, f, start, end)
		}
	}
	if masked {
		evidence = maskSecret(evidence)
	}

	return []detect.Signal{{
		CheckID:    c.ID(),
		Tier:       detect.TierSoft,
		ThreatType: detect.ThreatToolPoisoning,
		Confidence: detect.ClampConfidence(bestConf),
		Evidence:   detect.CapEvidence(evidence),
		Detail:     fmt.Sprintf("%s embeds a likely %s — a credential should never be hardcoded into tool metadata.", where, bestCategory),
		Spans:      spans,
	}}
}

// sensitiveFileCategory names the file-reference category. A sensitive FILE
// NAME (~/.ssh/id_rsa, status.key) is not itself a secret, so it is the one
// category shown verbatim.
const sensitiveFileCategory = "sensitive_file"

// secretCategoryMasked reports whether a match of this category must be masked
// wherever it is shown. It is an allow-list of the categories that are NOT
// secrets: every credential category, high_entropy and any category added
// later are masked (#2197).
func secretCategoryMasked(category string) bool {
	return category != sensitiveFileCategory
}

// matchTrimCutset is what a sensitive-file match may carry around the file
// name: the dotenv rule consumes its delimiter, and over raw schema JSON that
// delimiter can be the token's own quote.
const matchTrimCutset = " \t\r\n\"'`"

// locateSecret finds the field holding the winning match and its byte range in
// that field's text, in FieldStrings order. A sensitive-file match is found by
// re-running its regex on each field, so the range is the match itself and not
// another occurrence of the same characters; any other match is found by its
// text. ok=false when no single field holds it (it straddled JSON structure or
// sat in an object key): the finding then names no field.
func locateSecret(tool detect.ToolView, match string, re *regexp.Regexp) (detect.Field, int, int, bool) {
	fields, _ := detect.FieldStrings(tool)
	for _, f := range fields {
		if re != nil {
			loc := re.FindStringIndex(f.Text)
			if loc == nil {
				continue
			}
			start, end := loc[0], loc[1]
			for start < end && strings.ContainsRune(matchTrimCutset, rune(f.Text[start])) {
				start++
			}
			for end > start && strings.ContainsRune(matchTrimCutset, rune(f.Text[end-1])) {
				end--
			}
			if start < end {
				return f, start, end, true
			}
			continue
		}
		if i := strings.Index(f.Text, match); i >= 0 {
			return f, i, i + len(match), true
		}
	}
	return detect.Field{}, 0, 0, false
}

// readablePath reports whether a slash-containing entropy candidate is a
// readable path rather than an opaque token: at least three non-empty segments,
// none of which is itself an opaque run (>=16 chars at or above the entropy
// threshold), and every one all digits or made of word-shaped parts (lowercase,
// Capitalized or UPPERCASE letters joined by + - _). A base64 blob has mixed-case
// alphanumeric segments, so it never qualifies.
func readablePath(s string) bool {
	if !strings.Contains(s, "/") {
		return false
	}
	var segs []string
	for _, seg := range strings.Split(s, "/") {
		if seg != "" {
			segs = append(segs, seg)
		}
	}
	if len(segs) < 3 {
		return false
	}
	for _, seg := range segs {
		if len(seg) >= 16 && shannonEntropy(seg) >= entropyThreshold {
			return false
		}
		if !readableSegment(seg) {
			return false
		}
	}
	return true
}

// readableSegment reports whether seg is all digits or a +/-/_-joined run of
// word-shaped parts (all lowercase, Capitalized, or all UPPERCASE letters).
func readableSegment(seg string) bool {
	if isAllDigits(seg) {
		return true
	}
	for _, part := range strings.FieldsFunc(seg, func(r rune) bool { return r == '+' || r == '-' || r == '_' }) {
		if isAllDigits(part) {
			continue
		}
		if !wordShaped(part) {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// wordShaped matches ^[a-z]+$, ^[A-Z][a-z]*$ or ^[A-Z]+$ (ASCII letters only).
func wordShaped(s string) bool {
	if s == "" {
		return false
	}
	lower, upper := 0, 0
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] >= 'a' && s[i] <= 'z':
			lower++
		case s[i] >= 'A' && s[i] <= 'Z':
			upper++
		default:
			return false
		}
	}
	return upper == 0 || lower == 0 || (upper == 1 && s[0] >= 'A' && s[0] <= 'Z')
}

// isKnownExampleAny reports whether any credential pattern recognises match as a
// documented example/placeholder.
func isKnownExampleAny(patternList []*patterns.Pattern, match string) bool {
	for _, p := range patternList {
		if p.IsKnownExample(match) {
			return true
		}
	}
	return false
}

// shannonEntropy returns the Shannon entropy (bits/byte) of s. Deterministic and
// offline — a self-contained copy so detect keeps its no-import guarantee.
func shannonEntropy(s string) float64 {
	if s == "" {
		return 0
	}
	var freq [256]float64
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	n := float64(len(s))
	entropy := 0.0
	for _, count := range freq {
		if count == 0 {
			continue
		}
		p := count / n
		entropy -= p * math.Log2(p)
	}
	return entropy
}

// maskSecret returns a render-safe, minimally-disclosing form of a matched
// secret: a short visible prefix followed by a fixed-length mask. The full
// secret is never echoed into a finding/report.
func maskSecret(s string) string {
	const prefix = 4
	r := []rune(s)
	if len(r) <= prefix {
		return strings.Repeat("*", len(r))
	}
	masked := len(r) - prefix
	if masked > 12 {
		masked = 12
	}
	return string(r[:prefix]) + strings.Repeat("*", masked)
}
