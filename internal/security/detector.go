package security

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/patterns"
)

const (
	// MaxDetectionsPerScan limits the number of detections per scan
	MaxDetectionsPerScan = 50
)

// Detector scans data for sensitive information
type Detector struct {
	patterns       []*Pattern
	filePatterns   []*FilePathPattern
	customPatterns []*Pattern
	config         *config.SensitiveDataDetectionConfig
	mu             sync.RWMutex
}

// NewDetector creates a new detector with the given configuration
func NewDetector(cfg *config.SensitiveDataDetectionConfig) *Detector {
	if cfg == nil {
		cfg = config.DefaultSensitiveDataDetectionConfig()
	}

	d := &Detector{
		config: cfg,
	}
	d.loadBuiltinPatterns()
	d.loadFilePathPatterns()
	d.loadCustomPatterns()
	return d
}

// Scan checks data for sensitive information
func (d *Detector) Scan(arguments, response string) *Result {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if !d.config.IsEnabled() {
		return &Result{Detected: false}
	}

	start := time.Now()
	result := NewResult()

	// Scan arguments
	if d.config.ScanRequests && arguments != "" {
		d.scanContent(arguments, "arguments", result)
	}

	// Scan response
	if d.config.ScanResponses && response != "" {
		d.scanContent(response, "response", result)
	}

	result.ScanDurationMs = time.Since(start).Milliseconds()
	return result
}

// Redact scans content for sensitive data and replaces every detected secret
// with a category-tagged placeholder (`[REDACTED:<category>]`), returning the
// sanitized string and the list of detections that drove each replacement
// (Spec 054 Track B). It is additive and does not alter Scan behavior.
//
// Patterns are applied sequentially over the evolving string. Matches that fail
// validation or are known examples are left untouched. The number of detections
// is capped at MaxDetectionsPerScan.
func (d *Detector) Redact(content string) (redacted string, detections []Detection) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if !d.config.IsEnabled() {
		return content, nil
	}

	redacted = content
	allPatterns := append(d.patterns, d.customPatterns...)

	for _, pattern := range allPatterns {
		if len(detections) >= MaxDetectionsPerScan {
			break
		}

		// Respect category enablement.
		if !d.config.IsCategoryEnabled(string(pattern.Category)) {
			continue
		}

		category := string(pattern.Category)
		placeholder := "[REDACTED:" + category + "]"

		// pattern.Match already filters through the pattern's validator (and
		// delegate normalization). We additionally guard with IsValid /
		// IsKnownExample so example values are never redacted.
		matches := pattern.Match(redacted)
		recorded := false
		for _, match := range matches {
			if len(detections) >= MaxDetectionsPerScan {
				break
			}
			if match == "" {
				continue
			}
			if !pattern.IsValid(match) || pattern.IsKnownExample(match) {
				continue
			}

			redacted = strings.ReplaceAll(redacted, match, placeholder)

			if !recorded {
				detections = append(detections, Detection{
					Type:            pattern.Name,
					Category:        category,
					Severity:        string(pattern.Severity),
					Location:        "response",
					IsLikelyExample: false,
				})
				recorded = true
			}
		}
	}

	return redacted, detections
}

// scanContent scans content for sensitive data
func (d *Detector) scanContent(content, location string, result *Result) {
	// Truncate if needed
	maxSize := d.config.GetMaxPayloadSize()
	if len(content) > maxSize {
		content = content[:maxSize]
		result.Truncated = true
	}

	// Check regex patterns
	d.scanPatterns(content, location, result)

	// Check file paths
	d.scanFilePaths(content, location, result)

	// Check high-entropy strings
	if d.config.IsCategoryEnabled("high_entropy") {
		d.scanHighEntropy(content, location, result)
	}
}

// scanPatterns checks content against all regex patterns
func (d *Detector) scanPatterns(content, location string, result *Result) {
	allPatterns := append(d.patterns, d.customPatterns...)

	for _, pattern := range allPatterns {
		if len(result.Detections) >= MaxDetectionsPerScan {
			break
		}

		// Check if category is enabled
		if !d.config.IsCategoryEnabled(string(pattern.Category)) {
			continue
		}

		// Result keeps one detection per type and location, so classify every
		// match first: a real key anywhere wins over a known example or an
		// identifier-glued match, whichever came first.
		found, real := false, false
		for _, m := range pattern.reportMatches(content) {
			if !pattern.IsValid(m.text) {
				continue
			}
			found = true
			if !m.glued && !pattern.IsKnownExample(m.text) {
				real = true
				break
			}
		}
		if !found {
			continue
		}
		result.AddDetection(Detection{
			Type:            pattern.Name,
			Category:        string(pattern.Category),
			Severity:        string(pattern.Severity),
			Location:        location,
			IsLikelyExample: !real,
		})
	}
}

// reportMatch is one match as the reporting path sees it.
type reportMatch struct {
	text  string
	glued bool // continues an identifier (see gluedToIdentifier)
}

