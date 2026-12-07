// HomeView.swift
// MCPProxy
//
// Home (Spec 109 FR-051, renamed from Dashboard): the needs-attention list
// first, then the hub overview, token savings, token distribution, recent
// sessions and recent tool calls.

import SwiftUI

// MARK: - Connect Clients Control

/// Home's way into the native Connect Client form (FR-012).
///
/// The dashboard used to own a sheet that connected a client *directly* — no
/// preview, no backup disclosure. That sheet is gone: this control only opens
/// the shared form, so every native config write goes through the same
/// preview-before-write path as the tray menu item.
enum DashboardConnectControl {
    static let title = "Connect Clients…"

    static func activate() {
        ConnectClientPresentation.present()
    }
}

// MARK: - Token Savings Badge

/// The Home hub's token-savings badge presentation (Spec 109 FR-073/T166).
/// The figure is a structural estimate until a real `retrieve_tools` call has
/// completed, so the hub badge says "estimate" exactly as the Token Savings
/// card below it and the Web Home chip do. Kept as a plain value so the
/// formatting and the shared wording are testable without rendering the view.
struct HomeTokenSavingsBadge {
    let metrics: TokenMetrics

    static let estimateLabel = "estimate"
    static let estimateHelp = "No retrieve_tools call has been observed yet — this is a simulated estimate from the current tool catalog, not a measured average"

    var percentText: String {
        let percent = metrics.savedTokensPercentage
        return "\(percent >= 99.995 ? "99.99" : String(format: "%.1f", percent))%"
    }

    var showsEstimate: Bool { metrics.estimated }

    var accessibilityLabel: String {
        "\(percentText) tokens saved" + (showsEstimate ? ", \(Self.estimateLabel)" : "")
    }
}

// MARK: - Home View

