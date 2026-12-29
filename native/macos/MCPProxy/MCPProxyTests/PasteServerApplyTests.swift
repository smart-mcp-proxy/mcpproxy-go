// PasteServerApplyTests.swift
// MCPProxyTests
//
// What the Paste tab sends on Add (#2425): a field the user left blank keeps
// the value the core parses from the pasted text. Each test goes from the
// preview JSON to the recorded requests, the same path as the tab itself.
// Mirrors the Web UI's `add-server-paste.spec.ts`.

import XCTest
@testable import MCPProxy

final class PasteServerApplyTests: XCTestCase {

    override func setUp() {
        super.setUp()
        ConnectStubURLProtocol.reset()
    }

    override func tearDown() {
        ConnectStubURLProtocol.reset()
        super.tearDown()
    }

    private let rawContent = "MODE=ro GITHUB_TOKEN=abc npx demo-mcp"

    private func field(_ name: String, present: Bool = true, secret: Bool = false, placeholder: Bool = false) -> String {
        """
        {"name":"\(name)","value_present":\(present),"secret_like":\(secret),"empty_or_placeholder":\(placeholder)}
        """
    }

    /// Previews, lets `edit` stand in for the user, adds, and returns the
    /// requests Add made. The stub replays one body, so it also carries the
    /// (empty) `refs` list the keyring name check reads.
    @MainActor
    private func add(
        env: [String] = [],
        headers: [String] = [],
        edit: (inout [SecretFieldInput]) -> Void = { _ in }
    ) async throws -> [ConnectStubURLProtocol.Recorded] {
        ConnectStubURLProtocol.responseBody = ConnectStubURLProtocol.envelope("""
        {"format":"command","refs":[],"imported":[{"name":"demo","protocol":"stdio",
         "env":[\(env.joined(separator: ","))],"headers":[\(headers.joined(separator: ","))]}]}
        """)
        let client = ConnectStubURLProtocol.makeClient()
        let preview = try await client.previewImportContent(rawContent)
        var fields = PasteServerView.buildFields(from: try XCTUnwrap(preview.imported.first))
        edit(&fields)
        ConnectStubURLProtocol.recorded = []
        try await PasteServerView.add(client: client, rawContent: rawContent, serverName: "demo", fields: fields)
        return ConnectStubURLProtocol.recorded
    }

    func testUntouchedValueFieldsAreNotSent() async throws {
        let requests = try await add(env: [field("MODE")], headers: [field("X-Region")])

        XCTAssertEqual(requests.count, 1)
        let body = try XCTUnwrap(requests.last).json
        XCTAssertEqual(body["content"] as? String, rawContent)
        XCTAssertNil(body["env_override"])
        XCTAssertNil(body["header_override"])
        XCTAssertNil(body["env_secrets"])
        XCTAssertNil(body["header_secrets"])
    }

    func testUntouchedSecretFieldsAskTheCoreToStoreThePastedValue() async throws {
        let requests = try await add(
            env: [field("GITHUB_TOKEN", secret: true)],
            headers: [field("Authorization", secret: true)]
        )

        // One request: no blank value goes to POST /secrets, which refuses it.
        XCTAssertEqual(requests.count, 1)
        let body = try XCTUnwrap(requests.last).json
        XCTAssertNil(body["env_override"])
        XCTAssertNil(body["header_override"])
        XCTAssertEqual(body["env_secrets"] as? [String], ["GITHUB_TOKEN"])
        XCTAssertEqual(body["header_secrets"] as? [String], ["Authorization"])
    }

    func testOnlyEditedFieldsAreSent() async throws {
        let requests = try await add(env: [field("MODE"), field("REGION"), field("API_KEY", secret: true)]) { fields in
            fields[0].value = "rw"
        }

        let body = try XCTUnwrap(requests.last).json
        XCTAssertEqual(body["env_override"] as? [String: String], ["MODE": "rw"])
        XCTAssertEqual(body["env_secrets"] as? [String], ["API_KEY"])
    }

