import Foundation

/// AppKit records on the main thread. The API client consumes the deltas
/// from its actor without starting a request when the menu opens.
final class TrayActions: @unchecked Sendable {
    static let shared = TrayActions()
    enum Action { case menu, main, settings }

    struct Batch: Sendable {
        var menu: UInt16 = 0
        var main: UInt16 = 0
        var settings: UInt16 = 0

        // Send zeros too, to distinguish a supported app from an older app.
        var header: String { "\(menu),\(main),\(settings)" }
    }

    private let lock = NSLock()
    private var pending = Batch()

    func record(_ action: Action) {
        lock.lock()
        defer { lock.unlock() }
        switch action {
        case .menu: if pending.menu < .max { pending.menu += 1 }
        case .main: if pending.main < .max { pending.main += 1 }
        case .settings: if pending.settings < .max { pending.settings += 1 }
        }
    }

    func take() -> Batch {
        lock.lock()
        defer { lock.unlock() }
        let batch = pending
        pending = Batch()
        return batch
    }

    /// Restore only known connection failures. A timeout after sending
    /// might already have reached the core, so replay could double-count.
    func restoreIfUnsent(_ batch: Batch, error: Error) {
        let failure = error as NSError
        let socketUnavailable = failure.domain == NSPOSIXErrorDomain
            && [Int(ECONNREFUSED), Int(ENOENT)].contains(failure.code)
        guard socketUnavailable || (error as? URLError)?.code == .cannotConnectToHost else { return }
        lock.lock()
        defer { lock.unlock() }
        pending.menu = UInt16(clamping: Int(pending.menu) + Int(batch.menu))
        pending.main = UInt16(clamping: Int(pending.main) + Int(batch.main))
        pending.settings = UInt16(clamping: Int(pending.settings) + Int(batch.settings))
    }
}

extension TrayActions {
    /// The core reads the batch only inside its `/api/v1` router. A request
    /// to any other path (the `/ready` probe before each refresh) would be
    /// answered 200 with the batch unread, so it must not take one.
    static func isCounted(path: String) -> Bool { path.hasPrefix("/api/v1/") }
}