struct HomeView: View {
    @ObservedObject var appState: AppState
    @Environment(\.fontScale) var fontScale
    @State private var mcpSessions: [APIClient.MCPSession] = []
    /// Spec 108-k K18: profile / client / token scope of the usage summary and
    /// the sessions list (109-k's `ScopeFilter`; the parameters are hidden and
    /// never sent until the core advertises `features.scope_filters`).
    @State private var homeFilter = ScopeFilter()
    @State private var scopedUsage: UsageAggregateResponse?
    @State private var tokenNames: [String] = []
    /// Only the newest scoped reload (on the current connection) may publish.
    @State private var scopedGeneration = 0

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 20) {
                // Error banner
                if case .error(let coreError) = appState.coreState {
                    errorBanner(coreError)
                }

                // Spec 109 FR-001/FR-003/FR-051: the ONE needs-attention list
                // every surface reads, FIRST — before the hub overview.
                if !appState.attention.isEmpty {
                    attentionSection
                }

                // Spec 108-k K18: usage and sessions, scoped.
                if appState.scopeFiltersAvailable { scopeSection }

                // Hub visualization
                hubSection

                // Token savings
                tokenSavingsSection

                // Token distribution
                tokenDistributionSection

                // Recent sessions (derived from activity)
                recentSessionsSection

                // Recent tool calls table
                recentActivitySection
            }
            .padding(20)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        // Review finding: `reload_hint` ("How to restart") had no native
        // client screen and no interim feedback — clicking it did nothing.
        // 109-h adds the real `/clients?focus=<id>` screen; until then this
        // surfaces the item's own restart guidance so the button is never a
        // dead click.
        .alert(
            "How to restart",
            isPresented: Binding(
                get: { appState.pendingReloadHint != nil },
                set: { if !$0 { appState.pendingReloadHint = nil } }
            ),
            presenting: appState.pendingReloadHint
        ) { _ in
            Button("OK", role: .cancel) { appState.pendingReloadHint = nil }
        } message: { item in
            Text(item.detail ?? item.summary)
        }
        .task {
            await reloadScoped()
            if appState.scopeFiltersAvailable {
                tokenNames = ((try? await appState.apiClient?.tokens()) ?? [])
                    .filter { $0.kind != "client" }.map(\.name)
            }
        }
        .onAppear { consumeRoute() }
        .onChange(of: appState.pendingRoute) { _ in consumeRoute() }
        .onChange(of: homeFilter) { _ in Task { await reloadScoped() } }
        .onChange(of: appState.scopeFiltersAvailable) { _ in Task { await reloadScoped() } }
        // Live: an activity/session SSE event refreshes the scoped sessions and
        // usage (debounced; reloadScoped's generation guard drops stale results).
        .task(id: appState.activityVersion) {
            try? await Task.sleep(nanoseconds: 1_000_000_000)
            guard !Task.isCancelled, hasScope else { return }
            await reloadScoped()
        }
    }

    // MARK: - Scoped usage and sessions (Spec 108-k K18)

    private var hasScope: Bool {
        appState.scopeFiltersAvailable
            && (homeFilter.profile != nil || homeFilter.client != nil || homeFilter.token != nil)
    }

    private func consumeRoute() {
        let landed: ScopeFilter? = appState.consumeRoute { route in
            if case .home(let filter) = route { return filter ?? ScopeFilter() }
            return nil
        }
        guard let landed else { return }
        homeFilter.profile = landed.profile
        homeFilter.client = landed.client
        homeFilter.token = landed.token
    }

    /// Reload the sessions list and the usage summary with the current scope.
    /// Both go through `ScopeFilter.restRequest`, the one mapping every
    /// surface shares, so the parameters are exactly the contract's.
    private func reloadScoped() async {
        guard let api = appState.apiClient else { return }
        scopedGeneration += 1
        let generation = scopedGeneration
        let connection = appState.connectionGeneration
        func isCurrent() -> Bool { generation == scopedGeneration && appState.isCurrentConnection(connection) }
        let available = appState.scopeFiltersAvailable
        var sessionsFilter = homeFilter
        sessionsFilter.view = .sessions
        if let request = sessionsFilter.restRequest(for: .activity, scopeFiltersAvailable: available) {
            if let response: APIClient.SessionsResponse = try? await api.fetchScoped(request, extra: "limit=20"),
               isCurrent() {
                mcpSessions = response.sessions
            }
        }
        var usageFilter = homeFilter
        usageFilter.from = "-24h"
        if available, let request = usageFilter.restRequest(for: .usage, scopeFiltersAvailable: available) {
            let usage: UsageAggregateResponse? = try? await api.fetchScoped(request, extra: "top=1")
            if isCurrent() { scopedUsage = usage }
        } else {
            scopedUsage = nil
        }
    }

    @ViewBuilder
    private var scopeSection: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 12) {
                Label("Usage · last 24 h", systemImage: "chart.bar.xaxis")
                    .font(.scaled(.headline, scale: fontScale))
                if let usage = scopedUsage {
                    let calls = usage.timeline.reduce(0) { $0 + $1.calls }
                    let errors = usage.timeline.reduce(0) { $0 + $1.errors }
                    Text("\(calls) calls")
                        .font(.scaled(.callout, scale: fontScale).monospacedDigit())
                        .accessibilityIdentifier("home-usage-calls")
                    Text("\(errors) errors")
                        .font(.scaled(.callout, scale: fontScale).monospacedDigit())
                        .foregroundStyle(errors > 0 ? Color.red : Color.secondary)
                }
                Spacer()
            }
            HStack(spacing: 12) {
                Picker("Profile", selection: scopeBinding(\.profile)) {
                    Text("Any Profile").tag("all")
                    ForEach(homeChoices(appState.profiles.map(\.name), current: homeFilter.profile), id: \.self) { Text($0).tag($0) }
                }
                .frame(maxWidth: 200)
                .accessibilityIdentifier("home-filter-profile")
                Picker("Client", selection: scopeBinding(\.client)) {
                    Text("Any Client").tag("all")
                    ForEach(homeChoices(appState.clients.map(\.id), current: homeFilter.client), id: \.self) { Text($0).tag($0) }
                }
                .frame(maxWidth: 200)
                .accessibilityIdentifier("home-filter-client")
                Picker("Token", selection: scopeBinding(\.token)) {
                    Text("Any Token").tag("all")
                    ForEach(homeChoices(tokenNames, current: homeFilter.token), id: \.self) { Text($0).tag($0) }
                }
                .frame(maxWidth: 200)
                .accessibilityIdentifier("home-filter-token")
                if hasScope {
                    Button("Clear") { homeFilter.profile = nil; homeFilter.client = nil; homeFilter.token = nil }
                        .buttonStyle(.link)
                        .accessibilityIdentifier("home-filter-clear")
                }
            }
        }
        .padding(12)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 8))
    }

    private func scopeBinding(_ keyPath: WritableKeyPath<ScopeFilter, String?>) -> Binding<String> {
        Binding(
            get: { homeFilter[keyPath: keyPath].flatMap { $0.isEmpty ? nil : $0 } ?? "all" },
            set: { homeFilter[keyPath: keyPath] = ($0 == "all") ? nil : $0 }
        )
    }

    private func homeChoices(_ names: [String], current: String?) -> [String] {
        var all = Set(names)
        if let current, !current.isEmpty { all.insert(current) }
        return all.sorted()
    }

    // MARK: - Hub Visualization

    @ViewBuilder
    private var hubSection: some View {
        VStack(spacing: 12) {
            // Token savings badge — top center
            if let stats = appState.tokenMetrics {
                let badge = HomeTokenSavingsBadge(metrics: stats)
                HStack(spacing: 4) {
                    Image(systemName: "arrow.down.right")
                        .font(.system(size: 10 * fontScale))
                    Text(badge.percentText)
                        .font(.scaled(.title2, scale: fontScale))
                        .fontWeight(.bold)
                    Text("tokens saved")
                        .font(.scaled(.caption, scale: fontScale))
                    if badge.showsEstimate {
                        Text(HomeTokenSavingsBadge.estimateLabel)
                            .font(.scaled(.caption2, scale: fontScale))
                            .foregroundStyle(.secondary)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(Color.secondary.opacity(0.15))
                            .clipShape(Capsule())
                            .help(HomeTokenSavingsBadge.estimateHelp)
                    }
                }
                .accessibilityElement(children: .combine)
                .accessibilityLabel(badge.accessibilityLabel)
                .foregroundStyle(.green)
                .padding(.horizontal, 14)
                .padding(.vertical, 6)
                .background(Color.green.opacity(0.1))
                .clipShape(Capsule())
            }

            // Three-column hub: agents — line — shield — line — servers
            HStack(alignment: .top, spacing: 0) {
                // === LEFT COLUMN: AI Agents ===
                VStack(alignment: .leading, spacing: 8) {
                    // Single box with label inside
                    VStack(alignment: .leading, spacing: 6) {
                        Text("AI AGENTS")
                            .font(.scaled(.caption2, scale: fontScale))
                            .fontWeight(.bold)
                            .tracking(1)
                            .foregroundStyle(.secondary)

                        let connectedNames = connectedClientNames(from: mcpSessions)

                        if !connectedNames.isEmpty {
                            HStack(spacing: 6) {
                                Circle().fill(.green).frame(width: 8, height: 8)
                                Text("CONNECTED")
                                    .font(.scaled(.caption2, scale: fontScale))
                                    .fontWeight(.bold)
                                    .foregroundStyle(.secondary)
                            }
                            Text(connectedNames.joined(separator: ", "))
                                .font(.scaled(.caption, scale: fontScale))
                                .fontWeight(.medium)
                        }

                        let available = ["Claude Code", "Cursor", "VS Code", "Codex", "Gemini"]
                            .filter { name in !connectedNames.contains(name) }
                        if !available.isEmpty {
                            Text("Available: " + available.joined(separator: ", "))
                                .font(.scaled(.caption2, scale: fontScale))
                                .foregroundStyle(.tertiary)
                        }

                        if connectedNames.isEmpty {
                            Text("No agents detected")
                                .font(.scaled(.caption, scale: fontScale))
                                .foregroundStyle(.secondary)
                        }
                    }
                    .padding(12)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color(nsColor: .controlBackgroundColor))
                    .clipShape(RoundedRectangle(cornerRadius: 8))

                    // Left column buttons
                    VStack(spacing: 6) {
                        Button {
                            DashboardConnectControl.activate()
                        } label: {
                            Label(DashboardConnectControl.title, systemImage: "link")
                                .font(.scaled(.caption, scale: fontScale))
                                .frame(maxWidth: .infinity)
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.small)
                        .accessibilityLabel("Connect AI clients to MCPProxy")

                        Button {
                            NotificationCenter.default.post(name: .switchToServers, object: nil)
                            DispatchQueue.main.asyncAfter(deadline: .now() + 0.3) {
                                NotificationCenter.default.post(name: .showAddServer, object: AddServerTab.importConfig)
                            }
                        } label: {
                            Label("Import from client configs", systemImage: "square.and.arrow.down")
                                .font(.scaled(.caption, scale: fontScale))
                                .frame(maxWidth: .infinity)
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                        .accessibilityLabel("Import servers from AI client configuration files")

                        // Recent Sessions link
                        Button {
                            NotificationCenter.default.post(name: .switchToActivity, object: nil)
                        } label: {
                            HStack(spacing: 4) {
                                Image(systemName: "clock.arrow.circlepath")
                                    .font(.system(size: 10 * fontScale))
                                Text("Recent Sessions")
                                    .font(.scaled(.caption, scale: fontScale))
                            }
                        }
                        .buttonStyle(.plain)
                        .foregroundStyle(.secondary)
                        .padding(.top, 2)
                        .onHover { hovering in
                            if hovering {
                                NSCursor.pointingHand.push()
                            } else {
                                NSCursor.pop()
                            }
                        }
                    }
                }
                .frame(maxWidth: .infinity)

                // Left connection line
                HubConnectionLine(fontScale: fontScale)
                    .frame(minWidth: 60, maxWidth: .infinity)
                    .padding(.top, 55)

                // === CENTER COLUMN: MCPProxy logo + status ===
                VStack(spacing: 10) {
                    // App logo (MCPProxy shield with M C P circles)
                    if let appIcon = NSApp.applicationIconImage {
                        Image(nsImage: appIcon)
                            .resizable()
                            .aspectRatio(contentMode: .fit)
                            .frame(width: 80 * fontScale, height: 80 * fontScale)
                            .opacity(appState.coreState == .connected ? 1.0 : 0.4)
                    } else {
                        // Fallback to SF Symbol if icon not available
                        Image(systemName: "shield.fill")
                            .font(.system(size: 60 * fontScale))
                            .foregroundStyle(appState.coreState == .connected ? Color.accentColor : .gray)
                    }

                    // Status text
                    VStack(spacing: 2) {
                        Text("MCPPROXY")
                            .font(.scaled(.caption2, scale: fontScale))
                            .fontWeight(.bold)
                            .tracking(1)
                            .foregroundStyle(.primary)
                        Text(appState.coreState == .connected ? "active" : "stopped")
                            .font(.scaled(.caption, scale: fontScale))
                            .fontWeight(.medium)
                            .foregroundStyle(appState.coreState == .connected ? .green : .red)
                    }

                    // Security status badges
                    VStack(alignment: .leading, spacing: 6) {
                        // Docker isolation
                        let dockerAvailable = appState.dockerAvailable
                        HStack(spacing: 6) {
                            Image(systemName: dockerAvailable ? "checkmark.shield.fill" : "exclamationmark.triangle.fill")
                                .font(.system(size: 10 * fontScale))
                                .foregroundStyle(dockerAvailable ? .green : .orange)
                            Text(dockerAvailable ? "Docker isolation active" : "Docker isolation disabled")
                                .font(.scaled(.caption2, scale: fontScale))
                                .foregroundStyle(dockerAvailable ? .green : .orange)
                        }

                        // Quarantine protection
                        let quarantineActive = appState.quarantineEnabled
                        HStack(spacing: 6) {
                            Image(systemName: quarantineActive ? "checkmark.shield.fill" : "exclamationmark.triangle.fill")
                                .font(.system(size: 10 * fontScale))
                                .foregroundStyle(quarantineActive ? .green : .orange)
                            Text(quarantineActive ? "Quarantine protection active" : "Quarantine protection disabled")
                                .font(.scaled(.caption2, scale: fontScale))
                                .foregroundStyle(quarantineActive ? .green : .orange)
                        }

                        // Activity Log link
                        Button {
                            NotificationCenter.default.post(name: .switchToActivity, object: nil)
                        } label: {
                            HStack(spacing: 6) {
                                Image(systemName: "eye")
                                    .font(.system(size: 10 * fontScale))
                                Text("Activity Log")
                                    .font(.scaled(.caption2, scale: fontScale))
                            }
                        }
                        .buttonStyle(.plain)
                        .foregroundStyle(.secondary)
                        .onHover { hovering in
                            if hovering {
                                NSCursor.pointingHand.push()
                            } else {
                                NSCursor.pop()
                            }
                        }
                    }
                    .padding(.top, 4)
                }
                .frame(width: 200)

                // Right connection line
                HubConnectionLine(fontScale: fontScale)
                    .frame(minWidth: 60, maxWidth: .infinity)
                    .padding(.top, 55)

                // === RIGHT COLUMN: Upstream Servers ===
                VStack(alignment: .leading, spacing: 8) {
                    // Single box with label inside
                    VStack(alignment: .leading, spacing: 6) {
                        Text("UPSTREAM SERVERS")
                            .font(.scaled(.caption2, scale: fontScale))
                            .fontWeight(.bold)
                            .tracking(1)
                            .foregroundStyle(.secondary)

                        let disabled = appState.servers.filter({ !$0.enabled }).count
                        let quarantined = appState.servers.filter { $0.quarantined }.count

                        // "13 connected / 10 disabled" on one line
                        HStack(spacing: 4) {
                            Circle().fill(.green).frame(width: 8, height: 8)
                            Text("\(appState.connectedCount)")
                                .font(.scaled(.title, scale: fontScale))
                                .fontWeight(.bold)
                            Text("connected")
                                .font(.scaled(.caption, scale: fontScale))
                                .foregroundStyle(.secondary)
                            if disabled > 0 {
                                Text("/")
                                    .font(.scaled(.caption, scale: fontScale))
                                    .foregroundStyle(.tertiary)
                                Text("\(disabled) disabled")
                                    .font(.scaled(.caption, scale: fontScale))
                                    .foregroundStyle(.secondary)
                            }
                        }

                        // "197 tools"
                        Text("\(appState.totalTools) tools")
                            .font(.scaled(.caption, scale: fontScale))

                        if quarantined > 0 {
                            HStack(spacing: 4) {
                                Image(systemName: "lock.shield")
                                    .font(.system(size: 10 * fontScale))
                                    .foregroundStyle(.orange)
                                Text("\(quarantined) in quarantine")
                                    .font(.scaled(.caption2, scale: fontScale))
                                    .foregroundStyle(.orange)
                            }
                        }
                    }
                    .padding(12)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color(nsColor: .controlBackgroundColor))
                    .clipShape(RoundedRectangle(cornerRadius: 8))

                    // Right column buttons
                    VStack(spacing: 6) {
                        Button {
                            NotificationCenter.default.post(name: .switchToServers, object: nil)
                            DispatchQueue.main.asyncAfter(deadline: .now() + 0.3) {
                                NotificationCenter.default.post(name: .showAddServer, object: nil)
                            }
                        } label: {
                            Label("Add Server", systemImage: "plus")
                                .font(.scaled(.caption, scale: fontScale))
                                .frame(maxWidth: .infinity)
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.small)
                        .accessibilityLabel("Add a new upstream MCP server")
                    }
                }
                .frame(maxWidth: .infinity)
            }
        }
        .padding(.vertical, 8)
    }

    // MARK: - Needs Attention (Spec 109 FR-001)

    @ViewBuilder
    private var attentionSection: some View {
        VStack(alignment: .leading, spacing: 8) {
            Label("Needs Attention (\(appState.attention.count))", systemImage: "exclamationmark.triangle.fill")
                .font(.scaled(.headline, scale: fontScale))
                .foregroundStyle(.orange)

            VStack(spacing: 1) {
                ForEach(appState.attention) { item in
                    AttentionRow(item: item, appState: appState)
                }
            }
            .background(Color(nsColor: .controlBackgroundColor))
            .clipShape(RoundedRectangle(cornerRadius: 8))
        }
    }

    // MARK: - Token Savings

    @ViewBuilder
    private var tokenSavingsSection: some View {
        if let stats = appState.tokenMetrics {
            VStack(alignment: .leading, spacing: 12) {
                Label("Token Savings", systemImage: "bolt.fill")
                    .font(.scaled(.headline, scale: fontScale))

                HStack(spacing: 16) {
                    // Tokens Saved — prominent green card
                    VStack(alignment: .leading, spacing: 6) {
                        HStack {
                            Image(systemName: "arrow.down.circle.fill")
                                .font(.scaled(.subheadline, scale: fontScale))
                                .foregroundStyle(.green)
                            Spacer()
                            // FR-073/T120 (zcode review round 1, F7): Web
                            // (Usage/Home) and the CLI (`mcpproxy status`)
                            // both show an "estimate" label while no real
                            // retrieve_tools call has completed yet — macOS
                            // showed the same simulated figure with no such
                            // indication at all.
                            if stats.estimated {
                                Text(HomeTokenSavingsBadge.estimateLabel)
                                    .font(.scaled(.caption2, scale: fontScale))
                                    .foregroundStyle(.secondary)
                                    .padding(.horizontal, 6)
                                    .padding(.vertical, 2)
                                    .background(Color.secondary.opacity(0.15))
                                    .clipShape(Capsule())
                                    .help(HomeTokenSavingsBadge.estimateHelp)
                            }
                        }
                        Text(formatTokenCount(stats.savedTokens))
                            .font(.scaled(.title, scale: fontScale))
                            .fontWeight(.bold)
                            .fontDesign(.rounded)
                            .foregroundStyle(.green)
                        Text("Tokens Saved")
                            .font(.scaled(.subheadline, scale: fontScale).weight(.medium))
                            .foregroundStyle(.primary)
                        Text("\(Int(stats.savedTokensPercentage))% reduction")
                            .font(.scaled(.caption, scale: fontScale))
                            .foregroundStyle(.secondary)
                    }
                    .padding(16)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color(nsColor: .controlBackgroundColor))
                    .clipShape(RoundedRectangle(cornerRadius: 8))

                    // Full tool list size
                    StatCard(
                        title: "Full Tool List Size",
                        value: formatTokenCount(stats.totalServerToolListSize),
                        subtitle: "total tokens",
                        icon: "list.bullet",
                        color: .gray
                    )

                    // Typical query result
                    StatCard(
                        title: "Typical Query Result",
                        value: formatTokenCount(stats.averageQueryResultSize),
                        subtitle: "tokens per query",
                        icon: "magnifyingglass",
                        color: .purple
                    )
                }
            }
        }
    }

    // MARK: - Token Distribution
    //
    // Spec 109 T026 ("macOS DashboardView.swift equivalent label") asks for
    // the same fix as web's CallHistogram.vue: integer tick formatting and a
    // "Calls to unknown tools" label for the excluded, never-completed-a-call
    // name group. Re-scoped rather than implemented here (review round 7,
    // finding 3, carried from rounds 5–6): that chart is a per-tool CALL
    // COUNT histogram, and this Token Distribution bar list below is a
    // per-server TOKEN SIZE distribution — a different metric with no ticked
    // axis and no "unresolved tool name" concept to mislabel, since it is
    // keyed by server name (`perServerToolListSizes`), not by tool call
    // outcome. There is no native equivalent chart anywhere in native/macos/
    // to attach the fix to (macOS has no per-tool call histogram at all), and
    // Spec 109's own tasks.md explicitly lists "a native macOS Usage view" as
    // a Follow-up "not in this spec" — building one to host this fix would be
    // new scope, not a quick win. Tracked for that future macOS Usage view
    // rather than bolted onto an unrelated chart here.

    @ViewBuilder
    private var tokenDistributionSection: some View {
        if let stats = appState.tokenMetrics,
           let perServer = stats.perServerToolListSizes,
           !perServer.isEmpty {
            VStack(alignment: .leading, spacing: 8) {
                Label("Token Distribution", systemImage: "chart.bar.fill")
                    .font(.scaled(.headline, scale: fontScale))

                let sorted = perServer.sorted { $0.value > $1.value }
                let top = Array(sorted.prefix(6))
                let maxValue = top.first?.value ?? 1

                VStack(spacing: 6) {
                    ForEach(top, id: \.key) { server, size in
                        TokenDistributionBar(
                            serverName: server,
                            tokenSize: size,
                            maxSize: maxValue,
                            totalSize: stats.totalServerToolListSize
                        )
                    }
                }
                .padding(16)
                .background(Color(nsColor: .controlBackgroundColor))
                .clipShape(RoundedRectangle(cornerRadius: 8))
            }
        }
    }

    // MARK: - Recent Sessions

    @ViewBuilder
    private var recentSessionsSection: some View {
        VStack(alignment: .leading, spacing: 8) {
            VStack(alignment: .leading, spacing: 2) {
                Label("Recent Sessions", systemImage: "person.2.fill")
                    .font(.scaled(.headline, scale: fontScale))
                Text("MCP client connections")
                    .font(.scaled(.caption, scale: fontScale))
                    .foregroundStyle(.secondary)
            }

            // One row per client, most recently active first — see DashboardSessions.
            // A scoped list never falls back to the unscoped one.
            let rawSessions = (mcpSessions.isEmpty && !hasScope) ? appState.recentSessions : mcpSessions
            let sessions = DashboardSessions.rows(from: rawSessions)
            if sessions.isEmpty {
                HStack {
                    Spacer()
                    Text("No sessions recorded")
                        .font(.scaled(.body, scale: fontScale))
                        .foregroundStyle(.secondary)
                        .padding(.vertical, 20)
                    Spacer()
                }
                .background(Color(nsColor: .controlBackgroundColor))
                .clipShape(RoundedRectangle(cornerRadius: 8))
            } else {
                VStack(spacing: 0) {
                    // Header
                    HStack(spacing: 0) {
                        Text("Client")
                            .frame(width: 180, alignment: .leading)
                        Text("Status")
                            .frame(width: 80, alignment: .leading)
                        Text("Tool Calls")
                            .frame(width: 80, alignment: .trailing)
                        if appState.scopeFiltersAvailable {
                            Text("Profile")
                                .frame(width: 120, alignment: .leading)
                                .padding(.leading, 12)
                            Text("Source")
                                .frame(width: 80, alignment: .leading)
                        }
                        Text("Last Active")
                            .frame(maxWidth: .infinity, alignment: .trailing)
                    }
                    .font(.scaled(.caption, scale: fontScale).weight(.semibold))
                    .foregroundStyle(.secondary)
                    .padding(.horizontal, 12)
                    .padding(.vertical, 6)
                    .background(Color(nsColor: .controlBackgroundColor))

                    Divider()

                    ForEach(sessions) { session in
                        HStack(spacing: 0) {
                            Text(sessionDisplayName(session))
                                .font(.scaled(.caption, scale: fontScale))
                                .lineLimit(1)
                                .frame(width: 180, alignment: .leading)

                            DashboardStatusBadge(
                                label: session.status == "active" ? "Active" : (session.status == "closed" ? "Closed" : session.status.capitalized),
                                color: session.status == "active" ? .green : .gray,
                                fontScale: fontScale
                            )
                            .frame(width: 80, alignment: .leading)

                            Text("\(session.toolCallCount ?? 0)")
                                .font(.scaledMonospacedDigit(.caption, scale: fontScale))
                                .frame(width: 80, alignment: .trailing)

                            if appState.scopeFiltersAvailable {
                                Text(session.profile?.isEmpty == false ? session.profile! : "—")
                                    .font(.scaled(.caption, scale: fontScale))
                                    .lineLimit(1)
                                    .frame(width: 120, alignment: .leading)
                                    .padding(.leading, 12)
                                Text(ProfileSourceText.label(session.profileSource ?? "").isEmpty ? "—" : ProfileSourceText.label(session.profileSource ?? ""))
                                    .font(.scaled(.caption, scale: fontScale))
                                    .foregroundStyle(.secondary)
                                    .frame(width: 80, alignment: .leading)
                            }

                            Text(DashboardSessions.relativeTime(for: session))
                                .font(.scaled(.caption, scale: fontScale))
                                .foregroundStyle(.secondary)
                                .frame(maxWidth: .infinity, alignment: .trailing)
                        }
                        .padding(.horizontal, 12)
                        .padding(.vertical, 5)

                        if session.id != sessions.last?.id {
                            Divider().padding(.leading, 12)
                        }
                    }
                }
                .background(Color(nsColor: .controlBackgroundColor))
                .clipShape(RoundedRectangle(cornerRadius: 8))
            }
        }
    }

    // MARK: - Recent Activity
    //
    // Shows the full activity log on the dashboard (not just tool calls) so
    // users with a quiet proxy still see something useful — security scans,
    // tool quarantine changes, OAuth events, etc. System-level events
    // (`system_start`, `system_stop`) are filtered out because they're noise
    // on the dashboard.

    private static let activityDashboardHiddenTypes: Set<String> = [
        "system_start", "system_stop",
    ]

    @ViewBuilder
    private var recentActivitySection: some View {
        let entries = appState.recentActivity.filter { entry in
            !Self.activityDashboardHiddenTypes.contains(entry.type)
        }
        let recent = Array(entries.prefix(10))

        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Label("Recent Activity", systemImage: "clock.arrow.circlepath")
                    .font(.scaled(.headline, scale: fontScale))
                Spacer()
            }

            if recent.isEmpty {
                HStack {
                    Spacer()
                    Text("No activity recorded")
                        .font(.scaled(.body, scale: fontScale))
                        .foregroundStyle(.secondary)
                        .padding(.vertical, 20)
                    Spacer()
                }
                .background(Color(nsColor: .controlBackgroundColor))
                .clipShape(RoundedRectangle(cornerRadius: 8))
            } else {
                VStack(spacing: 0) {
                    // Header row
                    HStack(spacing: 0) {
                        Text("Time")
                            .frame(width: 70, alignment: .leading)
                        Text("Server")
                            .frame(width: 120, alignment: .leading)
                        Text("Event")
                            .frame(maxWidth: .infinity, alignment: .leading)
                        Text("Status")
                            .frame(width: 80, alignment: .center)
                        Text("Duration")
                            .frame(width: 70, alignment: .trailing)
                        Text("Intent")
                            .frame(width: 80, alignment: .center)
                    }
                    .font(.scaled(.caption, scale: fontScale).weight(.semibold))
                    .foregroundStyle(.secondary)
                    .padding(.horizontal, 12)
                    .padding(.vertical, 6)
                    .background(Color(nsColor: .controlBackgroundColor))

                    Divider()

                    ForEach(recent) { entry in
                        ToolCallRow(entry: entry, fontScale: fontScale)
                        if entry.id != recent.last?.id {
                            Divider().padding(.leading, 12)
                        }
                    }
                }
                .background(Color(nsColor: .controlBackgroundColor))
                .clipShape(RoundedRectangle(cornerRadius: 8))
            }
        }
    }

    // MARK: - Error Banner

    @ViewBuilder
    private func errorBanner(_ error: CoreError) -> some View {
        HStack(spacing: 12) {
            Image(systemName: "exclamationmark.triangle.fill")
                .font(.scaled(.title2, scale: fontScale))
                .foregroundStyle(.red)

            VStack(alignment: .leading, spacing: 2) {
                Text(error.userMessage)
                    .font(.scaled(.subheadline, scale: fontScale).bold())
                    .foregroundStyle(.primary)
                Text(error.remediationHint)
                    .font(.scaled(.caption, scale: fontScale))
                    .foregroundStyle(.secondary)
                    .lineLimit(2)
            }

            Spacer()
        }
        .padding(16)
        .background(Color.red.opacity(0.15))
        .clipShape(RoundedRectangle(cornerRadius: 8))
        .accessibilityLabel("Error: \(error.userMessage)")
    }

    // MARK: - Helpers

    private func formatTokenCount(_ count: Int) -> String {
        if count >= 1_000_000 {
            return String(format: "%.1fM", Double(count) / 1_000_000)
        } else if count >= 1_000 {
            return String(format: "%.1fK", Double(count) / 1_000)
        }
        return "\(count)"
    }

    /// Extract human-readable client names from real MCP sessions.
    /// Uses client_name field when available, falls back to session ID heuristics.
    private func connectedClientNames(from sessions: [APIClient.MCPSession]) -> [String] {
        let activeSessions = sessions.filter { $0.status == "active" }
        if activeSessions.isEmpty { return [] }
        var names: Set<String> = []
        for session in activeSessions {
            if let clientName = session.clientName, !clientName.isEmpty {
                // Use known display names for common clients
                let lower = clientName.lowercased()
                if lower.contains("claude") { names.insert("Claude Code") }
                else if lower.contains("cursor") { names.insert("Cursor") }
                else if lower.contains("vscode") || lower.contains("copilot") { names.insert("VS Code") }
                else if lower.contains("codex") { names.insert("Codex") }
                else if lower.contains("gemini") { names.insert("Gemini") }
                else if lower.contains("antigravity") { names.insert("Antigravity") }
                else if lower.contains("windsurf") { names.insert("Windsurf") }
                else { names.insert(clientName) }
            } else {
                // Fallback to session ID heuristics
                let id = session.id.lowercased()
                if id.contains("claude") { names.insert("Claude Code") }
                else if id.contains("cursor") { names.insert("Cursor") }
                else if id.contains("vscode") || id.contains("copilot") { names.insert("VS Code") }
                else { names.insert("MCP Client") }
            }
        }
        return names.sorted()
    }

    /// Display name for a session, preferring client_name with version.
    private func sessionDisplayName(_ session: APIClient.MCPSession) -> String {
        if let name = session.clientName, !name.isEmpty {
            if let version = session.clientVersion, !version.isEmpty {
                return "\(name) \(version)"
            }
            return name
        }
        // Fallback to truncated session ID
        if session.id.count > 20 {
            return String(session.id.prefix(20)) + "..."
        }
        return session.id
    }

}

