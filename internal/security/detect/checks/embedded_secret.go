package checks

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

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
	m, _, _ := sensitiveFileLoc(text, jsonText)
	return m
}

// sensitiveFileLoc is sensitiveFileMatch with the match's [start, end) byte
// offsets in text, so the per-field lookup (#2197) finds the same match the
// verdict chose.
func sensitiveFileLoc(text string, jsonText bool) (string, int, int) {
	for _, re := range sensitiveFilePatterns {
		if re != namedEnvFilePattern && re != keyMaterialFilePattern {
			loc := re.FindStringIndex(text)
			if loc == nil {
				continue
			}
			start, end := loc[0], loc[1]
			for start < end && strings.ContainsRune(matchTrimCutset, rune(text[start])) {
				start++
			}
			for end > start && strings.ContainsRune(matchTrimCutset, rune(text[end-1])) {
				end--
			}
			if start < end {
				return text[start:end], start, end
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
				return m, loc[1] - len(m), loc[1]
			}
		}
	}
	return "", 0, 0
}

// sensitiveFileFinder locates the sensitive-file match in one field's decoded
// (plain) text.
func sensitiveFileFinder(text string) (int, int, bool) {
	_, start, end := sensitiveFileLoc(text, false)
	return start, end, end > start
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
	// bestFind re-runs the WINNING matcher on one field's decoded text, so the
	// field lookup finds the same kind of match the verdict chose rather than
	// searching for the raw match string: a matcher run over raw schema JSON
	// can consume the token's closing quote and brace, which no decoded field
	// contains (Sol r1 A5).
	var bestFind func(text string) (int, int, bool)
	consider := func(conf float64, category, match string, find func(string) (int, int, bool)) {
		if match != "" && conf > bestConf {
			bestConf = conf
			bestCategory = category
			bestMatch = match
			bestFind = find
		}
	}

	// secretMatches are every credential and high-entropy match in the whole
	// text: a file name that repeats one of their values is masked too.
	var secretMatches []string

	// 1. Validated credential matchers (cloud/key/token/database/card).
	for _, p := range patternList {
		for _, m := range p.Match(raw) { // Match already filters through the validator
			if m == "" || p.IsKnownExample(m) {
				continue // documented placeholder — not a live secret
			}
			secretMatches = append(secretMatches, m)
			consider(p.ConfidenceFor(m), string(p.Category), m, patternFinder(p))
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
			consider(sensitiveFileConfidence, sensitiveFileCategory, m, sensitiveFileFinder)
			break
		}
	}

	// 3. High-entropy blobs (restored legacy high_entropy coverage). Skip any
	// candidate a credential matcher already recognises as a documented example,
	// so placeholders never re-enter through the entropy path.
	for _, m := range entropyCandidate.FindAllString(raw, -1) {
		if !isHighEntropySecret(patternList, m) {
			continue
		}
		secretMatches = append(secretMatches, m)
		consider(highEntropyConfidence, "high_entropy", m, entropyFinder(patternList))
	}

	if bestConf < secretMinConfidence {
		return nil
	}

	secrets := secretValues(patternList, tool, secretMatches)

	// The verdict above is decided over the whole text, exactly as before; the
	// field lookup below only says WHERE the winning match is (#2197).
	masked := secretCategoryMasked(bestCategory)
	where := "Tool metadata" // the match straddled JSON structure or sat in a key
	evidence := bestMatch
	var spans []detect.Span
	if f, start, end, ok := locateSecret(tool, bestFind); ok {
		evidence = f.Text[start:end]
		// A file name is shown verbatim only when it carries no credential
		// material itself: /etc/keys/<token>.key is a token (Sol r1 A1), also
		// when the token is recognised only by context elsewhere in the
		// metadata ("Bearer <token>", Sol r2 #1).
		if !masked && (containsSecretMaterial(patternList, evidence) || repeatsSecretValue(evidence, secretMatches)) {
			masked = true
		}
		// A credential that is also part of the field's PATH (a property named
		// after it) would leak through the path and the message; name no field
		// for it (Sol r1 A2).
		if pathLeaksSecret(patternList, secretMatches, f.Path, evidence, masked) || pathNamesSecret(patternList, secrets, f.Path) {
			where = "A schema field"
		} else {
			where = "Description"
			if f.Field != detect.SpanFieldDescription {
				where = "Field " + f.Path
			}
			if masked {
				spans = detect.MaskedFieldSpan(c.ID(), detect.TierSoft, tool, f, start, end)
			} else {
				spans = detect.FieldSpan(c.ID(), detect.TierSoft, tool, f, start, end)
			}
		}
	} else if !masked && (containsSecretMaterial(patternList, evidence) || repeatsSecretValue(evidence, secretMatches)) {
		masked = true
	}
	if masked {
		evidence = maskSecret(evidence)
	}
	spans = append(spans, c.otherSecretSpans(patternList, tool, secrets, spans)...)

	return []detect.Signal{{
		CheckID:    c.ID(),
		Tier:       detect.TierSoft,
		ThreatType: detect.ThreatToolPoisoning,
		Confidence: detect.ClampConfidence(bestConf),
		Evidence:   detect.CapEvidence(evidence),
		Detail:     fmt.Sprintf("%s embeds a likely %s — a credential should never be hardcoded into tool metadata.", where, bestCategory),
		Spans:      spans,
		Secrets:    secrets,
	}}
}

