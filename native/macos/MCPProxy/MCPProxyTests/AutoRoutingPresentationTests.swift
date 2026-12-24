import XCTest
@testable import MCPProxy

/// Spec 104 FR-023. The wording mirrors frontend/tests/unit/auto-routing.spec.ts.
final class AutoRoutingPresentationTests: XCTestCase {

    private func present(_ json: String) throws -> AutoRoutingPresentation {
        let routing = try JSONDecoder().decode(RoutingInfo.self, from: Data("""
        {"routing_mode":"auto","description":"","endpoints":{"default":"/mcp","direct":"/mcp/all","code_execution":"/mcp/code","retrieve_tools":"/mcp/call"},"available_modes":["auto"],"auto_routing":\(json)}
        """.utf8))
        XCTAssertEqual(routing.servedModeLabel, "Auto")
        return AutoRoutingPresentation(routing.autoRouting)
    }

    func testADecisionShowsTheListTheFiguresAndTheReason() throws {
        let p = try present("""
        {"state":"decided","budget_tokens":12000,"other_scopes":2,"decision":{"rung":"direct_deferred","reason":"fitted","budget_tokens":12000,"scope":{"category":"unscoped"},
         "candidates":[{"rung":"direct_full","tokens":15210},{"rung":"direct_deferred","tokens":8214},{"rung":"retrieve_compact","tokens":2950}]}}
        """)
        XCTAssertEqual(p.menuTitle, "Routing: Auto — All tools, signatures (8,214 of 12,000 tokens)")
        XCTAssertEqual(p.reason, "Fits the budget. More complete lists are preferred.")
        XCTAssertEqual(p.candidates.map(\.figure), ["15,210 tokens", "8,214 tokens", "2,950 tokens"])
        XCTAssertEqual(p.candidates.map(\.chosen), [false, true, false])
        XCTAssertEqual(p.notes, ["2 other scopes have their own decisions."])
        XCTAssertFalse(p.isWarning)
        XCTAssertTrue(p.menuLines.contains("✓ All tools, signatures: 8,214 tokens"))
    }

    func testAFallbackHasNoMeasuredFigures() throws {
        let p = try present("""
        {"state":"catalog_pending","budget_tokens":12000,"decision":{"rung":"retrieve_compact","reason":"catalog_pending","budget_tokens":12000,
         "candidates":[{"rung":"retrieve_compact","tokens":null,"unavailable_reason":"catalog_pending"}]}}
        """)
        XCTAssertEqual(p.menuTitle, "Routing: Auto — Search first (budget 12,000 tokens)")
        XCTAssertEqual(p.reason, "Not measured: servers were still starting.")
        XCTAssertTrue(p.candidates.isEmpty)
    }

    func testStatesWithoutAnUnscopedDecisionAreNamed() throws {
        let none = try present(#"{"state":"no_session_evaluated","budget_tokens":9000}"#)
        XCTAssertEqual(none.menuTitle, "Routing: Auto — no decision yet")
        XCTAssertEqual(none.menuLines, ["No decision yet: no client has connected to /mcp since the start.", "budget 9,000 tokens"])

        let scoped = try present("""
        {"state":"no_unscoped_verdict","budget_tokens":9000,"overridden_by_environment":true,"decision":{"rung":"retrieve_compact","reason":"budget_below_all","budget_tokens":1000,"scope":{"category":"profile","profile":"work"}}}
        """)
        XCTAssertEqual(scoped.heading, "Only clients with a token or profile have connected. Latest, for profile work:")
        XCTAssertTrue(scoped.isWarning)
        let expired = try present("""
        {"state":"no_unscoped_verdict","budget_tokens":1,"decision":{"rung":"retrieve_compact","reason":"fitted","budget_tokens":1,"historical":true,"scope":{"category":"profile","profile":"work"}}}
        """)
        XCTAssertEqual(expired.heading, "Only clients with a token or profile have connected. Latest, now expired, for profile work:")
        XCTAssertEqual(scoped.notes, [
            "The budget is now 9,000 tokens, for new sessions.",
            "MCPPROXY_CONTEXT_BUDGET_TOKENS sets the budget; the saved setting has no effect.",
        ])
        XCTAssertEqual(try present(#"{"state":"no_retained_verdict","budget_tokens":1}"#).heading,
                       "The last decision has expired. It was:")
    }

    @MainActor
    func testALostConnectionDropsTheDecision() {
        let state = AppState()
        state.coreState = .connected
        state.autoRouting = AutoRoutingPresentation(nil)
        state.coreState = .idle
        XCTAssertNil(state.autoRouting)
    }
}
