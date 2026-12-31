package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// configWatchDebounce coalesces bursts of file events (editor write patterns,
// tmp-file + rename sequences) into a single reload, and gives truncate-write
// editors time to finish writing before we read the file.
const configWatchDebounce = 500 * time.Millisecond

// configWatchPollInterval is the safety-net poll period. fsnotify's kqueue
// backend (macOS/BSD) can drop the event for a rename-over-config that lands
// right after a previous one has been handled (observed on CI: an external
// revert to previously self-written bytes produced no event at all, so the
// running config stayed stale until restart). The loop therefore also compares
// the file's bytes with the last content it processed every interval and runs
// the normal debounce -> reloadFromDiskIfChanged path when they differ. The
// loop takes the interval as a parameter so tests can shorten it.
const configWatchPollInterval = 2 * time.Second

// startConfigFileWatcher watches the config file for external edits and
// hot-reloads them through Runtime.ReloadConfiguration — the same canonical
// disk-reload path used by manual reloads (events, telemetry and update-check
// hooks included).
//
// It watches the parent directory rather than the file itself so that
// rename/recreate writes (`mv tmp file`, atomic-write editors, and mcpproxy's
// own atomicWriteFile) can never orphan the watch. The directory watch is
// added synchronously so callers (and tests) have no startup race; only the
// event loop runs in a goroutine, tied to ctx.
//
// On failure the watcher degrades gracefully: a warning is logged, an error is
// returned, and the server keeps running without hot-reload.
func (r *Runtime) startConfigFileWatcher(ctx context.Context, cfgPath string) error {
	absPath, err := filepath.Abs(cfgPath)
	if err != nil {
		r.logger.Warn("Config file watcher unavailable; external edits will not hot-reload",
			zap.String("path", cfgPath), zap.Error(err))
		return err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		r.logger.Warn("Config file watcher unavailable; external edits will not hot-reload",
			zap.String("path", absPath), zap.Error(err))
		return err
	}

	if err := watcher.Add(filepath.Dir(absPath)); err != nil {
		_ = watcher.Close()
		r.logger.Warn("Config file watcher unavailable; external edits will not hot-reload",
			zap.String("path", absPath), zap.Error(err))
		return err
	}

	// A config symlinked into a dotfiles repository changes in the target's
	// directory; watch that too (the poll still covers a retargeted link).
	if target := symlinkTarget(absPath); target != absPath {
		if err := watcher.Add(filepath.Dir(target)); err != nil {
			r.logger.Warn("Config file watcher cannot watch the symlink target; its edits reload within the poll interval",
				zap.String("target", target), zap.Error(err))
		}
	}

	r.logger.Info("Config file watcher started", zap.String("path", absPath))
	// Snapshot the content synchronously, with the watch already armed, so an
	// edit racing the goroutine start is seen by either the event or the poll.
	initial, _ := os.ReadFile(absPath)
	go r.runConfigWatchLoop(ctx, watcher, absPath, initial, configWatchPollInterval)
	return nil
}

// symlinkTarget is the file path resolves to, or path itself.
func symlinkTarget(path string) string {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}
	return path
}

// runConfigWatchLoop is the watcher event loop: it filters events down to the
// config file, debounces them, and triggers reloadFromDiskIfChanged when the
// debounce window closes.
func (r *Runtime) runConfigWatchLoop(ctx context.Context, watcher *fsnotify.Watcher, absPath string, lastSeen []byte, pollEvery time.Duration) {
	defer func() { _ = watcher.Close() }()

	// Debounce timer, created stopped. Go 1.23+ timer semantics make
	// Stop/Reset race-free without channel draining.
	debounce := time.NewTimer(configWatchDebounce)
	if !debounce.Stop() {
		<-debounce.C
	}
	defer debounce.Stop()

	// lastSeen (initially the caller's snapshot) is the content the loop last
	// evaluated; the poll only reacts to a file that differs from it, so quiet
	// files cost one small read.
	pending := false // debounce armed and not yet fired
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()

	// Create catches mv/rename-in; Write catches in-place truncate writes;
	// Rename/Remove re-arm the debounce so the follow-up recreate isn't
	// missed. Chmod is deliberately ignored.
	const relevantOps = fsnotify.Create | fsnotify.Write | fsnotify.Rename | fsnotify.Remove
	target := symlinkTarget(absPath)

	for {
		select {
		case <-ctx.Done():
			return

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			r.logger.Warn("Config file watcher error", zap.Error(err))

		case ev, ok := <-watcher.Events:
			if !ok {
				return
			}
			if name := filepath.Clean(ev.Name); name != absPath && name != target || ev.Op&relevantOps == 0 {
				continue
			}
			debounce.Reset(configWatchDebounce)
			pending = true

		case <-poll.C:
			// Missed-event safety net (see configWatchPollInterval). An
			// unreadable file (rename window) is left to the next tick.
			if b, err := os.ReadFile(absPath); err == nil && !pending && !bytes.Equal(b, lastSeen) {
				debounce.Reset(configWatchDebounce)
				pending = true
			}

		case <-debounce.C:
			pending = false
			// The baseline is exactly what the reload evaluated; an
			// unreadable file leaves it unchanged so the poll retries.
			if b := r.reloadFromDiskIfChanged(absPath); b != nil {
				lastSeen = b
			}
		}
	}
}

