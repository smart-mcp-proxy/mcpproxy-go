// URLSignIn.swift
// MCPProxy
//
// A server that asks for its own sign-in (MCP URL elicitation) names the page
// in `health.sign_in_url`. The core opens it only when the login sends it back,
// so every Sign in shows the host and the full URL first and asks. The wording
// is the Web UI's SignInPanel.

import AppKit

enum URLSignIn {
    /// The page's host as the URL spells it (with its port; an IPv6 host in
    /// brackets, as the Web UI shows it), or nil when the URL has none. Read
    /// from the raw string, not Foundation, which may decode a percent-encoded
    /// or Punycode host into Unicode look-alikes; anything but printable ASCII
    /// (the core accepts nothing else) shows no host.
    static func host(of url: String) -> String? {
        guard let start = url.range(of: "://") else { return nil }
        let authority = url[start.upperBound...].prefix { !"/?#".contains($0) }
        guard !authority.isEmpty, !authority.contains("@"), !authority.contains("%"),
              authority.unicodeScalars.allSatisfy({ $0.value > 0x20 && $0.value < 0x7F }) else { return nil }
        return authority.lowercased()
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

    /// `login` for a caller that has only the id: the server comes from
    /// `servers` (the app's current list); one that is not there yet signs in
    /// as OAuth would.
    @MainActor
    @discardableResult
    static func login(id: String, in servers: [ServerStatus], client: APIClient) async throws -> Bool {
        guard let server = servers.first(where: { $0.id == id }) else {
            try await client.loginServer(id)
            return true
        }
        return try await login(server, client: client)
    }

    /// `login` for a surface with no error display of its own: a refusal (a
    /// 409 when the server moved on to its next page) is said out loud, with
    /// the menu bar's wording, instead of the click doing nothing.
    @MainActor
    static func loginShowingFailure(_ server: ServerStatus, client: APIClient) async {
        do {
            try await login(server, client: client)
        } catch {
            presentFailure(server: server.name, error: error)
        }
    }

    @MainActor
    static func presentFailure(server: String, error: Error) {
        let alert = NSAlert()
        alert.messageText = TrayServerActionFailure.title(action: .login, server: server)
        alert.informativeText = TrayServerActionFailure.message(action: .login, server: server, error: error)
        alert.alertStyle = .warning
        NSApp.activate(ignoringOtherApps: true)
        alert.runModal()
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

    /// `destination(of:)` with the host in bold, then the full URL in
    /// monospace, selectable so it can be copied and checked.
    private static func urlLabel(_ url: String) -> NSTextField {
        let size = NSFont.smallSystemFontSize
        let lead = destination(of: url)
        let text = NSMutableAttributedString(string: lead + "\n", attributes: [.font: NSFont.systemFont(ofSize: size)])
        if let host = host(of: url) {
            let range = (lead as NSString).range(of: host, options: .backwards)
            if range.location != NSNotFound {
                text.addAttribute(.font, value: NSFont.boldSystemFont(ofSize: size), range: range)
            }
        }
        text.append(NSAttributedString(string: url, attributes: [.font: NSFont.monospacedSystemFont(ofSize: size, weight: .regular)]))

        let label = NSTextField(wrappingLabelWithString: "")
        label.attributedStringValue = text
        label.lineBreakMode = .byCharWrapping
        label.isSelectable = true
        label.allowsEditingTextAttributes = true // keeps bold and monospace once clicked
        label.preferredMaxLayoutWidth = 300
        label.setAccessibilityIdentifier("url-sign-in-page")
        label.frame.size = label.fittingSize
        return label
    }
}
