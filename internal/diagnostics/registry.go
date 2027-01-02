package diagnostics

// registry holds every known error code. Populated in init(). Every entry
// MUST be validated by catalog_test.go (message + >=1 fix_step + docs_url).
var registry = map[Code]CatalogEntry{}

func init() {
	seedSTDIO()
	seedOAUTH()
	seedHTTP()
	seedDOCKER()
	seedCONFIG()
	seedQUARANTINE()
	seedNETWORK()
	seedUPDATE()
	seedUNKNOWN()
}

// docsURL returns the absolute URL of the error documentation page on
// docs.mcpproxy.app. We emit absolute URLs (rather than repo-relative paths)
// because the docs are not shipped with the binary — fix-step links must be
// click-through openable from the web UI, tray, and CLI.
func docsURL(c Code) string {
	return "https://docs.mcpproxy.app/errors/" + string(c)
}

func register(e CatalogEntry) {
	registry[e.Code] = e
}

// --- STDIO ---------------------------------------------------------------

func seedSTDIO() {
	register(CatalogEntry{
		Code:        STDIOSpawnENOENT,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "The configured command for this stdio server was not found on PATH.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Check which interpreter is on PATH", Command: "which npx && which uvx && which python3"},
			{Type: FixStepLink, Label: "Install the missing tool", URL: docsURL(STDIOSpawnENOENT)},
			{Type: FixStepButton, Label: "Show last server log lines", FixerKey: "stdio_show_last_logs"},
		},
		DocsURL: docsURL(STDIOSpawnENOENT),
	})
	register(CatalogEntry{
		Code:        STDIOSpawnEACCES,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "Permission denied executing the configured command.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Check file mode", Command: "ls -l <command-path>"},
			{Type: FixStepLink, Label: "Fix permissions", URL: docsURL(STDIOSpawnEACCES)},
		},
		DocsURL: docsURL(STDIOSpawnEACCES),
	})
	register(CatalogEntry{
		Code:        STDIOSpawnExecFormat,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "The configured command is the wrong CPU architecture or not an executable (exec format error). Install a build that matches this machine.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Check the binary's architecture", Command: "file <command-path>"},
			{Type: FixStepLink, Label: "Install a matching build", URL: docsURL(STDIOSpawnExecFormat)},
		},
		DocsURL: docsURL(STDIOSpawnExecFormat),
	})
	register(CatalogEntry{
		Code:        STDIOExitNonzero,
		Severity:    SeverityError,
		UserMessage: "The stdio server process exited with a non-zero status before handshake completed.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Show last server log lines", FixerKey: "stdio_show_last_logs"},
			{Type: FixStepLink, Label: "Troubleshooting guide", URL: docsURL(STDIOExitNonzero)},
		},
		DocsURL: docsURL(STDIOExitNonzero),
	})
	register(CatalogEntry{
		Code:        STDIOExitBeforeInitialize,
		Severity:    SeverityError,
		UserMessage: "The stdio server process exited before completing the MCP initialize handshake. This usually means a missing/invalid configuration (e.g. a required API key or environment variable) — check the captured stderr for the exact cause.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Show last server log lines", FixerKey: "stdio_show_last_logs"},
			{Type: FixStepLink, Label: "Troubleshooting early exit", URL: docsURL(STDIOExitBeforeInitialize)},
		},
		DocsURL: docsURL(STDIOExitBeforeInitialize),
	})
	register(CatalogEntry{
		Code:        STDIOHandshakeTimeout,
		Severity:    SeverityError,
		UserMessage: "The stdio server did not complete the MCP handshake within the expected time.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Show last server log lines", FixerKey: "stdio_show_last_logs"},
			{Type: FixStepLink, Label: "Check MCP compatibility", URL: docsURL(STDIOHandshakeTimeout)},
		},
		DocsURL: docsURL(STDIOHandshakeTimeout),
	})
	register(CatalogEntry{
		Code:        STDIOHandshakeInvalid,
		Severity:    SeverityError,
		UserMessage: "The stdio server responded, but the MCP handshake frame was malformed.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "MCP protocol compatibility", URL: docsURL(STDIOHandshakeInvalid)},
			{Type: FixStepButton, Label: "Show last server log lines", FixerKey: "stdio_show_last_logs"},
		},
		DocsURL: docsURL(STDIOHandshakeInvalid),
	})
}

// --- OAUTH ---------------------------------------------------------------

