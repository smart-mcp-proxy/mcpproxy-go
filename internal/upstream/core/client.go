package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientrelay"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/headerfwd"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/progressrelay"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
	proxytransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Client implements basic MCP client functionality without state management
type Client struct {
	id     string
	config *config.ServerConfig
	// noBrowser: this client opens no browser (GH #2282). Set on the
	// transient client of a login that asked for none (`auth login
	// --no-browser`); the long-lived client never has it.
	noBrowser atomic.Bool
	// authURLPrinter, when set, is given the full authorization URL when a
	// flow could not open a browser, in place of the redacted line printed
	// to stdout. The standalone `auth login` sets it: its terminal is the
	// user's, and a redacted URL cannot be opened.
	authURLPrinter func(authURL string)
	// exposePrompts mirrors config.ExposePrompts but can be updated without a
	// reconnect (PR #973 review, P2): config itself is set once in NewClient
	// and never reassigned, so ListPrompts/GetPrompt would otherwise keep
	// enforcing whatever ExposePrompts value was in effect when the
	// connection was created even after a config hot-reload. Updated via
	// SetExposePrompts, mirroring managed.Client's cfg pointer swap.
	exposePrompts atomic.Pointer[bool]
	// exposeResources mirrors config.ExposeResources (Spec 139), pushed with
	// SetExposeResources like exposePrompts.
	exposeResources atomic.Pointer[bool]
	// exposeSkills is the live per-server expose_skills value (Spec 125),
	// pushed with SetExposeSkills like exposePrompts.
	exposeSkills atomic.Pointer[bool]
	globalConfig *config.Config
	// oauthCallbackBase is the live global oauth_callback_base_url (issue
	// #2253), pushed by SetDefaultOAuthCallbackBaseURL on a hot reload;
	// nil until the first push, when globalConfig's value applies.
	oauthCallbackBase atomic.Pointer[string]
	storage           *storage.BoltDB
	logger            *zap.Logger

	// Upstream server specific logger for debugging
	upstreamLogger *zap.Logger
	// upstreamLogCloser releases upstreamLogger's file sink. Disconnect
	// closes it (issue #1266); the sink reopens on the next write, so a
	// reconnecting server logs on as before. nil for console (CLI) loggers.
	upstreamLogCloser io.Closer
	// upstreamLogSinkMu orders OAuth log writes against closing the sink
	// (GH #1827 review): retiredDropCore writes under the read lock and
	// re-checks retirement; closeUpstreamLog closes under the write lock.
	upstreamLogSinkMu sync.RWMutex

	// MCP client and server info
	client     *client.Client
	serverInfo *mcp.InitializeResult

	// Environment manager for stdio transport
	envManager *secureenv.Manager

	// Secret resolver for keyring/env placeholder expansion
	secretResolver *secret.Resolver

	// Isolation manager for Docker isolation
	isolationManager *IsolationManager

	// liveConfig is the newest global config (SetGlobalConfig), nil until the
	// first push. launchConfig is the one the current launch uses, and
	// isolationManager belongs to it. Both change only under c.mu, in
	// adoptLiveConfig, so one launch never mixes two configs.
	liveConfig   atomic.Pointer[config.Config]
	launchConfig *config.Config

	// mxcRelease ends the hold on the working_dir of a launcher server that
	// starts in MXC. Set by buildLauncherCmd, called by connectWithLauncher.
	mxcRelease func()
	// runsInMXC says whether the last started process runs in MXC. Atomic,
	// because the server list reads it while Connect holds c.mu.
	runsInMXC atomic.Bool

	// Connection state protection
	mu         sync.RWMutex
	connected  bool
	connecting bool // Prevent concurrent connection attempts

	// authStrategy holds the name of the HTTP/SSE auth strategy the current
	// connection was established with (see AuthStrategy). Atomic rather than
	// under c.mu because Connect holds c.mu for the whole attempt — an OAuth
	// flow can take minutes — and the server-list projection must be able to
	// read it without waiting on that.
	authStrategy atomic.Value

	// OAuth progress tracking (separate mutex to prevent reentrant deadlock)
	oauthMu            sync.RWMutex
	oauthInProgress    bool
	oauthCompleted     bool
	lastOAuthTimestamp time.Time

	// SSE request serialization (prevent concurrent requests on SSE transport)
	// SSE transport has limitations with concurrent requests - responses can get lost
	// when multiple requests are in-flight simultaneously
	sseRequestMu sync.Mutex

	// sessionGate keeps requests off the mcp-go client while a session
	// re-initialize rewrites its protocol state (see ReinitializeSession).
	sessionGate sessionGate
	// sessionGen counts session re-initializes (see SessionGeneration).
	sessionGen atomic.Uint64
	// capsUnknown is set when a session re-initialize failed or was refused
	// after it had already changed the session: serverInfo then describes a
	// session that no longer exists, so resource requests are refused until
	// a connect or re-initialize publishes the current capabilities.
	capsUnknown atomic.Bool

	// retryAfter collects the `Retry-After` hints this upstream's HTTP/SSE
	// responses carry. mcp-go flattens a 429 into an error string long before
	// the connection state machine sees it, so the hint is captured by a
	// RoundTripper installed under the MCP client and read back here via
	// RetryAfterDeadline (#1040).
	//
	// It is a generation pointer, not a fixed recorder: each connect attempt
	// swaps in a fresh one (beginRetryAfterGeneration). Transports built for an
	// earlier attempt keep the recorder they captured at construction, so a
	// request still in flight on a superseded client cannot write into the
	// current attempt's slate — and the current attempt starts empty by
	// construction rather than by racing a Clear.
	retryAfter atomic.Pointer[proxytransport.RetryAfterRecorder]

	// forwardPolicy supplies the LIVE client-header forwarding policy (Spec 112
	// R6). The managed client installs a closure over its atomically swapped
	// config, so allowlist edits and the global switch apply without a
	// reconnect. Only the provider function is stored here: no header names or
	// values live on the client (FR-011). Unset means nothing is forwarded.
	forwardPolicy atomic.Pointer[func() headerfwd.Policy]

	// calls holds the tool calls in flight, so an upstream request that does
	// not arrive on a call's own stream can be relayed to its client
	// (client_relay.go).
	calls inflightCalls
	// relayInFlight limits the upstream requests being answered at a time.
	relayInFlight clientrelay.InFlight
	// rootsChangedSendTimeout overrides rootsChangedTimeout (tests only).
	rootsChangedSendTimeout time.Duration
	// urlElicitations routes the upstream's URL elicitation completions.
	urlElicitations clientrelay.URLElicitations

	// progress maps the progress tokens this client minted for its calls in
	// flight to the MCP client sessions that asked for progress (GH #1967).
	progress progressrelay.Registry
	// logs is the log relay state of the current connection (GH #1968,
	// log_relay.go); nil while there is none.
	logs atomic.Pointer[connLogs]
	// requestObserver records every relayed request (activity log).
	requestObserver atomic.Pointer[func(clientrelay.Event)]

	// Transport type and stderr access (for stdio)
	transportType string
	stderr        io.Reader

	// Cached tools list from successful immediate call
	cachedTools []mcp.Tool

	// monitoringMu serializes the stderr/process monitoring lifecycle methods
	// (Start*/Stop*Monitoring). Connect (StartStderrMonitoring) and Disconnect
	// (StopStderrMonitoring) can run concurrently on the same client during a
	// reconcile-vs-shutdown overlap, racing the ctx/cancel/WaitGroup fields
	// below (notably WG.Add vs WG.Wait). This mutex makes start and stop
	// mutually exclusive. It is never held across c.mu.
	monitoringMu sync.Mutex

	// Stderr monitoring. stderrMonitoringDone is a per-cycle channel closed by
	// the monitor goroutine when it exits; Stop waits on it instead of a reused
	// sync.WaitGroup, so an abandoned (timed-out) wait never races a later
	// Start's counter. All three fields are written only under monitoringMu.
	stderrMonitoringCtx    context.Context
	stderrMonitoringCancel context.CancelFunc
	stderrMonitoringDone   chan struct{}

	// Ring buffer of recent stderr lines from the subprocess.
	// Populated by monitorStderr; surfaced in initialize failure messages so
	// users don't have to hunt through server logs to see why the child
	// process never responded.
	recentStderrMu sync.Mutex
	recentStderr   []string

	// Process monitoring (for stdio transport)
	processCmd           *exec.Cmd
	processGroupID       int // Process group ID for proper cleanup
	processMonitorCtx    context.Context
	processMonitorCancel context.CancelFunc
	processMonitorDone   chan struct{}

	// Docker container tracking
	containerID     string
	containerOwner  string // com.mcpproxy.server label read back when containerID was verified (Spec 105 D9)
	containerName   string // Store container name for cleanup via docker container commands
	isDockerCommand bool

	// Local launcher tracking — only populated when this Client is using
	// HTTP/SSE/streamable-HTTP transport AND ServerConfig.Command is set.
	// In that mode mcpproxy spawns the upstream process before connecting,
	// and owns its lifecycle via the handle below. Stdio servers leave
	// these fields nil — they spawn through mcp-go's stdio transport.
	launcherHandle  launcher.Handle
	launcherCIDFile string
	// launcherDocker runs the docker CLI of a `docker run` child the way it
	// was launched, for stopping its container.
	launcherDocker DockerCommand
	// launcherProc is the launched child registered with the gate (Spec 116
	// PR4). Guarded by mu like the two fields above.
	launcherProc *dialgate.Process
	// onLauncherExit is told when the launched child of a connected server
	// exits on its own (see SetOnLauncherExit, watchLauncher). Guarded by mu.
	onLauncherExit func() func(err error)
	// onSSEStreamLost is told when the event stream of a legacy SSE server
	// ends on its own; sseLostClient and sseLostErr say whose stream did and
	// why (see sse_stream.go). Guarded by mu.
	onSSEStreamLost func() func(err error)
	sseLostClient   *client.Client
	sseLostErr      error
	// launcherKeptForSignIn marks the launched child as kept running after
	// a connect that ended waiting for sign-in. Guarded by mu.
	launcherKeptForSignIn bool
	// teardownGen counts disconnects, so a connect that released mu can tell
	// it was disconnected meanwhile. Guarded by mu.
	teardownGen uint64

	// Notification callback for tools/list_changed
	onToolsChanged func(serverName string)
	// onElicitationComplete runs for every notifications/elicitation/complete
	// with the elicitation id, after any relay to the client that asked.
	onElicitationComplete func(elicitationID string)

	// Notification callback for prompts/list_changed (F13)
	onPromptsChanged func(serverName string)
	// onResourcesChanged runs for an admitted (current-session)
	// notifications/resources/list_changed (Spec 139 FR-025).
	onResourcesChanged func(serverName string)
	// onResourceUpdated runs for an admitted notifications/resources/updated
	// (SetOnResourceUpdatedCallback).
	onResourceUpdated func(uri string, session uint64, current func() bool)
	// onSessionReinitialized runs after a session re-initialize succeeded on
	// the current connection (Spec 139: the resource inventory is rebuilt for
	// the new session).
	onSessionReinitialized func(serverName string)
	// onSkillsAnnounced records, synchronously and before the handshake that
	// announced the skills extension is published, that this server served
	// skills (Spec 139 FR-017). It must not call back into this client: on
	// connect it runs with c.mu held.
	onSkillsAnnounced func(serverName string) error
	// onInitialized receives the instructions of every successful initialize
	// on the current connection (Spec 146 FR-001). It may run with c.mu
	// held, so it must not block or call back into this client.
	onInitialized func(serverName, instructions string)
	// skillsSeen latches, for this client's lifetime, that some handshake
	// announced the skills extension: the server's plain resources stay out
	// even if a later session drops the extension, whatever the persisted
	// marker says.
	skillsSeen atomic.Bool
	// skillsUndurable is set while a handshake announced skills but the
	// marker could not be written: every later handshake retries the write,
	// whatever it announces, and fails until it succeeds.
	skillsUndurable atomic.Bool

	// gate is the instance's retirement barrier (Spec 116 PR4, FR-022). It is
	// created with the client and shared by every transport, OAuth helper and
	// launch the client starts; the managed client retires it when the
	// upstream manager unregisters the instance. A client that is never
	// retired (the CLI client, a transient helper without SetGate) keeps an
	// open gate. Read through Gate(); replaced only by SetGate before use.
	gate atomic.Pointer[dialgate.Gate]

	// issuerSource is set with the OAuth refresher; signInRefused is why the
	// last check of the stored sign-in against its authorization server
	// refused it, nil when it passed (Spec 135). A deferred sign-in reports
	// it as its reason.
	issuerSource  atomic.Pointer[issuerSource]
	signInRefused atomic.Pointer[error]

	// binding is the committed credential binding of the view this instance
	// was built for (Spec 116 PR2b). Read through CredentialBinding(); set
	// only by SetCredentialBinding before use.
	binding atomic.Pointer[commitview.CredentialBinding]

	// dockerInit is dockerHasInit's answer for the spawn in progress.
	dockerInit bool
	// dockerOtherDaemon is dockerRunMayUseOtherDaemon's answer for the spawn in progress.
	dockerOtherDaemon bool

	// stdioProc is the stdio child registered with the gate (FR-025a), so a
	// normal Disconnect can hand it back to its own teardown. Guarded by mu.
	stdioProc *dialgate.Process

	// listen is the standalone GET stream of a streamable-HTTP upstream that
	// advertises tools.listChanged (GH #1910, list_changed_stream.go). Guarded
	// by listenMu, never by mu: Connect holds mu while it starts one.
	// listenClient is the connection the stream belongs to; nil once it was
	// released, so a racing re-initialize starts nothing for it.
	listenMu     sync.Mutex
	listen       *listChangedStream
	listenClient *client.Client

	// unresolvedSecrets, when non-nil, names secret references in the URL,
	// headers or OAuth settings that could not be resolved when this client
	// was built (release QA F9). Connect, sign-in and token refresh refuse
	// with it before any HTTP request. Set once in NewClientWithOptions; a
	// restart builds a new client and resolves again.
	unresolvedSecrets *UnresolvedSecretError

	// unresolvedOAuthClient says which static OAuth client fields did not
	// resolve when this client was built, whatever the transport; nil when no
	// resolver ran (issue #2396).
	unresolvedOAuthClient *oauth.UnresolvedClientCredentials

	// secretHeaders masks the configured headers whose value came from a
	// secret reference, by provenance (issue #2396). Set once in
	// NewClientWithOptions; nil when there are none.
	secretHeaders *oauth.SecretHeaders
}

