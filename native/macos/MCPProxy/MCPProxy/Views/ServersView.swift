// ServersView.swift
// MCPProxy
//
// APPROACH: Use AppKit NSTableView via NSViewRepresentable to display servers.
// NSTableView has zero duplication issues and proper view recycling.
// Docker Desktop-style multi-column table with Status, Name, Type, Status text, Tools, Token Size, Actions.

import SwiftUI
import AppKit

// MARK: - Servers View (SwiftUI shell with AppKit table)

struct ServersView: View {
    @ObservedObject var appState: AppState
    @Environment(\.fontScale) var fontScale

    @State private var servers: [ServerStatus] = []
    @State private var isLoading = false
    @State private var loadTask: Task<Void, Never>?
    @State private var selectedServer: ServerStatus?
    @State private var selectedServerInitialTab: ServerDetailTab = .tools
    /// FR-014's "with the field focused" for `edit_url` (review round 3,
    /// F-FR014-focus) — threaded alongside `selectedServerInitialTab` from
    /// whichever surface (row button, `.showServerDetail` notification)
    /// opened this server.
    @State private var selectedServerInitialFocusField: TrayConfigFocusField?
    @State private var showAddServer = false
    @State private var addServerInitialTab: AddServerTab = .catalog
    /// Spec 108-k K18: only the servers a profile reaches (`GET /servers?profile=`).
    @State private var profileFilter: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if let server = selectedServer {
                ServerDetailView(
                    server: server,
                    appState: appState,
                    initialTab: selectedServerInitialTab,
                    initialFocusField: selectedServerInitialFocusField,
                    onDismiss: { selectedServer = nil }
                )
                // The detail keeps its server in @State(initialValue:); a route
                // or notification for another server must remount it.
                .id(server.id)
            } else {
                serverListView
            }
        }
        .sheet(isPresented: $showAddServer) {
            AddServerView(appState: appState, isPresented: $showAddServer, initialTab: addServerInitialTab, onOpenServer: openServerAfterAddSheetDismisses)
                .id(addServerInitialTab)
        }
        // Spec 109-i FR-052: the window toolbar "+ -> Server" hands off through
        // AppState (a view created by the sidebar switch reads it on appear; one
        // already showing reads it here). The pending route (a profile filter or
        // a server detail from a link) is consumed the same way. These live on
        // `body`, which stays mounted while a server detail is open: on
        // `serverListView` (unmounted then) the action was lost and replayed when
        // the detail closed (108-retro-mac G). The tray's `.showAddServer`
        // notification below stays as it was.
        .onAppear {
            consumeRoute()
            consumePendingAddAction()
        }
        .onChange(of: appState.pendingRoute) { _ in consumeRoute() }
        .onChange(of: appState.pendingAddAction) { _ in consumePendingAddAction() }
        // Review finding (this round): these two `.onReceive` handlers used to
        // live on `serverListView`'s own VStack, a computed property this
        // body's `else` branch only includes while `selectedServer == nil`.
        // Opening a server's detail view (e.g. via Home's
        // AttentionRow -> navigateToServerDetail, which posts
        // `.switchToServers` then `.showServerDetail` 0.3s later) swaps
        // `serverListView` out of the tree and detaches that observer, so a
        // second `.showServerDetail` notification arriving while a detail
        // view is already open (a near-simultaneous click on a different
        // server, or simply navigating to a second server without first
        // dismissing the first) is silently dropped — nothing is listening.
        // Attached here, to `body`'s own VStack, both stay live regardless of
        // which branch is currently shown, so a later notification can always
        // switch straight to a different server's detail.
        .onReceive(NotificationCenter.default.publisher(for: .showAddServer)) { notification in
            addServerInitialTab = ServersRouteReducer.addServerTab(for: notification.object)
            showAddServer = true
        }
        .onReceive(NotificationCenter.default.publisher(for: .showServerDetail)) { notification in
            if let route = ServersRouteReducer.detailRoute(for: notification.object, servers: servers, fallback: appState.servers) {
                selectedServerInitialTab = route.tab
                selectedServerInitialFocusField = route.focusField
                selectedServer = route.server
            }
        }
    }

    private func openServerAfterAddSheetDismisses(_ server: ServerStatus) {
        showAddServer = false
        selectedServerInitialTab = .tools
        selectedServer = server
    }

    @ViewBuilder
    private var serverListView: some View {
        VStack(alignment: .leading, spacing: 0) {
            // Header
            HStack {
                Text("Servers")
                    .font(.scaled(.title2, scale: fontScale).bold())
                Spacer()
                Text("\(appState.connectedCount)/\(appState.totalServers) connected")
                    .foregroundStyle(.secondary)
                Text("\u{00B7}")
                    .foregroundStyle(.secondary)
                Text("\(appState.totalTools) tools")
                    .foregroundStyle(.secondary)

                if appState.scopeFiltersAvailable {
                    Picker("Profile", selection: Binding(
                        get: { profileFilter ?? "" },
                        set: { profileFilter = $0.isEmpty ? nil : $0 })) {
                        Text("All profiles").tag("")
                        ForEach(appState.profiles) { Text($0.pickerTitle(in: appState.profiles)).tag($0.name) }
                        if let current = profileFilter, !appState.profiles.contains(where: { $0.name == current }) {
                            Text(current).tag(current)
                        }
                    }
                    .frame(maxWidth: 200)
                    .accessibilityIdentifier("servers-profile-filter")
                    if let profile = profileFilter {
                        HStack(spacing: 4) {
                            Text("Profile: \(profile)").font(.caption)
                            Button { profileFilter = nil } label: { Image(systemName: "xmark.circle.fill") }
                                .buttonStyle(.borderless)
                                .accessibilityLabel("Clear profile filter")
                        }
                        .padding(.horizontal, 8).padding(.vertical, 2)
                        .background(Color.accentColor.opacity(0.15)).clipShape(Capsule())
                    }
                }

                Button {
                    // Spec 109 FR-062: the generic entry point opens on the
                    // catalog-first Catalog tab, matching the Web UI default —
                    // "Import" and "Manual" stay explicit choices below.
                    addServerInitialTab = .catalog
                    showAddServer = true
                } label: {
                    Image(systemName: "plus")
                }
                .buttonStyle(.borderless)
                .help("Add Server...")

                if isLoading {
                    ProgressView().controlSize(.small)
                } else {
                    Button {
                        triggerLoad()
                    } label: {
                        Image(systemName: "arrow.clockwise")
                    }
                    .buttonStyle(.borderless)
                    .accessibilityIdentifier("servers-refresh")
                }
            }
            .padding()
            .accessibilityIdentifier("servers-header")

            // Prominent "Add Server" button bar
            HStack {
                Button {
                    addServerInitialTab = .catalog
                    showAddServer = true
                } label: {
                    Label("Add Server", systemImage: "plus.circle.fill")
                }
                .buttonStyle(.borderedProminent)
                .controlSize(.large)
            }
            .padding(.horizontal)
            .padding(.vertical, 8)

            Divider()

            if servers.isEmpty && !isLoading {
                if appState.coreState != .connected {
                    // Core is not running — explain why servers list is empty
                    VStack(spacing: 16) {
                        Spacer()
                        Image(systemName: appState.isStopped ? "stop.circle.fill" : "server.rack")
                            .font(.system(size: 48 * fontScale))
                            .foregroundStyle(.tertiary)
                        Text(appState.isStopped ? "MCPProxy Core is Stopped" : "MCPProxy Core is Not Running")
                            .font(.scaled(.title3, scale: fontScale))
                            .foregroundStyle(.secondary)
                        Text("Start the core to see your servers")
                            .font(.scaled(.body, scale: fontScale))
                            .foregroundStyle(.tertiary)
                        Spacer()
                    }
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                } else {
                    // Empty state when no servers
                    VStack(spacing: 16) {
                        Spacer()
                        Image(systemName: "server.rack")
                            .font(.system(size: 48 * fontScale))
                            .foregroundStyle(.secondary)
                        Text("No Servers Configured")
                            .font(.scaled(.headline, scale: fontScale))
                        Text("Add your first MCP server or import from an existing AI tool configuration.")
                            .font(.scaled(.subheadline, scale: fontScale))
                            .foregroundStyle(.secondary)
                            .multilineTextAlignment(.center)
                            .frame(maxWidth: 300)
                        HStack(spacing: 12) {
                            Button {
                                addServerInitialTab = .catalog
                                showAddServer = true
                            } label: {
                                Label("Add Server", systemImage: "plus.circle.fill")
                            }
                            .buttonStyle(.borderedProminent)
                            Button {
                                addServerInitialTab = .importConfig
                                showAddServer = true
                            } label: {
                                Label("Import", systemImage: "square.and.arrow.down")
                            }
                            .buttonStyle(.bordered)
                        }
                        Spacer()
                    }
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                }
            }

            // AppKit NSTableView -- Docker Desktop-style multi-column
            ServerTableView(
                servers: $servers,
                apiClient: appState.apiClient,
                fontScale: fontScale,
                onDoubleClick: { server in
                    // Reset to the default tab: `selectedServerInitialTab` is
                    // otherwise sticky from whatever the last `.showServerDetail`
                    // notification requested (e.g. "Add secret" -> .config), so a
                    // later manual double-click on an unrelated server would
                    // silently reopen on that same stale tab instead of Tools.
                    selectedServerInitialTab = .tools
                    selectedServerInitialFocusField = nil
                    selectedServer = server
                },
                onOpenDetail: { server, tab, focusField in
                    selectedServerInitialTab = tab
                    selectedServerInitialFocusField = focusField
                    selectedServer = server
                },
                onServersChanged: {
                    triggerLoad()
                }
            )
            .accessibilityIdentifier("servers-list")
        }
        .onAppear {
            triggerLoad()
        }
        .onChange(of: appState.serversVersion) { _ in
            triggerLoad()
        }
        .onChange(of: profileFilter) { _ in triggerLoad() }
    }

    /// Open the Add Server sheet on the Catalog tab for a pending toolbar
    /// "+ -> Server" action. Only `.server` is this view's to consume.
    private func consumePendingAddAction() {
        guard appState.consumePendingAddAction(for: [.server]) != nil else { return }
        addServerInitialTab = .catalog
        showAddServer = true
    }

    /// Routes this view owns (Spec 108-k): a profile filter from a link, and a
    /// server's detail from an explainer fix.
    private func consumeRoute() {
        enum Landing { case filter(String?), detail(String) }
        let landing: Landing? = appState.consumeRoute { route in
            switch route {
            case .servers(let filter): return .filter(filter?.profile)
            case .serverDetail(let name): return .detail(name)
            default: return nil
            }
        }
        switch landing {
        case .filter(let profile)?:
            selectedServer = nil
            profileFilter = profile
        case .detail(let name)?:
            if let server = servers.first(where: { $0.name == name }) ?? appState.servers.first(where: { $0.name == name }) {
                selectedServerInitialTab = .tools
                selectedServer = server
            }
        case nil:
            break
        }
    }

    private func triggerLoad() {
        loadTask?.cancel()
        loadTask = Task {
            guard let client = appState.apiClient else {
                servers = profileFilter == nil ? appState.servers : []
                return
            }
            isLoading = true
            do {
                // The profile parameter rides only when the core advertises it.
                servers = try await client.servers(profile: appState.scopeFiltersAvailable ? profileFilter : nil)
            } catch {
                servers = profileFilter == nil ? appState.servers : []
            }
            isLoading = false
        }
    }
}