func seedOAUTH() {
	register(CatalogEntry{
		Code:        OAuthLoginRequired,
		Severity:    SeverityWarn, // amber: an expected setup step, not a fault
		UserMessage: "This server needs you to sign in before it can connect.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Sign in", FixerKey: "oauth_reauth"},
			{Type: FixStepLink, Label: "How OAuth sign-in works", URL: docsURL(OAuthLoginRequired)},
		},
		DocsURL: docsURL(OAuthLoginRequired),
	})
	register(CatalogEntry{
		Code:        OAuthReauthRequired,
		Severity:    SeverityError, // red: a previously-working token broke
		UserMessage: "Your stored sign-in for this server is no longer valid; please sign in again.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Sign in again", FixerKey: "oauth_reauth", Destructive: true},
			{Type: FixStepLink, Label: "Why re-authentication is needed", URL: docsURL(OAuthReauthRequired)},
		},
		DocsURL: docsURL(OAuthReauthRequired),
	})
	register(CatalogEntry{
		Code:        OAuthRefreshExpired,
		Severity:    SeverityError,
		UserMessage: "The OAuth refresh token has expired; you need to log in again.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Log in again", FixerKey: "oauth_reauth", Destructive: true},
			{Type: FixStepLink, Label: "Why refresh tokens expire", URL: docsURL(OAuthRefreshExpired)},
		},
		DocsURL: docsURL(OAuthRefreshExpired),
	})
	register(CatalogEntry{
		Code:        OAuthRefresh403,
		Severity:    SeverityError,
		UserMessage: "The OAuth provider rejected the refresh token (403). The token was likely revoked or the client configuration changed.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Log in again", FixerKey: "oauth_reauth", Destructive: true},
			{Type: FixStepLink, Label: "Troubleshooting 403 refresh", URL: docsURL(OAuthRefresh403)},
		},
		DocsURL: docsURL(OAuthRefresh403),
	})
	register(CatalogEntry{
		Code:        OAuthDiscoveryFailed,
		Severity:    SeverityError,
		UserMessage: "Could not discover the OAuth metadata endpoint for this server.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "OAuth resource auto-detection", URL: docsURL(OAuthDiscoveryFailed)},
			{Type: FixStepCommand, Label: "Check connectivity to the issuer", Command: "curl -sS <issuer>/.well-known/oauth-authorization-server"},
		},
		DocsURL: docsURL(OAuthDiscoveryFailed),
	})
	register(CatalogEntry{
		Code:        OAuthCallbackTimeout,
		Severity:    SeverityWarn,
		UserMessage: "The OAuth browser callback did not complete in time.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Retry log in", FixerKey: "oauth_reauth", Destructive: true},
			{Type: FixStepLink, Label: "Callback troubleshooting", URL: docsURL(OAuthCallbackTimeout)},
		},
		DocsURL: docsURL(OAuthCallbackTimeout),
	})
	register(CatalogEntry{
		Code:        OAuthCallbackMismatch,
		Severity:    SeverityError,
		UserMessage: "The OAuth callback redirect URI did not match the expected value.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Redirect URI persistence guide", URL: docsURL(OAuthCallbackMismatch)},
		},
		DocsURL: docsURL(OAuthCallbackMismatch),
	})
	register(CatalogEntry{
		Code:        OAuthTokenUndecryptable,
		Severity:    SeverityError,
		UserMessage: "The stored OAuth token for this server cannot be decrypted with the configured encryption key. Restore the key and restart, or discard the stored token and sign in again.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Show the reason for each affected server", Command: "mcpproxy upstream list"},
			{Type: FixStepCommand, Label: "Discard the stored token", Command: "mcpproxy auth logout --server=<server-name>"},
			{Type: FixStepLink, Label: "Restoring or replacing the encryption key", URL: docsURL(OAuthTokenUndecryptable)},
		},
		DocsURL: docsURL(OAuthTokenUndecryptable),
	})
	register(CatalogEntry{
		Code:        OAuthIssuerMismatch,
		Severity:    SeverityError,
		UserMessage: "The sign-in response could not be confirmed as coming from the expected authorization server, so nothing was signed in. Start the sign-in again; if it keeps failing, the provider's issuer setup needs checking.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Retry log in", FixerKey: "oauth_reauth", Destructive: true},
			{Type: FixStepLink, Label: "Why a sign-in response is refused", URL: docsURL(OAuthIssuerMismatch)},
		},
		DocsURL: docsURL(OAuthIssuerMismatch),
	})
	register(CatalogEntry{
		Code:        OAuthIssuerChanged,
		Severity:    SeverityError,
		UserMessage: "This server now uses a different authorization server than the one you signed in with, so the stored sign-in was not sent to it. If you expected the change, sign in again; if not, check the server first.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Log in again", FixerKey: "oauth_reauth", Destructive: true},
			{Type: FixStepLink, Label: "What changed and what to check", URL: docsURL(OAuthIssuerChanged)},
		},
		DocsURL: docsURL(OAuthIssuerChanged),
	})
	register(CatalogEntry{
		Code:        OAuthMetadataIssuerMismatch,
		Severity:    SeverityError,
		UserMessage: "The authorization server metadata of this server could not be confirmed as coming from the issuer it should describe, so no sign-in or connection was attempted. Check the server; a provider known to misreport its issuer can be allowed per server.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Why the metadata is refused and what to check", URL: docsURL(OAuthMetadataIssuerMismatch)},
		},
		DocsURL: docsURL(OAuthMetadataIssuerMismatch),
	})
}

