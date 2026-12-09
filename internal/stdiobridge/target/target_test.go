package target

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stdiobridge"
)

func input(t *testing.T, env map[string]string) Input {
	home := t.TempDir()
	return Input{
		Home:         home,
		Cwd:          t.TempDir(),
		Getenv:       func(k string) string { return env[k] },
		LegacyConfig: func() string { return "" },
		GOOS:         "linux",
	}
}

func writeConfig(t *testing.T, dir, body string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	p := filepath.Join(dir, "mcp_config.json")
	require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	return p
}

func TestStdioCandidates_DefaultSocket(t *testing.T) {
	in := input(t, nil)
	tg, err := Resolve(in)
	require.NoError(t, err)
	require.Len(t, tg.Candidates, 1)
	c := tg.Candidates[0]
	assert.Equal(t, stdiobridge.KindIPC, c.Kind)
	assert.Equal(t, "http://localhost/mcp", c.URL)
	if runtime.GOOS != "windows" {
		assert.Equal(t, "unix://"+filepath.Join(in.Home, ".mcpproxy", "mcpproxy.sock"), c.IPC)
	}
}

func TestStdioConfigReadOnly(t *testing.T) {
	in := input(t, nil)
	in.DataDir = filepath.Join(in.Cwd, "nested", "dir")
	_, err := Resolve(in)
	require.NoError(t, err)
	_, statErr := os.Stat(in.DataDir)
	assert.True(t, os.IsNotExist(statErr), "no directory is created")
	_, statErr = os.Stat(filepath.Join(in.Home, ".mcpproxy"))
	assert.True(t, os.IsNotExist(statErr), "no default config is created")

	// A config naming a nonexistent data_dir creates nothing either.
	in = input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"data_dir":"`+filepath.ToSlash(filepath.Join(in.Cwd, "missing"))+`"}`)
	tg, err := Resolve(in)
	require.NoError(t, err)
	_, statErr = os.Stat(filepath.Join(in.Cwd, "missing"))
	assert.True(t, os.IsNotExist(statErr))
	if runtime.GOOS != "windows" {
		assert.Equal(t, "unix://"+filepath.Join(in.Cwd, "missing", "mcpproxy.sock"), tg.Candidates[0].IPC)
	}
}

func TestStdioConfigErrors(t *testing.T) {
	in := input(t, nil)
	in.ConfigFlag, in.ConfigPath = true, filepath.Join(in.Cwd, "nope.json")
	_, err := Resolve(in)
	var te *Error
	require.ErrorAs(t, err, &te)

	in = input(t, nil)
	in.ConfigFlag, in.ConfigPath = true, writeConfig(t, in.Cwd, `{not json`)
	_, err = Resolve(in)
	require.ErrorAs(t, err, &te)

	in = input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"data_dir":"${env:X}"}`)
	_, err = Resolve(in)
	require.ErrorAs(t, err, &te)

	in = input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"data_dir":"relative/dir"}`)
	_, err = Resolve(in)
	require.ErrorAs(t, err, &te)

	// A data dir without its own config while a legacy config exists.
	in = input(t, nil)
	in.DataDir = filepath.Join(in.Cwd, "dd")
	in.LegacyConfig = func() string { return "/home/u/.mcpproxy/mcp_config.json" }
	_, err = Resolve(in)
	require.ErrorAs(t, err, &te)

	// Config too large.
	in = input(t, nil)
	big := make([]byte, maxConfigBytes+10)
	for i := range big {
		big[i] = ' '
	}
	big[0] = '{'
	big[len(big)-1] = '}'
	p := filepath.Join(in.Cwd, "big.json")
	require.NoError(t, os.WriteFile(p, big, 0o600))
	in.ConfigFlag, in.ConfigPath = true, p
	_, err = Resolve(in)
	require.ErrorAs(t, err, &te)
}

func TestStdioTrayEndpointValidated(t *testing.T) {
	for _, ep := range []string{"http://x", "tcp://x", "/plain/path", "npipe://x", "unix://relative.sock"} {
		in := input(t, nil)
		writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"tray_endpoint":"`+ep+`"}`)
		_, err := Resolve(in)
		var te *Error
		assert.ErrorAs(t, err, &te, ep)
	}
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"tray_endpoint":"unix:///tmp/x.sock"}`)
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "unix:///tmp/x.sock", tg.Candidates[0].IPC)
}

func TestStdioExclusiveTargets(t *testing.T) {
	in := input(t, nil)
	in.URL = "https://core.example:8443/mcp/p/work"
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{broken`)
	tg, err := Resolve(in)
	require.NoError(t, err, "--url ignores a broken implicit config")
	assert.Equal(t, []stdiobridge.Candidate{{Kind: stdiobridge.KindExplicit, URL: in.URL}}, tg.Candidates)

	in.ConfigFlag, in.ConfigPath = true, "/x"
	_, err = Resolve(in)
	assert.Error(t, err)

	for _, bad := range []string{"ftp://x/mcp", "http:///mcp", "http://u:p@h/mcp", "http://h/mcp?apikey=1"} {
		in := input(t, nil)
		in.URL = bad
		_, err := Resolve(in)
		assert.Error(t, err, bad)
	}

	in = input(t, map[string]string{"MCPPROXY_TRAY_ENDPOINT": "http://127.0.0.1:9000/base/"})
	in.Path = "/mcp/s/github"
	tg, err = Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:9000/base/mcp/s/github", tg.Candidates[0].URL)
}

