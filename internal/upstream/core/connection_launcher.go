package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

// defaultLauncherWaitTimeout caps how long we'll wait for a locally-launched
// HTTP/SSE upstream to bind its listener; configurable per-server via
// ServerConfig.LauncherWaitTimeout. A child that exits ends the wait sooner.
const defaultLauncherWaitTimeout = config.DefaultLauncherWaitTimeout

// connectWithLauncher starts the local upstream process described by
// c.config (Command/Args/Env/WorkingDir) and waits for c.config.URL to
// accept a TCP connection. Used by HTTP / SSE / streamable-HTTP transports
// when Command is also set on the server config — letting mcpproxy own the
// process lifecycle of an upstream that exposes its MCP endpoint over the
// network rather than stdio.
//
// Stdio transport never goes through this path — it spawns the child via
// mcp-go's stdio transport internally. See connection_stdio.go.
//
// On success, c.launcherHandle is populated; the caller (Connect) is then
// responsible for the transport-level connect and for arranging
// Disconnect-time cleanup. On failure, the child (if it started) is
// already stopped before this function returns.
func (c *Client) connectWithLauncher(ctx context.Context) error {
	if c.config.Command == "" {
		return nil // launcher not requested
	}

	if err := validateStdioConfig(c.config); err != nil {
		return fmt.Errorf("launcher config invalid: %w", err)
	}
	if c.config.URL == "" {
		return fmt.Errorf("launcher requires url for transport %q", c.transportType)
	}
	if c.launcherHandle != nil {
		// The child kept running for sign-in (DisconnectForReconnect left
		// it): connect to it. A fresh copy would be a different process,
		// and one that is its own authorization server would not know the
		// token the login just obtained from this one.
		c.launcherKeptForSignIn = false
		select {
		case <-c.launcherHandle.Done():
			c.launcherProc.Untrack()
			if c.launcherCIDFile != "" {
				_ = os.Remove(c.launcherCIDFile)
			}
			c.launcherHandle, c.launcherCIDFile, c.launcherProc = nil, "", nil
		default:
			return nil
		}
	}
	if err := validateWorkingDir(c.config.WorkingDir); err != nil {
		return fmt.Errorf("launcher working_dir invalid: %w", err)
	}

	// Pre-flight: detect Docker isolation up-front so we can hold the
	// per-server container lock across the entire spawn sequence
	// (matches connectStdio's behaviour at internal/upstream/core/
	// connection_stdio.go:97). Otherwise concurrent reconnects could
	// race to create overlapping containers for the same upstream.
	willUseDocker := isDockerRunCommand(c.config.Command, c.config.Args)
	if !willUseDocker && c.isolationManager != nil {
		willUseDocker = c.isolationManager.ShouldIsolate(c.config)
	}
	if willUseDocker {
		lock := globalContainerLock.Lock(c.config.Name)
		defer lock.Unlock()
		if err := c.ensureNoExistingContainers(ctx); err != nil {
			c.logger.Warn("ensure-no-existing-containers failed; continuing",
				zap.String("server", c.config.Name),
				zap.Error(err))
		}
	}

	// Something already answering on the URL is not our child: the child
	// would fail to bind, and the readiness probe would pass against the
	// other process, so mcpproxy would talk to a server it did not start.
	if launcher.Listening(ctx, c.config.URL, c.Gate().DialContext(launcherProbeDialer.DialContext)) {
		return fmt.Errorf("%s already accepts connections from another process; stop that process or give this server a free port", c.logSafeURL())
	}

	cmd, isDocker, cidFile, err := c.buildLauncherCmd(ctx, willUseDocker)
	if err != nil {
		return fmt.Errorf("launcher build cmd: %w", err)
	}

	c.isDockerCommand = isDocker

	c.recentStderrMu.Lock()
	c.recentStderr = nil // the last output quoted on failure is this child's only
	c.recentStderrMu.Unlock()
	sink := &loggerWriter{primary: c.upstreamLogger, fallback: c.logger, record: c.recordRecentStderr}
	spec := &launcher.Spec{
		Cmd:        cmd,
		LogSink:    sink,
		Name:       c.config.Name,
		RedactArgs: logSafeArgs,
	}

	// Spec 116 PR4 (FR-023, FR-025a): the spawn and the gate's tracking of
	// the child are one admitted section, so a retired instance launches
	// nothing and a launch admitted before retirement is killed by Retire.
	handle, err := c.spawnLauncherAdmitted(ctx, spec)
	if err != nil {
		if cidFile != "" {
			_ = os.Remove(cidFile)
		}
		return fmt.Errorf("launcher spawn: %w", err)
	}

	// Caller (Client.Connect) already holds c.mu for the duration of
	// Connect, so we set the launcher fields directly here. Read paths
	// (watchLauncher, Disconnect, stopLauncher) use proper locking
	// against this write via the same c.mu / c.mu.RLock.
	//
	// Deliberately NOT setting c.processCmd / c.processGroupID — the
	// launcher.Handle owns the child's lifecycle and the existing
	// stdio-path cleanup helpers would race with it. The launcher
	// already places the child in its own pgroup via applyProcAttrs.
	c.launcherHandle = handle
	c.launcherCIDFile = cidFile

	// Watch the child for unexpected exit during connect/steady-state. If
	// the launched process dies after Connect returns we want to react
	// fast (mark disconnected) instead of waiting for the transport's
	// keepalive to time out.
	go c.watchLauncher(handle)

	waitTimeout := c.config.LauncherWaitTimeout.Duration()
	if waitTimeout <= 0 {
		waitTimeout = defaultLauncherWaitTimeout
	}

	c.logger.Info("waiting for upstream URL to become reachable",
		zap.String("server", c.config.Name),
		zap.String("url", c.logSafeURL()),
		zap.Duration("timeout", waitTimeout))

	// The reachability probe dials through the gate (T4.14): a retired
	// instance stops probing its old endpoint. A child that exits ends the
	// wait at once: polling a port nobody will open only delays the error.
	waitCtx, cancelWait := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-handle.Done():
			cancelWait(errLauncherChildExited)
		case <-waitCtx.Done():
		}
	}()
	err = launcher.WaitForURLWithDial(waitCtx, c.config.URL, waitTimeout, c.Gate().DialContext(launcherProbeDialer.DialContext))
	if errors.Is(context.Cause(waitCtx), errLauncherChildExited) {
		err = c.launcherExitError(handle, " before "+c.logSafeURL()+" accepted connections")
	}
	cancelWait(nil)
	if err != nil {
		// Tear down the child we just started — caller will see a
		// failed Connect and the next attempt should start fresh.
		// Release c.mu around handle.Stop because it blocks until the
		// child is reaped; the `connecting` flag (set by Connect)
		// prevents a concurrent Connect from sneaking in. Reacquire
		// before returning so the caller's deferred Unlock balances.
		//
		// The child stays tracked by the gate until Stop has reaped it
		// (Spec 116 PR4): a retirement during Stop's grace period kills
		// the group at once instead of finding nothing to kill.
		proc := c.launcherProc
		c.launcherHandle = nil
		c.launcherCIDFile = ""
		c.launcherProc = nil
		c.mu.Unlock()
		if hook := launcherBeforeStopHook; hook != nil {
			hook()
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if stopErr := handle.Stop(stopCtx); stopErr != nil {
			c.logger.Warn("failed to stop launcher after wait-for-url failure",
				zap.String("server", c.config.Name),
				zap.Error(stopErr))
			// Stop gave up (context expired): hard-kill the recorded group
			// so a descendant the launcher left behind is not orphaned.
			_ = handle.Kill()
		}
		cancel()
		proc.Untrack()
		if cidFile != "" {
			_ = os.Remove(cidFile)
		}
		c.mu.Lock()
		return fmt.Errorf("launcher wait-for-url: %w", err)
	}

	c.logger.Info("upstream URL is reachable",
		zap.String("server", c.config.Name),
		zap.String("url", c.logSafeURL()))
	return nil
}

