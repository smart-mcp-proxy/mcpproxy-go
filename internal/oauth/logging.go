// Package oauth provides OAuth 2.1 authentication support for MCP servers.
// This file implements enhanced logging utilities with sensitive data redaction.
package oauth

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
)

// Mask MARKERS — the substrings this package's own mask renderings are built
// from. They exist as constants, and every renderer below is written in terms
// of them, because the fail-closed write-path net has to RECOGNISE what the
// read doors rendered: MaskMarkers in redactview.go is assembled from exactly
// these constants (plus security's), so a rendering cannot be added or changed
// without the net learning about it in the same edit.
//
// Issue #1148, round 7 finding 1: the marker list used to be hand-maintained
// beside the renderers and did not know about `***REDACTED***`, so an echoed
// RedactSensitiveData rendering was accepted on a write and persisted over the
// live credential.
const (
	// redactedMarker is what the REGEX scrubbers (RedactSensitiveData,
	// RedactURL, RedactHeaders) put in place of a matched secret.
	redactedMarker = "***REDACTED***"

	// bulletMarker opens every MaskValue / AuditMaskValue rendering.
	bulletMarker = "••••"
)

// Sensitive header names that should be redacted in logs.
var sensitiveHeaders = map[string]bool{
	"authorization":       true,
	"x-api-key":           true,
	"cookie":              true,
	"set-cookie":          true,
	"x-access-token":      true,
	"x-refresh-token":     true,
	"x-auth-token":        true,
	"proxy-authorization": true,
}

// sensitiveHeaderSegments catch credential-bearing custom header names that
// cannot be enumerated exhaustively (for example access_token or
// X-Client-Credential). Matching complete delimiter-separated segments avoids
// false positives such as X-Author-ID and X-Monkey-ID.
var sensitiveHeaderSegments = map[string]bool{
	"auth":          true,
	"authorization": true,
	"bearer":        true,
	"cookie":        true,
	"token":         true,
	"secret":        true,
	"key":           true,
	"apikey":        true,
	"password":      true,
	"passwd":        true,
	"credential":    true,
	"private":       true,
	"session":       true,
}

var headerNameSegmentPattern = regexp.MustCompile(`[a-z0-9]+`)

// headerNameCamelSegmentPattern splits a CamelCase header name on its case
// transitions. Issue #1146 (review round 3): the delimiter-based pass above
// only ever sees whole `-`/`_`-separated segments, so `X-AuthToken` collapsed
// to the single segment "authtoken", matched nothing, and a credential under a
// custom header name was recorded and logged in the clear. Splitting on case
// transitions as well recovers "Auth" and "Token" without reopening the
// substring false positives the segment rule exists to prevent: "Author" and
// "Monkey" are still single segments that equal no marker.
//
// Only mixed-case words are extracted here — an all-caps run like
// `X-CUSTOM-TOKEN` has no case transition to split on and is already covered by
// the delimiter pass.
var headerNameCamelSegmentPattern = regexp.MustCompile(`[A-Z][a-z0-9]*`)

// IsSensitiveHeaderName reports whether an HTTP header NAME looks like it
// carries a credential. Exported for callers that must decide masking from a
// name they hold apart from the value (the activity/audit redactor, issue
// #1146) so the rule stays defined in exactly one place.
func IsSensitiveHeaderName(name string) bool {
	return isSensitiveHeaderKey(name)
}

func isSensitiveHeaderKey(name string) bool {
	if sensitiveHeaders[strings.ToLower(name)] {
		return true
	}

	for _, segment := range headerNameSegmentPattern.FindAllString(strings.ToLower(name), -1) {
		if sensitiveHeaderSegments[segment] {
			return true
		}
	}

	for _, segment := range headerNameCamelSegmentPattern.FindAllString(name, -1) {
		if sensitiveHeaderSegments[strings.ToLower(segment)] {
			return true
		}
	}

	return false
}

// Sensitive parameter names in request bodies or URLs.
var sensitiveParams = []string{
	"access_token",
	"refresh_token",
	"client_secret",
	"code",
	"password",
	"token",
	"id_token",
	"assertion",
	// Issue #872: Azure-SAS-style URL credentials. sig/signature are not
	// caught by secretPattern (which keys off secret|password|token|key), so
	// list them explicitly here — this list feeds RedactSensitiveData/RedactURL
	// (the free-form last_error / health.detail scrubbers) as well as
	// sensitiveQueryParams below.
	"sig",
	"signature",
	// Issue #872 (Codex review round): AWS SigV4 credential param. The regex
	// scrubbers (RedactURL / RedactSensitiveData) match `<param>=` as a suffix,
	// so "signature" already covers X-Amz-Signature and "token" covers
	// authToken / X-Amz-Security-Token; "credential" closes the remaining
	// X-Amz-Credential gap in the free-form error/health.detail scrubbers.
	"credential",
}

// tokenPattern matches Bearer tokens and other sensitive token patterns. The
// value class is RFC 6750's b64token, so a standard-base64 token is not cut at
// its first '+' or '/'.
var tokenPattern = regexp.MustCompile(`(?i)(bearer\s+)[a-zA-Z0-9\-_\.~+/]+=*`)

// secretPattern matches common secret patterns.
var secretPattern = regexp.MustCompile(`(?i)(secret|password|token|key)["']?\s*[:=]\s*["']?[a-zA-Z0-9\-_\.]+`)

// urlUserinfoPattern matches the `scheme://user:password@` prefix of a URL
// embedded in free-form text (issue #1148, review round 2).
//
// RedactURLQueryParams has masked the userinfo password since #872, but that
// function only ever sees a value the caller already knows is a URL. The
// free-form scrubbers — connection errors, tailed log lines, health.detail —
// see a URL buried in a sentence, and neither tokenPattern (bearer only) nor
// secretPattern (`<name>=<value>`) nor the `<param>=` sweep below has any
// `user:pass@` shape, so a basic-auth password travelled through all of them in
// the clear.
//
// The username is deliberately kept: it is the operator's signal for WHICH
// credential failed, and it is not the secret.
var urlUserinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)([^\s/:@]+):([^\s/@]+)@`)

// redactURLUserinfo masks the password half of every `scheme://user:pass@`
// prefix in s, keeping the username. Shared by RedactSensitiveData (free-form
// text) and RedactURL (the parse-failure fallback) so the two cannot disagree
// about whether a basic-auth password is a secret.
func redactURLUserinfo(s string) string {
	return urlUserinfoPattern.ReplaceAllStringFunc(s, func(match string) string {
		groups := urlUserinfoPattern.FindStringSubmatch(match)
		if len(groups) != 4 {
			return match
		}
		// A ${keyring:…}/${env:…} reference is a label, not a secret; masking
		// it would erase exactly what makes the line diagnosable.
		if isConfigReference(groups[3]) {
			return match
		}
		return groups[1] + groups[2] + ":" + redactedMarker + "@"
	})
}

// RedactSensitiveData redacts sensitive information from a string.
// It replaces tokens, secrets, and other sensitive data with redacted placeholders.
func RedactSensitiveData(data string) string {
	if data == "" {
		return data
	}

	// Redact URL userinfo passwords (scheme://user:pass@host).
	result := redactURLUserinfo(data)

	// Redact Bearer tokens
	result = tokenPattern.ReplaceAllString(result, "${1}"+redactedMarker)

	// Redact secrets and passwords
	result = secretPattern.ReplaceAllStringFunc(result, func(match string) string {
		// Find the position of = or : and redact everything after
		for _, sep := range []string{"=", ":"} {
			if idx := strings.Index(match, sep); idx != -1 {
				return match[:idx+1] + redactedMarker
			}
		}
		return redactedMarker
	})

	// Redact sensitive URL parameters
	for _, param := range sensitiveParams {
		pattern := regexp.MustCompile(`(?i)(` + param + `=)[^&\s]+`)
		result = pattern.ReplaceAllString(result, "${1}"+redactedMarker)
	}

	return result
}

