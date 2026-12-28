// AutoRoutingPresentation.swift
// MCPProxy
//
// Spec 104 FR-023: what the tray menu and Clients > Endpoint & mode say about
// `routing_mode: "auto"`. Wording kept in step with frontend/src/utils/autoRouting.ts.

import Foundation

/// `auto_routing` of `GET /api/v1/routing`; absent unless the core serves auto.
struct AutoRoutingStatus: Codable, Equatable {
    struct Candidate: Codable, Equatable {
        let rung: String
        /// nil when it was not measured.
        let tokens: Int?
    }

    struct Scope: Codable, Equatable {
        let profile: String?
    }

    struct Decision: Codable, Equatable {
        let rung: String
        let reason: String
        let candidates: [Candidate]?
        let budgetTokens: Int
        let scope: Scope?
        /// Made for an authorization that has ended.
        let historical: Bool?

        enum CodingKeys: String, CodingKey {
            case rung, reason, candidates, scope, historical
            case budgetTokens = "budget_tokens"
        }
    }

    let state: String
    /// The budget in force now; a decision carries the one it was made with.
    let budgetTokens: Int
    let decision: Decision?
    let otherScopes: Int?
    let overriddenByEnvironment: Bool?

    enum CodingKeys: String, CodingKey {
        case state, decision
        case budgetTokens = "budget_tokens"
        case otherScopes = "other_scopes"
        case overriddenByEnvironment = "overridden_by_environment"
    }
}

struct AutoRoutingPresentation: Equatable {
    struct Row: Equatable {
        let label: String
        let figure: String
        let chosen: Bool
    }

    /// What the decision below is, or why there is none.
    let heading: String
    /// Label of the served list; empty without a decision.
    let served: String
    let figures: String
    let reason: String
    /// The reason is something the operator should act on.
    let isWarning: Bool
    let candidates: [Row]
    let notes: [String]

    /// The one line of the tray menu.
    var menuTitle: String {
        "Routing: Auto — " + (served.isEmpty ? "no decision yet" : "\(served) (\(figures))")
    }

    /// The lines of its submenu.
    var menuLines: [String] {
        [heading, served, figures, reason].filter { !$0.isEmpty }
            + candidates.map { "\($0.chosen ? "✓ " : "")\($0.label): \($0.figure)" }
            + notes
    }

    init(_ status: AutoRoutingStatus?) {
        guard let status else {
            heading = "No decision reported."
            served = ""; figures = ""; reason = ""; isWarning = false; candidates = []; notes = []
            return
        }
        let decision = status.decision
        heading = Self.heading(status)
        served = decision.map { Self.rungLabel($0.rung) } ?? ""
        reason = decision.map { Self.reasons[$0.reason] ?? $0.reason } ?? ""
        isWarning = ["budget_below_all", "tokenizer_unavailable", "measurement_error"].contains(decision?.reason ?? "")

        var notes: [String] = []
        if let decision {
            let budget = Self.count(decision.budgetTokens)
            let measured = decision.candidates?.first { $0.rung == decision.rung }?.tokens
            figures = measured.map { "\(Self.count($0)) of \(budget) tokens" } ?? "budget \(budget) tokens"
            candidates = Self.fallbacks.contains(decision.reason) ? [] : (decision.candidates ?? []).map {
                Row(label: Self.rungLabel($0.rung),
                    figure: $0.tokens.map { "\(Self.count($0)) tokens" } ?? "not measured",
                    chosen: $0.rung == decision.rung)
            }
            if decision.budgetTokens != status.budgetTokens {
                notes.append("The budget is now \(Self.count(status.budgetTokens)) tokens, for new sessions.")
            }
        } else {
            figures = "budget \(Self.count(status.budgetTokens)) tokens"
            candidates = []
        }
        if let others = status.otherScopes, others > 0 {
            notes.append(others == 1 ? "1 other scope has its own decision."
                                     : "\(others) other scopes have their own decisions.")
        }
        if status.overriddenByEnvironment == true {
            notes.append("MCPPROXY_CONTEXT_BUDGET_TOKENS sets the budget; the saved setting has no effect.")
        }
        self.notes = notes
    }

    static func rungLabel(_ rung: String) -> String {
        switch rung {
        case "direct_full": return "All tools, full schemas"
        case "direct_deferred": return "All tools, signatures"
        case "retrieve_compact": return "Search first"
        default: return rung
        }
    }

    private static let reasons = [
        "fitted": "Fits the budget. More complete lists are preferred.",
        "held_by_hysteresis": "Kept from the previous session: a list size is within 10% of the budget.",
        "budget_below_all": "Nothing fits the budget, so search first is served.",
        "catalog_pending": "Not measured: servers were still starting.",
        "tokenizer_unavailable": "Not measured: token counting is off or failed.",
        "measurement_error": "Not measured: measuring failed, see the core log.",
    ]

    private static let fallbacks: Set<String> = ["catalog_pending", "tokenizer_unavailable", "measurement_error"]

    private static func heading(_ status: AutoRoutingStatus) -> String {
        switch status.state {
        case "no_session_evaluated":
            return "No decision yet: no client has connected to /mcp since the start."
        case "no_unscoped_verdict":
            let profile = status.decision?.scope?.profile ?? ""
            return "Only clients with a token or profile have connected. Latest,"
                + (status.decision?.historical == true ? " now expired," : "") + " for "
                + (profile.isEmpty ? "a scoped client:" : "profile \(profile):")
        case "no_retained_verdict":
            return "The last decision has expired. It was:"
        case "no_current_authorized_verdict":
            return "No decision for this credential."
        default:
            return status.decision == nil ? "No decision reported." : "Latest session got"
        }
    }

    private static func count(_ n: Int) -> String {
        n.formatted(.number.locale(Locale(identifier: "en_US")))
    }
}