// reportMatches returns the pattern's matches for Scan. For a pattern with a
// fixed credential prefix each match also says whether it is glued to an
// identifier. Every match Match returns is still returned: this only
// classifies, so Scan's Detected stays fail-closed.
func (p *Pattern) reportMatches(content string) []reportMatch {
	if p.delegate == nil || !p.delegate.IdentifierBoundary() {
		ms := p.Match(content)
		out := make([]reportMatch, len(ms))
		for i, m := range ms {
			out[i] = reportMatch{text: m}
		}
		return out
	}
	locs := p.delegate.MatchIndex(content)
	out := make([]reportMatch, len(locs))
	for i, loc := range locs {
		out[i] = reportMatch{text: content[loc[0]:loc[1]], glued: p.gluedMatch(content, loc[0], loc[1])}
	}
	return out
}

// maxGluedRetries bounds the re-search inside a glued match; past it the
// match is reported as real (the fail-closed direction).
const maxGluedRetries = 8

// gluedLookahead is how far past a glued match's end a key that starts inside
// it may extend. Regex matches do not overlap, so a key that starts inside a
// glued match can end after it (a fixed-width AIza… key whose first bytes a
// glued match consumed); 256 bytes covers every fixed-width built-in pattern.
const gluedLookahead = 256

// gluedMatch reports whether the match content[start:end] is glued to an
// identifier. A word that ends in the prefix can swallow a real key right
// after it ("risk-" + "sk-proj-…" matches from the "sk" of "risk"), so a glued
// match is searched again from its next byte: if another match starts inside
// it on a boundary, it is real. Each search covers the rest of the match plus
// gluedLookahead bytes, at most maxGluedRetries+1 times.
func (p *Pattern) gluedMatch(content string, start, end int) bool {
	for range maxGluedRetries + 1 {
		if !gluedToIdentifier(content, start) {
			return false
		}
		limit := min(len(content), end+gluedLookahead)
		if start+1 >= limit {
			return true
		}
		sub := p.delegate.MatchIndex(content[start+1 : limit])
		if len(sub) == 0 || start+1+sub[0][0] >= end {
			// Nothing starts inside this match; a later match is found by
			// the outer FindAll and classified on its own.
			return true
		}
		start += 1 + sub[0][0]
	}
	return false
}

// gluedToIdentifier reports whether a match starting at content[start]
// continues an identifier rather than starting a value: the byte before it is
// an identifier byte ([A-Za-z0-9_$]), or a '.' of member access (after an
// identifier byte, ')' or ']'). Scanned content is often JSON-encoded, so a
// JSON escape right before the match (\n, \t, \uXXXX, …) counts as the
// character it decodes to. One look back, no scan: bounded by construction.
// Anything else — start of content, whitespace, quotes, '=', ':', '-', a
// non-ASCII byte — is a boundary, the fail-closed (reported) direction.
func gluedToIdentifier(content string, start int) bool {
	if start <= 0 || start > len(content) {
		return false
	}
	c, width := charBefore(content, start)
	if isIdentifierByte(c) {
		return true
	}
	if c == '.' && width == 1 && start >= 2 {
		prev, _ := charBefore(content, start-1)
		return isIdentifierByte(prev) || prev == ')' || prev == ']'
	}
	return false
}

// charBefore returns the character that ends right before content[i] and how
// many raw bytes it takes, decoding a JSON escape (\n, \t, \uXXXX, … via
// escapeEndingAt, plus \b and \f, which that shared helper does not decode;
// both are control characters, returned as 0). A non-ASCII escape is 0 too.
func charBefore(content string, i int) (byte, int) {
	if i <= 0 || i > len(content) {
		return 0, 0
	}
	if b, ok := escapeEndingAt(content, i); ok {
		if i >= 6 {
			if _, uok := decodeJSONUnicodeEscape(content, i-6); uok {
				return b, 6
			}
		}
		return b, 2
	}
	if c := content[i-1]; (c == 'b' || c == 'f') && i >= 2 && content[i-2] == '\\' {
		return 0, 2
	}
	return content[i-1], 1
}

