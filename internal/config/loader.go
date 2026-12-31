package config

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/viper"
	"github.com/tailscale/hujson"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
)

const (
	DefaultDataDir = ".mcpproxy"
	ConfigFileName = "mcp_config.json"
	trueValue      = "true"
	falseValue     = "false"
)

// DecodeConfigFile decodes the config file over the defaults and applies only
// the read-time normalizations (legacy key migration, created stamps). Unlike
// LoadFromFile it applies no env overrides, runs no validation, creates no
// directories and touches no process-global state, so it is safe as the base
// of a read-modify-write save while the server is running. (Not "ReadFile":
// the oauth door scan keys config-returning functions by bare name and would
// taint every os.ReadFile call in the tree.)
func DecodeConfigFile(configPath string) (*Config, error) {
	cfg := DefaultConfig()
	if err := loadConfigFile(configPath, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadFromFile loads configuration from a specific file
func LoadFromFile(configPath string) (*Config, error) {
	cfg := DefaultConfig()

	if configPath != "" {
		if err := loadConfigFile(configPath, cfg); err != nil {
			return nil, fmt.Errorf("failed to load config file %s: %w", configPath, err)
		}
	}
	cfg.loadConfigPath = configPath

	// Set data directory if not specified
	if cfg.DataDir == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to get user home directory: %w", err)
		}
		cfg.DataDir = filepath.Join(homeDir, DefaultDataDir)
	}

	// Expand secret/env refs in DataDir before creating it. A load that fails
	// after this leaves the recorded reference as it was: the running config
	// still has the old directory, and a save must keep the file's reference.
	restoreDataDirRef := expandDataDir(cfg, configPath)
	loaded := false
	defer func() {
		if !loaded {
			restoreDataDirRef()
		}
	}()
	emitSecretFileDirsWarnings(cfg)
	// server_edition.oauth.client_id/client_secret are deliberately NOT
	// expanded here (cross-review round 6, chunk 3 P2, superseding round 1's
	// in-place expansion): this cfg is what becomes r.cfg/r.desiredCfg and is
	// round-tripped back to disk by SaveConfig on every later PATCH
	// /api/v1/config or /config/apply, so resolving the secret into it here
	// would persist the plaintext value instead of the operator's
	// `${env:...}` reference. ServerEditionConfig.Validate() (reached just
	// below) resolves it itself, read-only, to enforce the "required" check
	// against the actual value; auth.NewOAuthHandler resolves it again on its
	// own private, never-persisted config clone to get the live secret for
	// the token endpoint.

	// Create data directory if it doesn't exist.
	// Skip if the path still contains unresolved ${...} refs (e.g., missing env var) —
	// these are invalid path characters on Windows and the directory can't be created anyway.
	if !strings.Contains(cfg.DataDir, "${") {
		if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
			return nil, fmt.Errorf("failed to create data directory %s: %w", cfg.DataDir, err)
		}
	}

	// Apply environment variable overrides for TLS configuration
	applyTLSEnvOverrides(cfg)

	// Migrate an unrecognized per-server trust_mode to the fail-closed tier
	// BEFORE validating: a bogus value must not brick an existing install.
	warnNormalizedTrustModes(cfg)
	warnNormalizedForwardHeaders(cfg)
	warnNormalizedOAuthEndpointOverrides(cfg)

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	// Initialize registries from config
	initializeRegistries(cfg)

	loaded = true
	return cfg, nil
}

// warnNormalizedTrustModes applies NormalizeTrustModes and reports each rewrite
// on stderr (the loader has no injected logger; this matches the other
// load-time WARN lines here). The daemon starts, the runtime behaves exactly as
// it already did for the unrecognized value (manual), and the operator is told
// instead of being left with a proxy that refuses to boot (GH #938).
func warnNormalizedTrustModes(cfg *Config) {
	for _, n := range NormalizeTrustModes(cfg) {
		fmt.Fprintf(os.Stderr,
			"WARN: server %q has an unrecognized trust_mode %q; treating it as %q (valid: %s)\n",
			n.Server, n.Original, TrustModeManual, strings.Join(ValidTrustModes(), ", "))
	}
}

// warnNormalizedForwardHeaders applies NormalizeForwardHeaders and reports each
// dropped entry on stderr. Names only, never values; boot never fails (Spec 112
// FR-005b).
func warnNormalizedForwardHeaders(cfg *Config) {
	for _, n := range NormalizeForwardHeaders(cfg) {
		fmt.Fprintf(os.Stderr,
			"WARN: server %q forward_headers: dropped unusable entries %q (invalid, denied, duplicate, over the 32-entry cap, or colliding with a static header)\n",
			n.Server, strings.Join(n.Dropped, ", "))
	}
}

// warnNormalizedOAuthEndpointOverrides drops unusable per-server OAuth endpoint
// overrides and reports each by field name only (Spec 113 FR-023: never the
// value, which may carry credentials). Boot never fails on them.
func warnNormalizedOAuthEndpointOverrides(cfg *Config) {
	for _, n := range NormalizeOAuthEndpointOverrides(cfg) {
		fmt.Fprintf(os.Stderr,
			"WARN: server %q oauth: dropped invalid endpoint override(s) %q (must be an absolute https URL, or http on a loopback host, without query, fragment or userinfo)\n",
			n.Server, strings.Join(n.Dropped, ", "))
	}
}

// Load loads configuration from file, environment, and defaults
func Load() (*Config, error) {
	cfg, _, err := LoadWithPath()
	return cfg, err
}