// scrubSecretHeaders removes secret-backed header values from an error mcp-go
// returned. The transport wrapper already cleaned everything that crossed it;
// this covers the errors mcp-go itself builds from a decoded result (an
// unknown content type is quoted, for example).
func (c *Client) scrubSecretHeaders(err error) error {
	return headerfwd.ScrubErrorFunc(err, c.secretHeaders.Scrubber())
}

// expandHeaderSecrets resolves the secret references in headers in place and
// returns, per header, the values they resolved to. A header that fails keeps
// its original text and is reported under the same field path
// ExpandStructSecretsCollectErrors uses.
func expandHeaderSecrets(ctx context.Context, r *secret.Resolver, headers map[string]string) ([]secret.SecretExpansionError, map[string][]string) {
	var errs []secret.SecretExpansionError
	resolved := map[string][]string{}
	for name, original := range headers {
		expanded, values, err := r.ExpandSecretRefsWithValues(ctx, original)
		if err != nil {
			errs = append(errs, secret.SecretExpansionError{
				FieldPath: fmt.Sprintf("Headers[%s]", name), Reference: original, Err: err})
			continue
		}
		if len(values) > 0 {
			headers[name] = expanded
			resolved[name] = values
		}
	}
	return errs, resolved
}

// UnresolvedSecrets returns the refusal for unresolved secret references in
// the fields sent to the upstream, or nil.
func (c *Client) UnresolvedSecrets() error {
	if c.unresolvedSecrets == nil {
		return nil
	}
	return c.unresolvedSecrets
}

// UnresolvedOAuthCredentials reports which static OAuth client fields still
// hold an unresolved secret reference. Unlike UnresolvedSecrets it covers
// stdio servers too: one with a URL can hold an OAuth token, and its logout
// needs the answer. ok is false when no resolver ran.
func (c *Client) UnresolvedOAuthCredentials() (unresolved oauth.UnresolvedClientCredentials, ok bool) {
	if c == nil || c.unresolvedOAuthClient == nil {
		return oauth.UnresolvedClientCredentials{}, false
	}
	return *c.unresolvedOAuthClient, true
}

