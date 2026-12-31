import XCTest
@testable import MCPProxy

/// Spec 108-l (SC-006, L8, T122): the macOS half of the cross-surface record-set
/// test. `internal/httpapi/testdata/sc006_activity_recordsets.json` holds, for one
/// seeded dataset, the query and the ids of every (profile, client, token,
/// status) combination (generated and checked against an independent reference
/// filter by `TestSC006ActivityRecordSets`). For each combination the native
/// filter opened from the combination's URL parameters must send exactly its
/// REST query, and the Activity list built from the server's answer must show
/// exactly its ids.
final class SC006RecordSetTests: XCTestCase {

    private struct RecordSet: Decodable {
        let urlQuery: String
        let restQuery: String
        let ids: [String]
        let callsViewType: String?
        enum CodingKeys: String, CodingKey {
            case urlQuery = "url_query", restQuery = "rest_query", ids
            case callsViewType = "calls_view_type"
        }
    }
    private struct Golden: Decodable { let recordsets: [RecordSet] }

    private func golden() throws -> Golden {
        // native/macos/MCPProxy/MCPProxyTests/<this file> → repo root.
        var url = URL(fileURLWithPath: #filePath)
        for _ in 0..<5 { url.deleteLastPathComponent() }
        let data = try Data(contentsOf: url.appendingPathComponent("internal/httpapi/testdata/sc006_activity_recordsets.json"))
        return try JSONDecoder().decode(Golden.self, from: data)
    }

    private static let scopeKeys = ["profile", "client", "token", "status"]

    /// "client=cursor&status=blocked" → ["client": "cursor", "status": "blocked"].
    private func parameters(_ query: String) -> [String: String] {
        var components = URLComponents()
        components.query = query
        var out: [String: String] = [:]
        for item in components.queryItems ?? [] { out[item.name] = item.value ?? "" }
        return out
    }

    /// The four SC-006 parameters of a request, as the canonical sorted query.
    private func canonical(_ request: ScopeRequest?) -> String {
        let pairs = (request?.query ?? [])
            .filter { Self.scopeKeys.contains($0.name) }
            .sorted { $0.name < $1.name }
        var components = URLComponents()
        components.queryItems = pairs
        // URLComponents leaves "-" alone, which is what the golden spells.
        return components.percentEncodedQuery ?? ""
    }

    /// A blocked record is what a profile refusal really persists: a
    /// `policy_decision`, not a `tool_call`.
    private func entries(_ ids: [String], status: String) throws -> [ActivityEntry] {
        let type = status == "blocked" ? "policy_decision" : "tool_call"
        let records: [[String: Any]] = ids.enumerated().map { index, id in
            ["id": id, "type": type, "source": "mcp", "server_name": "srv",
             "tool_name": "tool_\(id)", "status": status,
             "timestamp": String(format: "2026-10-01T09:%02d:00Z", 59 - index)]
        }
        let data = try JSONSerialization.data(withJSONObject: records)
        return try JSONDecoder().decode([ActivityEntry].self, from: data)
    }

    func testTheGoldenHasTheFullMatrix() throws {
        let sets = try golden().recordsets
        XCTAssertEqual(sets.count, 64)
        XCTAssertGreaterThanOrEqual(Set(sets.map { $0.ids.joined(separator: ",") }).count, 12)
    }

    func testEveryCombinationSendsItsQueryAndShowsItsIds() throws {
        let now = Date(timeIntervalSince1970: 1_790_000_000)
        let recordsets = try golden().recordsets
        var seen = Set<String>()
        let allIds = recordsets.flatMap(\.ids).filter { seen.insert($0).inserted }
        for set in recordsets {
            let filter = ScopeFilter(query: parameters(set.urlQuery))
            let request = filter.restRequest(for: .activity, scopeFiltersAvailable: true, now: now)
            XCTAssertEqual(request?.path, "/api/v1/activity", set.urlQuery)
            XCTAssertEqual(canonical(request), set.restQuery,
                           "macOS must send exactly the combination \(set.urlQuery.isEmpty ? "(no filter)" : set.urlQuery)")

            // The default Tool calls view also sends its type filter. It always
            // includes policy_decision, where a refusal is stored; attempts=true
            // keeps the allow verdicts out.
            let type = request?.query.first { $0.name == "type" }?.value
            XCTAssertEqual(type, set.callsViewType ?? "tool_call,internal_tool_call,policy_decision",
                           "the Tool calls view must send the golden's type set for \(set.urlQuery)")

            // The list the view builds from the server's answer: exactly the ids,
            // in the server's order, whatever the folding does to the rows.
            let status = parameters(set.restQuery)["status"] ?? "success"
            // The input is a SUPERSET (this combination's ids interleaved with the
            // ids of every other combination as decoys), so the assertion cannot
            // pass just because the input was built from the expected output.
            let decoys = allIds.filter { !set.ids.contains($0) }.map { "decoy-\($0)" }
            var mixed: [String] = []
            for (index, id) in set.ids.enumerated() { mixed.append(id); if index < decoys.count { mixed.append(decoys[index]) } }
            mixed.append(contentsOf: decoys.dropFirst(set.ids.count))
            let list = try entries(mixed, status: status)
            let folded = ActivityFolding.fold(list).flatMap { $0.members.map(\.id) }
            XCTAssertEqual(folded, mixed, "folding must neither drop nor reorder a record (\(set.urlQuery))")
            let shown = folded.filter { !$0.hasPrefix("decoy-") }
            XCTAssertEqual(shown, set.ids, "macOS must show exactly the ids of \(set.urlQuery)")
        }
    }

    /// A native filter that has not been told the core advertises `scope_filters`
    /// sends none of the three scope parameters (hidden until available), which
    /// would silently widen every combination: the golden catches that too.
    func testTheComparisonCanFail() throws {
        let sets = try golden().recordsets
        guard let set = sets.first(where: { $0.restQuery == "client=cursor&status=blocked" }) else {
            return XCTFail("the golden lacks client=cursor&status=blocked")
        }
        let filter = ScopeFilter(query: parameters(set.urlQuery))
        let hidden = filter.restRequest(for: .activity, scopeFiltersAvailable: false, now: Date())
        XCTAssertNotEqual(canonical(hidden), set.restQuery, "without scope_filters the client parameter is not sent")
        XCTAssertEqual(canonical(hidden), "status=blocked")
        let other = sets.first { $0.restQuery == "client=cursor" }
        XCTAssertNotEqual(other?.ids, set.ids, "the golden tells the two combinations apart")
    }
}
