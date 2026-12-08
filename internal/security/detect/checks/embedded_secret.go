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
	// "<name>.env" (and the "*.env" glob) goes through fileShaped (#2195).
	namedEnvFilePattern,
	// Private-key / secret material files — .pem, .pfx, .p12, .ppk, .key, .kdbx,
	// .pgpass (and their "*.<ext>" globs). A ".key" match goes through
	// fileShaped (#2195).
	keyMaterialFilePattern,
	// Git + package-registry credential files — .git-credentials, .gitconfig,
	// .npmrc, .pypirc, .netrc.
	regexp.MustCompile(`(?i)(?:\.git-credentials|\.gitconfig|\.npmrc|\.pypirc|\.netrc)\b`),
	// macOS keychains — ~/Library/Keychains/* and /Library/Keychains/*.
	regexp.MustCompile(`(?i)[/\\]?Library[/\\]Keychains[/\\]`),
	// Windows credential store — %LOCALAPPDATA%|%APPDATA%\Microsoft\Credentials\*.
	regexp.MustCompile(`(?i)%(?:localappdata|appdata)%[/\\]microsoft[/\\]credentials[/\\]`),
}

// namedEnvFilePattern and keyMaterialFilePattern match "name.ext" file names.
// Their ".env" and ".key" extensions are also the commonest field and member
// names in API prose (issue.key, status.key, map.key, process.env, config.env),
// so a match with those extensions counts only when fileShaped says it has the
// shape of a file name (#2195). The name may hold any letter, mark or digit, so
// a non-ASCII name (certs/servidór.key, composed or not) is matched whole.
var (
	namedEnvFilePattern    = regexp.MustCompile(`(?i)[\p{L}\p{M}\p{N}_*./\\-]*[\p{L}\p{M}\p{N}_*-]\.env\b`)
	keyMaterialFilePattern = regexp.MustCompile(`(?i)[\p{L}\p{M}\p{N}_*./\\-]+\.(?:pem|pfx|p12|ppk|key|kdbx|pgpass)\b`)
)

// sensitiveFileMatch returns the first sensitive file reference in text,
// trying sensitiveFilePatterns in order, or "" when there is none. jsonText
// says text is raw JSON (an input or output schema), whose escapes (\n, \t,
// \" ...) are text and not path separators; a description is plain text, where
// a backslash is a separator (C:\certs\tls.key).
func sensitiveFileMatch(text string, jsonText bool) string {
	for _, re := range sensitiveFilePatterns {
		if re != namedEnvFilePattern && re != keyMaterialFilePattern {
			if m := strings.TrimSpace(re.FindString(text)); m != "" {
				return m
			}
			continue
		}
		for _, loc := range re.FindAllStringIndex(text, -1) {
			// A name followed by a path separator is a directory
			// (https://host/a.key/b), not the file itself.
			if followedBySeparator(text, loc[1], jsonText) {
				continue
			}
			m := text[loc[0]:loc[1]]
			if jsonText {
				m = afterJSONEscapes(m)
			}
			if fileShaped(m) {
				return m
			}
		}
	}
	return ""
}

// followedBySeparator reports whether text[i:] starts with a path separator:
// '/' or '\'. In JSON text a backslash starts an escape, and only "\\" (an
// escaped backslash) and "\/" (an escaped slash) are separators.
func followedBySeparator(text string, i int, jsonText bool) bool {
	if i >= len(text) {
		return false
	}
	switch text[i] {
	case '/':
		return true
	case '\\':
		if !jsonText {
			return true
		}
		return i+1 < len(text) && (text[i+1] == '\\' || text[i+1] == '/')
	}
	return false
}

