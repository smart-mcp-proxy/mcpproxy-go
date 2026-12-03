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

    @MainActor
    func testReloadRePinsTheSelectedParentFromAFreshRead() async {
        let cached = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let fresh = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent-fresh")
        let newest = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        var reads: [String] = []
        let fetch: (String) async -> ActivityParentLookup.PinnedRead = { id in reads.append(id); return .found(fresh) }

        // Selected and off-page: the fresh copy replaces the cached one.
        var out = await ActivityParentLookup.refreshPinned(cached, selected: { "parent" }, in: newest, fetch: fetch)
        XCTAssertEqual(out.list.map(\.id), ["parent", "n1"])
        XCTAssertEqual(out.list.first?.requestId, "req-parent-fresh")
        XCTAssertEqual(out.pin?.requestId, "req-parent-fresh")
        XCTAssertEqual(reads, ["parent"])

        // Another row selected, or no pin: nothing is read or re-pinned.
        out = await ActivityParentLookup.refreshPinned(cached, selected: { "n1" }, in: newest, fetch: fetch)
        XCTAssertEqual(out.list.map(\.id), ["n1"])
        XCTAssertNil(out.pin)
        out = await ActivityParentLookup.refreshPinned(nil, selected: { "parent" }, in: newest, fetch: fetch)
        XCTAssertEqual(out.list.map(\.id), ["n1"])
        XCTAssertEqual(reads, ["parent"])

        // The reload lists it itself: the listed copy stands (no duplicate,
        // no read) and stays the pin.
        out = await ActivityParentLookup.refreshPinned(cached, selected: { "parent" }, in: newest + [fresh], fetch: fetch)
        XCTAssertEqual(out.list.map(\.id), ["n1", "parent"])
        XCTAssertEqual(out.pin?.requestId, "req-parent-fresh")
        XCTAssertEqual(reads, ["parent"])
    }

    /// A reload that lists the parent and a later one that does not: the
    /// parent stays pinned and its detail open throughout.
    @MainActor
    func testConsecutiveReloadsListingThenOmittingKeepThePin() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let n1 = entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")
        let fetch: (String) async -> ActivityParentLookup.PinnedRead = { _ in .found(parent) }
        let first = await ActivityParentLookup.refreshPinned(parent, selected: { "parent" }, in: [n1, parent], fetch: fetch)
        XCTAssertNotNil(first.pin)
        let second = await ActivityParentLookup.refreshPinned(first.pin, selected: { "parent" }, in: [n1], fetch: fetch)
        XCTAssertEqual(second.list.map(\.id), ["parent", "n1"])
        XCTAssertEqual(second.pin?.id, "parent")
    }

    @MainActor
    func testReloadDropsAPinnedParentTheAPINoLongerServes() async {
        let cached = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let newest = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        let out = await ActivityParentLookup.refreshPinned(cached, selected: { "parent" }, in: newest, fetch: { _ in .gone })
        XCTAssertEqual(out.list.map(\.id), ["n1"])
        XCTAssertNil(out.pin)
    }

    /// The panel closed (or another row chosen) while the fresh read was
    /// pending: the parent is not put back.
    @MainActor
    func testSelectionChangedDuringTheReadDropsThePin() async {
        let cached = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let newest = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        var selection: String? = "parent"
        let out = await ActivityParentLookup.refreshPinned(cached, selected: { selection }, in: newest, fetch: { _ in
            selection = nil
            return .found(cached)
        })
        XCTAssertEqual(out.list.map(\.id), ["n1"])
        XCTAssertNil(out.pin)
    }

    /// A detail read that fails once (network, 5xx) keeps the pin without
    /// showing the old copy; the next reload reads it again and re-pins it.
    @MainActor
    func testTransientReadFailureKeepsThePinForTheNextReload() async {
        let cached = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let fresh = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent-fresh")
        let newest = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        let failing = await ActivityParentLookup.refreshPinned(cached, selected: { "parent" }, in: newest, fetch: { _ in .failed })
        XCTAssertEqual(failing.list.map(\.id), ["n1"])
        XCTAssertEqual(failing.pin?.id, "parent")
        let recovered = await ActivityParentLookup.refreshPinned(failing.pin, selected: { "parent" }, in: newest, fetch: { _ in .found(fresh) })
        XCTAssertEqual(recovered.list.map(\.id), ["parent", "n1"])
        XCTAssertEqual(recovered.pin?.requestId, "req-parent-fresh")
    }

    func testReadFailureClassification() {
        if case .gone = ActivityParentLookup.pinnedReadFailure(APIClientError.httpError(statusCode: 404, message: "")) {} else { XCTFail("404 is gone") }
        if case .failed = ActivityParentLookup.pinnedReadFailure(APIClientError.httpError(statusCode: 503, message: "")) {} else { XCTFail("503 may pass") }
        if case .failed = ActivityParentLookup.pinnedReadFailure(URLError(.timedOut)) {} else { XCTFail("a network error may pass") }
        if case .gone = ActivityParentLookup.pinnedReadFailure(APIClientError.httpError(statusCode: 403, message: "")) {} else { XCTFail("403 is gone") }
        for status in [408, 429] {
            if case .failed = ActivityParentLookup.pinnedReadFailure(APIClientError.httpError(statusCode: status, message: "")) {} else { XCTFail("\(status) may pass") }
        }
    }

    /// A rate-limited (429) detail read keeps the pin; the next reload's read
    /// re-pins the parent.
    @MainActor
    func testRateLimitedReadKeepsThePinForTheNextReload() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let page = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        let first = await ActivityParentLookup.refreshPinned(
            parent, selected: { "parent" }, in: page,
            fetch: { _ in ActivityParentLookup.pinnedReadFailure(APIClientError.httpError(statusCode: 429, message: "")) })
        XCTAssertEqual(first.pin?.id, "parent")
        let second = await ActivityParentLookup.refreshPinned(first.pin, selected: { "parent" }, in: page, fetch: { _ in .found(parent) })
        XCTAssertEqual(second.list.map(\.id), ["parent", "n1"])
    }

    /// A 2xx detail body that does not decode to a record (malformed, or no
    /// data.activity) is a read that may pass: the pin stays and the next
    /// reload, whose body decodes, re-pins the parent.
    @MainActor
    func testUndecodableOrWrongRecordDetailBodyKeepsThePinUntilARecoveredRead() async {
        let decoder = JSONDecoder()
        let cached = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let newest = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        let bodies: [Data] = [
            Data("not json".utf8),
            Data(#"{"success":true,"data":{}}"#.utf8),
            // A decodable answer for another record.
            Data(#"{"success":true,"data":{"activity":{"id":"other","type":"tool_call","status":"success","timestamp":"2026-12-03T10:00:00Z","tool_name":"get_issue","request_id":"req-other"}}}"#.utf8),
            Data(#"{"success":true,"data":{"activity":{"id":"parent","type":"internal_tool_call","status":"success","timestamp":"2026-12-03T10:00:00Z","tool_name":"code_execution","request_id":"req-parent-fresh"}}}"#.utf8),
        ]
        var pin: ActivityEntry? = cached
        var outs: [(list: [ActivityEntry], pin: ActivityEntry?)] = []
        for body in bodies {
            let out = await ActivityParentLookup.refreshPinned(pin, selected: { "parent" }, in: newest, fetch: { _ in
                ActivityParentLookup.pinnedRead(from: body, decoder: decoder)
            })
            outs.append(out)
            pin = out.pin
        }
        XCTAssertEqual(outs[0].list.map(\.id), ["n1"])
        XCTAssertEqual(outs[0].pin?.id, "parent")
        XCTAssertEqual(outs[1].list.map(\.id), ["n1"])
        XCTAssertEqual(outs[1].pin?.id, "parent")
        XCTAssertEqual(outs[2].list.map(\.id), ["n1"])
        XCTAssertEqual(outs[2].pin?.id, "parent")
        XCTAssertEqual(outs[3].list.map(\.id), ["parent", "n1"])
        XCTAssertEqual(outs[3].pin?.requestId, "req-parent-fresh")
    }

    /// A live reload's read was suspended with no pin; meanwhile a parent
    /// jump pinned and selected an off-page parent. The reload publishes the
    /// new pin, not its own empty one.
    @MainActor
    func testReloadFinishingAfterAJumpKeepsTheJumpsPin() {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let page = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        // The reload started with no pin and refreshed to none.
        let refreshed: (list: [ActivityEntry], pin: ActivityEntry?) = (page, nil)
        let out = ActivityParentLookup.reconcile(refreshed, pinAtStart: nil, current: parent, selected: "parent", page: page)
        XCTAssertEqual(out.list.map(\.id), ["parent", "n1"])
        XCTAssertEqual(out.pin?.id, "parent")

        // Pin unchanged during the read: the reload's own result stands.
        let same = ActivityParentLookup.reconcile((page, nil), pinAtStart: "parent", current: parent, selected: "parent", page: page)
        XCTAssertEqual(same.list.map(\.id), ["n1"])
        XCTAssertNil(same.pin)

        // Cleared during the read (scope change): it stays cleared.
        let cleared = ActivityParentLookup.reconcile(([parent] + page, parent), pinAtStart: "parent", current: nil, selected: nil, page: page)
        XCTAssertEqual(cleared.list.map(\.id), ["n1"])
        XCTAssertNil(cleared.pin)
    }

    /// A reload's list request fails after a parent jump pinned and selected
    /// an off-page parent: the fallback list keeps that parent; a pin from
    /// before the reload is not re-pinned on failure.
    @MainActor
    func testFailedReloadAfterAJumpKeepsTheJumpsParentListed() {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let cache = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        let afterJump = ActivityParentLookup.reconcile((cache, nil), pinAtStart: nil, current: parent, selected: "parent", page: cache)
        XCTAssertEqual(afterJump.list.map(\.id), ["parent", "n1"])
        let unchanged = ActivityParentLookup.reconcile((cache, nil), pinAtStart: "parent", current: parent, selected: "parent", page: cache)
        XCTAssertEqual(unchanged.list.map(\.id), ["n1"])
    }

    /// A jump pinned a parent while the list request was pending; the
    /// reload's own detail read then found it gone (404). Publishing compares
    /// against the pin the read refreshed, so the parent is not put back.
    @MainActor
    func testParentDroppedByTheReloadsReadIsNotRestored() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let page = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        let refreshed = await ActivityParentLookup.refreshPinned(parent, selected: { "parent" }, in: page, fetch: { _ in .gone })
        XCTAssertNil(refreshed.pin)
        // Snapshot taken just before the read: the pin is that parent.
        let out = ActivityParentLookup.reconcile(refreshed, pinAtStart: "parent", current: parent, selected: "parent", page: page)
        XCTAssertEqual(out.list.map(\.id), ["n1"])
        XCTAssertNil(out.pin)
    }

    /// The reload path itself: no pin when the list request started, a jump
    /// pinned the parent while it was in flight, and the reload's detail read
    /// answers 404. publishReload takes its snapshot right before that read,
    /// so the parent is dropped, not restored from the list-start state.
    @MainActor
    func testPublishReloadDropsAParentPinnedDuringTheListRequestOn404() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let page = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        var pin: ActivityEntry? = nil
        // The list request is suspended; the jump finishes meanwhile.
        pin = parent
        let out = await ActivityParentLookup.publishReload(
            page: page, current: { pin }, selected: { "parent" },
            fetch: { _ in .gone }, superseded: { false })
        XCTAssertEqual(out?.list.map(\.id), ["n1"])
        XCTAssertNil(out?.pin)
        XCTAssertEqual(out?.gone, "parent")
    }

    /// After a 404 dropped the pin and cleared the selection, a reload whose
    /// list request fails falls back to the cache that still holds the parent:
    /// with nothing selected and nothing pinned, its detail is not reopened.
    @MainActor
    func testFailedReloadAfterA404DoesNotReopenTheCachedParent() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let page = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        var pin: ActivityEntry? = parent
        var selection: String? = "parent"
        let out = await ActivityParentLookup.publishReload(
            page: page, current: { pin }, selected: { selection },
            fetch: { _ in .gone }, superseded: { false })
        pin = out?.pin
        if let gone = out?.gone, selection == gone { selection = nil }
        XCTAssertNil(selection)
        var gone: Set<String> = []
        if let id = out?.gone { gone.insert(id) }
        let cache = ActivityParentLookup.excludingGone([parent] + page, gone)
        let fallback = ActivityParentLookup.reconcile((cache, nil), pinAtStart: nil, current: pin,
                                                      selected: selection, page: cache)
        XCTAssertNil(fallback.pin)
        XCTAssertNil(selection)
        // The fallback list does not show the parent the API reported gone.
        XCTAssertEqual(fallback.list.map(\.id), ["n1"])
    }

    func testExcludingGoneFiltersOnlyGoneIDs() {
        let rows = [entry("a", type: "tool_call", tool: "t", requestId: "r-a"),
                    entry("b", type: "tool_call", tool: "t", requestId: "r-b")]
        XCTAssertEqual(ActivityParentLookup.excludingGone(rows, ["a"]).map(\.id), ["b"])
        XCTAssertEqual(ActivityParentLookup.excludingGone(rows, []).map(\.id), ["a", "b"])
    }

    /// A transient failure or a selection change is not "gone".
    @MainActor
    func testPublishReloadNamesGoneOnlyForADefinitiveRead() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let failed = await ActivityParentLookup.publishReload(
            page: [], current: { parent }, selected: { "parent" }, fetch: { _ in .failed }, superseded: { false })
        XCTAssertNil(failed?.gone)
        var selection = "parent"
        let moved = await ActivityParentLookup.publishReload(
            page: [], current: { parent }, selected: { selection },
            fetch: { _ in selection = "other"; return .failed }, superseded: { false })
        XCTAssertNil(moved?.gone)
    }

    /// The user dismisses the detail while the pinned parent's read is
    /// pending, and the read answers 404: the parent is still named gone, so
    /// a later cached fallback leaves it out.
    @MainActor
    func testGoneReadIsKeptWhenTheSelectionChangedDuringTheRead() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let page = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        var selection: String? = "parent"
        let out = await ActivityParentLookup.publishReload(
            page: page, current: { parent }, selected: { selection },
            fetch: { _ in selection = nil; return .gone }, superseded: { false })
        XCTAssertEqual(out?.gone, "parent")
        XCTAssertNil(out?.pin)
        let cache = ActivityParentLookup.excludingGone([parent] + page, [out?.gone].compactMap { $0 }.reduce(into: Set<String>()) { $0.insert($1) })
        XCTAssertEqual(cache.map(\.id), ["n1"])
    }

    /// A jump that pins another parent while the reload's detail read is
    /// suspended wins over what the read found.
    @MainActor
    func testPublishReloadKeepsAPinChangedDuringTheDetailRead() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let other = entry("other", type: "internal_tool_call", tool: "code_execution", requestId: "req-other")
        let page = [entry("n1", type: "tool_call", tool: "get_issue", requestId: "req-n1")]
        var pin: ActivityEntry? = parent
        var selection = "parent"
        let out = await ActivityParentLookup.publishReload(
            page: page, current: { pin }, selected: { selection },
            fetch: { _ in
                pin = other
                selection = "other"
                return .gone
            }, superseded: { false })
        XCTAssertEqual(out?.pin?.id, "other")
        XCTAssertEqual(out?.list.map(\.id), ["other", "n1"])
    }

    /// A superseded reload publishes nothing.
    @MainActor
    func testPublishReloadSupersededPublishesNothing() async {
        let parent = entry("parent", type: "internal_tool_call", tool: "code_execution", requestId: "req-parent")
        let out = await ActivityParentLookup.publishReload(
            page: [], current: { parent }, selected: { "parent" },
            fetch: { _ in .gone }, superseded: { true })
        XCTAssertNil(out)
    }
}
