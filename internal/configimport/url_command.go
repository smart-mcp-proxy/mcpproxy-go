package configimport

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwords"
)

// URLParser parses a single pasted http(s):// URL into one remote server
// (Spec 109 FR-064). Preview never contacts the URL — Parse only validates
// its shape.
type URLParser struct{}

// Format implements Parser.
func (p *URLParser) Format() ConfigFormat { return FormatURL }

// Parse implements Parser.
func (p *URLParser) Parse(content []byte) ([]*ParsedServer, error) {
	raw := strings.TrimSpace(string(content))
	u, err := url.Parse(raw)
	if err != nil || hasWhitespace(raw) || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &ImportError{
			Type:    "invalid_url",
			Message: fmt.Sprintf("not a valid http(s) URL: %q", raw),
		}
	}

	return []*ParsedServer{{
		Name:         SuggestNameFromURL(u),
		SourceFormat: FormatURL,
		Fields: map[string]interface{}{
			"url":      raw,
			"protocol": "http",
		},
	}}, nil
}

// CommandParser parses a single pasted command line into one local/stdio
// server (Spec 109 FR-064), splitting it with the shared quote-aware
// tokenizer. Preview never executes anything — Parse only tokenizes text.
type CommandParser struct{}

// Format implements Parser.
func (p *CommandParser) Format() ConfigFormat { return FormatCommand }

// Parse implements Parser.
func (p *CommandParser) Parse(content []byte) ([]*ParsedServer, error) {
	raw := strings.TrimSpace(string(content))
	parts, written, err := shellwords.SplitRaw(raw)
	if err != nil {
		return nil, &ImportError{Type: "invalid_command", Message: fmt.Sprintf("could not parse command line: %v", err)}
	}
	if len(parts) == 0 {
		return nil, &ImportError{Type: "invalid_command", Message: "command line is empty"}
	}
	env, parts := splitEnvAssignments(parts, written)
	if len(parts) == 0 {
		return nil, &ImportError{Type: "invalid_command", Message: "command line has environment variables but no command"}
	}

	fields := map[string]interface{}{
		"command":  parts[0],
		"protocol": "stdio",
	}
	if len(parts) > 1 {
		fields["args"] = parts[1:]
	}
	if len(env) > 0 {
		fields["env"] = env
	}

	var warnings []string
	if w := dockerRunEnvWarning(parts[0], parts[1:], env); w != "" {
		warnings = append(warnings, w)
	}

	return []*ParsedServer{{
		Name:         SuggestNameFromCommand(parts),
		SourceFormat: FormatCommand,
		Fields:       fields,
		Warnings:     warnings,
	}}, nil
}

// envAssignmentRegex matches a shell assignment word such as API_KEY=value.
var envAssignmentRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// splitEnvAssignments separates the NAME=value words in front of a command
// from the command itself. A shell passes them to the command as environment
// variables; taken as the command, they would also show up in the server name.
// written holds the same words with their quotes: a shell runs "NAME=value" as
// a command, because the name of an assignment cannot be quoted.
func splitEnvAssignments(parts, written []string) (env map[string]string, command []string) {
	env = make(map[string]string)
	n := 0
	for n < len(parts) && envAssignmentRegex.MatchString(written[n]) {
		name, value, _ := strings.Cut(parts[n], "=")
		env[name] = value
		n++
	}
	return env, parts[n:]
}

// SuggestNameFromURL derives a display name from a parsed URL's host, e.g.
// "https://api.githubcopilot.com/mcp/" -> "githubcopilot". Exported so the
// CLI and httpapi preview can reuse it verbatim.
func SuggestNameFromURL(u *url.URL) string {
	host := strings.TrimPrefix(u.Hostname(), "www.")
	if host == "" {
		return "remote-server"
	}
	labels := strings.Split(host, ".")
	// A bare "api." / "mcp." subdomain is not a useful name — prefer the next
	// label (e.g. "api.githubcopilot.com" -> "githubcopilot", not "api").
	if len(labels) > 1 {
		switch labels[0] {
		case "api", "mcp", "www":
			return labels[1]
		}
	}
	return labels[0]
}

// runnerBinaries are package-runner commands whose first non-flag argument is
// a package/module name far more descriptive than the runner itself.
var runnerBinaries = map[string]bool{"npx": true, "uvx": true, "pipx": true}

// SuggestNameFromCommand derives a display name from a tokenized command
// line. For a package runner (npx/uvx/pipx) it prefers the package name over
// the runner binary, e.g. ["npx","-y","@modelcontextprotocol/server-filesystem"]
// -> "server-filesystem". Exported so the CLI and httpapi preview can reuse it
// verbatim.
//
// A name is shown and saved unmasked, so a word that holds a credential is
// never used for it.
func SuggestNameFromCommand(parts []string) string {
	// A quoted assignment such as "GITHUB_TOKEN=ghp_..." is the command. Name
	// the server from the rest of the line instead.
	skipped := false
	for len(parts) > 0 && isSecretAssignment(parts[0]) {
		parts = parts[1:]
		skipped = true
	}
	if len(parts) == 0 || (skipped && strings.HasPrefix(parts[0], "-")) {
		return "pasted-server"
	}
	base := lastPathElement(parts[0])

	if runnerBinaries[base] {
		for _, a := range parts[1:] {
			if a == "" || strings.HasPrefix(a, "-") {
				continue
			}
			// Only the first candidate counts: a later word may be the value
			// of a flag such as --token.
			if name := packageName(a); name != "" {
				return name
			}
			return base
		}
	}
	if redactorChanges(base) {
		return "pasted-server"
	}
	return base
}

// packageName returns the bare name of a package argument, without its scope
// and version, or "" when the argument holds a credential.
func packageName(arg string) string {
	// Cut a "==1.2.3" pin first, so that barcode==1.2.3 is not taken for an
	// assignment.
	if idx := strings.Index(arg, "=="); idx > 0 {
		arg = arg[:idx]
	}
	if isSecretAssignment(arg) {
		return ""
	}
	name := lastPathElement(arg)
	if idx := strings.IndexByte(name, '@'); idx > 0 {
		name = name[:idx]
	}
	if redactorChanges(name) {
		return ""
	}
	return name
}

// isSecretAssignment reports whether word is a NAME=value whose value the
// redactor masks. It looks at the whole word, before any part is cut off.
func isSecretAssignment(word string) bool {
	return envAssignmentRegex.MatchString(word) && redactorChanges(word)
}

func redactorChanges(s string) bool {
	return oauth.LiveRedaction.Leaf("command", s) != s
}

// lastPathElement returns what follows the last slash, or s itself when
// nothing does.
func lastPathElement(s string) string {
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 && idx+1 < len(s) {
		return s[idx+1:]
	}
	return s
}
