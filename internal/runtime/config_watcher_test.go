package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newWatcherTestRuntime builds a Runtime backed by a real config file in a
// temp dir and starts the config file watcher on it. Same construction
// pattern as restart_disk_reload_test.go.
func newWatcherTestRuntime(t *testing.T) (*Runtime, *config.Config, string) {
	t.Helper()

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")

	initialCfg := config.DefaultConfig()
	initialCfg.Listen = "127.0.0.1:0"
	initialCfg.DataDir = tmpDir
	require.NoError(t, config.SaveConfig(initialCfg, cfgPath))

	rt, err := New(initialCfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	require.NoError(t, rt.startConfigFileWatcher(rt.AppContext(), cfgPath))

	return rt, initialCfg, cfgPath
}

// editedConfig returns a copy-ish config with a distinct hot-reloadable value
// so tests can assert the reload landed.
func editedConfig(base *config.Config, limit int) *config.Config {
	edited := config.DefaultConfig()
	edited.Listen = base.Listen
	edited.DataDir = base.DataDir
	edited.ToolResponseLimit = limit
	return edited
}

// TestConfigWatcher_RenameWriteTriggersReload covers the atomic-write style
// (`jq ... > tmp && mv tmp mcp_config.json`) that editors and mcpproxy's own
// SaveConfig use: write to a temp file, then rename over the config path.
func TestConfigWatcher_RenameWriteTriggersReload(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	// config.SaveConfig itself is an atomic tmp-file + rename write.
	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 12345), cfgPath))

	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 12345
	}, 5*time.Second, 25*time.Millisecond,
		"external rename-style config edit must hot-reload into the running core")
}

// TestConfigWatcher_TruncateWriteTriggersReload covers the in-place
// truncate-write style (`echo ... > mcp_config.json`).
func TestConfigWatcher_TruncateWriteTriggersReload(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	data, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.NotEmpty(t, data)

	edited := editedConfig(initialCfg, 23456)
	require.NoError(t, config.SaveConfig(edited, cfgPath+".staging"))
	newBytes, err := os.ReadFile(cfgPath + ".staging")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, newBytes, 0o600))

	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 23456
	}, 5*time.Second, 25*time.Millisecond,
		"external in-place config edit must hot-reload into the running core")
}

// TestConfigWatcher_InvalidJSONKeepsOldConfigThenRecovers: a broken write must
// not clobber the running config, and the watcher must survive it and pick up
// the next valid write.
func TestConfigWatcher_InvalidJSONKeepsOldConfigThenRecovers(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	versionBefore := rt.ConfigSnapshot().Version
	limitBefore := rt.ConfigSnapshot().Config.ToolResponseLimit

	require.NoError(t, os.WriteFile(cfgPath, []byte("{not valid json"), 0o600))

	// Give the debounce + reload attempt time to run, then confirm nothing changed.
	time.Sleep(1500 * time.Millisecond)
	assert.Equal(t, limitBefore, rt.ConfigSnapshot().Config.ToolResponseLimit,
		"invalid JSON must keep the previous configuration")
	assert.Equal(t, versionBefore, rt.ConfigSnapshot().Version,
		"invalid JSON must not bump the config version")

	// Watcher must still be alive: a valid write now reloads.
	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 34567), cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 34567
	}, 5*time.Second, 25*time.Millisecond,
		"watcher must recover after a failed reload")
}

// TestConfigWatcher_SelfWriteSuppressed: mcpproxy's own ApplyConfig saves the
// file to disk; the watcher must not echo that save back into a second
// disk-reload (ConnectAll + reindex churn).
func TestConfigWatcher_SelfWriteSuppressed(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := rt.ConfigService().Subscribe(ctx)
	defer rt.ConfigService().Unsubscribe(updates)

	result, err := rt.ApplyConfig(editedConfig(initialCfg, 45678), cfgPath)
	require.NoError(t, err)
	require.True(t, result.Success)

	// Drain the expected in-memory apply update (plus the initial snapshot).
	deadline := time.After(5 * time.Second)
	sawApply := false
	for !sawApply {
		select {
		case u := <-updates:
			if u.Source == "api_apply_config" {
				sawApply = true
			}
		case <-deadline:
			t.Fatal("never saw the api_apply_config update")
		}
	}

	// Now assert the watcher does NOT follow up with a file_reload echo.
	timeout := time.After(1500 * time.Millisecond)
	for {
		select {
		case u := <-updates:
			assert.NotEqual(t, configsvc.UpdateTypeReload, u.Type,
				"watcher must not echo mcpproxy's own config save back as a disk reload (source=%s)", u.Source)
		case <-timeout:
			return
		}
	}
}

