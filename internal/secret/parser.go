package secret

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

var (
	// secretRefRegex matches ${type:name} patterns anywhere in a string.
	secretRefRegex = regexp.MustCompile(`\$\{([^:}]+):([^}]+)\}`)
)

// ParseSecretRef parses a string that may contain secret references
func ParseSecretRef(input string) (*Ref, error) {
	matches := secretRefRegex.FindStringSubmatch(input)
	if len(matches) != 3 {
		return nil, fmt.Errorf("invalid secret reference format: %s", input)
	}

	return &Ref{
		Type:     strings.TrimSpace(matches[1]),
		Name:     strings.TrimSpace(matches[2]),
		Original: input,
	}, nil
}

// IsSecretRef returns true if the string looks like a secret reference
func IsSecretRef(input string) bool {
	return secretRefRegex.MatchString(input)
}

// IsWholeSecretRef returns true if the string is one secret reference and
// nothing else, so that no literal text remains next to it.
func IsWholeSecretRef(input string) bool {
	return input != "" && secretRefRegex.FindString(input) == input
}

// FindSecretRefs finds all secret references in a string
func FindSecretRefs(input string) []*Ref {
	matches := secretRefRegex.FindAllStringSubmatch(input, -1)
	refs := make([]*Ref, 0, len(matches))

	for _, match := range matches {
		if len(match) == 3 {
			refs = append(refs, &Ref{
				Type:     strings.TrimSpace(match[1]),
				Name:     strings.TrimSpace(match[2]),
				Original: match[0],
			})
		}
	}

	return refs
}

// ExpandSecretRefs replaces all secret references in a string with resolved values.
// Replacements are taken from the original text, so a resolved value that happens
// to contain another reference is left as that value and is not expanded again.
func (r *Resolver) ExpandSecretRefs(ctx context.Context, input string) (string, error) {
	expanded, _, err := r.ExpandSecretRefsWithValues(ctx, input)
	return expanded, err
}

// ExpandSecretRefsWithValues is ExpandSecretRefs that also returns the value
// each reference resolved to, in order, so a caller can later mask them by
// provenance (issue #2396). The values are nil when input held no reference;
// they are secrets and must not be logged or stored.
func (r *Resolver) ExpandSecretRefsWithValues(ctx context.Context, input string) (string, []string, error) {
	if !IsSecretRef(input) {
		return input, nil, nil
	}

	matches := secretRefRegex.FindAllStringSubmatchIndex(input, -1)
	var b strings.Builder
	b.Grow(len(input))
	last := 0
	var values []string
	for _, match := range matches {
		if len(match) < 6 {
			continue
		}
		ref := Ref{
			Type:     strings.TrimSpace(input[match[2]:match[3]]),
			Name:     strings.TrimSpace(input[match[4]:match[5]]),
			Original: input[match[0]:match[1]],
		}
		value, err := r.Resolve(ctx, ref)
		if err != nil {
			return "", nil, fmt.Errorf("failed to resolve secret %s: %w", ref.Original, err)
		}
		values = append(values, value)
		b.WriteString(input[last:match[0]])
		b.WriteString(value)
		last = match[1]
	}
	b.WriteString(input[last:])
	return b.String(), values, nil
}

// MaskSecretValue masks a secret value for safe display. Length and the
// kept prefix and suffix are counted in characters, not bytes, so a
// multi-byte value is not cut in the middle of a character.
func MaskSecretValue(value string) string {
	runes := []rune(value)
	if len(runes) <= 4 {
		return "****"
	}
	if len(runes) <= 8 {
		return string(runes[:2]) + "****"
	}
	return string(runes[:3]) + "****" + string(runes[len(runes)-2:])
}

// DetectPotentialSecret analyzes a string to determine if it might be a secret
func DetectPotentialSecret(value, fieldName string) (isSecret bool, confidence float64) {
	if value == "" {
		return false, 0.0
	}

	confidence = 0.0

	// Field name indicators
	fieldLower := strings.ToLower(fieldName)
	secretKeywords := []string{
		"password", "passwd", "pass", "secret", "key", "token",
		"auth", "credential", "cred", "api_key", "apikey",
		"client_secret", "private", "priv",
	}

	for _, keyword := range secretKeywords {
		if strings.Contains(fieldLower, keyword) {
			confidence += 0.4
			break
		}
	}

	// Value characteristics
	if len(value) >= 16 {
		confidence += 0.2
	}
	if len(value) >= 32 {
		confidence += 0.1
	}

	// Contains base64-like characters
	if regexp.MustCompile(`^[A-Za-z0-9+/]+=*$`).MatchString(value) && len(value) >= 16 {
		confidence += 0.3
	}

	// Contains hex-like characters
	if regexp.MustCompile(`^[a-fA-F0-9]+$`).MatchString(value) && len(value) >= 16 {
		confidence += 0.2
	}

	// High entropy (simple check)
	if hasHighEntropy(value) {
		confidence += 0.2
	}

	// Avoid false positives for common non-secrets
	if isCommonNonSecret(value) {
		confidence *= 0.1
	}

	return confidence >= 0.5, confidence
}

// hasHighEntropy performs a simple entropy check
func hasHighEntropy(s string) bool {
	if len(s) < 8 {
		return false
	}

	charCount := make(map[rune]int)
	for _, char := range s {
		charCount[char]++
	}

	// If most characters are unique, it has high entropy
	uniqueChars := len(charCount)
	return float64(uniqueChars)/float64(len(s)) > 0.6
}

// isCommonNonSecret returns true for common values that are not secrets
func isCommonNonSecret(value string) bool {
	commonValues := []string{
		"localhost", "127.0.0.1", "example.com", "test", "admin",
		"user", "guest", "demo", "true", "false", "enabled", "disabled",
		"http://", "https://", "file://", "/tmp/", "/var/", "/usr/",
	}

	valueLower := strings.ToLower(value)
	for _, common := range commonValues {
		if strings.Contains(valueLower, common) {
			return true
		}
	}

	return false
}