// MARK: - Stat Card

private struct StatCard: View {
    let title: String
    let value: String
    let subtitle: String
    let icon: String
    let color: Color
    @Environment(\.fontScale) var fontScale

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                Image(systemName: icon)
                    .font(.scaled(.subheadline, scale: fontScale))
                    .foregroundStyle(color)
                Spacer()
            }
            Text(value)
                .font(.scaled(.title, scale: fontScale))
                .fontWeight(.bold)
                .fontDesign(.rounded)
                .foregroundStyle(.primary)
            Text(title)
                .font(.scaled(.subheadline, scale: fontScale).weight(.medium))
                .foregroundStyle(.primary)
            Text(subtitle)
                .font(.scaled(.caption, scale: fontScale))
                .foregroundStyle(.secondary)
        }
        .padding(16)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color(nsColor: .controlBackgroundColor))
        .clipShape(RoundedRectangle(cornerRadius: 8))
        .accessibilityElement(children: .combine)
        .accessibilityLabel("\(title): \(value), \(subtitle)")
    }
}

// MARK: - Token Distribution Bar

private struct TokenDistributionBar: View {
    let serverName: String
    let tokenSize: Int
    let maxSize: Int
    let totalSize: Int
    @Environment(\.fontScale) var fontScale

    var body: some View {
        HStack(spacing: 8) {
            Text(serverName)
                .font(.scaled(.caption, scale: fontScale))
                .lineLimit(1)
                .frame(width: 120, alignment: .trailing)

            GeometryReader { geometry in
                let fraction = maxSize > 0 ? CGFloat(tokenSize) / CGFloat(maxSize) : 0
                RoundedRectangle(cornerRadius: 3)
                    .fill(Color.blue.opacity(0.7))
                    .frame(width: max(4, geometry.size.width * fraction), height: 16)
            }
            .frame(height: 16)

            let pct = totalSize > 0 ? Double(tokenSize) / Double(totalSize) * 100 : 0
            Text(String(format: "%.0f%%", pct))
                .font(.scaledMonospacedDigit(.caption, scale: fontScale))
                .foregroundStyle(.secondary)
                .frame(width: 40, alignment: .trailing)

            Text(formatTokenSize(tokenSize))
                .font(.scaledMonospacedDigit(.caption, scale: fontScale))
                .foregroundStyle(.tertiary)
                .frame(width: 50, alignment: .trailing)
        }
    }

