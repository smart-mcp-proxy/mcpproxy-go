package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFileEditsRestoredFields(t *testing.T) {
	t.Cleanup(ResetProcessOverrides)
	ResetProcessOverrides()

	// live: running with the serve default log_dir, the file silent about it.
	live := DefaultConfig()
	OverrideForProcess(live, FieldLogDir, OverrideSourceServeDefault, "/data/logs")

	assert.False(t, FileEditsRestoredFields([]byte(`{}`), live), "file leaves it alone")
	assert.True(t, FileEditsRestoredFields([]byte(`{"logging":{"log_dir":"/mine"}}`), live),
		"a hand-set log_dir wins over the serve default on reload")

	// After that reload the snapshot carries the file's value: no more edit.
	reloaded := DefaultConfig()
	reloaded.Logging = &LogConfig{LogDir: "/mine"}
	assert.False(t, FileEditsRestoredFields([]byte(`{"logging":{"log_dir":"/mine"}}`), reloaded))

	// secret_file_dirs is only ever the file's.
	assert.True(t, FileEditsRestoredFields([]byte(`{"secret_file_dirs":[]}`), live))
	assert.False(t, FileEditsRestoredFields([]byte(`{}`), live))

	// A flag override keeps the process value on reload: not an edit.
	ResetProcessOverrides()
	OverrideForProcess(live, FieldLogDir, OverrideSourceFlag, "/flag")
	assert.False(t, FileEditsRestoredFields([]byte(`{"logging":{"log_dir":"/mine"}}`), live))
}
