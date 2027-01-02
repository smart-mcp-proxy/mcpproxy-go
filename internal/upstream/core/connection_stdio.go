package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/client"
	uptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
	"go.uber.org/zap"
)

// packageRunnerNoArgs lists commands that behave as "runner for a package
// named on the command line" — invoking them with no args prints help and
// exits, which manifests downstream as an opaque "context deadline exceeded"
// on MCP initialize. We fail fast instead.
var packageRunnerNoArgs = map[string]string{
	"uvx":  "the Python package to run (e.g. [\"obsidian-mcp\"])",
	"npx":  "the npm package to run (e.g. [\"-y\", \"some-mcp-server\"])",
	"pipx": "the subcommand and package (e.g. [\"run\", \"obsidian-mcp\"])",
}

// validateStdioConfig runs cheap pre-flight checks on a stdio server
// configuration before launching a subprocess. Separated out so it can be
// unit-tested without exercising the full connection path.
func validateStdioConfig(cfg *config.ServerConfig) error {
	if cfg.Command == "" {
		return fmt.Errorf("no command specified for stdio transport")
	}
	if len(cfg.Args) == 0 {
		if hint, ok := packageRunnerNoArgs[cfg.Command]; ok {
			// Attributed with WrapError rather than left to the classifier's
			// free-text fallback. This is mcpproxy's OWN pre-spawn verdict —
			// no subprocess has run, so nothing here can be a child's stderr —
			// which makes it the kind of structured signal the retry policy is
			// allowed to park a server on (diagnostics.ParkableCode, GH #1145).
			return diagnostics.WrapError(diagnostics.ConfigInvalidCommand,
				fmt.Errorf("server %q: command %q has no args — %s is required", cfg.Name, cfg.Command, hint))
		}
	}
	return nil
}

