package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stdiobridge"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stdiobridge/target"
)

func noEnv(string) (string, bool) { return "", false }

func TestStdioFlags_Credential(t *testing.T) {
	const good = "mcp_agt_0123456789abcdef"
	c, err := resolveStdioCredential(good, true, "", false, noEnv)
	require.NoError(t, err)
	assert.Equal(t, good, c)

	_, err = resolveStdioCredential(good, true, "/x", true, noEnv)
	assert.Error(t, err, "--key with --key-file")

	_, err = resolveStdioCredential("", true, "", false, noEnv)
	assert.ErrorContains(t, err, "empty")

	dir := t.TempDir()
	kf := filepath.Join(dir, "k")
	require.NoError(t, os.WriteFile(kf, []byte("  "+good+"\n"), 0o600))
	c, err = resolveStdioCredential("", false, kf, true, noEnv)
	require.NoError(t, err)
	assert.Equal(t, good, c, "whitespace trimmed")

	empty := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	_, err = resolveStdioCredential("", false, empty, true, noEnv)
	assert.Error(t, err)
	_, err = resolveStdioCredential("", false, dir, true, noEnv)
	assert.Error(t, err, "a directory is refused")
	big := filepath.Join(dir, "big")
	require.NoError(t, os.WriteFile(big, bytes.Repeat([]byte("a"), 5<<10), 0o600))
	_, err = resolveStdioCredential("", false, big, true, noEnv)
	assert.Error(t, err)

	env := func(v string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			if k == stdioKeyEnv {
				return v, true
			}
			return "", false
		}
	}
	c, err = resolveStdioCredential("", false, "", false, env(good))
	require.NoError(t, err)
	assert.Equal(t, good, c)
	_, err = resolveStdioCredential("", false, "", false, env(""))
	assert.Error(t, err, "set but empty env")
	c, err = resolveStdioCredential("", false, kf, true, env(""))
	require.NoError(t, err, "an empty env beside a valid flag is ignored")
	assert.Equal(t, good, c)
	c, err = resolveStdioCredential("", false, "", false, noEnv)
	require.NoError(t, err)
	assert.Empty(t, c, "keyless")

	for _, bad := range []string{"mcp_oat_0123456789abcdef", "has space", `quo"te`, `back\slash`, "31337", "2025-11-25", "stdio-s1", "1-2", "replay-1", "mcpproxy-stdio-x", "jsonrpc", "Error: "} {
		_, err := resolveStdioCredential(bad, true, "", false, noEnv)
		assert.Error(t, err, bad)
		if err != nil {
			assert.NotContains(t, err.Error(), bad, "the refused key is never echoed")
		}
	}
	c, err = resolveStdioCredential("secret", true, "", false, noEnv)
	require.NoError(t, err, "a short user API key passes the shape checks")
	assert.Equal(t, "secret", c)
}

func TestStdioFailClosed(t *testing.T) {
	discovered := &target.Target{Candidates: []stdiobridge.Candidate{{Kind: stdiobridge.KindIPC, IPC: "unix:///tmp/x.sock", URL: "http://localhost/mcp"}}}
	assert.Error(t, checkStdioTargetCredential(discovered, "the-api-key-0123456789", "ua"), "unprefixed with discovery")
	assert.Error(t, checkStdioTargetCredential(discovered, "mcp_agt_short", "ua"), "scoped under 16 chars with discovery")
	assert.NoError(t, checkStdioTargetCredential(discovered, "mcp_agt_0123456789abcdef", "ua"))
	assert.NoError(t, checkStdioTargetCredential(discovered, "", "ua"))

	explicit := func(u string) *target.Target {
		return &target.Target{Exclusive: true, Candidates: []stdiobridge.Candidate{{Kind: stdiobridge.KindExplicit, URL: u}}}
	}
	assert.NoError(t, checkStdioTargetCredential(explicit("http://127.0.0.1:8080/mcp"), "secret", "ua"), "short key on explicit loopback")
	assert.Error(t, checkStdioTargetCredential(explicit("http://core.example/mcp"), "secret", "ua"), "plain http to non-loopback")
	assert.NoError(t, checkStdioTargetCredential(explicit("https://core.example/mcp"), "secret-key", "ua"))
	assert.Error(t, checkStdioTargetCredential(explicit("https://core.example/mcp/p/secret-key"), "secret-key", "ua"))
	assert.Error(t, checkStdioTargetCredential(explicit("https://secret-key.example/mcp"), "secret-key", "ua"))
}