// LoadWithPath is Load that also reports which config file it read (or
// created), so callers that persist later write to the file they loaded
// rather than to a path re-derived from data_dir.
func LoadWithPath() (*Config, string, error) {
	cfg := DefaultConfig()

	// Set up viper
	setupViper()

	// Load from config file if specified
	configPath := viper.GetString("config")
	configFileAutoLoaded := false
	if configPath != "" {
		if err := loadConfigFile(configPath, cfg); err != nil {
			return nil, "", fmt.Errorf("failed to load config file %s: %w", configPath, err)
		}
	} else {
		// Try to find config file in common locations
		configFound, foundPath, err := findAndLoadConfigFile(cfg)
		if err != nil && configFound {
			return nil, "", err // Only return error if config was found but couldn't be loaded
		}
		configFileAutoLoaded = configFound
		// Discovery returns "mcp_config.json" for the cwd hit; report it
		// absolute so later saves do not depend on the working directory.
		if abs, absErr := filepath.Abs(foundPath); configFound && absErr == nil {
			configPath = abs
		} else {
			configPath = foundPath
		}

		// If no config file was found, create a default one
		if !configFound {
			// Set data directory first to know where to create the config
			if cfg.DataDir == "" {
				homeDir, err := os.UserHomeDir()
				if err != nil {
					return nil, "", fmt.Errorf("failed to get user home directory: %w", err)
				}
				cfg.DataDir = filepath.Join(homeDir, DefaultDataDir)
			}

			// Create data directory if it doesn't exist
			if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
				return nil, "", fmt.Errorf("failed to create data directory %s: %w", cfg.DataDir, err)
			}

			// Create default config file
			defaultConfigPath := filepath.Join(cfg.DataDir, ConfigFileName)
			if err := createDefaultConfigFile(defaultConfigPath, cfg); err != nil {
				return nil, "", fmt.Errorf("failed to create default config file: %w", err)
			}
			configPath = defaultConfigPath

			fmt.Fprintf(os.Stderr, "INFO: Created default configuration file at %s\n", defaultConfigPath)
		}
	}
	cfg.loadConfigPath = configPath

	// Only use viper.Unmarshal if no config file was auto-loaded
	// When config file is auto-loaded, CLI flags are handled in main.go
	if !configFileAutoLoaded {
		// Override with viper (CLI flags and env vars)
		if err := viper.Unmarshal(cfg); err != nil {
			return nil, "", fmt.Errorf("failed to unmarshal config: %w", err)
		}
	}

	// Set data directory if not specified
	if cfg.DataDir == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return nil, "", fmt.Errorf("failed to get user home directory: %w", err)
		}
		cfg.DataDir = filepath.Join(homeDir, DefaultDataDir)
	}

	// Expand secret/env refs in DataDir before creating it
	expandDataDir(cfg, configPath)
	emitSecretFileDirsWarnings(cfg)
	// server_edition.oauth.client_id/client_secret are deliberately NOT
	// expanded here — see the matching comment in LoadFromFile (cross-review
	// round 6, chunk 3 P2).

	// Create data directory if it doesn't exist.
	// Skip if the path still contains unresolved ${...} refs (e.g., missing env var) —
	// these are invalid path characters on Windows and the directory can't be created anyway.
	if !strings.Contains(cfg.DataDir, "${") {
		if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
			return nil, "", fmt.Errorf("failed to create data directory %s: %w", cfg.DataDir, err)
		}
	}

	// Parse upstream servers from CLI
	upstreamList := viper.GetStringSlice("upstream")
	for _, upstream := range upstreamList {
		if err := parseUpstreamServer(upstream, cfg); err != nil {
			return nil, "", fmt.Errorf("failed to parse upstream server %s: %w", upstream, err)
		}
	}

	// Apply environment variable overrides for TLS configuration
	applyTLSEnvOverrides(cfg)

	// Same migration as LoadFromFile: normalize-and-warn, never fail the load.
	warnNormalizedTrustModes(cfg)
	warnNormalizedForwardHeaders(cfg)
	warnNormalizedOAuthEndpointOverrides(cfg)

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		return nil, "", fmt.Errorf("invalid configuration: %w", err)
	}

	// Initialize registries from config
	initializeRegistries(cfg)

	return cfg, configPath, nil
}

// setupViper configures viper with environment variable handling
func setupViper() {
	viper.SetEnvPrefix("MCPP")
	viper.AutomaticEnv()

	// Replace - with _ for environment variables
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))

	// Set defaults
	viper.SetDefault("listen", "127.0.0.1:8080")
	viper.SetDefault("top-k", 5)
	viper.SetDefault("tools-limit", 15)
	viper.SetDefault("config", "")

	// Security defaults
	viper.SetDefault("read-only-mode", false)
	viper.SetDefault("disable-management", false)
	viper.SetDefault("allow-server-add", true)
	viper.SetDefault("allow-server-remove", true)
	viper.SetDefault("enable-prompts", true)
	viper.SetDefault("aggregate-upstream-prompts", false)
	viper.SetDefault("check-server-repo", true)

	// TLS defaults
	viper.SetDefault("tls.enabled", false)
	viper.SetDefault("tls.require_client_cert", false)
	viper.SetDefault("tls.hsts", true)
}

// findAndLoadConfigFile tries to find config file in common locations
func findAndLoadConfigFile(cfg *Config) (found bool, path string, err error) {
	// Common config file locations
	locations := []string{
		ConfigFileName,
		filepath.Join(".", ConfigFileName),
	}

	// Add home directory location
	if homeDir, err := os.UserHomeDir(); err == nil {
		locations = append(locations, filepath.Join(homeDir, DefaultDataDir, ConfigFileName))
	}

	for _, location := range locations {
		if _, err := os.Stat(location); err == nil {
			return true, location, loadConfigFile(location, cfg)
		}
	}
	return false, "", nil
}

// loadConfigFile loads configuration from a JSON file
func loadConfigFile(path string, cfg *Config) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}
	return loadConfigBytes(data, cfg)
}

// loadConfigBytes decodes config file contents over cfg. The file may use
// JSONC (comments, trailing commas), like VS Code's settings.json.
func loadConfigBytes(data []byte, cfg *Config) error {
	// Comments and trailing commas become spaces, so offsets in a JSON error
	// still point at the right place. Text hujson cannot parse is left to
	// encoding/json, whose error the user gets.
	// Standardize rewrites its input in place, so it gets a copy.
	if std, err := hujson.Standardize(bytes.Clone(data)); err == nil {
		data = std
	}

	// Empty file (including /dev/null) is treated as no configuration
	// This allows --config=/dev/null to work as "use defaults only"
	if len(data) == 0 {
		return nil
	}

	// Spec 107 FR-032/FR-035: the server build drops the removed
	// server-edition keys / auth_broker modes from the RAW document before the
	// typed decode and records one LoadDiagnostic each (the loader has no
	// logger; LogLoadDiagnostics emits them once one exists). The personal
	// build returns the bytes untouched and records nothing (opaque carriers).
	data, diagnostics, err := normalizeLoadedDocument(data)
	if err != nil {
		return err
	}
	// Spec 101 US3 B1: a malformed security.tpa_refresh_interval must not
	// fail the boot; drop it, turn the fetch leg off, record a value-free
	// diagnostic. Only this key is touched.
	var refreshDiags []LoadDiagnostic
	data, refreshDiags = normalizeTPARefreshInterval(data)
	diagnostics = append(diagnostics, refreshDiags...)
	cfg.loadDiagnostics = diagnostics

	// First check if api_key is present in the JSON to distinguish between
	// "not set" vs "explicitly set to empty". Decoded with UseNumber: the
	// legacy "teams" alias below is re-marshaled FROM this map into the
	// server-edition block, and in the personal build that block is an opaque
	// carrier whose numbers must keep their decimal text (Spec 107 FR-040) —
	// a float64 detour would round 2^53+1 or a long decimal before the
	// carrier ever saw it. Only key presence is read from the map otherwise.
	var rawConfig map[string]interface{}
	rawDec := json.NewDecoder(bytes.NewReader(data))
	rawDec.UseNumber()
	if err := rawDec.Decode(&rawConfig); err != nil {
		return fmt.Errorf("failed to parse config file for api_key detection: %w", err)
	}

	// Check if api_key is explicitly set in the config file
	if _, exists := rawConfig["api_key"]; exists {
		cfg.apiKeyExplicitlySet = true
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		return fmt.Errorf("failed to parse config file: %w", err)
	}

	// Back-compat (MCP-1086): the server-edition block was renamed from the
	// legacy "teams" key to "server_edition". An existing config that still uses
	// "teams" is normalized onto ServerEdition on read. The new key always wins;
	// only fall back to the legacy key when "server_edition" is absent. This
	// compiles in both editions because ServerEditionConfig is a raw-JSON
	// carrier in the personal build (it stores the block verbatim there).
	if _, hasNew := rawConfig["server_edition"]; !hasNew {
		if legacy, hasLegacy := rawConfig["teams"]; hasLegacy {
			if raw, err := json.Marshal(legacy); err == nil {
				var se ServerEditionConfig
				if err := json.Unmarshal(raw, &se); err == nil {
					cfg.ServerEdition = &se
				}
			}
		}
	}

	// Set created time if not specified
	for _, server := range cfg.Servers {
		if server.Created.IsZero() {
			// Use a consistent time function if `now()` is not defined in this package
			server.Created = time.Now()
		}
	}

	return nil
}