// TestConfigWatcher_RestartRequiredApplyNotEchoed: a restart-required
// ApplyConfig (e.g. `listen` change) saves the new config to disk but
// intentionally does NOT apply it in-memory (`requires_restart=true`,
// `applied_immediately=false`). The watcher must not treat that self-write as
// an external edit — otherwise it would hot-apply the change ~500ms after the
// API just promised it was deferred until restart.
func TestConfigWatcher_RestartRequiredApplyNotEchoed(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := rt.ConfigService().Subscribe(ctx)
	defer rt.ConfigService().Unsubscribe(updates)

	listenBefore := rt.ConfigSnapshot().Config.Listen

	edited := editedConfig(initialCfg, 56789)
	edited.Listen = "127.0.0.1:1" // restart-required field
	result, err := rt.ApplyConfig(edited, cfgPath)
	require.NoError(t, err)
	require.True(t, result.RequiresRestart, "listen change must require restart")

	// The RESTART-GATED half is what stays deferred. The hot half of the same
	// write (tool_response_limit here) applies immediately, through the apply
	// path — that is the contract, not a watcher echo — so this test asserts on
	// `listen`, the field that must never move without a restart.
	assert.Equal(t, 56789, rt.ConfigSnapshot().Config.ToolResponseLimit,
		"the hot half of a restart-required apply applies immediately")

	// Give the watcher debounce ample time to fire, then assert the deferred
	// field was NOT hot-applied behind the API's back.
	timeout := time.After(1500 * time.Millisecond)
	for {
		select {
		case u := <-updates:
			assert.NotEqual(t, configsvc.UpdateTypeReload, u.Type,
				"watcher must not echo a restart-required self-save back as a disk reload (source=%s)", u.Source)
		case <-timeout:
			assert.Equal(t, listenBefore, rt.ConfigSnapshot().Config.Listen,
				"restart-required apply must stay deferred; watcher must not hot-apply it")
			return
		}
	}
}

// TestConfigWatcher_ExternalRevertToLastSelfWriteReloads: the recorded
// self-write must not outlive the next genuine external reload. Sequence:
// ApplyConfig saves A (recorded), external edit B hot-reloads, then the user
// reverts the file to byte-identical A (editor undo, `git checkout`). That
// revert is a genuine external edit and must reload — a stale self-write
// record would suppress it and leave the running config on B until restart.
func TestConfigWatcher_ExternalRevertToLastSelfWriteReloads(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	// Self-save A (records lastSelfWrite = A).
	cfgA := editedConfig(initialCfg, 45678)
	result, err := rt.ApplyConfig(cfgA, cfgPath)
	require.NoError(t, err)
	require.True(t, result.Success)
	require.Equal(t, 45678, rt.ConfigSnapshot().Config.ToolResponseLimit)

	// External edit B hot-reloads.
	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 11111), cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 11111
	}, 5*time.Second, 25*time.Millisecond, "external edit B must hot-reload")

	// External revert back to byte-identical A must reload too.
	require.NoError(t, config.SaveConfig(cfgA, cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 45678
	}, 5*time.Second, 25*time.Millisecond,
		"external revert to the last self-written bytes must still hot-reload")
}

// TestConfigWatcher_RevertThenRewriteOfSelfWrittenBytesReloads: the recorded
// self-write must also be invalidated when the file moves past it via the
// snapshot-match branch. Sequence: restart-required ApplyConfig saves A
// (marker=A, memory stays O), user externally reverts the file to O
// (suppressed as disk==memory), then externally writes A again. That last
// write is a genuine external edit whose hot-reloadable parts must apply —
// a stale marker would suppress it until restart.
func TestConfigWatcher_RevertThenRewriteOfSelfWrittenBytesReloads(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	listenBefore := rt.ConfigSnapshot().Config.Listen

	// Restart-required apply: disk=A, memory keeps O's restart-gated fields,
	// marker=A. (A's hot fields DO apply now — the deferral is per-field.)
	cfgA := editedConfig(initialCfg, 88888)
	cfgA.Listen = "127.0.0.1:1"
	result, err := rt.ApplyConfig(cfgA, cfgPath)
	require.NoError(t, err)
	require.True(t, result.RequiresRestart)

	// Let the self-write event be (correctly) suppressed: the restart-gated
	// field must not arrive by the back door.
	time.Sleep(1200 * time.Millisecond)
	require.Equal(t, listenBefore, rt.ConfigSnapshot().Config.Listen)

	// External revert to O: the file has now moved past our last save, so the
	// marker must be dropped here.
	require.NoError(t, config.SaveConfig(initialCfg, cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == initialCfg.ToolResponseLimit
	}, 5*time.Second, 25*time.Millisecond, "external revert must hot-reload")

	// External re-write of A: genuine edit, must hot-reload its hot parts.
	require.NoError(t, config.SaveConfig(cfgA, cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 88888
	}, 5*time.Second, 25*time.Millisecond,
		"external re-write of previously self-saved bytes must hot-reload")
}

