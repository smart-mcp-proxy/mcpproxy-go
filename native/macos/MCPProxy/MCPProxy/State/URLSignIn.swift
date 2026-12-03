// URLSignIn.swift
// MCPProxy
//
// A server that asks for its own sign-in (MCP URL elicitation) names the page
// in `health.sign_in_url`. The core opens it only when the login sends it back,
// so every Sign in shows the host and the full URL first and asks. The wording
// is the Web UI's SignInPanel.

import AppKit

enum URLSignIn {
    /// The page's host (with its port), or nil when the URL has none.
    static func host(of url: String) -> String? {
        guard let parts = URLComponents(string: url), let host = parts.host, !host.isEmpty else { return nil }
        return parts.port.map { "\(host):\($0)" } ?? host
    }

    static func title(serverName: String) -> String {
        "Sign in to \(serverName)"
    }

    static func body(serverName: String, detail: String?) -> String {
        if let detail, !detail.isEmpty { return detail }
        return "\(serverName) needs you to sign in before mcpproxy can connect and discover its tools."
    }

    /// "Log in opens a page on <host>:" — or "this page" without a host.
    static func destination(of url: String) -> String {
        host(of: url).map { "Log in opens a page on \($0):" } ?? "Log in opens this page:"
    }

    static let quarantineNote = "This server is also quarantined. You can sign in now, but its tools stay blocked until you Approve the server."

    /// Signs the server in. OAuth goes straight through, as before; a server's
    /// own page is sent back only after the user agreed. False when cancelled.
    @MainActor
    @discardableResult
    static func login(_ server: ServerStatus, client: APIClient) async throws -> Bool {
        guard let url = server.health?.signInURL, !url.isEmpty else {
            try await client.loginServer(server.id)
            return true
        }
        guard confirm(server, url: url) else { return false }
        try await client.loginServer(server.id, signInURL: url)
        return true
    }

    @MainActor
    private static func confirm(_ server: ServerStatus, url: String) -> Bool {
        let alert = NSAlert()
        alert.messageText = title(serverName: server.name)
        var info = body(serverName: server.name, detail: server.health?.detail)
        if server.quarantined { info += "\n\n" + quarantineNote }
        alert.informativeText = info
        alert.alertStyle = .warning
        alert.accessoryView = urlLabel(url)
        alert.addButton(withTitle: "Log in")
        alert.addButton(withTitle: "Cancel")
        NSApp.activate(ignoringOtherApps: true)
        return alert.runModal() == .alertFirstButtonReturn
    }

    /// The host in bold, then the full URL in monospace, selectable so it can
    /// be copied and checked.
    private static func urlLabel(_ url: String) -> NSTextField {
        let size = NSFont.smallSystemFontSize
        let text = NSMutableAttributedString()
        if let host = host(of: url) {
            text.append(NSAttributedString(string: "Log in opens a page on ", attributes: [.font: NSFont.systemFont(ofSize: size)]))
            text.append(NSAttributedString(string: host, attributes: [.font: NSFont.boldSystemFont(ofSize: size)]))
            text.append(NSAttributedString(string: ":\n", attributes: [.font: NSFont.systemFont(ofSize: size)]))
        } else {
            text.append(NSAttributedString(string: destination(of: url) + "\n", attributes: [.font: NSFont.systemFont(ofSize: size)]))
        }
        text.append(NSAttributedString(string: url, attributes: [.font: NSFont.monospacedSystemFont(ofSize: size, weight: .regular)]))

        let label = NSTextField(wrappingLabelWithString: "")
        label.attributedStringValue = text
        label.lineBreakMode = .byCharWrapping
        label.isSelectable = true
        label.preferredMaxLayoutWidth = 300
        label.setAccessibilityIdentifier("url-sign-in-page")
        label.frame.size = label.fittingSize
        return label
    }
}