func TestStdioTCPFallbackOnlyWhenSocketDisabled(t *testing.T) {
	cases := []struct {
		name     string
		cfg      string
		fallback bool
		want     int
	}{
		{"absent no flag", `{}`, false, 1},
		{"absent flag", `{}`, true, 1},
		{"true no flag", `{"enable_socket":true}`, false, 1},
		{"true flag", `{"enable_socket":true}`, true, 1},
		{"false no flag", `{"enable_socket":false}`, false, 1},
		{"false flag", `{"enable_socket":false}`, true, 2},
	}
	for _, c := range cases {
		in := input(t, nil)
		writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), c.cfg)
		in.TCPFallback = c.fallback
		tg, err := Resolve(in)
		require.NoError(t, err, c.name)
		assert.Len(t, tg.Candidates, c.want, c.name)
		if c.want == 2 {
			assert.Equal(t, stdiobridge.Candidate{Kind: stdiobridge.KindDiscoveredTCP, URL: "http://127.0.0.1:8080/mcp"}, tg.Candidates[1])
		}
	}

	// TLS → https; LAN listen not discovered; a credential skips TCP.
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"enable_socket":false,"listen":":9443","tls":{"enabled":true}}`)
	in.TCPFallback = true
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "https://127.0.0.1:9443/mcp", tg.Candidates[1].URL)

	in = input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"enable_socket":false,"listen":"192.168.1.5:8080"}`)
	in.TCPFallback = true
	tg, err = Resolve(in)
	require.NoError(t, err)
	assert.Len(t, tg.Candidates, 1)
	assert.NotEmpty(t, tg.NotRunningHint)

	in = input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"enable_socket":false}`)
	in.TCPFallback, in.HasCredential = true, true
	tg, err = Resolve(in)
	require.NoError(t, err)
	assert.Len(t, tg.Candidates, 1)
	assert.NotEmpty(t, tg.Warnings)
}

func TestStdioEnvOverridesListen(t *testing.T) {
	in := input(t, map[string]string{"MCPPROXY_LISTEN": "127.0.0.1:7777", "MCPP_CONFIG": "/nope"})
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"enable_socket":false,"listen":"127.0.0.1:8080"}`)
	in.TCPFallback = true
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:7777/mcp", tg.Candidates[1].URL)
}

func TestStdioDataDirEnvSelectsConfig(t *testing.T) {
	in := input(t, nil)
	dd := filepath.Join(in.Cwd, "inst2")
	writeConfig(t, dd, `{"tray_endpoint":"unix:///tmp/inst2.sock"}`)
	in.DataDir = "inst2" // relative: resolved against the bridge's cwd
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "unix:///tmp/inst2.sock", tg.Candidates[0].IPC)
}

// The config may be JSONC once the core keeps its comments.
func TestStdioConfigAcceptsComments(t *testing.T) {
	in := input(t, map[string]string{"MCPP_CONFIG": "/nope"})
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), "{\n// socket off\n\"enable_socket\": false,\n\"listen\": \"127.0.0.1:8080\", /* tcp */\n}\n")
	in.TCPFallback = true
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:8080/mcp", tg.Candidates[len(tg.Candidates)-1].URL)
}

func TestURLContains(t *testing.T) {
	const cred = "mcp_agt_secretsecret12"
	assert.True(t, URLContains("https://h/mcp/p/mcp_agt_secretsecret12", cred))
	assert.True(t, URLContains("https://h/mcp/p/mcp%5Fagt_secretsecret12", cred))
	assert.True(t, URLContains("https://h/mcp?x=mcp_agt_secretsecret12", cred))
	assert.False(t, URLContains("https://h/mcp", cred))
	assert.True(t, URLContains("https://core.example/mcp/s3cr3t bridge", "s3cr3t%20bridge"), "serialised escaping")
}

func TestExplicitURLApikeyRawQuery(t *testing.T) {
	assert.Error(t, ValidateExplicitURL("https://core.example/mcp?apikey=legacy-secret;trace=1"))
	assert.Error(t, ValidateExplicitURL("https://core.example/mcp?x=1&APIKEY=2"))
	assert.NoError(t, ValidateExplicitURL("https://core.example/mcp?x=1"))
	in := input(t, nil)
	in.URLFlag = true
	_, err := Resolve(in)
	assert.Error(t, err, "an explicitly empty --url never falls back to discovery")
}

func TestURLContainsMalformedEscape(t *testing.T) {
	assert.True(t, URLContains("https://h/mcp?bad=%zz&x=mcp%5Fagt%5Fsecretsecret12;y=1", "mcp_agt_secretsecret12"))
	assert.Error(t, ValidateExplicitURL("https://b\u00fccher.example/mcp"))
}