// --- HTTP ----------------------------------------------------------------

func seedHTTP() {
	register(CatalogEntry{
		Code:        HTTPDNSFailed,
		Severity:    SeverityError,
		UserMessage: "DNS lookup failed for the configured server URL.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Test DNS resolution", Command: "dig <hostname>"},
			{Type: FixStepLink, Label: "DNS troubleshooting", URL: docsURL(HTTPDNSFailed)},
		},
		DocsURL: docsURL(HTTPDNSFailed),
	})
	register(CatalogEntry{
		Code:        HTTPTLSFailed,
		Severity:    SeverityError,
		UserMessage: "TLS verification failed when connecting to the server.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Inspect the server certificate", Command: "openssl s_client -connect <host>:443 -showcerts </dev/null"},
			{Type: FixStepLink, Label: "TLS debugging", URL: docsURL(HTTPTLSFailed)},
		},
		DocsURL: docsURL(HTTPTLSFailed),
	})
	register(CatalogEntry{
		Code:        HTTPUnauth,
		Severity:    SeverityError,
		UserMessage: "The server returned 401 Unauthorized.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Log in again (OAuth)", FixerKey: "oauth_reauth", Destructive: true},
			{Type: FixStepLink, Label: "Authentication guide", URL: docsURL(HTTPUnauth)},
		},
		DocsURL: docsURL(HTTPUnauth),
	})
	register(CatalogEntry{
		Code:        HTTPForbidden,
		Severity:    SeverityError,
		UserMessage: "The server returned 403 Forbidden.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Check token scopes", URL: docsURL(HTTPForbidden)},
		},
		DocsURL: docsURL(HTTPForbidden),
	})
	register(CatalogEntry{
		Code:        HTTPNotFound,
		Severity:    SeverityError,
		UserMessage: "The server returned 404 at the configured URL.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Verify the MCP endpoint path", URL: docsURL(HTTPNotFound)},
		},
		DocsURL: docsURL(HTTPNotFound),
	})
	register(CatalogEntry{
		Code:        HTTPServerErr,
		Severity:    SeverityWarn,
		UserMessage: "The server returned a 5xx response.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Upstream status page", URL: docsURL(HTTPServerErr)},
		},
		DocsURL: docsURL(HTTPServerErr),
	})
	register(CatalogEntry{
		Code:        HTTPConnRefuse,
		Severity:    SeverityError,
		UserMessage: "Connection refused by the server at the configured URL.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Test reachability", Command: "curl -v <server-url>"},
			{Type: FixStepLink, Label: "Connectivity checklist", URL: docsURL(HTTPConnRefuse)},
		},
		DocsURL: docsURL(HTTPConnRefuse),
	})
	register(CatalogEntry{
		Code:        HTTPTimeout,
		Severity:    SeverityWarn,
		UserMessage: "The upstream server did not respond in time. This is usually transient.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Test reachability", Command: "curl -v <server-url>"},
			{Type: FixStepLink, Label: "Upstream status page", URL: docsURL(HTTPTimeout)},
		},
		DocsURL: docsURL(HTTPTimeout),
	})
	// The four codes below are deliberately NOT RetryPermanent. A rate limit
	// clears, a reset connection re-dials, a cancellation was ours, and even the
	// generic 4xx bucket holds 408 (request timeout). Omitting Retry leaves them
	// on the zero RetryClass — exactly what MCPX_UNKNOWN_UNCLASSIFIED carried
	// before this change, so naming these failures changes the message a user
	// reads and nothing about whether mcpproxy keeps retrying them (GH #1145).
	register(CatalogEntry{
		Code:        HTTPConnReset,
		Severity:    SeverityWarn,
		UserMessage: "The connection to the server was reset before a reply arrived. This is usually transient.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Retry the request and watch the connection", Command: "curl -v --max-time 30 <server-url>"},
			{Type: FixStepCommand, Label: "Check for an intercepting proxy", Command: "env | grep -i proxy"},
			{Type: FixStepLink, Label: "Connectivity checklist", URL: docsURL(HTTPConnReset)},
		},
		DocsURL: docsURL(HTTPConnReset),
	})
	register(CatalogEntry{
		Code:        HTTPRateLimited,
		Severity:    SeverityWarn,
		UserMessage: "The server is rate-limiting mcpproxy (429 Too Many Requests). mcpproxy backs off before retrying, and waits out the server's Retry-After header when it sends one.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Read the server's Retry-After header", Command: "curl -sS -o /dev/null -D - <server-url>"},
			{Type: FixStepLink, Label: "Rate limits and back-off", URL: docsURL(HTTPRateLimited)},
		},
		DocsURL: docsURL(HTTPRateLimited),
	})
	register(CatalogEntry{
		Code:        HTTPClientErr,
		Severity:    SeverityError,
		UserMessage: "The server rejected the request with a 4xx status. The exact status is in the error detail below.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Reproduce the request and read the status and body", Command: "curl -v <server-url>"},
			{Type: FixStepCommand, Label: "Check the configured URL", Command: "mcpproxy upstream list -o json"},
			{Type: FixStepLink, Label: "HTTP status troubleshooting", URL: docsURL(HTTPClientErr)},
		},
		DocsURL: docsURL(HTTPClientErr),
	})
	register(CatalogEntry{
		Code:        HTTPCanceled,
		Severity:    SeverityInfo,
		UserMessage: "The connection attempt was canceled — usually a shutdown, a config reload, or a manual disconnect. No action needed unless it repeats.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Check the server's current state", Command: "mcpproxy upstream list"},
			{Type: FixStepLink, Label: "Connection lifecycle", URL: docsURL(HTTPCanceled)},
		},
		DocsURL: docsURL(HTTPCanceled),
	})
	// NOT RetryPermanent, however deterministic the name sounds: mcp-go returns
	// its ErrLegacySSEServer sentinel for ANY 4xx on the initialize POST except
	// 401 (client/transport/streamable_http.go). A 429 from a rate-limited
	// upstream — or a 403/404/408 during a deploy — arrives as this exact code,
	// and parking on it would strand a server that is merely busy (GH #1145
	// review).
	register(CatalogEntry{
		Code:        HTTPLegacySSE,
		Severity:    SeverityError,
		UserMessage: "This endpoint rejected the streamable-HTTP handshake; it looks like a legacy SSE server.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Choosing the right transport", URL: docsURL(HTTPLegacySSE)},
		},
		DocsURL: docsURL(HTTPLegacySSE),
	})
}

