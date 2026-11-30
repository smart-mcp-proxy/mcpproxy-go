import XCTest
@testable import MCPProxy

/// Skills over MCP (`enable_skills`) is a plain bool that is on by default,
/// like `enable_prompts`. The tray mirrors the Web UI switch in General, right
/// below "Expose MCP prompts to clients"; the config document always carries
/// the value, so the toggle needs no default of its own.
final class SettingsEnableSkillsFieldTests: XCTestCase {

    private func field(_ key: String) throws -> ConfigField {
        try XCTUnwrap(SettingsCatalog.allFields.first { $0.key == key },
                      "no settings field for \(key)")
    }

    func testSitsBelowThePromptsSwitchInGeneral() throws {
        let keys = SettingsCatalog.general.map(\.key)
        let prompts = try XCTUnwrap(keys.firstIndex(of: "enable_prompts"))
        XCTAssertEqual(keys.firstIndex(of: "enable_skills"), prompts + 1)
        let f = try field("enable_skills")
        XCTAssertEqual(f.label, "Skills over MCP")
        XCTAssertEqual(f.control, .toggle)
        XCTAssertEqual(f.docs, "/features/skills")
        XCTAssertFalse(f.restart, "enable_skills is hot-reloadable")
        XCTAssertNil(f.defaultValue, "a plain bool the core always serialises")
    }
}
