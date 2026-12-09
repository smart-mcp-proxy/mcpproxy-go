import XCTest
@testable import MCPProxy

/// A server that asks for its own sign-in names the page in
/// `health.sign_in_url`; the core opens it only when `POST /login` sends it
/// back. OAuth servers keep posting no body.
@MainActor
final class URLSignInTests: XCTestCase {
    override func setUp() {
        super.setUp()
        HomeReviewActionStubURLProtocol.reset()
    }

    private func server(health: String) throws -> ServerStatus {
        let json = """
        {"id": "docs", "name": "docs", "protocol": "stdio", "enabled": true, "connected": true,
         "quarantined": false, "tool_count": 0, "health": \(health)}
        """
        return try JSONDecoder().decode(ServerStatus.self, from: Data(json.utf8))
    }

    func testDecodesSignInURL() throws {
        let s = try server(health: #"{"level": "degraded", "admin_state": "enabled", "summary": "Sign-in required", "action": "login", "sign_in_url": "https://auth.example.com/start"}"#)
        XCTAssertEqual(s.health?.signInURL, "https://auth.example.com/start")
    }

    func testWordingMatchesTheWebUI() {
        XCTAssertEqual(URLSignIn.title(serverName: "docs"), "Sign in to docs")
        XCTAssertEqual(URLSignIn.body(serverName: "docs", detail: nil),
                       "docs needs you to sign in before mcpproxy can connect and discover its tools.")
        XCTAssertEqual(URLSignIn.body(serverName: "docs", detail: "Connect your account."), "Connect your account.")
        XCTAssertEqual(URLSignIn.destination(of: "https://auth.example.com:8443/start?x=1"), "Log in opens a page on auth.example.com:8443:")
        XCTAssertEqual(URLSignIn.destination(of: "not a url"), "Log in opens this page:")
        XCTAssertEqual(URLSignIn.host(of: "http://[::1]:8080/cb"), "[::1]:8080")
        XCTAssertEqual(URLSignIn.host(of: "https://example.com/x"), "example.com")
    }

    /// The bold host is the ASCII the URL spells: Punycode stays Punycode, and
    /// a host Foundation could decode into a look-alike shows no host at all.
    func testHostStaysASCII() {
        XCTAssertEqual(URLSignIn.host(of: "https://xn--gthub-n4a.com/login"), "xn--gthub-n4a.com")
        XCTAssertNil(URLSignIn.host(of: "https://%D0%B0pple.com/"))
        XCTAssertNil(URLSignIn.host(of: "https://g\u{0456}thub.com/"))
        XCTAssertNil(URLSignIn.host(of: "https://github.com@evil.example/"))
        XCTAssertEqual(URLSignIn.destination(of: "https://%D0%B0pple.com/"), "Log in opens this page:")
    }

    func testLoginSendsTheConfirmedURLBack() async throws {
        let client = HomeReviewActionStubURLProtocol.makeClient()
        try await client.loginServer("docs", signInURL: "https://auth.example.com/start")

        let request = try XCTUnwrap(HomeReviewActionStubURLProtocol.requests.first)
        XCTAssertTrue(request.url.hasSuffix("/api/v1/servers/docs/login"))
        let body = try XCTUnwrap(HomeReviewActionStubURLProtocol.requestBodies.first ?? nil)
        let json = try XCTUnwrap(try JSONSerialization.jsonObject(with: body) as? [String: Any])
        XCTAssertEqual(json["sign_in_url"] as? String, "https://auth.example.com/start")
    }

    /// OAuth behaves exactly as before: no prompt, no body.
    func testOAuthServerLogsInWithoutPromptOrBody() async throws {
        let client = HomeReviewActionStubURLProtocol.makeClient()
        let oauth = try server(health: #"{"level": "degraded", "admin_state": "enabled", "summary": "Sign-in required", "action": "login"}"#)

        let started = try await URLSignIn.login(oauth, client: client)

        XCTAssertTrue(started)
        XCTAssertEqual(HomeReviewActionStubURLProtocol.requests.count, 1)
        XCTAssertNil(HomeReviewActionStubURLProtocol.requestBodies.first ?? nil)
    }

    /// A server the app's list does not hold yet signs in as OAuth would.
    func testLoginByUnknownIDPostsNoBody() async throws {
        let client = HomeReviewActionStubURLProtocol.makeClient()
        let started = try await URLSignIn.login(id: "docs", in: [], client: client)

        XCTAssertTrue(started)
        XCTAssertTrue(try XCTUnwrap(HomeReviewActionStubURLProtocol.requests.first).url.hasSuffix("/api/v1/servers/docs/login"))
        XCTAssertNil(HomeReviewActionStubURLProtocol.requestBodies.first ?? nil)
    }
}
