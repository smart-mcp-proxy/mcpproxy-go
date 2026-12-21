package qapilot

// Spec 149 slice 4 (T088): calls refused by a policy rule. A small decision
// table encoded from specs/149-policy-language/spec.md FR-013, FR-014 and
// FR-016, never from the implementation. The server conformance test
// (TestQAPilot_PolicyScenarios in internal/server) runs every scenario on a
// real proxy with a counting upstream and compares dispatch, block reason and
// what a scoped reader sees.

// PolicyOutcome is how a rule decided one call.
type PolicyOutcome string

const (
	// PolicyMatched: a deny rule's conditions held.
	PolicyMatched PolicyOutcome = "matched"
	// PolicyFailed: a require rule's, or the only admitting allow rule's,
	// conditions did not hold.
	PolicyFailed PolicyOutcome = "failed"
	// PolicyUnevaluable: a condition could not be evaluated on the
	// arguments (wrong type, missing path); FR-013 refuses.
	PolicyUnevaluable PolicyOutcome = "unevaluable"
	// PolicyHeld: the rule's conditions held (require) or did not (deny).
	PolicyHeld PolicyOutcome = "held"
)

// Block reasons (FR-016) and the value a scoped reader that may not see the
// rule reads instead (FR-019).
const (
	BlockPolicyDeny            = "policy_deny"
	BlockPolicyRequire         = "policy_require"
	BlockPolicyAllowConditions = "policy_allow_conditions"
	BlockPolicyUnevaluable     = "policy_unevaluable"
	BlockedByPolicy            = "blocked_by_policy"
)

// PolicyBlockReason is the model's answer for one rule effect and outcome:
// "" means the call is dispatched.
func PolicyBlockReason(effect string, outcome PolicyOutcome) string {
	if outcome == PolicyUnevaluable {
		return BlockPolicyUnevaluable
	}
	switch {
	case effect == "deny" && outcome == PolicyMatched:
		return BlockPolicyDeny
	case effect == "require" && outcome == PolicyFailed:
		return BlockPolicyRequire
	case effect == "allow" && outcome == PolicyFailed:
		return BlockPolicyAllowConditions
	}
	return ""
}

// PolicyScenario is one call against one rule. Matcher is the rule's
// argument matcher (JSON) on Path; ToolTier is the tool's tier and the
// profile's cap is read, so an allow rule is the only way to admit a write
// tool (FR-011).
type PolicyScenario struct {
	ID           string
	Title        string
	Requirements []string
	Effect       string
	Path         string
	Matcher      string
	ToolTier     string
	Args         string
	Outcome      PolicyOutcome
}

// PolicyScenarios is the mandatory policy inventory: one refusing scenario
// per block reason this slice can produce, and its dispatching twin.
var PolicyScenarios = []PolicyScenario{
	{ID: "P01", Title: "a conditional deny whose conditions hold refuses with policy_deny", Requirements: []string{"QP-27"},
		Effect: "deny", Path: "force", Matcher: `{"equals": true}`, ToolTier: "read", Args: `{"force": true}`, Outcome: PolicyMatched},
	{ID: "P02", Title: "a conditional deny whose conditions do not hold dispatches", Requirements: []string{"QP-27"},
		Effect: "deny", Path: "force", Matcher: `{"equals": true}`, ToolTier: "read", Args: `{"force": false}`, Outcome: PolicyHeld},
	{ID: "P03", Title: "a failed requirement refuses with policy_require", Requirements: []string{"QP-27"},
		Effect: "require", Path: "repo", Matcher: `{"glob": "acme/*"}`, ToolTier: "read", Args: `{"repo": "evil/x"}`, Outcome: PolicyFailed},
	{ID: "P04", Title: "a held requirement dispatches", Requirements: []string{"QP-27"},
		Effect: "require", Path: "repo", Matcher: `{"glob": "acme/*"}`, ToolTier: "read", Args: `{"repo": "acme/web"}`, Outcome: PolicyHeld},
	{ID: "P05", Title: "a conditional allow above the tier cap whose conditions fail refuses with policy_allow_conditions", Requirements: []string{"QP-27"},
		Effect: "allow", Path: "branch", Matcher: `{"equals": "main"}`, ToolTier: "write", Args: `{"branch": "dev"}`, Outcome: PolicyFailed},
	{ID: "P06", Title: "a conditional allow above the tier cap whose conditions hold dispatches", Requirements: []string{"QP-27"},
		Effect: "allow", Path: "branch", Matcher: `{"equals": "main"}`, ToolTier: "write", Args: `{"branch": "main"}`, Outcome: PolicyHeld},
	{ID: "P07", Title: "a condition that cannot be evaluated refuses with policy_unevaluable", Requirements: []string{"QP-27"},
		Effect: "require", Path: "amount", Matcher: `{"max": 100}`, ToolTier: "read", Args: `{"amount": "lots"}`, Outcome: PolicyUnevaluable},
}

