package security

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// ExpandPath expands environment variables and home directory in a path
// Supports: ~, $HOME, %USERPROFILE%, %APPDATA%, %LOCALAPPDATA%, %SYSTEMROOT%
func ExpandPath(path string) string {
	if path == "" {
		return path
	}

	// Expand ~ to home directory
	if strings.HasPrefix(path, "~") {
		home, err := os.UserHomeDir()
		if err == nil {
			path = home + path[1:]
		}
	}

	// Expand environment variables
	// Handle both Unix ($VAR) and Windows (%VAR%) style
	path = os.ExpandEnv(path)

	// Handle Windows-style environment variables that weren't expanded
	// (in case running on non-Windows or env var not set)
	windowsEnvPattern := regexp.MustCompile(`%([^%]+)%`)
	path = windowsEnvPattern.ReplaceAllStringFunc(path, func(match string) string {
		varName := match[1 : len(match)-1]
		if val := os.Getenv(varName); val != "" {
			return val
		}
		return match // Keep original if not found
	})

	return path
}

// NormalizePath normalizes a path for the current platform
// - Handles forward/backward slashes
// - Expands environment variables
// - Normalizes case on Windows
func NormalizePath(path string) string {
	path = ExpandPath(path)

	// Normalize slashes
	if runtime.GOOS == "windows" {
		path = strings.ReplaceAll(path, "/", "\\")
	} else {
		path = strings.ReplaceAll(path, "\\", "/")
	}

	// Clean the path
	path = filepath.Clean(path)

	// Normalize case on Windows
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}

	return path
}