// Self-write suppression bounds. Entries expire after selfWriteTTL: the
// suppression only needs to cover the echo window of our own write (the
// ~500ms debounce plus fs latency), and any event long after that is an
// external edit — 10s is generous. The set keeps at most selfWriteMaxEntries
// payloads so back-to-back ApplyConfig saves cannot evict each other's
// still-pending markers (single-slot race, PR #857 round 7).
const (
	selfWriteTTL        = 10 * time.Second
	selfWriteMaxEntries = 4
)

// selfWriteEntry is one recorded self-written config payload (trimmed
// marshaled bytes) with the time it was armed, for TTL expiry.
type selfWriteEntry struct {
	payload []byte
	at      time.Time
	// raw: payload is file bytes to match exactly; otherwise it is a marshaled
	// config, matched when the file holds it (config.FileHoldsConfig), since
	// a save patches the file and its bytes depend on what the file held.
	raw bool
}

// matches reports whether trimmed disk bytes are what this entry recorded.
func (e selfWriteEntry) matches(trimmedDisk []byte) bool {
	if e.raw {
		return bytes.Equal(e.payload, trimmedDisk)
	}
	return config.FileHoldsConfig(trimmedDisk, e.payload)
}

// noteConfigSelfWrite records the marshaled form of a config mcpproxy itself
// is about to save to disk, so the watcher can suppress the echo even when
// the in-memory snapshot intentionally diverges from the file — the
// restart-required ApplyConfig path saves to disk but defers the in-memory
// apply until restart (`requires_restart` contract), and the watcher must not
// hot-apply it behind the API's back. It records the config itself, not the
// bytes the save writes (those depend on the file it patches); a marshal
// failure just skips recording (the write itself would have failed the same
// way). Recording an already-present payload refreshes its
// timestamp; when full, the oldest entry is evicted.
//
// path is the file the save targets: the payload is the PERSISTABLE form of
// cfg (config.PersistableConfig), which is what SaveConfig actually writes when
// a serve flag or MCPPROXY_* env override is in force.
func (r *Runtime) noteConfigSelfWrite(cfg *config.Config, path string) {
	r.noteConfigSelfWriteWithEdits(cfg, nil, path)
}

// noteConfigSelfWriteWithEdits is noteConfigSelfWrite for a save that carries
// an API edit (config.SaveConfigWithEdits): mergeBase is the config the edit
// was merged onto, so the marker matches the bytes that save writes.
func (r *Runtime) noteConfigSelfWriteWithEdits(cfg, mergeBase *config.Config, path string) {
	data, err := json.MarshalIndent(config.PersistableConfigWithEdits(cfg, mergeBase, path), "", "  ")
	if err != nil {
		return
	}
	payload := bytes.TrimSpace(data)
	now := time.Now()

	r.selfWriteMu.Lock()
	defer r.selfWriteMu.Unlock()
	r.pruneExpiredSelfWritesLocked(now)
	for i := range r.recentSelfWrites {
		if bytes.Equal(r.recentSelfWrites[i].payload, payload) {
			r.recentSelfWrites[i].at = now
			return
		}
	}
	r.recentSelfWrites = append(r.recentSelfWrites, selfWriteEntry{payload: payload, at: now})
	if len(r.recentSelfWrites) > selfWriteMaxEntries {
		r.recentSelfWrites = r.recentSelfWrites[len(r.recentSelfWrites)-selfWriteMaxEntries:]
	}
}

// noteConfigSelfWriteBytes records raw bytes mcpproxy itself is about to put
// back on disk (the Spec 116 commit compensation restores the pre-commit
// file verbatim), so the watcher does not read the restore as an external
// edit and re-run a failed reload in a loop.
func (r *Runtime) noteConfigSelfWriteBytes(data []byte) {
	payload := bytes.TrimSpace(data)
	now := time.Now()
	r.selfWriteMu.Lock()
	defer r.selfWriteMu.Unlock()
	r.pruneExpiredSelfWritesLocked(now)
	for i := range r.recentSelfWrites {
		if bytes.Equal(r.recentSelfWrites[i].payload, payload) {
			r.recentSelfWrites[i].at = now
			return
		}
	}
	r.recentSelfWrites = append(r.recentSelfWrites, selfWriteEntry{payload: append([]byte(nil), payload...), at: now, raw: true})
	if len(r.recentSelfWrites) > selfWriteMaxEntries {
		r.recentSelfWrites = r.recentSelfWrites[len(r.recentSelfWrites)-selfWriteMaxEntries:]
	}
}

