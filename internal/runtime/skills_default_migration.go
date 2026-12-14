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
// an existing install whose config holds "enable_skills": false: v0.74 and
// v0.75 wrote that value on every save while skills were off by default, so
// on an upgraded install it is not a choice anyone made. The marker in
// config.db, not the version that wrote the value, decides: once it is set,
// an explicit false is never touched again.
//
// It runs in runtime.New, before anything reads the setting (the config
// service, the MCP surfaces, the skills catalog), so the first start already
// has skills on. CLI commands that only load the config or open config.db
// never call runtime.New.
//
// coreRanBefore reports whether a core has started on this config.db before
// (the Spec 080 shutdown marker, armed by every runtime.New since v0.47.0 and
// by nothing else). Without that evidence the install is new: only the marker
// is written, so a false written before the first start (even when an offline
// command already wrote to config.db) stays. Accepted gap: an install whose
// only core runs predate v0.47 and whose false was written by a v0.74/v0.75
// CLI command counts as new and keeps that false.
//
//   - Marker present: nothing.
//   - New install, or enable_skills on (or omitted): set the marker.
//   - enable_skills false on an existing install: set it true in memory, write
//     that one key into the config file (config.SetTopLevelBoolInFile, every
//     other byte of the file kept), then set the marker, log one WARN line and
//     record a config_change activity row.
//
// The file is written before the marker: a crash between the two leaves the
// file at true and the next start only records the marker. A failed write
// keeps skills on in memory for this run, logs an ERROR saying the file was
// not updated, and still writes the marker: the migration is not retried, so
// it can never override a false the operator sets later. Intended: if a later
// save of the configuration succeeds during that run (any setting change), it
// writes the in-memory enable_skills: true, which then stays.
//
// The write uses the shared atomic config writer and its file-mode policy,
// like every config save: a symlinked config file has the file it points to
// replaced, and the file gets mode 0600 (0640 kept) owned by the core's user.
func migrateSkillsDefaultOnce(sm *storage.Manager, cfg *config.Config, cfgPath string, coreRanBefore bool, logger *zap.Logger) {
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
			logger.Warn("Skills default migration: could not write its marker", zap.Error(err))
		}
	}
	if !coreRanBefore || cfg.EnableSkills {
		mark(false)
		return
	}

	cfg.EnableSkills = true
	logger.Warn(skillsDefaultMigrationMessage, zap.String("setting", "enable_skills"))
	var saveErr error = errNoConfigPath
	if cfgPath != "" {
		saveErr = config.SetTopLevelBoolInFile(cfgPath, "enable_skills", true)
	}
	if saveErr != nil {
		logger.Error(`Skills default migration: could not update the configuration file; skills are on for this run only and will be off again on the next start unless "enable_skills": true is saved (Settings > General > "Skills over MCP")`,
			zap.String("path", cfgPath), zap.Error(saveErr))
		mark(false)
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

type migrationError string

func (e migrationError) Error() string { return string(e) }

const errNoConfigPath = migrationError("no configuration file path")
