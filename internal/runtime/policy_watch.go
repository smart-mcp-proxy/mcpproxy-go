package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
)

// Spec 149 FR-026, T039: hand edits of the policy file are loaded as they
// are saved. The watcher watches the file's directory (editors replace files
// by rename) and also polls, debounced; each settled change runs the same
// reconcile step a write runs first (reconcilePolicyFileLocked) under the
// binding-write lock.

// Atomic: a test shortens them while watcher loops of other runtimes in the
// same process still read them.
var policyWatchDebounce, policyWatchPollInterval atomic.Int64

func init() { setPolicyWatchTimings(250*time.Millisecond, 2*time.Second) }

func setPolicyWatchTimings(debounce, poll time.Duration) {
	policyWatchDebounce.Store(int64(debounce))
	policyWatchPollInterval.Store(int64(poll))
}

func (r *Runtime) startPolicyFileWatcher(ctx context.Context) {
	if r.policy == nil || r.policy.path == "" || ctx == nil {
		return
	}
	abs, err := filepath.Abs(r.policy.path)
	if err != nil {
		return
	}
	var events <-chan fsnotify.Event
	var errs <-chan error
	w, err := fsnotify.NewWatcher()
	if err == nil {
		if aerr := w.Add(filepath.Dir(abs)); aerr != nil {
			_ = w.Close()
			w = nil
			r.logger.Warn("policy file watcher: directory watch unavailable; edits load within the poll interval",
				zap.String("path", abs), zap.Error(aerr))
		} else {
			events, errs = w.Events, w.Errors
		}
	} else {
		w = nil
	}
	// No baseline: the first poll reconciles, which is a no-op when the file
	// is the one the store loaded, so a save made between startup and this
	// point is not taken for the known file.
	go r.runPolicyWatchLoop(ctx, w, events, errs, abs, "")
}

func (r *Runtime) runPolicyWatchLoop(ctx context.Context, w *fsnotify.Watcher, events <-chan fsnotify.Event,
	errs <-chan error, abs string, last string) {
	if w != nil {
		defer func() { _ = w.Close() }()
	}
	debounce := time.NewTimer(time.Duration(policyWatchDebounce.Load()))
	debounce.Stop()
	defer debounce.Stop()
	poll := time.NewTicker(time.Duration(policyWatchPollInterval.Load()))
	defer poll.Stop()
	fire := func() {
		sig := policyFileSignature(abs)
		if sig == last && last != "" {
			return
		}
		last = sig
		if !r.policyWork.begin() {
			return
		}
		defer r.policyWork.end()
		if err := r.ReloadPolicyFile(); err != nil {
			r.logger.Warn("policy file edit not loaded", zap.String("path", abs), zap.Error(err))
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if filepath.Clean(ev.Name) == abs && ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename|fsnotify.Remove) != 0 {
				debounce.Reset(time.Duration(policyWatchDebounce.Load()))
			}
		case _, ok := <-errs:
			if !ok {
				errs = nil
			}
		case <-debounce.C:
			fire()
		case <-poll.C:
			fire()
		}
	}
}

// policyFileSignature identifies the content of the policy file without
// reading more than the loader's limit: the hash of its first bytes plus its
// size and modification time.
func policyFileSignature(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "absent"
	}
	h, _, _ := fileHashOf(path)
	return fmt.Sprintf("%s/%d/%d", h, fi.Size(), fi.ModTime().UnixNano())
}
