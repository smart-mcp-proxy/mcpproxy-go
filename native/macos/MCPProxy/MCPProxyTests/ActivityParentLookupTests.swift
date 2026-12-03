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

    private func page(_ rows: [ActivityEntry], total: Int) -> ActivityListResponse {
        ActivityListResponse(activities: rows, total: total, limit: 2, offset: 0)
    }

    private func colliders(_ prefix: String, _ id: String) -> [ActivityEntry] {
        [entry("\(prefix)-1", type: "internal_tool_call", tool: "code_execution",
               requestId: "req-\(prefix)-1", transportRequestId: id),
         entry("\(prefix)-2", type: "internal_tool_call", tool: "code_execution",
               requestId: "req-\(prefix)-2", transportRequestId: id)]
    }

    @MainActor
    func testPagesPastCollidersToTheParent() async {
        let id = "req-parent"
        let pages = [0: page(colliders("a", id), total: 3),
                     2: page([entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: id)], total: 3)]
        let found = await ActivityParentLookup.pageForParent(of: id, pageSize: 2,
            fetchPage: { offset, _ in pages[offset] }, stale: { false })
        XCTAssertEqual(found?.id, "parent")
    }

    /// The row tap replaces the lookup token even when the same child is
    /// clicked again (selection unchanged): a page arriving after that must
    /// not hand back the parent. The same holds for closing and reopening the
    /// detail panel, which also replaces the token.
    @MainActor
    func testSelectingTheSameChildAgainMidLookupDropsTheResult() async {
        let id = "req-parent"
        var token = UUID()
        let lookupToken = token
        let pages = [0: page(colliders("a", id), total: 3),
                     2: page([entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: id)], total: 3)]
        let found = await ActivityParentLookup.pageForParent(of: id, pageSize: 2,
            fetchPage: { offset, _ in
                // Page two is in flight when the user clicks the same child
                // (or dismisses and reopens the panel).
                if offset == 2 { token = UUID() }
                return pages[offset]
            }, stale: { token != lookupToken })
        XCTAssertNil(found)
    }

    func testPinnedSkipsARecordALiveRefreshAlreadyListed() {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let other = entry("other", type: "tool_call", tool: "get_issue", requestId: "req-other")
        XCTAssertEqual(ActivityParentLookup.pinned(parent, into: [other]).map(\.id), ["parent", "other"])
        XCTAssertEqual(ActivityParentLookup.pinned(parent, into: [other, parent]).map(\.id), ["other", "parent"])
    }

    func testReloadKeepsTheSelectedOffPageParentOnly() {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let newest = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        XCTAssertEqual(ActivityParentLookup.keepingPinned(parent, selected: "parent", in: newest).map(\.id), ["parent", "n1"])
        XCTAssertEqual(ActivityParentLookup.keepingPinned(parent, selected: "n1", in: newest).map(\.id), ["n1"])
        XCTAssertEqual(ActivityParentLookup.keepingPinned(nil, selected: "parent", in: newest).map(\.id), ["n1"])
        XCTAssertEqual(ActivityParentLookup.keepingPinned(parent, selected: "parent", in: newest + [parent]).map(\.id), ["n1", "parent"])
    }
}