    private func formatTokenSize(_ count: Int) -> String {
        if count >= 1_000_000 {
            return String(format: "%.1fM", Double(count) / 1_000_000)
        } else if count >= 1_000 {
            return String(format: "%.1fK", Double(count) / 1_000)
        }
        return "\(count)"
    }
}

// MARK: - Hub Connection Line (animated green dots on a fat line)

private struct HubConnectionLine: View {
    var fontScale: CGFloat = 1.0
    @State private var dotOffset: CGFloat = 4
    @State private var lineWidth: CGFloat = 100

    var body: some View {
        GeometryReader { geometry in
            let w = geometry.size.width
            let h = geometry.size.height
            let midY = h / 2

            ZStack {
                // Fat green line
                Rectangle()
                    .fill(Color.green.opacity(0.25))
                    .frame(height: 4)
                    .position(x: w / 2, y: midY)

                // Animated green dot
                Circle()
                    .fill(Color.green)
                    .frame(width: 8, height: 8)
                    .position(x: dotOffset, y: midY)
                    .opacity(0.9)

                // Static endpoint dots
                Circle()
                    .fill(Color.green.opacity(0.7))
                    .frame(width: 6, height: 6)
                    .position(x: 4, y: midY)
                Circle()
                    .fill(Color.green.opacity(0.7))
                    .frame(width: 6, height: 6)
                    .position(x: w - 4, y: midY)
            }
            .onAppear {
                lineWidth = w
                // Trigger once immediately
                dotOffset = 4
                withAnimation(.linear(duration: 2.0)) {
                    dotOffset = w - 4
                }
                // Then repeat every 20 seconds
                Timer.scheduledTimer(withTimeInterval: 20.0, repeats: true) { _ in
                    dotOffset = 4
                    withAnimation(.linear(duration: 2.0)) {
                        dotOffset = w - 4
                    }
                }
            }
            .onChange(of: geometry.size.width) { newWidth in
                lineWidth = newWidth
            }
        }
        .frame(height: 20)
    }
}