// parseUpstreamServer parses upstream server specification from CLI
func parseUpstreamServer(upstream string, cfg *Config) error {
	parts := strings.SplitN(upstream, "=", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid format, expected name=url")
	}

	name := strings.TrimSpace(parts[0])
	url := strings.TrimSpace(parts[1])

	if name == "" || url == "" {
		return fmt.Errorf("both name and url must be non-empty")
	}

	serverConfig := &ServerConfig{
		Name:    name,
		URL:     url,
		Enabled: true,
		Created: now(),
	}

	cfg.Servers = append(cfg.Servers, serverConfig)

	return nil
}

// skipWriteSync drops the fsync from atomicWriteFileMode. Only tests set it,
// through DisableWriteSyncForTesting; production writes always sync.
var skipWriteSync atomic.Bool

// DisableWriteSyncForTesting makes config file writes skip the fsync before
// the atomic rename for the rest of the process. The written bytes are still
// visible to every reader in the process; only crash durability is lost, which
// no unit test exercises. Call it from TestMain in packages whose tests write
// configs heavily: FlushFileBuffers on the Windows CI runner costs tens of
// milliseconds per write and dominated internal/runtime's test time. Never
// call it from production code.
func DisableWriteSyncForTesting() { skipWriteSync.Store(true) }

// atomicWriteFileMode writes data to path atomically using temp file + rename pattern.
// This prevents race conditions where readers might see partially written files.
//
// The atomic write pattern:
// 1. Write to temporary file with random suffix
// 2. Sync to disk (fsync)
// 3. Atomic rename over target file
//
// This ensures readers always see either the old complete file or new complete file,
// never a partially written file.
//
// Note: On POSIX systems (Linux, macOS), rename() is guaranteed to be atomic.
// On Windows, rename atomicity is not guaranteed when target exists, but this
// approach is still much safer than truncate+write (reduces race window from
// ~50ms to <1ms).
//
// With exactMode the temp file is chmod-ed to perm before the rename, so the
// result carries perm itself and not perm filtered by the process umask
// (which OpenFile applies).
//
// sameGroupAs (may be nil) is the file being replaced when perm grants its
// group access: if the new inode would land in a different group, the write
// falls back to 0600 rather than open the file to a group nobody chose.
func atomicWriteFileMode(path string, data []byte, perm os.FileMode, exactMode bool, sameGroupAs os.FileInfo) error {
	// Generate random suffix for temp file
	randBytes := make([]byte, 8)
	if _, err := rand.Read(randBytes); err != nil {
		return fmt.Errorf("failed to generate random suffix: %w", err)
	}
	suffix := hex.EncodeToString(randBytes)

	// A config file kept in a dotfiles repository is often a symlink into it:
	// replace the file it points to, not the link, when every link on the way
	// is ours (see followOwnedSymlinks).
	path = followOwnedSymlinks(path)

	// Create temp file in same directory (required for atomic rename)
	dir := filepath.Dir(path)
	tmpPath := filepath.Join(dir, filepath.Base(path)+".tmp."+suffix)

	// Write to temp file
	// With exactMode the final mode is applied by Chmod below, after the group
	// check, so nothing beyond the owner can open the file before then.
	createPerm := perm
	if exactMode {
		createPerm = perm & 0o600
	}
	tmpFile, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, createPerm)
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}

	// Clean up temp file on error
	defer func() {
		if tmpFile != nil {
			tmpFile.Close()
			os.Remove(tmpPath)
		}
	}()

	if saveConfigTempHook != nil {
		saveConfigTempHook(tmpPath)
	}

	// Write data
	if _, err := tmpFile.Write(data); err != nil {
		return fmt.Errorf("failed to write temp file: %w", err)
	}

	if exactMode {
		if sameGroupAs != nil && !sameFileGroup(tmpFile, sameGroupAs) {
			perm = 0o600
		}
		if err := tmpFile.Chmod(perm); err != nil {
			return fmt.Errorf("failed to set temp file mode: %w", err)
		}
	}

	// Fsync to ensure data is on disk
	if !skipWriteSync.Load() {
		if err := tmpFile.Sync(); err != nil {
			return fmt.Errorf("failed to sync temp file: %w", err)
		}
	}

	// Close temp file
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp file: %w", err)
	}
	tmpFile = nil // Prevent deferred cleanup

	// The inode being replaced stays readable through any hardlink made to it
	// earlier; upstream ${file:} reads refuse it from now on (#1721).
	noteSupersededConfig(path)

	// Atomic rename (POSIX guarantees atomicity, Windows is best-effort)
	if err := renameReplacing(tmpPath, path); err != nil {
		os.Remove(tmpPath) // Clean up on rename failure
		return fmt.Errorf("failed to rename temp file: %w", err)
	}

	return nil
}

// SaveConfig saves configuration to file
func SaveConfig(cfg *Config, path string) error {
	return SaveConfigWithEdits(cfg, nil, path)
}

// SaveConfigWithEdits is SaveConfig for the save that persists an API edit:
// the overridden fields that moved between mergeBase (the config the edit was
// merged onto) and cfg are the caller's edits and are written as they are;
// every other overridden field is written back from the file as in
// SaveConfig. See PersistableConfigWithEdits.
//
// Never persists a process-only override (serve flag, MCPPROXY_* env, env
// API key): the file's value is written back for every field still carrying
// one (see process_overrides.go). That makes every save a read-modify-write
// of the file, so in-process savers — the runtime, telemetry, serve's own
// saves — are serialised: a save always reads the file the previous save
// wrote, and an API edit can never be reverted by a concurrent save that had
// read the file before it landed. (A stale config saved whole still
// overwrites unrelated fields with what it holds — the residual window
// telemetry.persistConfig documents — but a field it merely carries from an
// override is restored from the file, never from that stale copy.)
func SaveConfigWithEdits(cfg, mergeBase *Config, path string) error {
	return saveConfig(cfg, mergeBase, path, nil)
}