// --- DOCKER --------------------------------------------------------------

func seedDOCKER() {
	register(CatalogEntry{
		Code:        DockerDaemonDown,
		Severity:    SeverityError,
		UserMessage: "The Docker daemon is not reachable. stdio isolation cannot run.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Check Docker status", Command: "docker info"},
			{Type: FixStepLink, Label: "Install/start Docker", URL: docsURL(DockerDaemonDown)},
		},
		DocsURL: docsURL(DockerDaemonDown),
	})
	register(CatalogEntry{
		Code:        DockerImagePullFailed,
		Severity:    SeverityError,
		UserMessage: "Docker failed to pull the isolation image.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Pull manually", Command: "docker pull <image>"},
			{Type: FixStepLink, Label: "Offline installation", URL: docsURL(DockerImagePullFailed)},
		},
		DocsURL: docsURL(DockerImagePullFailed),
	})
	register(CatalogEntry{
		Code:        DockerNoPermission,
		Severity:    SeverityError,
		UserMessage: "The current user lacks permission to talk to the Docker socket.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Add user to docker group (Linux)", Command: "sudo usermod -aG docker $USER && newgrp docker"},
			{Type: FixStepLink, Label: "Permission fixes per platform", URL: docsURL(DockerNoPermission)},
		},
		DocsURL: docsURL(DockerNoPermission),
	})
	register(CatalogEntry{
		Code:        DockerSnapAppArmor,
		Severity:    SeverityWarn,
		UserMessage: "snap-installed Docker with AppArmor blocks mcpproxy's scanner. Either switch Docker flavour or disable the scanner for this server.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Switch to non-snap Docker (Desktop/Colima/rootless)", URL: docsURL(DockerSnapAppArmor)},
			{Type: FixStepButton, Label: "Disable scanner for this server (dry-run)", FixerKey: "server_disable_scanner", Destructive: true},
		},
		DocsURL: docsURL(DockerSnapAppArmor),
	})
	register(CatalogEntry{
		Code:        DockerCLINotFound,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "Docker isolation is enabled but the `docker` command could not be found. Install Docker, or add its CLI to your PATH.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Check docker is on PATH", Command: "docker --version"},
			{Type: FixStepLink, Label: "Install Docker / enable the CLI", URL: docsURL(DockerCLINotFound)},
		},
		DocsURL: docsURL(DockerCLINotFound),
	})
	register(CatalogEntry{
		Code:        DockerExecNotFound,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "The Docker image is missing the interpreter this server needs (e.g. the image has no `uvx`/`node`). Pick an image that includes it.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Choosing a Docker isolation image", URL: docsURL(DockerExecNotFound)},
		},
		DocsURL: docsURL(DockerExecNotFound),
	})
	register(CatalogEntry{
		Code:     DockerMissingToolchain,
		Severity: SeverityError,
		UserMessage: "The Docker image is missing a tool this server needs at runtime (e.g. no `git` for a `git+https://…` dependency). " +
			"Use an image that ships it, or drop a per-server `isolation.image` override so mcpproxy can pick one.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Check whether the image has the tool", Command: "docker run --rm --entrypoint sh <image> -c 'git --version'"},
			{Type: FixStepLink, Label: "Choosing a Docker isolation image", URL: docsURL(DockerMissingToolchain)},
		},
		DocsURL: docsURL(DockerMissingToolchain),
	})
	register(CatalogEntry{
		Code:        DockerOCIRuntime,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "The Docker container failed to start (OCI runtime error). This is often an image/CPU architecture mismatch.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Troubleshooting OCI runtime errors", URL: docsURL(DockerOCIRuntime)},
		},
		DocsURL: docsURL(DockerOCIRuntime),
	})
}