func TestStdioFlags_Endpoint(t *testing.T) {
	p, err := stdioPath(stdioFlags{})
	require.NoError(t, err)
	assert.Equal(t, "/mcp", p)
	p, err = stdioPath(stdioFlags{server: "my server"})
	require.NoError(t, err)
	assert.Equal(t, "/mcp/s/my%20server", p)
	p, err = stdioPath(stdioFlags{profile: "work"})
	require.NoError(t, err)
	assert.Equal(t, "/mcp/p/work", p)
	for _, m := range []string{"all", "code", "call"} {
		p, err = stdioPath(stdioFlags{routing: m})
		require.NoError(t, err)
		assert.Equal(t, "/mcp/"+m, p)
	}
	_, err = stdioPath(stdioFlags{routing: "bad"})
	assert.Error(t, err)
	_, err = stdioPath(stdioFlags{server: "a", profile: "b"})
	assert.Error(t, err)
	_, err = stdioPath(stdioFlags{url: "http://x/mcp", server: "a"})
	assert.Error(t, err)
	_, err = stdioPath(stdioFlags{server: "com.pulsemcp/google-flights"})
	assert.Error(t, err)
}

// syncBuffer is a goroutine-safe buffer for the sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// runStdioRoot runs the real root command with args and captures the
// stdio sink and the root's own stderr.
func runStdioRoot(t *testing.T, args ...string) (code int, sinkOut, rootErr string) {
	t.Helper()
	buf := &syncBuffer{}
	old := stdioSinkOut
	stdioSinkOut = buf
	t.Cleanup(func() { stdioSinkOut = old })
	root := newStdioTestRoot(t)
	root.SetArgs(args)
	var stderr bytes.Buffer
	code = executeRoot(root, &stderr)
	time.Sleep(50 * time.Millisecond)
	return code, buf.String(), stderr.String()
}

func TestStdioFlagErrorNoEcho(t *testing.T) {
	const secret = "mcp_agt_flagsecret0123456"
	for _, args := range [][]string{
		{"stdio", "--key", secret, "--wait", "bad" + secret},
		{"stdio", "--bogus=" + secret},
		{"stdio", "stray-" + secret},
		{"stdio", "--output", "json", "--json", "--key", secret},
	} {
		code, sinkOut, rootErr := runStdioRoot(t, args...)
		assert.Equal(t, ExitCodeConfigError, code, args)
		assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", sinkOut, args)
		assert.Empty(t, rootErr, args)
	}
}

func TestStdioLogFileFlagsRefused(t *testing.T) {
	for _, args := range [][]string{
		{"stdio", "--log-to-file"},
		{"--log-dir", t.TempDir(), "stdio"},
		{"stdio", "-o", "json"},
		{"stdio", "--json"},
	} {
		code, sinkOut, _ := runStdioRoot(t, args...)
		assert.Equal(t, ExitCodeConfigError, code, args)
		assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", sinkOut, args)
	}
}

func TestStdioRefusesUnprefixedWithDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	code, sinkOut, _ := runStdioRoot(t, "stdio", "--key", "plain-api-key-0123456789")
	assert.Equal(t, ExitCodeConfigError, code)
	assert.Contains(t, sinkOut, "give an agent token or client credential")
	assert.NotContains(t, sinkOut, "plain-api-key")
}

func TestStdioWaitExhaustedThroughRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MCPPROXY_DATA_DIR", "")
	// No initialize arrives: stdin is empty, so the bridge ends at EOF.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_ = w.Close()
	oldIn := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldIn })
	code, _, rootErr := runStdioRoot(t, "stdio", "--wait", "0")
	assert.Equal(t, ExitCodeSuccess, code)
	assert.Empty(t, rootErr)
	_, statErr := os.Stat(filepath.Join(home, ".mcpproxy"))
	assert.True(t, os.IsNotExist(statErr), "the bridge creates no config or data dir")
}