// connectStdio establishes a stdio transport connection to an MCP server
func (c *Client) connectStdio(ctx context.Context) error {
	if err := validateStdioConfig(c.config); err != nil {
		return err
	}

	// Validate working directory if specified
	if err := validateWorkingDir(c.config.WorkingDir); err != nil {
		// Log warning to both main logger and server-specific logger
		c.logger.Error("Invalid working directory for stdio server",
			zap.String("server", c.config.Name),
			zap.String("working_dir", c.config.WorkingDir),
			zap.Error(err))

		if c.upstreamLogger != nil {
			c.upstreamLogger.Error("Server startup failed due to invalid working directory",
				zap.String("working_dir", c.config.WorkingDir),
				zap.Error(err))
		}

		return fmt.Errorf("invalid working directory for server %s: %w", c.config.Name, err)
	}

	// Build environment variables using secure environment manager
	// This ensures PATH includes proper discovery even when launched via Launchd
	envVars := c.envManager.BuildSecureEnvironment()

	// Add server-specific environment variables (these are already included via envManager,
	// but this ensures any additional runtime variables are included)
	for k, v := range c.config.Env {
		found := false
		for i, envVar := range envVars {
			if strings.HasPrefix(envVar, k+"=") {
				envVars[i] = fmt.Sprintf("%s=%s", k, v) // Override existing
				found = true
				break
			}
		}
		if !found {
			envVars = append(envVars, fmt.Sprintf("%s=%s", k, v)) // Add new
		}
	}

	// For Docker commands, add --cidfile to capture container ID for proper cleanup
	args := c.config.Args
	var cidFile string

	// Check if this will be a Docker command (either explicit or through isolation)
	c.adoptLiveConfig()
	useMXC := c.usesMXC()
	c.runsInMXC.Store(false)
	willUseDocker := !useMXC && isDockerRunCommand(c.config.Command, args)
	if !willUseDocker && c.isolationManager != nil {
		willUseDocker = c.isolationManager.ShouldIsolate(c.config)
	}

	if willUseDocker {
		// CRITICAL: Acquire per-server lock to prevent concurrent container creation
		// This prevents race conditions when multiple goroutines try to reconnect the same server
		lock := globalContainerLock.Lock(c.config.Name)
		defer lock.Unlock()

		c.logger.Debug("Docker command detected, setting up container ID tracking",
			zap.String("server", c.config.Name),
			zap.String("command", c.config.Command),
			zap.Strings("original_args", logSafeArgs(args)))

		// CRITICAL: Clean up any existing containers first to prevent duplicates
		// This makes container creation idempotent and safe to call multiple times
		if err := c.ensureNoExistingContainers(ctx); err != nil {
			c.logger.Error("Failed to ensure no existing containers",
				zap.String("server", c.config.Name),
				zap.Error(err))
			// Continue anyway - we'll try to create the container
		}

		// Create temp file for container ID
		tmpFile, err := os.CreateTemp("", "mcpproxy-cid-*.txt")
		if err == nil {
			cidFile = tmpFile.Name()
			tmpFile.Close()
			// Remove the file first to avoid Docker's "file exists" error
			os.Remove(cidFile)

			c.logger.Debug("Container ID file setup complete",
				zap.String("server", c.config.Name),
				zap.String("cid_file", cidFile))
		} else {
			c.logger.Error("Failed to create container ID file",
				zap.String("server", c.config.Name),
				zap.Error(err))
		}
	}

	// Determine final command and args based on isolation settings
	var finalCommand string
	var finalArgs []string
	workingDir := c.config.WorkingDir

	if useMXC {
		mxc, err := c.wrapWithMXC(ctx, envVars, false)
		if err != nil {
			return err
		}
		defer mxc.Release()
		finalCommand, finalArgs, envVars, workingDir = mxc.Path, mxc.Args, mxc.Env, mxc.Dir
		c.isDockerCommand = false
	} else if c.isolationManager != nil && c.isolationManager.ShouldIsolate(c.config) { // Check if Docker isolation should be used
		c.logger.Info("Docker isolation enabled for server",
			zap.String("server", c.config.Name),
			zap.String("original_command", c.config.Command))

		// Use Docker isolation. On resolution to a verified absolute executable
		// this direct-execs the docker binary (no shell wrap); otherwise it falls
		// back to a login-shell wrap. dockerShellWrapped selects the matching
		// cidfile helper.
		var dockerShellWrapped bool
		var dockerDir string
		c.probeDockerSpawn(ctx, envVars)
		finalCommand, finalArgs, dockerShellWrapped, dockerDir = c.setupDockerIsolation(c.config.Command, args)
		c.isDockerCommand = true

		// Prepend the docker bundle dir to the child PATH so the spawned docker
		// can exec its sibling credential helper / tooling on a registry pull
		// (#715). No-op when docker did not resolve to an absolute path.
		envVars = prependDockerDirToPath(envVars, dockerDir)

		// Add cidfile to the Docker command if we have one
		if cidFile != "" {
			if dockerShellWrapped {
				finalArgs = c.insertCidfileIntoShellDockerCommand(finalArgs, cidFile)
			} else {
				finalArgs = c.insertCidfileIntoDockerArgs(finalArgs, cidFile)
			}
		}
	} else if isDirectDockerRun := isDockerRunCommand(c.config.Command, args); isDirectDockerRun {
		// USER-SUPPLIED `docker run …` upstream (config.Command IS `docker`).
		// Inject env vars as -e flags, then reuse the SAME resolve→spawn decision
		// as the isolation path (resolveDockerSpawn) so this path also direct-execs
		// the resolved ABSOLUTE docker binary instead of shell-wrapping bare
		// `docker` — the GH #696 / MCP-2868 fix. Previously this branch always
		// called wrapWithUserShell("docker", …), which failed with
		// `command not found: docker` on a default Docker Desktop macOS install.
		c.isDockerCommand = true

		argsToWrap := args
		if len(c.config.Env) > 0 {
			argsToWrap = c.injectEnvVarsIntoDockerArgs(args, c.config.Env)
			c.logger.Debug("Injected env vars into direct docker command",
				zap.String("server", c.config.Name),
				zap.Int("env_count", len(c.config.Env)),
				zap.Strings("modified_args", logSafeArgs(argsToWrap)))
		}

		var dockerShellWrapped bool
		var dockerDir string
		finalCommand, finalArgs, dockerShellWrapped, dockerDir = c.resolveDockerSpawn(argsToWrap)

		// Prepend the docker bundle dir to the child PATH so the spawned docker
		// can exec its sibling credential helper / tooling on a registry pull
		// (#715). No-op when docker did not resolve to an absolute path.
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
		// Plain (non-docker) stdio command. Use shell wrapping for environment
		// inheritance. This fixes issues when mcpproxy is launched via Launchd and
		// doesn't inherit the user's shell environment (PATH customizations from
		// .bashrc, .zshrc, etc.).
		finalCommand, finalArgs = c.wrapWithUserShell(c.config.Command, args)
		c.isDockerCommand = false

		// Native sandbox isolation (MCP-34.3): when the resolved mode is
		// "sandbox", re-exec the shell-wrapped command through the mcpproxy
		// sandbox wrapper, which applies Landlock + rlimits before exec. Stdin/
		// stdout passthrough is preserved (no mux). Non-Linux / unavailable
		// kernels degrade to unconfined inside wrapWithSandbox.
		if c.isolationManager != nil && c.isolationManager.ResolveMode(c.config) == config.IsolationModeSandbox {
			var extraEnv []string
			finalCommand, finalArgs, extraEnv = c.wrapWithSandbox(finalCommand, finalArgs)
			envVars = append(envVars, extraEnv...)
		}
	}

	// Upstream transport with working directory support and process group management
	var stdioTransport *uptransport.Stdio
	if workingDir != "" {
		// CRITICAL FIX: Use enhanced CommandFunc with process group management for proper cleanup
		commandFunc := createEnhancedWorkingDirCommandFunc(c, workingDir, c.logger)
		stdioTransport = uptransport.NewStdioWithOptions(finalCommand, envVars, finalArgs,
			uptransport.WithCommandFunc(commandFunc))
	} else {
		// CRITICAL FIX: Use enhanced CommandFunc even without working directory to ensure process groups
		commandFunc := createEnhancedWorkingDirCommandFunc(c, "", c.logger)
		stdioTransport = uptransport.NewStdioWithOptions(finalCommand, envVars, finalArgs,
			uptransport.WithCommandFunc(commandFunc))
	}

	// Spec 116 PR4 (FR-023a): the mcp-go transport is wrapped by the
	// instance's gate, so a retired instance sends no request or
	// notification on the child's stdin.
	c.client = client.NewClient(dialgate.WrapTransport(c.Gate(), stdioTransport), c.relayOptions()...)

	// Log final stdio configuration for debugging
	c.logger.Debug("Initialized stdio transport",
		zap.String("server", c.config.Name),
		zap.String("final_command", finalCommand),
		zap.Strings("final_args", logSafeArgs(finalArgs)),
		zap.String("original_command", c.config.Command),
		zap.Strings("original_args", logSafeArgs(args)),
		zap.String("working_dir", c.config.WorkingDir),
		zap.Bool("docker_isolation", c.isDockerCommand))

	// Start the stdio transport (this spawns the child, Docker included) in
	// one admitted section of the instance's gate, together with the
	// process-group (Windows: Job Object) registration and its tracking by the
	// gate (Spec 116 PR4, FR-023, FR-025a). A retired instance launches
	// nothing; a launch that was admitted before retirement is registered
	// before Retire returns, and Retire kills it.
	//
	// The child runs under the gate's context rather than the connect
	// context, so it keeps running when the connect context is short-lived
	// and is cancelled when the instance is retired.
	//
	// The process group ID is extracted IMMEDIATELY after Start() succeeds,
	// not after initialize() below. A restart/disconnect that interrupts an
	// in-progress handshake (slow npx download, bulk-add contention, a
	// timeout) previously left processGroupID at its zero value the whole time
	// initialize() was running, so the init-failure cleanup path a few lines
	// down (`if c.processGroupID > 0 { killProcessGroup(...) }`) silently did
	// nothing and the spawned process (and on Windows, everything IT spawns)
	// leaked. The later extraction below is now just a no-op (its own
	// `if c.processGroupID <= 0` guard) for the normal success path.
	if err := c.startStdioAdmitted(ctx); err != nil {
		return fmt.Errorf("failed to start stdio client: %w", err)
	}
	c.runsInMXC.Store(useMXC)

	// CRITICAL FIX: Enable stderr monitoring IMMEDIATELY after starting the process
	// This ensures we capture startup errors (like missing API keys) even if
	// initialization fails with timeout. Previously, stderr monitoring started
	// after successful initialization, so early errors were never logged.
	c.stderr = stdioTransport.Stderr()
	if c.stderr != nil {
		c.StartStderrMonitoring()
		c.logger.Debug("Started early stderr monitoring to capture startup errors",
			zap.String("server", c.config.Name))
	}

	// IMPORTANT: Perform MCP initialize() handshake for stdio transports as well,
	// so c.serverInfo is populated and tool discovery/search can proceed.
	// Use the caller's context with timeout to avoid hanging.
	if err := c.initialize(ctx); err != nil {
		if useMXC {
			err = c.explainMXCFailure(err)
		}

		// CRITICAL FIX: Cleanup Docker containers when initialization fails
		// This prevents container accumulation when servers timeout during startup
		if c.isDockerCommand {
			// Spec 105 D8: name a container here only with evidence — see
			// dockerContainerLogFields. c.containerName alone can be a
			// generated name never observed from Docker.
			fields := []zap.Field{zap.String("server", c.config.Name)}
			fields = append(fields, dockerContainerLogFields(c.containerID, c.containerName, c.containerOwner)...)
			fields = append(fields, zap.Error(err))
			c.logger.Warn("Initialization failed for Docker command - cleaning up container", fields...)

			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), dockerCleanupTimeout)
			defer cleanupCancel()

			// Try to cleanup using container name first, then ID, then pattern matching
			if c.containerName != "" {
				c.logger.Debug("Attempting container cleanup by name after init failure")
				if success := c.killDockerContainerByNameWithContext(cleanupCtx, c.containerName); success {
					c.logger.Info("Successfully cleaned up container by name after initialization failure")
				}
			} else if c.containerID != "" {
				c.logger.Debug("Attempting container cleanup by ID after init failure")
				c.killDockerContainerWithContext(cleanupCtx)
			} else {
				c.logger.Debug("Attempting container cleanup by pattern matching after init failure")
				c.killDockerContainerByCommandWithContext(cleanupCtx)
			}
		}

		// CRITICAL FIX: Also cleanup process groups to prevent zombie processes on initialization failure
		if c.processGroupID > 0 {
			c.logger.Warn("Initialization failed - cleaning up process group to prevent zombie processes",
				zap.String("server", c.config.Name),
				zap.Int("pgid", c.processGroupID))

			if err := killProcessGroup(c.processGroupID, c.processCmd, c.logger, c.config.Name); err != nil {
				c.logger.Error("Failed to clean up process group after initialization failure",
					zap.String("server", c.config.Name),
					zap.Int("pgid", c.processGroupID),
					zap.Error(err))
			}
			c.processGroupID = 0
		}
		// Do not re-prefix with another "MCP initialize failed" — the
		// inner error from initialize() already carries a human-readable
		// message. Attach just the transport-level context (command that
		// was launched and whether Docker isolation was in effect) so
		// users can tell from one log line whether to look at the host
		// command or the Docker layer.
		//
		// Report the RESOLVED command actually exec'd (finalCommand), not
		// c.config.Command. For a Docker-isolated server config.Command is
		// always "docker", so reporting it made a successful direct-exec of an
		// absolute path (e.g. /Applications/Docker.app/.../docker, #696) look
		// identical in the error to a bare-`docker` spawn — actively
		// misdirecting diagnosis. finalCommand is the real argv[0]: an absolute
		// path on direct-exec, or the login shell on the shell-wrap fallback.
		return fmt.Errorf("stdio transport (command=%q, docker_isolation=%t): %w",
			finalCommand, c.isDockerCommand, err)
	}

	// CRITICAL FIX: Extract underlying process from mcp-go transport for lifecycle management
	if c.processCmd != nil && c.processCmd.Process != nil {
		c.logger.Info("Successfully captured process from stdio transport for lifecycle management",
			zap.String("server", c.config.Name),
			zap.Int("pid", c.processCmd.Process.Pid))

		if c.processGroupID <= 0 {
			c.processGroupID = extractProcessGroupID(c.processCmd, c.logger, c.config.Name)
		}
		if c.processGroupID > 0 {
			c.logger.Info("Process group ID tracked for cleanup",
				zap.String("server", c.config.Name),
				zap.Int("pgid", c.processGroupID))
		}
	} else {
		// Try to access the process via reflection as a fallback
		c.logger.Debug("Attempting to extract process from stdio transport via reflection",
			zap.String("server", c.config.Name),
			zap.String("transport_type", fmt.Sprintf("%T", stdioTransport)))

		transportValue := reflect.ValueOf(stdioTransport)
		if transportValue.Kind() == reflect.Pointer {
			transportValue = transportValue.Elem()
		}

		if transportValue.IsValid() {
			for _, fieldName := range []string{"cmd", "process", "proc", "Cmd", "Process", "Proc"} {
				field := transportValue.FieldByName(fieldName)
				if field.IsValid() && field.CanInterface() {
					if cmd, ok := field.Interface().(*exec.Cmd); ok && cmd != nil {
						c.processCmd = cmd
						c.logger.Info("Successfully extracted process from stdio transport for lifecycle management",
							zap.String("server", c.config.Name),
							zap.Int("pid", c.processCmd.Process.Pid))

						c.processGroupID = extractProcessGroupID(cmd, c.logger, c.config.Name)
						if c.processGroupID > 0 {
							c.logger.Info("Process group ID tracked for cleanup",
								zap.String("server", c.config.Name),
								zap.Int("pgid", c.processGroupID))
						}
						break
					}
				}
			}
		}

		if c.processCmd == nil {
			c.logger.Warn("Could not extract process from stdio transport - will use alternative process tracking",
				zap.String("server", c.config.Name),
				zap.String("transport_type", fmt.Sprintf("%T", stdioTransport)))

			// For Docker commands, we can still monitor via container ID and docker ps
			if c.isDockerCommand {
				c.logger.Info("Docker command detected - will monitor via container health checks",
					zap.String("server", c.config.Name))
			}
		}
	}

	// Note: stderr monitoring was already started earlier (right after Start())
	// to capture startup errors before initialization completes

	// Start process monitoring if we have the process reference OR it's a Docker command
	if c.processCmd != nil {
		c.logger.Debug("Starting process monitoring with extracted process reference",
			zap.String("server", c.config.Name))
		c.StartProcessMonitoring()
	} else if c.isDockerCommand {
		c.logger.Debug("Starting Docker container health monitoring without process reference",
			zap.String("server", c.config.Name))
		c.StartProcessMonitoring() // This will handle Docker-specific monitoring
	}

	// Enable Docker logs monitoring and track container ID if we have a container ID file
	if cidFile != "" {
		// Use the same monitoring context as other goroutines
		go c.monitorDockerLogsWithContext(c.stderrMonitoringCtx, cidFile)
		// Also read container ID for cleanup purposes
		go c.readContainerIDWithContext(c.stderrMonitoringCtx, cidFile)
	}

	// Register notification handler for tools/list_changed
	c.registerNotificationHandler()

	return nil
}

