package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// v0.74 and v0.75 wrote "enable_skills": false into the config file on every
// save, while skills were off by default. Now that skills are on by default,
// the first start of this version on such an install turns them on once and
// records that in config.db; after that an explicit false is the user's.

// skillsMigrationInstall is a data dir and config file. existing leaves the
// trace every core start writes (the Spec 080 shutdown marker), like an
// install whose core has run before.
func skillsMigrationInstall(t *testing.T, existing bool, doc string) (dataDir, cfgPath string) {
	t.Helper()
	dataDir = t.TempDir()
	cfgPath = filepath.Join(dataDir, "mcp_config.json")
	if existing {
		sm, err := storage.NewManager(dataDir, zap.NewNop().Sugar())
		require.NoError(t, err)
		_, err = telemetry.NewPreChurnStore().ArmShutdownMarker(sm.GetDB())
		require.NoError(t, err)
		require.NoError(t, sm.Close())
	}
	writeSkillsDoc(t, cfgPath, dataDir, doc)
	return dataDir, cfgPath
}

// offlineWrite writes to config.db the way an offline CLI command can, without
// a core start.
func offlineWrite(t *testing.T, dataDir string) {
	t.Helper()
	sm, err := storage.NewManager(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NoError(t, sm.SaveScanDefaultNoticeState(storage.ScanDefaultNoticeState{NoticedAt: time.Now().UTC()}))
	require.NoError(t, sm.Close())
}

// writeSkillsDoc writes a config file; skills is "", "true" or "false".
func writeSkillsDoc(t *testing.T, cfgPath, dataDir, skills string) {
	t.Helper()
	doc := map[string]any{"listen": "127.0.0.1:0", "data_dir": dataDir}
	switch skills {
	case "true":
		doc["enable_skills"] = true
	case "false":
		doc["enable_skills"] = false
	}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, raw, 0o600))
}

// startOnce starts and stops the core once; it returns the running value of
// enable_skills and the log.
func startOnce(t *testing.T, cfgPath string) (bool, *observer.ObservedLogs, []*storage.ActivityRecord) {
	t.Helper()
	cfg, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	core, logs := observer.New(zapcore.InfoLevel)
	rt, err := New(cfg, cfgPath, zap.New(core))
	require.NoError(t, err)
	on := rt.Config().EnableSkills
	rows, _, err := rt.storageManager.ListActivities(storage.ActivityFilter{Types: []string{string(storage.ActivityTypeConfigChange)}, Limit: 100})
	require.NoError(t, err)
	require.NoError(t, rt.Close())
	return on, logs, rows
}

func skillsOnDisk(t *testing.T, cfgPath string) (present, value bool) {
	t.Helper()
	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	v, ok := doc["enable_skills"]
	if !ok {
		return false, false
	}
	return true, v == true
}

func skillsMarker(t *testing.T, dataDir string) *storage.SkillsDefaultMigrationState {
	t.Helper()
	sm, err := storage.NewManager(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer sm.Close()
	state, err := sm.LoadSkillsDefaultMigrationState()
	require.NoError(t, err)
	return state
}

func migrationWarnings(logs *observer.ObservedLogs) int {
	n := 0
	for _, e := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
		if e.Message == skillsDefaultMigrationMessage {
			n++
		}
	}
	return n
}

func TestSkillsDefaultMigration_ExplicitFalseFromAnOlderVersionTurnsOnOnce(t *testing.T) {
	dataDir, cfgPath := skillsMigrationInstall(t, true, "false")

	on, logs, rows := startOnce(t, cfgPath)
	assert.True(t, on, "skills are on for this run")
	present, value := skillsOnDisk(t, cfgPath)
	assert.True(t, present && value, "the file now says enable_skills: true")
	state := skillsMarker(t, dataDir)
	require.NotNil(t, state, "the marker is set")
	assert.True(t, state.TurnedOn)
	assert.Equal(t, 1, migrationWarnings(logs), "one WARN line")
	found := false
	for _, r := range rows {
		if r.Metadata["action"] == skillsDefaultMigrationAction {
			found = true
			assert.Equal(t, storage.ActivitySourceInternal, r.Source)
		}
	}
	assert.True(t, found, "a config_change activity row records the change")

	// The user turns skills off again: that sticks.
	writeSkillsDoc(t, cfgPath, dataDir, "false")
	on, logs, _ = startOnce(t, cfgPath)
	assert.False(t, on, "a later explicit false is the user's choice")
	present, value = skillsOnDisk(t, cfgPath)
	assert.True(t, present && !value)
	assert.Zero(t, migrationWarnings(logs))
}