func TestStdioCommand_HelpListsFlags(t *testing.T) {
	root := newStdioTestRoot(t)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"stdio", "--help"})
	require.NoError(t, root.Execute())
	help := out.String()
	for _, f := range []string{"--server", "--profile", "--routing", "--url", "--key", "--key-file", "--wait", "--tcp-fallback"} {
		assert.Contains(t, help, f)
	}
	for _, f := range []string{"--log-to-file", "--log-dir", "--json"} {
		assert.NotContains(t, help, f)
	}
	assert.False(t, strings.Contains(help, "--output"))
}

func TestInGeneratedID(t *testing.T) {
	for _, s := range []string{"s1-", "stdio-s1", "-p2-3", "replay-1", "1-2", "o-s12-3"} {
		assert.True(t, inGeneratedID(s), s)
	}
	for _, s := range []string{"mcp_agt_0123456789abcdef", "1-2-3", "abc"} {
		assert.False(t, inGeneratedID(s), s)
	}
}

func TestStdioSinkBoundedAndRedacts(t *testing.T) {
	block := make(chan struct{})
	old := stdioSinkOut
	stdioSinkOut = writerFunc(func(p []byte) (int, error) { <-block; return len(p), nil })
	t.Cleanup(func() { stdioSinkOut = old; close(block) })
	s := newStdioSink("mcp_agt_sinksecret012345")
	// A caller that waited for the blocked stderr would never return, so
	// the deadline only has to tell "returned" from "stuck": it is far
	// above what the loop costs on a slow runner under -race, where a
	// tight wall-clock bound on the whole loop failed for CPU time alone.
	line := strings.Repeat("x", 100)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		for i := 0; i < 4*stdioSinkLimit/len(line); i++ { // four times what the queue holds
			s.Line(line)
		}
		s.Line("leak mcp_agt_sinksecret012345")
		s.Close(100 * time.Millisecond)
	}()
	select {
	case <-returned:
	case <-time.After(time.Minute):
		t.Fatal("a blocked stderr blocked the caller")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.LessOrEqual(t, s.size, stdioSinkLimit)
	for _, l := range s.lines {
		assert.NotContains(t, l, "sinksecret")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestStdioRootFlagSwallowsStdio(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"mcpproxy", "--secret-value-0123456", "stdio"}
	code, sinkOut, rootErr := runStdioRoot(t, os.Args[1:]...)
	assert.Equal(t, ExitCodeConfigError, code)
	assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", sinkOut)
	assert.NotContains(t, rootErr, "secret-value")
}

func TestArgsNameStdio(t *testing.T) {
	assert.True(t, argsNameStdio([]string{"--secret", "stdio"}))
	assert.True(t, argsNameStdio([]string{"--config", "/x", "--json=v", "--bogus", "stdio"}))
	assert.False(t, argsNameStdio([]string{"--", "stdio"}))
}

func TestStdioRootFlagValueLeakFixedLine(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"mcpproxy", "--json=mcp_agt_leakleakleak0001", "--bogus", "stdio"}
	code, sinkOut, rootErr := runStdioRoot(t, os.Args[1:]...)
	assert.Equal(t, ExitCodeConfigError, code)
	assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", sinkOut)
	assert.NotContains(t, rootErr, "leakleak")
}

func TestStdioCredentialRejectionNeverEchoes(t *testing.T) {
	_, err := resolveStdioCredential("mcp_oat_", true, "", false, noEnv)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "mcp_oat_")
}

func TestStdioGeneratedIDHashIsLiteral(t *testing.T) {
	assert.False(t, inGeneratedID("s#-#"))
	assert.True(t, inGeneratedID("s12-3"))
}

func TestStdioInvalidLogLevelRefused(t *testing.T) {
	code, sinkOut, _ := runStdioRoot(t, "stdio", "--log-level", "--key=mcp_cli_0123456789abcdef0123")
	assert.Equal(t, ExitCodeConfigError, code)
	assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", sinkOut)
	assert.NotContains(t, sinkOut, "mcp_cli_")
}

func TestRootHelpWithStdioFlagValueKeepsListing(t *testing.T) {
	oldConfig := configFile // the flag writes a package global
	t.Cleanup(func() { configFile = oldConfig })
	root := newStdioTestRoot(t)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"--config", "stdio", "--help"})
	var stderr bytes.Buffer
	code := executeRoot(root, &stderr)
	assert.Equal(t, ExitCodeSuccess, code)
	assert.Contains(t, out.String(), "Flags:")
}