// MARK: - Column Identifiers

enum ServerColumn: String, CaseIterable {
    case status = "status"
    case name = "name"
    case type = "type"
    case state = "state"
    case tools = "tools"
    case pending = "pending"
    case tokenSize = "tokenSize"
    case actions = "actions"

    var identifier: NSUserInterfaceItemIdentifier {
        NSUserInterfaceItemIdentifier(rawValue)
    }

    var title: String {
        switch self {
        case .status: return ""
        case .name: return "Name"
        case .type: return "Type"
        case .state: return "Status"
        case .tools: return "Tools"
        case .pending: return "Pending"
        case .tokenSize: return "Tokens"
        case .actions: return "Actions"
        }
    }

    var minWidth: CGFloat {
        switch self {
        case .status: return 30
        case .name: return 120
        case .type: return 50
        case .state: return 80
        case .tools: return 45
        case .pending: return 60
        case .tokenSize: return 60
        case .actions: return 120
        }
    }

    var maxWidth: CGFloat {
        switch self {
        case .status: return 30
        case .name: return 400
        case .type: return 60
        case .state: return 160
        case .tools: return 50
        case .pending: return 80
        case .tokenSize: return 80
        case .actions: return 120
        }
    }

    /// Fit the status and disabled count before optional health detail.
    /// Account for the two four-point insets in makeStateCell.
    static func statusWidth(for servers: [ServerStatus], fontScale: CGFloat) -> CGFloat {
        let font = NSFont.systemFont(ofSize: NSFont.smallSystemFontSize * fontScale)
        return servers.reduce(ServerColumn.state.minWidth) { width, server in
            guard let count = ServerStatusLinePresentation.disabledTools(for: server) else { return width }
            let line = ServerStatusLinePresentation.line(for: server)
            let suffix = line.detail == nil ? "" : " · …"
            let text = "\(line.label) · \(count)\(suffix)" as NSString
            return max(width, ceil(text.size(withAttributes: [.font: font]).width) + 8)
        }
    }