// --- CONFIG --------------------------------------------------------------

func seedCONFIG() {
	register(CatalogEntry{
		Code:        ConfigDeprecatedField,
		Severity:    SeverityWarn,
		UserMessage: "The configuration uses a deprecated field that will be removed in a future release.",
		FixSteps: []FixStep{
			{Type: FixStepButton, Label: "Preview migration (dry-run)", FixerKey: "config_migrate_deprecated", Destructive: true},
			{Type: FixStepLink, Label: "Migration notes", URL: docsURL(ConfigDeprecatedField)},
		},
		DocsURL: docsURL(ConfigDeprecatedField),
	})
	register(CatalogEntry{
		Code:        ConfigParseError,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "mcpproxy could not parse the configuration file.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Validate JSON", Command: "jq . ~/.mcpproxy/mcp_config.json"},
			{Type: FixStepLink, Label: "Config reference", URL: docsURL(ConfigParseError)},
		},
		DocsURL: docsURL(ConfigParseError),
	})
	register(CatalogEntry{
		Code:        ConfigInvalidCommand,
		Retry:       RetryPermanent,
		Severity:    SeverityError,
		UserMessage: "This server's command has nothing to run — a package runner like npx or uvx needs the package name in \"args\".",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Show this server's config", Command: "mcpproxy upstream get <server> -o json"},
			{Type: FixStepLink, Label: "Server configuration reference", URL: docsURL(ConfigInvalidCommand)},
		},
		DocsURL: docsURL(ConfigInvalidCommand),
	})
	register(CatalogEntry{
		Code:        ConfigMissingSecret,
		Severity:    SeverityError,
		UserMessage: "The configuration references a secret that is not defined.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "List secrets", Command: "mcpproxy secret list"},
			{Type: FixStepLink, Label: "Secret references", URL: docsURL(ConfigMissingSecret)},
		},
		DocsURL: docsURL(ConfigMissingSecret),
	})
}

// --- QUARANTINE ----------------------------------------------------------

