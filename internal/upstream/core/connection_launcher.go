package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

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
	// Every launch comes through here: a quarantined server's command runs
	// only for a connect the supervisor allowed under an inspection
	// exemption (WithQuarantineInspection).
	if c.config.Quarantined && !QuarantineInspection(ctx) {
		return errQuarantinedLaunch
	}

	if err := validateStdioConfig(c.config); err != nil {
		return fmt.Errorf("launcher config invalid: %w", err)
	}
	if c.config.URL == "" {
		return fmt.Errorf("launcher requires url for transport %q", c.transportType)
	}
	c.adoptLiveConfig()
	if c.launcherHandle != nil {
		// The child kept running for sign-in (DisconnectForReconnect left
		// it): connect to it. A fresh copy would be a different process,
		// and one that is its own authorization server would not know the
		// token the login just obtained from this one.
		c.launcherKeptForSignIn = false
		exited := false
		select {
		case <-c.launcherHandle.Done():
			exited = true
		default:
			if c.usesMXC() == c.RunsInMXC() {
				return nil
			}
			// The isolation mode changed to or from MXC since the child
			// started, so it has to start again.
		}
		// Its container may still run: remove it before the relaunch's
		// port check, without holding c.mu (connecting keeps another
		// connect out meanwhile). A disconnect meanwhile found nothing
		// to stop, so the relaunch must not start what it tore down.
		child := c.takeLauncherLocked()
		gen := c.teardownGen
		c.mu.Unlock()
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if exited {
			child.forget(stopCtx, c.logger, c.config.Name)
		} else {
			child.stop(stopCtx, c.logger, c.config.Name)
		}
		cancel()
		c.mu.Lock()
		if c.teardownGen != gen {
			return errLaunchAbandoned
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
	willUseDocker := !c.usesMXC() && isDockerRunCommand(c.config.Command, c.config.Args)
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

	// A child an earlier mcpproxy run left behind when it died (Unix: the
	// child runs in its own process group) still holds the port: stop it.
	c.reapOrphanedLauncherChild()

	// Something already answering on the URL is not our child: the child
	// would fail to bind, and the readiness probe would pass against the
	// other process, so mcpproxy would talk to a server it did not start.
	// Our own previous child may still be exiting: give it time to let go.
	if launcher.PortHeld(ctx, c.config.URL, c.Gate().DialContext(launcherProbeDialer.DialContext), launcherPortSettle) {
		return fmt.Errorf("%s already accepts connections from another process; stop that process or give this server a free port", c.launcherAddr())
	}

	c.runsInMXC.Store(false)
	cmd, isDocker, cidFile, err := c.buildLauncherCmd(ctx, willUseDocker)
	if err != nil {
		return fmt.Errorf("launcher build cmd: %w", err)
	}
	if release := c.mxcRelease; release != nil {
		c.mxcRelease = nil
		defer release()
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
	c.runsInMXC.Store(c.usesMXC())
	if cidFile != "" {
		env := cmd.Env // a DOCKER_HOST or DOCKER_CONTEXT in the server's env reaches the same daemon
		c.launcherDocker = func(ctx context.Context, args ...string) *exec.Cmd {
			d := c.newDockerCmd(ctx, args...)
			d.Env = env
			d.WaitDelay = time.Second // a killed shell or docker.exe wrapper can leave its child holding the output pipe
			return d
		}
	}
	c.recordLauncherChild(handle, cidFile)

	// Watch the child for unexpected exit during connect/steady-state. If
	// the launched process dies after Connect returns we want to react
	// fast (mark disconnected) instead of waiting for the transport's
	// keepalive to time out.
	go c.watchLauncher(handle)

	waitTimeout := c.config.LauncherWaitTimeout.Duration()
	if waitTimeout <= 0 {
		waitTimeout = config.DefaultLauncherWaitTimeout
	}

	c.logger.Info("waiting for upstream URL to become reachable",
		zap.String("server", c.config.Name),
		zap.String("address", c.launcherAddr()),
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
		err = c.launcherExitError(handle, " before "+c.launcherAddr()+" accepted connections")
		if c.usesMXC() {
			err = c.explainMXCFailure(err)
		}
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
		child := c.takeLauncherLocked()
		c.mu.Unlock()
		if hook := launcherBeforeStopHook; hook != nil {
			hook()
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		child.stop(stopCtx, c.logger, c.config.Name)
		cancel()
		c.mu.Lock()
		return fmt.Errorf("launcher wait-for-url: %w", err)
	}

	c.logger.Info("upstream URL is reachable",
		zap.String("server", c.config.Name),
		zap.String("address", c.launcherAddr()))
	return nil
}

// StartLauncherForSignIn starts the command of a launched server that is
// not connected, without connecting to it, and keeps it running for a login:
// the login reads the server's OAuth metadata from it, and the connect after
// the login uses it (DisconnectForReconnect). A no-op for other servers,
// while connected or connecting, and for a server that is disabled or
// quarantined: a login must never run a command nobody approved.
func (c *Client) StartLauncherForSignIn(ctx context.Context) error {
	if !c.config.Enabled || c.config.Quarantined || c.config.Command == "" ||
		transport.DetermineTransportType(c.config) == transportStdio {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connected || c.connecting || c.Gate().Retired() {
		return nil
	}
	if ctx.Err() != nil {
		// The sign-in ended (a logout) before its command was started.
		return context.Cause(ctx)
	}
	// connectWithLauncher releases c.mu while it stops a child that never
	// became reachable; connecting keeps a Connect out meanwhile.
	c.connecting = true
	defer func() { c.connecting = false }()
	if err := c.connectWithLauncher(ctx); err != nil {
		return &LaunchError{Err: fmt.Errorf("failed to launch local upstream: %w", err)}
	}
	c.launcherKeptForSignIn = true
	return nil
}

// launcherAddr is the host:port the launcher probes, for its errors and log
// lines. The configured URL is never quoted there: oauth.LogSafeURL keeps a
// bare user name, a value under an unrecognised parameter name and the
// fragment, and these errors become last_error (issue #2222).
func (c *Client) launcherAddr() string {
	if addr, err := launcher.ProbeAddr(c.config.URL); err == nil {
		return addr
	}
	return "the server url"
}

// errQuarantinedLaunch refuses to run the command of a quarantined server.
var errQuarantinedLaunch = errors.New("the server is quarantined: approve it before mcpproxy runs its command")

// errLaunchAbandoned ends a relaunch the client was disconnected during.
var errLaunchAbandoned = errors.New("the server was disconnected while its command was being restarted")

type quarantineInspectionKey struct{}

// WithQuarantineInspection marks a connect that may run a quarantined
// server's command: the supervisor's connect of a server it exempted for
// inspection.
func WithQuarantineInspection(ctx context.Context) context.Context {
	return context.WithValue(ctx, quarantineInspectionKey{}, true)
}

// QuarantineInspection reports whether ctx carries WithQuarantineInspection.
func QuarantineInspection(ctx context.Context) bool {
	ok, _ := ctx.Value(quarantineInspectionKey{}).(bool)
	return ok
}

// DisconnectForReconnect is Disconnect before a reconnect: a launched child
// kept running while the server waits for sign-in survives it, so the
// connect after the login reaches the process the login talked to.
// Everything else is torn down as by Disconnect.
func (c *Client) DisconnectForReconnect() error {
	return c.disconnect(true, nil)
}

// launchedChild is a launched child taken off the client to be stopped.
type launchedChild struct {
	handle  launcher.Handle
	cidFile string
	docker  DockerCommand
	proc    *dialgate.Process
}

// takeLauncherLocked detaches the launched child, if any, from the client;
// the caller stops it. c.mu must be held.
func (c *Client) takeLauncherLocked() launchedChild {
	l := launchedChild{handle: c.launcherHandle, cidFile: c.launcherCIDFile, docker: c.launcherDocker, proc: c.launcherProc}
	c.launcherHandle, c.launcherCIDFile, c.launcherDocker, c.launcherProc = nil, "", nil, nil
	c.launcherKeptForSignIn = false
	return l
}

// stop stops the child and forgets it. The gate tracks the child until it is
// reaped, so a retirement meanwhile kills it at once (Spec 116 PR4). The
// container of a `docker run` child goes first: stopping the docker client
// does not stop it, and the client exits with it.
func (l launchedChild) stop(ctx context.Context, logger *zap.Logger, server string) {
	if l.cidFile != "" && l.docker != nil {
		removeLaunchedContainer(ctx, l.docker, l.cidFile, logger, server)
	}
	if l.handle != nil {
		if err := l.handle.Stop(ctx); err != nil {
			logger.Warn("error stopping upstream child", zap.String("server", server), zap.Error(err))
			// Stop gave up (context expired) before the group was down: Kill
			// signals the recorded process group, which Handle.Kill guards
			// against a reused group number, so a descendant left behind by a
			// launcher that exited first is not orphaned (#1614).
			_ = l.handle.Kill()
		}
	}
	l.forget(ctx, logger, server)
}

// forget releases what the client held for a child that is gone, its
// container included: a docker client that died can leave it running, and
// one stopped while it created its container wrote the id only then. A
// cidfile whose container could not be checked stays for the sweep of the
// next start (reapLauncherRecord).
func (l launchedChild) forget(ctx context.Context, logger *zap.Logger, server string) {
	l.proc.Untrack()
	if l.cidFile == "" {
		return
	}
	if l.docker == nil || !removeLaunchedContainer(ctx, l.docker, l.cidFile, logger, server) {
		_ = os.Remove(l.cidFile)
	}
}

// launcherCIDPrefix starts the name of every launch's cidfile.
const launcherCIDPrefix = "mcpproxy-cid-"

// removeLaunchedContainer stops (docker stop, 3s grace) and removes the
// container a launch's own `docker run` wrote to cidFile; it does nothing
// until docker has written it. Anyone who can write the file (a container
// that mounts its directory) could name another container in it, so the
// container is touched only when Docker reports cidFile as the file it was
// created with: then it is this launch's, whatever its name or labels. Only
// the file name, random per launch, is compared: a docker CLI wrapper
// reports the path translated (WSL's docker behind a Windows docker.exe
// reports /mnt/c/...). A user's `docker run` carries no mcpproxy label,
// which is why the ownership-checked cleanups never find it. Records name
// the server only.
//
// The file is deleted once the answer is definite. keep reports a container
// whose state Docker could not tell (a deadline, a daemon that is down): its
// file stays, the only handle on it, so a later call can try again.
func removeLaunchedContainer(ctx context.Context, docker DockerCommand, cidFile string, logger *zap.Logger, server string) (keep bool) {
	b, _ := os.ReadFile(cidFile)
	cid := strings.TrimSpace(string(b))
	if cid == "" {
		return false
	}
	if !isFullContainerID(cid) {
		logger.Warn("the container id file of the server's command holds no container id; leaving containers alone", zap.String("server", server))
		_ = os.Remove(cidFile)
		return false
	}
	out, err := docker(ctx, "inspect", "--format", "{{.HostConfig.ContainerIDFile}}", cid).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && isNoSuchContainer(string(exitErr.Stderr)) {
			logger.Debug("the container of the server's command is gone", zap.String("server", server))
			_ = os.Remove(cidFile)
			return false
		}
		logger.Warn("could not check the container of the server's command; will try again", zap.String("server", server), zap.Error(err))
		return true
	}
	_ = os.Remove(cidFile)
	if filepath.Base(strings.TrimSpace(string(out))) != filepath.Base(cidFile) {
		logger.Warn("the container id file of the server's command names a container it did not start; leaving it alone", zap.String("server", server))
		return false
	}
	if err := docker(ctx, "stop", "--time", containerStopTimeout, cid).Run(); err != nil {
		logger.Warn("could not stop the container of the server's command", zap.String("server", server), zap.Error(err))
	} else {
		logger.Info("stopped the container of the server's command", zap.String("server", server))
	}
	// A `--rm` container is already gone; any other is removed here, or every
	// launch would leave one behind.
	if err := docker(ctx, "rm", "-f", cid).Run(); err != nil {
		logger.Debug("could not remove the container of the server's command", zap.String("server", server), zap.Error(err))
	}
	return false
}

// isFullContainerID reports whether s is a full container id (64 lowercase
// hex characters), the only thing docker writes to a cidfile.
func isFullContainerID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// watchLauncher reacts to an unexpected exit of the child of a connected
// server: it closes that connection and reports the exit, and the managed
// client's reconnect relaunches it. Nothing is done when the exit is
// expected (a disconnect stopped the child) or when another connect has
// replaced the child since.
func (c *Client) watchLauncher(handle launcher.Handle) {
	<-handle.Done()
	// Read before disconnect: it reports the output of this child, which a
	// relaunch would replace.
	exitErr := &LaunchError{Err: c.launcherExitError(handle, "")}
	c.mu.RLock()
	onExit := c.onLauncherExit
	c.mu.RUnlock()
	var report func(error)
	if onExit != nil {
		report = onExit()
	}
	if err := c.disconnect(false, handle); errors.Is(err, errNotCurrentChild) {
		return
	} else if err != nil {
		c.logger.Error("disconnect after unexpected child exit failed",
			zap.String("server", c.config.Name),
			zap.Error(err))
	}
	c.logger.Warn("upstream child exited unexpectedly, disconnected",
		zap.String("server", c.config.Name))
	if report != nil {
		report(exitErr)
	}
}

// errNotCurrentChild is returned by disconnect when the child it was asked to
// disconnect for no longer serves the client's connection.
var errNotCurrentChild = errors.New("launched child no longer serves the connection")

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
		// In the private launcher directory, not the shared temp directory,
		// which a launched `docker run` may well mount. "" (no data
		// directory) is the temp directory.
		dir := launcherRecordDir()
		if dir != "" && os.MkdirAll(dir, 0o700) != nil {
			dir = ""
		}
		if tmp, err := os.CreateTemp(dir, launcherCIDPrefix+"*.txt"); err == nil {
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
	workingDir := c.config.WorkingDir

	if c.usesMXC() {
		mxc, err := c.wrapWithMXC(ctx, envVars, true)
		if err != nil {
			return nil, false, "", err
		}
		c.mxcRelease = mxc.Release
		finalCommand, finalArgs, envVars, workingDir = mxc.Path, mxc.Args, mxc.Env, mxc.Dir
	} else if c.isolationManager != nil && c.isolationManager.ShouldIsolate(c.config) {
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
	if workingDir != "" {
		cmd.Dir = workingDir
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

// launcherPortSettle is how long a port must keep answering before it counts
// as held by another process (launcher.PortHeld).
var launcherPortSettle = 2 * time.Second

// launcherRecordDir holds the records of launched children for a later
// run's reaper, or is "" when no data directory is known.
func launcherRecordDir() string {
	dataDirMu.Lock()
	dir := dataDir
	dataDirMu.Unlock()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "launcher")
}

// launcherPIDFile is where the record of server's launched child is kept, or
// "" when no data directory is known.
func launcherPIDFile(server string) string {
	dir := launcherRecordDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, url.PathEscape(server)+".json")
}

// recordLauncherChild saves the record of the child just started, so a run
// that starts after this one dies can stop it (reapOrphanedLauncherChild).
// Where a crash cannot orphan the child (Windows) nothing is written. A
// record is not removed when the child stops: the reaper acts only on a dead
// owner and a child that is still the recorded process, so a stale record is
// harmless.
func (c *Client) recordLauncherChild(handle launcher.Handle, cidFile string) {
	path := launcherPIDFile(c.config.Name)
	rec, ok := launcher.RecordFor(handle.Pid())
	if path == "" || !ok {
		return
	}
	rec.CIDFile = cidFile
	b, _ := json.Marshal(rec)
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = os.WriteFile(path, b, 0o600)
	}
	if err != nil {
		c.logger.Debug("could not record the launched child",
			zap.String("server", c.config.Name), zap.Error(err))
	}
}

// reapOrphanedLauncherChild stops the child recorded for this server when the
// mcpproxy process that launched it is gone and the child still runs.
func (c *Client) reapOrphanedLauncherChild() {
	if path := launcherPIDFile(c.config.Name); path != "" {
		reapLauncherRecord(path, c.logger)
	}
}

// ReapOrphanedLaunchedChildren stops every launched child an earlier mcpproxy
// run on this data directory left running when it died, including those of
// servers since removed, disabled or no longer launched. Call it once at
// startup, after SetInstanceDataDir and before any server connects.
func ReapOrphanedLaunchedChildren(logger *zap.Logger) {
	dir := launcherRecordDir()
	if dir == "" {
		return
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, path := range paths {
		reapLauncherRecord(path, logger)
	}
}

// reapLauncherRecord applies the record at path (launcher.OrphanRecord.Reap)
// and removes it once spent. A record whose owner still runs is left alone:
// that process (this daemon, or the daemon a CLI command shares the data
// directory with) manages the child.
func reapLauncherRecord(path string, logger *zap.Logger) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var rec launcher.OrphanRecord
	_ = json.Unmarshal(b, &rec) // a record that does not parse is spent
	killed, spent := rec.Reap()
	server, _ := url.PathUnescape(strings.TrimSuffix(filepath.Base(path), ".json"))
	if killed {
		logger.Warn("stopped the server's command left running by an earlier mcpproxy run",
			zap.String("server", server),
			zap.Int("pid", rec.PID))
	}
	// The docker client is gone, but not its container: remove it too. The
	// record sits where a container mounting the directory could write it,
	// so only a cidfile of ours, in that same directory, is used.
	cidFile := rec.CIDFile
	if filepath.Dir(cidFile) != launcherRecordDir() || !strings.HasPrefix(filepath.Base(cidFile), launcherCIDPrefix) {
		cidFile = ""
	}
	if spent && cidFile != "" && reapLaunchedContainer(cidFile, logger, server) {
		return // keep the record: the next start tries again
	}
	if spent {
		_ = os.Remove(path)
	}
}

// reapLaunchedContainer removes the container named in cidFile, of a launch
// whose mcpproxy is gone, with the host's docker and environment, and
// reports whether the file must stay for a later try (removeLaunchedContainer).
func reapLaunchedContainer(cidFile string, logger *zap.Logger, server string) (keep bool) {
	b, _ := os.ReadFile(cidFile)
	if strings.TrimSpace(string(b)) == "" {
		_ = os.Remove(cidFile)
		return false
	}
	dockerBin, err := resolveDockerBinary(logger)
	if err != nil {
		logger.Warn("could not find docker to remove the container of the server's command left by an earlier mcpproxy run",
			zap.String("server", server), zap.Error(err))
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), dockerCleanupTimeout)
	defer cancel()
	hostDocker := func(ctx context.Context, args ...string) *exec.Cmd {
		d := exec.CommandContext(ctx, dockerBin, args...)
		d.WaitDelay = time.Second // a docker.exe wrapper's child can hold the output pipe
		return d
	}
	return removeLaunchedContainer(ctx, hostDocker, cidFile, logger, server)
}

// isNoSuchContainer reports Docker's "the container is gone" answer. A bare
// "no such" also matches a daemon that is down ("... connect: no such file or
// directory"), which says nothing about the container.
func isNoSuchContainer(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "no such container") || strings.Contains(s, "no such object")
}