    var resizingMask: NSTableColumn.ResizingOptions {
        switch self {
        case .status, .tools, .pending, .actions: return .userResizingMask
        case .name: return [.userResizingMask, .autoresizingMask]
        default: return .userResizingMask
        }
    }
}

// MARK: - Row presentation (Spec 109 FR-013/FR-014)

/// One row's context-menu action, as DATA — built once per
/// `menuNeedsUpdate` and rendered into NSMenuItems by the coordinator below.
/// Kept separate from AppKit so `ServerRowActionTests` can assert on the
/// DECISION (which items, in what order) without a live NSMenu, and so a
/// reintroduced one-click approve/unquarantine call is a compile error, not
/// a runtime regression: there is no case here that means "approve directly"
/// — `.openReview` only ever navigates (Spec 109 FR-005/FR-014).
enum ServerRowMenuAction: Equatable {
    case toggleEnabled(enable: Bool)
    case restart
    case signIn
    case openReview
    case viewDetails
    case viewLogs
    case delete
}

enum ServerRowPresentation {
    /// The row's ONE primary action (Spec 109 FR-013/FR-014) — the SAME
    /// decision `TrayPrimaryPresentation` makes for the tray submenu, for
    /// the identical `actions[0]` value. `nil` for the normal `ready` case.
    static func primaryAction(for server: ServerStatus) -> TrayPrimaryItem? {
        TrayPrimaryPresentation.primaryItem(for: server)
    }

    /// The ordered context-menu action list for one server. A quarantined
    /// (or tool-quarantined) server's review action OPENS the review
    /// location — it never calls approveTools/unquarantine directly.
    static func contextMenuActions(for server: ServerStatus) -> [ServerRowMenuAction] {
        var items: [ServerRowMenuAction] = [.toggleEnabled(enable: !server.enabled), .restart]
        if server.isOAuthLoginRequired {
            items.append(.signIn)
        }
        if server.quarantined || server.pendingApprovalCount > 0 {
            items.append(.openReview)
        }
        items.append(.viewDetails)
        items.append(.viewLogs)
        items.append(.delete)
        return items
    }
}

// MARK: - AppKit NSTableView wrapper

struct ServerTableView: NSViewRepresentable {
    @Binding var servers: [ServerStatus]
    let apiClient: APIClient?
    var fontScale: CGFloat = 1.0
    var onDoubleClick: ((ServerStatus) -> Void)?
    /// Opens Server Detail on a SPECIFIC tab (Spec 109 FR-014's `approve` →
    /// Tools/review, `configure`/`edit_url`/`set_secret` → Config, `view_logs`
    /// → Logs) — `onDoubleClick` always opens Tools, this can open any tab.
    /// The third parameter is FR-014's "with the field focused" for
    /// `edit_url` (review round 3, F-FR014-focus) — nil for every other tab.
    var onOpenDetail: ((ServerStatus, ServerDetailTab, TrayConfigFocusField?) -> Void)?
    var onServersChanged: (() -> Void)?