// NewClient creates a new core MCP client
func NewClient(id string, serverConfig *config.ServerConfig, logger *zap.Logger, logConfig *config.LogConfig, globalConfig *config.Config, storage *storage.BoltDB, secretResolver *secret.Resolver) (*Client, error) {
	return NewClientWithOptions(id, serverConfig, logger, logConfig, globalConfig, storage, false, secretResolver)
}

// NewClientWithOptions creates a new core MCP client with additional options
func NewClientWithOptions(id string, serverConfig *config.ServerConfig, logger *zap.Logger, logConfig *config.LogConfig, globalConfig *config.Config, storage *storage.BoltDB, cliDebugMode bool, secretResolver *secret.Resolver) (*Client, error) {
	// Deep-copy the config so expansion never mutates the caller's value (FR-004).
	// ExpandStructSecretsCollectErrors resolves ${env:...} and ${keyring:...} refs in
	// every string field of ServerConfig and its nested structs (IsolationConfig, OAuthConfig)
	// without an explicit per-field allowlist (FR-001 / US2).
	resolvedServerConfig := config.CopyServerConfig(serverConfig)
	var unresolved *UnresolvedSecretError
	var unresolvedOAuthClient *oauth.UnresolvedClientCredentials
	var secretHeaders *oauth.SecretHeaders
	if secretResolver != nil {
		ctx := context.Background()
		// Headers are expanded apart from the rest, so that the values their
		// references resolve to are recorded for masking (issue #2396).
		headers := resolvedServerConfig.Headers
		resolvedServerConfig.Headers = nil
		errs := secretResolver.ExpandStructSecretsCollectErrors(ctx, resolvedServerConfig)
		resolvedServerConfig.Headers = headers
		headerErrs, headerSecrets := expandHeaderSecrets(ctx, secretResolver, headers)
		errs = append(errs, headerErrs...)
		secretHeaders = oauth.NewSecretHeaders(headerSecrets)
		// Only an HTTP-family server sends its URL, headers and OAuth
		// settings; a stdio server's copies of those fields are never used.
		// Decided on the resolved copy, exactly as Connect decides.
		overHTTP := proxytransport.DetermineTransportType(resolvedServerConfig) != proxytransport.TransportStdio
		oauthClient := oauth.UnresolvedClientCredentialsFromExpansion(errs)
		unresolvedOAuthClient = &oauthClient
		for _, e := range errs {
			if secret.IsPolicyDenial(e.Err) {
				pe := policyExpansionError(serverConfig.Name, e)
				logger.Warn("Secret policy refused upstream configuration",
					zap.String("server", serverConfig.Name),
					zap.String("field", e.FieldPath),
					zap.String("reason", pe.Public))
				return nil, pe
			}
			// Log the references only, never the field's value (release QA
			// F9): the value may hold literal credentials around them.
			var refNames []string
			for _, ref := range secret.FindSecretRefs(e.Reference) {
				refNames = append(refNames, ref.Original)
			}
			// A provider error can contain private details. Log only a known
			// diagnostic code, even when the error wraps a recognized cause.
			reason := zap.Skip()
			if code := secret.KeyringReadReason(e.Err); code != "" {
				reason = zap.String("reason", code)
			}
			logger.Error("Failed to resolve secret reference",
				zap.String("server", serverConfig.Name),
				zap.String("field", e.FieldPath),
				zap.Strings("references", refNames),
				zap.Bool("blocks_connection", overHTTP && wireSecretField(e.FieldPath)),
				reason,
				zap.String("help", "Add the secret (mcpproxy secrets set <name>, or the Web UI), then restart the server"))
		}
		if overHTTP {
			unresolved = unresolvedWireSecrets(serverConfig.Name, errs, func(ref secret.Ref) error {
				_, err := secretResolver.Resolve(ctx, ref)
				return err
			})
		}
	}

	c := &Client{
		id:                    id,
		config:                resolvedServerConfig,
		globalConfig:          globalConfig,
		launchConfig:          globalConfig,
		storage:               storage,
		secretResolver:        secretResolver, // Store resolver for future use
		unresolvedSecrets:     unresolved,
		unresolvedOAuthClient: unresolvedOAuthClient,
		secretHeaders:         secretHeaders,
		logger: logger.With(
			zap.String("upstream_id", id),
			zap.String("upstream_name", serverConfig.Name),
		),
	}
	c.exposePrompts.Store(resolvedServerConfig.ExposePrompts)
	c.exposeResources.Store(resolvedServerConfig.ExposeResources)
	c.exposeSkills.Store(resolvedServerConfig.ExposeSkills)
	c.retryAfter.Store(proxytransport.NewRetryAfterRecorder())
	g := dialgate.New()
	g.SetLogger(logger, serverConfig.Name)
	c.gate.Store(g)

	// Create secure environment manager
	var envConfig *secureenv.EnvConfig
	if globalConfig != nil && globalConfig.Environment != nil {
		envConfig = globalConfig.Environment
	} else {
		envConfig = secureenv.DefaultEnvConfig()
	}

	// Enable PATH enhancement for Docker and other tools when using stdio transport
	// This helps with Launchd scenarios where PATH is minimal
	if serverConfig.Command != "" {
		// Create a copy of the config to avoid modifying the original
		envConfigCopy := *envConfig
		envConfigCopy.EnhancePath = true
		// MCP-2769: opt-in proxy env forwarding to spawned stdio upstreams.
		if globalConfig != nil {
			envConfigCopy.ForwardProxyEnv = globalConfig.ForwardProxyEnv
		}
		envConfig = &envConfigCopy
	}

	// Add server-specific environment variables
	// IMPORTANT: Use resolvedServerConfig.Env which has secrets expanded
	if len(resolvedServerConfig.Env) > 0 {
		serverEnvConfig := *envConfig
		if serverEnvConfig.CustomVars == nil {
			serverEnvConfig.CustomVars = make(map[string]string)
		} else {
			customVars := make(map[string]string)
			for k, v := range serverEnvConfig.CustomVars {
				customVars[k] = v
			}
			serverEnvConfig.CustomVars = customVars
		}

		for k, v := range resolvedServerConfig.Env {
			serverEnvConfig.CustomVars[k] = v
		}
		envConfig = &serverEnvConfig
	}

	c.envManager = secureenv.NewManager(envConfig)

	// Initialize isolation manager for Docker isolation
	if globalConfig != nil && globalConfig.DockerIsolation != nil {
		c.isolationManager = NewIsolationManager(globalConfig.DockerIsolation)
	}

	// Create upstream server logger if provided
	if logConfig != nil {
		var upstreamLogger *zap.Logger
		var upstreamLogCloser io.Closer
		var err error

		// Use CLI logger for debugging or regular logger for daemon mode
		if cliDebugMode {
			upstreamLogger, err = logs.CreateCLIUpstreamServerLogger(logConfig, serverConfig.Name)
		} else {
			upstreamLogger, upstreamLogCloser, err = logs.NewUpstreamServerLogger(logConfig, serverConfig.Name)
		}

		if err != nil {
			logger.Warn("Failed to create upstream server logger",
				zap.String("server", serverConfig.Name),
				zap.Bool("cli_debug_mode", cliDebugMode),
				zap.Error(err))
		} else {
			c.upstreamLogger = upstreamLogger
			c.upstreamLogCloser = upstreamLogCloser
			if logConfig.Level == "trace" && cliDebugMode {
				c.upstreamLogger.Debug("TRACE LEVEL ENABLED - All JSON-RPC frames will be logged to console",
					zap.String("server", serverConfig.Name))
			}
		}
	}

	return c, nil
}

// SetGlobalConfig sets the global config that the next launch takes its
// isolation from. A running process keeps the isolation it started with.
func (c *Client) SetGlobalConfig(cfg *config.Config) { c.liveConfig.Store(cfg) }

// adoptLiveConfig makes a launch use the newest isolation settings, also when
// it is an automatic reconnect of the same client. c.mu must be held.
func (c *Client) adoptLiveConfig() {
	cfg := c.liveConfig.Load()
	if cfg == nil || cfg == c.launchConfig {
		return
	}
	c.launchConfig = cfg
	c.isolationManager = nil
	if cfg.DockerIsolation != nil {
		c.isolationManager = NewIsolationManager(cfg.DockerIsolation)
	}
}

// IsConnected returns whether the client is currently connected
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