// SaveConfigWithServerRenames keeps comments attached to renamed server entries.
func SaveConfigWithServerRenames(cfg, mergeBase *Config, path string, renames map[string]string) error {
	return saveConfig(cfg, mergeBase, path, renames)
}

func saveConfig(cfg, mergeBase *Config, path string, renames map[string]string) error {
	if err := cfg.validateToolArgumentErrorModes(); err != nil {
		return err
	}
	saveConfigMu.Lock()
	defer saveConfigMu.Unlock()
	persisted, err := persistableConfigWithEdits(cfg, mergeBase, path)
	if err != nil {
		return err
	}
	if saveConfigTestHook != nil {
		saveConfigTestHook()
	}
	return writeConfigFile(persisted, path, renames)
}

// saveConfigMu serialises the read-base-then-write of every in-process save.
// Leaf-level: nothing under it takes another lock except the override
// registry's RWMutex (a leaf itself).
var saveConfigMu sync.Mutex

// saveConfigTestHook, when set, runs between a save's base read and its write
// (under saveConfigMu). Tests only.
var saveConfigTestHook func()

// saveConfigTempHook, when set by a test, sees each temp file path right after
// it is created.
var saveConfigTempHook func(tmpPath string)

// RestoreConfigFileBytes writes raw bytes back to the config file atomically
// with exactly the given permission bits (the process umask does not apply,
// and 0000 is a mode like any other), under the same lock as every in-process
// save (Spec 116 commit compensation: the pre-commit file is restored byte for
// byte and mode, never rebuilt from memory).
func RestoreConfigFileBytes(path string, data []byte, perm os.FileMode) error {
	saveConfigMu.Lock()
	defer saveConfigMu.Unlock()
	if err := atomicWriteFileMode(path, data, perm.Perm(), true, nil); err != nil {
		return fmt.Errorf("failed to restore config file: %w", err)
	}
	return nil
}

// writeConfigFile writes cfg exactly as given (see configFileBytes), atomically.
func writeConfigFile(cfg *Config, path string, renames map[string]string) error {
	data, current, err := configFileBytes(cfg, path, renames)
	if err != nil {
		return err
	}

	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	perm, keepGroupOf := configFileSaveMode(path)
	// A save that changes nothing leaves the file (and its mtime) alone,
	// unless its mode still needs tightening.
	// (Windows maps no mode beyond read-only, so there is none to tighten.)
	if info, err := os.Stat(path); err == nil && (runtime.GOOS == "windows" || info.Mode().Perm() == perm) && bytes.Equal(data, current) {
		return nil
	}

	// Atomic write with fsync to prevent race conditions
	// This ensures core never reads partially written config files
	if err := atomicWriteFileMode(path, data, perm, keepGroupOf != nil, keepGroupOf); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}

// configFileBytes is what a save of cfg writes to path, and what path holds
// now: the file with only the changed settings patched in (see
// renderConfigFile). When the file cannot be patched, or the patched file
// would not load back to cfg, the file is rewritten from scratch (still only
// non-default settings) after a copy of it is kept in <path>.rewritten.bak.
func configFileBytes(cfg *Config, path string, renames map[string]string) (data, current []byte, err error) {
	full, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal config: %w", err)
	}
	current, err = os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return full, nil, nil
	}
	if patched, err := renderConfigFile(current, full, renames); err == nil && FileHoldsConfig(patched, full) {
		return patched, current, nil
	}
	if len(bytes.TrimSpace(current)) > 0 {
		backup := path + ".rewritten.bak" // not .bak: deprecated.go keeps its own backup there
		if err := atomicWriteFileMode(backup, current, 0o600, true, nil); err != nil {
			return nil, nil, fmt.Errorf("failed to back up config file before rewriting it: %w", err)
		}
		emitLoadWarningVisible("the config file could not be edited in place (for example, it repeats a key), so it was rewritten without its comments; the old file is kept", "backup", backup)
	}
	if fresh, err := renderConfigFile(nil, full, nil); err == nil && FileHoldsConfig(fresh, full) {
		return fresh, current, nil
	}
	return full, current, nil
}

// configFileSaveMode is the mode a config save writes: 0600, except that a
// file which already grants its group read and nothing else beyond the owner
// (0640) keeps that. The deb/rpm package ships /etc/mcpproxy/mcp_config.json
// as 0640 root:mcpproxy so the mcpproxy group can run `mcpproxy --system`; a
// 0600 rewrite (the service persisting its generated API key, or a save under
// sudo) would lock the group out or leave a root-owned file the service cannot
// read (GH discussion #1678). keepGroupOf is the existing file when 0640 is
// kept, so the write can check the replacement lands in the same group.
func configFileSaveMode(path string) (perm os.FileMode, keepGroupOf os.FileInfo) {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0o040 {
		return 0o640, info
	}
	return 0o600, nil
}

// SaveConfigToDataDir saves configuration to the data directory
func SaveConfigToDataDir(cfg *Config) error {
	if cfg.DataDir == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("failed to get user home directory: %w", err)
		}
		cfg.DataDir = filepath.Join(homeDir, DefaultDataDir)
	}

	configPath := filepath.Join(cfg.DataDir, ConfigFileName)
	return SaveConfig(cfg, configPath)
}

// Environment variables that name the data directory. EnvDataDir is the
// documented spelling and, like --data-dir, also decides where `serve` looks
// for mcp_config.json (see cmd/mcpproxy loadConfig). EnvDataDirLegacy keeps its
// historical meaning: it relocates the data directory only.
const (
	EnvDataDir       = "MCPPROXY_DATA_DIR"
	EnvDataDirLegacy = "MCPPROXY_DATA"
)

// DataDirFromEnv returns the directory named by MCPPROXY_DATA_DIR, or "" when
// it is unset or blank. It does not consult the legacy MCPPROXY_DATA.
func DataDirFromEnv() string {
	return strings.TrimSpace(os.Getenv(EnvDataDir))
}

// GetConfigPath returns the path to the configuration file in the data directory
func GetConfigPath(dataDir string) string {
	if dataDir == "" {
		homeDir, _ := os.UserHomeDir()
		dataDir = filepath.Join(homeDir, DefaultDataDir)
	}
	return filepath.Join(dataDir, ConfigFileName)
}

// LoadOrCreateConfig loads configuration from the data directory or creates a new one
func LoadOrCreateConfig(dataDir string) (*Config, error) {
	configPath := GetConfigPath(dataDir)

	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		// Config doesn't exist, create a new one
		cfg := DefaultConfig()
		cfg.DataDir = dataDir
		applyFirstRunDockerIsolation(cfg)
		if err := SaveConfig(cfg, configPath); err != nil {
			return nil, fmt.Errorf("failed to create initial config: %w", err)
		}
		return cfg, nil
	}

	return LoadFromFile(configPath)
}