// RedactHeaders creates a copy of headers with sensitive values redacted.
// Returns a map suitable for logging.
func RedactHeaders(headers http.Header) map[string]string {
	redacted := make(map[string]string)

	for key, values := range headers {
		if isSensitiveHeaderKey(key) {
			redacted[key] = redactedMarker
		} else {
			// Join multiple values and redact any sensitive data within
			value := strings.Join(values, ", ")
			redacted[key] = RedactSensitiveData(value)
		}
	}

	return redacted
}

// RedactStringHeaders is the map[string]string analogue of RedactHeaders, for
// the per-server config form (cfg.Headers) used in the upstream_servers MCP
// tool and the /api/v1/servers REST response. Returns a new map; the input
// is not mutated. Returns nil for nil input so JSON callers can keep emitting
// `null` rather than `{}` if they were doing so before.
//
// Sensitive header values are replaced with a length-preserving mask of
// the form `••••<last2> (<N> chars)` — the same format the Web UI and
// macOS tray apply to display literals. This gives all callers a single
// uniform representation: clients render whatever string the API hands
// back, no `***REDACTED***`-vs-`••••XX`-vs-plaintext branching.
//
// Carrying the length and last two characters is intentional. They are
// already exposed indirectly (length via response size analysis, tail
// via prior history, etc.), they materially help operators identify
// which token is in use without revealing the secret, and they make the
// "Convert to secret" affordance work on the UI side because the user
// can confirm a recognisable suffix before approving.
func RedactStringHeaders(headers map[string]string) map[string]string {
	return RedactStringHeadersWith(headers, MaskValue)
}

// RedactStringHeadersWith is RedactStringHeaders with a caller-chosen mask.
//
// Issue #1146 (review round 3): MaskValue's `••••<last2> (<N> chars)` rendering
// is a deliberate trade for the INTERACTIVE surfaces — it lets an operator
// recognise which token is configured, and the write path (UnmaskHeaders)
// depends on being able to recognise it when a client echoes it back. On the
// AUDIT surfaces that trade is wrong: those rows are persisted, streamed and
// exported, so the length and trailing bytes become a durable fingerprint of
// every credential. Those callers pass AuditMaskValue instead. Splitting the
// mask out — rather than forking the "which name is sensitive" rules — keeps
// one definition of sensitivity behind both renderings.
func RedactStringHeadersWith(headers map[string]string, mask func(string) string) map[string]string {
	if headers == nil {
		return nil
	}
	redacted := make(map[string]string, len(headers))
	for key, value := range headers {
		if isSensitiveHeaderKey(key) {
			redacted[key] = mask(value)
		} else {
			redacted[key] = RedactSensitiveData(value)
		}
	}
	return redacted
}

// sensitiveEnvMarkers are substrings that, when present in an env var name
// (case-insensitive), mark its value as a secret to be masked. The list is
// deliberately broad — masking a non-secret value is safe (it just becomes
// less readable), whereas leaking a real secret is not — but the markers are
// specific enough to leave ordinary configuration (LOG_LEVEL, HOME, NODE_ENV,
// HTTP_PROXY, …) readable. Covers API_KEY/APIKEY (KEY), PASSWORD/PASSWD/PASS,
// CREDENTIAL, AUTH, BEARER, PRIVATE, CERT.
// Issue #872 (Codex review round): DSN / CONNECTION_STRING / CONN_STR keys hold
// database connection strings whose embedded password must be masked whole —
// they don't contain any of the other markers. (DATABASE_URL / REDIS_URL are
// deliberately NOT markers: they are handled by the URL-aware default branch in
// RedactEnvValues so scheme/host/db stay readable.)
var sensitiveEnvMarkers = []string{
	"TOKEN", "SECRET", "KEY", "PASSWORD", "PASSWD", "PASS",
	"CREDENTIAL", "AUTH", "BEARER", "PRIVATE", "CERT",
	"DSN", "CONNECTION_STRING", "CONN_STR",
}

// IsSensitiveKeyName reports whether a NAME looks like it holds a secret, using
// the same case-insensitive marker match RedactEnvValues applies to env-var
// keys. Exported for callers that have to decide masking from a name they hold
// separately from the value — e.g. a command-line flag naming the argv token
// that follows it (issue #1146), where there is no map to hand to
// RedactEnvValues.
func IsSensitiveKeyName(name string) bool {
	return isSensitiveEnvKey(name)
}

