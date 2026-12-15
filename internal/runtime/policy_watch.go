package runtime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
)

// Spec 149 FR-026, T039: hand edits of the policy file are loaded as they
// are saved. The watcher watches the file's directory (editors replace files
// by rename) and also polls, debounced; each settled change runs the same
// reconcile step a write runs first (reconcilePolicyFileLocked) under the
// binding-write lock.

var (
	policyWatchDebounce     = 250 * time.Millisecond
	policyWatchPollInterval = 2 * time.Second
)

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
	initial, _ := os.ReadFile(abs)
	go r.runPolicyWatchLoop(ctx, w, events, errs, abs, initial)
}

func (r *Runtime) runPolicyWatchLoop(ctx context.Context, w *fsnotify.Watcher, events <-chan fsnotify.Event,
	errs <-chan error, abs string, last []byte) {
	if w != nil {
		defer func() { _ = w.Close() }()
	}
	debounce := time.NewTimer(policyWatchDebounce)
	debounce.Stop()
	defer debounce.Stop()
	poll := time.NewTicker(policyWatchPollInterval)
	defer poll.Stop()
	fire := func() {
		data, _ := os.ReadFile(abs)
		if bytes.Equal(data, last) {
			return
		}
		last = data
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
				debounce.Reset(policyWatchDebounce)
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