    func makeNSView(context: Context) -> NSScrollView {
        let scrollView = NSScrollView()
        scrollView.hasVerticalScroller = true
        scrollView.hasHorizontalScroller = true
        scrollView.autohidesScrollers = true

        let tableView = NSTableView()
        tableView.style = .fullWidth
        tableView.rowHeight = 28
        tableView.usesAlternatingRowBackgroundColors = true
        tableView.intercellSpacing = NSSize(width: 12, height: 0)
        tableView.columnAutoresizingStyle = .lastColumnOnlyAutoresizingStyle

        // Create columns with sort descriptors
        for col in ServerColumn.allCases {
            let column = NSTableColumn(identifier: col.identifier)
            column.title = col.title
            column.minWidth = col.minWidth
            column.maxWidth = col.maxWidth
            column.width = col.minWidth
            column.resizingMask = col.resizingMask
            // Add sort descriptor for sortable columns (not status dot or actions)
            if col != .status && col != .actions {
                column.sortDescriptorPrototype = NSSortDescriptor(key: col.rawValue, ascending: true)
            }
            tableView.addTableColumn(column)
        }

        // Enable header
        tableView.headerView = NSTableHeaderView()

        // Set default sort by name ascending
        if let nameCol = tableView.tableColumns.first(where: { $0.identifier.rawValue == ServerColumn.name.rawValue }),
           let descriptor = nameCol.sortDescriptorPrototype {
            tableView.sortDescriptors = [descriptor]
        }

        tableView.delegate = context.coordinator
        tableView.dataSource = context.coordinator

        // Double-click handler
        tableView.doubleAction = #selector(Coordinator.tableViewDoubleClicked(_:))
        tableView.target = context.coordinator

        // Right-click context menu
        let menu = NSMenu()
        menu.delegate = context.coordinator
        tableView.menu = menu

        scrollView.documentView = tableView
        context.coordinator.tableView = tableView
        return scrollView
    }

    func updateNSView(_ nsView: NSScrollView, context: Context) {
        context.coordinator.servers = servers
        context.coordinator.apiClient = apiClient
        context.coordinator.fontScale = fontScale
        context.coordinator.onDoubleClick = onDoubleClick
        context.coordinator.onOpenDetail = onOpenDetail
        context.coordinator.onServersChanged = onServersChanged
        let columns = context.coordinator.tableView?.tableColumns
        if let column = columns?.first(where: { $0.identifier == ServerColumn.state.identifier }) {
            let width = ServerColumn.statusWidth(for: servers, fontScale: fontScale)
            if width > column.width {
                column.maxWidth = max(column.maxWidth, width)
                column.width = width
            }
        }
        context.coordinator.tableView?.reloadData()
    }

    func makeCoordinator() -> Coordinator {
        Coordinator()
    }

    // MARK: - Coordinator

    class Coordinator: NSObject, NSTableViewDataSource, NSTableViewDelegate, NSMenuDelegate {
        var servers: [ServerStatus] = []
        var apiClient: APIClient?
        var fontScale: CGFloat = 1.0
        var onDoubleClick: ((ServerStatus) -> Void)?
        var onOpenDetail: ((ServerStatus, ServerDetailTab, TrayConfigFocusField?) -> Void)?
        var onServersChanged: (() -> Void)?
        weak var tableView: NSTableView?

        // Sort state
        var sortColumn: ServerColumn = .name
        var sortAscending: Bool = true

        /// Servers sorted by current sort column and direction.
        var sortedServers: [ServerStatus] {
            servers.sorted { a, b in
                let result: Bool
                switch sortColumn {
                case .status:
                    result = a.name.localizedCaseInsensitiveCompare(b.name) == .orderedAscending
                case .name:
                    result = a.name.localizedCaseInsensitiveCompare(b.name) == .orderedAscending
                case .type:
                    result = a.protocol.localizedCaseInsensitiveCompare(b.protocol) == .orderedAscending
                case .state:
                    result = stateOrder(a) < stateOrder(b)
                case .tools:
                    result = a.toolCount < b.toolCount
                case .pending:
                    result = a.pendingApprovalCount < b.pendingApprovalCount
                case .tokenSize:
                    result = (a.toolListTokenSize ?? 0) < (b.toolListTokenSize ?? 0)
                case .actions:
                    result = a.name.localizedCaseInsensitiveCompare(b.name) == .orderedAscending
                }
                return sortAscending ? result : !result
            }
        }

        /// Numeric ordering for server state (for stable sort).
        private func stateOrder(_ server: ServerStatus) -> Int {
            if server.quarantined { return 3 }
            if !server.enabled { return 4 }
            if server.connected { return 0 }
            if let health = server.health, health.level == "unhealthy" { return 2 }
            return 1 // disconnected
        }

        // MARK: - Sort Descriptors Changed

        func tableView(_ tableView: NSTableView, sortDescriptorsDidChange oldDescriptors: [NSSortDescriptor]) {
            guard let descriptor = tableView.sortDescriptors.first,
                  let key = descriptor.key,
                  let col = ServerColumn(rawValue: key) else { return }
            sortColumn = col
            sortAscending = descriptor.ascending
            tableView.reloadData()
        }

        // MARK: - Double Click

        @objc func tableViewDoubleClicked(_ sender: NSTableView) {
            let row = sender.clickedRow
            let sorted = sortedServers
            guard row >= 0, row < sorted.count else { return }
            onDoubleClick?(sorted[row])
        }

        // MARK: - Action Button Handlers

        @objc func infoButtonClicked(_ sender: NSButton) {
            let row = sender.tag
            let sorted = sortedServers
            guard row >= 0, row < sorted.count else { return }
            onDoubleClick?(sorted[row])
        }

