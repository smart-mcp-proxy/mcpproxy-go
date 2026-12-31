package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

// initialize performs MCP initialization handshake
func (c *Client) initialize(ctx context.Context) error {
	initRequest := mcp.InitializeRequest{}
	// Spec 058 FR-027: pinned to the newest LEGACY revision rather than
	// mcp.LATEST_PROTOCOL_VERSION, which mcp-go v1.0.0 redefined to 2026-07-28.
	// Sending the latest constant would have made the library upgrade alone
	// switch every upstream hop to the new protocol era, where Ping is a no-op
	// (so Spec-074 health probes stop proving liveness) and server-initiated
	// requests are gone (so roots-based workspace discovery cannot work).
	// Lifting this pin is a separate, separately verified change.
	initRequest.Params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
	initRequest.Params.ClientInfo = mcp.Implementation{
		Name:    "mcpproxy-go",
		Version: "1.0.0",
	}
	// Empty on purpose: what mcpproxy declares (elicitation, sampling, roots)
	// was set on the mcp-go client by relayOptions, and is kept by this merge.
	initRequest.Params.Capabilities = mcp.ClientCapabilities{}

	// Log request for trace debugging - use main logger for CLI debug mode
	if reqBytes, err := json.MarshalIndent(initRequest, "", "  "); err == nil {
		c.logger.Debug("🔍 JSON-RPC INITIALIZE REQUEST",
			zap.String("method", "initialize"),
			zap.String("formatted_json", string(reqBytes)))
	}

	initStart := time.Now()
	serverInfo, err := c.client.Initialize(ctx, initRequest)
	err = c.scrubSecretHeaders(err)
	if err != nil {
		// Log initialization failure to server-specific log
		if c.upstreamLogger != nil {
			// #1158: the transport error quotes the configured URL,
			// credentials and all, and this line is written to the per-server
			// log FILE which `upstream_servers tail_log` hands to any MCP
			// caller.
			c.upstreamLogger.Error("MCP initialize JSON-RPC call failed",
				logSafeErrorField(err))
		}

		// CRITICAL FIX: Additional cleanup for direct initialize() calls
		// This handles cases where initialize() is called independently
		if c.isDockerCommand {
			// Spec 105 D8: name a container here only with evidence — see
			// dockerContainerLogFields. c.containerName alone can be a
			// generated name never observed from Docker.
			fields := []zap.Field{zap.String("server", c.config.Name)}
			fields = append(fields, dockerContainerLogFields(c.containerID, c.containerName, c.containerOwner)...)
			fields = append(fields, logSafeErrorField(err))
			c.logger.Debug("Direct initialization failed for Docker command - cleanup may be handled by caller", fields...)
		}

		// Surface the useful context that the raw "context deadline exceeded"
		// swallows: how long we waited and whatever the child process wrote
		// to stderr before dying. Non-timeout errors pass through unchanged.
		if errors.Is(err, context.DeadlineExceeded) {
			waited := time.Since(initStart).Round(100 * time.Millisecond)
			// GH #1929: a remote upstream has no subprocess and no stderr, and
			// the stdio hint below sent users after a "help banner" when their
			// laptop had simply woken without a network. Name the host and
			// keep the typed deadline in the chain, so the failure stays a
			// network failure (IsNetworkError) for the retry policy.
			if c.transportType != transportStdio {
				// The wording deliberately avoids "did not respond to MCP
				// initialize": the diagnostics classifier reads that sentence
				// as the stdio handshake timeout, whatever the transport.
				return fmt.Errorf("%s did not answer the MCP initialize request within %s (network unreachable or upstream not answering); will retry: %w",
					c.initializeTimeoutTarget(), waited, err)
			}
			stderrBlock := c.formatRecentStderr()
			if stderrBlock != "" {
				return &childOutputError{msg: fmt.Sprintf("server did not respond to MCP initialize within %s (subprocess may have crashed or printed to stderr instead of stdout); recent stderr:\n%s", waited, stderrBlock)}
			}
			return fmt.Errorf("server did not respond to MCP initialize within %s and produced no stderr output (check that the command starts an MCP server and not a help banner)", waited)
		}

		// STDIO subprocess exited before completing the handshake: mcp-go reports
		// a closed transport / EOF on the pipe (not a typed exit error). Surface
		// the captured stderr so the user sees the real, often self-serviceable
		// cause (e.g. "Error: --brave-api-key is required") instead of a bare
		// "transport closed" that the diagnostics layer marks UNKNOWN. Gated to
		// stdio: initialize() is shared by HTTP/SSE transports, which have no
		// local subprocess and must keep their generic diagnostics. (MCP-1093 /
		// #599; stdio gate per Codex review on PR #606)
		if shouldEnrichStdioPrematureExit(c.transportType, err) {
			return enrichTransportClosedError(c.formatRecentStderr(), err)
		}

		return err
	}

	// Log response for trace debugging - use main logger for CLI debug mode
	if respBytes, err := json.MarshalIndent(serverInfo, "", "  "); err == nil {
		c.logger.Debug("🔍 JSON-RPC INITIALIZE RESPONSE",
			zap.String("method", "initialize"),
			zap.String("formatted_json", c.secretHeaders.Scrub(string(respBytes))))
	}

	// Spec 058 FR-027: the pin above controls what mcpproxy ASKS for; this
	// checks what it got. mcp-go accepts a modern answer to a legacy request —
	// initializeLegacy validates only mcp.IsValidProtocolVersion, which is true
	// for 2026-07-28, and then applies it — so a server answering with the
	// modern era would silently flip this hop to it, exactly the outcome the pin
	// exists to prevent (Ping stops sending anything, server-initiated requests
	// disappear).
	//
	// Rejecting restores the pre-bump contract rather than inventing one: under
	// mcp-go v0.57.0, 2026-07-28 was absent from ValidProtocolVersions, so this
	// same answer failed the handshake outright. A compliant server will not do
	// this — it must answer with a version the client can speak — so this fires
	// only for a genuinely misbehaving upstream.
	if negotiated := serverInfo.ProtocolVersion; mcp.IsModernProtocol(negotiated) {
		return fmt.Errorf("upstream answered MCP protocol version %s to a %s request; mcpproxy does not yet serve the 2026-07-28 era on the upstream hop (spec 058 FR-027)",
			negotiated, initRequest.Params.ProtocolVersion)
	}

	// Connect holds c.mu here, so the hook field is read directly.
	if err := c.latchSkillsAnnounced(serverInfo, c.onSkillsAnnounced); err != nil {
		return err
	}
	c.serverInfo = serverInfo
	c.capsUnknown.Store(false)
	// Spec 146 FR-001: connect holds c.mu, so the hook field is read directly;
	// the hook only queues the capture.
	if c.onInitialized != nil {
		c.onInitialized(c.config.Name, serverInfo.Instructions)
	}
	c.logger.Info("MCP initialization successful",
		zap.String("server_name", serverInfo.ServerInfo.Name),
		zap.String("server_version", serverInfo.ServerInfo.Version))

	// Log initialization success to server-specific log
	if c.upstreamLogger != nil {
		c.upstreamLogger.Info("MCP initialization completed successfully",
			zap.String("server_name", serverInfo.ServerInfo.Name),
			zap.String("server_version", serverInfo.ServerInfo.Version),
			zap.String("protocol_version", serverInfo.ProtocolVersion))
	}

	return nil
}