// Ping issues the MCP-standard lightweight liveness check (`ping`) to the
// upstream server. It is used by the managed client's health loop as a cheap
// replacement for re-listing every tool just to confirm the connection is
// alive (spec 074, FR-001). Returns an error if the client is not connected or
// the request fails so the caller can classify and drive reconnection.
func (c *Client) Ping(ctx context.Context) error {
	c.mu.RLock()
	client := c.client
	c.mu.RUnlock()

	if !c.IsConnected() || client == nil {
		return fmt.Errorf("client not connected")
	}

	// Spec 058: mcp-go deprecated Ping because the RPC was removed in protocol
	// 2026-07-28, where it returns success WITHOUT sending anything — a health
	// probe that always passes is worse than none, since it reports a dead
	// upstream as healthy.
	//
	// This remains a real probe today only because the upstream handshake is
	// pinned to the legacy era (FR-027, connection_lifecycle.go). Lifting that
	// pin MUST come with an era-aware replacement, or spec 074's health loop
	// goes blind; that is tracked as a required task of the pin lift, not as
	// cleanup.
	release, err := c.beginRequest(ctx, string(mcp.MethodPing))
	if err != nil {
		return err
	}
	defer release()
	//nolint:staticcheck // SA1019: valid on the legacy era this client is pinned to; see above.
	return client.Ping(ctx)
}

// ListTools retrieves available tools from the upstream server
func (c *Client) ListTools(ctx context.Context) ([]*config.ToolMetadata, error) {
	c.mu.RLock()
	client := c.client
	serverInfo := c.serverInfo
	transportType := c.transportType
	c.mu.RUnlock()

	if !c.IsConnected() || client == nil {
		return nil, fmt.Errorf("client not connected")
	}

	// Check if we have server info and if server supports tools
	if serverInfo == nil {
		c.logger.Debug("Server info not available")
		return nil, fmt.Errorf("server info not available")
	}

	if serverInfo.Capabilities.Tools == nil {
		c.logger.Debug("Server does not support tools")
		return nil, nil
	}

	// SSE transport requires request serialization to prevent concurrent request issues
	// Background: SSE sends requests via HTTP POST but receives responses via persistent stream
	// Concurrent requests can cause response delivery failures in mcp-go v0.42.0
	if transportType == "sse" {
		c.logger.Debug("SSE transport detected - serializing ListTools request",
			zap.String("server", c.config.Name))
		c.sseRequestMu.Lock()
		defer c.sseRequestMu.Unlock()
		c.logger.Debug("SSE request lock acquired",
			zap.String("server", c.config.Name))
	}

	// Always make direct call to upstream server (no caching)
	c.logger.Info("Making direct tools list call to upstream server",
		zap.String("server", c.config.Name))

	release, err := c.beginRequest(ctx, string(mcp.MethodToolsList))
	if err != nil {
		return nil, err
	}
	listReq := mcp.ListToolsRequest{}
	toolsResult, err := client.ListTools(ctx, listReq)
	release()
	err = c.scrubSecretHeaders(err)
	if err != nil {
		// Debug, not Error: both callers above (managed.Client.ListTools and
		// upstream.Manager.discoverTools) log this same failure, so logging it
		// here made one transient sweep miss cost three ERROR lines. The
		// outermost caller is the only layer that knows whether the failure
		// matters — a periodic sweep just retries on the next cycle.
		c.logger.Debug("Failed to list tools via direct call to upstream server",
			zap.String("server", c.config.Name),
			zap.Error(err))
		return nil, fmt.Errorf("failed to list tools: %w", err)
	}

	tools := toolsFromWire(c.config.Name, toolsResult.Tools, c.logger)

	c.logger.Info("Successfully retrieved tools via direct call to upstream server",
		zap.String("server", c.config.Name),
		zap.Int("tool_count", len(tools)))

	return tools, nil
}

// toolsFromWire converts one server's tools/list result into ToolMetadata,
// capturing the listing extras (Spec 137 FR-001 - FR-007) and applying the
// per-server budget (FR-004a) in upstream order.
func toolsFromWire(serverName string, wire []mcp.Tool, logger *zap.Logger) []*config.ToolMetadata {
	tools := make([]*config.ToolMetadata, 0, len(wire))
	extras := make([]*config.ToolListingExtras, 0, len(wire))
	for i := range wire {
		tool := &wire[i]
		var paramsJSON string
		// The v1.0.0 encoding of the decoded schema (legacySchema): stored,
		// scanned and hashed, so it must not move with the library version.
		inputSchema := legacySchema(mcp.ToolArgumentsSchema(tool.InputSchema))
		if schemaBytes, err := json.Marshal(inputSchema); err == nil {
			paramsJSON = string(schemaBytes)
		}

		// Spec 056 (FR-A1): capture the tool's declared output schema so it is
		// available at call time for output-schema validation. captureOutputSchemaJSON
		// (Spec 056 / #527) prefers raw schema bytes and normalizes them for a stable
		// contract hash; a tool with no declared schema yields "", making validation a
		// no-op (FR-A7).
		outputSchemaJSON := captureOutputSchemaJSON(tool)

		// Spec 105 FR-009: stamp the exact upstream-reported name as RawName.
		// Name carries the same raw string for the index/search seams (#871),
		// but only RawName is an unambiguous identity — a raw name may itself
		// contain colons ("ns:erase") or even begin with this server's own
		// prefix, and every producer downstream (approval records, index
		// docIDs) keys on it via config.RawToolName.
		toolMeta := &config.ToolMetadata{
			ServerName:       serverName,
			Name:             tool.Name,
			RawName:          tool.Name,
			Description:      tool.Description,
			ParamsJSON:       paramsJSON,
			OutputSchemaJSON: outputSchemaJSON,
		}

		// ToolAnnotation is a value type in mcp-go. Preserve even its zero value:
		// a fresh tools/list response has captured annotation metadata, while a
		// nil record is reserved for legacy records written before capture existed.
		// This makes an upstream annotations:{} record tier "unannotated", not
		// "unknown", in the informed review payload.
		toolMeta.Annotations = toolAnnotationsFromWire(tool.Annotations)

		// Spec 137: the listing extras. annotations.title goes through the
		// same title rule as the top-level title (FR-002): an invalid one is
		// cleared and only its reason and escaped preview are kept.
		listing := listingExtrasFromWire(tool)
		annTitle, annInvalid := toollisting.NormalizeTitle(tool.Annotations.Title, tool.Name)
		toolMeta.Annotations.Title = annTitle
		listing.AnnotationsTitleInvalid = annInvalid
		extras = append(extras, listing)

		// Compute hash for tool change detection.
		// Hash is based on serverName + toolName + description + inputSchema + outputSchema.
		// Spec 137 FR-006: never the listing extras.
		toolMeta.Hash = hash.ComputeToolHashWithOutputSchema(serverName, tool.Name, tool.Description, inputSchema, outputSchemaJSON)

		tools = append(tools, toolMeta)
	}

	toollisting.ApplyServerBudget(extras)
	for i, tm := range tools {
		e := extras[i]
		if e.IsZero() {
			continue
		}
		tm.Listing = e
		tm.ListingDigest = toollisting.ListingDigest(e)
		logListingDiagnostics(logger, serverName, tm.Name, e)
	}
	return tools
}

// listingExtrasFromWire validates the wire listing fields of one tool
// (FR-002 - FR-005). The per-server budget is applied by the caller.
func listingExtrasFromWire(tool *mcp.Tool) *config.ToolListingExtras {
	e := &config.ToolListingExtras{}
	e.Title, e.TitleInvalid = toollisting.NormalizeTitle(tool.Title, tool.Name)
	if len(tool.Icons) > 0 {
		in := make([]toollisting.Icon, len(tool.Icons))
		for i, ic := range tool.Icons {
			in[i] = toollisting.Icon{Src: ic.Src, MIMEType: ic.MIMEType, Sizes: ic.Sizes, Theme: string(ic.Theme)}
		}
		e.CaptureIcons(in)
	}
	if tool.Meta != nil {
		e.Meta, e.MetaDropped = toollisting.CapMeta(tool.Meta.AdditionalFields)
	}
	e.DeferLoading = tool.DeferLoading
	if tool.Execution != nil {
		e.TaskSupport = toollisting.NormalizeTaskSupport(string(tool.Execution.TaskSupport))
	}
	return e
}

