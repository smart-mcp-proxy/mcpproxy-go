package configimport

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestDetectFormat_URL pins FR-064: a single http(s):// token detects as the
// new "url" format.
func TestDetectFormat_URL(t *testing.T) {
	cases := []string{
		"https://api.githubcopilot.com/mcp/",
		"  http://localhost:8080/mcp  ",
	}
	for _, c := range cases {
		result, err := DetectFormat([]byte(c))
		if err != nil {
			t.Fatalf("DetectFormat(%q) error: %v", c, err)
		}
		if result.Format != FormatURL {
			t.Errorf("DetectFormat(%q).Format = %q, want %q", c, result.Format, FormatURL)
		}
	}
}

// TestDetectFormat_URLWithTrailingJunkRejected pins F-L (#1398): url.Parse
// tolerates whitespace, so a URL followed by stray text used to detect as a
// URL and be stored verbatim as an unusable server URL. It must neither
// detect as a URL nor fall through to a nonsense "command" whose executable
// is the URL.
func TestDetectFormat_URLWithTrailingJunkRejected(t *testing.T) {
	cases := []string{
		"https://x.com/mcp trailing",
		"http://localhost:8080/mcp\tjunk",
		"HTTPS://x.com/mcp -y",
		"https://x.com/mcp\u00a0junk", // non-breaking space
	}
	for _, c := range cases {
		result, err := DetectFormat([]byte(c))
		if err == nil {
			t.Errorf("DetectFormat(%q) = %q, want an error", c, result.Format)
		}
	}
	// The clean form still detects.
	if result, err := DetectFormat([]byte("https://x.com/mcp")); err != nil || result.Format != FormatURL {
		t.Errorf("clean URL: got %+v, %v", result, err)
	}
}

// TestURLParser_RejectsTrailingJunk pins the same rule at parse time.
func TestURLParser_RejectsTrailingJunk(t *testing.T) {
	p := &URLParser{}
	for _, in := range []string{"https://x.com/mcp trailing", "https://x.com/mcp\u00a0junk"} {
		if _, err := p.Parse([]byte(in)); err == nil {
			t.Fatalf("expected an error for %q", in)
		}
	}
}

// TestDetectFormat_Command pins FR-064: a single non-JSON/TOML line detects as
// the new "command" format.
func TestDetectFormat_Command(t *testing.T) {
	cases := []string{
		"npx -y @modelcontextprotocol/server-filesystem /tmp",
		`docker run -i --rm -e API_KEY="abc def" mcp/sqlite`,
	}
	for _, c := range cases {
		result, err := DetectFormat([]byte(c))
		if err != nil {
			t.Fatalf("DetectFormat(%q) error: %v", c, err)
		}
		if result.Format != FormatCommand {
			t.Errorf("DetectFormat(%q).Format = %q, want %q", c, result.Format, FormatCommand)
		}
	}
}