// wrapWithUserShell wraps a command with the user's login shell to inherit
// the full interactive environment. This is a thin wrapper around
// shellwrap.WrapWithUserShell — the canonical implementation now lives in
// internal/shellwrap so the security scanner can share it.
//
// The client-scoped debug log (with server name) is retained here for
// continuity with historical log output.
func (c *Client) wrapWithUserShell(command string, args []string) (shellCommand string, shellArgs []string) {
	shellCommand, shellArgs = shellwrap.WrapWithUserShell(c.logger, command, args)
	c.logger.Debug("Wrapping command with user shell for full environment inheritance",
		zap.String("server", c.config.Name),
		zap.String("original_command", command),
		zap.Strings("original_args", logSafeArgs(args)),
		zap.String("shell", shellCommand))
	return shellCommand, shellArgs
}

// shellescape is retained as a package-local alias for backward
// compatibility with existing tests (internal/upstream/core/shell_test.go).
// It delegates to shellwrap.Shellescape.
func shellescape(s string) string {
	return shellwrap.Shellescape(s)
}

// hasCommand checks if a command is available in PATH
func hasCommand(command string) bool {
	_, err := exec.LookPath(command)
	return err == nil
}

// validateWorkingDir checks if the working directory exists and is accessible
// Returns error if directory doesn't exist or isn't accessible
func validateWorkingDir(workingDir string) error {
	if workingDir == "" {
		// Empty working directory is valid (uses current directory)
		return nil
	}

	fi, err := os.Stat(workingDir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("working directory does not exist: %s", workingDir)
		}
		return fmt.Errorf("cannot access working directory %s: %w", workingDir, err)
	}

	if !fi.IsDir() {
		return fmt.Errorf("working directory path is not a directory: %s", workingDir)
	}

	return nil
}