// logListingDiagnostics logs dropped or invalid listing fields at debug level
// with reasons and counts only, never a value (FR-007): the title, icon src
// and _meta are upstream-controlled text.
func logListingDiagnostics(logger *zap.Logger, server, tool string, e *config.ToolListingExtras) {
	if logger == nil || (e.TitleInvalid == nil && e.AnnotationsTitleInvalid == nil && e.IconsDropped == nil && e.MetaDropped == "") {
		return
	}
	fields := []zap.Field{zap.String("server", server), zap.String("tool", tool)}
	if e.TitleInvalid != nil {
		fields = append(fields, zap.String("title_invalid", e.TitleInvalid.Reason))
	}
	if e.AnnotationsTitleInvalid != nil {
		fields = append(fields, zap.String("annotations_title_invalid", e.AnnotationsTitleInvalid.Reason))
	}
	if e.IconsDropped != nil {
		fields = append(fields, zap.Int("icons_kept", len(e.Icons)), zap.Int("icons_dropped", e.IconsDropped.Count))
	}
	if e.MetaDropped != "" {
		fields = append(fields, zap.String("meta_dropped", e.MetaDropped))
	}
	logger.Debug("Tool listing fields dropped or invalid", fields...)
}

func toolAnnotationsFromWire(annotation mcp.ToolAnnotation) *config.ToolAnnotations {
	return &config.ToolAnnotations{
		Title:           annotation.Title,
		ReadOnlyHint:    annotation.ReadOnlyHint,
		DestructiveHint: annotation.DestructiveHint,
		IdempotentHint:  annotation.IdempotentHint,
		OpenWorldHint:   annotation.OpenWorldHint,
	}
}

// callTimeoutError is the error CallTool returns when its own deadline fires.
// It keeps the exact message CallTool always produced but, unlike the bare
// fmt.Errorf it replaces, is recognisable as context.DeadlineExceeded and as a
// net.Error timeout, so the call-error classifier (Spec 113-c) can tell a
// timeout from an unrelated failure without reading the message.
type callTimeoutError struct {
	tool    string
	timeout time.Duration
}

func (e *callTimeoutError) Error() string {
	return fmt.Sprintf("CallTool '%s' timed out after %v", e.tool, e.timeout)
}

// Is makes errors.Is(err, context.DeadlineExceeded) true.
func (e *callTimeoutError) Is(target error) bool { return target == context.DeadlineExceeded }

// Timeout and Temporary satisfy net.Error.
func (e *callTimeoutError) Timeout() bool   { return true }
func (e *callTimeoutError) Temporary() bool { return true }

// CallTool executes a tool on the upstream server
//
// Spec 112: this is the ONLY place that derives the per-server outbound set of
// forwarded client headers (from the edge snapshot in ctx, key A) and puts it
// on the context handed to mcp-go (key B). Every other request (initialize,
// list, reconnect) never sets key B and so cannot forward.
func (c *Client) CallTool(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	c.mu.RLock()
	client := c.client
	transportType := c.transportType
	c.mu.RUnlock()

	if !c.IsConnected() || client == nil {
		return nil, fmt.Errorf("client not connected")
	}

	// SSE transport requires request serialization to prevent concurrent request issues
	if transportType == "sse" {
		c.logger.Debug("SSE transport detected - serializing CallTool request",
			zap.String("server", c.config.Name),
			zap.String("tool", toolName))
		c.sseRequestMu.Lock()
		defer c.sseRequestMu.Unlock()
		c.logger.Debug("SSE request lock acquired for CallTool",
			zap.String("server", c.config.Name),
			zap.String("tool", toolName))
	}
	// A session re-initialize in progress on this client finishes before the
	// call is handed to mcp-go, and none starts until it returns (the gate is
	// held across the whole mcp-go call, which reads the client's protocol
	// state on the response too). Waiting here sends nothing.
	release, err := c.beginRequest(ctx, string(mcp.MethodToolsCall))
	if err != nil {
		return nil, err
	}
	defer release()

	// Spec 117 FR-018: the caller's policy verdicts are re-read here, after
	// the SSE request lock and the session gate (a call may have waited behind
	// a long in-flight call while a capture failure marked the server
	// review-dirty) and before every send, including a session re-init's
	// retry. Nothing is sent when a check refuses.
	if err := RunDispatchRecheck(ctx); err != nil {
		return nil, err
	}

	request := mcp.CallToolRequest{}
	request.Params.Name = toolName
	if args == nil {
		args = map[string]interface{}{}
	}
	request.Params.Arguments = args

	// Log to server-specific log
	if c.upstreamLogger != nil {
		c.upstreamLogger.Info("Starting CallTool operation",
			zap.String("tool_name", toolName))
	}

	// Log request for trace debugging
	if c.upstreamLogger != nil {
		if reqBytes, err := json.MarshalIndent(request, "", "  "); err == nil {
			c.upstreamLogger.Debug("JSON-RPC CallTool Request",
				zap.String("method", "tools/call"),
				zap.String("tool", toolName),
				zap.String("formatted_json", string(reqBytes)))
		}
	}

	// Add timeout wrapper to prevent hanging indefinitely
	// Use configured timeout or default to 2 minutes
	var timeout time.Duration
	if c.globalConfig != nil && c.globalConfig.CallToolTimeout.Duration() > 0 {
		timeout = c.globalConfig.CallToolTimeout.Duration()
	} else {
		timeout = 2 * time.Minute // Default fallback
	}

	// If the provided context doesn't have a timeout, add one
	callCtx := ctx
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > timeout {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// Spec 112: derive the outbound set from the edge snapshot and this
	// server's live policy. The resolved transport type is authoritative here
	// ("auto" is already resolved), so SSE and stdio never forward (FR-014).
	var (
		outbound     headerfwd.Snapshot
		forwardAllow []string
	)
	if snap, ok := headerfwd.SnapshotFrom(ctx); ok && !snap.IsEmpty() {
		if pp := c.forwardPolicy.Load(); pp != nil {
			policy := (*pp)()
			policy.Transport = transportType
			forwardAllow = policy.Allow
			outbound = headerfwd.Outbound(snap, policy)
		}
	}
	// GH #1967: a call whose MCP client asked for progress carries a token
	// minted for this call alone, never the client's own; the upstream's
	// notifications/progress under it are forwarded until the call returns or its
	// deadline passes.
	progressToken, endProgress := c.progress.Begin(callCtx)
	defer endProgress()
	// GH #1968: while this call is in flight upstream its MCP client session
	// receives the log messages of the connection it runs on, registered just
	// before the request is handed upstream (below). See log_relay.go.
	logs := c.logsOf(client)
	endLogs := func() {}
	defer func() { endLogs() }()
	if !outbound.IsEmpty() && logs != nil {
		logs.headersForwarded.Store(true)
	}
	if progressToken != nil {
		request.Params.Meta = &mcp.Meta{ProgressToken: progressToken}
	}
	callCtx = headerfwd.WithOutbound(callCtx, outbound)
	headerfwd.RecordOutbound(ctx, outbound)
	if !outbound.IsEmpty() {
		// Names and count only (FR-015a).
		c.logger.Debug("Forwarding client headers on tools/call",
			zap.String("server", c.config.Name),
			zap.Strings("headers", outbound.Names()),
			zap.Int("count", outbound.Len()))
	}

	// Extra debug before sending request through transport
	c.logger.Debug("Starting upstream CallTool",
		zap.String("server", c.config.Name),
		zap.String("tool", toolName))

	// Spec 113-c FR-041: mark the call dispatched at the exact point it is
	// handed to mcp-go, for every transport, so a timeout or error is
	// attributed to the upstream only when the request really left. A no-op
	// when ctx carries no call recorder.
	proxytransport.MarkDispatched(ctx)
	defer c.beginCall(callCtx)()
	if logs != nil && outbound.IsEmpty() && !c.forwardsClientHeaders() {
		endLogs = logs.reg.Begin(callCtx)
	}
	result, err := client.CallTool(callCtx, request)
	endLogs() // the upstream answered: the call is no longer in flight there
	if err != nil {
		// Spec 112 FR-016.1: scrub echoed forwarded values before this error
		// reaches any sink (managed classification, health, activity, logs).
		err = headerfwd.ScrubError(c.scrubSecretHeaders(err), outbound, forwardAllow)

		// Log CallTool failure to server-specific log
		if c.upstreamLogger != nil {
			c.upstreamLogger.Error("CallTool operation failed",
				zap.String("tool_name", toolName),
				zap.Error(err))
		}

		// Provide more specific error context
		if callCtx.Err() == context.DeadlineExceeded {
			c.logCallInterrupted(ctx, callCtx, toolName)
			return nil, &callTimeoutError{tool: toolName, timeout: timeout}
		}
		if callCtx.Err() != nil {
			c.logCallInterrupted(ctx, callCtx, toolName)
		}

		// Extra diagnostics for broken pipe/closed pipe
		errStr := err.Error()
		if strings.Contains(errStr, "broken pipe") || strings.Contains(errStr, "closed pipe") {
			c.logger.Warn("CallTool write failed due to pipe closure",
				zap.String("server", c.config.Name),
				zap.String("tool", toolName),
				zap.String("transport", c.transportType))
		}

		return nil, fmt.Errorf("CallTool failed for '%s': %w", toolName, err)
	}

	// Log successful CallTool to server-specific log
	if c.upstreamLogger != nil {
		c.upstreamLogger.Info("CallTool operation completed successfully",
			zap.String("tool_name", toolName))
	}

	// Log response for trace debugging
	if c.upstreamLogger != nil {
		if respBytes, err := json.MarshalIndent(result, "", "  "); err == nil {
			c.upstreamLogger.Debug("JSON-RPC CallTool Response",
				zap.String("method", "tools/call"),
				zap.String("tool", toolName),
				zap.String("formatted_json", headerfwd.Scrub(c.secretHeaders.Scrub(string(respBytes)), outbound, forwardAllow)))
		}
	}

	return result, nil
}

// GetConnectionInfo returns basic connection information
func (c *Client) GetConnectionInfo() types.ConnectionInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()

	state := types.StateDisconnected
	if c.connected {
		state = types.StateReady
	}

	return types.ConnectionInfo{
		State:      state,
		ServerName: c.getServerName(),
	}
}

