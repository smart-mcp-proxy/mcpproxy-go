import XCTest
@testable import MCPProxy

/// A sub-call's "View parent" jump must land on the code_execution run, not on
/// a newer row that shares its id: a REST preflight storing the id as its own
/// request_id, or a REST run that sent it as its X-Request-Id.
final class ActivityParentLookupTests: XCTestCase {

    private func entry(_ id: String, type: String, tool: String, requestId: String,
                       transportRequestId: String? = nil) -> ActivityEntry {
        var json: [String: Any] = ["id": id, "type": type, "status": "success",
                                   "timestamp": "2026-12-03T10:00:00Z",
                                   "tool_name": tool, "request_id": requestId]
        if let transportRequestId { json["transport_request_id"] = transportRequestId }
        let data = try! JSONSerialization.data(withJSONObject: json)
        return try! JSONDecoder().decode(ActivityEntry.self, from: data)
    }

    func testNewerPreflightAndTransportCollidersAreSkipped() {
        let id = "req-parent"
        // Newest first, as the list returns them.
        let rows = [
            entry("preflight", type: "tool_call", tool: "preflight_probe", requestId: id),
            entry("other-run", type: "internal_tool_call", tool: "code_execution",
                  requestId: "req-other", transportRequestId: id),
            entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: id),
        ]
        XCTAssertEqual(rows.first(where: { ActivityParentLookup.isParent($0, of: id) })?.id, "parent")
    }

    func testNoParentWhenOnlyCollidersMatch() {
        let id = "req-parent"
        let rows = [
            entry("preflight", type: "tool_call", tool: "preflight_probe", requestId: id),
            entry("other-run", type: "internal_tool_call", tool: "code_execution",
                  requestId: "req-other", transportRequestId: id),
        ]
        XCTAssertNil(rows.first(where: { ActivityParentLookup.isParent($0, of: id) }))
    }
}