func isIdentifierByte(c byte) bool {
	return c == '_' || c == '$' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// scanFilePaths checks for sensitive file path access
func (d *Detector) scanFilePaths(content, location string, result *Result) {
	if !d.config.IsCategoryEnabled("sensitive_file") {
		return
	}

	for _, fp := range d.filePatterns {
		if len(result.Detections) >= MaxDetectionsPerScan {
			break
		}

		// Check platform compatibility
		if !IsPlatformMatch(fp.Platform) {
			continue
		}

		// Check each pattern
		for _, pattern := range fp.Patterns {
			if MatchesPathPattern(content, pattern) {
				detection := Detection{
					Type:     fp.Name,
					Category: "sensitive_file",
					Severity: string(fp.Severity),
					Location: location,
				}
				result.AddDetection(detection)
				break // One match per file pattern is enough
			}
		}
	}
}

// scanHighEntropy checks for high-entropy strings
func (d *Detector) scanHighEntropy(content, location string, result *Result) {
	threshold := d.config.GetEntropyThreshold()
	matches := FindHighEntropyStrings(content, threshold, 5)

	for _, match := range matches {
		if len(result.Detections) >= MaxDetectionsPerScan {
			break
		}

		// Skip if it looks like a known pattern (already detected)
		if d.isAlreadyDetected(match, result) {
			continue
		}

		detection := Detection{
			Type:     "high_entropy_string",
			Category: "high_entropy",
			Severity: string(SeverityMedium),
			Location: location,
		}
		result.AddDetection(detection)
	}
}

// isAlreadyDetected checks if a string was already detected by another pattern
func (d *Detector) isAlreadyDetected(s string, result *Result) bool {
	for _, pattern := range d.patterns {
		matches := pattern.Match(s)
		if len(matches) > 0 {
			return true
		}
	}
	return false
}

// ReloadConfig reloads the detector configuration
func (d *Detector) ReloadConfig(cfg *config.SensitiveDataDetectionConfig) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if cfg == nil {
		cfg = config.DefaultSensitiveDataDetectionConfig()
	}

	d.config = cfg
	d.loadCustomPatterns() // Reload custom patterns
}

// loadBuiltinPatterns loads all built-in detection patterns
func (d *Detector) loadBuiltinPatterns() {
	d.patterns = make([]*Pattern, 0)

	// Load patterns from subpackages and convert to security.Pattern
	d.patterns = append(d.patterns, convertPatterns(patterns.GetCloudPatterns())...)
	d.patterns = append(d.patterns, convertPatterns(patterns.GetKeyPatterns())...)
	d.patterns = append(d.patterns, convertPatterns(patterns.GetTokenPatterns())...)
	d.patterns = append(d.patterns, convertPatterns(patterns.GetDatabasePatterns())...)
	d.patterns = append(d.patterns, convertPatterns(patterns.GetCreditCardPatterns())...)
}

// convertPatterns converts patterns.Pattern slice to security.Pattern slice
func convertPatterns(pats []*patterns.Pattern) []*Pattern {
	result := make([]*Pattern, len(pats))
	for i, p := range pats {
		result[i] = convertPattern(p)
	}
	return result
}

// convertPattern converts a patterns.Pattern to a security.Pattern
func convertPattern(p *patterns.Pattern) *Pattern {
	return &Pattern{
		Name:        p.Name,
		Description: p.Description,
		Category:    Category(p.Category),
		Severity:    Severity(p.Severity),
		// Delegate Match() and IsKnownExample() to the original patterns.Pattern
		// which already handles validator filtering and normalization
		delegate: p,
	}
}

// loadFilePathPatterns loads file path detection patterns
func (d *Detector) loadFilePathPatterns() {
	d.filePatterns = GetFilePathPatterns()
}

// loadCustomPatterns loads user-defined patterns from config
func (d *Detector) loadCustomPatterns() {
	d.customPatterns = make([]*Pattern, 0)

	if d.config == nil || len(d.config.CustomPatterns) == 0 {
		return
	}

	for _, cp := range d.config.CustomPatterns {
		pattern := buildCustomPattern(cp)
		if pattern != nil {
			d.customPatterns = append(d.customPatterns, pattern)
		}
	}

	// Also add keyword patterns
	if len(d.config.SensitiveKeywords) > 0 {
		keywordPattern := NewPattern("sensitive_keyword").
			WithKeywords(d.config.SensitiveKeywords...).
			WithCategory(CategoryCustom).
			WithSeverity(SeverityLow).
			Build()
		d.customPatterns = append(d.customPatterns, keywordPattern)
	}
}

// buildCustomPattern builds a Pattern from a CustomPattern config
func buildCustomPattern(cp config.CustomPattern) *Pattern {
	if cp.Name == "" {
		return nil
	}

	builder := NewPattern(cp.Name)

	// Set pattern (regex or keywords)
	if cp.Regex != "" {
		// Config is user-edited and not validated on load; an invalid regex
		// must drop this one pattern, not panic in WithRegex's MustCompile.
		if _, err := regexp.Compile(cp.Regex); err != nil {
			return nil
		}
		builder.WithRegex(cp.Regex)
	} else if len(cp.Keywords) > 0 {
		builder.WithKeywords(cp.Keywords...)
	} else {
		return nil // No pattern defined
	}

	// Set category
	category := CategoryCustom
	if cp.Category != "" {
		category = Category(cp.Category)
	}
	builder.WithCategory(category)

	// Set severity
	severity := SeverityMedium
	switch strings.ToLower(cp.Severity) {
	case "critical":
		severity = SeverityCritical
	case "high":
		severity = SeverityHigh
	case "medium":
		severity = SeverityMedium
	case "low":
		severity = SeverityLow
	}
	builder.WithSeverity(severity)

	return builder.Build()
}
