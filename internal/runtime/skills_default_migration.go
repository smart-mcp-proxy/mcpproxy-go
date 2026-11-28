package runtime

import (
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// skillsDefaultMigrationMessage is the one WARN line the migration logs.
const skillsDefaultMigrationMessage = `Skills over MCP was turned on once by this upgrade (enable_skills: false -> true): earlier versions wrote "enable_skills": false into the configuration on every save. New and changed skills still go through the approval gate of each server's trust mode. To turn it off, use Settings > General > "Skills over MCP" in the Web UI or set "enable_skills": false; it will not be turned on again.`

// skillsDefaultMigrationAction is the config_change activity action.
const skillsDefaultMigrationAction = "skills_default_migration"

// migrateSkillsDefaultOnce turns enable_skills on, once per installation, for
// an install whose config holds "enable_skills": false: v0.74 and v0.75
// wrote that value on every save while skills were off by default, so on an
// upgraded install it is not a choice anyone made. It runs in runtime.New,
// before anything reads the setting (the MCP surfaces, the skills catalog),
// so the first start already has skills on; CLI commands that only load the
// config or open config.db never get here.
//
//   - Marker present: nothing (an explicit false is the user's from now on).
//   - Fresh install (config.db empty at open): set the marker, change
//     nothing, so a false the operator wrote before the first start sticks.
//   - enable_skills on (or omitted): set the marker.
//   - enable_skills false: set it true in memory, save the config file through
//     config.SaveConfig, then set the marker, log one WARN line and record a
//     config_change activity row.
//
// The file is saved before the marker is written. A crash or a failed marker
// write after the save leaves the file at true and the marker unset, and the
// next start only sets the marker. Writing the marker first would turn a crash
// before the save into a migration that never happens. A failed save keeps
// skills on in memory for this run (the approval gate is unchanged), logs the
// error and leaves the marker unset, so the next start tries again.
func migrateSkillsDefaultOnce(sm *storage.Manager, cfg *config.Config, cfgPath string, logger *zap.Logger) {
	if sm == nil || cfg == nil {
		return
	}
	state, err := sm.LoadSkillsDefaultMigrationState()
	if err != nil {
		logger.Warn("Skills default migration: could not read its marker; skipping", zap.Error(err))
		return
	}
	if state != nil {
		return
	}
	mark := func(turnedOn bool) {
		if err := sm.SaveSkillsDefaultMigrationState(storage.SkillsDefaultMigrationState{DoneAt: time.Now().UTC(), TurnedOn: turnedOn}); err != nil {
			logger.Warn("Skills default migration: could not write its marker; it runs again on the next start", zap.Error(err))
		}
	}
	if sm.WasEmptyAtOpen() || cfg.EnableSkills {
		mark(false)
		return
	}

	cfg.EnableSkills = true
	logger.Warn(skillsDefaultMigrationMessage, zap.String("setting", "enable_skills"))
	if cfgPath == "" {
		logger.Warn("Skills default migration: no configuration file to save; skills are on for this run and the migration runs again on the next start")
		return
	}
	if err := config.SaveConfig(cfg, cfgPath); err != nil {
		logger.Error("Skills default migration: could not save the configuration file; skills are on for this run and the migration runs again on the next start",
			zap.String("path", cfgPath), zap.Error(err))
		return
	}
	mark(true)
	record := &storage.ActivityRecord{
		Type:   storage.ActivityTypeConfigChange,
		Source: storage.ActivitySourceInternal,
		Status: "success",
		Metadata: map[string]interface{}{
			"action":          skillsDefaultMigrationAction,
			"changed_fields":  []string{"enable_skills"},
			"previous_values": map[string]interface{}{"enable_skills": false},
			"new_values":      map[string]interface{}{"enable_skills": true},
		},
		Timestamp: time.Now().UTC(),
	}
	if err := sm.SaveActivity(record); err != nil {
		logger.Warn("Skills default migration: could not record the activity row", zap.Error(err))
	}
}