// TestConfigWatcher_ReloadSyncsLegacyGetConfig: a watcher reload must land in
// BOTH config surfaces — the configsvc snapshot AND the legacy r.cfg read by
// Runtime.GetConfig(), which still backs GET/PATCH /api/v1/config and other
// httpapi handlers. If only the snapshot updates, the API keeps serving the
// stale config and a subsequent PATCH would merge onto the stale base and
// save it, silently reverting the external edit on disk.
func TestConfigWatcher_ReloadSyncsLegacyGetConfig(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 77777), cfgPath))

	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 77777
	}, 5*time.Second, 25*time.Millisecond, "snapshot must pick up the external edit")

	// The reload publishes the configsvc snapshot BEFORE syncing the legacy
	// r.cfg, so poll here too — a bare assert right after the snapshot wait
	// races with that window.
	require.Eventually(t, func() bool {
		legacyCfg, err := rt.GetConfig()
		return err == nil && legacyCfg != nil && legacyCfg.ToolResponseLimit == 77777
	}, 5*time.Second, 25*time.Millisecond,
		"legacy GetConfig (backing GET/PATCH /api/v1/config) must see the reloaded config")
}

// TestConfigWatcher_ReloadPropagatesGlobalConfigToUpstream: a watcher reload
// must reach the upstream manager (and through it every running managed
// client), matching what ApplyConfig does via SetGlobalConfig — otherwise
// external edits to global fields like health_check_interval update the
// snapshot/API but running clients keep resolving the old values.
func TestConfigWatcher_ReloadPropagatesGlobalConfigToUpstream(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 99999), cfgPath))

	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 99999
	}, 5*time.Second, 25*time.Millisecond, "snapshot must pick up the external edit")

	// SetGlobalConfig runs AFTER the configsvc snapshot is published, so the
	// snapshot wait above does not imply the upstream manager has caught up —
	// poll instead of asserting once (flaky CI run 33043282299).
	require.Eventually(t, func() bool {
		gc := rt.upstreamManager.GlobalConfig()
		return gc != nil && gc.ToolResponseLimit == 99999
	}, 5*time.Second, 25*time.Millisecond,
		"watcher reload must propagate the new global config to the upstream manager")
}

// TestConfigWatcher_DebounceCoalesces: a burst of rapid writes must collapse
// into one (or at most a couple of) reloads, not one per write.
func TestConfigWatcher_DebounceCoalesces(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := rt.ConfigService().Subscribe(ctx)
	defer rt.ConfigService().Unsubscribe(updates)

	for i := 1; i <= 10; i++ {
		require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 50000+i), cfgPath))
		time.Sleep(20 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 50010
	}, 5*time.Second, 25*time.Millisecond, "final write must land")

	// Allow any straggler debounce window to fire, then count reloads.
	time.Sleep(1 * time.Second)
	reloads := 0
	for {
		select {
		case u := <-updates:
			if u.Type == configsvc.UpdateTypeReload {
				reloads++
			}
			continue
		default:
		}
		break
	}
	assert.LessOrEqual(t, reloads, 3,
		"10 rapid writes must be debounced into a few reloads, got %d", reloads)
	assert.GreaterOrEqual(t, reloads, 1, "at least one reload must have happened")
}