// httpTransportConfig builds the transport config for this client's HTTP/SSE
// connections, threading the per-server Retry-After recorder (#1040) into every
// mcp-go client we construct. Every HTTP/SSE connect path must go through it —
// a branch that calls proxytransport.CreateHTTPTransportConfig directly would
// silently lose the rate-limit hint for that auth strategy.
func (c *Client) httpTransportConfig(serverConfig *config.ServerConfig, oauthConfig *client.OAuthConfig) *proxytransport.HTTPTransportConfig {
	cfg := proxytransport.CreateHTTPTransportConfig(serverConfig, oauthConfig)
	// The transport captures THIS generation's recorder. A later attempt swaps
	// the pointer, and this client keeps writing to the recorder it was built
	// with — which is exactly what keeps generations from bleeding into each
	// other (#1040).
	cfg.RetryAfter = c.retryAfter.Load()
	// Spec 116 PR4 (FR-024): every branch builds on the instance's gated
	// transport and the mcp-go transport is wrapped by the gate.
	cfg.Gate = c.Gate()
	// Set on the no-auth branch too: it sends no header, but the values stay
	// secret whatever connection an upstream repeats them on.
	cfg.SecretHeaders = c.secretHeaders
	// #1964-#1966: relay the upstream's elicitation, sampling and roots
	// requests to the calling client (streamable HTTP only; SSE cannot).
	cfg.ClientOptions = c.relayOptions()
	// Spec 112 FR-018: the trace transport masks the live allowlisted names.
	cfg.ForwardNames = func() []string {
		if pp := c.forwardPolicy.Load(); pp != nil {
			return (*pp)().Allow
		}
		return nil
	}
	return cfg
}

// forwardsClientHeaders reports whether the live policy names any client
// header to forward to this server (Spec 112), whatever this call carries.
func (c *Client) forwardsClientHeaders() bool {
	pp := c.forwardPolicy.Load()
	return pp != nil && len((*pp)().Allow) > 0
}

// SetForwardPolicyProvider installs the live forwarding policy provider
// (Spec 112). It is read on every CallTool, so it takes effect immediately and
// never forces a reconnect. Passing nil removes forwarding.
func (c *Client) SetForwardPolicyProvider(p func() headerfwd.Policy) {
	if p == nil {
		c.forwardPolicy.Store(nil)
		return
	}
	c.forwardPolicy.Store(&p)
}

// beginRetryAfterGeneration retires the current recorder and installs a fresh
// one for a new connect attempt. Swapping rather than clearing means a request
// still in flight on a superseded transport writes into the retired recorder,
// where it can no longer be mistaken for something this attempt observed.
func (c *Client) beginRetryAfterGeneration() {
	c.retryAfter.Store(proxytransport.NewRetryAfterRecorder())
}

// RetryAfterDeadline reports the instant before which this upstream asked us not
// to come back (from a `Retry-After` on a 429/503), or the zero time when it gave
// no such hint. The managed client stamps it onto the state machine so both
// reconnect gates honour it (#1040).
func (c *Client) RetryAfterDeadline() time.Time {
	return c.retryAfter.Load().Deadline()
}

// ClearRetryAfter drops any recorded rate-limit hint. Called once a connection
// succeeds so a hint observed by an auth strategy that was superseded by a
// working one cannot hold back a later, unrelated reconnect.
func (c *Client) ClearRetryAfter() {
	c.retryAfter.Load().Clear()
}

// GetServerInfo returns server information from initialization
func (c *Client) GetServerInfo() *mcp.InitializeResult {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo
}

// GetContainerID returns the Docker container ID if this is a Docker-based server
func (c *Client) GetContainerID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.containerID
}

// GetTransportType returns the transport type being used
func (c *Client) GetTransportType() string {
	return c.transportType
}

// GetStderr returns stderr reader for stdio transport
func (c *Client) GetStderr() io.Reader {
	return c.stderr
}

// GetEnvManager returns the environment manager for testing purposes
func (c *Client) GetEnvManager() interface{} {
	return c.envManager
}

// GetOAuthHandler returns the OAuth handler if the transport supports OAuth.
// Returns nil if no OAuth handler is configured or transport doesn't support OAuth.
func (c *Client) GetOAuthHandler() *transport.OAuthHandler {
	c.mu.RLock()
	mcpClient := c.client
	c.mu.RUnlock()

	return extractOAuthHandler(mcpClient)
}

// getOAuthHandlerLocked returns the OAuth handler without acquiring c.mu.
// MUST only be called when c.mu is already held by the caller (e.g., from Connect()).
func (c *Client) getOAuthHandlerLocked() *transport.OAuthHandler {
	return extractOAuthHandler(c.client)
}

// extractOAuthHandler extracts the OAuth handler from an MCP client's transport.
func extractOAuthHandler(mcpClient *client.Client) *transport.OAuthHandler {
	if mcpClient == nil {
		return nil
	}

	// Both StreamableHTTP and SSE transports implement GetOAuthHandler()
	type oauthTransport interface {
		GetOAuthHandler() *transport.OAuthHandler
	}

	t := innerTransport(mcpClient)
	if ot, ok := t.(oauthTransport); ok {
		return ot.GetOAuthHandler()
	}
	return nil
}

// RefreshOAuthTokenDirect forces an OAuth token refresh without reconnecting.
// This is used by the RefreshManager for proactive token refresh.
// Unlike ForceReconnect (which returns early when already connected),
// this refreshes even a still-valid token.
//
// Spec 113 FR-001: the refresh runs as a flight of the process-wide
// oauth.RefreshCoordinator, shared with the reactive path of the token store
// handed to mcp-go, so one expiry causes at most one token request. The flight
// uses the same refresh function as the reactive path (oauthRefreshFunc):
// mcp-go's handler.RefreshToken when the live handler has a client id, else
// the stored DCR credentials.
func (c *Client) RefreshOAuthTokenDirect(ctx context.Context) error {
	if err := c.UnresolvedSecrets(); err != nil {
		return err
	}
	// Spec 123 FR-031: an undecryptable stored row is reported with its own
	// code whether or not a live handler exists, and the refresh never falls
	// back to a login. Only that outcome is decided here; every other case
	// keeps the order below.
	serverKey := oauth.GenerateServerKey(c.config.Name, c.config.URL)
	if c.storage != nil {
		if _, err := c.storage.GetOAuthTokenBound(serverKey, c.CredentialBinding()); oauth.IsTokenUndecryptable(err) {
			return fmt.Errorf("failed to get stored token for %s: %w", c.config.Name, oauth.TokenUndecryptableError(c.config.Name, err))
		}
	}

	handler := c.GetOAuthHandler()
	if handler == nil {
		return fmt.Errorf("no OAuth handler available for %s", c.config.Name)
	}

	if c.storage == nil {
		return fmt.Errorf("no storage available for token refresh")
	}

	record, err := c.storage.GetOAuthTokenBound(serverKey, c.CredentialBinding())
	if err != nil {
		return fmt.Errorf("failed to get stored token for %s: %w", c.config.Name, err)
	}
	if record.RefreshToken == "" {
		return fmt.Errorf("no refresh token available for %s", c.config.Name)
	}

	c.logger.Info("Executing direct OAuth token refresh",
		zap.String("server", c.config.Name),
		zap.Time("current_expiry", record.ExpiresAt),
		zap.Bool("handler_has_credentials", handler.GetClientID() != ""),
		zap.Bool("storage_has_credentials", record.ClientID != ""))

	req := c.oauthRefreshRequest(serverKey, handler)
	req.ObservedRefreshToken = record.RefreshToken
	req.Trigger = oauth.RefreshTriggerProactive
	oauth.BeforeRefreshDoHook(c.config.Name, req.Binding)
	_, skipped, err := oauth.DefaultRefreshCoordinator().Do(ctx, req)
	if err != nil {
		c.logger.Error("Direct OAuth token refresh failed",
			zap.String("server", c.config.Name),
			zap.Error(err))
		return fmt.Errorf("OAuth refresh failed for %s: %w", c.config.Name, err)
	}

	c.logger.Info("Direct OAuth token refresh completed successfully",
		zap.String("server", c.config.Name),
		zap.Bool("network_skipped", skipped))
	return nil
}

