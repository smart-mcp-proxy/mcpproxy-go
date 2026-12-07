import Foundation

/// A browser sign-in request waiting for the administrator (Spec 132). The core
/// emits `oauth.authorization_pending` when an MCP client asks to sign in and
/// `GET /api/v1/oauth/authorizations` lists what is still waiting. The tray only
/// shows the request and opens the consent page in the Web UI; it never decides
/// one. `clientLabel` is text the client chose, so it is stored already cleaned.
struct SignInRequest: Equatable, Identifiable, Sendable {
    let id: String
    let clientLabel: String
    let expiresAt: Date
}

/// Decoding of the two SSE events and of the list response. Dates in the list
/// are RFC 3339 with fractional seconds, which `JSONDecoder` does not read, so
/// they stay strings until `SignInPresentation.parseDate`.
enum SignInWire {
    struct Pending: Equatable, Sendable {
        let requestID: String
        let clientLabel: String
        /// The registered client id, the fallback name when there is no label.
        let clientID: String
        /// Spec 145: the request came through the user's tunnel. It is not in
        /// `/api/v1/oauth/authorizations`; it is approved by typing the code
        /// shown in the requesting browser.
        let remote: Bool

        init(requestID: String, clientLabel: String, clientID: String = "", remote: Bool = false) {
            self.requestID = requestID
            self.clientLabel = clientLabel
            self.clientID = clientID
            self.remote = remote
        }
    }

    struct Decided: Equatable, Sendable {
        let requestID: String
        let status: String
        let remote: Bool

        init(requestID: String, status: String, remote: Bool = false) {
            self.requestID = requestID
            self.status = status
            self.remote = remote
        }
    }

    struct Summary: Decodable, Equatable, Sendable {
        let id: String
        let clientLabel: String?
        let expiresAt: String?

        enum CodingKeys: String, CodingKey {
            case id
            case clientLabel = "client_label"
            case expiresAt = "expires_at"
        }
    }

    /// Events arrive as `{"payload": {...}}`; a bare object is accepted too.
    private static func payload(_ data: String) -> [String: Any]? {
        guard let bytes = data.data(using: .utf8),
              let raw = try? JSONSerialization.jsonObject(with: bytes) as? [String: Any] else { return nil }
        return raw["payload"] as? [String: Any] ?? raw
    }

    static func decodePending(_ data: String) -> Pending? {
        guard let p = payload(data),
              let id = p["request_id"] as? String, !id.isEmpty else { return nil }
        return Pending(requestID: id, clientLabel: p["client_label"] as? String ?? "",
                       clientID: p["client_id"] as? String ?? "", remote: p["remote"] as? Bool ?? false)
    }

    static func decodeDecided(_ data: String) -> Decided? {
        guard let p = payload(data),
              let id = p["request_id"] as? String, !id.isEmpty else { return nil }
        return Decided(requestID: id, status: p["status"] as? String ?? "", remote: p["remote"] as? Bool ?? false)
    }
}

enum SignInPresentation {
    /// How long the core keeps a request (10 minutes). The pending event carries
    /// no expiry, so an event-born entry gets this from the moment it arrived;
    /// the list reload replaces it with the core's own `expires_at`.
    static let defaultLifetime: TimeInterval = 600

    /// Menu rows shown before the rest fold into one "N more" row.
    static let maxMenuRows = 5

    static let labelLimit = 40
    static let fallbackLabel = "an application"

    /// The label is untrusted: another process chose it. Control and format
    /// characters (bidi overrides, zero-width) are dropped, white space runs
    /// (newlines included) collapse to one space, the result is cut to
    /// `labelLimit` characters. The text is only ever set as a plain menu or
    /// notification string, never as markup. Blank input becomes a neutral phrase.
    static func sanitizedLabel(_ raw: String) -> String {
        var scalars = String.UnicodeScalarView()
        for scalar in raw.unicodeScalars {
            switch scalar.properties.generalCategory {
            case .control, .format, .lineSeparator, .paragraphSeparator, .surrogate, .privateUse, .unassigned:
                if scalar == "\n" || scalar == "\t" || scalar == "\r" { scalars.append(" ") }
            default:
                scalars.append(scalar)
            }
        }
        let collapsed = String(scalars).split(whereSeparator: { $0.isWhitespace }).joined(separator: " ")
        guard !collapsed.isEmpty else { return fallbackLabel }
        return GlanceFormatting.tailTruncated(collapsed, limit: labelLimit)
    }

