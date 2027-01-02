import Foundation

// MARK: - API Client Errors

/// Errors specific to the MCPProxy REST API client.
enum APIClientError: Error, LocalizedError {
    case notReady
    case httpError(statusCode: Int, message: String)
    case decodingError(underlying: Error)
    case noData
    case invalidURL(String)
    /// A 409 from the connect write, carrying the core's own discriminator:
    /// `precondition_failed` (the previewed state drifted — re-preview) versus
    /// `already_exists` (the legacy conflict). Callers must be able to tell them
    /// apart without string matching (contracts §2, research D9).
    ///
    /// `displayPath`/`reloadHint` (review round 3 finding): the core fills
    /// both on every ConnectResult branch, conflicts included (FR-037/
    /// FR-042's "populated for every result whose ConfigPath is known"), but
    /// `connectConflict(from:)` used to keep only `action`/`message` and drop
    /// them — so no conflict/failure UI state could ever show the path or
    /// reload hint the success path already renders.
    case connectConflict(action: String, message: String, displayPath: String? = nil, reloadHint: String? = nil)
    /// An administrative write was attempted while the app is not talking to the
    /// core over its private local socket. Never sent, by design.
    case socketRequired
    /// A non-2xx answer from a Profiles v3 route (Spec 108-k K1): the status and
    /// the FULL structured body, so a caller can branch on `code`, highlight the
    /// offending `field`, list `used_by`, or render the guard's `fixes`.
    case service(status: Int, body: ServiceErrorBody)

    var errorDescription: String? {
        switch self {
        case .notReady:
            return "Core is not ready"
        case .httpError(let statusCode, let message):
            return "HTTP \(statusCode): \(message)"
        case .decodingError(let underlying):
            return "Decoding error: \(underlying.localizedDescription)"
        case .noData:
            return "No data in response"
        case .invalidURL(let url):
            return "Invalid URL: \(url)"
        case .connectConflict(_, let message, _, _):
            return message
        case .service(_, let body):
            return body.error
        case .socketRequired:
            return "This action requires MCPProxy's private local socket; "
                + "the app is currently talking to the core over TCP."
        }
    }
}

// MARK: - API Client

