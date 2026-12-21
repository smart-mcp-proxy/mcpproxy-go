package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func saveAndRead(t *testing.T, path string, cfg *Config) string {
	t.Helper()
	require.NoError(t, SaveConfig(cfg, path))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestSaveNewFileHoldsOnlyNonDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:9999"
	cfg.Servers = []*ServerConfig{{Name: "gh", URL: "https://example.com/mcp", Protocol: "http", Enabled: true}}

	got := saveAndRead(t, path, cfg)

	assert.True(t, strings.HasPrefix(got, "{\n  \"$schema\": \""+ConfigSchemaURL+"\",\n"), got)
	assert.Contains(t, got, `"listen": "127.0.0.1:9999"`)
	assert.Contains(t, got, `"name": "gh"`)
	assert.NotContains(t, got, `"tools_limit"`, "a default must not be written")
	assert.NotContains(t, got, `"enable_socket"`, "a default must not be written")

	loaded, err := DecodeConfigFile(path)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9999", loaded.Listen)
	assert.Equal(t, 15, loaded.ToolsLimit)
	require.Len(t, loaded.Servers, 1)
	assert.Equal(t, "https://example.com/mcp", loaded.Servers[0].URL)
}

func TestSavePatchesFileInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := `{
    // Where the proxy listens.
    "listen": "127.0.0.1:8080", // explicit default, kept
    "tools_limit": 15,
    "mcpServers": [
        // My GitHub server
        {
            "name": "gh",
            "url": "https://example.com/mcp", // remote
            "protocol": "http",
            "enabled": true,
            "created": "2026-01-01T00:00:00Z",
        },
        {
            "name": "local",
            "command": "npx",
            "args": ["-y", "pkg"],
            "protocol": "stdio",
            "enabled": true,
            "created": "2026-01-01T00:00:00Z"
        }
    ],
    "unknown_key": {"left": "alone"}
}
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := DecodeConfigFile(path)
	require.NoError(t, err)

	cfg.ToolsLimit = 30
	cfg.Servers[1].Enabled = false
	cfg.Servers = append(cfg.Servers, &ServerConfig{Name: "new", URL: "https://new.example/mcp", Protocol: "http", Enabled: true, Created: cfg.Servers[0].Created})

	got := saveAndRead(t, path, cfg)

	for _, keep := range []string{
		"// Where the proxy listens.",
		`"listen": "127.0.0.1:8080", // explicit default, kept`,
		"// My GitHub server",
		`"url": "https://example.com/mcp", // remote`,
		`"unknown_key": {"left": "alone"}`,
		`"args": ["-y", "pkg"],`,
	} {
		assert.Contains(t, got, keep)
	}
	assert.Contains(t, got, `"tools_limit": 30,`)
	assert.Contains(t, got, "\n        {\n            \"name\": \"new\",", "a new server takes the file's indentation")
	assert.NotContains(t, got, `"enable_socket"`)

	loaded, err := DecodeConfigFile(path)
	require.NoError(t, err)
	assert.Equal(t, 30, loaded.ToolsLimit)
	require.Len(t, loaded.Servers, 3)
	assert.False(t, loaded.Servers[1].Enabled)
	assert.Equal(t, "new", loaded.Servers[2].Name)

	// Removing a server takes its comment with it and leaves the rest alone.
	loaded.Servers = loaded.Servers[1:]
	got = saveAndRead(t, path, loaded)
	assert.NotContains(t, got, "// My GitHub server")
	assert.Contains(t, got, "// Where the proxy listens.")
	again, err := DecodeConfigFile(path)
	require.NoError(t, err)
	require.Len(t, again.Servers, 2)
	assert.Equal(t, "local", again.Servers[0].Name)

	// Saving an unchanged config leaves the file byte for byte.
	before := got
	assert.Equal(t, before, saveAndRead(t, path, again))
}

func TestSaveDoesNotPinDefaultDataDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"listen": "127.0.0.1:8080"}`), 0o600))
	cfg, err := DecodeConfigFile(path)
	require.NoError(t, err)
	cfg.DataDir = defaultDataDirPath()

	assert.NotContains(t, saveAndRead(t, path, cfg), "data_dir")
}

func TestSaveFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles", "mcp_config.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
	require.NoError(t, os.WriteFile(target, []byte("{\n  // mine\n  \"listen\": \"127.0.0.1:8080\"\n}\n"), 0o600))
	link := filepath.Join(dir, "mcp_config.json")
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Fatal(err)
	}
	cfg, err := DecodeConfigFile(link)
	require.NoError(t, err)
	cfg.ToolsLimit = 42
	require.NoError(t, SaveConfig(cfg, link))

	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "the link must stay a link")
	b, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Contains(t, string(b), "// mine")
	assert.Contains(t, string(b), `"tools_limit": 42`)
}

func TestLoadAcceptsJSONC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte("{\n  /* block */\n  \"tools_limit\": 7, // line\n}\n"), 0o600))
	cfg, err := DecodeConfigFile(path)
	require.NoError(t, err)
	assert.Equal(t, 7, cfg.ToolsLimit)
}

// A file that cannot be edited in place (a repeated key here) is rewritten
// from scratch, still sparse, after a copy of it is kept in .rewritten.bak.
func TestSaveRewritesSparseWhenNotPatchable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := "{\n  // mine\n  \"tools_limit\": 5,\n  \"tools_limit\": 7\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	// A stale world-readable backup and a symlink planted at the old .bak name
	// must neither keep their mode nor be written through.
	require.NoError(t, os.WriteFile(path+".rewritten.bak", []byte("old"), 0o644))
	victim := filepath.Join(filepath.Dir(path), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(victim, path+".bak"))
	}
	cfg := DefaultConfig()
	cfg.ToolsLimit = 9
	defer func() {
		v, _ := os.ReadFile(victim)
		assert.Equal(t, "keep", string(v))
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path + ".rewritten.bak")
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
	}()

	got := saveAndRead(t, path, cfg)
	assert.Contains(t, got, `"$schema"`)
	assert.Contains(t, got, `"tools_limit": 9`)
	assert.NotContains(t, got, `"listen"`, "the rewrite holds only non-default settings")
	assert.NotContains(t, got, `"data_dir"`)
	backup, err := os.ReadFile(path + ".rewritten.bak")
	require.NoError(t, err)
	assert.Equal(t, original, string(backup))
}

// data_dir stays as the file has it: an empty value, or a reference the
// loader expands for this process only.
func TestSaveKeepsDataDirAsWritten(t *testing.T) {
	t.Cleanup(ResetProcessOverrides)
	dir := t.TempDir()
	t.Setenv("MCPX_TEST_DATA_DIR", filepath.Join(dir, "data"))
	for _, value := range []string{`""`, `"${env:MCPX_TEST_DATA_DIR}"`} {
		ResetProcessOverrides()
		path := filepath.Join(dir, "mcp_config.json")
		original := "{\n  \"data_dir\": " + value + "\n}\n"
		require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		require.NotEmpty(t, cfg.DataDir)
		cfg.ToolsLimit = 9

		got := saveAndRead(t, path, cfg)
		assert.Contains(t, got, `"data_dir": `+value, got)
	}
}

// Only a file with CRLF throughout gets CRLF on inserted lines.
func TestSaveKeepsMixedLineEndingsAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte("{\r\n  \"listen\": \"127.0.0.1:8080\"\n}\n"), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	cfg.ToolsLimit = 42
	assert.Equal(t, 1, strings.Count(saveAndRead(t, path, cfg), "\r\n"))
}

// A save that changes nothing leaves the file and its mtime alone.
func TestSaveWithoutChangesDoesNotRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte("{\"tools_limit\": 9}\n"), 0o600))
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, old, old))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.NoError(t, SaveConfig(cfg, path))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(old), "mtime moved to %v", info.ModTime())
}

func TestFileHoldsConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	cfg := DefaultConfig()
	cfg.ToolsLimit = 21
	disk := []byte(saveAndRead(t, path, cfg))
	same, _ := json.Marshal(cfg)
	assert.True(t, FileHoldsConfig(disk, same))
	cfg.ToolsLimit = 22
	changed, _ := json.Marshal(cfg)
	assert.False(t, FileHoldsConfig(disk, changed))
}

// A key spelled in another case, or the legacy teams alias, is reported under
// the name the loader gives it, at any depth.
func TestFileSettingPathsCanonicalizesSpellings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"TOOLS_LIMIT": 5, "Teams": {}, "Audit_Log": {"ENABLED": true}, "x_unknown": 1}`), 0o600))
	assert.Equal(t, []string{"tools_limit", "server_edition", "audit_log", "audit_log.enabled", "x_unknown"}, FileSettingPaths(path))
}

func TestFileSettingPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte("{\n  // c\n  \"listen\": \":1\",\n  \"audit_log\": {\"enabled\": true},\n  \"mcpServers\": [{\"name\": \"x\"}],\n}\n"), 0o600))
	assert.Equal(t, []string{"listen", "audit_log", "audit_log.enabled", "mcpServers"}, FileSettingPaths(path))
	assert.Nil(t, FileSettingPaths(filepath.Join(t.TempDir(), "missing.json")))
}

// A hand-written server has no "created"; the loader stamps one in memory,
// and a save must not write that stamp into the file.
func TestSaveKeepsHandWrittenServersUnstamped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := "{\n  \"mcpServers\": [\n    {\"name\": \"gh\", \"url\": \"https://example.com/mcp\"}\n  ]\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.False(t, cfg.Servers[0].Created.IsZero())
	assert.Equal(t, original, saveAndRead(t, path, cfg))

	cfg.Servers = append(cfg.Servers, &ServerConfig{Name: "new", URL: "https://example.org/mcp", Enabled: true})
	got := saveAndRead(t, path, cfg)
	assert.Equal(t, 0, strings.Count(got, `"created"`), "neither the hand-written nor the zero-stamped new server gets one")
	assert.NotContains(t, got, `"updated"`)
	assert.NotContains(t, got, `"oauth"`)
}

// Servers are matched by name, so removing one, adding one or reordering
// them keeps each server's comments with it.
func TestSaveKeepsServerCommentsWithTheirServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
  "mcpServers": [
    // A: work account
    {"name": "a", "url": "https://a.example/mcp", "created": "2026-01-01T00:00:00Z"},
    // B: personal
    {"name": "b", "url": "https://b.example/mcp", "created": "2026-01-01T00:00:00Z"},
    // C: tools
    {"name": "c", "url": "https://c.example/mcp", "created": "2026-01-01T00:00:00Z"}
  ]
}
`), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	b, c := cfg.Servers[1], cfg.Servers[2]
	cfg.Servers = []*ServerConfig{c, b, {Name: "d", URL: "https://d.example/mcp", Enabled: true}}

	got := saveAndRead(t, path, cfg)
	assert.NotContains(t, got, "work account")
	assert.Contains(t, got, "[\n    // C: tools\n    {\"name\": \"c\"", "the moved server keeps its comment, indented")
	assert.Regexp(t, `// B: personal\s*\{"name": "b"`, got)
	assert.Less(t, strings.Index(got, `"name": "c"`), strings.Index(got, `"name": "b"`))
	assert.Less(t, strings.Index(got, `"name": "b"`), strings.Index(got, `"name": "d"`))

	loaded, err := DecodeConfigFile(path)
	require.NoError(t, err)
	require.Len(t, loaded.Servers, 3)
	assert.Equal(t, []string{"c", "b", "d"}, []string{loaded.Servers[0].Name, loaded.Servers[1].Name, loaded.Servers[2].Name})
}

// A comment inside an empty array or object survives the first insertion.
func TestSaveKeepsCommentInEmptyComposite(t *testing.T) {
	for name, body := range map[string]string{
		"line":  "{\n  \"mcpServers\": [ // add servers here\n  ]\n}\n",
		"block": "{\n  \"mcpServers\": [ /* add servers here */ ]\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			cfg, err := LoadFromFile(path)
			require.NoError(t, err)
			cfg.Servers = []*ServerConfig{{Name: "d", URL: "https://d.example/mcp", Enabled: true}}
			got := saveAndRead(t, path, cfg)
			assert.Contains(t, got, "add servers here")
			loaded, err := DecodeConfigFile(path)
			require.NoError(t, err)
			require.Len(t, loaded.Servers, 1)
		})
	}
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte("{\n  \"logging\": { // tune later\n  }\n}\n"), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	cfg.Logging.Level = "debug"
	assert.Contains(t, saveAndRead(t, path, cfg), "tune later")
}

// A file with CRLF line endings keeps them on the lines a save inserts.
func TestSaveKeepsCRLF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(path, []byte("{\r\n  \"listen\": \"127.0.0.1:8080\"\r\n}\r\n"), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	cfg.ToolsLimit = 42

	got := saveAndRead(t, path, cfg)
	assert.Contains(t, got, "\"tools_limit\": 42")
	assert.Equal(t, strings.Count(got, "\n"), strings.Count(got, "\r\n"), "every line ends in CRLF: %q", got)
}