// isSensitiveEnvKey reports whether an env var name looks like it holds a
// secret, based on a case-insensitive substring match against
// sensitiveEnvMarkers.
func isSensitiveEnvKey(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range sensitiveEnvMarkers {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

// RedactEnvValues is the env-var analogue of RedactStringHeaders, for the
// per-server config `env` map surfaced by the upstream_servers MCP tool, the
// /api/v1/servers REST response, and the SSE event stream. Returns a new map;
// the input is not mutated. Returns nil for nil input so JSON callers keep
// emitting `null` rather than `{}` (same back-compat contract as
// RedactStringHeaders).
//
// Values under a sensitive-looking key (see isSensitiveEnvKey) are replaced
// with MaskValue — which passes ${env:...}/${keyring:...} references through
// unchanged and renders literals as `••••<last2> (<N> chars)`. Non-sensitive
// keys stay readable so operators can still see LOG_LEVEL, NODE_ENV, etc.,
// with a RedactSensitiveData pass over the value as a defence-in-depth fallback
// for embedded secrets (it leaves ordinary values like `debug` untouched).
func RedactEnvValues(env map[string]string) map[string]string {
	return RedactEnvValuesWith(env, MaskValue)
}

// RedactEnvValuesWith is RedactEnvValues with a caller-chosen mask. See
// RedactStringHeadersWith for why the audit surfaces need a different one.
func RedactEnvValuesWith(env map[string]string, mask func(string) string) map[string]string {
	if env == nil {
		return nil
	}
	redacted := make(map[string]string, len(env))
	for key, value := range env {
		redacted[key] = maskedEnvValueWith(key, value, mask)
	}
	return redacted
}

// maskedEnvValue is the single source of truth for how RedactEnvValues renders
// one (key, value) pair. It is reused by UnmaskEnvValues on the write path so a
// value that was echoed back masked can be recognised and reverted.
//
// Sensitive-looking keys mask the whole value. For every other key the value is
// still run through RedactSensitiveData (defence in depth), and — Issue #872 —
// when it parses as a connection URL (postgres://user:pass@host/db,
// redis://:pass@host, …) it is passed through RedactURLQueryParams so the
// embedded userinfo password and any credential query params are masked while
// scheme/host/db stay readable.
func maskedEnvValue(key, value string) string {
	return maskedEnvValueWith(key, value, MaskValue)
}

func maskedEnvValueWith(key, value string, mask func(string) string) string {
	if isSensitiveEnvKey(key) {
		return mask(value)
	}
	if strings.Contains(value, "://") {
		return RedactURLQueryParamsWith(value, mask)
	}
	return RedactSensitiveData(value)
}

// normalizeParamName folds a query-parameter (or env) name to a canonical form
// for sensitivity matching: lowercase with '-' and '_' separators stripped.
// This makes X-Amz-Signature, x_amz_signature and xamzsignature all compare
// equal, and access-token equal to access_token (Issue #872, Codex round).
func normalizeParamName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range strings.ToLower(name) {
		if r == '-' || r == '_' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sensitiveQueryParams holds the NORMALIZED (see normalizeParamName) query
// parameter names whose values are masked by RedactURLQueryParams. It extends
// the base sensitiveParams set (used by the log redactors) with the parameter
// names commonly seen carrying credentials in MCP / presigned-URL query strings.
// Because matching is done on the normalized name, exact-name misses such as
// X-Amz-Credential, X-Amz-Signature, X-Amz-Security-Token, authToken and
// access-token are all covered.
var sensitiveQueryParams = func() map[string]bool {
	names := make([]string, 0, len(sensitiveParams)+10)
	names = append(names, sensitiveParams...) // token, sig, signature, credential, …
	names = append(names,
		"apikey", "api_key", "key", "secret",
		"authtoken",
		"x-amz-credential", "x-amz-signature", "x-amz-security-token",
		"security-token", "session-token",
	)
	m := make(map[string]bool, len(names))
	for _, p := range names {
		m[normalizeParamName(p)] = true
	}
	return m
}()

// isSensitiveQueryParam reports whether a query-parameter name (in its raw,
// possibly percent-decoded form) is sensitive, matched on its normalized form.
func isSensitiveQueryParam(name string) bool {
	return sensitiveQueryParams[normalizeParamName(name)]
}

// RedactURLQueryParams masks the values of sensitive query parameters in a URL
// while leaving the rest of the URL — path, non-sensitive params, and any
// ${env:...}/${keyring:...} reference values — verbatim. Unlike RedactURL
// (regex, log-oriented, emits `***REDACTED***`) it parses with net/url and
// masks with MaskValue, giving the same client-facing representation as the
// header/env redactors. References are passed through unchanged because they
// are labels, not secrets. A URL with no query, or no sensitive params, is
// returned unchanged. On parse failure it falls back to the regex RedactURL.
func RedactURLQueryParams(rawURL string) string {
	return RedactURLQueryParamsWith(rawURL, MaskValue)
}

// RedactURLQueryParamsWith is RedactURLQueryParams with a caller-chosen mask.
// See RedactStringHeadersWith for why the audit surfaces need a different one.
func RedactURLQueryParamsWith(rawURL string, mask func(string) string) string {
	if rawURL == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return RedactURL(rawURL)
	}
	changed := false

	// Issue #872: basic-auth credentials embedded in the URL userinfo
	// (https://user:pass@host) are just as sensitive as a query secret. Mask
	// the password, keep the username. u.String() writes RawQuery verbatim, so
	// re-encoding the userinfo does not disturb the query bytes we hand-edit
	// below.
	if u.User != nil {
		if pw, hasPW := u.User.Password(); hasPW && !isConfigReference(pw) {
			u.User = url.UserPassword(u.User.Username(), mask(pw))
			changed = true
		}
	}

	if u.RawQuery != "" {
		if masked := redactRawQueryParams(u.RawQuery, mask, false); masked != u.RawQuery {
			u.RawQuery = masked
			changed = true
		}
	}

	if !changed {
		return rawURL
	}
	return u.String()
}

// redactRawQueryParams masks the values of sensitive parameters in a BARE query
// string — no scheme, host or path, and no url.Parse anywhere in it.
//
// It is the one place the name rule is applied to a query, called both by
// RedactURLQueryParamsWith (which hands it a parsed u.RawQuery) and by
// LogSafeQueryString (which has only the raw bytes of an http.Request's
// RawQuery). Keeping it parse-free is what makes the second caller FAIL-CLOSED:
// a query is not required to be parseable as part of a URL — an HTAB is legal
// in an HTTP header value and a literal '#' is legal in a request target — and
// anything that fell back to a regex on those inputs published the credential.
//
// The query is edited by hand rather than through url.Values.Encode(): Encode
// re-percent-encodes and reorders every parameter, which would mangle reference
// values like ${env:NAME} into an unrecognizable form and defeat the UI's
// keyring-chip detection. Here only a masked value's bytes change; every
// untouched parameter keeps its exact original bytes and position.
//
// A component with no '=' has no name to judge and is left alone; the
// value-shaped detector the callers run afterwards is what covers it.
//
// fromRequest says the query came from a request, not from our configuration.
// Its `code` is an opaque authorization code, so it is masked even when it is
// shaped like a ${env:…} reference (issue #2410).
func redactRawQueryParams(rawQuery string, mask func(string) string, fromRequest bool) string {
	if rawQuery == "" {
		return rawQuery
	}
	parts := strings.Split(rawQuery, "&")
	changed := false
	for i, part := range parts {
		eq := strings.IndexByte(part, '=')
		if eq < 0 {
			continue
		}
		key := part[:eq]
		decKey, keyErr := url.QueryUnescape(key)
		if keyErr != nil {
			decKey = key
		}
		if !isSensitiveQueryParam(decKey) {
			continue
		}
		decVal, valErr := url.QueryUnescape(part[eq+1:])
		if valErr != nil {
			decVal = part[eq+1:]
		}
		masked := mask(decVal)
		if isConfigReference(decVal) {
			if !fromRequest || normalizeParamName(decKey) != "code" {
				continue
			}
			masked = bulletMarker
		}
		parts[i] = key + "=" + url.QueryEscape(masked)
		changed = true
	}
	if !changed {
		return rawQuery
	}
	return strings.Join(parts, "&")
}

// configRefPattern matches a value that is ENTIRELY a single ${keyring:NAME} or
// ${env:VAR} reference. Anchored on both ends (Issue #872, Codex round) so a
// composite like `${env:NAME}garbage` — which a prefix check would wave through
// unmasked — is treated as a secret. Mirrors internal/secret's canonical
// ${type:name} shape, restricted to the two reference types the masker honours.
var configRefPattern = regexp.MustCompile(`^\$\{(?:keyring|env):[^}]+\}$`)

// isConfigReference reports whether the given value is a complete
// ${keyring:NAME} or ${env:VAR} reference. These aren't secrets — they
// are public labels pointing at the actual secret store — so the
// backend masker passes them through unchanged. A value that merely starts
// with a reference but has extra bytes is NOT a reference and is masked.
func isConfigReference(v string) bool {
	return configRefPattern.MatchString(v)
}

// IsConfigReference is the exported form of isConfigReference, for callers
// outside this package that must decide whether a value is a secret-store
// LABEL rather than a secret (issue #1146: the activity redactor runs a
// value-shaped detector over everything the name rules pass through, and a
// reference must not be mangled by it).
func IsConfigReference(v string) bool {
	return isConfigReference(v)
}

// AuditMaskValue is the mask for surfaces that PERSIST and EXPORT what they
// redact — the activity store, its SSE payloads and `mcpproxy activity list`
// (issue #1146, review round 3).
//
// Unlike MaskValue it carries no length and no trailing bytes. On an
// interactive surface those help an operator recognise which token is
// configured and are re-read within seconds; written into an audit row they
// become a durable fingerprint of the credential — a correlation handle across
// records and a materially smaller search space for a low-entropy secret. The
// audit surfaces have no need for the affordance, so they do not pay for it.
//
// ${keyring:…} / ${env:…} references still pass through unchanged: they are
// labels pointing at the secret store, and masking them would erase exactly the
// information the audit row exists to carry.
func AuditMaskValue(v string) string {
	if v == "" {
		return "(empty)"
	}
	if isConfigReference(v) {
		return v
	}
	return bulletMarker
}

// MaskValue renders a string secret as `••••<last2> (<N> chars)` for
// human display. Returns "(empty)" for empty input, a 4-bullet preview
// for values up to 4 characters (where revealing the last two would
// leak too much), and `${keyring:NAME}` / `${env:VAR}` reference strings
// pass through unchanged because they are labels, not secrets — the UI
// renders them as keyring chips and a masked reference would defeat
// that detection. The format mirrors what the Web UI / macOS tray apply
// client-side for env vars and other non-redacted-by-backend literals,
// so a single rendering path produces a uniform look.
func MaskValue(v string) string {
	if v == "" {
		return "(empty)"
	}
	if isConfigReference(v) {
		return v
	}
	if len(v) <= 4 {
		return bulletMarker
	}
	return bulletMarker + v[len(v)-2:] + " (" + strconv.Itoa(len(v)) + " chars)"
}

// UnmaskURL protects the write path from a client that echoes a masked URL
// back (Issue #872, Codex round). The read path (RedactURLQueryParams) renders
// sensitive query-param values and the userinfo password with MaskValue; a
// client editing only a non-secret part of a URL — the tray sends `url` as a
// single string, not a field-level diff — would otherwise persist the mask over
// the real credential.
//
// For each sensitive query param (and the userinfo password) in incoming, if
// its value is exactly MaskValue(<stored value>), the stored real value is
// substituted so the secret survives. Genuinely edited values (anything that is
// not the mask of the stored value) are kept verbatim. If stored is empty or
// either URL fails to parse, incoming is returned unchanged.
//
// Authority safeguard (Codex round 2, finding 1): a stored secret is restored
// ONLY when incoming keeps the stored scheme and host:port — and, for the
// userinfo password, the same username. If the authority changed (e.g. the URL
// was redirected to an attacker host), nothing is restored and the mask is left
// literal; the write then fails downstream validation rather than silently
// leaking the real credential to a new host.
func UnmaskURL(incoming, stored string) string {
	if incoming == "" || stored == "" {
		return incoming
	}
	inU, err := url.Parse(incoming)
	if err != nil {
		return incoming
	}
	stU, err := url.Parse(stored)
	if err != nil {
		return incoming
	}

	// Never move a stored secret onto a different scheme/host.
	if inU.Scheme != stU.Scheme || inU.Host != stU.Host {
		return incoming
	}

	changed := false

	// Userinfo password: restore only if the incoming password is the mask of
	// the stored one AND the username is unchanged (same principal).
	if inU.User != nil && stU.User != nil {
		if inPW, hasPW := inU.User.Password(); hasPW {
			if stPW, stHas := stU.User.Password(); stHas &&
				inU.User.Username() == stU.User.Username() &&
				inPW == MaskValue(stPW) {
				inU.User = url.UserPassword(inU.User.Username(), stPW)
				changed = true
			}
		}
	}

	// Query params: hand-edit RawQuery (never url.Values.Encode, which reorders
	// and re-escapes) so untouched params keep their exact original bytes,
	// mirroring RedactURLQueryParams. Duplicate keys are masked at every
	// occurrence by the read path, so restore POSITIONALLY — the i-th masked
	// occurrence maps to the i-th stored occurrence — and only when the incoming
	// and stored occurrence counts for that key match (Codex round 2, finding 3).
	// A count mismatch is ambiguous, so those masks are left literal.
	if inU.RawQuery != "" {
		storedByKey := map[string][]string{} // decoded key -> ordered stored raw values
		for _, part := range strings.Split(stU.RawQuery, "&") {
			eq := strings.IndexByte(part, '=')
			if eq < 0 {
				continue
			}
			dk := queryUnescapeOr(part[:eq])
			storedByKey[dk] = append(storedByKey[dk], part[eq+1:])
		}

		parts := strings.Split(inU.RawQuery, "&")
		incomingCountByKey := map[string]int{}
		for _, part := range parts {
			eq := strings.IndexByte(part, '=')
			if eq < 0 {
				continue
			}
			incomingCountByKey[queryUnescapeOr(part[:eq])]++
		}

		occ := map[string]int{} // per-key occurrence index as we walk incoming
		queryChanged := false
		for i, part := range parts {
			eq := strings.IndexByte(part, '=')
			if eq < 0 {
				continue
			}
			key := part[:eq]
			decKey := queryUnescapeOr(key)
			if !isSensitiveQueryParam(decKey) {
				continue
			}
			n := occ[decKey]
			occ[decKey]++
			storedList, ok := storedByKey[decKey]
			if !ok || incomingCountByKey[decKey] != len(storedList) || n >= len(storedList) {
				continue
			}
			storedRaw := storedList[n]
			if queryUnescapeOr(part[eq+1:]) == MaskValue(queryUnescapeOr(storedRaw)) {
				// Restore the stored value's exact original bytes.
				parts[i] = key + "=" + storedRaw
				queryChanged = true
			}
		}
		if queryChanged {
			inU.RawQuery = strings.Join(parts, "&")
			changed = true
		}
	}

	if !changed {
		return incoming
	}
	return inU.String()
}

// queryUnescapeOr percent-decodes a query token, returning the original bytes
// when decoding fails.
func queryUnescapeOr(s string) string {
	if d, err := url.QueryUnescape(s); err == nil {
		return d
	}
	return s
}

// UnmaskEnvValues is the env-map analogue of UnmaskURL. It guards against a
// client echoing a masked `env` map back on the write path (Issue #872, Codex
// round). Returns incoming unchanged for nil.
//
// The whole-value revert is tried FIRST: if incoming exactly equals the masked
// rendering of the stored value it is reverted to the stored value outright.
// This covers whole-value masks (sensitive keys, RedactSensitiveData fallback)
// and — importantly (Codex round 3) — a MALFORMED URL-shaped value that
// RedactURLQueryParams masked via its RedactURL regex fallback: UnmaskURL cannot
// re-parse such a value, so without this ordering the mask would be persisted
// over the stored secret on an unedited echo.
//
// Only when incoming differs (a genuine edit) does a well-formed URL-shaped
// value under a non-sensitive key fall to component-wise unmasking via UnmaskURL
// — which restores just the masked userinfo password / sensitive query params
// and carries the authority safeguard, letting an operator edit a non-secret
// part of a connection string (db name, an option) without the password mask
// being persisted as the real password (Codex round 2, finding 2).
func UnmaskEnvValues(incoming, stored map[string]string) map[string]string {
	if incoming == nil {
		return incoming
	}
	out := make(map[string]string, len(incoming))
	for k, v := range incoming {
		sv, ok := stored[k]
		switch {
		case !ok:
			out[k] = v
		case v == maskedEnvValue(k, sv):
			out[k] = sv
		case !isSensitiveEnvKey(k) && strings.Contains(sv, "://") && strings.Contains(v, "://"):
			out[k] = UnmaskURL(v, sv)
		default:
			out[k] = v
		}
	}
	return out
}

// UnmaskHeaders is the header-map analogue of UnmaskEnvValues. Headers are
// always whole-value masked by RedactStringHeaders (no component-wise URL
// masking), so a plain whole-value comparison is sufficient.
func UnmaskHeaders(incoming, stored map[string]string) map[string]string {
	return unmaskMapValues(incoming, stored, maskedHeaderValue)
}

// maskedHeaderValue is the single source of truth for how RedactStringHeaders
// renders one (key, value) pair; reused by UnmaskHeaders to recognise echoed
// masks.
func maskedHeaderValue(key, value string) string {
	return maskedHeaderValueWith(key, value, MaskValue)
}

// maskedHeaderValueWith is maskedHeaderValue with a caller-chosen mask. See
// RedactStringHeadersWith for why the audit surfaces need a different one.
func maskedHeaderValueWith(key, value string, mask func(string) string) string {
	if isSensitiveHeaderKey(key) {
		return mask(value)
	}
	return RedactSensitiveData(value)
}

// unmaskMapValues reverts values that equal the masked rendering of their
// stored counterpart. rendered(key, storedValue) must reproduce exactly what the
// read path emitted for that pair.
func unmaskMapValues(incoming, stored map[string]string, rendered func(k, v string) string) map[string]string {
	if incoming == nil {
		return incoming
	}
	out := make(map[string]string, len(incoming))
	for k, v := range incoming {
		if sv, ok := stored[k]; ok && v == rendered(k, sv) {
			out[k] = sv
		} else {
			out[k] = v
		}
	}
	return out
}

// RedactURL redacts sensitive query parameters from a URL string.
//
// Issue #1148, round 4: this is not only a standalone helper — it is the
// fallback RedactURLQueryParams takes when url.Parse FAILS, and a URL that
// fails to parse is precisely the URL a connection error is being logged
// about. It masked the query params but had no `user:pass@` rule, so the
// basic-auth password survived every logSafeURL() site in
// internal/upstream/core, internal/upstream/managed and internal/transport
// whenever the configured URL was malformed. Reuse RedactSensitiveData's
// urlUserinfoPattern so the two scrubbers cannot drift apart.
func RedactURL(urlStr string) string {
	if urlStr == "" {
		return urlStr
	}

	result := redactURLUserinfo(urlStr)
	for _, param := range sensitiveParams {
		pattern := regexp.MustCompile(`(?i)(` + param + `=)[^&]+`)
		result = pattern.ReplaceAllString(result, "${1}"+redactedMarker)
	}

	return result
}

// LogOAuthRequest logs an OAuth HTTP request with redacted sensitive data.
// Use at debug level for comprehensive request tracing.
func LogOAuthRequest(logger *zap.Logger, method, url string, headers http.Header) {
	logger.Debug("OAuth HTTP request",
		zap.String("method", method),
		zap.String("url", RedactURL(url)),
		zap.Any("headers", RedactHeaders(headers)),
		zap.Time("timestamp", time.Now()),
	)
}

// LogOAuthResponse logs an OAuth HTTP response with redacted sensitive data.
// Use at debug level for comprehensive response tracing.
func LogOAuthResponse(logger *zap.Logger, statusCode int, headers http.Header, duration time.Duration) {
	logger.Debug("OAuth HTTP response",
		zap.Int("status_code", statusCode),
		zap.String("status", http.StatusText(statusCode)),
		zap.Any("headers", RedactHeaders(headers)),
		zap.Duration("duration", duration),
		zap.Time("timestamp", time.Now()),
	)
}

// LogOAuthResponseError logs an OAuth HTTP response error.
func LogOAuthResponseError(logger *zap.Logger, statusCode int, errorMsg string, duration time.Duration) {
	logger.Warn("OAuth HTTP response error",
		zap.Int("status_code", statusCode),
		zap.String("status", http.StatusText(statusCode)),
		zap.String("error", RedactSensitiveData(errorMsg)),
		zap.Duration("duration", duration),
	)
}

// TokenMetadata contains non-sensitive token information for logging.
type TokenMetadata struct {
	TokenType       string
	ExpiresAt       time.Time
	ExpiresIn       time.Duration
	Scope           string
	HasRefreshToken bool
}

// LogTokenMetadata logs token metadata without exposing actual token values.
// Safe to use at info level as no sensitive data is included.
func LogTokenMetadata(logger *zap.Logger, metadata TokenMetadata) {
	logger.Info("OAuth token metadata",
		zap.String("token_type", metadata.TokenType),
		zap.Time("expires_at", metadata.ExpiresAt),
		zap.Duration("expires_in", metadata.ExpiresIn),
		zap.String("scope", metadata.Scope),
		zap.Bool("has_refresh_token", metadata.HasRefreshToken),
	)
}

// LogClientConnectionAttempt logs a client connection attempt (not an actual token refresh).
// Note: This is called when retrying client.Start(), which may trigger automatic
// token refresh internally by mcp-go, but we cannot observe whether refresh actually occurred.
func LogClientConnectionAttempt(logger *zap.Logger, attempt int, maxAttempts int) {
	logger.Info("OAuth client connection attempt",
		zap.Int("attempt", attempt),
		zap.Int("max_attempts", maxAttempts),
	)
}

// LogClientConnectionSuccess logs a successful client connection.
// Note: This does NOT mean a token refresh occurred - it means the client connected.
// The mcp-go library may have used a cached token or performed automatic refresh internally.
func LogClientConnectionSuccess(logger *zap.Logger, duration time.Duration) {
	logger.Info("OAuth client connection successful",
		zap.Duration("duration", duration),
	)
}

// LogClientConnectionFailure logs a failed client connection attempt.
func LogClientConnectionFailure(logger *zap.Logger, attempt int, err error) {
	logger.Warn("OAuth client connection failed",
		zap.Int("attempt", attempt),
		zap.Error(err),
	)
}

// Deprecated: Use LogClientConnectionAttempt instead.
// LogTokenRefreshAttempt is kept for backward compatibility but is misleading.
func LogTokenRefreshAttempt(logger *zap.Logger, attempt int, maxAttempts int) {
	LogClientConnectionAttempt(logger, attempt, maxAttempts)
}

// Deprecated: Use LogClientConnectionSuccess instead.
// LogTokenRefreshSuccess is kept for backward compatibility but is misleading.
// This is called when client.Start() succeeds, not when a token refresh occurs.
func LogTokenRefreshSuccess(logger *zap.Logger, duration time.Duration) {
	LogClientConnectionSuccess(logger, duration)
}

// Deprecated: Use LogClientConnectionFailure instead.
// LogTokenRefreshFailure is kept for backward compatibility but is misleading.
func LogTokenRefreshFailure(logger *zap.Logger, attempt int, err error) {
	LogClientConnectionFailure(logger, attempt, err)
}

// LogActualTokenRefreshAttempt logs an actual proactive token refresh attempt.
// This is called by RefreshManager when it initiates a token refresh operation.
func LogActualTokenRefreshAttempt(logger *zap.Logger, serverName string, tokenAge time.Duration) {
	logger.Info("OAuth token refresh attempt",
		zap.String("server", serverName),
		zap.Duration("token_age", tokenAge),
	)
}

// LogActualTokenRefreshResult logs the result of an actual token refresh operation.
// This is called by RefreshManager after a refresh attempt completes.
func LogActualTokenRefreshResult(logger *zap.Logger, serverName string, success bool, duration time.Duration, err error) {
	if success {
		logger.Info("OAuth token refresh succeeded",
			zap.String("server", serverName),
			zap.Duration("duration", duration),
		)
	} else {
		logger.Warn("OAuth token refresh failed",
			zap.String("server", serverName),
			zap.Duration("duration", duration),
			zap.Error(err),
		)
	}
}

// LogOAuthFlowStart logs the start of an OAuth flow.
func LogOAuthFlowStart(logger *zap.Logger, serverName string, correlationID string) {
	logger.Info("Starting OAuth flow",
		zap.String("server", serverName),
		zap.String("correlation_id", correlationID),
		zap.Time("start_time", time.Now()),
	)
}

// LogOAuthFlowEnd logs the end of an OAuth flow.
func LogOAuthFlowEnd(logger *zap.Logger, serverName string, correlationID string, success bool, duration time.Duration) {
	if success {
		logger.Info("OAuth flow completed successfully",
			zap.String("server", serverName),
			zap.String("correlation_id", correlationID),
			zap.Duration("total_duration", duration),
		)
	} else {
		logger.Warn("OAuth flow failed",
			zap.String("server", serverName),
			zap.String("correlation_id", correlationID),
			zap.Duration("total_duration", duration),
		)
	}
}

// logSafeURL renders a URL for a LOG FIELD written from inside this package
// (issue #1158).
//
// Every other package already masked its URL log fields — internal/transport
// through cfg.logSafeURL, internal/upstream/core through Client.logSafeURL —
// while internal/oauth, which handles URLs for a living, wrote the configured
// upstream URL and every URL derived from it (RFC 8414 / RFC 9728 metadata
// candidates, the RFC 8707 resource, the token-store key) verbatim. A
// `?token=…` in the configured URL therefore reached ~/.mcpproxy/logs/main.log
// on every discovery attempt.
//
// The AUDIT policy is used rather than the bare RedactURLQueryParams the issue
// names: RedactURLQueryParams is name-rule-only, so a credential under an
// unrecognised parameter name (`?opaque=ghp_…`) still reached the log. There is
// no write-path echo to protect on a log sink, so running the value-shaped
// detector as well is pure gain. URLValueDeep also decodes one level of nesting,
// which is where the authorize URL hides the upstream URL.
//
// url.URL.Redacted() is deliberately NOT used anywhere: it masks the userinfo
// password only and leaves `?token=` intact.
func logSafeURL(rawURL string) string {
	return LogSafeURL(rawURL)
}

// LogSafeURL is logSafeURL for callers OUTSIDE this package (issue #1158,
// review round 2 finding B6).
//
// internal/upstream/core.Client.logSafeURL, managed.Client.logSafeURL,
// transport.HTTPTransportConfig.logSafeURL, the CLI client and the registry
// routes each rendered their URL log fields with RedactURLQueryParams — the
// NAME rule only. This package's own new renderer deliberately does not, and
// says why in so many words: a credential under an unrecognised or opaque
// parameter name (`?opaque=ghp_…`, `?resource=<url-encoded url with a token>`)
// is invisible to the name rule and still reached the log. Two renderers for
// the same class of field is how the gap re-opens, so there is one.
func LogSafeURL(rawURL string) string {
	return AuditRedaction.URLValueDeep(rawURL)
}

// maxLogSafeRequestBytes bounds the work LogSafeRequestPath, LogSafeQueryString
// and LogSafeRequestURL will do on a single UNTRUSTED input.
//
// SEC-01 second-lens review (PR #1350): internal/httpapi's httpLoggingMiddleware
// runs these three renderers on r.URL.Path, r.URL.RawQuery and r.Referer() for
// EVERY request, mounted at the chi router root before apiKeyAuthMiddleware —
// so they run pre-auth, on every connection the listener accepts, logged AFTER
// the response is written and so unbounded by http.Server's ReadTimeout /
// WriteTimeout / ReadHeaderTimeout (none of which interrupt a goroutine already
// running handler code). logSafeURLComponent splits its input on '/' and calls
// the shared value-shaped detector (Detector.MaskText — every built-in regex
// pattern plus a Shannon-entropy pass, allocating a fresh map per pattern per
// call) once PER SEGMENT, so a request path built from many minimal segments
// turns one request into hundreds of thousands of full detector passes, well
// inside the pre-existing 1MB MaxHeaderBytes budget the request line shares
// (internal/server/server.go) — an unauthenticated CPU/allocation amplification
// this redaction fix itself introduced.
//
// A few KB is already generous for what an access log line needs to be useful,
// so the fix bounds the INPUT rather than the algorithm: every entry point cuts
// its argument to this length, on a rune boundary, before any redaction rule
// runs — so the cost of rendering one log field cannot scale with what the
// client sent.
const maxLogSafeRequestBytes = 4096

// capLogSafeRequestInput cuts s to maxLogSafeRequestBytes, marking the cut, so
// every redaction rule downstream runs over a bounded string regardless of how
// long the caller-supplied s is.
func capLogSafeRequestInput(s string) string {
	if len(s) <= maxLogSafeRequestBytes {
		return s
	}
	return s[:safeTruncateBytes(s, maxLogSafeRequestBytes)] + capEllipsis
}

// minKnownSecretLen guards redactKnownSecrets against a pathologically short
// needle. Every real caller passes a generated credential (the 64-hex admin
// key, an mcp_agt_ token) that clears this by a wide margin; the floor exists
// so a future caller that accidentally hands this a one- or two-character
// value (an empty-string guard that slipped, a config default) cannot turn
// exact-match redaction into "black out every path that happens to contain
// this common substring".
const minKnownSecretLen = 8

// redactKnownSecrets replaces every exact, case-sensitive occurrence of a
// caller-supplied secret with the audit marker, before any name- or
// shape-based rule below runs.
//
// SEC-01 gap fix (PR #1350, live-verification follow-up): LogSafeRequestPath
// masks a credential by NAME (`apikey=<value>`) or by VENDOR SHAPE
// (`ghp_…`), but mcpproxy's own auto-generated admin API key
// (config.generateAPIKey) is, in the ordinary case, bare 64-character hex
// with no enclosing name and no vendor prefix, and hex's 4-bit-per-symbol
// ceiling means even a perfectly random hex string's Shannon entropy (max
// 4.0) never clears the value-shaped detector's 4.5 threshold — so NEITHER
// existing rule can ever catch it, in any position, no matter how they are
// tuned. A live instance reproduced the key landing verbatim in main.log as
// a bare PATH SEGMENT.
//
// "In the ordinary case" because generateAPIKey's crypto/rand failure
// fallback emits `mcpproxy_<nanos>` instead (a different, non-hex shape),
// and an operator can override the key entirely via MCPPROXY_API_KEY or
// config file with any string. Exact-match redaction does not care which
// shape it is — that is precisely why it is the fix here rather than a rule
// tied to "64 hex chars".
//
// The alternative — a shape rule for "a full path/query segment that is
// exactly 64 hex chars" — was rejected: this same API logs SHA-256 tool
// hashes and other 64-hex-char identifiers (activity/request ids) as
// legitimate, diagnostically useful path segments, so a shape rule tight
// enough to name the key's format is also tight enough to name theirs, and a
// looser one is back to false positives on ordinary log lines. Exact-value
// match has none of that ambiguity: it only ever matches the bytes of a
// secret this process actually holds right now, so it has zero false
// positives by construction, and it covers every SHAPE the secret might sit
// in at once — path, query, referer, fragment — including ones nobody has
// thought to write a rule for yet. Its cost, paid once at each of the three
// entry points below rather than per rule, is that the caller must know and
// pass the live secret; internal/httpapi's Server.currentAdminAPIKey reads it
// fresh from the controller on every call, so a rotated key is covered
// immediately and there is nothing to keep in sync.
//
// The admin key is the only secret plumbed this way. An mcp_agt_ agent
// token IS vendor-shaped (see agentTokenPattern in
// internal/security/patterns/tokens.go) and so is already covered by
// MaskDetectedSecrets below without needing its live value threaded through
// — see TestLogSafeRequestPath_AgentTokenCoveredByShapeRule.
func redactKnownSecrets(s string, secrets []string) string {
	for _, secret := range secrets {
		if len(secret) < minKnownSecretLen {
			continue
		}
		if strings.Contains(s, secret) {
			s = strings.ReplaceAll(s, secret, redactedMarker)
		}
	}
	return s
}

// LogSafeQueryString is LogSafeURL for a BARE query string — `r.URL.RawQuery`,
// with no scheme, host or path in front of it.
//
// SEC-01: internal/httpapi's access logger writes `zap.String("query",
// r.URL.RawQuery)` for every request the router sees, and `?apikey=` is an
// accepted credential source, so the root admin key was landing at rest in
// http.log.
//
// It runs the shared name rule (redactRawQueryParams) and then the same
// value-shaped detector AuditRedaction applies to a whole URL, so a credential
// under an unrecognised parameter name is still caught. What it deliberately
// does NOT do is go through url.Parse (codex round 2): a request's query is not
// required to be parseable as part of a URL — an HTAB is legal inside an HTTP
// header value, and url.ParseRequestURI leaves a literal '#' in RawQuery — and
// every parse-dependent path falls back to a regex with no `apikey` rule, which
// is how the credential got published in the first place.
//
// knownSecrets, when given, are redacted by EXACT VALUE before the name and
// value-shaped rules run — see redactKnownSecrets. Omit it (or pass "") for
// the internal recursive uses in this file, which run on a string a caller
// above has already put through this pass once.
func LogSafeQueryString(rawQuery string, knownSecrets ...string) string {
	if rawQuery == "" {
		return rawQuery
	}
	rawQuery = redactKnownSecrets(rawQuery, knownSecrets)
	rawQuery = capLogSafeRequestInput(rawQuery)
	return AuditRedaction.finish(rawQuery, redactRawQueryParams(rawQuery, AuditRedaction.masker(), true))
}

// LogSafeRequestURL renders a URL that arrived from an UNTRUSTED client for a
// log field - a Referer header, most of all. Unlike LogSafeURL it assumes
// nothing: not that the URL parses, and not that the credential is in the query.
//
// SEC-01, codex rounds 1-4. Every assumption LogSafeURL makes was a way for the
// admin key to reach http.log verbatim, because a client controls its Referer
// completely and a 64-character hex key has no vendor shape for the value
// detector to catch on its own:
//
//   - url.Parse rejects the URL (`http://host/%zz?apikey=<KEY>`, or an HTAB,
//     which is legal inside a header value) and the redactor drops to the regex
//     RedactURL, which has no `apikey` rule at all;
//   - the credential sits in the FRAGMENT (`http://host/ui/#?apikey=<KEY>`, or
//     hash routing `#/servers?apikey=<KEY>`), which no URL renderer applies the
//     name rule to;
//   - the credential sits in the PATH (`http://host/ui/apikey=<KEY>`), likewise;
//   - the parameter NAME is percent-encoded (`api%6bey=<KEY>`), which the
//     free-form scrubber cannot see because it never decodes.
//
// So the URL is taken apart by hand and every piece is redacted in its own
// right, with no parse anywhere on the path: userinfo first, against the WHOLE
// raw string, because in a malformed URL either delimiter can fall between the
// password and its '@' (`https://user:<KEY>?x@`, `https://user:<KEY>#x@`) and
// leave nothing for the userinfo rule to match; then the fragment, the query,
// and what is left.
//
// The one thing this does NOT do, which LogSafeURL does, is decode a query
// parameter whose VALUE is itself a URL (the RFC 8707 `resource` parameter).
// That is a shape mcpproxy's own authorize URLs have and a browser Referer does
// not, and buying it back would mean parsing - the one thing an untrusted URL
// cannot be relied on to survive.
//
// knownSecrets, when given, are redacted by EXACT VALUE against the WHOLE raw
// string before it is taken apart — see redactKnownSecrets. This is what
// catches the admin key sitting in the path or fragment of a Referer with no
// `apikey=` wrapper at all, which none of the piecewise rules above can.
func LogSafeRequestURL(rawURL string, knownSecrets ...string) string {
	if rawURL == "" {
		return rawURL
	}
	rawURL = redactKnownSecrets(rawURL, knownSecrets)
	rawURL = capLogSafeRequestInput(rawURL)
	scrubbed := redactURLUserinfo(rawURL)
	main, fragment, hasFragment := strings.Cut(scrubbed, "#")
	base, rawQuery, hasQuery := strings.Cut(main, "?")

	out := logSafeURLComponent(base)
	if hasQuery {
		out += "?" + LogSafeQueryString(rawQuery)
	}
	if hasFragment {
		out += "#" + logSafeFragment(fragment)
	}
	return out
}

// LogSafeRequestPath renders a request PATH for a log field.
//
// SEC-01, codex round 6 finding 2. internal/httpapi logs `r.URL.Path` on the
// access line and on every authentication decision, and a path is as
// client-controlled as the query beside it, so it had the same shape of
// exposure LogSafeRequestURL now closes for the Referer.
//
// Capped at entry (SEC-01 second-lens review, PR #1350): logSafeURLComponent
// splits on '/' and runs the full value-shaped detector per segment, so an
// uncapped path let a client turn one request into an unbounded number of
// detector passes. See maxLogSafeRequestBytes.
//
// knownSecrets, when given, are redacted by EXACT VALUE before the path is
// split into segments — see redactKnownSecrets. This is the fix for the
// admin key surviving as a bare PATH SEGMENT: it has no `name=` wrapper for
// the per-segment name rule to key on and, being plain hex, tops out at 4.0
// bits/char of Shannon entropy — under the value-shaped detector's 4.5
// threshold — so no shape-based rule below this call can ever catch it.
// internal/httpapi.Server.currentAdminAPIKey is the one caller that passes
// it, reading the live key fresh on every request.
func LogSafeRequestPath(path string, knownSecrets ...string) string {
	path = redactKnownSecrets(path, knownSecrets)
	return logSafeURLComponent(capLogSafeRequestInput(path))
}

// logSafeURLComponent renders the part of a URL that is NOT a query string -
// scheme, host and path, or the part of a fragment before its own '?'.
//
// The name rule runs per PATH SEGMENT, which is what makes
// `…/ui/api%6bey=<KEY>` reachable by it at all: it matches on the DECODED,
// normalised name, and only when that name is the whole of what precedes the
// '='. Then the value-shaped detector runs over the result, for a credential
// no name rule can see.
//
// ScrubUpstreamText is deliberately NOT used whole, though it is the standard
// rule for free-form text (codex round 6 finding 3). Its secretPattern is
// unanchored, so it rewrites `/monkey=banana` to `/monkey=***REDACTED***` -
// acceptable for an error string nobody parses, a daily annoyance in the `path`
// field of an access log, and redundant here because the per-segment name rule
// covers the same ground with decoding and a real word boundary.
//
// Its other two rules do earn their place and are applied on their own (codex
// round 7): a `user:pass@` in an embedded URL and a `Bearer <token>` - which a
// decoded path really can carry, since r.URL.Path arrives percent-decoded - are
// exactly the shapes no name rule and no value detector recognise.
func logSafeURLComponent(s string) string {
	if s == "" {
		return s
	}
	s = tokenPattern.ReplaceAllString(redactURLUserinfo(s), "${1}"+redactedMarker)
	segments := strings.Split(s, "/")
	for i, segment := range segments {
		segments[i] = logSafePathSegment(segment)
	}
	return MaskDetectedSecrets(strings.Join(segments, "/"))
}

// logSafePathSegment applies the name rule to ONE path segment, treating
// anything after a '?' inside it as a query of its own.
//
// The '?' split is not hypothetical tidying. r.URL.Path is what net/http hands
// a handler and it arrives percent-DECODED, so a client that encodes its URL
// suffix — `GET /mcp/%3Fapikey%3D<KEY>`, which ServeMux still matches against
// the `/mcp/` subtree pattern — produces the path `/mcp/?apikey=<KEY>`.
// Splitting on '/' alone left the segment `?apikey=<KEY>`, whose parameter name
// reads as "?apikey" and so matches no name rule, and whose plain-hex value is
// under the entropy detector's threshold: the live admin key reached the log
// field in the clear. logSafeFragment already made exactly this allowance for a
// fragment; a decoded path needs it for the same reason.
//
// Every '?'-delimited piece is redacted, not just the first: a second '?' is
// otherwise swallowed into a parameter VALUE, where the name rule stops
// looking. The cost stays bounded by the caller's input cap — the pieces
// partition the segment, so the total work over a path is still linear in its
// (capped) length.
func logSafePathSegment(segment string) string {
	if !strings.Contains(segment, "?") {
		return LogSafeQueryString(segment)
	}
	pieces := strings.Split(segment, "?")
	for i, piece := range pieces {
		pieces[i] = LogSafeQueryString(piece)
	}
	return strings.Join(pieces, "?")
}

// logSafeFragment redacts a URL fragment. No URL renderer applies the name rule
// there, but a fragment carries `k=v` pairs as readily as a query does — hash
// routing puts a whole path and query after the '#' — so the same rule runs over
// whatever follows its first '?', or over the whole fragment when it has none.
func logSafeFragment(fragment string) string {
	if fragment == "" {
		return fragment
	}
	base, rawQuery, hasQuery := strings.Cut(fragment, "?")
	if !hasQuery {
		return logSafeURLComponent(fragment)
	}
	return logSafeURLComponent(base) + "?" + LogSafeQueryString(rawQuery)
}

// logSafeURLs is logSafeURL over a slice — the RFC 8414 candidate list is
// logged whole (`urls_tried`) and every entry is derived from the configured
// server URL.
func logSafeURLs(urls []string) []string {
	if urls == nil {
		return nil
	}
	out := make([]string, len(urls))
	for i, u := range urls {
		out[i] = logSafeURL(u)
	}
	return out
}

// logSafeErrorField renders an error as a LOG FIELD with any credential its
// text carries removed (issue #1158, review round 2 finding B3).
//
// Masking the `url` FIELD of a log statement is only half the job on an HTTP
// failure path: net/http quotes the request URL inside the error it returns, so
// `client.Post("https://host/mcp?token=SECRET", …)` renders as
//
//	Post "https://host/mcp?token=SECRET": dial tcp 10.0.0.1:443: i/o timeout
//
// and the credential the sibling `zap.String("metadata_url", logSafeURL(…))`
// masks reaches the identical log line through `zap.Error(err)`. internal/
// transport has scrubbed its error fields since #1148 round 3; internal/oauth —
// which makes most of the outbound discovery requests — did not.
//
// ScrubUpstreamText rather than RedactSensitiveData: an error string has no
// enclosing key to judge it by, so the value-shaped detector has to run as well
// (`?opaque=ghp_…` is invisible to the name rule). The field NAME stays "error"
// so existing log queries keep working.
func logSafeErrorField(err error) zap.Field {
	if err == nil {
		return zap.Skip()
	}
	return zap.String("error", ScrubUpstreamText(err.Error()))
}

// logSafeNamedErrorField is logSafeErrorField under a caller-chosen field name,
// for the sites that log two errors on one statement.
func logSafeNamedErrorField(name string, err error) zap.Field {
	if err == nil {
		return zap.Skip()
	}
	return zap.String(name, ScrubUpstreamText(err.Error()))
}

// LogSafeErrorText renders an error's text for a log field or a structured
// error leaf, with any credential it quotes removed. Exported for
// internal/upstream/core, which builds the same OAuth failure payloads.
func LogSafeErrorText(err error) string {
	if err == nil {
		return ""
	}
	return ScrubUpstreamText(err.Error())
}

// submittedCodeError is a token-exchange error whose text no longer contains
// the authorization code. The original stays reachable for errors.Is/As.
type submittedCodeError struct {
	text string
	err  error
}

func (e *submittedCodeError) Error() string { return e.text }
func (e *submittedCodeError) Unwrap() error { return e.err }

// minUnboundedCodeRedactLen is the minimum length at which RedactSubmittedCode
// replaces substrings unconditionally. For shorter codes (e.g., "id"), fixed
// OAuth/protocol diagnostic identifiers in shortCodeProtectedWords are left
// intact while every other occurrence—including inside longer unknown tokens
// like "prefix_z9", "z9z9", or "%20z9%20"—is still masked (issue #2413).
const minUnboundedCodeRedactLen = 6

var shortCodeProtectedWords = map[string]bool{
	"access_denied":           true,
	"access_token":            true,
	"authorization_code":      true,
	"client_id":               true,
	"client_secret":           true,
	"code_challenge":          true,
	"code_challenge_method":   true,
	"code_verifier":           true,
	"error_description":       true,
	"error_uri":               true,
	"expires_in":              true,
	"grant_type":              true,
	"id_token":                true,
	"invalid_client":          true,
	"invalid_grant":           true,
	"invalid_request":         true,
	"invalid_scope":           true,
	"oauth":                   true,
	"redirect_uri":            true,
	"refresh_token":           true,
	"response_type":           true,
	"server_error":            true,
	"temporarily_unavailable": true,
	"token_type":              true,
	"unauthorized_client":     true,
	"unsupported_grant_type":  true,
}

var maxShortCodeProtectedWordLen = func() int {
	m := 0
	for w := range shortCodeProtectedWords {
		if len(w) > m {
			m = len(w)
		}
	}
	return m
}()

func isCodeTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_'
}

func replaceOutsideProtectedWords(s, target, repl string) string {
	if target == "" {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	lastTokEnd := -1
	lastProtected := false
	for {
		idx := strings.Index(s[i:], target)
		if idx < 0 {
			b.WriteString(s[i:])
			return b.String()
		}
		start := i + idx
		end := start + len(target)
		var protected bool
		if end <= lastTokEnd {
			protected = lastProtected
		} else {
			tokStart := start
			for tokStart > 0 && isCodeTokenChar(s[tokStart-1]) {
				tokStart--
			}
			tokEnd := end
			for tokEnd < len(s) && isCodeTokenChar(s[tokEnd]) {
				tokEnd++
			}
			tokLen := tokEnd - tokStart
			protected = tokLen > len(target) &&
				tokLen <= maxShortCodeProtectedWordLen &&
				shortCodeProtectedWords[strings.ToLower(s[tokStart:tokEnd])]
			lastTokEnd = tokEnd
			lastProtected = protected
		}
		if protected {
			b.WriteString(s[i:end])
		} else {
			b.WriteString(s[i:start])
			b.WriteString(repl)
		}
		i = end
	}
}

// RedactSubmittedCode removes the authorization code that was just submitted
// from the text of an exchange error. Providers can echo it in their error
// description or body, where neither a parameter name nor a known secret format
// identifies it (issue #2410).
//
// For codes shorter than minUnboundedCodeRedactLen, a code that appears as a
// strict substring of an entry in shortCodeProtectedWords (for example, code
// "auth" inside "oauth") is left intact by design so standard OAuth diagnostic
// identifiers remain legible.
func RedactSubmittedCode(err error, code string) error {
	return RedactSubmittedValues(err, code)
}

// RedactSubmittedValues applies the RedactSubmittedCode rule to every
// credential a token request carried (code, code verifier, client secret). The
// longest spelling goes first, whichever value it belongs to, so that one value
// inside another cannot split it and leave the rest readable. The error chain
// is kept.
func RedactSubmittedValues(err error, values ...string) error {
	if err == nil {
		return nil
	}
	// SentValueSpellings adds the JSON spellings (Go's HTML-escaping encoder
	// writes "<" as \u003c) to the raw and form-encoded ones.
	var forms []string
	for _, v := range values {
		forms = append(forms, SentValueSpellings(v)...)
	}
	slices.SortStableFunc(forms, func(a, b string) int { return len(b) - len(a) })
	text := err.Error()
	for _, form := range slices.Compact(forms) {
		if len(form) < minUnboundedCodeRedactLen {
			text = replaceOutsideProtectedWords(text, form, redactedMarker)
		} else {
			text = strings.ReplaceAll(text, form, redactedMarker)
		}
	}
	if text == err.Error() {
		return err
	}
	return &submittedCodeError{text: text, err: err}
}

// StateFingerprint renders an OAuth `state` for a LOG FIELD or an error message
// (issue #1158, review round 2 finding B1).
//
// `state` is the CSRF nonce that binds a callback to the flow that minted it.
// It is not an access credential on its own, but it is the other half of the
// pair an attacker who has read the log needs: with the authorization code AND
// the state, a callback can be replayed against the waiting flow. It was
// written verbatim on five log statements and inside two error messages.
//
// The fingerprint keeps what the log lines actually use it for — correlating
// "Registered waiter" with "callback received" with "dropped, nobody waiting"
// across one flow — while carrying no bytes of the nonce itself. A truncated
// SHA-256 is enough: the values it distinguishes are the handful of flows live
// in one process.
func StateFingerprint(state string) string {
	if state == "" {
		return "(none)"
	}
	sum := sha256.Sum256([]byte(state))
	return "sha256:" + hex.EncodeToString(sum[:])[:12]
}

// callbackParamField renders ONE OAuth callback query parameter for a log
// field, by name.
//
// The authorization `code` is a single-use credential exchangeable for an
// access token at the token endpoint, and it was logged at INFO on every
// successful login — so `~/.mcpproxy/logs/main.log` held a working credential
// for the window before mcpproxy redeemed it, and forever after for any flow
// that failed to complete. It is masked whole: unlike a URL, no part of it is
// diagnostic.
func callbackParamField(name, value string) string {
	switch strings.ToLower(name) {
	case "state":
		return StateFingerprint(value)
	case "code", "access_token", "id_token", "refresh_token", "token", "client_secret":
		if value == "" {
			return ""
		}
		// Not AuditMaskValue: it lets a value shaped like a config reference
		// through, and nothing in a callback is one.
		return bulletMarker
	case "error", "error_description", "error_uri":
		// Provider-authored free text: it has no enclosing key to judge it by
		// and providers do echo request parameters back into it.
		return ScrubUpstreamText(value)
	default:
		if isSensitiveQueryParam(name) {
			if value == "" {
				return ""
			}
			return bulletMarker
		}
		return AuditRedaction.Leaf(name, value)
	}
}

// LogSafeCallbackQuery renders a whole OAuth callback query string for a log
// field, parameter by parameter.
//
// The raw `r.URL.RawQuery` of the callback request was logged at INFO on TWO
// handlers, which put the authorization code on disk a second and third time
// even after the dedicated `code` field was masked. Rendering per parameter
// rather than dropping the field keeps the diagnostic the line exists for:
// WHICH parameters the provider sent back.
func LogSafeCallbackQuery(rawQuery string) string {
	if rawQuery == "" {
		return rawQuery
	}
	if !strings.Contains(rawQuery, "=") {
		// Not a `k=v` query: a bare token, or something that is not a query
		// string at all. ParseQuery would turn it into `<whole thing>=`, which
		// is a rewrite that says nothing; the free-form rule is the honest
		// answer for a string with no parameter names to judge it by.
		return ScrubUpstreamText(rawQuery)
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		// Malformed query: run the whole-string free-form scrubber first so
		// fallback redaction always masks at least as much as ScrubUpstreamText,
		// then additionally mask any `&`-delimited segment whose percent-decoded
		// key names a sensitive callback parameter such as "%63ode=..." (issue #2413).
		base := ScrubUpstreamText(rawQuery)
		rawParts := strings.Split(base, "&")
		for i, part := range rawParts {
			k, v, hasEq := strings.Cut(part, "=")
			if !hasEq || v == "" || v == redactedMarker || v == bulletMarker {
				continue
			}
			unescapedKey, kErr := url.QueryUnescape(k)
			if kErr != nil {
				continue
			}
			lowerKey := strings.ToLower(unescapedKey)
			if lowerKey == "state" || isSensitiveQueryParam(unescapedKey) {
				unescapedVal, vErr := url.QueryUnescape(v)
				if vErr != nil {
					unescapedVal = v
				}
				rawParts[i] = k + "=" + callbackParamField(unescapedKey, unescapedVal)
			}
		}
		return strings.Join(rawParts, "&")
	}
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		for _, v := range values[name] {
			parts = append(parts, name+"="+callbackParamField(name, v))
		}
	}
	return strings.Join(parts, "&")
}