// forgetConfigSelfWrite removes the entry for a config whose save FAILED:
// those bytes never reached disk, so a later byte-identical write of them is
// a genuine external edit the watcher must reload. Only the failed payload is
// removed — markers pre-armed by other (successful) saves stay live.
func (r *Runtime) forgetConfigSelfWrite(cfg *config.Config, path string) {
	r.forgetConfigSelfWriteWithEdits(cfg, nil, path)
}

// forgetConfigSelfWriteWithEdits is forgetConfigSelfWrite's counterpart to
// noteConfigSelfWriteWithEdits.
func (r *Runtime) forgetConfigSelfWriteWithEdits(cfg, mergeBase *config.Config, path string) {
	data, err := json.MarshalIndent(config.PersistableConfigWithEdits(cfg, mergeBase, path), "", "  ")
	if err != nil {
		return
	}
	payload := bytes.TrimSpace(data)

	r.selfWriteMu.Lock()
	defer r.selfWriteMu.Unlock()
	kept := r.recentSelfWrites[:0]
	for _, e := range r.recentSelfWrites {
		if !bytes.Equal(e.payload, payload) {
			kept = append(kept, e)
		}
	}
	r.recentSelfWrites = kept
}

// matchesRecentSelfWrite reports whether trimmed disk bytes equal any config
// mcpproxy itself recently saved (see noteConfigSelfWrite). A match does NOT
// remove the entry: within the TTL, repeat events for the same bytes (e.g.
// the pending restart-required state) must keep suppressing.
func (r *Runtime) matchesRecentSelfWrite(trimmedDisk []byte) bool {
	r.selfWriteMu.Lock()
	defer r.selfWriteMu.Unlock()
	r.pruneExpiredSelfWritesLocked(time.Now())
	for _, e := range r.recentSelfWrites {
		if e.matches(trimmedDisk) {
			return true
		}
	}
	return false
}

// clearSelfWrites drops every recorded self-write. Called when a genuine
// external change is about to reload: from that point the file's history has
// diverged from our saves, and keeping the stale records would suppress a
// later external revert to those exact bytes (editor undo, `git checkout`).
func (r *Runtime) clearSelfWrites() {
	r.selfWriteMu.Lock()
	r.recentSelfWrites = nil
	r.selfWriteMu.Unlock()
}

// pruneExpiredSelfWritesLocked drops entries older than selfWriteTTL. Caller
// must hold selfWriteMu.
func (r *Runtime) pruneExpiredSelfWritesLocked(now time.Time) {
	kept := r.recentSelfWrites[:0]
	for _, e := range r.recentSelfWrites {
		if now.Sub(e.at) <= selfWriteTTL {
			kept = append(kept, e)
		}
	}
	r.recentSelfWrites = kept
}

// noteFileBudget calls noteOverriddenFileBudget for a config file event that
// is not reloaded.
func (r *Runtime) noteFileBudget(snapCfg *config.Config, disk []byte, warn bool) {
	if _, ok := config.ContextBudgetFromEnvironment(); !ok || snapCfg == nil {
		return
	}
	if budget, ok := config.ContextBudgetInFileBytes(disk); ok {
		r.noteOverriddenFileBudget(snapCfg.ContextBudgetInFile(), budget, warn)
	}
}

// noteOverriddenFileBudget remembers the context budget the config file holds
// while the environment overrides it. With warn set it names a changed value
// in the log, once. before is the previous value when none was seen yet.
func (r *Runtime) noteOverriddenFileBudget(before, budget int, warn bool) {
	effective, ok := config.ContextBudgetFromEnvironment()
	if !ok {
		return
	}
	if seen := r.fileBudgetSeen.Swap(&budget); seen != nil {
		before = *seen
	}
	if warn && budget != before && budget != effective {
		r.logger.Warn("context_budget_tokens in the config file has no effect; the environment sets it",
			zap.Int("effective_value", effective))
	}
}