// oauthTokenResponse represents the token response from an OAuth server
type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
	Error        string `json:"error,omitempty"`
	// ErrorDescription is decoded so redaction sees the value without any
	// JSON escaping the authorization server chose.
	ErrorDescription string `json:"error_description,omitempty"`
}

// refreshTokenWithStoredCredentials performs a token refresh using credentials
// from storage. A non-2xx response (or a 2xx carrying an RFC 6749 §5.2 error
// body) is returned as a typed *oauth.RefreshHTTPError (Spec 113 FR-007).
func (c *Client) refreshTokenWithStoredCredentials(ctx context.Context, tokenEndpoint string, record *storage.OAuthTokenRecord) (*storage.OAuthTokenRecord, error) {
	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", record.RefreshToken)
	data.Set("client_id", record.ClientID)
	if record.ClientSecret != "" {
		data.Set("client_secret", record.ClientSecret)
	}

	sendCtx := oauth.WithTokenSend(ctx, oauth.SendRefresh, tokenEndpoint, record.ClientID, record.ClientSecret,
		oauth.SentCredential{Name: "refresh_token", Value: record.RefreshToken})
	req, err := http.NewRequestWithContext(sendCtx, http.MethodPost, tokenEndpoint, strings.NewReader(data.Encode()))
	if err != nil {
		// Nothing was sent (a malformed token endpoint, for example).
		return nil, oauth.MarkRefreshNotSent(fmt.Errorf("failed to create refresh request: %w", err))
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	// The instance's gated transport (FR-024): a retired instance sends no
	// refresh token and no client secret.
	httpClient := &http.Client{
		Transport:     oauth.GuardedTransport(c.Gate().HTTPTransport()),
		Timeout:       30 * time.Second,
		CheckRedirect: oauth.CredentialCheckRedirect,
	}
	sentAt := time.Now()
	resp, err := httpClient.Do(req)
	// GH #1827: this request does not pass the OAuth transport wrapper, so
	// it logs its own token-request line, once the body has been read (a slow
	// log write must not eat the request's timeout).
	status, logErr := 0, err
	if resp != nil {
		status = resp.StatusCode
	}
	defer func() {
		oauth.LogTokenRequest(ctx, c.oauthLogger(), "refresh_token", status, logErr, time.Since(sentAt))
	}()
	if err != nil {
		return nil, markIfRefused(fmt.Errorf("failed to send refresh request: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// Its body is a web page, not an OAuth answer.
		return nil, &oauth.RefreshHTTPError{Status: resp.StatusCode, Detail: "the token endpoint redirected the request; redirects are not followed"}
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// A success cut short: say so in the request line. An error
			// status is an answer either way, as on the wrapper path.
			logErr = err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// The status arrived even though the body did not. Keep it, so a
			// truncated rejection is classified as the answer it is and not
			// as a lost response.
			return nil, &oauth.RefreshHTTPError{Status: resp.StatusCode}
		}
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var tokenResp oauthTokenResponse
	jsonErr := json.Unmarshal(body, &tokenResp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (jsonErr == nil && tokenResp.Error != "") {
		// Issue #1158 (review round 2, investigation 2). The token endpoint's
		// error BODY was embedded verbatim, and this error is logged with the
		// server name and returned to the REST caller. Two problems, both real:
		// an OAuth error_description is provider-authored free text that does
		// echo request parameters back (and this request's form carries
		// client_secret and refresh_token), and the body is unbounded, so a
		// 502 HTML page from a proxy in front of the endpoint went into
		// main.log whole. Scrub with the free-text rule, then cap.
		// The exact credentials this request sent are removed verbatim first:
		// an opaque value echoed without a key=value shape is invisible to
		// the pattern scrubber.
		sent := append([]string{record.RefreshToken, record.ClientSecret}, c.extraParamCredentials()...)
		raw := string(body)
		if jsonErr == nil && tokenResp.Error != "" {
			// A JSON error body is rendered from its DECODED fields: any
			// escaping the AS used (\u0026, \", \/ ...) is undone before the
			// sent credentials are matched.
			raw = tokenResp.Error
			if tokenResp.ErrorDescription != "" {
				raw += ": " + tokenResp.ErrorDescription
			}
		}
		detail := redactSent(raw, sent...)
		httpErr := &oauth.RefreshHTTPError{Status: resp.StatusCode, Detail: cappedScrub(detail, 512)}
		code := ""
		if jsonErr == nil {
			code = tokenResp.Error
		} else if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			// A non-JSON body is capped above; take the RFC 6749 §5.2 code
			// from the whole body so the cap cannot hide it from
			// classification. Not for 5xx/429: a gateway page that merely
			// mentions a code must stay transient (the status decides).
			code = rfc6749CodeIn(detail)
		}
		httpErr.OAuthCode = cappedScrub(redactSent(code, sent...), 64)
		return nil, httpErr
	}

	if jsonErr != nil {
		return nil, fmt.Errorf("failed to parse token response: %w", jsonErr)
	}

	var expiresAt time.Time
	if tokenResp.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
	} else {
		// Default to 1 hour if server doesn't specify (consistent with mcp-go behavior)
		expiresAt = time.Now().Add(1 * time.Hour)
	}

	return &storage.OAuthTokenRecord{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		TokenType:    tokenResp.TokenType,
		ExpiresAt:    expiresAt,
	}, nil
}

// redactSent removes the exact credential values a token request sent.
func redactSent(s string, sent ...string) string {
	for _, form := range oauth.SentValuesSpellings(sent...) {
		s = strings.ReplaceAll(s, form, "[REDACTED]")
	}
	return s
}

// rfc6749CodeIn finds a known RFC 6749 §5.2 error code in a non-JSON body.
func rfc6749CodeIn(body string) string {
	for _, code := range []string{"invalid_grant", "invalid_client", "unauthorized_client",
		"unsupported_grant_type", "invalid_scope", "temporarily_unavailable", "server_error"} {
		if strings.Contains(body, code) {
			return code
		}
	}
	return ""
}

// GetConfig returns the server configuration
func (c *Client) GetConfig() *config.ServerConfig {
	return c.config
}

// SetExposeResources updates the ExposeResources override (Spec 139) without
// a reconnect, like SetExposePrompts.
func (c *Client) SetExposeResources(exposeResources *bool) {
	c.exposeResources.Store(exposeResources)
}

// SetExposePrompts updates the ExposePrompts override without requiring a
// reconnect (PR #973 review, P2). Call this whenever the owning
// managed.Client's config is refreshed so a hot-reloaded expose_prompts
// value takes effect immediately instead of only after the connection is
// torn down and recreated.
func (c *Client) SetExposePrompts(exposePrompts *bool) {
	c.exposePrompts.Store(exposePrompts)
}

// SetOnToolsChangedCallback sets the callback invoked when a notifications/tools/list_changed
// notification is received from the upstream MCP server. This enables reactive tool re-indexing.
func (c *Client) SetOnToolsChangedCallback(callback func(serverName string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onToolsChanged = callback
}

// SetOnLauncherExit sets the callback invoked when the locally launched
// child of a connected HTTP/SSE server exits on its own. Its HTTP transport
// holds no connection that could report the loss, so without it the server
// would stay Ready with nothing behind its URL. callback runs as soon as the
// child exits, while the connection it served is still the current one, and
// returns the function that gets the exit error once that connection is
// closed; it is dropped when another connect had already replaced the child.
func (c *Client) SetOnLauncherExit(callback func() func(err error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onLauncherExit = callback
}

// SetOnElicitationCompleteCallback sets the callback invoked with the id of
// every notifications/elicitation/complete the upstream sends.
func (c *Client) SetOnElicitationCompleteCallback(callback func(elicitationID string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onElicitationComplete = callback
}

// SetOnPromptsChangedCallback sets the callback invoked when a
// notifications/prompts/list_changed notification is received from the upstream
// MCP server (F13). Enables reactive re-aggregation of upstream prompts.
func (c *Client) SetOnPromptsChangedCallback(callback func(serverName string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onPromptsChanged = callback
}

// SetOnResourcesChangedCallback sets the callback invoked when the upstream
// sends notifications/resources/list_changed on its current session.
func (c *Client) SetOnResourcesChangedCallback(callback func(serverName string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onResourcesChanged = callback
}

// SetOnSessionReinitializedCallback sets the callback invoked after a session
// re-initialize succeeded on the current connection.
func (c *Client) SetOnSessionReinitializedCallback(callback func(serverName string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onSessionReinitialized = callback
}

// SetOnInitializedHook sets the hook that receives the instructions of every
// successful initialize (Spec 146 FR-001). It must not block.
func (c *Client) SetOnInitializedHook(hook func(serverName, instructions string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onInitialized = hook
}

// SetOnSkillsAnnouncedHook sets the hook run synchronously on every
// handshake that announces the skills extension (Spec 139 FR-017).
func (c *Client) SetOnSkillsAnnouncedHook(hook func(serverName string) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onSkillsAnnounced = hook
}

// latchSkillsAnnounced records a handshake whose answer announced the skills
// extension, before that answer is published: the in-memory latch first, then
// the hook (the persisted marker). A failed hook fails the handshake: the
// session is not published until the history is durable, so a restart can
// never forget it (the next connect retries the write).
func (c *Client) latchSkillsAnnounced(info *mcp.InitializeResult, hook func(string) error) error {
	announced := false
	if info != nil {
		_, announced = info.Capabilities.Extensions[skills.ExtensionKey]
	}
	if !announced && !c.skillsUndurable.Load() {
		return nil
	}
	c.skillsSeen.Store(true)
	if hook == nil {
		return nil
	}
	if err := hook(c.config.Name); err != nil {
		c.skillsUndurable.Store(true)
		c.logger.Error("could not record that the server announced skills; the handshake is refused until it can be",
			zap.String("server", c.config.Name), zap.Error(err))
		return fmt.Errorf("recording that the server announced skills: %w", err)
	}
	c.skillsUndurable.Store(false)
	return nil
}

// Helper methods

func (c *Client) getServerName() string {
	if c.serverInfo != nil {
		return c.serverInfo.ServerInfo.Name
	}
	return c.config.Name
}

func containsAny(str string, substrs []string) bool {
	for _, substr := range substrs {
		if substr != "" && len(str) >= len(substr) {
			for i := 0; i <= len(str)-len(substr); i++ {
				if str[i:i+len(substr)] == substr {
					return true
				}
			}
		}
	}
	return false
}

// Helper function to check if string contains substring
func containsString(str, substr string) bool {
	if substr == "" {
		return true
	}
	if len(str) < len(substr) {
		return false
	}

	for i := 0; i <= len(str)-len(substr); i++ {
		if str[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// oauthLogger returns the logger the OAuth layer should write through.
//
// It tees the main logger and this upstream's own per-server log. Both halves
// matter:
//
//   - c.logger reaches main.log, where operators and the docs look first.
//   - c.upstreamLogger writes server-<name>.log, which is what
//     `mcpproxy upstream logs <name>` serves. docs/configuration.md points the
//     operator at that command for a redirect_uri failure, so the records have
//     to actually be there — otherwise they find nothing and conclude the
//     diagnostic does not exist.
//
// Before this, internal/oauth logged through zap.L(), which is the no-op logger
// in this binary (zap.ReplaceGlobals is never called), so neither destination
// got anything at all.
func (c *Client) oauthLogger() *zap.Logger {
	switch {
	case c.upstreamLogger == nil:
		return c.logger
	case c.logger == nil:
		return zap.New(retiredDropCore{Core: c.upstreamLogger.Core(), retired: c.retiredNow, mu: &c.upstreamLogSinkMu})
	default:
		return zap.New(zapcore.NewTee(c.logger.Core(), retiredDropCore{Core: c.upstreamLogger.Core(), retired: c.retiredNow, mu: &c.upstreamLogSinkMu}))
	}
}

// retiredDropCore drops writes to this instance's server log file once the
// instance is retired (GH #1827 review): a refresh flight or token request
// that finishes after Disconnect closed the file would otherwise reopen it
// (lumberjack reopens on write) with nobody left to close it.
type retiredDropCore struct {
	zapcore.Core
	retired func() bool
	mu      *sync.RWMutex // nil: no sink to order against
}

func (r retiredDropCore) With(fields []zapcore.Field) zapcore.Core {
	return retiredDropCore{Core: r.Core.With(fields), retired: r.retired, mu: r.mu}
}

func (r retiredDropCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if r.retired() || !r.Enabled(e.Level) {
		return ce
	}
	return ce.AddCore(e, r)
}

// Write checks again, under the sink lock: the instance may have been
// retired between Check and Write, and a sink closed under the write lock is
// not reopened by a write that started before.
func (r retiredDropCore) Write(e zapcore.Entry, fields []zapcore.Field) error {
	if r.mu != nil {
		r.mu.RLock()
		defer r.mu.RUnlock()
	}
	if r.retired() {
		return nil
	}
	return r.Core.Write(e, fields)
}

// cappedScrub renders an upstream-authored response body for an error message:
// the free-form rule first, then the cap, and the cut moved back to a rune
// boundary because the mask rendering is multi-byte.
//
// Scrub-then-cap, not cap-then-scrub: cutting first hands the detectors a
// FRAGMENT of any credential straddling the boundary, and every vendor-shaped
// matcher is anchored on a complete token, so the fragment matches nothing and
// its leading bytes are published.
func cappedScrub(s string, limit int) string {
	scrubbed := oauth.ScrubUpstreamText(s)
	if len(scrubbed) <= limit {
		return scrubbed
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(scrubbed[cut]) {
		cut--
	}
	return scrubbed[:cut] + "… (truncated)"
}

type connectionGenerationKey struct{}

// WithConnectionGeneration records the managed client's connection epoch on
// ctx so core can attach it to structured tool-call timeout/cancel logs.
func WithConnectionGeneration(ctx context.Context, epoch int64) context.Context {
	return context.WithValue(ctx, connectionGenerationKey{}, epoch)
}

// Cancellation sources reported in the tool-call interruption log.
const (
	cancelSourceCallTimeout  = "call_timeout"
	cancelSourceCallerCancel = "caller_cancel"
)

// logCallInterrupted emits one structured Warn when a tools/call ends because
// its context expired or was canceled (#1321 item 4). parent is the context the
// caller passed in; callCtx is the one (possibly with the call timeout) handed
// to the transport. Log-only: it never alters the returned error.
func (c *Client) logCallInterrupted(parent, callCtx context.Context, toolName string) {
	source := cancelSourceCallerCancel
	// The call timeout fired on our wrapper while the caller's context is
	// still live; a caller deadline/cancel shows up on parent itself.
	if parent.Err() == nil && callCtx.Err() == context.DeadlineExceeded {
		source = cancelSourceCallTimeout
	}

	c.mu.RLock()
	pid := 0
	if c.processCmd != nil && c.processCmd.Process != nil {
		pid = c.processCmd.Process.Pid
	}
	connected := c.connected
	c.mu.RUnlock()

	state := "connected"
	if !connected {
		state = "disconnected"
	}

	var generation int64
	if g, ok := parent.Value(connectionGenerationKey{}).(int64); ok {
		generation = g
	}

	c.logger.Warn("Upstream tools/call interrupted",
		zap.String("server", c.config.Name),
		zap.String("tool", toolName),
		zap.String("transport", c.transportType),
		zap.Int("pid", pid),
		zap.Int64("connection_generation", generation),
		zap.String("request_id", reqcontext.GetRequestID(parent)),
		zap.String("cancellation_source", source),
		zap.String("resulting_state", state),
	)
}

// retiredNow reports whether the instance's gate is retired, read at call time.
func (c *Client) retiredNow() bool { return c.Gate().Retired() }