// applyFirstRunDockerIsolation turns on DockerIsolation.Enabled for a freshly
// created config if (and only if) a Docker daemon is reachable at install
// time. Existing installs are unaffected — DefaultConfig() still returns
// Enabled=false so LoadFromFile's default-then-merge path preserves whatever
// the user has (or doesn't have) in their config file.
//
// Probing here keeps new users secure-by-default without breaking the ~75%
// of current users who don't have Docker: if `docker info` fails, we keep
// isolation off and the user can flip it on later via the Web UI toggle or
// by editing mcp_config.json.
func applyFirstRunDockerIsolation(cfg *Config) {
	if cfg == nil || cfg.DockerIsolation == nil {
		return
	}
	if !dockerDaemonProbe() {
		return
	}
	cfg.DockerIsolation.Enabled = true
}

// dockerDaemonProbe is the function used to detect Docker at first-run.
// Tests override it to return deterministic values without spawning a
// subprocess. Production code uses probeDockerDaemonAvailable.
var dockerDaemonProbe = probeDockerDaemonAvailable

// probeDockerDaemonAvailable runs `docker info` with a short timeout to check
// whether the host has a reachable Docker daemon. Returns false on any
// failure (binary missing, daemon down, permissions). Used only during
// initial config creation — not on every start.
func probeDockerDaemonAvailable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").Run() == nil
}

// CreateSampleConfig creates a sample configuration file
func CreateSampleConfig(path string) error {
	cfg := DefaultConfig()
	cfg.Servers = []*ServerConfig{
		{
			Name:    "example",
			URL:     "http://localhost:8000/mcp/",
			Enabled: true,
			Created: now(),
		},
		{
			Name:    "local-command",
			Command: "mcp-server-example",
			Args:    []string{"--config", "example.json"},
			Env:     map[string]string{"DEBUG": "true"},
			Enabled: true,
			Created: now(),
		},
	}

	return SaveConfig(cfg, path)
}

// EnsureConfigFile seeds a default configuration at an explicitly named path
// that does not exist yet, and reports whether it created one.
//
// It exists for the first run of an instance whose config path is named on the
// command line rather than discovered — the relocated tray instance of GH #936
// spawns its core with BOTH `--data-dir <root>` and `--config
// <root>/mcp_config.json`, and on a fresh root that file has never been
// written. LoadFromFile refuses a missing explicit path, so without this the
// core exited on the spot with "no such file or directory" and the instance
// could never come up.
//
// Why here and not inside LoadFromFile: LoadFromFile is also the HOT-RELOAD
// entry point (internal/runtime/lifecycle.go, internal/runtime/configsvc). A
// config file that disappears under a running proxy must fail the reload and
// leave the live config alone; creating a default there would replace every
// server the user has with nothing. Seeding is a startup decision, so it is
// made at startup, once.
//
// dataDir is the directory the caller will run out of (the `--data-dir` flag
// when one was given); the seeded file records it, exactly as the implicit path
// records its own. An empty dataDir leaves the field unset, so the loader's
// usual default applies.
func EnsureConfigFile(path, dataDir string) (created bool, err error) {
	if path == "" {
		return false, nil
	}
	if _, statErr := os.Stat(path); statErr == nil {
		return false, nil
	} else if !os.IsNotExist(statErr) {
		return false, fmt.Errorf("failed to inspect config file %s: %w", path, statErr)
	}

	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return false, fmt.Errorf("failed to create config directory %s: %w", dir, err)
		}
	}

	seed := &Config{DataDir: dataDir}
	if err := createDefaultConfigFile(path, seed); err != nil {
		return false, fmt.Errorf("failed to create default config file %s: %w", path, err)
	}
	// Same notice the implicit path prints, for the same reason: a typo in
	// --config would otherwise create a blank instance in silence.
	fmt.Fprintf(os.Stderr, "INFO: Created default configuration file at %s\n", path)
	return true, nil
}

// Helper function to get current time (useful for testing)
var now = time.Now

// createDefaultConfigFile creates a default configuration file with default settings
func createDefaultConfigFile(path string, cfg *Config) error {
	// Use the default config with empty servers list
	defaultCfg := DefaultConfig()
	defaultCfg.DataDir = cfg.DataDir
	defaultCfg.Servers = []*ServerConfig{} // Empty servers list
	applyFirstRunDockerIsolation(defaultCfg)

	return SaveConfig(defaultCfg, path)
}

// initializeRegistries initializes the registries package with config data
func initializeRegistries(cfg *Config) {
	// One-time migration (MCP-1049): drop former-default registries that were
	// trimmed from the shipped set so an existing config converges to the current
	// defaults instead of resurrecting them on every load. Idempotent and only
	// touches the known former-default id set, never user-added customs.
	PruneDeprecatedRegistries(cfg)

	// One-time migration (MCP-1072): map legacy provenance strings
	// ("official/trusted" / "custom/unverified") persisted by earlier builds onto
	// the current two-value vocabulary so existing installs don't break on read.
	normalizeRegistryProvenanceValues(cfg)

	// One-time migration (MCP-2930): map the deprecated per-server skip_quarantine
	// flag onto auto_approve_tool_changes so existing configs converge on the new
	// field. Runs on initial load and every hot-reload (LoadFromFile path).
	normalizeServerQuarantineFlags(cfg)

	// One-time migration: an environment.allowed_system_vars that is exactly
	// a list an earlier release shipped as its default was frozen into the
	// file by the save of that release; it gets the current default, so new
	// variables (PATHEXT, MISE_*) reach upstream commands. A list the user
	// changed is kept. Idempotent: the current default is never a former one.
	migrateFormerDefaultEnvVars(cfg)

	// One-time migration (Spec 077 US3): fold the deprecated top-level
	// scanner_fetch_package_source / scanner_disable_no_new_privileges keys into
	// the unified security.deep_scan block, and drop the removed
	// auto_scan_quarantined key. Existing configs load unchanged.
	migrateDeepScanConfig(cfg)

	// This function will be implemented to avoid circular imports
	// For now, we'll create a callback mechanism
	if registriesInitCallback != nil {
		registriesInitCallback(cfg)
	}
}

// registriesInitCallback is set by main.go to avoid circular import
var registriesInitCallback func(*Config)

// SetRegistriesInitCallback sets the callback function for registries initialization
func SetRegistriesInitCallback(callback func(*Config)) {
	registriesInitCallback = callback
}