func TestStdioSwallowedFlagValueRefused(t *testing.T) {
	oldConfig := configFile
	t.Cleanup(func() { configFile = oldConfig })
	const secret = "mcp_agt_swallowed0123456789"
	code, sinkOut, rootErr := runStdioRoot(t, "stdio", "--config", "--key="+secret)
	assert.Equal(t, ExitCodeConfigError, code)
	assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", sinkOut)
	assert.NotContains(t, sinkOut+rootErr, secret)
}

func TestRootServeErrorWithStdioConfigValueKept(t *testing.T) {
	oldConfig, oldDataDir := configFile, dataDir // the flags write package globals
	t.Cleanup(func() { configFile, dataDir = oldConfig, oldDataDir })
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stdio"), []byte("{not json"), 0o600))
	code, sinkOut, rootErr := runStdioRoot(t, "--config", "stdio", "--data-dir", dir)
	assert.NotEqual(t, ExitCodeSuccess, code)
	assert.NotContains(t, sinkOut, stdioFlagErrorLine)
	assert.NotEmpty(t, rootErr)
}

func TestBeforeStopReturnsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	block := make(chan struct{})
	defer close(block)
	cancel()
	_, stopped, err := beforeStop(ctx, func() (string, error) { <-block; return "", nil })
	assert.True(t, stopped)
	assert.NoError(t, err)
}

func TestStdioSwallowedFlagValueRefusedWhenRepeated(t *testing.T) {
	oldConfig := configFile
	t.Cleanup(func() { configFile = oldConfig })
	const secret = "mcp_cli_swallowed0123456789"
	code, sinkOut, _ := runStdioRoot(t, "stdio", "--config", "--key="+secret, "--config", filepath.Join(t.TempDir(), "c.json"))
	assert.Equal(t, ExitCodeConfigError, code)
	assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", sinkOut)
}

func TestStdioEnvCredentialNotTrimmed(t *testing.T) {
	env := func(string) (string, bool) { return " mcp_cli_0123456789abcdef0123 ", true }
	_, err := resolveStdioCredential("", false, "", false, env)
	require.Error(t, err)
}

func TestStdioKeyFileTildeWithoutHomeRefused(t *testing.T) {
	t.Setenv("HOME", "")
	if runtime.GOOS == "windows" {
		t.Skip("HOME is not the home source on Windows")
	}
	_, err := resolveStdioCredential("", false, "~/bridge.key", true, func(string) (string, bool) { return "", false })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "home directory is unknown")
}

func TestStdioSinkFinalLineSurvivesFullQueue(t *testing.T) {
	pr, pw := io.Pipe()
	s := &stdioSink{out: pw, wake: make(chan struct{}, 1), done: make(chan struct{})}
	// The writer is not started: the queue fills as with a paused stderr.
	for i := 0; i < stdioSinkLimit/100+10; i++ {
		s.Line(strings.Repeat("x", 99))
	}
	s.final("Error: the reason")
	s.mu.Lock()
	last := s.lines[len(s.lines)-1]
	s.mu.Unlock()
	assert.Equal(t, "Error: the reason", last)
	_ = pr.Close()
}

func TestStdioRejectionNeverPrintsShortCredential(t *testing.T) {
	for _, cred := range []string{"credential", "rejected", "e"} {
		buf := &syncBuffer{}
		old := stdioSinkOut
		stdioSinkOut = buf
		s := newStdioSink(cred)
		stdioSinkOut = old
		err := credentialRejection(cred, "mcpproxy stdio: the credential occurs in the bridge's fixed protocol text")
		s.final("Error: " + err.Error())
		s.Close(time.Second)
		assert.NotContains(t, buf.String(), cred, cred)
	}
}

func TestStdioSelectedIgnoresFlagValue(t *testing.T) {
	root := newStdioTestRoot(t)
	assert.False(t, stdioSelected(root, []string{"--config", "stdio", "--unknown"}))
	assert.True(t, stdioSelected(root, []string{"stdio", "--key", "x"}))
	assert.True(t, stdioSelected(root, []string{"--bogus", "stdio"}), "an unknown flag is taken to have no value")
	assert.True(t, stdioSelected(root, []string{"--config", "/x", "stdio"}))
	assert.False(t, stdioSelected(root, []string{"serve", "--listen", "stdio", "--unknown"}))
}