func seedQUARANTINE() {
	register(CatalogEntry{
		Code:        QuarantinePendingApproval,
		Severity:    SeverityWarn,
		UserMessage: "This server has tools pending security approval; they will not run until approved.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Open quarantine panel", URL: docsURL(QuarantinePendingApproval)},
		},
		DocsURL: docsURL(QuarantinePendingApproval),
	})
	register(CatalogEntry{
		Code:        QuarantineToolChanged,
		Severity:    SeverityWarn,
		UserMessage: "One or more tools changed since last approval; re-approval is required (rug-pull protection).",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Review the diff", URL: docsURL(QuarantineToolChanged)},
		},
		DocsURL: docsURL(QuarantineToolChanged),
	})
}

// --- NETWORK -------------------------------------------------------------

func seedNETWORK() {
	register(CatalogEntry{
		Code:        NetworkProxyMisconfig,
		Severity:    SeverityWarn,
		UserMessage: "System HTTP proxy variables appear misconfigured.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Print proxy env", Command: "env | grep -i proxy"},
			{Type: FixStepLink, Label: "Proxy configuration", URL: docsURL(NetworkProxyMisconfig)},
		},
		DocsURL: docsURL(NetworkProxyMisconfig),
	})
	register(CatalogEntry{
		Code:        NetworkOffline,
		Severity:    SeverityError,
		UserMessage: "Network appears to be offline.",
		FixSteps: []FixStep{
			{Type: FixStepCommand, Label: "Ping", Command: "ping -c 2 1.1.1.1"},
			{Type: FixStepLink, Label: "Offline troubleshooting", URL: docsURL(NetworkOffline)},
		},
		DocsURL: docsURL(NetworkOffline),
	})
}

// --- UPDATE --------------------------------------------------------------

// seedUPDATE registers the tray auto-update failure stages (spec 095). The
// entries exist so the codes are catalog-members — the gate the anonymity
// scanner and prechurn filter apply before a code may be transmitted. The
// messages/fix steps are written for the docs page and the CLI catalog listing;
// the failure dialog itself is rendered by the tray, not from these entries.
func seedUPDATE() {
	const releasesURL = "https://github.com/smart-mcp-proxy/mcpproxy-go/releases"
	register(CatalogEntry{
		Code:        UpdateAppcastFailed,
		Severity:    SeverityWarn,
		UserMessage: "The app could not check for updates: the update feed was unreachable or unreadable.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Update troubleshooting", URL: docsURL(UpdateAppcastFailed)},
			{Type: FixStepLink, Label: "Download the latest release manually", URL: releasesURL},
		},
		DocsURL: docsURL(UpdateAppcastFailed),
	})
	register(CatalogEntry{
		Code:        UpdateDownloadFailed,
		Severity:    SeverityWarn,
		UserMessage: "The app found an update but could not download it.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Update troubleshooting", URL: docsURL(UpdateDownloadFailed)},
			{Type: FixStepLink, Label: "Download the latest release manually", URL: releasesURL},
		},
		DocsURL: docsURL(UpdateDownloadFailed),
	})
	register(CatalogEntry{
		Code:        UpdateInstallFailed,
		Severity:    SeverityWarn,
		UserMessage: "The update downloaded but could not be verified or installed.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Update troubleshooting", URL: docsURL(UpdateInstallFailed)},
			{Type: FixStepLink, Label: "Download the latest release manually", URL: releasesURL},
		},
		DocsURL: docsURL(UpdateInstallFailed),
	})
	register(CatalogEntry{
		Code:        UpdateOtherFailed,
		Severity:    SeverityWarn,
		UserMessage: "The update attempt failed for an unrecognized reason.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Update troubleshooting", URL: docsURL(UpdateOtherFailed)},
			{Type: FixStepLink, Label: "Download the latest release manually", URL: releasesURL},
		},
		DocsURL: docsURL(UpdateOtherFailed),
	})
}

// --- UNKNOWN -------------------------------------------------------------

func seedUNKNOWN() {
	register(CatalogEntry{
		Code:        UnknownUnclassified,
		Severity:    SeverityError,
		UserMessage: "mcpproxy could not classify this failure. Please file a bug report so we can add a specific code.",
		FixSteps: []FixStep{
			{Type: FixStepLink, Label: "Report a bug", URL: "https://github.com/smart-mcp-proxy/mcpproxy-go/issues/new"},
		},
		DocsURL: docsURL(UnknownUnclassified),
	})
}