// MARK: - Dashboard Status Badge

private struct DashboardStatusBadge: View {
    let label: String
    let color: Color
    var fontScale: CGFloat = 1.0

    var body: some View {
        Text(label)
            .font(.scaled(.caption2, scale: fontScale).weight(.semibold))
            .padding(.horizontal, 8)
            .padding(.vertical, 3)
            .background(color.opacity(0.15))
            .foregroundStyle(color)
            .clipShape(Capsule())
            .accessibilityLabel("Status: \(label)")
    }
}

// MARK: - Tool Call Row

private struct ToolCallRow: View {
    let entry: ActivityEntry
    var fontScale: CGFloat = 1.0

    var body: some View {
        HStack(spacing: 0) {
            Text(relativeTime)
                .font(.scaled(.caption, scale: fontScale))
                .foregroundStyle(.secondary)
                .frame(width: 70, alignment: .leading)

            Text(entry.serverName ?? "-")
                .font(.scaled(.caption, scale: fontScale))
                .lineLimit(1)
                .frame(width: 120, alignment: .leading)

            Text(entry.toolName ?? entry.type)
                .font(.scaled(.caption, scale: fontScale))
                .lineLimit(1)
                .frame(maxWidth: .infinity, alignment: .leading)

            DashboardStatusBadge(
                label: statusLabel,
                color: statusColor,
                fontScale: fontScale
            )
            .frame(width: 80, alignment: .center)

            if let duration = entry.durationMs {
                Text("\(duration)ms")
                    .font(.scaledMonospacedDigit(.caption, scale: fontScale))
                    .foregroundStyle(.secondary)
                    .frame(width: 70, alignment: .trailing)
            } else {
                Text("-")
                    .font(.scaled(.caption, scale: fontScale))
                    .foregroundStyle(.tertiary)
                    .frame(width: 70, alignment: .trailing)
            }

            if let op = entry.intentOperationType {
                ToolCallIntentBadge(operationType: op, fontScale: fontScale)
                    .frame(width: 80, alignment: .center)
            } else {
                Text("-")
                    .font(.scaled(.caption, scale: fontScale))
                    .foregroundStyle(.tertiary)
                    .frame(width: 80, alignment: .center)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 5)
    }

    private var statusLabel: String {
        switch entry.status {
        case "success": return "Success"
        case "error": return "Error"
        case "blocked": return "Blocked"
        default: return entry.status
        }
    }

    private var statusColor: Color {
        switch entry.status {
        case "success": return .green
        case "error": return .red
        case "blocked": return .orange
        default: return .gray
        }
    }

    private var relativeTime: String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        var date = formatter.date(from: entry.timestamp)
        if date == nil {
            formatter.formatOptions = [.withInternetDateTime]
            date = formatter.date(from: entry.timestamp)
        }
        guard let d = date else { return "-" }

        let interval = Date().timeIntervalSince(d)
        if interval < 60 { return "now" }
        if interval < 3600 { return "\(Int(interval / 60))m" }
        if interval < 86400 { return "\(Int(interval / 3600))h" }
        return "\(Int(interval / 86400))d"
    }
}