func TestStdioEarlyErrorWithholdsKeyInFixedLine(t *testing.T) {
	old := stdioRawArgs
	t.Cleanup(func() { stdioRawArgs = old })
	args := []string{"stdio", "--key=arguments;", "--wait=bad"}
	stdioRawArgs = func() []string { return args }
	code, sinkOut, rootErr := runStdioRoot(t, args...)
	assert.Equal(t, ExitCodeConfigError, code)
	assert.NotContains(t, sinkOut+rootErr, "arguments;")
}

func TestUnknownRootFlagBeforeStdioWithholdsIt(t *testing.T) {
	old := stdioRawArgs
	t.Cleanup(func() { stdioRawArgs = old })
	args := []string{"--synthetic-secret", "stdio", "serve", "--key=synthetic-secret"}
	stdioRawArgs = func() []string { return args }
	oldRA := rootArgsFn
	rootArgsFn = func() []string { return args }
	t.Cleanup(func() { rootArgsFn = oldRA })
	code, sinkOut, rootErr := runStdioRoot(t, args...)
	assert.Equal(t, ExitCodeConfigError, code)
	assert.NotContains(t, sinkOut+rootErr, "synthetic-secret")
}

func TestDoubleDashAsFlagValueKeepsStdioHandling(t *testing.T) {
	oldConfig, oldDataDir := configFile, dataDir
	t.Cleanup(func() { configFile, dataDir = oldConfig, oldDataDir })
	root := newStdioTestRoot(t)
	assert.True(t, stdioSelected(root, []string{"--config", "--", "--review-secret-7f91", "stdio", "--key", "review-secret-7f91"}))
	assert.False(t, stdioSelected(root, []string{"upstream", "--", "stdio"}), "a real terminator still ends the flags")

	old := stdioRawArgs
	t.Cleanup(func() { stdioRawArgs = old })
	args := []string{"--config", "--", "--review-secret-7f91", "stdio", "--key", "review-secret-7f91"}
	stdioRawArgs = func() []string { return args }
	oldRA := rootArgsFn
	rootArgsFn = func() []string { return args }
	t.Cleanup(func() { rootArgsFn = oldRA })
	code, sinkOut, rootErr := runStdioRoot(t, args...)
	assert.Equal(t, ExitCodeConfigError, code)
	assert.NotContains(t, sinkOut+rootErr, "review-secret-7f91")
}

// Cobra writes nothing of its own on a stdio invocation's error: not an
// empty usage line, and no usage when --help is also set (FR-019).
func TestStdioRootErrorCobraWritesNothing(t *testing.T) {
	oldConfig, oldDataDir := configFile, dataDir
	t.Cleanup(func() { configFile, dataDir = oldConfig, oldDataDir })
	for _, args := range [][]string{
		{"--unknown", "stdio"},
		{"--help=true", "--unknown", "stdio"},
	} {
		oldRaw, oldRA, oldSink := stdioRawArgs, rootArgsFn, stdioSinkOut
		stdioRawArgs = func() []string { return args }
		rootArgsFn = func() []string { return args }
		buf := &syncBuffer{}
		stdioSinkOut = buf
		root := newStdioTestRoot(t)
		root.SetArgs(args)
		var cobraOut, stderr bytes.Buffer
		root.SetOut(&cobraOut)
		root.SetErr(&cobraOut)
		code := executeRoot(root, &stderr)
		time.Sleep(50 * time.Millisecond)
		stdioRawArgs, rootArgsFn, stdioSinkOut = oldRaw, oldRA, oldSink
		assert.Equal(t, ExitCodeConfigError, code, args)
		assert.Empty(t, cobraOut.String(), args)
		assert.Empty(t, stderr.String(), args)
		assert.Equal(t, "Error: "+stdioFlagErrorLine+"\n", buf.String(), args)
	}
}