// StartLauncherForSignIn starts the command of a launched server that is
// not connected, without connecting to it, and keeps it running for a login:
// the login reads the server's OAuth metadata from it, and the connect after
// the login uses it (DisconnectForReconnect). A no-op for other servers, and
// while connected or connecting.
func (c *Client) StartLauncherForSignIn(ctx context.Context) error {
	if c.config.Command == "" || c.transportType == transportStdio {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connected || c.connecting || c.Gate().Retired() {
		return nil
	}
	if err := c.connectWithLauncher(ctx); err != nil {
		return &LaunchError{Err: fmt.Errorf("failed to launch local upstream: %w", err)}
	}
	c.launcherKeptForSignIn = true
	return nil
}

// DisconnectForReconnect is Disconnect before a reconnect: a launched child
// kept running while the server waits for sign-in survives it, so the
// connect after the login reaches the process the login talked to.
// Everything else is torn down as by Disconnect.
func (c *Client) DisconnectForReconnect() error {
	c.mu.Lock()
	keep := c.launcherKeptForSignIn && c.launcherHandle != nil
	handle, cidFile, proc := c.launcherHandle, c.launcherCIDFile, c.launcherProc
	if keep {
		c.launcherHandle, c.launcherCIDFile, c.launcherProc = nil, "", nil
	}
	c.mu.Unlock()

	err := c.Disconnect()

	if keep {
		c.mu.Lock()
		c.launcherHandle, c.launcherCIDFile, c.launcherProc = handle, cidFile, proc
		c.launcherKeptForSignIn = true
		c.mu.Unlock()
	}
	return err
}

// stopLauncher tears down the spawned child, if any. Safe to call when no
// launcher is active. Called from DisconnectWithContext and from the
// connection-failure cleanup path in Connect.
func (c *Client) stopLauncher(ctx context.Context) {
	c.mu.Lock()
	handle := c.launcherHandle
	cidFile := c.launcherCIDFile
	proc := c.launcherProc
	c.launcherHandle = nil
	c.launcherCIDFile = ""
	c.launcherProc = nil
	c.launcherKeptForSignIn = false
	c.mu.Unlock()
	defer proc.Untrack()

	if handle == nil {
		return
	}

	if err := handle.Stop(ctx); err != nil {
		c.logger.Warn("error stopping upstream child",
			zap.String("server", c.config.Name),
			zap.Error(err))
		// Stop gave up (context expired) before the group was down: Kill
		// signals the recorded process group, which Handle.Kill guards
		// against a reused group number, so a descendant left behind by a
		// launcher that exited first is not orphaned (#1614).
		_ = handle.Kill()
	}
	if cidFile != "" {
		_ = os.Remove(cidFile)
	}
}

// watchLauncher reacts to an unexpected child exit by closing the MCP
// client and clearing connected state. The reconnect loop in
// internal/upstream/manager.go can then take over.
func (c *Client) watchLauncher(handle launcher.Handle) {
	<-handle.Done()
	c.mu.RLock()
	stillOurs := c.launcherHandle == handle
	connected := c.connected
	c.mu.RUnlock()
	if !stillOurs {
		// Disconnect already cleaned up — the child exit is expected.
		return
	}
	if !connected {
		// We're still inside Connect; the wait-for-url path will see
		// the failure on its own (TCP dial will eventually fail).
		return
	}
	c.logger.Warn("upstream child exited unexpectedly, disconnecting",
		zap.String("server", c.config.Name))
	exitErr := &LaunchError{Err: c.launcherExitError(handle, "")}
	if err := c.Disconnect(); err != nil {
		c.logger.Error("disconnect after unexpected child exit failed",
			zap.String("server", c.config.Name),
			zap.Error(err))
	}
	c.mu.RLock()
	onExit := c.onLauncherExit
	c.mu.RUnlock()
	if onExit != nil {
		onExit(exitErr)
	}
}

// errLauncherChildExited is the cause the readiness wait is cancelled with
// when the launched child exits during it.
var errLauncherChildExited = errors.New("launched command exited")

// launcherExitError describes an exited child: its exit status, when (if
// given) and the last lines it printed, which usually say why (a missing
// key, a port in use).
func (c *Client) launcherExitError(handle launcher.Handle, when string) error {
	msg := "the command exited"
	if err := handle.Wait(); err != nil {
		msg += " (" + err.Error() + ")"
	}
	msg += when
	if out := c.formatRecentStderr(); out != "" {
		msg += "; its last output:\n" + out
	}
	return errors.New(msg)
}

// LaunchError is a failure of the local command behind an HTTP/SSE server:
// it never started serving, or it exited. Nothing remote is involved, so it
// is never a network failure, whatever dial error it wraps.
type LaunchError struct{ Err error }

func (e *LaunchError) Error() string { return e.Err.Error() }
func (e *LaunchError) Unwrap() error { return e.Err }

// IsLaunchError reports whether err is (or wraps) a LaunchError.
func IsLaunchError(err error) bool {
	var le *LaunchError
	return errors.As(err, &le)
}

// buildLauncherCmd produces a *exec.Cmd ready to start, mirroring the
// command-prep that connectStdio does today (env merge, Docker isolation,
// shell-wrap, working-dir, --cidfile threading). The launcher will set
// SysProcAttr for process-group cleanup; we don't pre-set it here. The
// caller is responsible for holding globalContainerLock when willUseDocker
// is true (see connectWithLauncher).
//
// The supplied ctx is intentionally not bound to the returned cmd. Connect
// contexts are typically short-lived (deadline-driven), but the launched
// child must outlive Connect: its lifetime is owned by launcher.Handle
// instead. Stdio's connection_stdio.go uses the same pattern (persistent
// ctx for client.Start).
func (c *Client) buildLauncherCmd(ctx context.Context, willUseDocker bool) (*exec.Cmd, bool, string, error) {
	envVars := c.envManager.BuildSecureEnvironment()
	for k, v := range c.config.Env {
		found := false
		for i, ev := range envVars {
			if strings.HasPrefix(ev, k+"=") {
				envVars[i] = k + "=" + v
				found = true
				break
			}
		}
		if !found {
			envVars = append(envVars, k+"="+v)
		}
	}

	args := c.config.Args
	var cidFile string

	if willUseDocker {
		if tmp, err := os.CreateTemp("", "mcpproxy-cid-*.txt"); err == nil {
			cidFile = tmp.Name()
			tmp.Close()
			os.Remove(cidFile)
		} else {
			c.logger.Warn("could not create cidfile",
				zap.String("server", c.config.Name),
				zap.Error(err))
		}
	}

	var finalCommand string
	var finalArgs []string

	if c.isolationManager != nil && c.isolationManager.ShouldIsolate(c.config) {
		var dockerShellWrapped bool
		var dockerDir string
		c.probeDockerSpawn(ctx, envVars)
		finalCommand, finalArgs, dockerShellWrapped, dockerDir = c.setupDockerIsolation(c.config.Command, args)
		// Prepend the docker bundle dir to the child PATH so the spawned docker
		// can exec its sibling credential helper / tooling on a registry pull
		// (#715). No-op when docker did not resolve to an absolute path.
		envVars = prependDockerDirToPath(envVars, dockerDir)
		if cidFile != "" {
			if dockerShellWrapped {
				finalArgs = c.insertCidfileIntoShellDockerCommand(finalArgs, cidFile)
			} else {
				finalArgs = c.insertCidfileIntoDockerArgs(finalArgs, cidFile)
			}
		}
	} else if isDirectDockerRun := isDockerRunCommand(c.config.Command, args); isDirectDockerRun {
		// USER-SUPPLIED `docker run …` upstream launched via the launcher path
		// (config.Command IS `docker`). Reuse the SAME resolve→spawn decision as the
		// isolation path and the stdio path (resolveDockerSpawn) so this entrypoint
		// also direct-execs the resolved ABSOLUTE docker binary instead of
		// shell-wrapping bare `docker`, and gets the docker bundle dir prepended to
		// the child PATH (#715 / MCP-2881). Before this it always shell-wrapped bare
		// `docker` with no PATH augmentation, so a registry pull of an uncached image
		// could fail with `docker-credential-desktop … not found in $PATH`.
		argsToWrap := args
		if len(c.config.Env) > 0 {
			argsToWrap = c.injectEnvVarsIntoDockerArgs(args, c.config.Env)
		}

		var dockerShellWrapped bool
		var dockerDir string
		finalCommand, finalArgs, dockerShellWrapped, dockerDir = c.resolveDockerSpawn(argsToWrap)

		// Prepend the docker bundle dir to the child PATH so the spawned docker can
		// exec its sibling credential helper / tooling on a registry pull (#715).
		// No-op when docker did not resolve to an absolute path.
		envVars = prependDockerDirToPath(envVars, dockerDir)

		// Insert --cidfile via the helper that matches how we spawn: args-based on
		// the direct-exec path, string-based on the login-shell fallback.
		if cidFile != "" {
			if dockerShellWrapped {
				finalArgs = c.insertCidfileIntoShellDockerCommand(finalArgs, cidFile)
			} else {
				finalArgs = c.insertCidfileIntoDockerArgs(finalArgs, cidFile)
			}
		}
	} else {
		// Plain (non-docker) launcher command. Shell-wrap for login-env inheritance.
		finalCommand, finalArgs = c.wrapWithUserShell(c.config.Command, args)

		// Native sandbox isolation (MCP-34.3): mirror connectStdio — re-exec the
		// shell-wrapped command through the sandbox wrapper when mode is "sandbox".
		if c.isolationManager != nil && c.isolationManager.ResolveMode(c.config) == config.IsolationModeSandbox {
			var extraEnv []string
			finalCommand, finalArgs, extraEnv = c.wrapWithSandbox(finalCommand, finalArgs)
			envVars = append(envVars, extraEnv...)
		}
	}

	cmd := exec.Command(finalCommand, finalArgs...)
	shellwrap.UseVerbatimCmdLine(cmd)
	cmd.Env = envVars
	if c.config.WorkingDir != "" {
		cmd.Dir = c.config.WorkingDir
	}

	c.logger.Debug("launcher command prepared",
		zap.String("server", c.config.Name),
		zap.String("command", finalCommand),
		zap.Strings("args", logSafeArgs(finalArgs)),
		zap.String("working_dir", c.config.WorkingDir),
		zap.Bool("docker", willUseDocker))

	return cmd, willUseDocker, cidFile, nil
}

// loggerWriter bridges an io.Writer (one Write per line) to the per-server
// zap logger so launcher-pumped output lands in the same place as
// `mcpproxy upstream logs <name>` already shows.
type loggerWriter struct {
	primary  *zap.Logger
	fallback *zap.Logger
	// record, when set, keeps the child's own lines (not the banner) for
	// the error that reports a failed launch.
	record func(line string)
}

func newLoggerWriter(primary, fallback *zap.Logger) io.Writer {
	if primary == nil && fallback == nil {
		return io.Discard
	}
	return &loggerWriter{primary: primary, fallback: fallback}
}

func (w *loggerWriter) Write(p []byte) (int, error) {
	// One record per line: pumpLines already writes one line per call, and
	// the split keeps that shape for any other producer (one record per
	// child line is what `mcpproxy upstream logs` shows).
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		w.writeLine(strings.TrimRight(line, "\r"))
	}
	return len(p), nil
}