// createWorkingDirCommandFunc creates a custom CommandFunc that sets the working directory
func createWorkingDirCommandFunc(workingDir string) uptransport.CommandFunc {
	return func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, command, args...)
		cmd.Env = env

		// Set working directory if specified
		if workingDir != "" {
			cmd.Dir = workingDir
		}

		return cmd, nil
	}
}

// createEnhancedWorkingDirCommandFunc creates a custom CommandFunc with process group management
func createEnhancedWorkingDirCommandFunc(client *Client, workingDir string, logger *zap.Logger) uptransport.CommandFunc {
	return createProcessGroupCommandFunc(client, workingDir, logger)
}

// stdioLaunchHook is a test seam run inside the admitted launch section,
// after the child started and before its process group is registered with
// the gate (T4.11). Nil in production.
var stdioLaunchHook func()

// startStdioAdmitted starts c.client (a stdio transport) inside one admitted
// section of the gate: the start, the process-group / Job registration and
// the gate's tracking of the child happen together, or not at all. A child
// the gate refuses to track (it was retired during the section) is killed
// before this returns.
func (c *Client) startStdioAdmitted(ctx context.Context) error {
	gate := c.Gate()
	release, err := gate.Admit(ctx)
	if err != nil {
		return err
	}
	defer release()

	if err := c.client.Start(gate.Context()); err != nil {
		return err
	}
	if c.processCmd == nil || c.processCmd.Process == nil {
		return nil
	}
	if c.isDockerCommand {
		observeLaunch(c.config.Name, "docker")
	} else {
		observeLaunch(c.config.Name, "stdio")
	}
	if hook := stdioLaunchHook; hook != nil {
		hook()
	}
	pgidAssigned, err := assignStdioProcessTree(c.processCmd, c.logger, c.config.Name)
	if err != nil {
		// FR-025a (review round 2): a child that cannot be contained (on
		// Windows, no Job Object) is killed inside the admitted section and
		// the start fails. Left running, its descendants would survive a
		// retirement that can only reach the immediate process. On Windows
		// a grandchild forked before this point is outside reach either
		// way; CREATE_SUSPENDED (T093b) closes that window.
		cmd := c.processCmd
		killProcessTreeNow(startedProcessGroupID(cmd), cmd)
		c.processGroupID = 0
		release()
		_ = c.client.Close()
		return fmt.Errorf("contain stdio child: %w", err)
	}
	c.processGroupID = pgidAssigned
	if c.processGroupID <= 0 {
		// The child may already be dead (a retirement during the section
		// cancelled the gate context, which kills the immediate child):
		// its group, and the descendants in it, still need the kill.
		c.processGroupID = startedProcessGroupID(c.processCmd)
	}
	pgid, cmd := c.processGroupID, c.processCmd
	proc, err := gate.TrackProcess(func() { killProcessTreeNow(pgid, cmd) })
	if err != nil {
		// Retired while the section ran: TrackProcess already killed the
		// group. Leave the section, then reap the child through the
		// transport's own Close so no zombie is left behind. The recorded
		// group ID is cleared first (review round 4): once the child is
		// reaped the number can be handed out again, and Connect's failure
		// cleanup would otherwise signal it unchecked.
		c.processGroupID = 0
		release()
		_ = c.client.Close()
		if hook := stdioRetiredCloseHook; hook != nil {
			hook(c)
		}
		return err
	}
	c.stdioProc = proc
	return nil
}