// MARK: - Tool Call Intent Badge

private struct ToolCallIntentBadge: View {
    let operationType: String
    var fontScale: CGFloat = 1.0

    var body: some View {
        HStack(spacing: 3) {
            Image(systemName: iconName)
                .font(.system(size: 8 * fontScale))
            Text(operationType)
                .font(.scaled(.caption2, scale: fontScale).weight(.semibold))
        }
        .padding(.horizontal, 8)
        .padding(.vertical, 3)
        .background(backgroundColor.opacity(0.15))
        .foregroundStyle(backgroundColor)
        .clipShape(Capsule())
        .accessibilityLabel("Intent: \(operationType)")
    }

    private var iconName: String {
        switch operationType {
        case "read": return "book.fill"
        case "write": return "pencil"
        case "destructive": return "exclamationmark.triangle.fill"
        default: return "questionmark"
        }
    }

    private var backgroundColor: Color {
        switch operationType {
        case "read": return .green
        case "write": return .blue
        case "destructive": return .red
        default: return .gray
        }
    }
}

// MARK: - Attention Row

/// One row of Home's needs-attention list (Spec 109 FR-001/FR-005). The row
/// itself reads as disclosure only — `login`/`restart`/`enable` run in place
/// (`TrayServerAction.fromHealthAction`, the same three verbs the tray
/// executes); every other verb, including `review`, navigates to the location
/// that performs it and NEVER calls `approveTools`/`unquarantineServer`
/// directly — a quarantine or tool review is a human decision on its own
/// screen, not a list-row click (pinned by `HomeReviewActionTests`).
private struct AttentionRow: View {
    let item: AttentionItem
    let appState: AppState
    @Environment(\.fontScale) var fontScale