// TestDetectFormat_JSONTOMLUnchanged pins that the existing JSON/TOML
// detection paths are untouched by the new url/command fallbacks.
func TestDetectFormat_JSONTOMLUnchanged(t *testing.T) {
	json := `{"mcpServers": {"fs": {"command": "npx", "args": ["-y", "server-filesystem"]}}}`
	result, err := DetectFormat([]byte(json))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Format == FormatURL || result.Format == FormatCommand {
		t.Errorf("JSON content misdetected as %q", result.Format)
	}

	toml := "[mcp_servers.fs]\ncommand = \"npx\"\n"
	result, err = DetectFormat([]byte(toml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Format != FormatCodex {
		t.Errorf("TOML content misdetected as %q, want %q", result.Format, FormatCodex)
	}
}

// TestURLParser_Parse pins the URL → http server mapping (FR-064).
func TestURLParser_Parse(t *testing.T) {
	p := &URLParser{}
	parsed, err := p.Parse([]byte("https://api.githubcopilot.com/mcp/"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("expected 1 parsed server, got %d", len(parsed))
	}
	srv := parsed[0]
	if srv.Fields["url"] != "https://api.githubcopilot.com/mcp/" {
		t.Errorf("unexpected url field: %v", srv.Fields["url"])
	}
	if srv.Fields["protocol"] != "http" {
		t.Errorf("unexpected protocol field: %v", srv.Fields["protocol"])
	}
	if srv.Name == "" {
		t.Error("expected a non-empty derived name")
	}
}

// TestURLParser_RejectsInvalid pins that preview never executes anything: an
// invalid URL is rejected rather than guessed at.
func TestURLParser_RejectsInvalid(t *testing.T) {
	p := &URLParser{}
	if _, err := p.Parse([]byte("not a url")); err == nil {
		t.Fatal("expected an error for a non-URL input")
	}
}

// TestCommandParser_Parse pins the command line → stdio command/args mapping
// (FR-064), including quote-aware splitting.
func TestCommandParser_Parse(t *testing.T) {
	p := &CommandParser{}
	parsed, err := p.Parse([]byte(`docker run -e API_KEY="abc def" -i --rm mcp/sqlite`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("expected 1 parsed server, got %d", len(parsed))
	}
	srv := parsed[0]
	if srv.Fields["command"] != "docker" {
		t.Errorf("unexpected command field: %v", srv.Fields["command"])
	}
	args, ok := srv.Fields["args"].([]string)
	if !ok {
		t.Fatalf("expected args to be []string, got %T", srv.Fields["args"])
	}
	want := []string{"run", "-e", "API_KEY=abc def", "-i", "--rm", "mcp/sqlite"}
	if len(args) != len(want) {
		t.Fatalf("unexpected args: %v", args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("args[%d] = %q, want %q", i, args[i], want[i])
		}
	}
}

// TestCommandParser_PreviewNeverExecutes pins FR-064: a command that would
// create a file (if actually run) leaves no file behind — Parse only
// tokenizes text, it never spawns anything.
func TestCommandParser_PreviewNeverExecutes(t *testing.T) {
	dir := t.TempDir()
	marker := dir + "/should-not-exist"
	p := &CommandParser{}
	if _, err := p.Parse([]byte("touch " + marker)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("preview must never execute the pasted command")
	}
}

// A quoted word such as "GITHUB_TOKEN=ghp_..." is the command, and that
// command used to become the server name. The name then carried the secret
// into the preview, the rename warning, and the saved config.
func TestSuggestNameFromCommand_SkipsCredentialShapedCommand(t *testing.T) {
	const secret = "ghp_1234567890abcdefghijABCDEFGHIJ123456"
	name := SuggestNameFromCommand([]string{"GITHUB_TOKEN=" + secret, "npx", "demo"})
	if strings.Contains(name, secret) {
		t.Fatalf("suggested name %q contains the command secret", name)
	}
	if name != "demo" {
		t.Fatalf("suggested name = %q, want demo", name)
	}

	alone := SuggestNameFromCommand([]string{"GITHUB_TOKEN=" + secret})
	if strings.Contains(alone, secret) || alone == "" {
		t.Fatalf("suggested name for a lone secret command = %q", alone)
	}

	runner := SuggestNameFromCommand([]string{"npx", "-y", secret})
	if strings.Contains(runner, secret) {
		t.Fatalf("suggested name %q contains the package secret", runner)
	}
}

// TestCommandParser_NameSkipsOnlyCredentials pins both sides of the rule: an
// ordinary name is kept even when the redactor would change the word it came
// from, and a rejected word never promotes a later one.
func TestCommandParser_NameSkipsOnlyCredentials(t *testing.T) {
	p := &CommandParser{}
	for _, tc := range []struct{ line, want string }{
		{`uvx mcp-barcode==1.2.3`, "mcp-barcode"},
		{`uvx barcode==1.2.3`, "barcode"},
		{`uvx mcp-server-qrcode==0.3.1`, "mcp-server-qrcode"},
		{`/nix/store/abcdfghijklmnpqrsvwxyz0123456789-nodejs/bin/npx -y demo`, "demo"},
		{`uvx mcp-barcode==1.2.3 --token orchid.7`, "mcp-barcode"},
		{`npx 'TOKEN=/orchid.7'`, "npx"},
		{`npx 'TOKEN=/orchid.7' --token orchid.8`, "npx"},
		{`"TOKEN=/orchid.7" npx demo`, "demo"},
		{`"TOKEN=/orchid.7"`, "pasted-server"},
		{`"TOKEN=/orchid.7" --token orchid.8`, "pasted-server"},
		{`"FOO=bar" --stdio`, "FOO=bar"},
	} {
		parsed, err := p.Parse([]byte(tc.line))
		if err != nil {
			t.Fatalf("Parse(%s) error = %v", tc.line, err)
		}
		if got := parsed[0].Name; got != tc.want {
			t.Errorf("%s: name = %q, want %q", tc.line, got, tc.want)
		}
	}
}

// TestSuggestNameFromCommand_PrefersPackageForRunners pins that npx/uvx/pipx
// runners suggest the package name, not the runner binary, as the server
// name.
func TestSuggestNameFromCommand_PrefersPackageForRunners(t *testing.T) {
	name := SuggestNameFromCommand([]string{"npx", "-y", "@modelcontextprotocol/server-filesystem", "/tmp"})
	if name != "server-filesystem" {
		t.Errorf("SuggestNameFromCommand = %q, want %q", name, "server-filesystem")
	}
}

// TestCommandParser_LeadingEnvAssignments pins that NAME=value words in front
// of a pasted command become env vars, as in a shell, and never the command or
// the server name.
func TestCommandParser_LeadingEnvAssignments(t *testing.T) {
	p := &CommandParser{}
	parsed, err := p.Parse([]byte(`GITHUB_TOKEN=abc= NOTE="a b" npx -y @modelcontextprotocol/server-github MODE=ro`))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	server, _, _ := MapToServerConfig(parsed[0], time.Now())
	if server.Name != "server-github" {
		t.Errorf("Name = %q, want server-github", server.Name)
	}
	if server.Command != "npx" {
		t.Errorf("Command = %q, want npx", server.Command)
	}
	if want := []string{"-y", "@modelcontextprotocol/server-github", "MODE=ro"}; !slices.Equal(server.Args, want) {
		t.Errorf("Args = %q, want %q", server.Args, want)
	}
	if want := map[string]string{"GITHUB_TOKEN": "abc=", "NOTE": "a b"}; !maps.Equal(server.Env, want) {
		t.Errorf("Env = %q, want %q", server.Env, want)
	}

	if _, err := p.Parse([]byte("GITHUB_TOKEN=abc")); err == nil {
		t.Error("a line with only assignments should be rejected")
	}
}

// TestCommandParser_QuotedFirstWordIsCommand pins that a word with a quoted
// name is the command, as in a shell, and not an assignment.
func TestCommandParser_QuotedFirstWordIsCommand(t *testing.T) {
	p := &CommandParser{}
	for _, tc := range []struct {
		line, command string
		env           map[string]string
	}{
		{line: `"FOO=bar" --stdio`, command: "FOO=bar"},
		{line: `'FOO=bar' --stdio`, command: "FOO=bar"},
		{line: `MODE=ro "FOO=bar" --stdio`, command: "FOO=bar", env: map[string]string{"MODE": "ro"}},
		{line: `FOO="bar" demo --stdio`, command: "demo", env: map[string]string{"FOO": "bar"}},
	} {
		parsed, err := p.Parse([]byte(tc.line))
		if err != nil {
			t.Fatalf("Parse(%s) error = %v", tc.line, err)
		}
		server, _, _ := MapToServerConfig(parsed[0], time.Now())
		if server.Command != tc.command || !slices.Equal(server.Args, []string{"--stdio"}) {
			t.Errorf("Parse(%s) = %q %q, want %q [--stdio]", tc.line, server.Command, server.Args, tc.command)
		}
		if !maps.Equal(server.Env, tc.env) {
			t.Errorf("Parse(%s) env = %q, want %q", tc.line, server.Env, tc.env)
		}
	}
}
