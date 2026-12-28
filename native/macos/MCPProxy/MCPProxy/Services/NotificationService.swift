// NotificationService.swift
// MCPProxy
//
// macOS notification delivery with rate limiting and category registration.
// Uses UNUserNotificationCenter for native notification support.

import Foundation
import UserNotifications

// MARK: - Notification Categories

/// Identifiers for notification categories, matching the action buttons shown to the user.
enum NotificationCategory: String {
    case sensitiveData = "SENSITIVE_DATA"
    case quarantine = "QUARANTINE"
    case oauthExpiry = "OAUTH_EXPIRY"
    case coreError = "CORE_ERROR"
    case updateAvailable = "UPDATE_AVAILABLE"
}

/// Identifiers for notification actions (buttons).
enum NotificationAction: String {
    case viewDetails = "VIEW_DETAILS"
    case approve = "APPROVE"
    case login = "LOG_IN"
    case restart = "RESTART"
    case dismiss = "DISMISS"
    case update = "UPDATE"
}

// MARK: - Connection Settle Gate

/// Decides whether SSE-replay-driven notifications (quarantine, sensitive-data)
/// may fire, based on how recently the core connection was unsettled.
///
/// These notifications use a "count went up vs the last-seen value" heuristic.
/// When the core is stuck in a re-init / restart loop (observed ~10s cadence),
/// each cycle disconnects then replays the full server/activity state, so the
/// tracked count transiently drops and is re-established — making every cycle
/// look like a brand-new event and producing a notification storm (MCP-2328).
///
/// The gate requires the connection to have been free of instability for
/// `settleInterval` before such notifications are allowed again. An active loop
/// re-marks the connection unsettled faster than it can settle (the loop period
/// is shorter than `settleInterval`), so nothing fires for its duration; a
/// genuinely stable connection settles and lets legitimate events through.
struct ConnectionSettleGate {

    /// How long the connection must be free of instability before
    /// replay-driven notifications are allowed again. Chosen above the
    /// observed ~10s re-init loop period so an active loop never appears
    /// settled.
    let settleInterval: TimeInterval

    /// Timestamp of the most recent instability signal, or `nil` if the
    /// connection has never been marked unsettled (steady since launch).
    private var lastUnsettledAt: Date?

    init(settleInterval: TimeInterval = 12) {
        self.settleInterval = settleInterval
    }

    /// Record an instability signal: a reconnect, relaunch, error transition,
    /// or config reload. Resets the settle window.
    mutating func markUnsettled(now: Date = Date()) {
        lastUnsettledAt = now
    }

    /// Whether replay-driven notifications may fire at `now`. True when no
    /// instability has been seen within `settleInterval`.
    func isSettled(now: Date = Date()) -> Bool {
        guard let last = lastUnsettledAt else { return true }
        return now.timeIntervalSince(last) >= settleInterval
    }
}

// MARK: - Notification Service