// An oversized exit reason is cut to fit its reserve, never dropped.
func TestStdioSinkOversizedFinalLineCut(t *testing.T) {
	pr, pw := io.Pipe()
	s := &stdioSink{out: pw, wake: make(chan struct{}, 1), done: make(chan struct{})}
	for i := 0; i < stdioSinkLimit/100+10; i++ {
		s.Line(strings.Repeat("x", 99))
	}
	s.final("Error: cannot read the config " + strings.Repeat(`\x1b`, 80<<10))
	s.mu.Lock()
	last := s.lines[len(s.lines)-1]
	s.mu.Unlock()
	assert.True(t, strings.HasPrefix(last, "Error: cannot read the config "))
	assert.LessOrEqual(t, len(last), stdioSinkFinalLineMax+len("…"))
	_ = pr.Close()
}

// A literal trailing backslash of the home directory is a file-name
// character on Unix, not a separator.
func TestStdioKeyFileTildeKeepsHomeBackslash(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Unix only")
	}
	home := filepath.Join(t.TempDir(), `home\`)
	require.NoError(t, os.MkdirAll(home, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "client.key"), []byte("mcp_agt_tildekey012345"), 0o600))
	t.Setenv("HOME", home)
	cred, err := resolveStdioCredential("", false, "~/client.key", true, func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	assert.Equal(t, "mcp_agt_tildekey012345", cred)
}

// A credential containing a newline is withheld even though the sink writes
// each line with a newline after it, and even when it spans two lines.
func TestStdioSinkCredentialWithNewline(t *testing.T) {
	for _, tc := range []struct{ cred, a, b string }{
		{"secretpart\n", "prefix secretpart", "next"},
		{"ab\ncd", "x ab", "cd y"},
	} {
		var buf bytes.Buffer
		s := &stdioSink{out: &buf, wake: make(chan struct{}, 1), done: make(chan struct{})}
		s.creds = stdioSinkCreds([]string{tc.cred})
		go s.run()
		s.Line(tc.a)
		s.Line(tc.b)
		s.Close(time.Second)
		assert.NotContains(t, buf.String(), tc.cred)
	}
}

// Terminal controls in a diagnostic are escaped on stderr (FR-005).
func TestStdioSinkEscapesControls(t *testing.T) {
	var buf bytes.Buffer
	s := &stdioSink{out: &buf, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go s.run()
	s.Line("before \x1b[2J after\r\x00")
	s.Close(time.Second)
	assert.NotContains(t, buf.String(), "\x1b")
	assert.NotContains(t, buf.String(), "\r")
	assert.Contains(t, buf.String(), `before \u001b[2J after`)
}

// A startup step that finishes after the first signal cancelled startup
// is reported as stopped, whatever it returned.
func TestBeforeStopPrefersCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 200; i++ {
		_, stopped, err := beforeStop(ctx, func() (int, error) { return 0, errors.New("config error") })
		require.True(t, stopped)
		require.NoError(t, err)
	}
}

// A relative HOME never anchors --key-file's tilde.
func TestStdioKeyFileRelativeHomeRefused(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "relative"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "relative", "client.key"), []byte("mcp_agt_relativehome0123"), 0o600))
	t.Chdir(dir)
	t.Setenv("HOME", "relative")
	_, err := resolveStdioCredential("", false, "~/client.key", true, func(string) (string, bool) { return "", false })
	require.Error(t, err)
}

// A credential of only a newline: no line can be written without it.
func TestStdioSinkNewlineOnlyCredential(t *testing.T) {
	var buf bytes.Buffer
	s := &stdioSink{out: &buf, wake: make(chan struct{}, 1), done: make(chan struct{})}
	s.creds = stdioSinkCreds([]string{"\n"})
	go s.run()
	s.Line("Error: mcpproxy stdio: the credential was rejected")
	s.final("mcpproxy stdio: bye")
	s.Close(time.Second)
	assert.Empty(t, buf.String())
}

// Cobra takes "--key" as the unknown flag's value and then reports the
// credential as an unknown command: the stdio handling must still engage.
func TestUnknownFlagSwallowsKeyFlagWithholdsCredential(t *testing.T) {
	root := newStdioTestRoot(t)
	assert.True(t, stdioSelected(root, []string{"--typo", "--key", "synthetic-secret", "stdio"}))
	old := stdioRawArgs
	t.Cleanup(func() { stdioRawArgs = old })
	args := []string{"--typo", "--key", "synthetic-secret", "stdio"}
	stdioRawArgs = func() []string { return args }
	oldRA := rootArgsFn
	rootArgsFn = func() []string { return args }
	t.Cleanup(func() { rootArgsFn = oldRA })
	code, sinkOut, rootErr := runStdioRoot(t, args...)
	assert.NotEqual(t, 0, code)
	assert.NotContains(t, sinkOut+rootErr, "synthetic-secret")
}

// A dropped diagnostic wakes an idle writer, so the drop notice is written
// at once.
func TestStdioSinkDropWakesWriter(t *testing.T) {
	out := &syncBuffer{}
	s := &stdioSink{out: out, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go s.run()
	defer s.Close(time.Second)
	s.Line(strings.Repeat("x", stdioSinkLimit+1))
	assert.Eventually(t, func() bool { return strings.Contains(out.String(), "1 lines dropped") }, 2*time.Second, 10*time.Millisecond)
}

// A withheld drop notice does not keep a closed sink waiting.
func TestStdioSinkClosesAfterWithheldDropNotice(t *testing.T) {
	out := &syncBuffer{}
	s := &stdioSink{out: out, wake: make(chan struct{}, 1), done: make(chan struct{})}
	s.creds = []string{"lines dropped"}
	go s.run()
	s.Line(strings.Repeat("x", stdioSinkLimit+1))
	time.Sleep(50 * time.Millisecond) // the worker consumed the wake-up
	start := time.Now()
	s.Close(2 * time.Second)
	assert.Less(t, time.Since(start), time.Second)
	assert.NotContains(t, out.String(), "lines dropped")
}

// A line carrying the credential keeps its reason: only the credential is
// cut out (FR-005).
func TestStdioSinkRedactsOnlyCredential(t *testing.T) {
	const cred = "mcp_agt_rrrrrrrrrrrrrrrr"
	var buf bytes.Buffer
	s := &stdioSink{out: &buf, wake: make(chan struct{}, 1), done: make(chan struct{})}
	s.creds = stdioSinkCreds([]string{cred})
	go s.run()
	s.Line("mcpproxy stdio: the config /tmp/" + cred + ".json does not exist")
	s.Close(time.Second)
	assert.NotContains(t, buf.String(), cred)
	assert.Contains(t, buf.String(), "does not exist")
	assert.Contains(t, buf.String(), "<withheld>")
}

// With --system a resolution failure carries the static packaged-service
// hint (plan step 4); without it, no hint.
func TestStdioConfigErrorLineSystemHint(t *testing.T) {
	line := stdioConfigErrorLine(errors.New("cannot read the config: permission denied"), true)
	assert.Contains(t, line, "sudo -u mcpproxy mcpproxy --system stdio")
	assert.Contains(t, line, "--url")
	assert.NotContains(t, stdioConfigErrorLine(errors.New("x"), false), "sudo")
}

// A long exit line keeps its end, where the recovery advice is.
func TestStdioSinkFinalLineKeepsTail(t *testing.T) {
	var buf bytes.Buffer
	s := &stdioSink{out: &buf, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go s.run()
	s.final("Error: the data dir /" + strings.Repeat("d", 4<<10) + " has no config; pass --config")
	s.Close(time.Second)
	assert.Contains(t, buf.String(), "pass --config")
	assert.Contains(t, buf.String(), "Error: the data dir /")
}

// newStdioTestRoot builds the real root command for a test. newRootCmd
// attaches the package's global subcommands (activityCmd, …) to the new root,
// and cobra always executes from the root with the root's own args: left
// attached, a later test running such a subcommand would replay this test's
// stdio args. The root's persistent flags write package globals
// (globalOutputFormat, logToFile, …) that later tests read. Cleanup detaches
// the subcommands and puts every root flag back to its default.
func newStdioTestRoot(t *testing.T) *cobra.Command {
	t.Helper()
	root := newRootCmd()
	t.Cleanup(func() {
		root.PersistentFlags().VisitAll(func(fl *pflag.Flag) {
			if sv, ok := fl.Value.(pflag.SliceValue); ok {
				_ = sv.Replace(nil)
			} else {
				_ = fl.Value.Set(fl.DefValue)
			}
			fl.Changed = false
		})
		root.RemoveCommand(root.Commands()...)
	})
	return root
}