// expandDataDir expands secret/env refs in cfg.DataDir in place.
// Failures are logged to stderr and the original value is kept. The returned
// function puts back the expansion recorded before this call.
func expandDataDir(cfg *Config, configPath string) (restore func()) {
	restore = func() {}
	if cfg.DataDir == "" {
		return restore
	}
	_ = configPath
	resolver := BuildSecretResolverForDataDirExpand(cfg)
	resolved, err := resolver.ExpandSecretRefs(context.Background(), cfg.DataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "WARN: Failed to resolve secret ref in data_dir, using original value: reference=%s err=%v\n", cfg.DataDir, err)
		return restore
	}
	if resolved != cfg.DataDir {
		// The file keeps the reference; only this process runs with the path.
		restore = rememberOverride(FieldDataDir.Name, OverrideSourceExpanded)
		OverrideForProcess(cfg, FieldDataDir, OverrideSourceExpanded, resolved)
	}
	return restore
}

// ApplyEnvOverrides applies the MCPPROXY_* environment overlay (listen, TLS,
// data dir, trusted hosts...) that Load applies, for callers that build a
// config from DefaultConfig without reading a file.
func ApplyEnvOverrides(cfg *Config) { applyTLSEnvOverrides(cfg) }

// applyTLSEnvOverrides applies the MCPPROXY_* environment overrides. Each one
// goes through OverrideForProcess so no save path persists it (see
// process_overrides.go); the env-sourced set is rebuilt from scratch on every
// load so a reload reflects the variables set now.
func applyTLSEnvOverrides(cfg *Config) {
	b := &envOverrideBatch{}
	defer b.commit()

	// Ensure TLS config is initialized
	if cfg.TLS == nil {
		cfg.TLS = &TLSConfig{
			Enabled:           true,
			RequireClientCert: false,
			CertsDir:          "",
			HSTS:              true,
		}
	}

	// Override listen address from environment
	value := os.Getenv("MCPPROXY_LISTEN")
	envOverride(b, cfg, FieldListen, value != "", value)

	// Override TLS enabled from environment
	value = os.Getenv("MCPPROXY_TLS_ENABLED")
	envOverride(b, cfg, FieldTLSEnabled, value != "", value == trueValue || value == "1")

	// Override TLS client cert requirement from environment
	value = os.Getenv("MCPPROXY_TLS_REQUIRE_CLIENT_CERT")
	envOverride(b, cfg, FieldTLSRequireClientCert, value != "", value == trueValue || value == "1")

	// Override TLS certificates directory from environment
	value = os.Getenv("MCPPROXY_CERTS_DIR")
	envOverride(b, cfg, FieldTLSCertsDir, value != "", value)

	// Extra names for the generated server certificate: comma-separated DNS
	// names and IP addresses. An empty variable leaves the file value; entries
	// are validated like file values (Validate runs after the overrides).
	var sans []string
	value = os.Getenv("MCPPROXY_TLS_EXTRA_SANS")
	for _, e := range strings.Split(value, ",") {
		if e = strings.TrimSpace(e); e != "" {
			sans = append(sans, e)
		}
	}
	envOverride(b, cfg, FieldTLSExtraSANs, len(sans) > 0, sans)

	// Operator-provided server certificate and key (absolute paths).
	value = os.Getenv("MCPPROXY_TLS_CERT_FILE")
	envOverride(b, cfg, FieldTLSCertFile, value != "", value)
	value = os.Getenv("MCPPROXY_TLS_KEY_FILE")
	envOverride(b, cfg, FieldTLSKeyFile, value != "", value)

	// Override data directory from environment. MCPPROXY_DATA_DIR is the
	// documented name; MCPPROXY_DATA is kept for backward compatibility and
	// loses when both are set.
	// DataDirFromEnv trims the value, so a whitespace-only MCPPROXY_DATA_DIR
	// neither relocates the data dir to "   " nor shadows the legacy variable.
	value = DataDirFromEnv()
	if value == "" {
		value = strings.TrimSpace(os.Getenv(EnvDataDirLegacy))
	}
	envOverride(b, cfg, FieldDataDir, value != "", value)

	// Spec 112 FR-003: MCPPROXY_FORWARD_CLIENT_HEADERS=false|0|off disables
	// client header forwarding for this process. Only the disabling vocabulary
	// overrides; anything else leaves the file value (fail-open on typos would
	// silently enable, so an unrecognized value is ignored, not applied).
	var fwd *bool
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvForwardClientHeaders))) {
	case falseValue, "0", "off":
		off := false
		fwd = &off
	}
	envOverride(b, cfg, FieldForwardClientHeaders, fwd != nil, fwd)

	// Spec 132: MCPPROXY_MCP_OAUTH_ENABLED switches browser login on or off for
	// this process. Only the documented vocabulary overrides; a typo leaves the
	// file value.
	var mcpOAuth *bool
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvMCPOAuthEnabled))) {
	case trueValue, "1":
		on := true
		mcpOAuth = &on
	case falseValue, "0":
		off := false
		mcpOAuth = &off
	}
	envOverride(b, cfg, FieldMCPOAuthEnabled, mcpOAuth != nil, derefBool(mcpOAuth))

	// Spec 128: MCPPROXY_AGENT_SERVER_OUTCOMES, same vocabulary.
	var outcomes *bool
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvAgentServerOutcomes))) {
	case trueValue, "1":
		on := true
		outcomes = &on
	case falseValue, "0":
		off := false
		outcomes = &off
	}
	envOverride(b, cfg, FieldAgentServerOutcomes, outcomes != nil, outcomes)

	// Issue #2253: MCPPROXY_OAUTH_CALLBACK_BASE_URL sets the default upstream
	// OAuth callback origin for this process (validated with the config).
	value = os.Getenv(EnvOAuthCallbackBaseURL)
	envOverride(b, cfg, FieldOAuthCallbackBaseURL, value != "", value)

	// Spec 145: MCPPROXY_REMOTE_OAUTH_ENABLED (true|1 / false|0) and
	// MCPPROXY_REMOTE_OAUTH_PUBLIC_ORIGIN, process-only like every override.
	var remoteOn *bool
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvRemoteOAuthEnabled))) {
	case trueValue, "1":
		on := true
		remoteOn = &on
	case falseValue, "0":
		off := false
		remoteOn = &off
	}
	envOverride(b, cfg, FieldRemoteOAuthEnabled, remoteOn != nil, derefBool(remoteOn))
	value = os.Getenv(EnvRemoteOAuthPublicOrigin)
	envOverride(b, cfg, FieldRemoteOAuthPublicOrigin, value != "", value)

	// Override trusted hosts for reverse-proxy deployments (GH #898).
	// Comma-separated list of Host header values accepted on loopback listeners.
	var hosts []string
	value = os.Getenv("MCPPROXY_TRUSTED_HOSTS")
	for _, h := range strings.Split(value, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	envOverride(b, cfg, FieldTrustedHosts, value != "", hosts)

	// Override trusted proxies (Spec 107 FR-027). Comma-separated CIDRs or
	// IPs; an empty variable leaves the file value. Entries are validated by
	// validateTrustedProxies exactly like file values (LoadFromFile validates
	// after the overrides run).
	if value := os.Getenv("MCPPROXY_TRUSTED_PROXIES"); strings.TrimSpace(value) != "" {
		cfg.TrustedProxies = parseTrustedProxiesEnv(value)
	}

	// Spec 107 FR-025: MCPPROXY_PUBLIC_URL, the one nested server_edition.*
	// key with an env alias. Build-tagged: a no-op on the personal build.
	applyServerEditionEnvOverrides(cfg)

	// Override trusted proxies (Spec 107 FR-027). Comma-separated CIDRs or
	// IPs; an empty variable leaves the file value. Entries are validated by
	// validateTrustedProxies exactly like file values (LoadFromFile validates
	// after the overrides run).
	if value := os.Getenv("MCPPROXY_TRUSTED_PROXIES"); strings.TrimSpace(value) != "" {
		cfg.TrustedProxies = parseTrustedProxiesEnv(value)
	}

	// Spec 107 FR-025: MCPPROXY_PUBLIC_URL, the one nested server_edition.*
	// key with an env alias. Build-tagged: a no-op on the personal build.
	applyServerEditionEnvOverrides(cfg)

	// Spec 107 FR-019: audit_log env overrides. An explicit env value wins
	// over the file value and materializes the block so a config with no
	// `audit_log` key can still be steered from the environment.
	if value, ok := os.LookupEnv("MCPPROXY_AUDIT_LOG_ENABLED"); ok {
		if cfg.AuditLog == nil {
			cfg.AuditLog = &AuditLogConfig{}
		}
		enabled := value == trueValue || value == "1"
		cfg.AuditLog.Enabled = &enabled
	}
	if value := os.Getenv("MCPPROXY_AUDIT_LOG_PATH"); value != "" {
		if cfg.AuditLog == nil {
			cfg.AuditLog = &AuditLogConfig{}
		}
		cfg.AuditLog.Path = value
	}
	if value, ok := os.LookupEnv("MCPPROXY_AUDIT_LOG_STDOUT"); ok {
		if cfg.AuditLog == nil {
			cfg.AuditLog = &AuditLogConfig{}
		}
		stdout := value == trueValue || value == "1"
		cfg.AuditLog.Stdout = &stdout
	}

	// Override the offline TPA signature-bundle path from environment
	// (spec 086 FR-019). Explicit MCPPROXY_* alias per the loader convention;
	// the env value wins over the file value, and materializes the security
	// block so a config with no `security` key can still point at a corpus.
	value = os.Getenv(EnvTPABundlePath)
	envOverride(b, cfg, FieldTPABundlePath, value != "", value)

	// Override the automatic informational baseline-scan kill switch from
	// environment. Materializes the security block so an install with no
	// `security` key can still be opted out (or explicitly back in).
	// IsAutoBaselineScanEnabled re-reads the same variable, so the env value
	// also wins on paths that never pass through the loader.
	// Only the documented vocabulary overrides. An unrecognized value (typo,
	// "yes", "maybe") must be IGNORED, matching IsAutoBaselineScanEnabled — a
	// bare `value != ""` check would have materialized `false` here and silently
	// turned automatic scanning off for a config that had explicitly enabled it,
	// because the accessor then reads the overwritten field rather than the env.
	var autoScan *bool
	switch os.Getenv(EnvAutoBaselineScan) {
	case trueValue, "1":
		enabled := true
		autoScan = &enabled
	case falseValue, "0":
		enabled := false
		autoScan = &enabled
	}
	envOverride(b, cfg, FieldAutoBaselineScan, autoScan != nil, autoScan)

	// Same shape for the finer per-change rescan switch; the vocabulary matches
	// IsAutoRescanOnChangeEnabled so a typo never materializes a value.
	var autoRescan *bool
	switch os.Getenv(EnvAutoRescanOnChange) {
	case trueValue, "1":
		enabled := true
		autoRescan = &enabled
	case falseValue, "0":
		enabled := false
		autoRescan = &enabled
	}
	envOverride(b, cfg, FieldAutoRescanOnChange, autoRescan != nil, autoRescan)

	// Override retrieve_tools serialization mode from environment (Spec 085).
	// Explicit MCPPROXY_* alias per the established loader convention; the
	// value is validated by cfg.Validate() right after these overrides apply.
	value = os.Getenv("MCPPROXY_TOOL_RESPONSE_MODE")
	envOverride(b, cfg, FieldToolResponseMode, value != "", value)

	// Override DIRECT-surface serialization mode from environment (Spec 102).
	// A separate variable from MCPPROXY_TOOL_RESPONSE_MODE above, matching the
	// separate config axis: that one governs retrieve_tools, this one governs
	// the direct enumeration surface. Setting one must never move the other.
	value = os.Getenv("MCPPROXY_DIRECT_TOOL_RESPONSE_MODE")
	envOverride(b, cfg, FieldDirectToolResponseMode, value != "", value)

	// Override the auto-routing token budget from environment (Spec 104). A
	// malformed value becomes an invalid number rather than being ignored, so
	// cfg.Validate() refuses it by name like a malformed file value.
	if value = os.Getenv("MCPPROXY_CONTEXT_BUDGET_TOKENS"); value != "" {
		budget, err := strconv.Atoi(value)
		if err != nil {
			budget = -1
		}
		envOverride(b, cfg, FieldContextBudgetTokens, true, &budget)
	} else {
		envOverride(b, cfg, FieldContextBudgetTokens, false, nil)
	}

	// Override the GLOBAL aggregate concurrency limiter from environment
	// (spec 093 FR-022, GH #955). Only this scope has an env scheme: the
	// per-server default set and per-server overrides are file/API-configured.
	// An explicit 0 is meaningful (it disables the limiter), so the value is
	// materialized as a pointer; malformed values are warned about and ignored
	// so a typo cannot silently reshape the proxy's admission behavior.
	maxReqSet, maxReq := envNonNegativeInt("MCPPROXY_MAX_CONCURRENT_REQUESTS", "want a non-negative integer")
	envOverride(b, cfg, FieldMaxConcurrentRequests, maxReqSet, maxReq)
	queueSizeSet, queueSize := envNonNegativeInt("MCPPROXY_QUEUE_SIZE", "want a non-negative integer")
	envOverride(b, cfg, FieldQueueSize, queueSizeSet, queueSize)
	queueTimeoutSet, queueTimeout := envNonNegativeDuration("MCPPROXY_QUEUE_TIMEOUT", "want a duration such as \"30s\"")
	envOverride(b, cfg, FieldQueueTimeout, queueTimeoutSet, queueTimeout)

	// Override the HTTP server's request deadlines from environment (GH #965)
	// — the escape hatch for operators who cannot edit the config file. An
	// explicit "0s" is meaningful (it disables the deadline — except idle,
	// where net/http falls back to the read timeout; see
	// ResolveHTTPIdleTimeout), so the value is materialized as a pointer;
	// malformed values are warned about and ignored so a typo cannot silently
	// reintroduce a response-truncating deadline.
	readTimeoutSet, readTimeout := envNonNegativeDuration("MCPPROXY_HTTP_READ_TIMEOUT", "want a duration such as \"120s\", or \"0s\" to disable")
	envOverride(b, cfg, FieldHTTPReadTimeout, readTimeoutSet, readTimeout)
	writeTimeoutSet, writeTimeout := envNonNegativeDuration("MCPPROXY_HTTP_WRITE_TIMEOUT", "want a duration such as \"300s\", or \"0s\" to disable")
	envOverride(b, cfg, FieldHTTPWriteTimeout, writeTimeoutSet, writeTimeout)
	idleTimeoutSet, idleTimeout := envNonNegativeDuration("MCPPROXY_HTTP_IDLE_TIMEOUT", "want a duration such as \"180s\"; \"0s\" falls back to the read timeout")
	envOverride(b, cfg, FieldHTTPIdleTimeout, idleTimeoutSet, idleTimeout)
}