/// Actor that manages macOS notification delivery with rate limiting.
///
/// Rate limiting prevents notification storms when many events arrive in quick
/// succession (e.g., a server reconnecting rapidly). Each notification type
/// is independently throttled to at most one delivery per `rateLimitInterval`.
actor NotificationService {

    /// Tracks the last delivery time for each (category + key) pair.
    private var lastNotifications: [String: Date] = [:]

    /// Minimum interval between repeated notifications of the same kind.
    private let rateLimitInterval: TimeInterval = 300 // 5 minutes

    /// Gate that suppresses replay-driven notifications while the core
    /// connection is unsettled (e.g. during a backend re-init loop). See
    /// `ConnectionSettleGate` and `markConnectionUnsettled()`.
    private var settleGate = ConnectionSettleGate()

    /// The shared notification center.
    ///
    /// Resolved lazily on first use rather than at init: `current()` requires a
    /// real application bundle and raises `NSInternalInconsistencyException`
    /// otherwise, which made merely CONSTRUCTING this service — and therefore
    /// anything that depends on it, such as `CoreProcessManager` — impossible to
    /// unit-test. Delivery paths are unchanged; nothing in the app touches the
    /// center before `setup()`.
    private lazy var center = UNUserNotificationCenter.current()

    /// Whether this service may actually talk to `UNUserNotificationCenter`.
    ///
    /// `current()` requires a real application bundle and raises
    /// `NSInternalInconsistencyException` otherwise, which kills a unit-test
    /// process outright. Tests construct the service with delivery off so that
    /// code paths which happen to send a notification (a core-exit handler, say)
    /// are exercisable. Always on in the app.
    private let deliveryEnabled: Bool

    init(deliveryEnabled: Bool = true) {
        self.deliveryEnabled = deliveryEnabled
    }

    // MARK: - Setup

    /// Request notification permission and register action categories.
    /// Call this once during app launch.
    func setup() async {
        guard deliveryEnabled else { return }
        // Request authorization
        do {
            let granted = try await center.requestAuthorization(options: [.alert, .sound, .badge])
            if !granted {
                // User declined; notifications will silently fail. Not blocking.
                return
            }
        } catch {
            // Authorization request failed; continue without notifications.
            return
        }

        // Register notification categories with action buttons
        let categories = buildCategories()
        center.setNotificationCategories(categories)
    }

    // MARK: - Connection State

    /// Record that the core connection just became unsettled — a reconnect,
    /// relaunch, error transition, or config reload. Replay-driven
    /// notifications (quarantine, sensitive-data) are suppressed until the
    /// connection has been continuously settled for the gate's interval. This
    /// is what breaks the notification storm during a backend re-init loop
    /// (MCP-2328): each loop cycle re-marks the connection unsettled before it
    /// can settle, so no spurious replay alert ever fires.
    func markConnectionUnsettled() {
        settleGate.markUnsettled()
    }

    // MARK: - Notification Senders

    /// Notify about sensitive data detected in a tool call.
    ///
    /// NO PRODUCTION CALLERS as of the tray glance work, and none before it
    /// either: the only caller was a `case "activity"` SSE branch, and no Go
    /// code emits a bare `"activity"` event, so this has never fired on any
    /// build. The intended trigger is the `sensitive_data.detected` event the
    /// core does emit (`internal/runtime/events.go`), which the tray's SSE
    /// switch has no case for. Kept rather than deleted because wiring that
    /// event is a scoped feature — copy, rate-limiter keying, whether it should
    /// also drive the tray icon — and this is the reviewed, rate-limited
    /// plumbing it will want. `NotificationRateLimitTests` covers it meanwhile.
    func sendSensitiveDataAlert(server: String, tool: String, category: String) async {
        // Suppress while the connection is unsettled: a re-init loop replays
        // the full activity list each cycle, which the count-delta heuristic
        // upstream would otherwise read as a fresh detection.
        guard settleGate.isSettled() else { return }
        let key = "sensitive:\(server):\(tool)"
        guard shouldDeliver(key: key) else { return }

        let content = UNMutableNotificationContent()
        content.title = "Sensitive Data Detected"
        content.subtitle = "\(server):\(tool)"
        content.body = "A \(category) detection was found in tool call arguments or response. Review in the activity log."
        content.sound = .default
        content.categoryIdentifier = NotificationCategory.sensitiveData.rawValue
        content.userInfo = [
            "server": server,
            "tool": tool,
            "category": category,
        ]

        await deliver(content: content, identifier: "sensitive-\(server)-\(tool)-\(Date().timeIntervalSince1970)")
        markDelivered(key: key)
    }

    /// Notify about a server entering quarantine (new or changed tools detected).
    func sendQuarantineAlert(server: String, toolCount: Int) async {
        // Suppress while the connection is unsettled: a re-init loop replays
        // the full server list each cycle, which the count-delta heuristic
        // upstream would otherwise read as a fresh quarantine event.
        guard settleGate.isSettled() else { return }
        let key = "quarantine:\(server)"
        guard shouldDeliver(key: key) else { return }

        let content = UNMutableNotificationContent()
        content.title = "Server Quarantined"
        content.subtitle = server
        content.body = "\(toolCount) tool\(toolCount == 1 ? "" : "s") need\(toolCount == 1 ? "s" : "") approval before use."
        content.sound = .default
        content.categoryIdentifier = NotificationCategory.quarantine.rawValue
        content.userInfo = [
            "server": server,
            "toolCount": toolCount,
        ]

        await deliver(content: content, identifier: "quarantine-\(server)-\(Date().timeIntervalSince1970)")
        markDelivered(key: key)
    }

    /// Notify about an OAuth token nearing expiry.
    func sendOAuthExpiryAlert(server: String, expiresIn: TimeInterval) async {
        let key = "oauth:\(server)"
        guard shouldDeliver(key: key) else { return }

        let hours = Int(expiresIn / 3600)
        let timeDescription: String
        if hours > 0 {
            timeDescription = "\(hours) hour\(hours == 1 ? "" : "s")"
        } else {
            let minutes = max(1, Int(expiresIn / 60))
            timeDescription = "\(minutes) minute\(minutes == 1 ? "" : "s")"
        }

        let content = UNMutableNotificationContent()
        content.title = "OAuth Token Expiring"
        content.subtitle = server
        content.body = "Token expires in \(timeDescription). Log in again to refresh."
        content.sound = .default
        content.categoryIdentifier = NotificationCategory.oauthExpiry.rawValue
        content.userInfo = [
            "server": server,
            "expiresIn": expiresIn,
        ]

        await deliver(content: content, identifier: "oauth-\(server)-\(Date().timeIntervalSince1970)")
        markDelivered(key: key)
    }

    /// Notify about a core process error.
    func sendCoreError(error: CoreError) async {
        let key = "core-error"
        guard shouldDeliver(key: key) else { return }

        let content = UNMutableNotificationContent()
        content.title = "MCPProxy Error"
        content.body = error.userMessage
        content.sound = .defaultCritical
        content.categoryIdentifier = NotificationCategory.coreError.rawValue
        content.userInfo = [
            "errorMessage": error.userMessage,
            "isRetryable": error.isRetryable,
        ]

        await deliver(content: content, identifier: "core-error-\(Date().timeIntervalSince1970)")
        markDelivered(key: key)
    }

    /// Notify about an available software update.
    func sendUpdateAvailable(version: String) async {
        let key = "update:\(version)"
        guard shouldDeliver(key: key) else { return }

        let content = UNMutableNotificationContent()
        content.title = "MCPProxy Update Available"
        content.body = "Version \(version) is ready to install."
        content.sound = .default
        content.categoryIdentifier = NotificationCategory.updateAvailable.rawValue
        content.userInfo = [
            "version": version,
        ]

        await deliver(content: content, identifier: "update-\(version)")
        markDelivered(key: key)
    }

    /// Notify that an MCP client asks to sign in through the browser (Spec 132).
    /// `clientLabel` must already be cleaned (`SignInPresentation.sanitizedLabel`).
    /// The notification only points at the tray menu; approval is on the Web UI page.
    func sendSignInRequest(requestId: String, clientLabel: String) async {
        let key = "signin:\(requestId)"
        guard shouldDeliver(key: key) else { return }

        let content = UNMutableNotificationContent()
        content.title = "Sign-in request"
        content.body = "\(clientLabel) wants to sign in. Choose \"Approve sign-in\u{2026}\" in the MCPProxy menu."
        content.sound = .default
        content.userInfo = ["requestId": requestId]

        await deliver(content: content, identifier: "signin-\(requestId)")
        markDelivered(key: key)
    }

    /// Spec 145 FR-019: a remote sign-in request. `text` is the finished body
    /// (`SignInPresentation.remoteNotificationText`).
    func sendRemoteSignInRequest(requestId: String, text: String) async {
        let key = "signin:\(requestId)"
        guard shouldDeliver(key: key) else { return }

        let content = UNMutableNotificationContent()
        content.title = "Sign-in request"
        content.body = text
        content.sound = .default
        content.userInfo = ["requestId": requestId, "remote": true]

        await deliver(content: content, identifier: "signin-\(requestId)")
        markDelivered(key: key)
    }

    /// Spec 149: the profiles moved to the policy file at the first start of
    /// this build. Sent once per notice by the caller (it remembers the
    /// revision); access is unchanged, so the text stays calm.
    func sendPolicyMigrationNotice(revision: Int) async {
        let content = UNMutableNotificationContent()
        content.title = "Your profiles moved to policy.yaml"
        content.body = "Access is unchanged. A backup of the previous configuration was kept. Open Profiles in the Web UI to review it."
        content.sound = .default
        content.userInfo = ["policyMigrationRevision": revision]
        await deliver(content: content, identifier: "policy-migration-\(revision)")
    }

    // MARK: - Rate Limiting

    /// Check whether a notification with the given key should be delivered,
    /// based on the rate limit interval.
    private func shouldDeliver(key: String) -> Bool {
        if let lastTime = lastNotifications[key] {
            return Date().timeIntervalSince(lastTime) >= rateLimitInterval
        }
        return true
    }

    /// Record that a notification was delivered for the given key.
    private func markDelivered(key: String) {
        lastNotifications[key] = Date()

        // Prune old entries to prevent unbounded growth
        let cutoff = Date().addingTimeInterval(-rateLimitInterval * 2)
        lastNotifications = lastNotifications.filter { $0.value > cutoff }
    }

    // MARK: - Delivery

    /// Schedule a notification for immediate delivery.
    private func deliver(content: UNMutableNotificationContent, identifier: String) async {
        guard deliveryEnabled else { return }
        let trigger = UNTimeIntervalNotificationTrigger(timeInterval: 0.1, repeats: false)
        let request = UNNotificationRequest(
            identifier: identifier,
            content: content,
            trigger: trigger
        )
        do {
            try await center.add(request)
        } catch {
            // Notification delivery failed; non-fatal.
        }
    }

    // MARK: - Category Builder

    /// Build the set of notification categories with their action buttons.
    private func buildCategories() -> Set<UNNotificationCategory> {
        // Sensitive Data: View Details, Dismiss
        let sensitiveDataCategory = UNNotificationCategory(
            identifier: NotificationCategory.sensitiveData.rawValue,
            actions: [
                UNNotificationAction(
                    identifier: NotificationAction.viewDetails.rawValue,
                    title: "View Details",
                    options: [.foreground]
                ),
                UNNotificationAction(
                    identifier: NotificationAction.dismiss.rawValue,
                    title: "Dismiss",
                    options: [.destructive]
                ),
            ],
            intentIdentifiers: [],
            hiddenPreviewsBodyPlaceholder: "Sensitive data was detected"
        )

        // Quarantine: Approve, View Details
        let quarantineCategory = UNNotificationCategory(
            identifier: NotificationCategory.quarantine.rawValue,
            actions: [
                UNNotificationAction(
                    identifier: NotificationAction.approve.rawValue,
                    title: "Approve",
                    options: [.foreground]
                ),
                UNNotificationAction(
                    identifier: NotificationAction.viewDetails.rawValue,
                    title: "View Details",
                    options: [.foreground]
                ),
            ],
            intentIdentifiers: [],
            hiddenPreviewsBodyPlaceholder: "A server was quarantined"
        )

        // OAuth Expiry: Log In, Dismiss
        let oauthExpiryCategory = UNNotificationCategory(
            identifier: NotificationCategory.oauthExpiry.rawValue,
            actions: [
                UNNotificationAction(
                    identifier: NotificationAction.login.rawValue,
                    title: "Log In",
                    options: [.foreground]
                ),
                UNNotificationAction(
                    identifier: NotificationAction.dismiss.rawValue,
                    title: "Dismiss",
                    options: []
                ),
            ],
            intentIdentifiers: [],
            hiddenPreviewsBodyPlaceholder: "OAuth token expiring"
        )

        // Core Error: Restart, View Details
        let coreErrorCategory = UNNotificationCategory(
            identifier: NotificationCategory.coreError.rawValue,
            actions: [
                UNNotificationAction(
                    identifier: NotificationAction.restart.rawValue,
                    title: "Restart",
                    options: [.foreground]
                ),
                UNNotificationAction(
                    identifier: NotificationAction.viewDetails.rawValue,
                    title: "View Logs",
                    options: [.foreground]
                ),
            ],
            intentIdentifiers: [],
            hiddenPreviewsBodyPlaceholder: "MCPProxy encountered an error"
        )

        // Update Available: Update, Dismiss
        let updateCategory = UNNotificationCategory(
            identifier: NotificationCategory.updateAvailable.rawValue,
            actions: [
                UNNotificationAction(
                    identifier: NotificationAction.update.rawValue,
                    title: "Update Now",
                    options: [.foreground]
                ),
                UNNotificationAction(
                    identifier: NotificationAction.dismiss.rawValue,
                    title: "Later",
                    options: []
                ),
            ],
            intentIdentifiers: [],
            hiddenPreviewsBodyPlaceholder: "An update is available"
        )

        return [
            sensitiveDataCategory,
            quarantineCategory,
            oauthExpiryCategory,
            coreErrorCategory,
            updateCategory,
        ]
    }
}