// TestConfigWatcher_MissingDirGracefulDegradation: a watch path whose parent
// directory doesn't exist must fail gracefully (error, no panic) and leave the
// runtime usable.
func TestConfigWatcher_MissingDirGracefulDegradation(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")

	initialCfg := config.DefaultConfig()
	initialCfg.Listen = "127.0.0.1:0"
	initialCfg.DataDir = tmpDir
	require.NoError(t, config.SaveConfig(initialCfg, cfgPath))

	rt, err := New(initialCfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	bogus := filepath.Join(tmpDir, "does", "not", "exist", "mcp_config.json")
	err = rt.startConfigFileWatcher(rt.AppContext(), bogus)
	assert.Error(t, err, "watching a nonexistent directory must return an error")

	// Runtime still works.
	assert.NotNil(t, rt.ConfigSnapshot())
}

// TestConfigWatcher_FailedSelfSaveDoesNotSuppressExternalWrite: the self-write
// marker is armed BEFORE config.SaveConfig runs (pre-arming closes the
// event-outruns-marker race), so a FAILED save (permissions, disk) must clear
// it again. Otherwise a stale marker survives with bytes that never reached
// disk, and a later genuine external write of byte-identical JSON to the
// watched file would be misread as our own echo and silently suppressed.
func TestConfigWatcher_FailedSelfSaveDoesNotSuppressExternalWrite(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	// A save path whose parent is a regular file makes config.SaveConfig fail
	// deterministically (MkdirAll -> ENOTDIR), independent of uid/umask.
	blocker := filepath.Join(filepath.Dir(cfgPath), "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("not a dir"), 0o600))
	failPath := filepath.Join(blocker, "mcp_config.json")

	cfgA := editedConfig(initialCfg, 66666)
	_, err := rt.ApplyConfig(cfgA, failPath)
	require.Error(t, err, "ApplyConfig must fail when the config cannot be saved")

	// Genuine external write of the SAME bytes the failed apply tried to save
	// (ApplyConfig marshals the config it was handed; SaveConfig serializes it
	// identically). This is a real edit — nothing ever reached disk — so it
	// must hot-reload, not be suppressed by the stale pre-armed marker.
	require.NoError(t, config.SaveConfig(cfgA, cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 66666
	}, 5*time.Second, 25*time.Millisecond,
		"external write byte-identical to a FAILED self-save must still hot-reload")
}

// TestConfigWatcher_ReloadRebuildsTruncator: a watcher disk reload must apply
// the same live component side effects as ApplyConfig (PR #857 round-6 review)
// — here the tool-response truncator: an external edit to tool_response_limit
// must change actual truncation behavior, not just the snapshot value.
func TestConfigWatcher_ReloadRebuildsTruncator(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	content := strings.Repeat("x", 200)
	pre := rt.Truncator().Truncate(content, "srv:tool", nil)
	require.Equal(t, content, pre.TruncatedContent,
		"sanity: the default limit (20000) must not truncate 200 chars")

	// External edit shrinks the limit below the content size.
	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 50), cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 50
	}, 5*time.Second, 25*time.Millisecond, "snapshot must pick up the external edit")

	// The LIVE truncator must now enforce the new limit. Read it via the
	// lock-free accessor: the field is an atomic.Pointer swapped on reload (#861).
	require.Eventually(t, func() bool {
		tr := rt.Truncator()
		return len(tr.Truncate(content, "srv:tool", nil).TruncatedContent) < len(content)
	}, 5*time.Second, 25*time.Millisecond,
		"watcher reload must rebuild the truncator with the new tool_response_limit")
}

// TestConfigWatcher_BackToBackSelfWritesBothSuppressed reproduces the PR #857
// round-7 marker race: with a SINGLE self-write slot, a second ApplyConfig
// pre-arming its marker before the first save's debounce fires overwrites the
// first record — the watcher then reads disk=A, fails the marker check, and
// hot-applies a restart-required config behind the API's back. A bounded
// recent-self-writes set must suppress BOTH payloads.
func TestConfigWatcher_BackToBackSelfWritesBothSuppressed(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)

	listenBefore := rt.ConfigSnapshot().Config.Listen

	// Restart-required self-save A: disk=A, memory keeps O's `listen`, marker
	// records A. Asserted on `listen` rather than tool_response_limit: the hot
	// half of a restart-required apply is applied by the apply itself now, so
	// only the restart-gated field can witness a watcher echo.
	cfgA := editedConfig(initialCfg, 71111)
	cfgA.Listen = "127.0.0.1:1"
	resA, err := rt.ApplyConfig(cfgA, cfgPath)
	require.NoError(t, err)
	require.True(t, resA.RequiresRestart)

	// Second self-save B pre-arms its marker IMMEDIATELY — before A's debounce
	// fires — with its own disk write still in flight (ApplyConfig pre-arms
	// before config.SaveConfig; a slow marshal/fsync/rename widens exactly
	// this window). With a single slot this evicts A's record.
	cfgB := editedConfig(initialCfg, 72222)
	cfgB.Listen = "127.0.0.1:2"
	rt.noteConfigSelfWrite(cfgB, cfgPath)

	// A's debounce fires while disk still holds A. It must stay suppressed.
	time.Sleep(1200 * time.Millisecond)
	require.Equal(t, listenBefore, rt.ConfigSnapshot().Config.Listen,
		"watcher must not hot-apply restart-required save A when a second self-write pre-armed in between")

	// B's write lands on disk; that event must be suppressed too.
	require.NoError(t, config.SaveConfig(cfgB, cfgPath))
	time.Sleep(1200 * time.Millisecond)
	require.Equal(t, listenBefore, rt.ConfigSnapshot().Config.Listen,
		"watcher must not hot-apply restart-required save B either")
}

