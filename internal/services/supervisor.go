// Package services runs the long-running helper processes configured under
// "services" (config.ServiceConfig): it starts each one while something needs
// it, restarts it when it exits, stops it when nothing needs it any more, and
// tells the servers that use it when they may connect.
package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shutdown"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// State is where a service is in its life.
type State string

const (
	StateDisabled   State = "disabled"   // enabled is false
	StateIdle       State = "idle"       // enabled, but no server that uses it is enabled
	StateStarting   State = "starting"   // process started, ready_url not answering yet
	StateRunning    State = "running"    // ready
	StateRestarting State = "restarting" // the process exited or could not start; next try at NextStartAt
)

// Status is a service's live state.
type Status struct {
	Name        string     `json:"name"`
	State       State      `json:"state"`
	PID         int        `json:"pid,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	ReadyAt     *time.Time `json:"ready_at,omitempty"`
	Restarts    int        `json:"restarts"`
	LastError   string     `json:"last_error,omitempty"`
	NextStartAt *time.Time `json:"next_start_at,omitempty"`
	// WaitingFor names the service in depends_on that holds this one's start
	// because it is not running yet.
	WaitingFor string `json:"waiting_for,omitempty"`
}

// ErrNotRunning is returned by Restart for a service that is not started.
var ErrNotRunning = errors.New("service is not started")

var errRestartRequested = errors.New("restart requested")

// ErrNotFound is returned for a name no service has.
var ErrNotFound = errors.New("service not found")

// Options configures a Supervisor.
type Options struct {
	Logger *zap.Logger
	// DataDir holds the container id files of `docker run` services.
	DataDir string
	// ExpandEnv resolves ${env:...}/${keyring:...} references in env values.
	// Nil: values are used as written.
	ExpandEnv func(ctx context.Context, value string) (string, error)
	// OnChange is called, outside any lock, whenever a service changes state.
	OnChange func(service config.ServiceConfig, from, to State)
}

// Supervisor owns every service process.
type Supervisor struct {
	opts Options
	log  *zap.Logger

	mu      sync.Mutex
	cfg     *config.Config
	runners map[string]*runner
	logs    map[string]*ring
	// stopping holds, by name, a runner Apply removed while its process may
	// still be stopping, so a new runner for the name waits for it.
	stopping map[string]*runner
	closed   bool
	// changed is closed and replaced on every state or config change, so a
	// service waiting for its dependencies looks again.
	changed chan struct{}
	// wg counts the runner goroutines, removed ones still stopping included.
	wg sync.WaitGroup
	// restartBackoff is the first wait after an exit; it doubles up to maxBackoff.
	restartBackoff, maxBackoff time.Duration
	// slowStart is how long a service may take to become ready before the
	// servers waiting for it report a problem.
	slowStart time.Duration
}

// New returns a Supervisor that runs nothing until Apply.
func New(opts Options) *Supervisor {
	log := opts.Logger
	if log == nil {
		log = zap.NewNop()
	}
	return &Supervisor{
		opts:           opts,
		log:            log.Named("services"),
		runners:        map[string]*runner{},
		stopping:       map[string]*runner{},
		logs:           map[string]*ring{},
		changed:        make(chan struct{}),
		restartBackoff: time.Second,
		maxBackoff:     time.Minute,
		slowStart:      time.Minute,
	}
}

// runner is one service's supervision goroutine.
type runner struct {
	spec    config.ServiceConfig
	cancel  context.CancelFunc
	done    chan struct{}
	restart chan struct{}
	status  Status // guarded by Supervisor.mu
}

// Apply makes the running services match cfg. It never blocks on a process:
// stops and starts happen in the services' own goroutines.
func (s *Supervisor) Apply(cfg *config.Config) {
	if cfg == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.cfg = cfg
	s.broadcastLocked() // a depends_on may have changed
	wanted := wantedServices(cfg)
	keep := map[string]bool{}
	for _, svc := range cfg.Services {
		if !wanted[svc.Name] {
			continue
		}
		keep[svc.Name] = true
		r := s.runners[svc.Name]
		if r != nil && SameProcess(r.spec, svc) {
			r.spec = svc
			continue
		}
		s.startLocked(svc, r)
	}
	for name, r := range s.runners {
		if !keep[name] {
			r.cancel()
			delete(s.runners, name)
			s.stopping[name] = r
			s.wg.Add(1)
			go s.notifyAfterStop(r)
		}
	}
	for name := range s.logs {
		if cfg.FindService(name) == nil {
			delete(s.logs, name) // deleted: a service added later under the name starts with no output
		}
	}
}

// notifyAfterStop reports the stop of a removed runner once its process is down.
func (s *Supervisor) notifyAfterStop(r *runner) {
	defer s.wg.Done()
	<-r.done
	s.mu.Lock()
	if s.stopping[r.spec.Name] == r {
		delete(s.stopping, r.spec.Name)
	}
	from := r.status.State
	to := s.idleStateLocked(r.spec.Name)
	// A runner started for the service since then reports its own states; a
	// late "stopped" from this one would contradict them.
	replaced := s.runners[r.spec.Name] != nil
	s.mu.Unlock()
	if !replaced {
		s.notify(r.spec, from, to)
	}
}

// wantedServices reports, by name, which services of cfg should run: those
// enabled and always on, or that an enabled server depends on, or that a
// service that should run depends on. A quarantined server never counts, not
// even while it is exempted for inspection: until someone approves it, nothing
// runs on its behalf. (It stays held at the connect gate meanwhile, so its
// tools cannot be inspected before approval.)
func wantedServices(cfg *config.Config) map[string]bool {
	wanted := map[string]bool{}
	var want func(name string)
	want = func(name string) {
		svc := cfg.FindService(name)
		if svc == nil || !svc.IsEnabled() || wanted[name] {
			return
		}
		wanted[name] = true
		for _, dep := range svc.DependsOn {
			want(dep)
		}
	}
	for _, svc := range cfg.Services {
		if svc.AlwaysOn {
			want(svc.Name)
		}
	}
	for _, sc := range cfg.Servers {
		if sc != nil && sc.Enabled && !sc.Quarantined {
			for _, name := range sc.DependsOn {
				want(name)
			}
		}
	}
	return wanted
}

// SameProcess reports whether a and b start the same process, so a running
// service is not restarted for an edit of enabled or always_on.
func SameProcess(a, b config.ServiceConfig) bool {
	return a.Command == b.Command && slices.Equal(a.Args, b.Args) && maps.Equal(a.Env, b.Env) &&
		a.WorkingDir == b.WorkingDir && a.ReadyURL == b.ReadyURL && a.Image == b.Image &&
		slices.Equal(a.Ports, b.Ports) && slices.Equal(a.Volumes, b.Volumes) && a.HealthCmd == b.HealthCmd
}

// startLocked starts a runner for svc. A previous runner (prev) is stopped
// first; the new one waits until its process is down, so a port it held is free.
// The replacement counts as starting from the moment it is created, and says
// so, so the servers that use the service let go of the old process.
func (s *Supervisor) startLocked(svc config.ServiceConfig, prev *runner) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{
		spec:    svc,
		cancel:  cancel,
		done:    make(chan struct{}),
		restart: make(chan struct{}, 1),
		status:  Status{Name: svc.Name, State: StateIdle},
	}
	var prevDone chan struct{}
	prevState := StateIdle
	if prev != nil {
		prev.cancel()
		prevDone = prev.done
		prevState = prev.status.State
		r.status.State = StateStarting
		r.status.Restarts = prev.status.Restarts
	} else if old := s.stopping[svc.Name]; old != nil {
		// Removed by Apply and maybe still stopping, never reported as stopped
		// (notifyAfterStop skips a replaced runner): report the hand-off here.
		prev = old
		prevDone = old.done
		prevState = old.status.State
		r.status.State = StateStarting
	}
	if s.logs[svc.Name] == nil {
		s.logs[svc.Name] = newRing(logLines)
	}
	s.runners[svc.Name] = r
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if prev != nil {
			s.notify(svc, prevState, StateStarting)
		}
		if prevDone != nil {
			<-prevDone
		}
		s.run(ctx, r)
	}()
}

// run supervises r until ctx is cancelled: start, wait for ready, wait for
// exit, back off, start again.
func (s *Supervisor) run(ctx context.Context, r *runner) {
	defer close(r.done)
	// Apply only ever changes enabled or always_on of a live runner (SameProcess), so the
	// fields that start the process are read once.
	s.mu.Lock()
	spec, out := r.spec, s.logs[r.spec.Name]
	s.mu.Unlock()
	name := spec.Name
	backoff := s.restartBackoff
	for ctx.Err() == nil {
		s.setState(r, func(st *Status) { st.State = StateStarting; st.NextStartAt = nil })
		if !s.waitForDependencies(ctx, r) {
			return
		}
		p, err := s.start(ctx, spec, out)
		if err == nil {
			now := time.Now()
			s.setState(r, func(st *Status) { st.PID = p.handle.Pid(); st.StartedAt = &now; st.ReadyAt = nil })
			err = s.supervise(ctx, r, p, readyCheck(spec, p))
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errRestartRequested) {
				backoff = s.restartBackoff
				s.setState(r, func(st *Status) { st.Restarts++; st.PID = 0 })
				continue
			}
			// A process that stayed up a while starts over with a short wait.
			if time.Since(now) > s.maxBackoff {
				backoff = s.restartBackoff
			}
		}
		if ctx.Err() != nil {
			return
		}
		next := time.Now().Add(backoff)
		s.log.Warn("Service stopped; restarting", zap.String("service", name), zap.Error(err), zap.Duration("in", backoff))
		s.setState(r, func(st *Status) {
			st.State = StateRestarting
			st.PID = 0
			st.Restarts++
			st.LastError = err.Error()
			st.NextStartAt = &next
		})
		select {
		case <-ctx.Done():
			return
		case <-r.restart:
			backoff = s.restartBackoff
		case <-time.After(time.Until(next)): // setState above may have spent time disconnecting servers
			backoff = min(backoff*2, s.maxBackoff)
		}
	}
}

// waitForDependencies holds r's start until every service in its depends_on
// is running, naming the one it waits for in its status. It reads depends_on
// from the current config, so an edit applies to a start not made yet. False
// when ctx ends first.
func (s *Supervisor) waitForDependencies(ctx context.Context, r *runner) bool {
	for {
		s.mu.Lock()
		spec := r.spec // Apply may replace it once the lock is released
		dep := s.unreadyDependencyLocked(spec.Name)
		moved := r.status.WaitingFor != dep
		r.status.WaitingFor = dep
		changed := s.changed
		s.mu.Unlock()
		if moved && s.opts.OnChange != nil {
			// No state change, but the status a page shows did change.
			s.opts.OnChange(spec, StateStarting, StateStarting)
		}
		if dep == "" {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		case <-r.restart: // nothing runs to restart; the start comes when the dependency is ready
		}
	}
}

// unreadyDependencyLocked returns the first service in name's depends_on that
// is not running, or "". Callers hold s.mu.
func (s *Supervisor) unreadyDependencyLocked(name string) string {
	if s.cfg == nil {
		return ""
	}
	svc := s.cfg.FindService(name)
	if svc == nil {
		return ""
	}
	for _, dep := range svc.DependsOn {
		if s.statusLocked(dep).State != StateRunning {
			return dep
		}
	}
	return ""
}

// broadcastLocked wakes every service waiting for a dependency. Callers hold s.mu.
func (s *Supervisor) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// supervise waits for p to become ready and then to exit. It returns why the
// process is gone; when ctx is cancelled or a restart is asked for it stops
// the process first.
func (s *Supervisor) supervise(ctx context.Context, r *runner, p *process, check func(context.Context) bool) error {
	ready := make(chan struct{})
	probeCtx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	go func() {
		if waitReady(probeCtx, check, p.handle.Done()) {
			close(ready)
		}
	}()
	for {
		select {
		case <-ready:
			now := time.Now()
			s.setState(r, func(st *Status) { st.State = StateRunning; st.ReadyAt = &now; st.LastError = "" })
			ready = nil
		case <-p.handle.Done():
			return exitError(p.handle.Wait())
		case <-r.restart:
			// Starting before the stop, so its servers let go of the old process.
			s.setState(r, func(st *Status) { st.State = StateStarting; st.StartedAt = nil; st.ReadyAt = nil })
			s.stop(p)
			return errRestartRequested
		case <-ctx.Done():
			s.stop(p)
			return ctx.Err()
		}
	}
}

func exitError(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return fmt.Errorf("exited with %v", ee.ProcessState)
	}
	if err != nil {
		return fmt.Errorf("exited: %w", err)
	}
	return errors.New("exited with status 0 (a service must stay in the foreground)")
}

// setState changes r's status under the lock and reports a state change.
func (s *Supervisor) setState(r *runner, fn func(*Status)) {
	s.mu.Lock()
	from := r.status.State
	fn(&r.status)
	to := r.status.State
	spec := r.spec
	if from != to {
		s.broadcastLocked()
	}
	s.mu.Unlock()
	if from != to {
		s.notify(spec, from, to)
	}
}

func (s *Supervisor) notify(spec config.ServiceConfig, from, to State) {
	s.log.Info("Service state changed", zap.String("service", spec.Name), zap.String("from", string(from)), zap.String("to", string(to)))
	if s.opts.OnChange != nil && from != to {
		s.opts.OnChange(spec, from, to)
	}
}

// idleStateLocked is the state of a configured service that has no runner.
func (s *Supervisor) idleStateLocked(name string) State {
	if s.cfg != nil {
		if svc := s.cfg.FindService(name); svc != nil && !svc.IsEnabled() {
			return StateDisabled
		}
	}
	return StateIdle
}

// Status returns one service's status; false when no service has the name.
func (s *Supervisor) Status(name string) (Status, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil || s.cfg.FindService(name) == nil {
		return Status{}, false
	}
	return s.statusLocked(name), true
}

func (s *Supervisor) statusLocked(name string) Status {
	if r := s.runners[name]; r != nil {
		return r.status
	}
	return Status{Name: name, State: s.idleStateLocked(name)}
}

// Restart stops and starts a running service now, skipping any back-off.
func (s *Supervisor) Restart(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil || s.cfg.FindService(name) == nil {
		return ErrNotFound
	}
	r := s.runners[name]
	if r == nil {
		return fmt.Errorf("%w: it is %s", ErrNotRunning, s.idleStateLocked(name))
	}
	if r.status.WaitingFor != "" {
		return fmt.Errorf("%w: it is waiting for the service %s", ErrNotRunning, r.status.WaitingFor)
	}
	select {
	case r.restart <- struct{}{}:
	default: // one already pending
	}
	return nil
}

// Logs returns the last n output lines of a service (n <= 0: all kept).
func (s *Supervisor) Logs(name string, n int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil || s.cfg.FindService(name) == nil {
		return nil, ErrNotFound
	}
	r := s.logs[name]
	if r == nil {
		return []string{}, nil
	}
	return r.tail(n), nil
}

// WaitFor says what a server with this depends_on waits for before it may
// connect: the first of those services with a problem, else the first that is
// not running yet. The caller passes the server's own depends_on, so a connect
// never reads an older copy of it.
func (s *Supervisor) WaitFor(dependsOn []string) *types.ServiceWait {
	if len(dependsOn) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		// No config applied yet, so no service has started: wait rather than
		// let the server connect without its helper (#2221). The first Apply
		// starts the services, and each one's transition to running
		// reconnects its servers.
		for _, name := range dependsOn {
			if name != "" {
				return &types.ServiceWait{Service: name, Detail: "services are not started yet"}
			}
		}
		return nil
	}
	var first *types.ServiceWait
	for _, name := range dependsOn {
		if name == "" {
			continue
		}
		w := s.waitLocked(name)
		if w != nil && w.Problem {
			return w
		}
		if first == nil {
			first = w
		}
	}
	return first
}

// waitLocked says what waiting for one service means right now, or nil when
// it is running. Callers hold s.mu.
func (s *Supervisor) waitLocked(name string) *types.ServiceWait {
	return s.waitDepthLocked(name, len(s.cfg.Services))
}

// waitDepthLocked is waitLocked following at most depth services that wait
// for a dependency (config validation refuses a cycle; this bounds one anyway).
func (s *Supervisor) waitDepthLocked(name string, depth int) *types.ServiceWait {
	svc := s.cfg.FindService(name)
	if svc == nil {
		return &types.ServiceWait{Service: name, Detail: "no service has this name; add it or remove it from depends_on", Problem: true, NeedsConfigChange: true}
	}
	st := s.statusLocked(svc.Name)
	switch st.State {
	case StateRunning:
		return nil
	case StateDisabled:
		return &types.ServiceWait{Service: svc.Name, Detail: "the service is disabled", Problem: true, NeedsConfigChange: true}
	case StateRestarting:
		detail := "the service stopped"
		if st.LastError != "" {
			detail += ": " + st.LastError
		}
		if st.NextStartAt != nil {
			detail += fmt.Sprintf("; next start in %s", time.Until(*st.NextStartAt).Round(time.Second))
		}
		return &types.ServiceWait{Service: svc.Name, Detail: detail, Problem: true}
	case StateStarting:
		if st.WaitingFor != "" {
			// It has not started: say what it waits for, and why.
			if depth > 0 {
				if w := s.waitDepthLocked(st.WaitingFor, depth-1); w != nil {
					return &types.ServiceWait{Service: svc.Name, Detail: "waiting for the service " + w.Service + ": " + w.Detail, Problem: w.Problem, NeedsConfigChange: w.NeedsConfigChange}
				}
			}
			return &types.ServiceWait{Service: svc.Name, Detail: "waiting for the service " + st.WaitingFor}
		}
		detail := "the service is starting"
		if svc.ReadyURL != "" {
			detail = "waiting for " + svc.ReadyURL + " to answer"
		} else if svc.Image != "" {
			detail = "waiting for the container to be ready"
		}
		// No time limit on readiness (a first image pull can take minutes),
		// but a long wait is reported as a problem: often a wrong ready_url.
		if st.StartedAt != nil && time.Since(*st.StartedAt) > s.slowStart {
			detail += fmt.Sprintf(" (for %s)", time.Since(*st.StartedAt).Round(time.Second))
			return &types.ServiceWait{Service: svc.Name, Detail: detail, Problem: true}
		}
		return &types.ServiceWait{Service: svc.Name, Detail: detail}
	default:
		return &types.ServiceWait{Service: svc.Name, Detail: "the service is not started yet"}
	}
}

// Close stops every service and waits for their processes, those Apply already
// removed included, up to ctx.
func (s *Supervisor) Close(ctx context.Context) {
	s.mu.Lock()
	s.closed = true
	runners := s.runners
	s.runners = map[string]*runner{}
	s.mu.Unlock()
	for _, r := range runners {
		r.cancel()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// stopTimeout bounds how long one service may take to stop.
const stopTimeout = shutdown.Services

// stop brings a process down: a `docker run` container through the docker
// CLI first (killing the docker client does not stop the container on every
// platform), then the process tree.
func (s *Supervisor) stop(p *process) {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if p.cidFile != "" {
		stopContainer(ctx, p, s.log)
	}
	if err := p.handle.Stop(ctx); err != nil {
		_ = p.handle.Kill()
	}
}