// writeLine records one child output line through the per-server logger.
// The child's text is the `message` FIELD of a constant-message record
// stamped child_output=true, never the record message (Spec 105 FR-007,
// internal/logs research D8 rule 1): the console encoder writes a message
// unescaped, so child text there could carry a record header or boundary,
// and a docker CLI failure names another server's container — the
// attributed reader withholds child-output records that mention a container
// (codex round 2).
func (w *loggerWriter) writeLine(line string) {
	if line == "" {
		return
	}
	// Issue #1158 (review round 2, investigation 3). This is the child
	// process's own stdout/stderr, written verbatim into
	// ~/.mcpproxy/logs/server-<name>.log — and that file is not local-only: it
	// is tailed by `mcpproxy upstream logs`, returned by the
	// `upstream_servers tail_log` MCP tool, and served over HTTP by
	// GET /api/v1/servers/{id}/logs. An upstream that echoes its own
	// configuration on startup ("connecting with token sk-live-…", a stack
	// trace quoting the request URL) therefore puts a credential on a REST
	// surface, and it is a credential mcpproxy itself handed the child.
	//
	// ScrubUpstreamText is the rule this exact class of string gets everywhere
	// else in the tree: text originated OUTSIDE mcpproxy's own structured
	// fields, with no enclosing key to judge it by, so both the name rule and
	// the value-shaped detector run. Ordinary child output is untouched by it.
	line = oauth.ScrubUpstreamText(line)
	if w.record != nil {
		for _, prefix := range []string{"[launcher stderr] ", "[launcher stdout] "} {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				w.record(rest)
			}
		}
	}
	switch {
	case w.primary != nil:
		w.primary.Info("launcher", zap.String("message", line), logs.ChildOutputField())
	case w.fallback != nil:
		w.fallback.Info("launcher", zap.String("message", line), logs.ChildOutputField())
	}
}