        // Spec 109 FR-013/FR-014: dispatches the row's ONE primary action —
        // `login`/`restart`/`enable` run in place; every other value opens
        // the screen that performs it (never a one-click approve, FR-005).
        @objc func primaryActionClicked(_ sender: NSButton) {
            let row = sender.tag
            let sorted = sortedServers
            guard row >= 0, row < sorted.count else { return }
            let server = sorted[row]
            guard let primary = ServerRowPresentation.primaryAction(for: server) else { return }
            switch primary.kind {
            case .execute(let action):
                Task {
                    switch action {
                    case .login: if let apiClient { await URLSignIn.loginShowingFailure(server, client: apiClient) }
                    case .restart: try? await apiClient?.restartServer(server.id)
                    case .enable: try? await apiClient?.enableServer(server.id)
                    case .disable, .approve: break // never produced for this kind
                    }
                    await MainActor.run { onServersChanged?() }
                }
            case .open(let destination):
                if case .review = destination {
                    NotificationCenter.default.post(name: .switchToSidebarTab, object: SidebarItem.review.rawValue)
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.2) {
                        NotificationCenter.default.post(name: .showReview, object: server.name)
                    }
                    return
                }
                let tab: ServerDetailTab
                switch destination {
                case .review: tab = .tools
                case .config: tab = .config
                case .logs: tab = .logs
                }
                // FR-014 (review round 3, F-FR014-focus): `primary.focusField`
                // is non-nil only for `edit_url`, so this is a no-op for
                // every other destination.
                onOpenDetail?(server, tab, primary.focusField)
            }
        }

        private func primaryActionSymbol(_ kind: TrayPrimaryKind) -> String {
            switch kind {
            case .execute(let action):
                switch action {
                case .login: return "person.badge.key"
                case .restart: return "arrow.clockwise"
                case .enable: return "play.fill"
                case .disable: return "stop.fill"
                case .approve: return "checkmark.shield"
                }
            case .open(let destination):
                switch destination {
                case .review: return "checkmark.shield"
                case .config: return "gearshape"
                case .logs: return "doc.text"
                }
            }
        }

        @objc func toggleEnabledClicked(_ sender: NSButton) {
            let row = sender.tag
            let sorted = sortedServers
            guard row >= 0, row < sorted.count else { return }
            let server = sorted[row]
            Task {
                if server.enabled {
                    try? await apiClient?.disableServer(server.id)
                } else {
                    try? await apiClient?.enableServer(server.id)
                }
                await MainActor.run { onServersChanged?() }
            }
        }

        @objc func restartButtonClicked(_ sender: NSButton) {
            let row = sender.tag
            let sorted = sortedServers
            guard row >= 0, row < sorted.count else { return }
            let server = sorted[row]
            Task {
                try? await apiClient?.restartServer(server.id)
                await MainActor.run { onServersChanged?() }
            }
        }

        @objc func deleteButtonClicked(_ sender: NSButton) {
            let row = sender.tag
            let sorted = sortedServers
            guard row >= 0, row < sorted.count else { return }
            let server = sorted[row]

            // Show confirmation alert
            let alert = NSAlert()
            alert.messageText = "Delete Server"
            alert.informativeText = "Are you sure you want to delete \"\(server.name)\"? This action cannot be undone."
            alert.alertStyle = .warning
            alert.addButton(withTitle: "Delete")
            alert.addButton(withTitle: "Cancel")

            // Style the Delete button as destructive
            alert.buttons[0].hasDestructiveAction = true

            let response = alert.runModal()
            if response == .alertFirstButtonReturn {
                Task {
                    try? await apiClient?.deleteServer(server.id)
                    await MainActor.run { onServersChanged?() }
                }
            }
        }

        // MARK: - Right-Click Context Menu