// envNonNegativeInt reads a non-negative integer env override; malformed
// values are warned about and ignored so a typo cannot silently reshape the
// proxy's behavior.
func envNonNegativeInt(name, want string) (bool, *int) {
	value := os.Getenv(name)
	if value == "" {
		return false, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		fmt.Fprintf(os.Stderr, "WARN: Ignoring invalid %s=%q (%s)\n", name, value, want)
		return false, nil
	}
	return true, &n
}

// envNonNegativeDuration reads a non-negative duration env override; malformed
// values are warned about and ignored.
func envNonNegativeDuration(name, want string) (bool, *Duration) {
	value := os.Getenv(name)
	if value == "" {
		return false, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		fmt.Fprintf(os.Stderr, "WARN: Ignoring invalid %s=%q (%s)\n", name, value, want)
		return false, nil
	}
	dur := Duration(d)
	return true, &dur
}

func derefBool(p *bool) bool { return p != nil && *p }

// emitSecretFileDirsWarnings emits the secret_file_dirs load warnings: roots
// that do not exist yet, roots that cannot serve as a directory, and the
// wildcard notice. Both loaders (LoadFromFile and LoadWithPath) call it, so a
// daemon started without --config warns too.
func emitSecretFileDirsWarnings(cfg *Config) {
	for _, root := range WarnMissingSecretFileDirRoots(cfg) {
		emitLoadWarning("secret_file_dirs root does not exist yet", "secret_file_dirs", root)
	}
	for _, root := range UnusableSecretFileDirRoots(cfg) {
		emitLoadWarning(MsgSecretFileDirsRootUnusable, "secret_file_dirs", root)
	}
	if cfg.SecretFileDirs != nil && SecretFileDirsWildcard([]string(*cfg.SecretFileDirs)) {
		emitLoadWarning("secret_file_dirs is wildcard compatibility mode", "secret_file_dirs", "*")
	}
}