// A key spelled in another case (the decoder ignores case) is edited where
// the file has it: no second member is appended, and setting it back to its
// default is written in place instead of rewriting the file.
func TestSavePatchesKeySpelledInAnotherCase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := "{\n  // mine\n  \"TOOLS_LIMIT\": 7,\n  \"Logging\": {\"LEVEL\": \"debug\"}\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.Equal(t, 7, cfg.ToolsLimit)

	cfg.ToolsLimit = 9
	got := saveAndRead(t, path, cfg)
	assert.Contains(t, got, "// mine")
	assert.Equal(t, 1, strings.Count(strings.ToLower(got), `"tools_limit"`), got)
	assert.Contains(t, got, `"TOOLS_LIMIT": 9`, "the key keeps the file's spelling")
	_, err = os.Stat(path + ".rewritten.bak")
	assert.True(t, os.IsNotExist(err), "the file must be edited in place")

	cfg, err = LoadFromFile(path)
	require.NoError(t, err)
	require.Equal(t, 9, cfg.ToolsLimit)
	cfg.ToolsLimit = DefaultConfig().ToolsLimit
	cfg.Logging.Level = "warn"
	got = saveAndRead(t, path, cfg)
	assert.Contains(t, got, "// mine")
	_, err = os.Stat(path + ".rewritten.bak")
	assert.True(t, os.IsNotExist(err), "the file must be edited in place")
	loaded, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, DefaultConfig().ToolsLimit, loaded.ToolsLimit)
	assert.Equal(t, "warn", loaded.Logging.Level)
	assert.Contains(t, got, `"TOOLS_LIMIT": 15`, "a key the file holds stays, even at its default")
	assert.Contains(t, got, `"Logging": {"LEVEL": "warn"}`, got)
}

func TestSavePatchesCasedServerFieldsAfterReorder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := `{
  "MCPSERVERS": [
    {"NAME": "one", "URL": "https://one.example/mcp"},
    {"name": "two", "Url": "https://two.example/mcp"}
  ]
}
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.Len(t, cfg.Servers, 2)
	cfg.Servers[0], cfg.Servers[1] = cfg.Servers[1], cfg.Servers[0]
	cfg.Servers[1].URL = "https://one.example/new"

	got := saveAndRead(t, path, cfg)
	assert.Contains(t, got, `"MCPSERVERS"`)
	assert.Contains(t, got, `{"name": "two", "Url": "https://two.example/mcp"}`)
	assert.Contains(t, got, `{"NAME": "one", "URL": "https://one.example/new"}`)
	assert.Less(t, strings.Index(got, `"two"`), strings.Index(got, `"one"`), "the entries follow the new order: %s", got)
	assert.Equal(t, 2, strings.Count(strings.ToLower(got), `"url"`), got)
}

// A server's "quarantined" counts as stated only under that exact spelling,
// so approving a server whose file spells it "QUARANTINED" adds the key next
// to it instead of renaming it, and the file keeps its comments.
func TestSaveApprovesServerWithCasedQuarantinedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := `{
  // keep me
  "mcpServers": [
    {"name": "one", "URL": "https://one.example/mcp", "QUARANTINED": true, "created": "2026-01-01T00:00:00Z"}
  ]
}
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.True(t, cfg.Servers[0].Quarantined)
	cfg.Servers[0].Quarantined = false
	cfg.Servers[0].MarkQuarantineExplicitlySet(true)

	got := saveAndRead(t, path, cfg)
	assert.Contains(t, got, "// keep me", got)
	assert.Contains(t, got, `"URL": "https://one.example/mcp"`, got)
	assert.Contains(t, got, `"quarantined": false`, got)
	assert.NoFileExists(t, path+".rewritten.bak")
	reloaded, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.False(t, reloaded.Servers[0].Quarantined)
	assert.True(t, reloaded.Servers[0].QuarantineExplicitlySet())
}