        // Built from `ServerRowPresentation.contextMenuActions` (Spec 109
        // FR-013/FR-014): a quarantined server's review action OPENS the
        // review location (`.openReview`) rather than calling
        // `apiClient.approveTools` — there is no menu-action case that means
        // "approve directly", so that one-click path cannot be reintroduced
        // here without adding a new case and a new call site (T069/T078's
        // pin). This menu still lists every applicable command as its own
        // imperative verb phrase rather than reading `HealthStatus.
        // actionLabels` — several commands (Restart, View Details, Delete)
        // have no HealthAction counterpart, so there is no single table this
        // whole menu could read from; the ONE-table mandate applies to the
        // single PRIMARY action (`makePrimaryActionButton` below and the tray
        // submenu), not to this exhaustive secondary menu.
        func menuNeedsUpdate(_ menu: NSMenu) {
            menu.removeAllItems()
            guard let tableView else { return }
            let row = tableView.clickedRow
            let sorted = sortedServers
            guard row >= 0, row < sorted.count else { return }
            let server = sorted[row]

            for action in ServerRowPresentation.contextMenuActions(for: server) {
                switch action {
                case .toggleEnabled(let enable):
                    let label = enable
                        ? (server.protocol == "stdio" ? "Start" : "Enable")
                        : (server.protocol == "stdio" ? "Stop" : "Disable")
                    let item = NSMenuItem(
                        title: label,
                        action: enable ? #selector(ctxEnableServer(_:)) : #selector(ctxDisableServer(_:)),
                        keyEquivalent: "")
                    item.target = self
                    item.representedObject = server
                    menu.addItem(item)
                case .restart:
                    let item = NSMenuItem(title: "Restart", action: #selector(ctxRestartServer(_:)), keyEquivalent: "")
                    item.target = self
                    item.representedObject = server
                    menu.addItem(item)
                case .signIn:
                    menu.addItem(.separator())
                    let item = NSMenuItem(title: "Sign in", action: #selector(ctxLoginServer(_:)), keyEquivalent: "")
                    item.target = self
                    item.representedObject = server
                    item.image = NSImage(systemSymbolName: "person.badge.key", accessibilityDescription: "sign in")
                    menu.addItem(item)
                case .openReview:
                    menu.addItem(.separator())
                    let item = NSMenuItem(title: "Review", action: #selector(ctxOpenReview(_:)), keyEquivalent: "")
                    item.target = self
                    item.representedObject = server
                    item.image = NSImage(systemSymbolName: "checkmark.shield", accessibilityDescription: "review")
                    menu.addItem(item)
                case .viewDetails:
                    menu.addItem(.separator())
                    let item = NSMenuItem(title: "View Details", action: #selector(ctxViewDetails(_:)), keyEquivalent: "")
                    item.target = self
                    item.representedObject = server
                    menu.addItem(item)
                case .viewLogs:
                    let item = NSMenuItem(title: "View Logs", action: #selector(ctxViewLogs(_:)), keyEquivalent: "")
                    item.target = self
                    item.representedObject = server
                    menu.addItem(item)
                case .delete:
                    menu.addItem(.separator())
                    let item = NSMenuItem(title: "Delete Server", action: #selector(ctxDeleteServer(_:)), keyEquivalent: "")
                    item.target = self
                    item.representedObject = server
                    item.image = NSImage(systemSymbolName: "trash", accessibilityDescription: "delete")
                    menu.addItem(item)
                }
            }
        }

        @objc private func ctxEnableServer(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            Task {
                try? await apiClient?.enableServer(server.id)
                await MainActor.run { onServersChanged?() }
            }
        }

        @objc private func ctxDisableServer(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            Task {
                try? await apiClient?.disableServer(server.id)
                await MainActor.run { onServersChanged?() }
            }
        }

        @objc private func ctxRestartServer(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            Task {
                try? await apiClient?.restartServer(server.id)
                await MainActor.run { onServersChanged?() }
            }
        }

        @objc private func ctxLoginServer(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            Task { if let apiClient { await URLSignIn.loginShowingFailure(server, client: apiClient) } }
        }

        // Spec 109 FR-005/FR-014: opens the review location — the Tools tab,
        // where the per-tool approval banner already lives — rather than
        // calling `apiClient.approveTools` directly. This is the only
        // handler `.openReview` can dispatch to.
        @objc private func ctxOpenReview(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            NotificationCenter.default.post(name: .switchToSidebarTab, object: SidebarItem.review.rawValue)
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.2) {
                NotificationCenter.default.post(name: .showReview, object: server.name)
            }
        }

        @objc private func ctxViewDetails(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            onDoubleClick?(server)
        }

        @objc private func ctxViewLogs(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            let home = FileManager.default.homeDirectoryForCurrentUser
            let logFile = home.appendingPathComponent("Library/Logs/mcpproxy/server-\(server.name).log")
            if FileManager.default.fileExists(atPath: logFile.path) {
                NSWorkspace.shared.open(logFile)
            }
        }

        @objc private func ctxDeleteServer(_ sender: NSMenuItem) {
            guard let server = sender.representedObject as? ServerStatus else { return }
            let alert = NSAlert()
            alert.messageText = "Delete Server"
            alert.informativeText = "Are you sure you want to delete \"\(server.name)\"? This action cannot be undone."
            alert.alertStyle = .warning
            alert.addButton(withTitle: "Delete")
            alert.addButton(withTitle: "Cancel")
            alert.buttons[0].hasDestructiveAction = true

            let response = alert.runModal()
            if response == .alertFirstButtonReturn {
                Task {
                    try? await apiClient?.deleteServer(server.id)
                    await MainActor.run { onServersChanged?() }
                }
            }
        }

        // MARK: - Data Source

        func numberOfRows(in tableView: NSTableView) -> Int {
            sortedServers.count
        }

        // MARK: - Delegate

        func tableView(_ tableView: NSTableView, viewFor tableColumn: NSTableColumn?, row: Int) -> NSView? {
            let sorted = sortedServers
            guard row < sorted.count, let colId = tableColumn?.identifier else { return nil }
            let server = sorted[row]

            guard let column = ServerColumn(rawValue: colId.rawValue) else { return nil }

            switch column {
            case .status:
                return makeStatusDotCell(server: server, tableView: tableView)
            case .name:
                return makeNameCell(server: server, tableView: tableView)
            case .type:
                return makeTypeCell(server: server, tableView: tableView)
            case .state:
                return makeStateCell(server: server, tableView: tableView)
            case .tools:
                return makeToolsCell(server: server, tableView: tableView)
            case .pending:
                return makePendingCell(server: server, tableView: tableView)
            case .tokenSize:
                return makeTokenSizeCell(server: server, tableView: tableView)
            case .actions:
                return makeActionsCell(server: server, row: row, tableView: tableView)
            }
        }

        // MARK: - Cell Factories

        private func makeStatusDotCell(server: ServerStatus, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("StatusDotCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let dot = NSView()
            dot.wantsLayer = true
            dot.layer?.cornerRadius = 5
            dot.layer?.backgroundColor = healthColor(for: server).cgColor
            dot.translatesAutoresizingMaskIntoConstraints = false
            // FR-011: no surface may render `level` as text, including
            // accessibility labels — use the one status label table.
            dot.setAccessibilityLabel("Health: \(server.health?.statusLabel ?? (server.connected ? "connected" : "disconnected"))")
            cell.addSubview(dot)
            NSLayoutConstraint.activate([
                dot.widthAnchor.constraint(equalToConstant: 10),
                dot.heightAnchor.constraint(equalToConstant: 10),
                dot.centerXAnchor.constraint(equalTo: cell.centerXAnchor),
                dot.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        private func makeNameCell(server: ServerStatus, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("NameCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let label = NSTextField(labelWithString: server.name)
            label.font = .systemFont(ofSize: NSFont.systemFontSize * fontScale, weight: .semibold)
            label.lineBreakMode = .byTruncatingTail
            label.translatesAutoresizingMaskIntoConstraints = false
            cell.addSubview(label)
            NSLayoutConstraint.activate([
                label.leadingAnchor.constraint(equalTo: cell.leadingAnchor, constant: 4),
                label.trailingAnchor.constraint(equalTo: cell.trailingAnchor, constant: -4),
                label.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        private func makeTypeCell(server: ServerStatus, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("TypeCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let label = NSTextField(labelWithString: server.protocol)
            label.font = .systemFont(ofSize: NSFont.smallSystemFontSize * fontScale)
            label.textColor = .secondaryLabelColor
            label.lineBreakMode = .byTruncatingTail
            label.translatesAutoresizingMaskIntoConstraints = false
            cell.addSubview(label)
            NSLayoutConstraint.activate([
                label.leadingAnchor.constraint(equalTo: cell.leadingAnchor, constant: 4),
                label.trailingAnchor.constraint(equalTo: cell.trailingAnchor, constant: -4),
                label.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        // Spec 109 FR-011/FR-014 (T049): the visible text is the shared status
        // label (+ optional detail) from ServerStatusLinePresentation, the same
        // string the tray submenu and the detail header render — never a
        // locally derived "Connected"/"Quarantined".
        private func makeStateCell(server: ServerStatus, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("StateCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let line = ServerStatusLinePresentation.line(for: server)
            let statusColor: NSColor
            switch line.tone {
            case .success: statusColor = .systemGreen
            case .neutral: statusColor = .secondaryLabelColor
            case .warning: statusColor = .systemOrange
            case .error: statusColor = .systemRed
            }

            let label = NSTextField(labelWithString: ServerStatusLinePresentation.text(for: server))
            label.font = .systemFont(ofSize: NSFont.smallSystemFontSize * fontScale)
            label.textColor = statusColor
            label.lineBreakMode = .byTruncatingTail
            label.translatesAutoresizingMaskIntoConstraints = false
            cell.addSubview(label)
            // A narrow status column can truncate the freshness marker.
            cell.toolTip = [line.tooltip, ServerStatusLinePresentation.disabledTools(for: server)]
                .compactMap { $0 }.joined(separator: "\n")
            NSLayoutConstraint.activate([
                label.leadingAnchor.constraint(equalTo: cell.leadingAnchor, constant: 4),
                label.trailingAnchor.constraint(equalTo: cell.trailingAnchor, constant: -4),
                label.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        private func makeToolsCell(server: ServerStatus, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("ToolsCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let text = server.toolCount > 0 ? "\(server.toolCount)" : "-"
            let label = NSTextField(labelWithString: text)
            label.font = .monospacedDigitSystemFont(ofSize: NSFont.smallSystemFontSize * fontScale, weight: .regular)
            label.textColor = .secondaryLabelColor
            label.alignment = .right
            label.translatesAutoresizingMaskIntoConstraints = false
            cell.addSubview(label)
            NSLayoutConstraint.activate([
                label.leadingAnchor.constraint(equalTo: cell.leadingAnchor, constant: 4),
                label.trailingAnchor.constraint(equalTo: cell.trailingAnchor, constant: -4),
                label.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        private func makePendingCell(server: ServerStatus, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("PendingCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let count = server.pendingApprovalCount
            let text = count > 0 ? "\(count)" : "-"
            let label = NSTextField(labelWithString: text)
            label.font = .monospacedDigitSystemFont(ofSize: NSFont.smallSystemFontSize * fontScale, weight: .regular)
            label.textColor = count > 0 ? .systemOrange : .secondaryLabelColor
            label.alignment = .right
            label.translatesAutoresizingMaskIntoConstraints = false
            cell.addSubview(label)
            if count > 0 {
                cell.toolTip = "\(count) tool(s) awaiting approval"
            }
            NSLayoutConstraint.activate([
                label.leadingAnchor.constraint(equalTo: cell.leadingAnchor, constant: 4),
                label.trailingAnchor.constraint(equalTo: cell.trailingAnchor, constant: -4),
                label.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        private func makeTokenSizeCell(server: ServerStatus, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("TokenSizeCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let text: String
            if let size = server.toolListTokenSize, size > 0 {
                text = formatTokenSize(size)
            } else {
                text = "-"
            }
            let label = NSTextField(labelWithString: text)
            label.font = .monospacedDigitSystemFont(ofSize: NSFont.smallSystemFontSize * fontScale, weight: .regular)
            label.textColor = .secondaryLabelColor
            label.alignment = .right
            label.translatesAutoresizingMaskIntoConstraints = false
            cell.addSubview(label)
            NSLayoutConstraint.activate([
                label.leadingAnchor.constraint(equalTo: cell.leadingAnchor, constant: 4),
                label.trailingAnchor.constraint(equalTo: cell.trailingAnchor, constant: -4),
                label.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        private func makeActionsCell(server: ServerStatus, row: Int, tableView: NSTableView) -> NSView {
            let cellId = NSUserInterfaceItemIdentifier("ActionsCell")
            let cell = reuseOrCreate(tableView: tableView, identifier: cellId)

            let stack = NSStackView()
            stack.orientation = .horizontal
            stack.spacing = 2
            stack.alignment = .centerY
            stack.translatesAutoresizingMaskIntoConstraints = false

            // Spec 109 FR-013/FR-014: the row's ONE primary action, from the
            // same pure mapping and label table the tray submenu uses for
            // the identical `actions[0]` value. Leads the stack, tinted to
            // stand out from the always-present icons that follow.
            if let primary = ServerRowPresentation.primaryAction(for: server) {
                let primaryButton = makeIconButton(
                    symbolName: primaryActionSymbol(primary.kind),
                    accessibilityLabel: primary.label,
                    action: #selector(primaryActionClicked(_:)),
                    tag: row
                )
                primaryButton.contentTintColor = .controlAccentColor
                primaryButton.toolTip = primary.label
                stack.addArrangedSubview(primaryButton)
            }

            // Review round 2 (109-e medium finding): these two icons used to
            // be unconditional, so a disabled server (primary = Enable) or a
            // restart-needing one (primary = Restart) showed the identical
            // command twice in the same row — once as the accent-tinted
            // primary button above, once as the plain icon below. Reusing
            // `TraySecondaryPresentation` (the tray submenu's own dedup rule
            // for the same `actions[0]` value) keeps both surfaces from
            // drifting apart on which duplicate they suppress.
            let secondaryActions = TraySecondaryPresentation.items(for: server)

            // Play/Stop toggle button
            if let toggle = secondaryActions.first(where: { if case .toggleEnabled = $0 { return true }; return false }),
               case .toggleEnabled(let enable) = toggle {
                let toggleLabel = server.protocol == "stdio"
                    ? (enable ? "Start" : "Stop")
                    : (enable ? "Enable" : "Disable")
                let toggleButton = makeIconButton(
                    symbolName: enable ? "play.fill" : "stop.fill",
                    accessibilityLabel: toggleLabel,
                    action: #selector(toggleEnabledClicked(_:)),
                    tag: row
                )
                toggleButton.contentTintColor = enable ? .systemGreen : .systemGray
                stack.addArrangedSubview(toggleButton)
            }

            // Restart button
            if secondaryActions.contains(.restart) {
                let restartButton = makeIconButton(
                    symbolName: "arrow.clockwise",
                    accessibilityLabel: "Restart",
                    action: #selector(restartButtonClicked(_:)),
                    tag: row
                )
                stack.addArrangedSubview(restartButton)
            }

            // Info button (opens detail)
            let infoButton = makeIconButton(
                symbolName: "info.circle",
                accessibilityLabel: "Details",
                action: #selector(infoButtonClicked(_:)),
                tag: row
            )
            stack.addArrangedSubview(infoButton)

            // Delete button
            let deleteButton = makeIconButton(
                symbolName: "trash",
                accessibilityLabel: "Delete",
                action: #selector(deleteButtonClicked(_:)),
                tag: row
            )
            deleteButton.contentTintColor = .systemRed
            stack.addArrangedSubview(deleteButton)

            cell.addSubview(stack)
            NSLayoutConstraint.activate([
                stack.leadingAnchor.constraint(equalTo: cell.leadingAnchor, constant: 2),
                stack.trailingAnchor.constraint(lessThanOrEqualTo: cell.trailingAnchor, constant: -2),
                stack.centerYAnchor.constraint(equalTo: cell.centerYAnchor)
            ])
            return cell
        }

        // MARK: - Helpers

        private func reuseOrCreate(tableView: NSTableView, identifier: NSUserInterfaceItemIdentifier) -> NSTableCellView {
            if let reused = tableView.makeView(withIdentifier: identifier, owner: nil) as? NSTableCellView {
                reused.subviews.forEach { $0.removeFromSuperview() }
                return reused
            }
            let cell = NSTableCellView()
            cell.identifier = identifier
            return cell
        }

        private func makeIconButton(symbolName: String, accessibilityLabel: String, action: Selector, tag: Int) -> NSButton {
            let button = NSButton(frame: NSRect(x: 0, y: 0, width: 24, height: 24))
            button.bezelStyle = .accessoryBarAction
            button.image = NSImage(systemSymbolName: symbolName, accessibilityDescription: accessibilityLabel)
            button.imagePosition = .imageOnly
            button.isBordered = false
            button.target = self
            button.action = action
            button.tag = tag
            button.translatesAutoresizingMaskIntoConstraints = false
            NSLayoutConstraint.activate([
                button.widthAnchor.constraint(equalToConstant: 24),
                button.heightAnchor.constraint(equalToConstant: 24)
            ])
            return button
        }

        private func formatTokenSize(_ size: Int) -> String {
            if size >= 1_000_000 {
                return String(format: "%.1fM", Double(size) / 1_000_000.0)
            } else if size >= 1_000 {
                return String(format: "%.1fK", Double(size) / 1_000.0)
            }
            return "\(size)"
        }

        private func healthColor(for server: ServerStatus) -> NSColor {
            server.statusNSColor
        }
    }
}

/// Pure routing logic for the `.showAddServer` / `.showServerDetail`
/// notifications, extracted so it is unit-testable without a SwiftUI harness.
enum ServersRouteReducer {
    struct DetailRoute: Equatable {
        let server: ServerStatus
        let tab: ServerDetailTab
        let focusField: TrayConfigFocusField?
    }

    static func addServerTab(for payload: Any?) -> AddServerTab {
        (payload as? AddServerTab) ?? .catalog
    }

    /// nil when the payload is unrecognised or the server is not (yet) in either
    /// list; the notification is then dropped, as before.
    static func detailRoute(for payload: Any?, servers: [ServerStatus], fallback: [ServerStatus]) -> DetailRoute? {
        let name: String
        var tab: ServerDetailTab = .tools
        var focus: TrayConfigFocusField?
        if let target = payload as? ServerDetailTarget {
            name = target.serverName; tab = target.tab; focus = target.focusField
        } else if let n = payload as? String {
            name = n
        } else {
            return nil
        }
        guard let server = servers.first(where: { $0.name == name }) ?? fallback.first(where: { $0.name == name }) else { return nil }
        return DetailRoute(server: server, tab: tab, focusField: focus)
    }
}