// stdioRetiredCloseHook is a test seam run after the transport's Close
// reaped a child the retired gate refused to track (review round 4). Nil in
// production.
var stdioRetiredCloseHook func(*Client)

// launchObserver is a test seam told about every process a launch section
// started (Spec 116 PR4, T4.1): it proves a retired instance launched
// nothing, even a child the gate would kill at once. Nil in production.
var launchObserver atomic.Pointer[func(server, kind string)]

func observeLaunch(server, kind string) {
	if fn := launchObserver.Load(); fn != nil {
		(*fn)(server, kind)
	}
}

// SetLaunchObserverForTest installs the launch observer and returns a
// restore func. Test-only.
func SetLaunchObserverForTest(fn func(server, kind string)) (restore func()) {
	prev := launchObserver.Swap(&fn)
	return func() { launchObserver.Store(prev) }
}

// SetStdioLaunchHookForTest installs the stdio launch-section test seam
// (T4.11) and returns a restore func. Test-only.
func SetStdioLaunchHookForTest(fn func()) (restore func()) {
	prev := stdioLaunchHook
	stdioLaunchHook = fn
	return func() { stdioLaunchHook = prev }
}

// assignStdioProcessTree contains the just-started stdio child: on Unix it
// reads the process group the child leads; on Windows it assigns the child
// to a Job Object and fails when it cannot (Spec 116 PR4, FR-025a). A
// variable so a test can make containment fail on any platform.
var assignStdioProcessTree = assignProcessTree
