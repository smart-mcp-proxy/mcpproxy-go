package runtime

import (
	"context"
	"reflect"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
)

// scannerPolicyRetry is how often the scanner is compared with the committed
// policy when no commit asks for it.
const scannerPolicyRetry = 10 * time.Second

// scannerPolicyPasses bounds the passes that only repeat failed title
// decisions; each scans titles, and the next discovery decides them as well.
const scannerPolicyPasses = 5

// scannerPolicyWorker applies committed scanner-policy changes (Spec 137
// FR-010). The config.reloaded event does that too, but it can be dropped.
type scannerPolicyWorker struct {
	mu     sync.Mutex
	wake   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}
	closed bool
}

// scannerPolicyChanged reports whether next commits another bundle policy.
func scannerPolicyChanged(base, next *config.Config) bool {
	if base == nil || next == nil || reflect.DeepEqual(base.Security, next.Security) {
		return false
	}
	return scanner.ScannerPolicyDiffers(base.Security, next.Security)
}

// startScannerPolicyWorker runs the worker until ctx ends or Close stops it.
func (r *Runtime) startScannerPolicyWorker(ctx context.Context, every time.Duration) {
	w := &r.scannerPolicy
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.done != nil {
		return
	}
	ctx, w.cancel = context.WithCancel(ctx)
	w.done = make(chan struct{})
	wake, done := w.wakeLocked(), w.done
	go func() {
		defer close(done)
		tick := time.NewTicker(every)
		defer tick.Stop()
		// A failed or overtaken pass leaves decisions behind: again is true
		// until one pass applied the policy and re-decided everything.
		again, passes := !scanner.ScannerPolicyApplied(), 0
		for {
			if again {
				again = !r.reconcileScannerPolicy(ctx)
				passes++
				if passes >= scannerPolicyPasses || !again {
					again, passes = false, 0
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-wake:
				again = true
			case <-tick.C:
				again = again || !scanner.ScannerPolicyApplied()
			}
		}
	}()
}

// wakeLocked returns the wake channel. A commit before the worker started
// leaves its request in it.
func (w *scannerPolicyWorker) wakeLocked() chan struct{} {
	if w.wake == nil {
		w.wake = make(chan struct{}, 1)
	}
	return w.wake
}

func (w *scannerPolicyWorker) request() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.wakeLocked() <- struct{}{}:
	default:
	}
}

func (w *scannerPolicyWorker) stop() {
	w.mu.Lock()
	w.closed = true
	cancel, done := w.cancel, w.done
	w.mu.Unlock()
	if done != nil {
		cancel()
		<-done
	}
}

// reconcileScannerPolicy applies the live configuration to the scanner and
// then decides the withheld titles again: a clean title scan that ended while
// the change was not applied yet could not adopt its title. It reports whether
// nothing is left to do.
func (r *Runtime) reconcileScannerPolicy(ctx context.Context) bool {
	cfg := r.Config()
	if cfg == nil || ctx.Err() != nil {
		return false
	}
	if !scanner.ScannerPolicyApplied() {
		scanner.ConfigureBundleFromConfig(cfg.Security, r.logger)
		if !scanner.ScannerPolicyApplied() {
			return false
		}
	}
	complete := true
	for _, sc := range cfg.Servers {
		if ctx.Err() != nil {
			return true
		}
		if sc == nil {
			continue
		}
		if err := r.ReevaluateServerTitlesAt(sc.Name, 0); err != nil {
			if _, configured := r.ServerIncarnation(sc.Name); !configured {
				continue // removed meanwhile
			}
			complete = false
			r.logger.Debug("Withheld tool titles not re-evaluated after a scanner policy change; retrying",
				zap.String("server", sc.Name), zap.Error(err))
		}
	}
	return complete
}