// MatchesPathPattern checks if the content contains a path matching the pattern
// Uses glob-style matching
//
// A pattern with no path separator (`*.pem`, `.env`, `*service_account*.json`)
// names a file, so it is matched against each extracted path's last element
// (issue #2113): `/api/foo.keys/list` does not match `*.key` because a
// directory happens to contain ".key". A separator-free pattern without a
// wildcard also covers its dotted variants (`.env` covers `.env.staging`).
// Patterns with a separator keep full-path glob and substring matching.
func MatchesPathPattern(content, pattern string) bool {
	if pattern == "" {
		return false
	}

	// Expand pattern
	pattern = ExpandPath(pattern)
	normalizedPattern := NormalizePath(pattern)
	fileNameOnly := !strings.ContainsAny(pattern, `/\`)
	hasWildcard := strings.ContainsAny(pattern, "*?[")

	// Extract potential paths from content
	paths := ExtractPaths(content)

	for _, path := range paths {
		// Normalize for comparison
		normalizedPath := NormalizePath(path)

		// Direct match
		if normalizedPath == normalizedPattern {
			return true
		}

		if fileNameOnly {
			base := filepath.Base(normalizedPath)
			if matched, _ := filepath.Match(normalizedPattern, base); matched {
				return true
			}
			if !hasWildcard && strings.HasPrefix(base, normalizedPattern+".") {
				return true
			}
			continue
		}

		// Glob match
		matched, _ := filepath.Match(normalizedPattern, normalizedPath)
		if matched {
			return true
		}

		// Check if path contains the pattern (for partial matches)
		// Remove leading * for substring matching
		patternBase := strings.TrimPrefix(normalizedPattern, "*")
		if patternBase != "" && strings.Contains(normalizedPath, patternBase) {
			return true
		}
	}

	return false
}

// Path extraction patterns, compiled once.
var (
	unixPathPattern = regexp.MustCompile(`(?:^|[\s"'=:])(/[a-zA-Z0-9._\-/]+)`)
	homePathPattern = regexp.MustCompile(`(?:^|[\s"'=:])(~[a-zA-Z0-9._\-/]*)`)
	winPathPattern  = regexp.MustCompile(`(?:^|[\s"'=:])([A-Za-z]:\\[a-zA-Z0-9._\-\\]+|%[A-Z_]+%[\\\/][a-zA-Z0-9._\-\\\/]+)`)
	relPathPattern  = regexp.MustCompile(`(?:^|[\s"'=:])(\.?[a-zA-Z0-9_\-]+(?:/[a-zA-Z0-9._\-]+)+)`)

	// Sensitive file extensions. A longer alternative goes before its prefix
	// (keystore before key) so leftmost-first matching picks the whole one.
	sensitiveFileExt = `(?:keystore|pgpass|kdbx|pem|key|ppk|p12|pfx|jks|env)`
	// name.ext candidates: a stem of file-name characters, then the extension.
	bareFileNamePattern = regexp.MustCompile(`[a-zA-Z0-9._\-]+\.` + sensitiveFileExt)
	// Dotfile candidates: .env, .env.local, .key ... (empty stem, optional
	// dotted suffixes).
	dotFileNamePattern = regexp.MustCompile(`\.` + sensitiveFileExt + `(?:\.[a-zA-Z0-9_\-]+)*`)
)

// ExtractPaths extracts potential file paths from content
func ExtractPaths(content string) []string {
	var paths []string
	seen := make(map[string]bool)
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}

	// Unix-style absolute paths
	for _, match := range unixPathPattern.FindAllStringSubmatch(content, -1) {
		if len(match) > 1 {
			add(match[1])
		}
	}

	// Unix home-relative paths
	for _, match := range homePathPattern.FindAllStringSubmatch(content, -1) {
		if len(match) > 1 {
			add(match[1])
		}
	}

	// Windows-style paths (C:\..., %USERPROFILE%\...)
	for _, match := range winPathPattern.FindAllStringSubmatch(content, -1) {
		if len(match) > 1 {
			add(match[1])
		}
	}

	// Relative paths with sensitive indicators
	for _, match := range relPathPattern.FindAllStringSubmatch(content, -1) {
		if len(match) > 1 && isSensitiveRelPath(match[1]) {
			add(match[1])
		}
	}

	// File names that might be sensitive (name.ext and dotfiles). Each
	// candidate is kept only when the text around it delimits a file name
	// rather than code (issue #2113); see fileNameDelimited.
	for _, re := range []*regexp.Regexp{bareFileNamePattern, dotFileNamePattern} {
		for _, loc := range re.FindAllStringIndex(content, -1) {
			if start, ok := fileNameDelimited(content, loc[0], loc[1]); ok {
				add(content[start:loc[1]])
			}
		}
	}

	return paths
}

// maxOperatorLookahead bounds how many blanks fileNameDelimited skips when
// looking for an operator after a candidate.
const maxOperatorLookahead = 16

// fileNameDelimited reports whether content[start:end], a name.ext or
// dotfile candidate, stands as a file name, and where that name begins. It is
// an allow-list of the delimiters a file name has in prose, shell, config and
// string literals, checked on the bytes around the candidate (RE2 has no
// lookaround). A JSON escape (\n, \", \u0020 ...) counts as the byte it
// encodes, since the scanned arguments are usually JSON.
//
// Before: start of text, a blank, a quote or backtick, '=', or a path
// separator ('/' or '\'). Anything else (an identifier character, '.', '$',
// '?', ')', ']', ':' ...) makes the candidate the tail of an expression such
// as obj?.key or {k:x.key}. A candidate that starts inside an escape
// (\nserver.key, \u0026item.key) begins after it.
//
// After: end of text, a blank, a quote, or sentence punctuation ('.', ':',
// '!') followed by a blank, a quote or the end. An identifier character, '.'
// plus a name, '(', '[', ')', ']', '}', ';', ',' or '?' is member access, a
// call, indexing or an expression (x.keyboard, process.env.HOME, d.keys(),
// a.pfx[0], i => i.key). A candidate opened by a quote must be closed by the
// same quote, so "e.key === ..." at the start of a JSON string value is not
// the quoted name "e.key". Blanks followed by '=', '!=', '?', '+' or '%' make
// it an operand (self.key = key, x.env != "prod", cfg.key ? a : b).
//
// Known limits, all deliberate: a member access alone between blanks or at
// the end of a value (`return x.key`, `const e = process.env`) is lexically a
// shell argument (`cat x.key`) and is reported; an unquoted name directly
// followed by ';', ',', ')', '|' or '>' (`cat a.key;echo`, `use a.key, then`,
// `cat a.key>out`) is lexically code (`item.key;`, `{k: x.key, l: y}`,
// `x.key||y`, minified `x.key>0`) and is not;
// a quoted name such as "a.key" (a lodash path) is reported.
func fileNameDelimited(content string, start, end int) (int, bool) {
	start, before, ok := fileNameOpening(content, start)
	if !ok || start >= end {
		return 0, false
	}
	return start, fileNameClosing(content, end, before)
}

// fileNameOpening checks the byte before a candidate starting at start and
// returns where the name begins and that byte (0 at the start of text).
func fileNameOpening(content string, start int) (int, byte, bool) {
	if start == 0 {
		return 0, 0, true
	}
	c := content[start-1]
	if c == '\\' {
		if b, width, ok := escapeAt(content, start-1); ok {
			// The candidate's first bytes are the escape's tail.
			return start - 1 + width, b, opensFileName(b)
		}
		return start, c, true // a raw path separator: C:\certs\server.pem
	}
	if opensFileName(c) {
		return start, c, true
	}
	// An escape that ends right here and decodes to an opening delimiter:
	// ".env" at the start of an escaped line (\n.env).
	if b, ok := escapeEndingAt(content, start); ok && opensFileName(b) {
		return start, b, true
	}
	return 0, 0, false
}

// fileNameClosing checks what follows a candidate ending at end, given the
// byte before it.
func fileNameClosing(content string, end int, before byte) bool {
	if end == len(content) {
		return !isQuote(before)
	}

	// The byte after the candidate, an escape read as the byte it encodes;
	// next is where the text continues after it.
	after, next := content[end], end+1
	if after == '\\' {
		b, width, ok := escapeAt(content, end)
		if !ok {
			return false
		}
		after, next = b, end+width
	}

	if isQuote(before) {
		return after == before
	}

	switch {
	case isBlank(after):
		return !operandFollows(content, next)
	case isQuote(after):
		return true
	case after == '.' || after == ':' || after == '!':
		// Sentence punctuation: "the key is server.key." / "server.pem: bad"
		if next == len(content) {
			return true
		}
		c := content[next]
		return isBlank(c) || isQuote(c) || c == '\\'
	}
	return false
}

// opensFileName reports whether c may stand right before a file name: a
// blank, a quote, '=', or a path separator.
func opensFileName(c byte) bool {
	return isBlank(c) || isQuote(c) || c == '=' || c == '/' || c == '\\'
}

// operandFollows reports whether, after at most maxOperatorLookahead blanks
// from i, the text continues with an assignment, comparison, ternary or '+'
// operator ('=', '!=', '?', '+', '%'). Operators that are also shell syntax
// ('|', '&', '<', '>', '-', '/', '*') are not counted.
func operandFollows(content string, i int) bool {
	limit := i + maxOperatorLookahead
	for i < len(content) && i < limit && (content[i] == ' ' || content[i] == '\t') {
		i++
	}
	if i >= len(content) {
		return false
	}
	switch content[i] {
	case '=', '?', '+', '%':
		return true
	case '!':
		return i+1 < len(content) && content[i+1] == '='
	}
	return false
}

// escapeAt decodes the JSON escape starting at content[i] ('\\'): \n \r \t
// \" \' \/ and \uXXXX (a non-ASCII one decodes to 0, which delimits
// nothing). width is the escape's length.
func escapeAt(content string, i int) (b byte, width int, ok bool) {
	if i+1 >= len(content) || content[i] != '\\' {
		return 0, 0, false
	}
	switch c := content[i+1]; c {
	case 'n':
		return '\n', 2, true
	case 'r':
		return '\r', 2, true
	case 't':
		return '\t', 2, true
	case '"', '\'', '/':
		return c, 2, true
	case 'u':
		if r, ok := decodeJSONUnicodeEscape(content, i); ok {
			return asciiOrZero(r), 6, true
		}
	}
	return 0, 0, false
}

// escapeEndingAt decodes a JSON escape that ends right before content[i]:
// a two-byte \n \r \t, or a \uXXXX of an ASCII byte.
func escapeEndingAt(content string, i int) (byte, bool) {
	if r, ok := decodeJSONUnicodeEscape(content, i-6); ok {
		return asciiOrZero(r), true
	}
	if i >= 2 && content[i-2] == '\\' {
		if b, width, ok := escapeAt(content, i-2); ok && width == 2 && b != '"' && b != '\'' && b != '/' {
			return b, true
		}
	}
	return 0, false
}

// asciiOrZero returns r as a byte, or 0 (which delimits nothing) when r is
// not ASCII.
func asciiOrZero(r rune) byte {
	if r >= 0x80 {
		return 0
	}
	return byte(r)
}

// decodeJSONUnicodeEscape decodes a \uXXXX escape starting at content[i].
func decodeJSONUnicodeEscape(content string, i int) (rune, bool) {
	if i < 0 || i > len(content)-6 || content[i] != '\\' || content[i+1] != 'u' {
		return 0, false
	}
	var v rune
	for _, h := range []byte(content[i+2 : i+6]) {
		var d rune
		switch {
		case h >= '0' && h <= '9':
			d = rune(h - '0')
		case h >= 'a' && h <= 'f':
			d = rune(h-'a') + 10
		case h >= 'A' && h <= 'F':
			d = rune(h-'A') + 10
		default:
			return 0, false
		}
		v = v*16 + d
	}
	return v, true
}

func isBlank(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isQuote(c byte) bool {
	return c == '"' || c == '\'' || c == '`'
}

// isSensitiveRelPath checks if a relative path contains sensitive indicators
func isSensitiveRelPath(path string) bool {
	sensitiveIndicators := []string{
		".ssh", ".aws", ".azure", ".kube", ".config/gcloud",
		".docker", ".npmrc", ".pypirc", ".netrc", ".git-credentials",
		".env", "secrets", "credentials", "config.json",
	}

	pathLower := strings.ToLower(path)
	for _, indicator := range sensitiveIndicators {
		if strings.Contains(pathLower, indicator) {
			return true
		}
	}
	return false
}

// GetCurrentPlatform returns the current OS identifier
func GetCurrentPlatform() string {
	return runtime.GOOS
}

// IsPlatformMatch checks if a platform specifier matches the current OS
// Supports: "all", "linux", "darwin", "windows"
func IsPlatformMatch(platform string) bool {
	if platform == "" || platform == "all" {
		return true
	}
	return platform == runtime.GOOS
}

// GetFilePathPatterns returns the built-in sensitive file path patterns
func GetFilePathPatterns() []*FilePathPattern {
	return []*FilePathPattern{
		// SSH keys
		{
			Name:     "ssh_private_key",
			Category: "ssh",
			Severity: SeverityCritical,
			Patterns: []string{
				"~/.ssh/id_rsa",
				"~/.ssh/id_dsa",
				"~/.ssh/id_ecdsa",
				"~/.ssh/id_ed25519",
				"~/.ssh/*_key",
				"%USERPROFILE%\\.ssh\\id_rsa",
				"%USERPROFILE%\\.ssh\\id_dsa",
				"%USERPROFILE%\\.ssh\\id_ecdsa",
				"%USERPROFILE%\\.ssh\\id_ed25519",
			},
			Platform: "all",
		},
		// AWS credentials
		{
			Name:     "aws_credentials",
			Category: "cloud",
			Severity: SeverityCritical,
			Patterns: []string{
				"~/.aws/credentials",
				"~/.aws/config",
				"%USERPROFILE%\\.aws\\credentials",
				"%USERPROFILE%\\.aws\\config",
			},
			Platform: "all",
		},
		// GCP credentials
		{
			Name:     "gcp_credentials",
			Category: "cloud",
			Severity: SeverityCritical,
			Patterns: []string{
				"~/.config/gcloud/application_default_credentials.json",
				"~/.config/gcloud/credentials.db",
				"*service_account*.json",
			},
			Platform: "all",
		},
		// Azure credentials
		{
			Name:     "azure_credentials",
			Category: "cloud",
			Severity: SeverityCritical,
			Patterns: []string{
				"~/.azure/accessTokens.json",
				"~/.azure/azureProfile.json",
				"%USERPROFILE%\\.azure\\accessTokens.json",
				"%USERPROFILE%\\.azure\\azureProfile.json",
			},
			Platform: "all",
		},
		// Kubernetes
		{
			Name:     "kubeconfig",
			Category: "cloud",
			Severity: SeverityHigh,
			Patterns: []string{
				"~/.kube/config",
				"%USERPROFILE%\\.kube\\config",
			},
			Platform: "all",
		},
		// Docker
		{
			Name:     "docker_config",
			Category: "cloud",
			Severity: SeverityHigh,
			Patterns: []string{
				"~/.docker/config.json",
				"%USERPROFILE%\\.docker\\config.json",
			},
			Platform: "all",
		},
		// Environment files
		{
			Name:     "env_file",
			Category: "env",
			Severity: SeverityHigh,
			Patterns: []string{
				".env",
				".env.local",
				".env.production",
				".env.development",
				"*.env",
			},
			Platform: "all",
		},
		// Private key files
		{
			Name:     "private_key_file",
			Category: "keys",
			Severity: SeverityCritical,
			Patterns: []string{
				"*.pem",
				"*.key",
				"*.ppk",
				"*.p12",
				"*.pfx",
				"*.kdbx",
				"*.pgpass",
			},
			Platform: "all",
		},
		// Git credentials
		{
			Name:     "git_credentials",
			Category: "vcs",
			Severity: SeverityHigh,
			Patterns: []string{
				"~/.git-credentials",
				"~/.gitconfig",
				"%USERPROFILE%\\.git-credentials",
				"%USERPROFILE%\\.gitconfig",
			},
			Platform: "all",
		},
		// NPM/PyPI credentials
		{
			Name:     "package_registry_credentials",
			Category: "registry",
			Severity: SeverityHigh,
			Patterns: []string{
				"~/.npmrc",
				"~/.pypirc",
				"~/.netrc",
				"%USERPROFILE%\\.npmrc",
				"%USERPROFILE%\\.pypirc",
				"%USERPROFILE%\\.netrc",
			},
			Platform: "all",
		},
		// macOS specific
		{
			Name:     "macos_keychain",
			Category: "keychain",
			Severity: SeverityCritical,
			Patterns: []string{
				"~/Library/Keychains/*",
				"/Library/Keychains/*",
			},
			Platform: "darwin",
		},
		// Windows specific
		{
			Name:     "windows_credentials",
			Category: "windows",
			Severity: SeverityCritical,
			Patterns: []string{
				"%LOCALAPPDATA%\\Microsoft\\Credentials\\*",
				"%APPDATA%\\Microsoft\\Credentials\\*",
			},
			Platform: "windows",
		},
		// Linux specific
		{
			Name:     "linux_shadow",
			Category: "linux",
			Severity: SeverityCritical,
			Patterns: []string{
				"/etc/shadow",
				"/etc/passwd",
				"/etc/sudoers",
			},
			Platform: "linux",
		},
	}
}
