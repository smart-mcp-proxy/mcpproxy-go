import XCTest
@testable import MCPProxy

/// Spec 146 PR-2: held upstream instructions are counted with the other
/// attention items and reviewed in the Web UI's Instructions tab (the app has
/// no instructions view), like held skills.
final class InstructionsReviewPresentationTests: XCTestCase {

    func testInstructionsReviewOpensTheWebUI() {
        XCTAssertTrue(ReviewQueuePresentation.opensInWebUI("instructions_review"))
        XCTAssertTrue(ReviewQueuePresentation.opensInWebUI("skill_review"))
        XCTAssertFalse(ReviewQueuePresentation.opensInWebUI("tool_review"), "a tool review opens the native sheet")
        XCTAssertFalse(ReviewQueuePresentation.opensInWebUI("server_review"))
    }

    func testInstructionsActivityTypeCarriesTheWebLabel() {
        XCTAssertEqual(ActivityTypePresentation.label("instructions_change"), "Instructions Review Change")
        XCTAssertTrue(ScopeFilter.knownTypes.contains("instructions_change"))
    }

    func testHomeSendsAnInstructionsReviewToTheWebUI() throws {
        let path = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("../MCPProxy/State/HomeAttentionAction.swift").standardized
        let source = try String(contentsOf: path, encoding: .utf8)
        XCTAssertTrue(source.contains("item.kind == \"instructions_review\""), "an instructions_review item must be told apart from a tool review")

        let home = try String(contentsOf: path.deletingLastPathComponent().appendingPathComponent("../Views/HomeView.swift").standardized, encoding: .utf8)
        XCTAssertTrue(home.contains("case \"instructions_review\":"), "Home needs an icon for instructions_review")

        let app = try String(contentsOf: path.deletingLastPathComponent().appendingPathComponent("../MCPProxyApp.swift").standardized, encoding: .utf8)
        XCTAssertTrue(app.contains("ReviewQueuePresentation.opensInWebUI(attentionItem.kind)"), "the tray menu opens an instructions_review item in the Web UI")
    }
}