func TestSkillsDefaultMigration_OnOrOmittedOnlySetsTheMarker(t *testing.T) {
	for _, doc := range []string{"", "true"} {
		t.Run("enable_skills="+doc, func(t *testing.T) {
			dataDir, cfgPath := skillsMigrationInstall(t, true, doc)
			before, err := os.ReadFile(cfgPath)
			require.NoError(t, err)

			on, logs, _ := startOnce(t, cfgPath)
			assert.True(t, on)
			after, err := os.ReadFile(cfgPath)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "the file is not rewritten")
			state := skillsMarker(t, dataDir)
			require.NotNil(t, state)
			assert.False(t, state.TurnedOn)
			assert.Zero(t, migrationWarnings(logs))
		})
	}
}

func TestSkillsDefaultMigration_FreshInstallSetsTheMarkerAndFalseSticks(t *testing.T) {
	dataDir, cfgPath := skillsMigrationInstall(t, false, "")
	on, _, _ := startOnce(t, cfgPath)
	assert.True(t, on)
	require.NotNil(t, skillsMarker(t, dataDir), "the first start sets the marker")

	writeSkillsDoc(t, cfgPath, dataDir, "false")
	on, logs, _ := startOnce(t, cfgPath)
	assert.False(t, on, "turning skills off later sticks")
	assert.Zero(t, migrationWarnings(logs))

	// A fresh install whose very first config already says false keeps it.
	dataDir2, cfgPath2 := skillsMigrationInstall(t, false, "false")
	on, _, _ = startOnce(t, cfgPath2)
	assert.False(t, on, "a fresh install's own false is never flipped")
	require.NotNil(t, skillsMarker(t, dataDir2))

	// Also when an offline CLI command wrote to config.db before the first
	// start: only a core start counts as a previous run.
	dataDir3, cfgPath3 := skillsMigrationInstall(t, false, "false")
	offlineWrite(t, dataDir3)
	on, logs, _ = startOnce(t, cfgPath3)
	assert.False(t, on, "a new install's false is kept although config.db was not empty")
	assert.Zero(t, migrationWarnings(logs))
	require.NotNil(t, skillsMarker(t, dataDir3))
}

func TestSkillsDefaultMigration_SaveFailureSetsTheMarkerAndNeverRetries(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test cannot write to")
	}
	dataDir, _ := skillsMigrationInstall(t, true, "")
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "mcp_config.json")
	writeSkillsDoc(t, cfgPath, dataDir, "false")
	require.NoError(t, os.Chmod(cfgDir, 0o500)) // the atomic save cannot create its temp file
	t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o700) })

	on, logs, _ := startOnce(t, cfgPath)
	assert.True(t, on, "on for this run, from memory")
	present, value := skillsOnDisk(t, cfgPath)
	assert.True(t, present && !value, "the file still says false")
	assert.NotEmpty(t, logs.FilterLevelExact(zapcore.ErrorLevel).FilterMessageSnippet("will be off again on the next start").All(),
		"an ERROR says the file could not be updated")
	state := skillsMarker(t, dataDir)
	require.NotNil(t, state, "the marker is written once the migration was attempted")
	assert.False(t, state.TurnedOn, "the file was not changed")

	// The next start never retries: the false in the file is the operator's.
	on, logs, _ = startOnce(t, cfgPath)
	assert.False(t, on)
	assert.Zero(t, migrationWarnings(logs))
}

func TestSkillsDefaultMigration_ChangesOnlyTheOneKeyInTheFile(t *testing.T) {
	dataDir, cfgPath := skillsMigrationInstall(t, true, "")
	t.Setenv("MCPX_SKILLS_MIGRATION_DATADIR", dataDir)
	doc := `{
  "listen": "127.0.0.1:0",
  "data_dir": "${env:MCPX_SKILLS_MIGRATION_DATADIR}",
  "enable_skills": false,
  "tools_limit": 17
}`
	require.NoError(t, os.WriteFile(cfgPath, []byte(doc), 0o600))

	on, _, _ := startOnce(t, cfgPath)
	assert.True(t, on)
	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"data_dir": "${env:MCPX_SKILLS_MIGRATION_DATADIR}"`, "the reference is kept, not expanded")
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, map[string]any{
		"listen":        "127.0.0.1:0",
		"data_dir":      "${env:MCPX_SKILLS_MIGRATION_DATADIR}",
		"enable_skills": true,
		"tools_limit":   float64(17),
	}, got, "only enable_skills changed; no default was added to the file")
}

func TestSkillsDefaultMigration_LoadingTheConfigAloneDoesNotMigrate(t *testing.T) {
	// What CLI commands that do not start the core do: load the config and
	// open config.db.
	dataDir, cfgPath := skillsMigrationInstall(t, true, "false")
	cfg, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	assert.False(t, cfg.EnableSkills)
	sm, err := storage.NewManager(dataDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.NoError(t, sm.Close())
	present, value := skillsOnDisk(t, cfgPath)
	assert.True(t, present && !value)
	assert.Nil(t, skillsMarker(t, dataDir))
}