// Spec 149 slice 7b (T151): `ask` rules, encoded from FR-050 to FR-052, never
// from the implementation. TestQAPilot_AskScenarios (internal/server) runs
// each on a real proxy with fixture clients in both protocol forms.

// Block reasons of the ask step (FR-016).
const (
	BlockPolicyApprovalDenied      = "policy_approval_denied"
	BlockPolicyApprovalUnavailable = "policy_approval_unavailable"
)

// AskAnswer is what the person (or the client) answered.
type AskAnswer string

const (
	AskApprove       AskAnswer = "accept_true"
	AskAcceptFalse   AskAnswer = "accept_false"
	AskDecline       AskAnswer = "decline"
	AskCancel        AskAnswer = "cancel"
	AskNoPromptShown AskAnswer = "" // the session cannot be asked
)

// AskScenario is one call under an `ask` rule.
type AskScenario struct {
	ID           string
	Title        string
	Requirements []string
	// Client is the connect client id of the session's credential; "" is a
	// regular agent token that reports a supported client's name.
	Client string
	// Elicitation: the session declared form elicitation.
	Elicitation bool
	// Modern: a 2026-07-28 session (input_required and a retry).
	Modern bool
	Answer AskAnswer
}

// AskSupportedDefault is the default supported-client list of FR-052.
var AskSupportedDefault = []string{"claude-code", "codex"}

// AskBlockReason is the model's answer: "" means the call is dispatched once.
func AskBlockReason(sc AskScenario) string {
	supported := false
	for _, c := range AskSupportedDefault {
		if sc.Client == c {
			supported = true
		}
	}
	if !supported || !sc.Elicitation {
		return BlockPolicyApprovalUnavailable
	}
	if sc.Answer == AskApprove {
		return ""
	}
	return BlockPolicyApprovalDenied
}

// AskScenarios is the mandatory ask inventory.
var AskScenarios = []AskScenario{
	{ID: "A01", Title: "a supported client approves on a legacy session: dispatched once", Requirements: []string{"QP-29"},
		Client: "claude-code", Elicitation: true, Answer: AskApprove},
	{ID: "A02", Title: "a supported client approves on a 2026-07-28 session: dispatched once on the retry", Requirements: []string{"QP-29"},
		Client: "codex", Elicitation: true, Modern: true, Answer: AskApprove},
	{ID: "A03", Title: "accept with approve false refuses with policy_approval_denied", Requirements: []string{"QP-29"},
		Client: "claude-code", Elicitation: true, Answer: AskAcceptFalse},
	{ID: "A04", Title: "decline refuses with policy_approval_denied", Requirements: []string{"QP-29"},
		Client: "codex", Elicitation: true, Modern: true, Answer: AskDecline},
	{ID: "A05", Title: "cancel refuses with policy_approval_denied", Requirements: []string{"QP-29"},
		Client: "claude-code", Elicitation: true, Answer: AskCancel},
	{ID: "A06", Title: "a client not on the supported list refuses with policy_approval_unavailable", Requirements: []string{"QP-29"},
		Client: "cursor", Elicitation: true, Answer: AskNoPromptShown},
	{ID: "A07", Title: "a session without elicitation refuses with policy_approval_unavailable", Requirements: []string{"QP-29"},
		Client: "claude-code", Elicitation: false, Answer: AskNoPromptShown},
	{ID: "A08", Title: "a regular agent token reporting a supported name refuses with policy_approval_unavailable", Requirements: []string{"QP-29"},
		Client: "", Elicitation: true, Answer: AskNoPromptShown},
}