    /// The menu rows for `store` at `now`: expired requests never appear, the
    /// first `maxMenuRows` are shown and the rest fold into a submenu.
    static func menuRows(_ store: SignInRequestStore, now: Date = Date())
        -> (shown: [SignInRequest], overflow: [SignInRequest]) {
        let live = store.live(now: now)
        return (Array(live.prefix(maxMenuRows)), Array(live.dropFirst(maxMenuRows)))
    }

    static func menuTitle(for request: SignInRequest) -> String {
        // A truncated label already ends in an ellipsis; do not stack two.
        request.clientLabel.hasSuffix("\u{2026}")
            ? "Approve sign-in for \(request.clientLabel)"
            : "Approve sign-in for \(request.clientLabel)\u{2026}"
    }

    /// Spec 145 FR-019: the notification body of a remote sign-in request. The
    /// client is the label, else the client id; never the user code (the tray
    /// never reads it).
    static func remoteNotificationText(clientLabel: String, clientID: String) -> String {
        let name = clientLabel.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? clientID : clientLabel
        return "Remote sign-in request for \(sanitizedLabel(name)) \u{2014} code shown in the requesting browser"
    }

    /// What the tray does with a pending event. A remote request is never
    /// listed from, or looked up through, the loopback `/oauth/authorizations`
    /// endpoint (it is not there); it only notifies.
    enum PendingAction: Equatable {
        case listAndNotify(label: String)
        case notifyRemote(text: String)
    }

    static func action(for pending: SignInWire.Pending) -> PendingAction {
        pending.remote
            ? .notifyRemote(text: remoteNotificationText(clientLabel: pending.clientLabel, clientID: pending.clientID))
            : .listAndNotify(label: sanitizedLabel(pending.clientLabel))
    }

    /// The Web UI route the menu item opens; `WebUILink.url` adds `/ui` and the
    /// API key the way "Open Web UI in Browser" does.
    static func webUIPath(requestID: String) -> String {
        "/authorize?request=\(WebUILink.pathSegment(requestID))"
    }

    private static let fractional: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()
    private static let plain = ISO8601DateFormatter()

    static func parseDate(_ text: String?) -> Date? {
        guard let text, !text.isEmpty else { return nil }
        return fractional.date(from: text) ?? plain.date(from: text)
    }
}

/// The pending requests, newest first. A value type so the reducer is tested
/// without AppState. Every mutation is idempotent: the same request can arrive
/// by event and by list reload.
struct SignInRequestStore: Equatable, Sendable {
    private(set) var requests: [SignInRequest] = []
    /// Increases on every change of content, so a list reload can tell that an
    /// event landed while its GET was in flight.
    private(set) var revision = 0

    var isEmpty: Bool { requests.isEmpty }

    /// Requests whose deadline has not passed.
    func live(now: Date = Date()) -> [SignInRequest] {
        requests.filter { $0.expiresAt > now }
    }

    /// Adds a request. Returns true when it was not already listed (so the
    /// caller notifies once). An already-expired request is ignored.
    @discardableResult
    mutating func add(_ request: SignInRequest, now: Date = Date()) -> Bool {
        guard request.expiresAt > now else { return false }
        if let index = requests.firstIndex(where: { $0.id == request.id }) {
            requests[index] = request
            revision += 1 // an accepted event, even if it changes nothing visible
            return false
        }
        requests.insert(request, at: 0)
        revision += 1
        return true
    }

    mutating func remove(id: String) {
        requests.removeAll { $0.id == id }
        // An accepted decision advances the revision even when the id is
        // absent (the pending event may have been missed): a reload snapshot
        // taken before it must not be applied afterwards.
        revision += 1
    }

    mutating func expire(now: Date = Date()) {
        let before = requests.count
        requests.removeAll { $0.expiresAt <= now }
        if requests.count != before { revision += 1 }
    }

    /// The core's list is authoritative: what it no longer names is gone
    /// (decided, cancelled or expired while the tray was not listening). The
    /// list is newest first, so its order is kept.
    mutating func replaceAll(with fresh: [SignInRequest], now: Date = Date()) {
        var seen = Set<String>()
        let next = fresh.filter { $0.expiresAt > now && seen.insert($0.id).inserted }
        if next != requests { requests = next; revision += 1 }
    }

    mutating func clear() {
        if !requests.isEmpty { requests = []; revision += 1 }
    }
}