/// Async/await REST API client for the mcpproxy core server.
///
/// Uses Unix domain socket transport when available, falling back to TCP.
/// All methods throw `APIClientError` on failure.
actor APIClient {
    private let session: URLSession
    private let baseURL: String
    private let apiKey: String?

    /// Where a fire-and-forget call's single failure line goes (Spec 095
    /// FR-010). Injected so a test can read what was written; nothing else in
    /// this client logs, and nothing here may log a body or a URL.
    private let log: @Sendable (String) -> Void

    /// Which transport this client was configured for.
    ///
    /// The core treats socket callers as administrative, so the native form
    /// gates its mutating controls on this identity (research D6). It is derived
    /// from the configured endpoint, never probed — a probe answers "is the
    /// socket up right now", which is a different question from "is this client
    /// an administrative caller at all".
    enum TransportKind: Equatable {
        case unixSocket
        case tcp
    }

    /// Transport identity of this client. `nonisolated` because callers need it
    /// synchronously to decide whether a control is even enabled.
    nonisolated let transportKind: TransportKind

    /// Returns an absolute URL for an advertised MCP endpoint path, for
    /// copyable client configuration examples in the native Clients hub.
    func endpointURL(_ path: String) -> String {
        Self.endpointURL(path, baseURL: baseURL)
    }

    /// Compose an advertised endpoint using the daemon's observed Web UI
    /// address. The API client's socket fallback URL may use the default port
    /// even when the daemon is listening elsewhere.
    nonisolated static func endpointURL(_ path: String, baseURL: String) -> String {
        baseURL + (path.hasPrefix("/") ? path : "/" + path)
    }

    /// Create an API client.
    ///
    /// - Parameters:
    ///   - socketPath: Path to the Unix socket, or `nil` to use the default.
    ///     Pass an empty string to force TCP-only mode.
    ///   - baseURL: TCP base URL. Used as fallback or when socket is unavailable.
    ///   - apiKey: Optional API key for authentication.
    ///   - requestTimeout: Per-request timeout. The default is deliberately
    ///     generous; a liveness probe wants something much shorter so one slow
    ///     response cannot stall it (see `CoreProcessManager.probeTimeout`).
    init(
        socketPath: String? = nil,
        baseURL: String = "http://127.0.0.1:8080",
        apiKey: String? = nil,
        requestTimeout: TimeInterval = 30,
        log: @escaping @Sendable (String) -> Void = { NSLog("%@", $0) }
    ) {
        self.baseURL = baseURL
        self.apiKey = apiKey
        self.log = log

        // Unix socket is the default and preferred transport.
        // Only fall back to TCP if explicitly requested (empty socketPath string).
        // The SocketURLProtocol checks socket availability per-request,
        // so it's safe to register even before the socket file exists.
        if let path = socketPath, path.isEmpty {
            // Explicitly requested TCP-only
            self.session = SocketTransport.makeTCPSession(timeout: requestTimeout)
            self.transportKind = .tcp
        } else {
            // Always use socket-backed session — SocketURLProtocol falls through
            // to standard networking if the socket file doesn't exist yet.
            self.session = SocketTransport.makeURLSession(socketPath: socketPath, timeout: requestTimeout)
            self.transportKind = .unixSocket
        }
    }

    /// Create an API client with an explicit URLSession (for testing).
    ///
    /// A stubbed session has no transport of its own, so tests state the
    /// identity they mean to exercise.
    init(
        session: URLSession,
        baseURL: String = "http://127.0.0.1:8080",
        apiKey: String? = nil,
        transportKind: TransportKind = .unixSocket,
        log: @escaping @Sendable (String) -> Void = { NSLog("%@", $0) }
    ) {
        self.session = session
        self.baseURL = baseURL
        self.apiKey = apiKey
        self.transportKind = transportKind
        self.log = log
    }

    // MARK: - Health

    /// Check if the core is ready to accept requests.
    /// Returns `true` if `/healthz/ready` returns 200.
    func ready() async throws -> Bool {
        let (_, response) = try await performRequest(path: "/ready", method: "GET")
        _ = response // suppress unused warning
        return true
    }

    /// Fetch the full status snapshot from `GET /api/v1/status`.
    func status() async throws -> StatusResponse {
        return try await fetchWrapped(path: "/api/v1/status")
    }

    /// Fetch server info from `GET /api/v1/info`.
    func info() async throws -> InfoResponse {
        return try await fetchWrapped(path: "/api/v1/info")
    }

    // MARK: - Clients hub (Spec 109-h)

    /// Presence-only list. The core does not inspect client config contents for
    /// this request; use `clientPresence(_:)` only after the user expands a row.
    func clients() async throws -> [ClientPresenceRecord] {
        let response: ClientsResponse = try await fetchWrapped(path: "/api/v1/clients")
        return response.clients
    }

    /// One presence row including recent sessions, fetched on explicit demand.
    func clientPresence(_ id: String) async throws -> ClientPresenceRecord {
        try await fetchWrapped(path: "/api/v1/clients/\(id.uriComponentEncoded)")
    }

    /// The served routing mode, its restart-pending value, and every MCP path.
    func routing() async throws -> RoutingInfo {
        try await fetchWrapped(path: "/api/v1/routing")
    }

    // MARK: - Docker & Diagnostics

    /// Docker status response from `GET /api/v1/docker/status`.
    struct DockerStatusResponse: Codable {
        let dockerAvailable: Bool
        let recoveryMode: Bool?
        enum CodingKeys: String, CodingKey {
            case dockerAvailable = "docker_available"
            case recoveryMode = "recovery_mode"
        }
    }

    /// Diagnostics response from `GET /api/v1/diagnostics`.
    struct DiagnosticsResponse: Codable {
        let dockerStatus: DockerStatusInfo?
        let quarantineEnabled: Bool?
        struct DockerStatusInfo: Codable {
            let available: Bool
        }
        enum CodingKeys: String, CodingKey {
            case dockerStatus = "docker_status"
            case quarantineEnabled = "quarantine_enabled"
        }
    }

    /// Fetch Docker availability from `GET /api/v1/docker/status`.
    func dockerStatus() async throws -> Bool {
        let response: DockerStatusResponse = try await fetchWrapped(path: "/api/v1/docker/status")
        return response.dockerAvailable
    }

    /// Fetch diagnostics (includes Docker + quarantine status).
    func diagnostics() async throws -> DiagnosticsResponse {
        return try await fetchWrapped(path: "/api/v1/diagnostics")
    }

    /// Fetch the needs-attention list from `GET /api/v1/attention`
    /// (Spec 109 FR-001): the one list the Web UI Home page, the tray
    /// "Needs Attention" group and Home section, and the CLI's
    /// `attention`/`status`/`doctor` commands all read.
    func attention() async throws -> AttentionResponse {
        return try await fetchWrapped(path: "/api/v1/attention")
    }

    /// Pending browser sign-in requests (Spec 132). `nil` while the feature is
    /// off (the core answers 404 `feature_disabled`), so the tray shows nothing.
    func signInRequests() async throws -> [SignInWire.Summary]? {
        do {
            return try await fetchWrapped(path: "/api/v1/oauth/authorizations")
        } catch APIClientError.httpError(let status, _) where status == 404 {
            return nil
        }
    }

    func reviewQueue() async throws -> ReviewQueueResponse { try await fetchWrapped(path: "/api/v1/review") }
    func serverReview(_ name: String) async throws -> ServerReviewResponse { try await fetchWrapped(path: "/api/v1/servers/\(Self.escapePathComponent(name))/review") }
    func startSecurityScan(_ id: String) async throws { try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/scan") }
    func discoverServerTools(_ id: String) async throws { try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/discover-tools") }
    func blockSpecificTools(_ id: String, tools: [String]) async throws { try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/tools/block", body: ["tools": tools]) }

    // MARK: - Servers

    /// List all upstream servers from `GET /api/v1/servers`.
    func servers() async throws -> [ServerStatus] {
        let response: ServersListResponse = try await fetchWrapped(path: "/api/v1/servers")
        return response.servers
    }

    /// Percent-encode one PATH segment.
    ///
    /// Server names are only validated against `:` (see
    /// `internal/config/server_name_validation_test.go`), so `my/server` or
    /// `my server` are legal names that would otherwise split the path into
    /// extra segments and 404 — or, worse, address a different route. Every
    /// `/servers/{id}/…` action the tray menu can fire goes through this.
    static func escapePathComponent(_ value: String) -> String {
        let unreserved = CharacterSet(
            charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~")
        return value.addingPercentEncoding(withAllowedCharacters: unreserved) ?? ""
    }

    /// Enable a server via `POST /api/v1/servers/{id}/enable`.
    func enableServer(_ id: String) async throws {
        try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/enable")
    }

    /// Disable a server via `POST /api/v1/servers/{id}/disable`.
    func disableServer(_ id: String) async throws {
        try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/disable")
    }

    /// Restart a server via `POST /api/v1/servers/{id}/restart`.
    func restartServer(_ id: String) async throws {
        try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/restart")
    }

    /// Trigger OAuth login for a server via `POST /api/v1/servers/{id}/login`.
    /// `signInURL` confirms the server's own sign-in page (`health.sign_in_url`)
    /// after the user saw it; use `URLSignIn.login` rather than passing it here.
    func loginServer(_ id: String, signInURL: String? = nil) async throws {
        try await postAction(
            path: "/api/v1/servers/\(Self.escapePathComponent(id))/login",
            body: signInURL.map { ["sign_in_url": $0] as [String: Any] }
        )
    }

    /// Quarantine a server via `POST /api/v1/servers/{id}/quarantine`.
    func quarantineServer(_ id: String) async throws {
        try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/quarantine")
    }

    /// Approve a quarantined server through the scan gate. This is the only
    /// native path that may release quarantine. `expectedHashes` (tool name ->
    /// the review's `current_hash`) binds the approval to the reviewed
    /// definitions: the core answers 409 "out of date" and approves nothing when
    /// one changed or an unreviewed tool appeared. Nil sends an unbound request.
    func securityApproveServer(_ id: String, force: Bool = false, block: [String] = [], expectedHashes: [String: String]? = nil) async throws {
        var body: [String: Any] = ["force": force, "block": block]
        if let expectedHashes { body["expected_hashes"] = expectedHashes }
        try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/security/approve", body: body)
    }

    /// Reject a quarantined server after reviewing its captured definitions.
    func securityRejectServer(_ id: String) async throws {
        try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/security/reject")
    }

    /// Approve all pending/changed tools for a server via `POST /api/v1/servers/{id}/tools/approve`.
    func approveTools(_ id: String) async throws {
        try await postAction(path: "/api/v1/servers/\(id)/tools/approve", body: ["approve_all": true])
    }

    /// Delete a server via `DELETE /api/v1/servers/{id}`.
    func deleteServer(_ id: String) async throws {
        try await deleteAction(path: "/api/v1/servers/\(id)")
    }

    /// Update a server via `PATCH /api/v1/servers/{name}`.
    func updateServer(_ name: String, updates: [String: Any]) async throws {
        let bodyData = try JSONSerialization.data(withJSONObject: updates)
        let (data, response) = try await performRequest(path: "/api/v1/servers/\(name)", method: "PATCH", body: bodyData)
        if let errorResponse = try? JSONDecoder().decode(APIErrorResponse.self, from: data),
           !errorResponse.success, let message = errorResponse.error {
            throw APIClientError.httpError(statusCode: response.statusCode, message: message)
        }
    }

    /// Store a value in the OS keyring under `name` and return the
    /// `${keyring:name}` reference string. Kept for callers that have
    /// the plaintext on the client side; the Headers / Environment
    /// Variables "Convert to secret" flow uses the atomic
    /// `convertConfigToSecret` below instead.
    func storeSecret(name: String, value: String) async throws -> String {
        _ = try await postAction(
            path: "/api/v1/secrets",
            body: ["name": name, "value": value, "type": "keyring"]
        )
        return "${keyring:\(name)}"
    }

    /// Atomically move a header / env value out of `mcp_config.json` and
    /// into the OS keyring. The backend reads the real value from the
    /// loaded config (so the client never has to possess it — useful
    /// when the API redacts what we see), stores it in keyring under
    /// `secretName`, and rewrites the config field with the
    /// `${keyring:<name>}` reference.
    func convertConfigToSecret(serverName: String, scope: String, key: String, secretName: String) async throws {
        _ = try await postAction(
            path: "/api/v1/servers/\(serverName)/config-to-secret",
            body: ["scope": scope, "key": key, "secret_name": secretName]
        )
    }

    /// Every keyring/env secret reference currently configured (masked), via
    /// `GET /api/v1/secrets/refs`. Used by the Add Server sheet's secret
    /// toggle (Spec 109 FR-065) as the "taken names" set before computing a
    /// new `SecretRefName`.
    func getSecretRefs() async throws -> [SecretRefEntry] {
        let response: SecretRefsResponse = try await fetchWrapped(path: "/api/v1/secrets/refs")
        return response.refs
    }

    /// Keyring capability for add forms. The response has no secret values.
    func keyringAvailability() async throws -> KeyringAvailability {
        try await fetchWrapped(path: "/api/v1/secrets/config")
    }

    /// Delete a keyring secret via `DELETE /api/v1/secrets/{name}?type=keyring`.
    /// Used to roll back a secret this session's own Add Server flow just
    /// wrote, when the add itself then fails (FR-065) — never a pre-existing
    /// entry, since callers only ever pass back a ref they just got from
    /// `storeSecret`.
    func deleteSecret(name: String, type: String = "keyring") async throws {
        try await deleteAction(path: "/api/v1/secrets/\(name.uriComponentEncoded)?type=\(type.uriComponentEncoded)")
    }

    // MARK: - Connect (Client Registration)

    /// Client status model returned by `GET /api/v1/connect` (list, existence
    /// checks only) and `GET /api/v1/connect/{id}` (detail, one on-demand read).
    ///
    /// Every spec-091 addition is optional: a core older than this app sends
    /// none of them, and a list that refuses to decode is a much worse outcome
    /// than a row rendered with defaults.
    struct ClientStatus: Codable, Identifiable, Equatable {
        var id: String { clientId }
        let clientId: String
        let name: String
        let configPath: String
        let exists: Bool
        let connected: Bool
        let supported: Bool
        let reason: String?
        /// Icon slug from the core registry ("claude-code", "cursor", …) — a
        /// registry identity, NOT an SF Symbol name; see `symbolName`.
        let icon: String?
        /// Entry name under which mcpproxy is registered, when connected.
        let serverName: String?
        /// Resolved by the detail read; absent in the content-read-free list.
        let accessState: ConnectAccessState?
        /// Actionable fix text, populated only when access is denied.
        let remediation: String?
        /// Caveat for a supported client (e.g. a bridge requirement).
        let note: String?
        /// Connects through a stdio bridge; connectable without an existing config.
        let bridge: Bool?
        /// Every config location the core's existence check consults, highest
        /// precedence first (e.g. OpenCode's opencode.jsonc then opencode.json).
        let checkedPaths: [String]?
        /// `config_path` with the home directory shortened to "~" (Spec 109-b
        /// FR-037), for display; nil for a core that predates this field.
        let displayPath: String?
        /// This client's instruction for making a freshly-written config take
        /// effect (Spec 109-b FR-037/FR-042), e.g. "Restart Cursor to load
        /// MCPProxy". Nil for an unsupported client or an older core.
        let reloadHint: String?
        /// Spec 108-c (108-k K21): what the client's connection carries. Nil for
        /// a core that predates client credentials.
        let credentialState: CredentialState?
        /// Spec 132: the client passed a real-client check of the browser login
        /// flow, and whether the core would accept `auth=oauth` for it right now
        /// (supported AND `mcp_oauth_enabled` on AND personal edition). The form
        /// offers the choice only for `browserLoginAvailable == true`; nil from a
        /// core that predates the feature.
        let supportsBrowserLogin: Bool?
        let browserLoginAvailable: Bool?

        enum CodingKeys: String, CodingKey {
            case credentialState = "credential_state"
            case supportsBrowserLogin = "supports_browser_login"
            case browserLoginAvailable = "browser_login_available"
            case clientId = "id"
            case name
            case configPath = "config_path"
            case exists, connected, supported, reason, icon, note, bridge
            case serverName = "server_name"
            case accessState = "access_state"
            case remediation
            case checkedPaths = "checked_paths"
            case displayPath = "display_path"
            case reloadHint = "reload_hint"
        }

        /// Name to render; a core newer than the app may report a client this
        /// build never heard of, which still renders by name (FR-009).
        var displayName: String { name.isEmpty ? clientId : name }

        /// The path to show in the UI: the home-shortened form when the core
        /// sent one, falling back to the full path for an older core.
        var effectiveDisplayPath: String { displayPath ?? configPath }

        /// SF Symbol for the row. The core's `icon` is a registry slug, so an
        /// unknown one — the newer-core case — resolves to the generic symbol
        /// rather than an empty image.
        var symbolName: String {
            switch icon ?? clientId {
            case "claude-code", "claude-desktop":
                return "brain"
            case "cursor":
                return "cursorarrow.rays"
            case "vscode", "copilot":
                return "chevron.left.forwardslash.chevron.right"
            case "windsurf":
                return "wind"
            case "codex", "opencode":
                return "terminal"
            case "gemini":
                return "sparkles"
            default:
                return "app.connected.to.app.below.fill"
            }
        }
    }

    /// Result of a connect/disconnect action.
    struct ConnectResult: Codable, Equatable {
        let success: Bool
        let client: String?
        let configPath: String?
        let backupPath: String?
        let serverName: String?
        let action: String?
        let message: String?
        /// `config_path` with the home directory shortened to "~" (Spec 109-b
        /// FR-037). Populated on every branch, not only success; nil for a
        /// core that predates this field.
        let displayPath: String?
        /// This client's instruction for making the write take effect (Spec
        /// 109-b FR-037/FR-042), e.g. "Restart Cursor to load MCPProxy". Nil
        /// for an unsupported client or a core that predates this field.
        let reloadHint: String?
        /// Spec 108-c2 (108-k K21): the MASKED credential the write embedded
        /// (`mcp_cli_••••`), never the secret, plus the binding it carries.
        let credential: String?
        let tokenName: String?
        let profile: String?
        let mode: BindingMode?
        let keyless: Bool?
        /// `finalized` when a reconnect replaced an active credential.
        let rotation: String?
        /// On an undo: the credential it revoked because the restored config no
        /// longer holds it (`credential_revoked`).
        let credentialRevoked: String?

        enum CodingKeys: String, CodingKey {
            case credentialRevoked = "credential_revoked"
            case success, client, action, message
            case configPath = "config_path"
            case backupPath = "backup_path"
            case serverName = "server_name"
            case displayPath = "display_path"
            case reloadHint = "reload_hint"
            case credential, profile, mode, keyless, rotation
            case tokenName = "token_name"
        }

        init(
            success: Bool,
            client: String? = nil,
            configPath: String? = nil,
            backupPath: String? = nil,
            serverName: String? = nil,
            action: String? = nil,
            message: String? = nil,
            displayPath: String? = nil,
            reloadHint: String? = nil,
            credential: String? = nil,
            tokenName: String? = nil,
            profile: String? = nil,
            mode: BindingMode? = nil,
            keyless: Bool? = nil,
            rotation: String? = nil,
            credentialRevoked: String? = nil
        ) {
            self.success = success
            self.client = client
            self.configPath = configPath
            self.backupPath = backupPath
            self.serverName = serverName
            self.action = action
            self.message = message
            self.displayPath = displayPath
            self.reloadHint = reloadHint
            self.credential = credential
            self.tokenName = tokenName
            self.profile = profile
            self.mode = mode
            self.keyless = keyless
            self.rotation = rotation
            self.credentialRevoked = credentialRevoked
        }

        init(from decoder: Decoder) throws {
            let container = try decoder.container(keyedBy: CodingKeys.self)
            credential = try container.decodeIfPresent(String.self, forKey: .credential)
            tokenName = try container.decodeIfPresent(String.self, forKey: .tokenName)
            profile = try container.decodeIfPresent(String.self, forKey: .profile)
            mode = try container.decodeIfPresent(BindingMode.self, forKey: .mode)
            keyless = try container.decodeIfPresent(Bool.self, forKey: .keyless)
            rotation = try container.decodeIfPresent(String.self, forKey: .rotation)
            credentialRevoked = try container.decodeIfPresent(String.self, forKey: .credentialRevoked)
            success = try container.decodeIfPresent(Bool.self, forKey: .success) ?? false
            client = try container.decodeIfPresent(String.self, forKey: .client)
            configPath = try container.decodeIfPresent(String.self, forKey: .configPath)
            backupPath = try container.decodeIfPresent(String.self, forKey: .backupPath)
            serverName = try container.decodeIfPresent(String.self, forKey: .serverName)
            action = try container.decodeIfPresent(String.self, forKey: .action)
            message = try container.decodeIfPresent(String.self, forKey: .message)
            displayPath = try container.decodeIfPresent(String.self, forKey: .displayPath)
            reloadHint = try container.decodeIfPresent(String.self, forKey: .reloadHint)
        }

        /// The path to show in the UI: the home-shortened form when the core
        /// sent one, falling back to the full path for an older core.
        var effectiveDisplayPath: String? { displayPath ?? configPath }

        /// The CLI's credential line: `Credential: mcp_cli_•••• (token
        /// client-codex, profile work-ro, locked)`; nil when the write embedded
        /// no credential (a disconnect, a refusal, a core that predates 108).
        var credentialLine: String? {
            if keyless == true { return "Credential: none (keyless)" }
            guard let credential, !credential.isEmpty else { return nil }
            let scope = (profile?.isEmpty == false) ? "profile \(profile!)" : "all servers"
            return "Credential: \(credential) (token \(tokenName ?? ""), \(scope), \(mode?.wire ?? ""))"
        }
    }

    /// Response wrapper for the client list endpoint.
    struct ClientListResponse: Codable {
        let clients: [ClientStatus]
    }

    /// Fetch all AI client statuses from `GET /api/v1/connect`.
    func connectClients() async throws -> [ClientStatus] {
        let data = try await fetchRaw(path: "/api/v1/connect")
        let decoder = JSONDecoder()
        // Try wrapped: {"success": true, "data": {"clients": [...]}}
        if let wrapper = try? decoder.decode(APIResponse<ClientListResponse>.self, from: data),
           let payload = wrapper.data {
            return payload.clients
        }
        // Try wrapped with direct array: {"success": true, "data": [...]}
        if let wrapper = try? decoder.decode(APIResponse<[ClientStatus]>.self, from: data),
           let payload = wrapper.data {
            return payload
        }
        // Try direct decode
        if let direct = try? decoder.decode(ClientListResponse.self, from: data) {
            return direct.clients
        }
        if let direct = try? decoder.decode([ClientStatus].self, from: data) {
            return direct
        }
        return []
    }

    // MARK: - Connect (native form surface, Spec 091)
    //
    // The preview-less `connectToClient` / `disconnectFromClient` pair that the
    // legacy dashboard sheet used is deliberately gone (FR-012): the only writes
    // this app can perform are the token-bound, preview-gated ones below.

    /// One client's authoritative state via `GET /api/v1/connect/{id}` — the
    /// only Connect read that opens a client config file, so it happens strictly
    /// on an explicit user selection.
    func clientDetail(_ clientId: String) async throws -> ClientStatus {
        let (data, _) = try await performRequest(
            path: "/api/v1/connect/\(clientId.uriComponentEncoded)", method: "GET")
        return try decodeConnectPayload(ClientStatus.self, from: data)
    }

    /// The no-write preview via `GET /api/v1/connect/{id}/preview?server_name=…`.
    /// The entry name is mirrored from what the subsequent write would send, so
    /// the preview describes exactly the pending change (FR-003).
    func connectPreview(
        _ clientId: String,
        serverName: String = ConnectPreviewModel.defaultServerName
    ) async throws -> ConnectPreviewModel {
        let path = "/api/v1/connect/\(clientId.uriComponentEncoded)/preview"
            + "?server_name=\(serverName.uriComponentEncoded)"
        let (data, _) = try await performRequest(path: path, method: "GET")
        return try decodeConnectPayload(ConnectPreviewModel.self, from: data)
    }

    /// Write the entry via `POST /api/v1/connect/{id}`, echoing the preview's
    /// precondition token (FR-005). A 409 surfaces as `.connectConflict` with
    /// the core's own discriminator so the caller can re-preview on drift
    /// instead of retrying blindly.
    func connect(
        _ clientId: String,
        serverName: String = ConnectPreviewModel.defaultServerName,
        force: Bool,
        preconditionToken: String?
    ) async throws -> ConnectResult {
        var body: [String: Any] = ["server_name": serverName]
        if force { body["force"] = true }
        if let preconditionToken, !preconditionToken.isEmpty {
            body["precondition_token"] = preconditionToken
        }
        return try await mutatingConnectRequest(
            path: "/api/v1/connect/\(clientId.uriComponentEncoded)", method: "POST", body: body)
    }

    /// Reverse the connect that produced `backupName` via
    /// `POST /api/v1/connect/{id}/undo`. A nil backup identity means the connect
    /// CREATED the file, and undo removes it — the core reads that from the
    /// field being absent, so an empty string must not be sent instead.
    func undoConnect(
        _ clientId: String,
        serverName: String = ConnectPreviewModel.defaultServerName,
        backupName: String?
    ) async throws -> ConnectResult {
        var body: [String: Any] = ["server_name": serverName]
        if let backupName, !backupName.isEmpty { body["backup_name"] = backupName }
        return try await mutatingConnectRequest(
            path: "/api/v1/connect/\(clientId.uriComponentEncoded)/undo", method: "POST", body: body)
    }

    /// Remove the entry via `DELETE /api/v1/connect/{id}`.
    func disconnect(
        _ clientId: String,
        serverName: String = ConnectPreviewModel.defaultServerName
    ) async throws -> ConnectResult {
        try await mutatingConnectRequest(
            path: "/api/v1/connect/\(clientId.uriComponentEncoded)",
            method: "DELETE",
            body: ["server_name": serverName]
        )
    }

    /// Shared shape of the three mutating connect calls: socket-gated, sent in
    /// strict-socket mode, and 409-aware.
    private func mutatingConnectRequest(
        path: String,
        method: String,
        body: [String: Any]
    ) async throws -> ConnectResult {
        guard transportKind == .unixSocket else { throw APIClientError.socketRequired }
        let bodyData = try JSONSerialization.data(withJSONObject: body)
        let (data, response) = try await rawRequest(
            path: path, method: method, body: bodyData, strictSocket: true)

        if response.statusCode == http409Conflict {
            throw connectConflict(from: data)
        }
        guard (200...299).contains(response.statusCode) else {
            throw APIClientError.httpError(
                statusCode: response.statusCode, message: errorMessage(from: data, response: response))
        }
        return try decodeConnectPayload(ConnectResult.self, from: data)
    }

    private var http409Conflict: Int { 409 }

    /// Build the typed conflict from a 409 body, preferring the typed result's
    /// `action` (the machine-readable discriminator) over the error string.
    private func connectConflict(from data: Data) -> APIClientError {
        let decoder = JSONDecoder()
        let result = (try? decoder.decode(APIResponse<ConnectResult>.self, from: data))?.data
            ?? (try? decoder.decode(ConnectResult.self, from: data))
        let errorText = (try? decoder.decode(APIErrorResponse.self, from: data))?.error
        return .connectConflict(
            action: result?.action ?? "conflict",
            message: result?.message ?? errorText ?? "The client configuration changed.",
            displayPath: result?.displayPath,
            reloadHint: result?.reloadHint
        )
    }

    /// Decode a payload that may or may not be enveloped.
    private func decodeConnectPayload<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
        let decoder = JSONDecoder()
        if let wrapper = try? decoder.decode(APIResponse<T>.self, from: data),
           let payload = wrapper.data {
            return payload
        }
        do {
            return try decoder.decode(T.self, from: data)
        } catch {
            throw APIClientError.decodingError(underlying: error)
        }
    }

    private func errorMessage(from data: Data, response: HTTPURLResponse) -> String {
        if let body = try? JSONDecoder().decode(APIErrorResponse.self, from: data),
           let apiError = body.error {
            return apiError
        }
        return HTTPURLResponse.localizedString(forStatusCode: response.statusCode)
    }

    // MARK: - Sessions

    /// MCP session model from `GET /api/v1/sessions`.
    ///
    /// `Equatable` (synthesised — all eleven stored properties are Equatable value
    /// types) so `AppState.updateGlanceSessions` can guard on the whole value.
    /// The tray's Clients rows render a live `toolCallCount` and `lastActivity`,
    /// which an id-only guard would freeze at the first poll's numbers.
    struct MCPSession: Codable, Identifiable, Equatable {
        var id: String
        let clientName: String?
        let clientVersion: String?
        let status: String
        let hasRoots: Bool?
        let hasSampling: Bool?
        let toolCallCount: Int?
        let totalTokens: Int?
        let startTime: String?
        /// Timestamp of the session's most recent activity. The API field is
        /// `last_activity` (Go `contracts.MCPSession.LastActivity`); decoding
        /// `last_active` silently produced nil for every session.
        let lastActivity: String?
        /// Spec 082 work session grouping the reconnects of one stretch of
        /// work. The Sessions view links a row by this id (Spec 109-k link
        /// map); a legacy row without one links by its transport `id`.
        let workSessionId: String?
        // Spec 108-e attribution (108-k K18): the credential the session
        // initialized with and its latest effective profile. Empty on legacy
        // sessions; `var` keeps the memberwise initialiser defaulting them.
        var clientId: String?
        var tokenName: String?
        var profile: String?
        /// `pin`, `binding`, `url`, `session`, `anonymous`.
        var profileSource: String?

        enum CodingKeys: String, CodingKey {
            case id
            case clientId = "client_id"
            case tokenName = "token_name"
            case profile
            case profileSource = "profile_source"
            case workSessionId = "work_session_id"
            case clientName = "client_name"
            case clientVersion = "client_version"
            case status
            case hasRoots = "has_roots"
            case hasSampling = "has_sampling"
            case toolCallCount = "tool_call_count"
            case totalTokens = "total_tokens"
            case startTime = "start_time"
            case lastActivity = "last_activity"
        }
    }

    /// Response wrapper for the sessions list endpoint.
    struct SessionsResponse: Codable {
        let sessions: [MCPSession]
        let total: Int?
        let limit: Int?
    }

    /// Fetch recent MCP sessions from `GET /api/v1/sessions`.
    func sessions(limit: Int = 5) async throws -> [MCPSession] {
        let response: SessionsResponse = try await fetchWrapped(path: "/api/v1/sessions?limit=\(limit)")
        return response.sessions
    }

    /// Fetch the retained MCP sessions for the tray glance "Clients" rows —
    /// every one of them, whatever its status (spec 090 FR-016a).
    ///
    /// This used to ask for `status=active` only, which is the wrong question
    /// for a stateless transport: a session closes after 30 minutes of silence,
    /// so the filter emptied the section for most of the day. The tray now
    /// classifies what comes back by time since last activity
    /// (`GlancePresence`), and it needs the whole retained page to do it: the
    /// dedupe (one client, many reconnections) and the summary counts run over
    /// the response, so a truncated page would understate both.
    ///
    /// The server orders by `last_activity` descending BEFORE truncating (spec
    /// 090 FR-016), so the page is the most recently used sessions rather than
    /// the most recently started ones.
    func recentSessions(limit: Int = 100) async throws -> [MCPSession] {
        let response: SessionsResponse = try await fetchWrapped(
            path: "/api/v1/sessions?limit=\(limit)"
        )
        return response.sessions
    }

    // MARK: - Activity

    /// Fetch recent activity entries from `GET /api/v1/activity`.
    func recentActivity(limit: Int = 50) async throws -> [ActivityEntry] {
        let response: ActivityListResponse = try await fetchWrapped(path: "/api/v1/activity?limit=\(limit)")
        return response.activities
    }

    /// Fetch the tray glance activity feed from `GET /api/v1/activity`.
    ///
    /// Separate from `recentActivity(limit:)` on purpose: this one carries the
    /// tool-call `type` filter, while `recentActivity` feeds the native Dashboard,
    /// which renders the FULL log (security scans, quarantine changes, OAuth).
    /// The page is deliberately the server's maximum — management built-ins are
    /// filtered client-side, so a smaller page can be filled entirely by proxy
    /// admin calls and leave the menu claiming there are no tool calls. The
    /// endpoint clamps `limit` to 100; see `AppState.glanceActivityPageSize`
    /// for why the tray takes one deep page rather than paging.
    ///
    /// `exclude_payloads=true` is what makes that page affordable. A full record
    /// carries `arguments`, `response` and `metadata`, none of which the glance
    /// renders and only one of which is truncated (at 64KB); measured against a
    /// real activity log, the newest 100 matching records are ~848KB whole and
    /// ~30KB projected — a 28x saving on a request the tray repeats every 30
    /// seconds. `recentActivity(limit:)` deliberately does NOT set it: the
    /// Dashboard renders exactly those fields.
    ///
    /// `policy_decision` is in the type filter because a blocked call is the
    /// proxy doing its job, and it is the one outcome with no other trace in the
    /// menu: a block never dispatches, so there is no `tool_call` record to
    /// stand in for it (spec 090 FR-014). Warnings and redactions ride the same
    /// record type and are rejected later, by `GlanceSelection.qualifies`.
    func glanceActivity(limit: Int = AppState.glanceActivityPageSize) async throws -> [ActivityEntry] {
        let response: ActivityListResponse = try await fetchWrapped(
            path: "/api/v1/activity?type=tool_call,internal_tool_call,policy_decision"
                + "&limit=\(limit)&exclude_payloads=true"
        )
        return response.activities
    }

    /// Fetch the usage aggregate from `GET /api/v1/activity/usage`.
    ///
    /// Served from an in-memory snapshot behind a short TTL cache — never a log
    /// scan. `top` trims the per-tool rollup the tray does not render; the
    /// timeline is global and unaffected by it.
    func usageAggregate(window: String = "24h", top: Int = 1) async throws -> UsageAggregateResponse {
        return try await fetchWrapped(path: "/api/v1/activity/usage?window=\(window)&top=\(top)")
    }

    /// Fetch the activity summary from `GET /api/v1/activity/summary`.
    func activitySummary() async throws -> ActivitySummary {
        return try await fetchWrapped(path: "/api/v1/activity/summary")
    }

    /// Fetch activity entries that contain sensitive data detections.
    func sensitiveDataCheck() async throws -> [ActivityEntry] {
        let response: ActivityListResponse = try await fetchWrapped(
            path: "/api/v1/activity?sensitive_data=true&limit=100"
        )
        return response.activities
    }

    // MARK: - Server Detail

    /// Fetch tools for a specific server from `GET /api/v1/servers/{id}/tools`.
    func serverTools(_ id: String) async throws -> [ServerTool] {
        let data = try await fetchRaw(path: "/api/v1/servers/\(id)/tools")
        let decoder = JSONDecoder()
        // Try wrapped response first
        if let wrapper = try? decoder.decode(APIResponse<ServerToolsResponse>.self, from: data),
           let payload = wrapper.data {
            return payload.tools
        }
        // Try direct decode
        if let direct = try? decoder.decode(ServerToolsResponse.self, from: data) {
            return direct.tools
        }
        // Try {"data": {"tools": [...]}} shape
        if let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
           let dataObj = json["data"] as? [String: Any],
           let toolsArray = dataObj["tools"] as? [[String: Any]] {
            let toolsData = try JSONSerialization.data(withJSONObject: toolsArray)
            return try decoder.decode([ServerTool].self, from: toolsData)
        }
        return []
    }

    /// Fetch log lines for a specific server from `GET /api/v1/servers/{id}/logs`.
    /// Handles both structured `logs` (objects) and plain `lines` (strings) response formats.
    func serverLogs(_ id: String, tail: Int = 100) async throws -> [String] {
        let data = try await fetchRaw(path: "/api/v1/servers/\(id)/logs?tail=\(tail)")
        let decoder = JSONDecoder()
        if let wrapper = try? decoder.decode(APIResponse<ServerLogsResponse>.self, from: data),
           let payload = wrapper.data {
            return payload.displayLines
        }
        if let direct = try? decoder.decode(ServerLogsResponse.self, from: data) {
            return direct.displayLines
        }
        return []
    }

    // MARK: - Add / Import Servers

    /// Add a new server via `POST /api/v1/servers`.
    func addServer(_ config: [String: Any]) async throws {
        try await postAction(path: "/api/v1/servers", body: config)
    }

    /// Fetch canonical config paths for import from `GET /api/v1/servers/import/paths`.
    func importPaths() async throws -> [CanonicalConfigPath] {
        let data = try await fetchRaw(path: "/api/v1/servers/import/paths")
        let decoder = JSONDecoder()
        if let wrapper = try? decoder.decode(APIResponse<CanonicalConfigPathsResponse>.self, from: data),
           let payload = wrapper.data {
            return payload.paths
        }
        if let direct = try? decoder.decode(CanonicalConfigPathsResponse.self, from: data) {
            return direct.paths
        }
        return []
    }

    /// Import servers from a filesystem path via `POST /api/v1/servers/import/path`.
    func importFromPath(_ path: String, format: String? = nil) async throws -> ImportResponse {
        var body: [String: Any] = ["path": path]
        if let format { body["format"] = format }
        let data = try await postRaw(path: "/api/v1/servers/import/path", body: body)
        let decoder = JSONDecoder()

        // Try the standard API envelope: {"success": true, "data": {...}}
        if let wrapper = try? decoder.decode(APIResponse<ImportResponse>.self, from: data),
           let payload = wrapper.data {
            return payload
        }

        // Check for an API error envelope: {"success": false, "error": "..."}
        if let errorResp = try? decoder.decode(APIErrorResponse.self, from: data),
           !errorResp.success, let message = errorResp.error {
            throw APIClientError.httpError(statusCode: 400, message: message)
        }

        // Fallback: try to decode the full body as ImportResponse directly.
        // If this also fails, surface the raw body so the caller can show something useful.
        do {
            return try decoder.decode(ImportResponse.self, from: data)
        } catch {
            let preview = String(data: data.prefix(200), encoding: .utf8) ?? "binary"
            throw APIClientError.decodingError(
                underlying: NSError(domain: "ImportDecode", code: -1,
                                    userInfo: [NSLocalizedDescriptionKey: "Cannot decode import response: \(preview)"])
            )
        }
    }

    /// Preview-detect a server from pasted content (URL, command line, or a
    /// JSON/TOML config) via `POST /api/v1/servers/import/json?preview=true`
    /// (Spec 109 FR-064). Never performs the import itself — the Paste tab
    /// calls `applyImportContent` once the user fills in the detected
    /// fields, which re-parses this same content server-side.
    func previewImportContent(_ content: String) async throws -> ImportPreviewResponse {
        // allow_paste_fallback (review round 4 F-E): only the Paste tab may
        // guess a bare URL or single command line when JSON/TOML detection
        // fails — every other import surface keeps getting a clear
        // detection error for a plain one-liner instead of it being
        // silently guessed at and, on apply, added with no confirmation.
        let data = try await postRaw(
            path: "/api/v1/servers/import/json?preview=true",
            body: ["content": content, "allow_paste_fallback": true]
        )
        return try Self.decodeImportPreviewResponse(data)
    }

    /// Applies (preview=false) the server detected from `content` via
    /// `POST /api/v1/servers/import/json` (Spec 109 FR-064/065, PR review
    /// round 4 F-A/F-D fix). The backend re-parses `content` itself and adds
    /// the server with the TRUE, unredacted url/command/args — the Paste
    /// tab must never reconstruct the config from a preview response, since
    /// a credential embedded directly in a URL query param or an argv flag
    /// is masked there for display (`••••23 (16 chars)`) and baking that
    /// placeholder into the real config would leave the server permanently
    /// unable to connect with no way to recover the original secret.
    /// `envOverride`/`headerOverride` carry the user's SecretToggle edits
    /// (a plain value, or a keyring ref if they chose Secret) across, since
    /// those never appeared in the preview at all. A field left blank is not
    /// an edit: it is in neither map and keeps the value the backend parses;
    /// `envSecrets`/`headerSecrets` name the ones whose parsed value the
    /// backend must move to the OS keyring. `serverName` scopes the
    /// apply to just the one entry the Paste tab previewed, matching either
    /// its raw or sanitized name server-side. Deliberately no `format` hint:
    /// detection is a pure function of content, so re-detecting the
    /// identical `content` reproduces the exact same format the preview
    /// already showed — a preview's own format string can be e.g.
    /// "claude_desktop", which the backend's format-hint parser does not
    /// accept, so passing it back as a hint would 400 the apply for those
    /// inputs. Re-detection (allow_paste_fallback) avoids that mismatch.
    func applyImportContent(
        _ content: String,
        serverName: String,
        envOverride: [String: String] = [:],
        headerOverride: [String: String] = [:],
        envSecrets: [String] = [],
        headerSecrets: [String] = []
    ) async throws -> ImportPreviewResponse {
        var body: [String: Any] = ["content": content, "server_names": [serverName], "allow_paste_fallback": true]
        if !envOverride.isEmpty { body["env_override"] = envOverride }
        if !headerOverride.isEmpty { body["header_override"] = headerOverride }
        if !envSecrets.isEmpty { body["env_secrets"] = envSecrets }
        if !headerSecrets.isEmpty { body["header_secrets"] = headerSecrets }
        let data = try await postRaw(path: "/api/v1/servers/import/json", body: body)
        return try Self.decodeImportPreviewResponse(data)
    }

    private static func decodeImportPreviewResponse(_ data: Data) throws -> ImportPreviewResponse {
        let decoder = JSONDecoder()

        if let wrapper = try? decoder.decode(APIResponse<ImportPreviewResponse>.self, from: data),
           let payload = wrapper.data {
            return payload
        }
        if let errorResp = try? decoder.decode(APIErrorResponse.self, from: data),
           !errorResp.success, let message = errorResp.error {
            throw APIClientError.httpError(statusCode: 400, message: message)
        }
        do {
            return try decoder.decode(ImportPreviewResponse.self, from: data)
        } catch {
            let preview = String(data: data.prefix(200), encoding: .utf8) ?? "binary"
            throw APIClientError.decodingError(
                underlying: NSError(domain: "ImportPreviewDecode", code: -1,
                                    userInfo: [NSLocalizedDescriptionKey: "Cannot decode import preview response: \(preview)"])
            )
        }
    }

    // MARK: - Tool Search

    /// Percent-encode one query-string VALUE.
    ///
    /// `.urlQueryAllowed` is the wrong set for a value: it deliberately leaves
    /// `&`, `=`, `+` and `?` intact, so a tool search for "a&limit=1" would
    /// silently become two parameters, and a `+` in a session id would decode
    /// as a space. Only unreserved characters survive here.
    static func escapeQueryValue(_ value: String) -> String {
        let unreserved = CharacterSet(
            charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~")
        return value.addingPercentEncoding(withAllowedCharacters: unreserved) ?? ""
    }

    /// BM25 search across every upstream tool via `GET /api/v1/index/search`.
    ///
    /// This used to call `GET /api/v1/tools?q=…`, which has no `q` parameter:
    /// it returns the full catalogue under `tools`, while this function reads
    /// `results` — so every call returned an empty array. Nothing consumed it,
    /// which is how it stayed broken; `ToolsView` (F16) is the first caller.
    ///
    /// Note the REST contract (#871): `tool.name` here is the BARE tool name
    /// with `server_name` alongside — callers assemble `server:tool` themselves.
    func searchTools(query: String, limit: Int = 50) async throws -> [SearchResult] {
        let encoded = Self.escapeQueryValue(query)
        let data = try await fetchRaw(path: "/api/v1/index/search?q=\(encoded)&limit=\(limit)")
        let decoder = JSONDecoder()
        if let wrapper = try? decoder.decode(APIResponse<SearchToolsResponse>.self, from: data),
           let payload = wrapper.data {
            return payload.results ?? []
        }
        if let direct = try? decoder.decode(SearchToolsResponse.self, from: data) {
            return direct.results ?? []
        }
        return []
    }

    /// The whole tool catalogue via `GET /api/v1/tools` — what the Tools view
    /// shows before anything is typed.
    func allTools() async throws -> [SearchTool] {
        let data = try await fetchRaw(path: "/api/v1/tools")
        let decoder = JSONDecoder()
        if let wrapper = try? decoder.decode(APIResponse<SearchToolsResponse>.self, from: data),
           let payload = wrapper.data {
            return payload.tools ?? []
        }
        if let direct = try? decoder.decode(SearchToolsResponse.self, from: data) {
            return direct.tools ?? []
        }
        return []
    }

    // MARK: - Tool Quarantine

    /// Fetch tool diff (old vs new description/schema) for a pending/changed tool.
    /// Returns a dictionary with keys like "old_description", "new_description",
    /// "old_schema", "new_schema", "status".
    func toolDiff(server: String, tool: String) async throws -> [String: Any] {
        let encodedTool = tool.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? tool
        let data = try await fetchRaw(path: "/api/v1/servers/\(server)/tools/\(encodedTool)/diff")
        // Try standard envelope first
        if let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
            if let payload = json["data"] as? [String: Any] {
                return payload
            }
            return json
        }
        return [:]
    }

    /// Approve specific tools for a server via `POST /api/v1/servers/{id}/tools/approve`.
    /// `expectedHashes` binds the approval to the reviewed definitions, as on
    /// `securityApproveServer`.
    func approveSpecificTools(_ id: String, tools: [String], expectedHashes: [String: String]? = nil) async throws {
        var body: [String: Any] = ["tools": tools]
        if let expectedHashes { body["expected_hashes"] = expectedHashes }
        try await postAction(path: "/api/v1/servers/\(Self.escapePathComponent(id))/tools/approve", body: body)
    }

    // MARK: - Generic Endpoints (for views that need raw data access)

    /// Fetch raw response data from a GET endpoint.
    /// Used by views that handle their own decoding (e.g., TokensView).
    func fetchRaw(path: String) async throws -> Data {
        let (data, _) = try await performRequest(path: path, method: "GET")
        return data
    }

    /// Execute a POST action and return the raw response data.
    /// Used by views that need to inspect the full response (e.g., token creation).
    @discardableResult
    func postRaw(path: String, body: [String: Any]? = nil) async throws -> Data {
        let bodyData: Data?
        if let body {
            bodyData = try JSONSerialization.data(withJSONObject: body)
        } else {
            bodyData = nil
        }
        let (data, _) = try await performRequest(path: path, method: "POST", body: bodyData)
        return data
    }

    /// Execute a DELETE action.
    /// Used by views that need to delete resources (e.g., token revocation).
    func deleteAction(path: String) async throws {
        let (data, response) = try await performRequest(path: path, method: "DELETE")
        if let errorResponse = try? JSONDecoder().decode(APIErrorResponse.self, from: data),
           !errorResponse.success, let message = errorResponse.error {
            throw APIClientError.httpError(statusCode: response.statusCode, message: message)
        }
    }

    /// Execute a DELETE action and return the raw response data.
    /// Used by views that need to inspect the full response (e.g., disconnect result).
    func deleteRaw(path: String) async throws -> Data {
        let (data, response) = try await performRequest(path: path, method: "DELETE")
        if let errorResponse = try? JSONDecoder().decode(APIErrorResponse.self, from: data),
           !errorResponse.success, let message = errorResponse.error {
            throw APIClientError.httpError(statusCode: response.statusCode, message: message)
        }
        return data
    }

    // MARK: - Configuration (Spec 060)

    /// Fetch the full server configuration as a JSON dictionary.
    /// GET /api/v1/config → { success, data: { config: {...} } }.
    func getConfig() async throws -> [String: Any] {
        let (data, response) = try await performRequest(path: "/api/v1/config", method: "GET")
        guard let root = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            throw APIClientError.httpError(statusCode: response.statusCode, message: "Malformed config response")
        }
        if let inner = root["data"] as? [String: Any], let cfg = inner["config"] as? [String: Any] {
            return cfg
        }
        // Some builds may return the config object directly.
        if let cfg = root["config"] as? [String: Any] { return cfg }
        throw APIClientError.httpError(statusCode: response.statusCode, message: "Config not found in response")
    }

    /// Apply a partial config update (only the changed fields) via the
    /// deep-merge PATCH endpoint, so unrelated settings and redacted secrets are
    /// never clobbered. Returns the apply-result dictionary (success,
    /// applied_immediately, requires_restart, restart_reason, changed_fields,
    /// validation_errors).
    @discardableResult
    func patchConfig(_ partial: [String: Any]) async throws -> [String: Any] {
        let bodyData = try JSONSerialization.data(withJSONObject: partial)
        let (data, response) = try await rawRequest(path: "/api/v1/config", method: "PATCH", body: bodyData)
        guard (200...299).contains(response.statusCode) else {
            throw Self.patchConfigError(status: response.statusCode, data: data)
        }
        let root = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
        if let success = root["success"] as? Bool, !success {
            let msg = (root["error"] as? String) ?? "Failed to apply configuration"
            throw APIClientError.httpError(statusCode: response.statusCode, message: msg)
        }
        return (root["data"] as? [String: Any]) ?? [:]
    }

    /// The error for a non-2xx `PATCH /config`. A guard refusal (409
    /// `binding_bypassable_without_auth`) keeps its structured body so Settings
    /// can render the fixes; everything else is the plain HTTP error.
    nonisolated static func patchConfigError(status: Int, data: Data) -> APIClientError {
        if status == 409,
           let body = try? JSONDecoder().decode(ServiceErrorBody.self, from: data),
           body.isGuardRefusal {
            return .service(status: status, body: body)
        }
        var message = HTTPURLResponse.localizedString(forStatusCode: status)
        if let errorBody = try? JSONDecoder().decode(APIErrorResponse.self, from: data),
           let apiError = errorBody.error {
            message = apiError
        }
        return .httpError(statusCode: status, message: message)
    }

    // MARK: - Private Helpers

    /// Detects the standard response envelope without caring about its payload.
    ///
    /// It answers "does this body carry a `success` field", not "is this body an
    /// envelope": a bare payload that happens to have its own `success` field
    /// probes as enveloped. That misclassification is reachable and harmless —
    /// it only chooses which of two decoding errors is reported in a diagnostic
    /// string, on a path where the body has already failed to decode both ways.
    private struct EnvelopeProbe: Decodable {
        let success: Bool
    }

    /// Fetch a resource wrapped in the standard `APIResponse` envelope.
    func fetchWrapped<T: Decodable>(path: String) async throws -> T {
        let (data, _) = try await performRequest(path: path, method: "GET")
        let decoder = JSONDecoder()
        do {
            let wrapper = try decoder.decode(APIResponse<T>.self, from: data)
            if wrapper.success, let payload = wrapper.data {
                return payload
            }
            throw APIClientError.httpError(statusCode: 200, message: wrapper.error ?? "Unknown error")
        } catch let error as APIClientError {
            throw error
        } catch let envelopeError {
            // Try decoding directly without the wrapper (some endpoints don't wrap)
            do {
                return try decoder.decode(T.self, from: data)
            } catch let bareError {
                // Both decodes failed, so one of the two errors is noise. For an
                // enveloped body the envelope error describes the real problem
                // inside `data` (a model's own throwing decoder, say), and the
                // fallback only re-fails because T's keys are one level down —
                // reporting that would mask the cause. For a genuinely unwrapped
                // body it is the other way round, which is the pre-existing
                // behaviour and stays untouched.
                let isEnveloped = (try? decoder.decode(EnvelopeProbe.self, from: data)) != nil
                throw APIClientError.decodingError(underlying: isEnveloped ? envelopeError : bareError)
            }
        }
    }

    /// Execute a POST action that returns a success/error wrapper.
    @discardableResult
    func postAction(path: String, body: [String: Any]? = nil) async throws -> Data {
        let bodyData: Data?
        if let body {
            bodyData = try JSONSerialization.data(withJSONObject: body)
        } else {
            bodyData = nil
        }
        let (data, response) = try await performRequest(path: path, method: "POST", body: bodyData)

        // Check for API-level errors in the response body
        if let errorResponse = try? JSONDecoder().decode(APIErrorResponse.self, from: data),
           !errorResponse.success, let message = errorResponse.error {
            throw APIClientError.httpError(statusCode: response.statusCode, message: message)
        }

        return data
    }

    // MARK: - Update-failure recording (Spec 095)

    /// Record one update-failure occurrence with the core.
    ///
    /// Bounded fire-and-forget (FR-010): one attempt, no retry, no user-visible
    /// consequence. Every failure mode is treated identically — an older core
    /// answering 404, a 500, a socket that is not there — because there is
    /// nothing useful to do about any of them and the dialog must not be
    /// affected by whether a counter got incremented (FR-016).
    func recordUpdateFailure(stage: UpdateFailureStage) async {
        let body = Data(#"{"stage":"\#(stage.rawValue)"}"#.utf8)
        do {
            let status = try await statusOnlyRequest(
                path: "/api/v1/telemetry/update-failure", method: "POST", body: body
            )
            guard (200...299).contains(status) else {
                log("[MCPProxy] update-failure not recorded: stage=\(stage.rawValue) status=\(status)")
                return
            }
        } catch let error as URLError {
            log("[MCPProxy] update-failure not recorded: stage=\(stage.rawValue) urlerror=\(error.errorCode)")
        } catch {
            log("[MCPProxy] update-failure not recorded: stage=\(stage.rawValue) error=\(type(of: error))")
        }
    }

    /// Send a request and read ONLY the HTTP status.
    ///
    /// Deliberately not `performRequest`/`postAction`: both decode the response
    /// body to build an error message, and FR-016 forbids depending on anything
    /// an older core might put there. The body is dropped unread.
    private func statusOnlyRequest(path: String, method: String, body: Data?) async throws -> Int {
        let (_, response) = try await rawRequest(path: path, method: method, body: body)
        return response.statusCode
    }

    /// Low-level request execution WITHOUT HTTP status validation. Returns the
    /// raw body and response for any status. Callers that need to inspect error
    /// bodies (e.g. the registry add-source flow, which reads a stable `code`)
    /// use this directly; most callers use `performRequest`, which validates.
    func rawRequest(
        path: String,
        method: String,
        body: Data? = nil,
        strictSocket: Bool = false
    ) async throws -> (Data, HTTPURLResponse) {
        guard let url = URL(string: baseURL + path) else {
            throw APIClientError.invalidURL(baseURL + path)
        }

        var request = URLRequest(url: url)
        request.httpMethod = method
        request.setValue("application/json", forHTTPHeaderField: "Accept")

        // Administrative writes must never fall back to TCP if the socket
        // disappears mid-session (research D6); the transport strips this hint
        // before anything goes on the wire.
        if strictSocket {
            request.setValue("1", forHTTPHeaderField: SocketURLProtocol.strictSocketHeader)
        }

        // Spec 042: telemetry surface header so the daemon can attribute
        // requests to the macOS tray for the surface_requests counter.
        let trayVersion = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "dev"
        request.setValue("tray/\(trayVersion)", forHTTPHeaderField: "X-MCPProxy-Client")
        let actions = TrayActions.isCounted(path: path) ? TrayActions.shared.take() : nil
        if let actions {
            request.setValue(actions.header, forHTTPHeaderField: "X-MCPProxy-Tray-Actions")
        }
        // Issue #2140: mark requests made while a window is open, so window
        // use can be told apart from menu-only use.
        if WindowPresence.isOpen {
            request.setValue("1", forHTTPHeaderField: WindowPresence.headerName)
        }

        if let body {
            request.httpBody = body
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }

        // Attach API key if configured
        if let apiKey, !apiKey.isEmpty {
            request.setValue(apiKey, forHTTPHeaderField: "X-API-Key")
        }

        let (data, urlResponse): (Data, URLResponse)
        do {
            (data, urlResponse) = try await session.data(for: request)
        } catch {
            if let actions { TrayActions.shared.restoreIfUnsent(actions, error: error) }
            throw error
        }

        guard let httpResponse = urlResponse as? HTTPURLResponse else {
            throw APIClientError.noData
        }

        return (data, httpResponse)
    }

    /// Low-level request execution with HTTP status validation.
    func performRequest(
        path: String,
        method: String,
        body: Data? = nil
    ) async throws -> (Data, HTTPURLResponse) {
        let (data, httpResponse) = try await rawRequest(path: path, method: method, body: body)

        // 2xx is success; for readiness we also treat the response as-is
        guard (200...299).contains(httpResponse.statusCode) else {
            // Try to extract error message from body
            var message = HTTPURLResponse.localizedString(forStatusCode: httpResponse.statusCode)
            if let errorBody = try? JSONDecoder().decode(APIErrorResponse.self, from: data),
               let apiError = errorBody.error {
                message = apiError
            }
            throw APIClientError.httpError(statusCode: httpResponse.statusCode, message: message)
        }

        return (data, httpResponse)
    }

    // MARK: - Registries (MCP-866 / MCP-902)

    /// List configured registries from `GET /api/v1/registries`, each tagged
    /// with provenance/trust so the UI can flag official vs custom sources.
    func registries() async throws -> [Registry] {
        let response: GetRegistriesResponse = try await fetchWrapped(path: "/api/v1/registries")
        return response.registries
    }

    /// Add a user-supplied registry source via `POST /api/v1/registries`. The
    /// server always tags an added source "custom" (provenance is NOT part of
    /// the request); provenance is informational only (MCP-1072) and servers
    /// follow the global quarantine default. Returns a structured result carrying
    /// the stable error `code` instead of throwing, mirroring the Web UI.
    func addRegistrySource(
        url: String,
        protocol proto: String? = nil,
        id: String? = nil,
        name: String? = nil
    ) async -> AddRegistrySourceResult {
        var body: [String: Any] = ["url": url]
        if let proto, !proto.isEmpty { body["protocol"] = proto }
        if let id, !id.isEmpty { body["id"] = id }
        if let name, !name.isEmpty { body["name"] = name }

        do {
            let bodyData = try JSONSerialization.data(withJSONObject: body)
            let (data, response) = try await rawRequest(path: "/api/v1/registries", method: "POST", body: bodyData)
            let decoder = JSONDecoder()

            if (200...299).contains(response.statusCode),
               let wrapper = try? decoder.decode(APIResponse<AddRegistrySourceData>.self, from: data),
               wrapper.success {
                return .ok(wrapper.data?.registry)
            }

            let errBody = try? decoder.decode(RegistryAddErrorBody.self, from: data)
            return .failure(
                code: errBody?.code,
                error: errBody?.error ?? "HTTP \(response.statusCode): \(HTTPURLResponse.localizedString(forStatusCode: response.statusCode))"
            )
        } catch {
            return .failure(code: nil, error: error.localizedDescription)
        }
    }

    /// Edit a user-added custom registry via `PUT /api/v1/registries/{id}`
    /// (MCP-1072). All fields are optional — an empty field leaves the existing
    /// value unchanged; the id is immutable. Returns a structured result carrying
    /// the stable error `code` (e.g. `registry_not_found`, `invalid_registry_url`,
    /// `registry_shadows_builtin`, `registries_locked`) instead of throwing.
    func editRegistrySource(
        id: String,
        url: String? = nil,
        name: String? = nil,
        serversURL: String? = nil
    ) async -> AddRegistrySourceResult {
        var body: [String: Any] = [:]
        if let url, !url.isEmpty { body["url"] = url }
        if let name, !name.isEmpty { body["name"] = name }
        if let serversURL, !serversURL.isEmpty { body["servers_url"] = serversURL }

        do {
            let bodyData = try JSONSerialization.data(withJSONObject: body)
            let (data, response) = try await rawRequest(
                path: "/api/v1/registries/\(id.uriComponentEncoded)", method: "PUT", body: bodyData)
            let decoder = JSONDecoder()

            if (200...299).contains(response.statusCode),
               let wrapper = try? decoder.decode(APIResponse<AddRegistrySourceData>.self, from: data),
               wrapper.success {
                return .ok(wrapper.data?.registry)
            }

            let errBody = try? decoder.decode(RegistryAddErrorBody.self, from: data)
            return .failure(
                code: errBody?.code,
                error: errBody?.error ?? "HTTP \(response.statusCode): \(HTTPURLResponse.localizedString(forStatusCode: response.statusCode))"
            )
        } catch {
            return .failure(code: nil, error: error.localizedDescription)
        }
    }

    /// Remove a user-added custom registry via `DELETE /api/v1/registries/{id}`
    /// (MCP-1057). Built-in registries cannot be removed (the backend returns
    /// `registry_not_found` / a locked error). Returns a structured result
    /// carrying the stable error `code` instead of throwing.
    func removeRegistrySource(id: String) async -> AddRegistrySourceResult {
        do {
            let (data, response) = try await rawRequest(
                path: "/api/v1/registries/\(id.uriComponentEncoded)", method: "DELETE")
            let decoder = JSONDecoder()

            if (200...299).contains(response.statusCode),
               let wrapper = try? decoder.decode(APIResponse<AddRegistrySourceData>.self, from: data),
               wrapper.success {
                return .ok(wrapper.data?.registry)
            }

            let errBody = try? decoder.decode(RegistryAddErrorBody.self, from: data)
            return .failure(
                code: errBody?.code,
                error: errBody?.error ?? "HTTP \(response.statusCode): \(HTTPURLResponse.localizedString(forStatusCode: response.statusCode))"
            )
        } catch {
            return .failure(code: nil, error: error.localizedDescription)
        }
    }

    /// Search a single registry's servers via
    /// `GET /api/v1/registries/{id}/servers?q=&limit=`. Throws on transport/HTTP
    /// errors; a 200 with an `unavailable` marker (e.g. key required) is a
    /// normal, non-throwing result that the browse view surfaces per-registry.
    func searchRegistryServers(registryID: String, query: String, limit: Int = 20) async throws -> SearchRegistryServersResponse {
        var params: [String] = ["limit=\(limit)"]
        if !query.isEmpty { params.insert("q=\(query.uriComponentEncoded)", at: 0) }
        let path = "/api/v1/registries/\(registryID.uriComponentEncoded)/servers?\(params.joined(separator: "&"))"
        return try await fetchWrapped(path: path)
    }

    /// Add a server discovered through a registry via
    /// `POST /api/v1/registries/{id}/servers/{serverId}/add`. Returns a
    /// structured result (does not throw) carrying `missingInputs` when the
    /// server needs env values the caller hasn't supplied yet.
    func addServerFromRegistry(registryID: String, serverID: String, env: [String: String]? = nil) async -> AddServerResult {
        var body: [String: Any] = [:]
        if let env, !env.isEmpty { body["env"] = env }
        let path = "/api/v1/registries/\(registryID.uriComponentEncoded)/servers/\(serverID.uriComponentEncoded)/add"
        do {
            let bodyData = try JSONSerialization.data(withJSONObject: body)
            let (data, response) = try await rawRequest(path: path, method: "POST", body: bodyData)
            if (200...299).contains(response.statusCode) {
                let body = try? JSONDecoder().decode(RegistryAddServerSuccessBody.self, from: data)
                return .ok(serverName: body?.data?.server?.name)
            }
            let err = try? JSONDecoder().decode(RegistryAddServerErrorBody.self, from: data)
            return .failure(
                message: err?.message ?? "HTTP \(response.statusCode): \(HTTPURLResponse.localizedString(forStatusCode: response.statusCode))",
                missingInputs: err?.missingInputs
            )
        } catch {
            return .failure(message: error.localizedDescription)
        }
    }

    /// Search the catalog across every enabled source (Spec 109 FR-060) via
    /// `GET /api/v1/catalog/search?q=&source=&tag=&limit=`. `source` narrows
    /// to one catalog source id; omit for "every enabled source at once".
    func searchCatalog(query: String = "", source: String? = nil, tag: String? = nil, limit: Int = 20) async throws -> CatalogSearchResponse {
        var params: [String] = ["limit=\(limit)"]
        if !query.isEmpty { params.append("q=\(query.uriComponentEncoded)") }
        if let source, !source.isEmpty { params.append("source=\(source.uriComponentEncoded)") }
        if let tag, !tag.isEmpty { params.append("tag=\(tag.uriComponentEncoded)") }
        let path = "/api/v1/catalog/search?\(params.joined(separator: "&"))"
        return try await fetchWrapped(path: path)
    }
}
