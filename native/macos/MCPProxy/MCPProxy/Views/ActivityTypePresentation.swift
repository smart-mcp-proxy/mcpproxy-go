import SwiftUI

/// Label, icon and colour of an activity row's type, used by ActivityView.
///
/// Every value of the core's `storage.ValidActivityTypes` has an explicit case
/// in each function: the Go test `TestValidActivityTypesHaveASwiftLabel`
/// (internal/storage) reads this file and fails for a type added without one.
/// Labels follow the Web UI (frontend/src/utils/activity.ts) except the short
/// forms the app already used for the original types.
enum ActivityTypePresentation {
    static func label(_ type: String) -> String {
        switch type {
        case "tool_call": return "Tool Call"
        case "internal_tool_call": return "Internal Tool"
        case "tool_quarantine_change": return "Quarantine"
        case "quarantine_change": return "Quarantine Change"
        case "system_start": return "System Start"
        case "system_stop": return "System Stop"
        case "config_change": return "Config Change"
        case "policy_decision": return "Policy"
        case "server_change": return "Server Change"
        case "security_scan": return "Security Scan"
        case "credential_broker": return "Credential Broker"
        case "preflight": return "Preflight"
        case "prompt_get": return "Prompt Fetch"
        case "resource_read": return "Resource Read"
        case "profile_change": return "Profile Change"
        case "upstream_event": return "Upstream Event"
        // Spec 125: administrator-only skill rows.
        case "skill_quarantine_change": return "Skill Approval Change"
        case "instructions_change": return "Instructions Review Change"
        // Spec 149: administrator-only policy change rows.
        case "policy_change": return "Policy Change"
        case "skill_access": return "Skill Access"
        case "client_request": return "Client Request"
        // Spec 137: administrator-only tool title decisions.
        case "tool_title_approved": return "Tool Title Approved"
        case "tool_title_withheld": return "Tool Title Withheld"
        default: return type
        }
    }

    static func icon(_ type: String) -> String {
        switch type {
        case "tool_call": return "wrench.fill"
        case "internal_tool_call": return "gearshape.fill"
        case "tool_quarantine_change": return "shield.fill"
        case "quarantine_change": return "exclamationmark.shield.fill"
        case "system_start": return "play.circle.fill"
        case "system_stop": return "stop.circle.fill"
        case "config_change": return "slider.horizontal.3"
        case "policy_decision": return "hand.raised.fill"
        case "server_change": return "arrow.triangle.2.circlepath"
        case "security_scan": return "magnifyingglass"
        case "credential_broker": return "key.fill"
        case "preflight": return "airplane.departure"
        case "prompt_get": return "text.bubble.fill"
        case "resource_read": return "doc.text.fill"
        case "profile_change": return "person.text.rectangle.fill"
        case "upstream_event": return "powerplug.fill"
        case "skill_quarantine_change": return "books.vertical.fill"
        case "instructions_change": return "text.bubble.fill"
        case "policy_change": return "doc.badge.gearshape"
        case "skill_access": return "book.fill"
        case "client_request": return "person.fill.questionmark"
        case "tool_title_approved": return "textformat"
        case "tool_title_withheld": return "textformat"
        default: return "circle.fill"
        }
    }

    static func color(_ type: String) -> Color {
        switch type {
        case "tool_call": return .blue
        case "internal_tool_call": return .indigo
        case "tool_quarantine_change": return .orange
        case "quarantine_change": return .orange
        case "system_start": return .green
        case "system_stop": return .red
        case "config_change": return .purple
        case "policy_decision": return .orange
        case "server_change": return .teal
        case "security_scan": return .cyan
        case "credential_broker": return .yellow
        case "preflight": return .mint
        case "prompt_get": return .blue
        case "resource_read": return .blue
        case "profile_change": return .purple
        case "upstream_event": return .teal
        case "skill_quarantine_change": return .orange
        case "instructions_change": return .orange
        case "policy_change": return .purple
        case "skill_access": return .brown
        case "client_request": return .indigo
        case "tool_title_approved": return .green
        case "tool_title_withheld": return .orange
        default: return .gray
        }
    }
}