// TestConfigWatcher_PollRecoversMissedFsEvent: fsnotify's kqueue backend can
// drop the event for a config replace (seen on macOS CI as an external revert
// that never reloaded). Simulate total event loss by pointing the fsnotify
// watch at an unrelated directory; the poll safety net must still reload.
func TestConfigWatcher_PollRecoversMissedFsEvent(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")
	initialCfg := config.DefaultConfig()
	initialCfg.Listen = "127.0.0.1:0"
	initialCfg.DataDir = tmpDir
	require.NoError(t, config.SaveConfig(initialCfg, cfgPath))
	rt, err := New(initialCfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	watcher, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	require.NoError(t, watcher.Add(t.TempDir())) // never sees cfgPath events
	before, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	go rt.runConfigWatchLoop(rt.AppContext(), watcher, cfgPath, before, 100*time.Millisecond)

	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 24680), cfgPath))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 24680
	}, 5*time.Second, 25*time.Millisecond, "poll must reload an edit whose fs event was lost")
}

// TestConfigWatcher_ReloadReportsEvaluatedBytes: the poll baseline must be the
// bytes reloadFromDiskIfChanged actually evaluated, never a separate read
// (review round 1): an unreadable file reports nil so the poll retries, a
// readable one reports exactly what was evaluated.
func TestConfigWatcher_ReloadReportsEvaluatedBytes(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")
	initialCfg := config.DefaultConfig()
	initialCfg.Listen = "127.0.0.1:0"
	initialCfg.DataDir = tmpDir
	require.NoError(t, config.SaveConfig(initialCfg, cfgPath))
	rt, err := New(initialCfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	disk, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.Equal(t, disk, rt.reloadFromDiskIfChanged(cfgPath))

	require.NoError(t, os.Remove(cfgPath))
	require.Nil(t, rt.reloadFromDiskIfChanged(cfgPath))
}

// A config symlinked into a dotfiles repository reloads on the event from the
// target's directory, not only on the poll (set to an hour here).
func TestConfigWatcher_SymlinkTargetEditReloads(t *testing.T) {
	dotfiles, home := t.TempDir(), t.TempDir()
	target := filepath.Join(dotfiles, "mcp_config.json")
	cfgPath := filepath.Join(home, "mcp_config.json")
	initialCfg := config.DefaultConfig()
	initialCfg.Listen = "127.0.0.1:0"
	initialCfg.DataDir = home
	require.NoError(t, config.SaveConfig(initialCfg, target))
	if err := os.Symlink(target, cfgPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	rt, err := New(initialCfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	watcher, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	require.NoError(t, watcher.Add(home))
	require.NoError(t, watcher.Add(filepath.Dir(symlinkTarget(cfgPath)))) // as startConfigFileWatcher does
	before, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	go rt.runConfigWatchLoop(rt.AppContext(), watcher, cfgPath, before, time.Hour)

	require.NoError(t, config.SaveConfig(editedConfig(initialCfg, 13579), target))
	require.Eventually(t, func() bool {
		return rt.ConfigSnapshot().Config.ToolResponseLimit == 13579
	}, 5*time.Second, 25*time.Millisecond, "an edit of the symlink target must reload")
}

// A hand edit that only adds secret_file_dirs must hot-reload: the watcher's
// snapshot comparison goes through PersistableConfig, which takes that field
// from the file.
func TestConfigWatcher_SecretFileDirsOnlyEditReloads(t *testing.T) {
	rt, _, cfgPath := newWatcherTestRuntime(t)
	require.Nil(t, rt.ConfigSnapshot().Config.SecretFileDirs)

	require.NoError(t, os.WriteFile(cfgPath, []byte(`{"listen":"127.0.0.1:0","data_dir":`+
		strconvQuote(rt.ConfigSnapshot().Config.DataDir)+`,"secret_file_dirs":[]}`), 0o600))

	require.Eventually(t, func() bool {
		d := rt.ConfigSnapshot().Config.SecretFileDirs
		return d != nil && len(*d) == 0
	}, 5*time.Second, 25*time.Millisecond, "secret_file_dirs-only edit must hot-reload")
}

func strconvQuote(s string) string { return strconv.Quote(s) }

func TestConfigWatcher_ExpandedDataDirEditRequiresRestart(t *testing.T) {
	config.ResetProcessOverrides()
	t.Cleanup(config.ResetProcessOverrides)
	oldDir, newDir := t.TempDir(), t.TempDir()
	t.Setenv("WATCH_OLD_DIR", oldDir)
	t.Setenv("WATCH_NEW_DIR", newDir)
	t.Setenv(config.EnvDataDir, "")
	t.Setenv(config.EnvDataDirLegacy, "")

	cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
	initial := []byte(`{"listen":"127.0.0.1:0","data_dir":"${env:WATCH_OLD_DIR}"}`)
	require.NoError(t, os.WriteFile(cfgPath, initial, 0o600))
	cfg, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	require.Equal(t, oldDir, cfg.DataDir)
	rt, err := New(cfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	edited := bytes.Replace(initial, []byte("WATCH_OLD_DIR"), []byte("WATCH_NEW_DIR"), 1)
	require.NoError(t, os.WriteFile(cfgPath, edited, 0o600))
	rt.reloadFromDiskIfChanged(cfgPath)

	desired, err := rt.GetDesiredConfig()
	require.NoError(t, err)
	assert.Equal(t, newDir, desired.DataDir, "the reference edit must be picked up for the next restart")
	assert.Equal(t, oldDir, rt.ConfigSnapshot().Config.DataDir, "the running database stays put")
}

// While a data_dir change waits for a restart, saving the same content again
// must not reload: a reload reconnects every upstream server. An edit of
// another setting still loads.
func TestConfigWatcher_PendingDataDirSameContentNotReloaded(t *testing.T) {
	for name, format := range map[string]string{
		"reference": `{"listen":"127.0.0.1:0","data_dir":"${env:%s}"}`,
		"literal":   `{"listen":"127.0.0.1:0","data_dir":%s}`,
	} {
		t.Run(name, func(t *testing.T) {
			config.ResetProcessOverrides()
			t.Cleanup(config.ResetProcessOverrides)
			oldDir, newDir := t.TempDir(), t.TempDir()
			t.Setenv("WATCH_OLD_DIR", oldDir)
			t.Setenv("WATCH_NEW_DIR", newDir)
			t.Setenv(config.EnvDataDir, "")
			t.Setenv(config.EnvDataDirLegacy, "")
			file := func(varName, dir string) []byte {
				if name == "literal" {
					return fmt.Appendf(nil, format, strconv.Quote(dir))
				}
				return fmt.Appendf(nil, format, varName)
			}

			cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
			require.NoError(t, os.WriteFile(cfgPath, file("WATCH_OLD_DIR", oldDir), 0o600))
			cfg, err := config.LoadFromFile(cfgPath)
			require.NoError(t, err)
			core, logs := observer.New(zap.InfoLevel)
			rt, err := New(cfg, cfgPath, zap.New(core))
			require.NoError(t, err)
			t.Cleanup(func() { _ = rt.Close() })

			edited := file("WATCH_NEW_DIR", newDir)
			require.NoError(t, os.WriteFile(cfgPath, edited, 0o600))
			rt.reloadFromDiskIfChanged(cfgPath)
			desired, err := rt.GetDesiredConfig()
			require.NoError(t, err)
			require.Equal(t, newDir, desired.DataDir)
			reloads := func() int { return logs.FilterMessage("Reloading configuration from disk").Len() }
			require.Equal(t, 1, reloads())

			rt.reloadFromDiskIfChanged(cfgPath)
			assert.Equal(t, 1, reloads(), "the pending file is already loaded")

			other := bytes.Replace(edited, []byte("{"), []byte(`{"tool_response_limit":4321,`), 1)
			require.NoError(t, os.WriteFile(cfgPath, other, 0o600))
			rt.reloadFromDiskIfChanged(cfgPath)
			assert.Equal(t, 4321, rt.ConfigSnapshot().Config.ToolResponseLimit)

			reverted := bytes.Replace(file("WATCH_OLD_DIR", oldDir), []byte("{"), []byte(`{"tool_response_limit":4321,`), 1)
			require.NoError(t, os.WriteFile(cfgPath, reverted, 0o600))
			rt.reloadFromDiskIfChanged(cfgPath)
			desired, err = rt.GetDesiredConfig()
			require.NoError(t, err)
			assert.Equal(t, oldDir, desired.DataDir, "putting the old directory back cancels the pending change")
		})
	}
}

// A reference to a directory that cannot be created fails the reload; a later
// save must keep the reference the user wrote, not the running directory.
func TestConfigWatcher_FailedDataDirReloadKeepsReference(t *testing.T) {
	config.ResetProcessOverrides()
	t.Cleanup(config.ResetProcessOverrides)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	t.Setenv("WATCH_OLD_DIR", t.TempDir())
	t.Setenv("WATCH_BAD_DIR", filepath.Join(blocker, "sub"))
	t.Setenv(config.EnvDataDir, "")
	t.Setenv(config.EnvDataDirLegacy, "")

	cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
	initial := []byte(`{"listen":"127.0.0.1:0","data_dir":"${env:WATCH_OLD_DIR}"}`)
	require.NoError(t, os.WriteFile(cfgPath, initial, 0o600))
	cfg, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	rt, err := New(cfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	edited := bytes.Replace(initial, []byte("WATCH_OLD_DIR"), []byte("WATCH_BAD_DIR"), 1)
	require.NoError(t, os.WriteFile(cfgPath, edited, 0o600))
	rt.reloadFromDiskIfChanged(cfgPath)
	require.NoError(t, rt.SaveConfiguration())

	got, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(got), "${env:WATCH_BAD_DIR}")
}

// TestConfigWatcher_SecretFileDirsWildcardToEmptyReloads: an operator edit of the
// file that changes nothing but secret_file_dirs must hot-reload (#2186). The
// self-write comparison builds the persistable form of memory, which takes
// secret_file_dirs from the file, so before the fix such an edit compared
// equal to memory and was skipped: turning ${file:} off with [] did nothing
// until a restart.
func TestConfigWatcher_SecretFileDirsWildcardToEmptyReloads(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")

	wildcard := config.SecretFileDirs{"*"}
	initialCfg := config.DefaultConfig()
	initialCfg.Listen = "127.0.0.1:0"
	initialCfg.DataDir = tmpDir
	initialCfg.SecretFileDirs = &wildcard
	require.NoError(t, config.SaveConfig(initialCfg, cfgPath))
	rt, err := New(initialCfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	// The same config with file references off, written to a fresh path so
	// the save does not take secret_file_dirs back from the live file, then
	// copied over it: only secret_file_dirs differs on disk.
	off := *initialCfg
	none := config.SecretFileDirs{}
	off.SecretFileDirs = &none
	staging := filepath.Join(tmpDir, "staging.json")
	require.NoError(t, config.SaveConfig(&off, staging))
	edited, err := os.ReadFile(staging)
	require.NoError(t, err)
	before, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.NotEqual(t, before, edited)
	require.NoError(t, os.WriteFile(cfgPath, edited, 0o600))

	rt.reloadFromDiskIfChanged(cfgPath)

	got := rt.ConfigSnapshot().Config.SecretFileDirs
	require.NotNil(t, got, "the edit must reach the running config")
	assert.Empty(t, *got, "secret_file_dirs: [] from the file must be the running allow-list")
}

// TestConfigWatcher_SelfWriteSuppressedByMarkerWhenMemorySecretFileDirsIsStale:
// memory can hold a different secret_file_dirs than the file (a reload that
// failed for another reason leaves it stale). The snapshot comparison cannot
// recognise mcpproxy's own save then — PersistableConfig takes the field from
// the file, so FileEditsRestoredFields reads the file as edited — and the
// self-write marker alone must keep the watcher from hot-reloading that save
// (#2194). Without it every save re-ran ConnectAll and the reindex.
func TestConfigWatcher_SelfWriteSuppressedByMarkerWhenMemorySecretFileDirsIsStale(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")

	wildcard := config.SecretFileDirs{"*"}
	initialCfg := config.DefaultConfig()
	initialCfg.Listen = "127.0.0.1:0"
	initialCfg.DataDir = tmpDir
	initialCfg.SecretFileDirs = &wildcard
	require.NoError(t, config.SaveConfig(initialCfg, cfgPath))
	rt, err := New(initialCfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	// The file turns file references off; memory keeps "*" (written straight
	// to the path, without a reload, as a failed one leaves it).
	off := *initialCfg
	none := config.SecretFileDirs{}
	off.SecretFileDirs = &none
	staging := filepath.Join(tmpDir, "staging.json")
	require.NoError(t, config.SaveConfig(&off, staging))
	edited, err := os.ReadFile(staging)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, edited, 0o600))
	require.Equal(t, wildcard, *rt.ConfigSnapshot().Config.SecretFileDirs, "premise: memory is stale on secret_file_dirs")

	// mcpproxy's own save: the file keeps [] (the save takes it from the file)
	// and the marker is armed for exactly those bytes.
	require.NoError(t, rt.SaveConfiguration())
	onDisk, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	trimmed := bytes.TrimSpace(onDisk)
	require.True(t, rt.matchesRecentSelfWrite(trimmed), "premise: the saved bytes match a self-write marker")
	// Premise: the snapshot comparison alone cannot vouch for them. The file
	// holds the running config, but its secret_file_dirs is not memory's.
	snap := rt.ConfigSnapshot().Config
	current, err := json.Marshal(config.PersistableConfig(snap, cfgPath))
	require.NoError(t, err)
	require.True(t, config.FileHoldsConfig(trimmed, current), "premise: the file holds the persistable running config")
	require.True(t, config.FileEditsRestoredFields(trimmed, snap), "premise: the file's secret_file_dirs differs from memory's")

	rt.reloadFromDiskIfChanged(cfgPath)

	assert.Equal(t, wildcard, *rt.ConfigSnapshot().Config.SecretFileDirs, "the marker alone must keep mcpproxy's own save from being reloaded")

	// The same bytes are an external edit once no marker covers them, so it
	// was the marker that suppressed the reload above.
	rt.clearSelfWrites()
	rt.reloadFromDiskIfChanged(cfgPath)
	got := rt.ConfigSnapshot().Config.SecretFileDirs
	require.NotNil(t, got, "without a marker the same bytes reload")
	assert.Empty(t, *got)
}

// TestConfigWatcher_BackupRestoreCancelsPendingRestart: restoring a backup
// taken before a restart-required change cancels that change (#2186, finding
// 2). The restored file matches the running config, so the watcher's snapshot
// comparison skips the reload, but the desired config still held the pending
// listen address: the restart-required report stayed up and the next save
// wrote the cancelled address back to the file.
func TestConfigWatcher_BackupRestoreCancelsPendingRestart(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)
	listenBefore := rt.ConfigSnapshot().Config.Listen

	backup, err := os.ReadFile(cfgPath)
	require.NoError(t, err)

	// A restart-required change of listen only: written to disk, memory keeps
	// the running address.
	pending := editedConfig(initialCfg, initialCfg.ToolResponseLimit)
	pending.Listen = "127.0.0.1:1"
	result, err := rt.ApplyConfig(pending, cfgPath)
	require.NoError(t, err)
	require.True(t, result.RequiresRestart, "premise: a listen change requires a restart")
	desired, err := rt.GetDesiredConfig()
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:1", desired.Listen, "premise: the change is pending")

	// The restore, evaluated directly so the test does not depend on the
	// self-write markers having expired.
	require.NoError(t, os.WriteFile(cfgPath, backup, 0o600))
	rt.reloadFromDiskIfChanged(cfgPath)

	desired, err = rt.GetDesiredConfig()
	require.NoError(t, err)
	assert.Equal(t, listenBefore, desired.Listen, "the restored file no longer holds the pending address")
	assert.Equal(t, listenBefore, rt.ConfigSnapshot().Config.Listen)

	// The next save must not write the cancelled address back.
	require.NoError(t, rt.SaveConfiguration())
	onDisk, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, listenBefore, onDisk.Listen, "a save after the restore must keep the restored listen address")
}

// TestConfigWatcher_OwnRestartRequiredSaveUnderEnvOverrideNotReloaded: with
// MCPPROXY_LISTEN in force, PersistableConfig takes listen from the file, so
// mcpproxy's own restart-required listen save matches the running config too.
// It must not be read as a restored backup: reloading it re-applies the env
// override and drops the pending address from the desired config.
func TestConfigWatcher_OwnRestartRequiredSaveUnderEnvOverrideNotReloaded(t *testing.T) {
	t.Cleanup(config.ResetProcessOverrides)
	config.ResetProcessOverrides()
	t.Setenv("MCPPROXY_LISTEN", "127.0.0.1:0")

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")
	fileCfg := config.DefaultConfig()
	fileCfg.Listen = "127.0.0.1:2"
	fileCfg.DataDir = tmpDir
	require.NoError(t, config.SaveConfig(fileCfg, cfgPath))
	cfg, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:0", cfg.Listen, "premise: the env override is in force")

	rt, err := New(cfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	pending := editedConfig(cfg, cfg.ToolResponseLimit)
	pending.Listen = "127.0.0.1:1"
	result, err := rt.ApplyConfig(pending, cfgPath)
	require.NoError(t, err)
	require.True(t, result.RequiresRestart, "premise: a listen change requires a restart")
	onDisk, err := config.DecodeConfigFile(cfgPath)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:1", onDisk.Listen, "premise: the save wrote the pending address")

	rt.reloadFromDiskIfChanged(cfgPath)

	desired, err := rt.GetDesiredConfig()
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:1", desired.Listen, "mcpproxy's own save must stay pending, not be reloaded")
}

// TestConfigWatcher_BackupRestoreOfOwnSaveCancelsPendingRestart: the restored
// backup is itself one of mcpproxy's recent saves, so its bytes match a
// self-write marker. It still cancels the pending restart-required change:
// the marker check must not skip it (#2220).
func TestConfigWatcher_BackupRestoreOfOwnSaveCancelsPendingRestart(t *testing.T) {
	rt, initialCfg, cfgPath := newWatcherTestRuntime(t)
	listenBefore := rt.ConfigSnapshot().Config.Listen

	// mcpproxy's own save: the backup's bytes are a recorded self-write.
	require.NoError(t, rt.SaveConfiguration())
	backup, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.True(t, rt.matchesRecentSelfWrite(bytes.TrimSpace(backup)), "premise: the backup matches a self-write marker")

	pending := editedConfig(initialCfg, initialCfg.ToolResponseLimit)
	pending.Listen = "127.0.0.1:1"
	result, err := rt.ApplyConfig(pending, cfgPath)
	require.NoError(t, err)
	require.True(t, result.RequiresRestart, "premise: a listen change requires a restart")

	require.NoError(t, os.WriteFile(cfgPath, backup, 0o600))
	rt.reloadFromDiskIfChanged(cfgPath)

	desired, err := rt.GetDesiredConfig()
	require.NoError(t, err)
	assert.Equal(t, listenBefore, desired.Listen, "the restore cancels the pending address even though its bytes are a self-write")
}
