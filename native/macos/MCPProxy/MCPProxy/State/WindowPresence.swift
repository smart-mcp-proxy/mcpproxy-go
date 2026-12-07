import AppKit

/// Whether one of the app's real windows (main window, Settings) is open.
///
/// The menu bar menu and the windows share one API client, so the core cannot
/// tell them apart from the `X-MCPProxy-Client: tray/…` header alone. While a
/// window is open the client adds `X-MCPProxy-Tray-Window: 1`, which the core
/// counts as `surface_requests.tray_window` (issue #2140). The flag is read
/// from the API client's actor, so it sits behind a lock.
enum WindowPresence {
    /// Header the core reads; the only value ever sent is "1".
    static let headerName = "X-MCPProxy-Tray-Window"

    private final class Flag: @unchecked Sendable {
        private let lock = NSLock()
        private var value = false
        func get() -> Bool { lock.lock(); defer { lock.unlock() }; return value }
        func set(_ new: Bool) { lock.lock(); value = new; lock.unlock() }
    }

    private static let flag = Flag()
    private static var observers: [NSObjectProtocol] = []

    static var isOpen: Bool { flag.get() }

    static func set(_ open: Bool) { flag.set(open) }

    /// The same rule the app uses to decide between a Dock app and a menu bar
    /// only app: visible, titled, not a panel. A minimised window is not
    /// visible, and menus, popovers and alerts are not titled windows.
    static func counts(isVisible: Bool, isTitled: Bool, isPanel: Bool) -> Bool {
        isVisible && isTitled && !isPanel
    }

    @MainActor
    static func refresh() {
        set(NSApp.windows.contains { win in
            counts(isVisible: win.isVisible,
                   isTitled: win.styleMask.contains(.titled),
                   isPanel: win is NSPanel)
        })
    }

    /// Re-evaluates on every window change. Deferred one turn of the run loop
    /// so a closing window has already left the visible set.
    @MainActor
    static func startObserving() {
        guard observers.isEmpty else { return }
        let names: [Notification.Name] = [
            NSWindow.didBecomeKeyNotification,
            NSWindow.didBecomeMainNotification,
            NSWindow.willCloseNotification,
            // orderOut (the first-run dialog) hides a window without closing
            // it; the occlusion change is the notification that follows.
            NSWindow.didChangeOcclusionStateNotification,
            NSWindow.didResignKeyNotification,
            NSWindow.didMiniaturizeNotification,
            NSWindow.didDeminiaturizeNotification,
            NSApplication.didHideNotification,
            NSApplication.didUnhideNotification,
        ]
        observers = names.map { name in
            NotificationCenter.default.addObserver(forName: name, object: nil, queue: .main) { _ in
                DispatchQueue.main.async { MainActor.assumeIsolated { refresh() } }
            }
        }
        refresh()
    }
}