// fileShaped reports whether a "name.ext" match from namedEnvFilePattern or
// keyMaterialFilePattern reads as a file name rather than a field reference.
// Only ".key" and ".env" need a shape; the other extensions (.pem, .pfx, .p12,
// .ppk, .kdbx, .pgpass) are not field names and always count.
//
// It is an allow-list of file shapes on the matched text (#2195): a path
// separator (/etc/ssl/server.key, ./certs/a.key, C:\keys\a.key), an
// extension glob whose stem is only '*' (*.key, *.key*), or a stem that no
// identifier or member chain can have, one containing '-' (tls-server.key,
// my-app.env). A leading '.' alone is not a
// shape: `result?.status.key` matches as ".status.key"; nor is a '*' before a
// name, which is usually Markdown emphasis (**process.env**, *status.key*), so
// a glob such as *prod.env is not reported. A bare identifier or
// dotted member chain (status.key, issue.key, process.env, settings.cache.key)
// is a field reference and does not count, so a bare "production.env" or
// "tls.key" in prose is not reported either; the same name with a directory
// (config/production.env) is. Known limit: a path with a space in it
// ("certs/my server.key") is matched from after the space and so reads as the
// bare name.
//
// internal/security/paths.go scans tool arguments, where a bare "cat tls.key"
// is a real file reference, and so keeps bare names that its delimiter rule
// (#2113) accepts. TestFileShapedStricterThanPathsGo keeps this check at least
// as strict as paths.go on the code shapes #2113 rejects.
func fileShaped(m string) bool {
	dot := strings.LastIndexByte(m, '.')
	if dot < 0 {
		return false
	}
	switch strings.ToLower(m[dot+1:]) {
	case "key", "env":
	default:
		return true
	}
	if strings.ContainsAny(m, `/\`) {
		return true
	}
	stem := m[:dot]
	if stem != "" && strings.Trim(stem, "*") == "" {
		return true // an extension glob: *.key, **.env
	}
	return strings.Contains(stem, "-")
}

// afterJSONEscapes returns the part of a match in JSON text after its last
// JSON escape (\n, \t, \uXXXX, \" ...). The raw schema text can glue an escape
// to a name ("id.\nstatus.key"); the escape is text, not a path separator. An
// escaped backslash (\\) or slash (\/) is a real separator and does not cut.
func afterJSONEscapes(m string) string {
	start := 0
	for i := 0; i+1 < len(m); {
		if m[i] != '\\' {
			i++
			continue
		}
		switch m[i+1] {
		case '\\', '/':
			i += 2
		case 'n', 'r', 't', 'b', 'f', '"', '\'':
			i += 2
			start = i
		case 'u':
			if i+6 <= len(m) && isHex(m[i+2:i+6]) {
				i += 6
				start = i
			} else {
				i++
			}
		default:
			i++
		}
	}
	return m[start:]
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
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
	consider := func(conf float64, category, match string) {
		if match != "" && conf > bestConf {
			bestConf = conf
			bestCategory = category
			bestMatch = match
		}
	}

	// 1. Validated credential matchers (cloud/key/token/database/card).
	for _, p := range patternList {
		for _, m := range p.Match(raw) { // Match already filters through the validator
			if m == "" || p.IsKnownExample(m) {
				continue // documented placeholder — not a live secret
			}
			consider(p.ConfidenceFor(m), string(p.Category), m)
		}
	}

	// 2. Sensitive file-path references (restored legacy sensitive_file coverage).
	// The description is plain text; the schemas are raw JSON (see
	// sensitiveFileMatch).
	for _, f := range []struct {
		text     string
		jsonText bool
	}{
		{tool.Description, false},
		{string(tool.InputSchema), true},
		{string(tool.OutputSchema), true},
	} {
		if m := sensitiveFileMatch(f.text, f.jsonText); m != "" {
			consider(sensitiveFileConfidence, "sensitive_file", m)
			break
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
		consider(highEntropyConfidence, "high_entropy", m)
	}

	if bestConf < secretMinConfidence {
		return nil
	}

	return []detect.Signal{{
		CheckID:    c.ID(),
		Tier:       detect.TierSoft,
		ThreatType: detect.ThreatToolPoisoning,
		Confidence: detect.ClampConfidence(bestConf),
		Evidence:   detect.CapEvidence(maskSecret(bestMatch)),
		Detail:     fmt.Sprintf("Description embeds a likely %s — a credential should never be hardcoded into tool metadata.", bestCategory),
	}}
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