    func testTypedSecretReplacesThePastedValue() async throws {
        let requests = try await add(env: [field("GITHUB_TOKEN", secret: true)]) { fields in
            fields[0].value = "typed"
        }

        let stored = try XCTUnwrap(requests.first { $0.url.hasSuffix("/api/v1/secrets") }).json
        XCTAssertEqual(stored["value"] as? String, "typed")
        let ref = try XCTUnwrap(stored["name"] as? String)
        let body = try XCTUnwrap(requests.last).json
        XCTAssertEqual(body["env_override"] as? [String: String], ["GITHUB_TOKEN": "${keyring:\(ref)}"])
        XCTAssertNil(body["env_secrets"])
    }

    func testSecretFieldSwitchedToValueKeepsThePastedValueAsPlainConfig() async throws {
        let requests = try await add(env: [field("GITHUB_TOKEN", secret: true)]) { fields in
            fields[0].mode = .value
        }

        XCTAssertEqual(requests.count, 1)
        let body = try XCTUnwrap(requests.last).json
        XCTAssertNil(body["env_override"])
        XCTAssertNil(body["env_secrets"])
    }

    /// A blank Secret field with nothing worth storing behind it still goes to
    /// POST /secrets, whose refusal tells the user to type the value.
    func testSecretFieldWithoutAUsablePastedValueStillHasToBeTyped() async throws {
        for pasted in [field("API_KEY", present: false, secret: true, placeholder: true),
                       field("API_KEY", present: true, secret: true, placeholder: true)] {
            let requests = try await add(env: [pasted])

            let stored = try XCTUnwrap(requests.first { $0.url.hasSuffix("/api/v1/secrets") }).json
            XCTAssertEqual(stored["value"] as? String, "")
            XCTAssertNil(try XCTUnwrap(requests.last).json["env_secrets"])
        }
    }

    /// In Value mode an untouched placeholder stays as pasted.
    func testUntouchedPlaceholderInValueModeIsNotSent() async throws {
        let requests = try await add(env: [field("MODE", placeholder: true)])

        XCTAssertNil(try XCTUnwrap(requests.last).json["env_override"])
    }

    func testBlankValueFieldWithNothingPastedIsNotSent() async throws {
        let requests = try await add(env: [field("MODE", present: false, placeholder: true)])

        XCTAssertNil(try XCTUnwrap(requests.last).json["env_override"])
    }

    func testRefusedBlankSecretStopsBeforeTheImport() async throws {
        let blank = SecretFieldInput(name: "API_KEY", value: "", mode: .secret, pasted: .placeholder)
        let requests = await requestsOfFailedAdd(fields: [blank], refusing: "/api/v1/secrets")

        XCTAssertEqual(requests, ["GET /api/v1/secrets/refs", "POST /api/v1/secrets"])
    }

    func testFailedImportDeletesTheSecretThisAddStored() async throws {
        let typed = SecretFieldInput(name: "API_KEY", value: "typed", mode: .secret, pasted: .value)
        let kept = SecretFieldInput(name: "GITHUB_TOKEN", value: "", mode: .secret, pasted: .value)
        let requests = await requestsOfFailedAdd(fields: [typed, kept], refusing: "/api/v1/servers/import/json")

        XCTAssertEqual(requests, [
            "GET /api/v1/secrets/refs", "POST /api/v1/secrets",
            "POST /api/v1/servers/import/json", "DELETE /api/v1/secrets/demo-env-api-key",
        ])
    }

    /// Adds against a core that answers 400 on one path, and returns every
    /// request as "METHOD path".
    @MainActor
    private func requestsOfFailedAdd(fields: [SecretFieldInput], refusing path: String) async -> [String] {
        ResolverStubURLProtocol.reset()
        defer { ResolverStubURLProtocol.reset() }
        ResolverStubURLProtocol.handler = { request in
            request.url?.path == path
                ? (400, Data(#"{"success":false,"error":"refused"}"#.utf8))
                : (200, Data(#"{"success":true,"data":{"refs":[]}}"#.utf8))
        }
        do {
            try await PasteServerView.add(
                client: ResolverStubURLProtocol.makeClient(), rawContent: rawContent, serverName: "demo", fields: fields)
            XCTFail("expected the add to fail")
        } catch {}
        return ResolverStubURLProtocol.requests.map { "\($0.httpMethod ?? "") \($0.url?.path ?? "")" }
    }
}