// launcherBeforeStopHook is a test seam run on a launcher failure path
// after c.mu is released and before handle.Stop. Nil in production.
var launcherBeforeStopHook func()

// launcherProbeDialer is the per-attempt dialer of the launcher's
// reachability probe; the gate wraps it.
var launcherProbeDialer = &net.Dialer{Timeout: 2 * time.Second}

// spawnLauncherAdmitted spawns the launcher child inside one admitted
// section of the instance's gate and registers it with the gate there. A
// child the gate refuses to track (retired during the section) is killed
// before this returns.
// launcherHandleWrapHook lets tests wrap the freshly spawned handle (to
// observe or fail Stop/Kill). Nil in production.
var launcherHandleWrapHook func(launcher.Handle) launcher.Handle

func (c *Client) spawnLauncherAdmitted(ctx context.Context, spec *launcher.Spec) (launcher.Handle, error) {
	gate := c.Gate()
	release, err := gate.Admit(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	handle, err := launcher.Spawn(ctx, spec, c.logger)
	if err != nil {
		return nil, err
	}
	observeLaunch(c.config.Name, "launcher")
	if wrap := launcherHandleWrapHook; wrap != nil {
		handle = wrap(handle)
	}
	// The handle's Kill reaches the whole tree on every platform: the
	// process group on Unix and the launcher's own Job Object on Windows
	// (core's Windows Job registry does not hold launcher children).
	proc, err := gate.TrackProcess(func() { _ = handle.Kill() })
	if err != nil {
		return nil, err
	}
	c.launcherProc = proc
	return handle, nil
}