// connectionString matches a credential URL such as postgres://user:pass@host.
var connectionString = regexp.MustCompile(`^["'` + "`" + `\s]*[A-Za-z][A-Za-z0-9+.\-]*://`)

// minLabelledValue is the shortest value, in characters, of a labelled credential that is
// looked for on its own. A shorter one would mask ordinary words, and the four
// characters a mask shows could be all of it.
const minLabelledValue = 5

// secretValues lists every credential in the metadata: the
// matches in the raw text, those a matcher finds in one decoded field, and
// the value part of a labelled match ("Bearer <token>", "KEY=<value>"), which
// can appear elsewhere without its label.
func secretValues(patternList []*patterns.Pattern, tool detect.ToolView, rawMatches []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(m string) {
		if m = strings.Trim(m, matchTrimCutset); m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	addMatch := func(m string) {
		add(m)
		if connectionString.MatchString(m) {
			return // its parts are not the credential
		}
		if i := strings.IndexAny(m, "=: \t"); i >= 0 {
			if v := strings.Trim(strings.TrimLeft(m[i:], matchTrimCutset+"=:"), matchTrimCutset); utf8.RuneCountInString(v) >= minLabelledValue {
				add(v)
			}
		}
	}
	for _, m := range rawMatches {
		addMatch(m)
	}
	fields, _ := detect.FieldStrings(tool)
	for _, f := range fields {
		for _, p := range patternList {
			for _, m := range p.Match(f.Text) {
				if m != "" && !p.IsKnownExample(m) {
					addMatch(m)
				}
			}
		}
		for _, m := range entropyCandidate.FindAllString(f.Text, -1) {
			if isHighEntropySecret(patternList, m) {
				add(m)
			}
		}
	}
	return out
}

// otherSecretSpans marks every credential besides the one in have. A masked
// span keeps its characters out of every other check's snippet
// (detect.dropSpansOverlappingMasks), so each credential needs one (#2202).
func (c *EmbeddedSecret) otherSecretSpans(patternList []*patterns.Pattern, tool detect.ToolView, secrets []string, have []detect.Span) []detect.Span {
	var out []detect.Span
	fields, _ := detect.FieldStrings(tool)
	for _, f := range fields {
		text := f.Text
		if f.Field == detect.SpanFieldDescription {
			text = tool.Description // whole, not the walker's first 64 KiB
		}
		ranges := detect.SecretRanges(text, secrets)
		if len(ranges) == 0 || pathNamesSecret(patternList, secrets, f.Path) {
			continue
		}
		// Only the first MaxSpansPerFinding spans are shown. The rest become one
		// mask, so a text full of credentials costs no more to locate.
		if n := detect.MaxSpansPerFinding; len(ranges) > n {
			ranges = append(ranges[:n:n], [2]int{ranges[n][0], ranges[len(ranges)-1][1]})
		}
		for _, r := range ranges {
			for _, sp := range detect.MaskedFieldSpan(c.ID(), detect.TierSoft, tool, f, r[0], r[1]) {
				if !overlapsMasked(have, sp) {
					out = append(out, sp)
				}
			}
		}
	}
	return out
}

// pathNamesSecret is pathLeaksSecret for all secrets at once: it reads the
// path once instead of once per secret.
func pathNamesSecret(patternList []*patterns.Pattern, secrets []string, path string) bool {
	plain := strings.ReplaceAll(strings.ReplaceAll(path, "~1", "/"), "~0", "~")
	return len(detect.SecretRanges(plain, secrets)) > 0 || pathLeaksSecret(patternList, nil, path, "", false)
}

// overlapsMasked reports whether a masked span in have already covers sp.
func overlapsMasked(have []detect.Span, sp detect.Span) bool {
	for _, h := range have {
		if h.Masked && h.Field == sp.Field && h.Path == sp.Path && h.Start <= sp.Start && sp.End <= h.End {
			return true
		}
	}
	return false
}

// sensitiveFileCategory names the file-reference category. A sensitive FILE
// NAME (~/.ssh/id_rsa, /etc/ssl/server.key) is not itself a secret, so it is the one
// category shown verbatim — unless the name carries credential material.
const sensitiveFileCategory = "sensitive_file"

// secretCategoryMasked reports whether a match of this category must be masked
// wherever it is shown. It is an allow-list of the categories that are NOT
// secrets: every credential category, high_entropy and any category added
// later are masked (#2197).
func secretCategoryMasked(category string) bool {
	return category != sensitiveFileCategory
}

// isHighEntropySecret is the high-entropy rule: an opaque run at or above the
// entropy threshold that no credential matcher calls a documented example and
// that is not a readable multi-segment path (#1845).
func isHighEntropySecret(patternList []*patterns.Pattern, m string) bool {
	return shannonEntropy(m) >= entropyThreshold && !isKnownExampleAny(patternList, m) && !readablePath(m)
}

// containsSecretMaterial reports whether text holds anything the credential
// matchers or the high-entropy rule would report.
func containsSecretMaterial(patternList []*patterns.Pattern, text string) bool {
	for _, p := range patternList {
		for _, m := range p.Match(text) {
			if m != "" && !p.IsKnownExample(m) {
				return true
			}
		}
	}
	for _, m := range entropyCandidate.FindAllString(text, -1) {
		if isHighEntropySecret(patternList, m) {
			return true
		}
	}
	return false
}

// secretValueRun is a run of token characters inside a credential match.
// "=" splits runs, so a KEY=value assignment yields the bare value (Sol r4).
var secretValueRun = regexp.MustCompile(`[A-Za-z0-9+/_\-.]{8,}`)

// repeatsSecretValue reports whether text repeats the value of any credential
// or high-entropy match: every run of 8+ token characters inside a match. It
// over-masks (a label such as DB_PASSWORD counts too), which is the safe side.
func repeatsSecretValue(text string, secretMatches []string) bool {
	for _, m := range secretMatches {
		for _, v := range secretValueRun.FindAllString(m, -1) {
			if strings.Contains(text, v) {
				return true
			}
		}
	}
	return false
}

// pathLeaksSecret reports whether naming this field would publish a secret
// through its path: a masked match spelled in the path, or any path segment
// (decoded from RFC 6901) holding credential material or repeating the value
// of a credential found anywhere in the metadata — whatever category won, so
// a token used as a property name never rides along with a file-name finding.
// Segments are checked one by one: a long pointer of ordinary names is not a
// high-entropy run (Sol r3).
func pathLeaksSecret(patternList []*patterns.Pattern, secretMatches []string, path, evidence string, masked bool) bool {
	if masked && pathHolds(path, evidence) {
		return true
	}
	_, pointer, ok := strings.Cut(path, ":")
	if !ok {
		return false
	}
	for _, seg := range strings.Split(pointer, "/") {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		if seg == "" {
			continue
		}
		if containsSecretMaterial(patternList, seg) || repeatsSecretValue(seg, secretMatches) {
			return true
		}
	}
	return false
}

// pathHolds reports whether a field path spells s, either as decoded text or
// in its RFC 6901 escaped form ("/" → "~1", "~" → "~0").
func pathHolds(path, s string) bool {
	escaped := strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
	return strings.Contains(path, s) || strings.Contains(path, escaped)
}

// matchTrimCutset is what a sensitive-file match may carry around the file
// name: the dotenv rule consumes its delimiter.
const matchTrimCutset = " \t\r\n\"'`"

// patternFinder locates a credential matcher's first live (non-example) match
// in text.
func patternFinder(p *patterns.Pattern) func(string) (int, int, bool) {
	return func(text string) (int, int, bool) {
		for _, m := range p.Match(text) {
			if m == "" || p.IsKnownExample(m) {
				continue
			}
			if i := strings.Index(text, m); i >= 0 {
				return i, i + len(m), true
			}
		}
		return 0, 0, false
	}
}

// entropyFinder locates the first high-entropy secret run in text.
func entropyFinder(patternList []*patterns.Pattern) func(string) (int, int, bool) {
	return func(text string) (int, int, bool) {
		for _, loc := range entropyCandidate.FindAllStringIndex(text, -1) {
			if isHighEntropySecret(patternList, text[loc[0]:loc[1]]) {
				return loc[0], loc[1], true
			}
		}
		return 0, 0, false
	}
}

// locateSecret finds the first field, in FieldStrings order, where the winning
// matcher matches again, and the byte range of that match in the field's
// decoded text. ok=false when no single field holds such a match.
func locateSecret(tool detect.ToolView, find func(string) (int, int, bool)) (detect.Field, int, int, bool) {
	if find == nil {
		return detect.Field{}, 0, 0, false
	}
	fields, _ := detect.FieldStrings(tool)
	for _, f := range fields {
		if start, end, ok := find(f.Text); ok {
			return f, start, end, true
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