// enrichTransportClosedError builds the actionable error for a stdio subprocess
// that exited before completing the MCP initialize handshake, folding in the
// captured stderr tail so the UI banner and per-server logs show the real,
// often self-serviceable cause (e.g. a missing API key) instead of a bare
// "transport closed". It wraps the original cause with %w so callers can still
// errors.Is/As it. Pure (no receiver state) so the production enrichment path is
// unit-testable. (MCP-1093 / #599)
//
// Note: the child exit code is intentionally NOT surfaced here. On this failure
// path mcp-go has not reaped the process (no Wait), so ProcessState is unset and
// any exit code would be unreliable; the captured stderr is the actionable
// signal. Surfacing the exit code is a separate follow-up.
// shouldEnrichStdioPrematureExit reports whether an initialize() failure should
// be enriched as a stdio subprocess premature exit. The enrichment is stdio-
// specific (it describes a local "server process" and its stderr); HTTP/SSE
// transports share initialize() but have no subprocess, so a closed-transport
// error there must keep its generic diagnostics. (Codex review on PR #606)
// initializeTimeoutTarget names a remote upstream in an initialize-timeout
// error: its host[:port] only, never the path, query or userinfo, which can
// carry a credential (#1148).
func (c *Client) initializeTimeoutTarget() string {
	if c.config != nil {
		if u, err := url.Parse(c.config.URL); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return "upstream"
}

func shouldEnrichStdioPrematureExit(transportType string, err error) bool {
	return transportType == transportStdio && isTransportClosedErr(err)
}

func enrichTransportClosedError(stderrBlock string, cause error) error {
	if stderrBlock != "" {
		return &childOutputError{
			msg:   fmt.Sprintf("server process exited before completing the MCP initialize handshake; recent stderr:\n%s: %v", stderrBlock, cause),
			cause: cause,
		}
	}
	return fmt.Errorf("server process exited before completing the MCP initialize handshake and produced no stderr output (transport closed before the handshake): %w", cause)
}

// childOutputError is a connect error whose text re-emits the child
// process's own stderr (the recent-stderr buffer). It is the provenance the
// per-server log needs: a record that renders such an error carries child
// text and is stamped child_output=true (recordConnectionFailure), so the
// attributed reader (internal/logs, D8 rules 1 and 3) treats it exactly like
// the direct stderr record — on a `docker run` name collision that text
// names another server's container. It unwraps to its cause so errors.Is /
// errors.As keep working through the wrappers connectStdio and Connect add
// (Spec 105 FR-007, codex round 3).
type childOutputError struct {
	msg   string
	cause error
}

func (e *childOutputError) Error() string { return e.msg }
func (e *childOutputError) Unwrap() error { return e.cause }

// embedsChildOutput reports whether err, anywhere in its chain, re-emits the
// child's stderr.
func embedsChildOutput(err error) bool {
	var target *childOutputError
	return errors.As(err, &target)
}

// isTransportClosedErr reports whether an initialize() failure indicates the
// child process went away mid-handshake. mcp-go surfaces a premature stdio
// exit as a closed transport / EOF on the pipe rather than a typed exit error,
// so we match those shapes to distinguish "the process died" from a genuine
// malformed-handshake response. (MCP-1093 / #599)
func isTransportClosedErr(err error) bool {
	if errors.Is(err, io.EOF) {
		return true
	}
	lmsg := strings.ToLower(err.Error())
	return strings.Contains(lmsg, "transport closed") ||
		strings.Contains(lmsg, "broken pipe") ||
		strings.Contains(lmsg, "file already closed") ||
		strings.Contains(lmsg, "use of closed")
}

// notificationHandler handles the notifications of connection cl. GH #1968:
// log messages are bound to cl, the connection that received them, never to
// whichever connection is current when a delayed callback runs.
func (c *Client) notificationHandler(cl *client.Client) func(mcp.JSONRPCNotification) {
	return func(n mcp.JSONRPCNotification) {
		if n.Method == string(mcp.MethodNotificationMessage) {
			c.dispatchLog(cl, n)
			return
		}
		// A response-stream notification is stamped with the connection it
		// arrived on and the session generation current when it was read.
		c.dispatchStampedNotification(n, notificationStamp{cl: cl, gen: c.sessionGen.Load()})
	}
}

// currentNotificationStamp is the connection and session generation that are
// current now.
func (c *Client) currentNotificationStamp() notificationStamp {
	c.mu.RLock()
	cl := c.client
	c.mu.RUnlock()
	return notificationStamp{cl: cl, gen: c.sessionGen.Load()}
}

// dispatchStampedNotification routes a notification that arrived at stamp.
// A resources notification is admitted only while stamp is still current: one
// from a replaced connection or a re-initialized (retired) session is dropped
// (Spec 139 FR-025). Other notifications keep their routing unchanged.
func (c *Client) dispatchStampedNotification(n mcp.JSONRPCNotification, stamp notificationStamp) {
	switch n.Method {
	case string(mcp.MethodNotificationResourcesListChanged), mcp.MethodNotificationResourceUpdated:
		if !c.stampCurrent(stamp) {
			c.logger.Debug("dropping a resources notification from a retired upstream session",
				zap.String("server", c.config.Name), zap.String("method", n.Method))
			return
		}
	}
	if n.Method == mcp.MethodNotificationResourceUpdated {
		c.handleResourceUpdated(n, stamp)
		return
	}
	c.dispatchNotification(n)
}

// stampCurrent reports whether stamp is still the current connection and
// session. A retired instance (removed or replaced) has none, even with its
// connection still in place while it is torn down.
func (c *Client) stampCurrent(stamp notificationStamp) bool {
	return stamp.cl != nil && c.currentNotificationStamp() == stamp && !c.Gate().Retired()
}

// registerNotificationHandler registers a handler for MCP notifications.
// This should be called after client.Start() and initialize() succeed.
// It handles notifications/tools/list_changed to trigger reactive tool discovery.
func (c *Client) registerNotificationHandler() {
	if c.client == nil {
		c.logger.Debug("Skipping notification handler registration - client is nil",
			zap.String("server", c.config.Name))
		return
	}

	c.client.OnNotification(c.notificationHandler(c.client))

	// Log capability status after registration
	if c.serverInfo != nil && c.serverInfo.Capabilities.Tools != nil && c.serverInfo.Capabilities.Tools.ListChanged {
		c.logger.Debug("Server supports tool change notifications - registered handler",
			zap.String("server", c.config.Name))
	} else {
		c.logger.Debug("Server does not advertise tool change notifications support",
			zap.String("server", c.config.Name))
	}
}

// elicitationComplete handles notifications/elicitation/complete from either
// stream: it releases a relayed URL elicitation waiting for it and tells the
// managed client (a sign-in the server asked for). Neither blocks.
func (c *Client) elicitationComplete(n mcp.JSONRPCNotification) {
	c.urlElicitations.Complete(n)
	c.mu.RLock()
	callback := c.onElicitationComplete
	c.mu.RUnlock()
	if id, _ := n.Params.AdditionalFields["elicitationId"].(string); callback != nil && id != "" {
		callback(id)
	}
}

// dispatchNotification routes one upstream notification. mcp-go calls it for
// notifications on a request's response stream; the standalone GET stream of a
// streamable-HTTP upstream (GH #1910, list_changed_stream.go) calls it too.
func (c *Client) dispatchNotification(notification mcp.JSONRPCNotification) {
	switch notification.Method {
	case string(mcp.MethodNotificationToolsListChanged):
		c.handleToolsListChangedNotification()
	case string(mcp.MethodNotificationPromptsListChanged):
		c.handlePromptsListChangedNotification()
	case string(mcp.MethodNotificationResourcesListChanged):
		c.handleResourcesListChangedNotification()
	case string(mcp.MethodNotificationElicitationComplete):
		c.elicitationComplete(notification)
	case string(mcp.MethodNotificationProgress):
		c.progress.Dispatch(notification) // GH #1967
	default:
		// Ignore all other notifications. resources/updated never gets here:
		// it needs its stamp (dispatchStampedNotification).
	}
}

// clearCallRelays forgets the progress tokens and log receivers of every
// call in flight. The connection's log messages stop first, so its teardown
// neither registers new receivers nor uses the next connection's budget.
func (c *Client) clearCallRelays() {
	c.endConnLogs()
	c.progress.Clear()
}

// handleToolsListChangedNotification forwards a notifications/tools/list_changed
// signal to the onToolsChanged callback. serverInfo and the callback are read
// under the same RLock.
func (c *Client) handleToolsListChangedNotification() {
	c.logger.Info("Received tools/list_changed notification from upstream server",
		zap.String("server", c.config.Name))

	c.mu.RLock()
	serverInfo := c.serverInfo
	callback := c.onToolsChanged
	c.mu.RUnlock()

	if serverInfo != nil && serverInfo.Capabilities.Tools != nil && serverInfo.Capabilities.Tools.ListChanged {
		c.logger.Debug("Server advertised tools.listChanged capability",
			zap.String("server", c.config.Name))
	} else {
		c.logger.Warn("Received tools notification from server that did not advertise listChanged capability",
			zap.String("server", c.config.Name))
	}

	if callback != nil {
		callback(c.config.Name)
	} else {
		c.logger.Debug("No onToolsChanged callback set - notification ignored",
			zap.String("server", c.config.Name))
	}
}

// handleResourcesListChangedNotification forwards an upstream
// notifications/resources/list_changed (Spec 139 FR-025) to the
// onResourcesChanged callback; the runtime debounces and rebuilds.
func (c *Client) handleResourcesListChangedNotification() {
	c.mu.RLock()
	callback := c.onResourcesChanged
	c.mu.RUnlock()
	c.logger.Debug("Received resources/list_changed notification from upstream server",
		zap.String("server", c.config.Name))
	if callback != nil {
		callback(c.config.Name)
	}
}

// handlePromptsListChangedNotification mirrors handleToolsListChangedNotification
// for notifications/prompts/list_changed (F13). It only forwards the signal; the
// managed/manager/runtime layers debounce and re-aggregate.
func (c *Client) handlePromptsListChangedNotification() {
	c.logger.Info("Received prompts/list_changed notification from upstream server",
		zap.String("server", c.config.Name))

	c.mu.RLock()
	serverInfo := c.serverInfo
	callback := c.onPromptsChanged
	c.mu.RUnlock()

	if serverInfo != nil && serverInfo.Capabilities.Prompts != nil && serverInfo.Capabilities.Prompts.ListChanged {
		c.logger.Debug("Server advertised prompts.listChanged capability",
			zap.String("server", c.config.Name))
	} else {
		c.logger.Warn("Received prompts notification from server that did not advertise listChanged capability",
			zap.String("server", c.config.Name))
	}

	if callback != nil {
		callback(c.config.Name)
	} else {
		c.logger.Debug("No onPromptsChanged callback set - notification ignored",
			zap.String("server", c.config.Name))
	}
}

// Disconnect closes the connection
func (c *Client) Disconnect() error {
	return c.DisconnectWithContext(context.Background())
}

// DisconnectWithContext closes the connection with context timeout
func (c *Client) DisconnectWithContext(_ context.Context) error {
	return c.disconnect(false, nil)
}

// disconnect closes the connection. keepSignInChild keeps a launched child
// that runs for a sign-in, and its container (DisconnectForReconnect).
// onlyChild, when set, closes the connection only while that launched child
// serves it: if another connect replaced the child, or the client is not
// connected, nothing is done and errNotCurrentChild is returned. The check
// and the capture of what to tear down are one critical section, and the
// final state reset only applies while that connection is still the
// client's, so a successor is never torn down.
func (c *Client) disconnect(keepSignInChild bool, onlyChild launcher.Handle) error {
	// Step 1: Read state under lock, then release for I/O operations
	c.mu.Lock()
	if onlyChild != nil && (c.launcherHandle != onlyChild || !c.connected) {
		c.mu.Unlock()
		return errNotCurrentChild
	}
	if !keepSignInChild {
		c.teardownGen++ // a reconnect's disconnect must not abandon a relaunch
	}
	wasConnected := c.connected
	mcpClient := c.client
	isDocker := c.isDockerCommand
	containerID := c.containerID
	containerName := c.containerName
	containerOwner := c.containerOwner
	pgid := c.processGroupID
	processCmd := c.processCmd
	serverName := c.config.Name
	stdioProc := c.stdioProc
	c.stdioProc = nil
	keepChild := keepSignInChild && c.launcherKeptForSignIn && c.launcherHandle != nil
	var child launchedChild
	if !keepChild {
		child = c.takeLauncherLocked()
	}
	c.mu.Unlock()

	c.logger.Info("Disconnecting from upstream MCP server",
		zap.Bool("was_connected", wasConnected))

	// GH #1967, #1968: forget the progress tokens and log receivers of the
	// calls in flight now. A
	// call that registers while the teardown runs is removed when its
	// CallTool returns, like any other.
	c.clearCallRelays()

	// GH #1910: end the standalone GET stream before the transport closes.
	// c.mu is not held here, so the wait cannot block the listener's dispatch.
	c.stopListChangedStream(true)

	if c.upstreamLogger != nil {
		c.upstreamLogger.Info("Disconnecting from server",
			zap.Bool("was_connected", wasConnected))
	}

	// Step 2: Stop monitoring (these have their own locks)
	c.StopStderrMonitoring()
	c.StopProcessMonitoring()

	// The stdio child is this teardown's from here: the gate stops
	// tracking it BEFORE the close below reaps it (Spec 116 PR4, review
	// round 2). Once reaped, its process-group ID may be handed to an
	// unrelated process, which a retirement's kill must never signal. A
	// retirement before this line kills the group itself; after it, the
	// close and the force-kill below end the child, and the gate already
	// refuses every write to it.
	stdioProc.Untrack()

	// Step 3: Close the MCP client. For stdio this follows the MCP lifecycle:
	// it closes the server's stdin at once, waits, then (Unix) sends SIGTERM
	// and finally SIGKILL to the process.
	held := false
	if stdioProc != nil && !isDocker && pgid > 0 {
		release, ok := holdProcessID(pgid) // before the close reaps it: step 5 may still signal its PID
		defer release()
		held = ok
	}
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		if mcpClient != nil {
			c.logger.Debug("Attempting graceful MCP client close",
				zap.String("server", serverName))
			mcpClient.Close()
		}
	}()

	// Step 4: A Docker container gets the same order: stop it only if closing
	// its stdin did not end it.
	exited := isDocker && stdioProc != nil && c.containerExitsWithin(containerID, stdinCloseGrace, closeDone)
	if isDocker && !exited && !keepChild {
		c.logger.Debug("Disconnecting Docker command, attempting container cleanup",
			zap.String("server", serverName),
			zap.Bool("has_container_id", containerID != ""))

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), dockerCleanupTimeout)
		defer cleanupCancel()

		if containerID != "" {
			// containerID is only ever set alongside containerOwner, once
			// trackCidfileContainer or the name-recovery fallback verified
			// ownership (Spec 105 D8) — safe to name here.
			c.logger.Debug("Cleaning up Docker container by ID",
				zap.String("server", serverName),
				zap.String("container_id", containerID),
				containerOwnerField(containerOwner))
			c.killDockerContainerWithContext(cleanupCtx)
		} else if containerName != "" {
			// containerName alone (containerID empty here) is the GENERATED
			// canonical name, never read back from Docker — not evidence a
			// container by that name is ours (Spec 105 D8), so the record
			// names the server only. killDockerContainerByNameWithContext
			// still re-verifies ownership via ContainerMutator before it
			// ever stops anything.
			c.logger.Debug("Cleaning up Docker container by name",
				zap.String("server", serverName))
			c.killDockerContainerByNameWithContext(cleanupCtx, containerName)
		} else {
			c.logger.Debug("No container ID or name, using pattern-based cleanup",
				zap.String("server", serverName))
			c.killDockerContainerByCommandWithContext(cleanupCtx)
		}
	}

	// Step 5: Wait for the close, which lets the subprocess exit cleanly.
	if stdioProc != nil && !isDocker && pgid > 0 {
		select {
		case <-closeDone:
		case <-time.After(stdinCloseGrace):
			select {
			case <-closeDone: // both were ready: the child is reaped, nothing left to ask
			default:
				// Windows has no SIGTERM: ask the process tree to exit in its place,
				// unless its PID could not be held and may be another process's.
				if held {
					requestProcessTreeExit(pgid)
				}
			}
		}
	}
	gracefulCloseSucceeded := false
	select {
	case <-closeDone:
		c.logger.Debug("MCP client closed gracefully",
			zap.String("server", serverName))
		gracefulCloseSucceeded = mcpClient != nil
	case <-time.After(mcpClientCloseTimeout):
		c.logger.Warn("MCP client close timed out",
			zap.String("server", serverName),
			zap.Duration("timeout", mcpClientCloseTimeout))
	}

	// Step 6: Force kill process group only if graceful close failed
	// For non-Docker stdio processes that didn't exit gracefully
	if !gracefulCloseSucceeded && !isDocker && pgid > 0 {
		c.logger.Info("Graceful close failed, force killing process group",
			zap.String("server", serverName),
			zap.Int("pgid", pgid))

		if err := killProcessGroup(pgid, processCmd, c.logger, serverName); err != nil {
			c.logger.Error("Failed to kill process group",
				zap.String("server", serverName),
				zap.Int("pgid", pgid),
				zap.Error(err))
		}

		// Also try direct process kill as last resort
		if processCmd != nil && processCmd.Process != nil {
			if err := processCmd.Process.Kill(); err != nil {
				c.logger.Debug("Direct process kill failed (may already be dead)",
					zap.String("server", serverName),
					zap.Error(err))
			}
		}
	}

	// Step 6b: Release the platform process-group resource regardless of
	// how the close went. No-op on Unix. On Windows this terminates the
	// Job Object (reaching grandchildren mcp-go's Close never touches —
	// it only kills the immediate cmd.exe) and drops its registry entry;
	// without it, a graceful close leaked the Job handle and left
	// EOF-ignoring node.exe/python.exe trees alive until mcpproxy exited.
	// processCmd (captured in Step 1) identifies OUR process, so a PID
	// that Windows has already handed to a newer connection is left alone.
	if !isDocker && pgid > 0 {
		releaseProcessGroup(pgid, processCmd, c.logger, serverName)
	}

	// Step 7: Stop any locally-launched HTTP/SSE upstream. We do this
	// AFTER closing the MCP client — the child should see the network
	// transport go away first, giving it a clean shutdown signal before
	// we send SIGTERM.
	if hook := disconnectAfterReapHook; hook != nil {
		hook()
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	child.stop(stopCtx, c.logger, serverName)
	stopCancel()

	// Step 8: Update state under lock, unless a connect has replaced the
	// connection of the child this disconnect was for.
	c.mu.Lock()
	if onlyChild == nil || c.client == mcpClient {
		c.client = nil
		c.serverInfo = nil
		c.connected = false
		c.authStrategy.Store("")
		c.cachedTools = nil
		c.processGroupID = 0
		c.processCmd = nil
		if !keepChild {
			c.containerID = ""
			c.containerOwner = ""
		}
	}
	c.mu.Unlock()

	// Step 9: release the per-server log sink (issue #1266). Every
	// teardown path — RemoveServer, ShutdownAll, a reconnect — comes
	// through here, and this is the last line this Disconnect writes to it.
	// lumberjack reopens the file on the next write, so a server that
	// reconnects logs on exactly as before; a server that is gone stops
	// holding a file handle (and, on Windows, the file itself) for the life
	// of the process.
	c.closeUpstreamLog()

	c.logger.Debug("Disconnect completed successfully",
		zap.String("server", serverName))
	return nil
}

// closeUpstreamLog syncs and closes the upstream log sink, if the logger has
// one. Safe to call repeatedly: the sink reopens itself on the next write.
func (c *Client) closeUpstreamLog() {
	if c.upstreamLogger != nil {
		_ = c.upstreamLogger.Sync()
	}
	if c.upstreamLogCloser != nil {
		c.upstreamLogSinkMu.Lock()
		defer c.upstreamLogSinkMu.Unlock()
		if err := c.upstreamLogCloser.Close(); err != nil {
			c.logger.Debug("Failed to close upstream log sink", zap.Error(err))
		}
	}
}

// disconnectAfterReapHook is a test seam run by DisconnectWithContext after
// the stdio child was closed (and so reaped) or killed. Nil in production.
var disconnectAfterReapHook func()