// migrateFormerDefaultEnvVars replaces a former shipped default
// allowed_system_vars list with the current default
// (secureenv.IsFormerDefaultAllowedSystemVars).
func migrateFormerDefaultEnvVars(cfg *Config) {
	if cfg == nil || cfg.Environment == nil || !secureenv.IsFormerDefaultAllowedSystemVars(cfg.Environment.AllowedSystemVars) {
		return
	}
	cfg.Environment.AllowedSystemVars = secureenv.DefaultEnvConfig().AllowedSystemVars
}

// maxSymlinkHops bounds walkOwnedSymlinks (the usual OS limit is 40).
const maxSymlinkHops = 40

// followOwnedSymlinks resolves path through a chain of symlinks, hop by hop,
// and gives back the final target only when every link in the chain belongs to
// the process user. A link someone else planted anywhere on the chain, a loop
// or a dangling link returns path unchanged, so the write replaces the link
// itself instead of landing somewhere the owner did not choose. On Windows
// ownedByProcessUser is always true: creating a symlink there takes
// administrator rights, so the owner is not a signal.
func followOwnedSymlinks(path string) string {
	target, exists, owned, err := walkOwnedSymlinks(path)
	if err != nil || !exists || !owned {
		return path
	}
	return target
}

// OwnedSymlinkTarget is the file a write to path must land in: the end of a
// chain of links that all belong to the process user, under the ownership rule
// of followOwnedSymlinks. Unlike it, a dangling chain gives the missing target
// to create, and a chain that cannot be followed (a loop, or a target whose
// directory is missing) is an error, so the user's own link is never replaced
// (Spec 152 FR-001). A path that is no link, or a chain with a link of another
// user, gives path itself.
func OwnedSymlinkTarget(path string) (string, error) {
	target, exists, owned, err := walkOwnedSymlinks(path)
	switch {
	case !owned:
		return path, nil
	case err != nil:
		return "", err
	case !exists && target != path:
		if _, err := os.Stat(filepath.Dir(target)); err != nil {
			return "", fmt.Errorf("%s is a link to %s, whose directory cannot be used: %w", path, target, err)
		}
	}
	return target, nil
}

// walkOwnedSymlinks follows path hop by hop. exists is false when the last hop
// names a file that is not there; owned is false as soon as a link of another
// user is met.
func walkOwnedSymlinks(path string) (target string, exists, owned bool, err error) {
	cur := path
	for range maxSymlinkHops {
		info, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return cur, false, true, nil
		}
		if err != nil {
			return cur, false, true, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return cur, true, true, nil
		}
		if !ownedByProcessUser(info) {
			return path, true, false, nil
		}
		link, err := os.Readlink(cur)
		if err != nil {
			return cur, false, true, err
		}
		if cur, err = symlinkHop(cur, link); err != nil {
			return path, false, true, err
		}
	}
	return path, false, true, fmt.Errorf("%s: too many levels of symbolic links", path)
}

// SymlinkHops lists path and every file name its chain of links goes through,
// whoever owns them: the names a change of the file's content can show up
// under. A chain that cannot be followed further ends there.
func SymlinkHops(path string) []string {
	hops := []string{path}
	for cur := path; len(hops) <= maxSymlinkHops; {
		link, err := os.Readlink(cur)
		if err != nil {
			break
		}
		if cur, err = symlinkHop(cur, link); err != nil {
			break
		}
		hops = append(hops, cur)
	}
	return hops
}

// symlinkHop is the path the link at cur names. A ".." after a directory that
// is itself a link goes to the parent of the real directory, which the text of
// the path does not show, so a link with one has its directory resolved the
// way the OS does it. When that directory cannot be resolved there is no path to
// give: the cleaned text could name an unrelated file.
func symlinkHop(cur, link string) (string, error) {
	hop := link
	if !filepath.IsAbs(link) {
		hop = filepath.Dir(cur) + string(filepath.Separator) + link
	}
	if strings.Contains(link, "..") {
		dir, base := filepath.Split(hop)
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", fmt.Errorf("%s is a link to %s, whose directory cannot be used: %w", cur, link, err)
		}
		return filepath.Join(real, base), nil
	}
	return filepath.Clean(hop), nil
}