    var body: some View {
        HStack {
            Image(systemName: iconName)
                .foregroundStyle(iconColor)
                .accessibilityLabel("Needs attention: \(item.kind)")

            VStack(alignment: .leading, spacing: 2) {
                Text(item.summary)
                    .font(.scaled(.subheadline, scale: fontScale).weight(.medium))
                if let detail = item.detail {
                    Text(detail)
                        .font(.scaled(.caption, scale: fontScale))
                        .foregroundStyle(.secondary)
                }
            }

            Spacer()

            Button(item.fix.label) {
                Task { await HomeAttentionAction.performFix(item, appState: appState) }
            }
            .buttonStyle(.borderedProminent)
            .controlSize(.small)
            .tint(fixColor)
            .accessibilityLabel("\(item.fix.label) \(item.subject.name)")
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 8)
    }

    private var iconName: String {
        switch item.kind {
        case "sign_in_required": return "person.badge.key"
        case "server_review", "tool_review": return "checkmark.shield"
        case "skill_review": return "books.vertical"
        case "instructions_review": return "text.bubble"
        case "server_error": return "exclamationmark.triangle"
        case "missing_secret": return "key"
        case "config_error": return "gearshape"
        case "client_never_seen": return "laptopcomputer.slash"
        default: return "questionmark.circle"
        }
    }

    private var iconColor: Color {
        switch item.kind {
        case "server_error": return .red
        default: return .orange
        }
    }

    private var fixColor: Color {
        switch item.fix.verb {
        case "login": return .blue
        case "restart": return .orange
        case "review": return .green
        default: return .accentColor
        }
    }
}