// A map's keys are the user's own, not field names: two that differ only in
// case both survive a save that edits something else (#2220).
func TestSaveKeepsCaseDistinctMapKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := "{\n  \"docker_isolation\": {\"default_images\": {\"python\": \"a:1\", \"PYTHON\": \"b:2\", \"Node\": \"c:3\"}}\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.Equal(t, "b:2", cfg.DockerIsolation.DefaultImages["PYTHON"])

	cfg.ToolsLimit = 9
	got := saveAndRead(t, path, cfg)
	for _, k := range []string{`"python": "a:1"`, `"PYTHON": "b:2"`, `"Node": "c:3"`} {
		assert.Contains(t, got, k, got)
	}
	loaded, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, 9, loaded.ToolsLimit, "the edit itself was saved")
	for k, v := range map[string]string{"python": "a:1", "PYTHON": "b:2", "Node": "c:3"} {
		assert.Equal(t, v, loaded.DockerIsolation.DefaultImages[k], k)
	}
}

// A zero "created" is no stamp: the loader fills it with the time of each
// load, so a save that changes nothing must not write a load's time over it.
func TestSaveKeepsZeroCreatedAsWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := "{\n  \"mcpServers\": [\n    {\"name\": \"a\", \"url\": \"https://a.example/mcp\", \"CREATED\": \"0001-01-01T00:00:00Z\"},\n    {\"name\": \"b\", \"url\": \"https://b.example/mcp\", \"created\": \"0001-01-01T00:00:00Z\"}\n  ]\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, saveAndRead(t, path, cfg))
}

// A key written with escapes keeps them: restoring its spelling must not
// rewrite how the file writes it.
func TestSaveKeepsEscapedKeyAsWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := "{\n  \"tools_limit\": 7,\n  \"mcpServers\": [\n    {\"name\": \"s\", \"\\u0055RL\": \"https://s.example/mcp\", \"created\": \"2026-01-01T00:00:00Z\"}\n  ]\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.Equal(t, "https://s.example/mcp", cfg.Servers[0].URL)
	cfg.ToolsLimit = 9
	assert.Equal(t, strings.Replace(original, "7", "9", 1), saveAndRead(t, path, cfg))
}

// A renamed server keeps the spelling of its keys, its "Name" key included.
func TestSaveRenameKeepsServerKeySpellings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := "{\n  \"mcpServers\": [\n    {\"Name\": \"old\", \"URL\": \"https://s.example/mcp\", \"created\": \"2026-01-01T00:00:00Z\"}\n  ]\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	cfg.Servers[0].Name = "new"
	require.NoError(t, SaveConfigWithServerRenames(cfg, nil, path, map[string]string{"old": "new"}))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, strings.Replace(original, `"old"`, `"new"`, 1), string(got))
	assert.NoFileExists(t, path+".rewritten.bak")
}

func TestSaveRenamePreservesCreatedOnDisk(t *testing.T) {
	for _, tc := range []struct {
		name, created string
	}{
		{"omitted", ""},
		{"zero", `, "CREATED": "0001-01-01T00:00:00Z"`},
		{"explicit", `, "created": "2026-01-01T00:00:00Z"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			original := "{\n  \"mcpServers\": [\n    // Keep this comment.\n    " +
				`{"name": "old", "url": "https://s.example/mcp"` + tc.created + "}\n  ]\n}\n"
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			cfg, err := LoadFromFile(path)
			require.NoError(t, err)
			require.False(t, cfg.Servers[0].Created.IsZero())
			cfg.Servers[0].Name = "new"
			require.NoError(t, SaveConfigWithServerRenames(cfg, nil, path, map[string]string{"old": "new"}))

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, strings.Replace(original, `"old"`, `"new"`, 1), string(got))
			assert.NoFileExists(t, path+".rewritten.bak")

			reloaded, err := LoadFromFile(path)
			require.NoError(t, err)
			require.Len(t, reloaded.Servers, 1)
			assert.Equal(t, "new", reloaded.Servers[0].Name)
			assert.False(t, reloaded.Servers[0].Created.IsZero())
			if tc.name == "explicit" {
				assert.True(t, cfg.Servers[0].Created.Equal(reloaded.Servers[0].Created))
			}
		})
	}
}

// A rename onto a name the file already uses must not touch that server's
// own "created".
func TestSaveRenameOntoExistingServerKeepsItsCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	original := `{
  "mcpServers": [
    {"name": "a", "url": "https://a.example/mcp"},
    {"name": "b", "url": "https://b.example/mcp", "created": "2026-01-01T00:00:00Z"}
  ]
}
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.NoError(t, SaveConfigWithServerRenames(cfg, nil, path, map[string]string{"a": "b"}))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(got))
}