func TestStdioTrayEndpointDoubleSlashBase(t *testing.T) {
	in := input(t, map[string]string{"MCPPROXY_TRAY_ENDPOINT": "https://core.example//proxy/"})
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "https://core.example//proxy/mcp", tg.Candidates[0].URL)
}

func TestStdioTrayEndpointBaseURL(t *testing.T) {
	in := input(t, map[string]string{"MCPPROXY_TRAY_ENDPOINT": "https://core.example/base"})
	in.Path = "/mcp/s/my%20server"
	tg, err := Resolve(in)
	require.NoError(t, err)
	assert.Equal(t, "https://core.example/base/mcp/s/my%20server", tg.Candidates[0].URL)
}

func TestReadBoundedRejectsNonRegular(t *testing.T) {
	_, found, err := ReadBounded(t.TempDir(), 100)
	assert.True(t, found)
	assert.Error(t, err)
	_, found, err = ReadBounded(filepath.Join(t.TempDir(), "none"), 100)
	assert.False(t, found)
	assert.NoError(t, err)
}

func TestStdioEmptyListenUsesCoreDefault(t *testing.T) {
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"enable_socket":false,"listen":""}`)
	in.TCPFallback = true
	tg, err := Resolve(in)
	require.NoError(t, err)
	require.Len(t, tg.Candidates, 2)
	assert.Contains(t, tg.Candidates[1].URL, "127.0.0.1:8080")
}

func TestStdioNoHomeFailsDiscovery(t *testing.T) {
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Cwd, ".mcpproxy"), `{}`)
	in.Home = ""
	_, err := Resolve(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "home directory")

	// An absolute --config with an absolute data_dir needs no home.
	in.ConfigFlag = true
	dd := t.TempDir()
	in.ConfigPath = writeConfig(t, t.TempDir(), `{"data_dir":"`+filepath.ToSlash(dd)+`"}`)
	_, err = Resolve(in)
	require.NoError(t, err)
}

func TestStdioTrayEndpointSchemeCaseInsensitive(t *testing.T) {
	tg, err := Resolve(input(t, map[string]string{"MCPPROXY_TRAY_ENDPOINT": "HTTPS://core.example"}))
	require.NoError(t, err)
	assert.True(t, tg.Exclusive)
}

func TestListenURLRejectsOddPorts(t *testing.T) {
	for _, l := range []string{"127.0.0.1:8080@127.0.0.1", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:99999", "127.0.0.1:0x50"} {
		_, ok := listenURL(l, false)
		assert.False(t, ok, l)
	}
	u, ok := listenURL("127.0.0.1:8080", false)
	assert.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:8080", u)
	u, ok = listenURL("[0:0:0:0:0:0:0:0]:8080", false)
	assert.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:8080", u)
	// A zero-padded port is the decimal port the core listens on.
	u, ok = listenURL("127.0.0.1:08080", false)
	assert.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:8080", u)
}

func TestConfigFlagPathNotLexicallyCleaned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths")
	}
	assert.Equal(t, "/cwd/link/../mcp_config.json", rawAgainst("link/../mcp_config.json", "/cwd"))
	assert.Equal(t, "/tmp/link/../mcp_config.json", rawAgainst("/tmp/link/../mcp_config.json", "/cwd"))
}

// "~" in --data-dir is not expanded, as in the core: the path is relative
// to the working directory (FR-002).
func TestStdioDataDirTildeIsRelative(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the default IPC address on Windows is a named pipe, not a path under the data dir")
	}
	in := input(t, nil)
	in.DataDir, in.DataDirFlag = "~/proxy", true
	tg, err := Resolve(in)
	require.NoError(t, err)
	cwd, err := filepath.EvalSymlinks(in.Cwd)
	require.NoError(t, err)
	want := filepath.Join(cwd, "~", "proxy")
	var found bool
	for _, c := range tg.Candidates {
		if strings.Contains(c.IPC, want) {
			found = true
		}
	}
	assert.True(t, found, "candidates %+v want under %s", tg.Candidates, want)
}

func TestStdioDanglingConfigSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	in := input(t, nil)
	dir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing.json"), filepath.Join(dir, "mcp_config.json")))
	in.DataDir, in.DataDirFlag = dir, true
	_, err := Resolve(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink to a missing file")
}

func TestStdioDanglingDefaultConfigSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	in := input(t, nil)
	dir := filepath.Join(in.Home, ".mcpproxy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing.json"), filepath.Join(dir, "mcp_config.json")))
	_, err := Resolve(in)
	require.Error(t, err)
}

func TestStdioEmptyConfigFlagRefused(t *testing.T) {
	for _, cwd := range []string{"", t.TempDir()} {
		in := input(t, nil)
		in.Cwd = cwd
		in.ConfigFlag, in.ConfigPath = true, ""
		in.DataDir = t.TempDir()
		_, err := Resolve(in)
		var te *Error
		require.ErrorAs(t, err, &te, "cwd %q", cwd)
	}
}