// reloadFromDiskIfChanged reloads the configuration from disk unless the file
// content matches the in-memory snapshot or the last self-written config
// (self-write suppression: our own ApplyConfig / SaveConfiguration writes
// must not echo back into a redundant reload, which would re-trigger
// ConnectAll + reindex churn — or, for restart-required applies, hot-apply a
// change the API just reported as deferred until restart).
//
// It returns the file bytes it evaluated (nil when the file was unreadable).
func (r *Runtime) reloadFromDiskIfChanged(absPath string) []byte {
	diskBytes, err := os.ReadFile(absPath)
	if err != nil {
		// Rename window — the file may be briefly absent; the follow-up
		// Create event re-arms the debounce and we retry then.
		r.logger.Debug("Config file not readable after change event; waiting for next event",
			zap.String("path", absPath), zap.Error(err))
		return nil
	}

	// Self-write suppression: if saving the current snapshot would leave the
	// file unchanged (config.FileHoldsConfig), the event came from our own
	// save. If a future save path diverges, this
	// degrades to one redundant (idempotent) reload — never a loop, since
	// ReloadConfiguration never writes the file.
	// Compared in its PERSISTABLE form: with a serve flag or MCPPROXY_* env
	// override in force the file legitimately differs from memory in exactly
	// those fields (config.PersistableConfig), and reading that difference as
	// an external edit would reload the file over the override on every save.
	// The persistable form takes secret_file_dirs from the file (management
	// surfaces cannot change it), so it always agrees with the file on that
	// field; an edit of only secret_file_dirs matches memory only if memory
	// already holds the file's value (#2186).
	trimmedDisk := bytes.TrimSpace(diskBytes)
	snapCfg := r.ConfigSnapshot().Config
	cancelsPending := false
	if current, merr := json.Marshal(config.PersistableConfig(snapCfg, absPath)); merr == nil {
		// PersistableConfig takes secret_file_dirs, serve defaults and expanded
		// references from the file, so the comparison cannot see edits to them.
		holdsMemory := snapCfg != nil && config.FileHoldsConfig(trimmedDisk, current) && !config.FileEditsRestoredFields(trimmedDisk, snapCfg)
		// A file that holds the running config while a restart-gated change
		// is still pending (e.g. a backup restored before the restart) has
		// cancelled that change. mcpproxy's own saves write the pending value
		// while one is pending, so this is an external edit: reload, which
		// resets the desired config to the file. Skipping it left the pending
		// value in the desired config, and the next save wrote the cancelled
		// value back (#2186).
		//
		// The file must not also hold the pending-aware config, though: with a
		// serve flag or MCPPROXY_* env override on the pending field,
		// PersistableConfig takes that field from the file, so mcpproxy's own
		// restart-required save matches memory too and must stay suppressed.
		//
		// A file that holds the running config plus the pending change is
		// already loaded: reading it again would only reconnect every server.
		alreadyPending := false
		if pending := r.pendingAwareDiskConfig(snapCfg); pending != nil {
			withPending, perr := json.Marshal(config.PersistableConfig(pending, absPath))
			holdsPending := perr == nil && config.FileHoldsConfig(trimmedDisk, withPending)
			cancelsPending = holdsMemory && perr == nil && !holdsPending
			alreadyPending = holdsPending && !config.FileEditsRestoredFields(trimmedDisk, pending)
		}
		if alreadyPending || holdsMemory && !cancelsPending {
			// The file matches memory. If that content matches none of
			// the recorded self-writes, the file has moved past our saves —
			// drop the stale markers so a later external re-write of those
			// old self-saved bytes still reloads.
			ownSave := r.matchesRecentSelfWrite(trimmedDisk)
			if !ownSave {
				r.clearSelfWrites()
			}
			r.noteFileBudget(snapCfg, trimmedDisk, !ownSave)
			r.logger.Debug("Config file event matches in-memory config; skipping reload",
				zap.String("path", absPath))
			return diskBytes
		}
	}

	// Restart-required applies save to disk without touching memory, so the
	// snapshot comparison above can't recognize them as ours — check the
	// recorded recent self-writes too.
	if !cancelsPending && r.matchesRecentSelfWrite(trimmedDisk) {
		r.noteFileBudget(snapCfg, trimmedDisk, false)
		r.logger.Debug("Config file event matches one of mcpproxy's own recent saves; skipping reload",
			zap.String("path", absPath))
		return diskBytes
	}

	// Genuine external change: the file no longer descends from our saves,
	// so the recorded self-writes are stale — drop them (see clearSelfWrites
	// for the revert scenario they would otherwise break).
	r.clearSelfWrites()

	r.logger.Info("Config file changed on disk, hot-reloading", zap.String("path", absPath))
	if err := r.ReloadConfiguration(); err != nil {
		// ReloadFromFile returns before mutating state on parse/validation
		// failure, so a bad file leaves the previous config intact.
		r.logger.Warn("Config hot-reload failed; keeping previous configuration",
			zap.String("path", absPath), zap.Error(err))
	}
	return diskBytes
}
