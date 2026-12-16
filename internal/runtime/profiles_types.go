package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// The wire types of the Profiles v3 REST surface (Spec 108-f). REST, the CLI
// (-o json), the MCP `profiles` tool, the Web UI and the macOS app all read
// these shapes; the field names here are the contract (contracts/rest-api.md).

// ToolCounts is the number of a profile's VISIBLE tools by the tier the profile
// gives them, plus the unannotated tools it hides (FR-034).
type ToolCounts struct {
	Read              int `json:"read"`
	Write             int `json:"write"`
	Destructive       int `json:"destructive"`
	UnannotatedHidden int `json:"unannotated_hidden"`
}

// UsedByClient names one client credential bound to a profile.
type UsedByClient struct {
	ID   string `json:"id"`
	Mode string `json:"mode"`
}

// UsedBy lists what points at a profile: non-revoked client credentials, non-
// revoked regular tokens pinned to it, and whether it is the anonymous_profile.
// It discloses other credentials' bindings, so REST shows it to administrators
// only (FR-032).
type UsedBy struct {
	Clients          []UsedByClient `json:"clients"`
	Tokens           []string       `json:"tokens"`
	AnonymousProfile bool           `json:"anonymous_profile"`
}

// tokenNames lists the token-store names of every referencing credential.
func (u UsedBy) tokenNames() []string {
	out := append([]string{}, u.Tokens...)
	for _, c := range u.Clients {
		out = append(out, "client-"+c.ID)
	}
	return out
}

// Empty reports whether nothing points at the profile through a client or a
// token (the anonymous_profile flag is its own refusal).
func (u UsedBy) Empty() bool { return len(u.Clients) == 0 && len(u.Tokens) == 0 }

// ProfileView is one profile as REST returns it: the config fields as stored,
// the derived effective values, tool counts, 24 h stats and (administrators
// only) used_by.
type ProfileView struct {
	Name        string                   `json:"name"`
	Title       string                   `json:"title,omitempty"`
	Description string                   `json:"description,omitempty"`
	Servers     []string                 `json:"servers"`
	MaxTier     string                   `json:"max_tier,omitempty"`
	Unannotated string                   `json:"unannotated,omitempty"`
	Tools       *config.ProfileToolRules `json:"tools,omitempty"`

	CodeExecution   *bool     `json:"code_execution,omitempty"`
	ManagementTools *bool     `json:"management_tools,omitempty"`
	SwitchableTo    *[]string `json:"switchable_to,omitempty"`
	// ToolResponseLimit is the profile's own response limit (issue #2027):
	// absent = inherits the global tool_response_limit, 0 = no limit.
	ToolResponseLimit *int `json:"tool_response_limit,omitempty"`
	// AllowRemote is the Spec 145 remote switch; absent = off.
	AllowRemote *bool `json:"allow_remote,omitempty"`

	EffectiveServers       []string `json:"effective_servers"`
	EffectiveUnannotated   string   `json:"effective_unannotated"`
	EffectiveCodeExecution bool     `json:"effective_code_execution"`
	IsLegacy               bool     `json:"is_legacy"`

	ToolCounts ToolCounts `json:"tool_counts"`
	// ToolCount is the v2 field: indexed tools on the effective servers.
	// Deprecated: use tool_counts.
	ToolCount  int     `json:"tool_count"`
	Calls24h   int     `json:"calls_24h"`
	Blocked24h int     `json:"blocked_24h"`
	UsedBy     *UsedBy `json:"used_by,omitempty"`
}

// ProfileList is GET /profiles: the views and, for administrators, the
// anonymous_profile.
type ProfileList struct {
	Profiles         []ProfileView `json:"profiles"`
	AnonymousProfile string        `json:"anonymous_profile,omitempty"`
}

// MovedRefs names what a rename or a delete-with-reassign moved.
type MovedRefs struct {
	Clients []string `json:"clients"`
	Tokens  []string `json:"tokens"`
}

// RenameResult is the outcome of ProfilesService.Rename.
type RenameResult struct {
	Profile ProfileView `json:"profile"`
	Moved   MovedRefs   `json:"moved"`
}

// DeleteResult is the outcome of ProfilesService.Delete.
type DeleteResult struct {
	Deleted                 string    `json:"deleted"`
	Moved                   MovedRefs `json:"moved"`
	AnonymousProfileMovedTo string    `json:"anonymous_profile_moved_to,omitempty"`

	movedTokenNames []string
}

// WriteResult is the outcome of a create or update: the stored profile and the
// validator's warnings about it.
type WriteResult struct {
	Profile  ProfileView `json:"profile"`
	Warnings []string    `json:"warnings"`
}

// ViewerScope says how much of the world a profile read may reveal. The zero
// value is an administrator.
type ViewerScope struct {
	// Restricted marks a non-administrator viewer.
	Restricted bool
	// Visible reports whether the viewer may learn a server exists. nil for an
	// administrator.
	Visible func(server string) bool
	// AllowedServers is the viewer's server grant (nil = unrestricted); it
	// bounds the 24 h stats.
	AllowedServers []string
}

// --- effective tools -------------------------------------------------------

// EffectiveToolsOptions selects the rows of ProfileEvaluator.EffectiveTools.
type EffectiveToolsOptions struct {
	// Client evaluates that client's credential UNDER the profile ("what
	// would Cursor get on this profile"). Administrators only.
	Client string
	// Server keeps only that server's rows.
	Server string
	// Reason keeps only rows with that access reason. Administrators only.
	Reason string
	// Viewer bounds what the caller may see; the zero value is an
	// administrator.
	Viewer ViewerScope
}

// ToolAccessView is a row's verdict: visible = listed by discovery, callable =
// a real call would run.
type ToolAccessView struct {
	Visible  bool   `json:"visible"`
	Callable bool   `json:"callable"`
	Reason   string `json:"reason"`
}

// EffectiveTool is one row of a profile's effective tools (data-model §7).
type EffectiveTool struct {
	Server              string         `json:"server"`
	Tool                string         `json:"tool"`
	IntrinsicTier       string         `json:"intrinsic_tier"`
	ProfileTier         string         `json:"profile_tier"`
	Access              ToolAccessView `json:"access"`
	ClassificationStale bool           `json:"classification_stale"`
	// Rules are the policy rules of the profile that select this visible
	// tool (Spec 149 FR-022); a scoped viewer's copy names only servers it
	// can see.
	Rules []policy.ApplicableRule `json:"rules,omitempty"`
}

// EffectiveCounts are the response-level counts. Visible and Hidden are for
// every caller; the rest are administrator-only.
type EffectiveCounts struct {
	Visible  int            `json:"visible"`
	Hidden   int            `json:"hidden"`
	Callable *int           `json:"callable,omitempty"`
	ByReason map[string]int `json:"by_reason,omitempty"`
}

// EffectiveToolsResult is GET /profiles/{name}/effective-tools.
type EffectiveToolsResult struct {
	Profile string          `json:"profile"`
	Tools   []EffectiveTool `json:"tools"`
	Counts  EffectiveCounts `json:"counts"`
	// StaleClassifications lists classify entries for tools that are now
	// annotated or no longer exist (FR-005). Administrators only.
	StaleClassifications []string `json:"stale_classifications,omitempty"`
	// StaleClassificationReasons maps each stale classify entry to why it no
	// longer applies: profile.StaleClassificationAnnotated or
	// profile.StaleClassificationMissing. It is computed over the UNFILTERED
	// tool set, so a server or reason filter never changes it. Administrators
	// only.
	StaleClassificationReasons map[string]string `json:"stale_classification_reasons,omitempty"`
}

// --- try ---------------------------------------------------------------------

// TryHidden is one search hit the draft profile would hide.
type TryHidden struct {
	Server string `json:"server"`
	Tool   string `json:"tool"`
	Reason string `json:"reason"`
}

// TryResult is POST /profiles/try: what retrieve_tools would return under a
// draft profile, with what the draft hides. Nothing is persisted.
type TryResult struct {
	Results         []map[string]interface{} `json:"results"`
	HiddenByProfile int                      `json:"hidden_by_profile"`
	Hidden          []TryHidden              `json:"hidden"`
	HiddenTruncated bool                     `json:"hidden_truncated"`
}

// --- access explanation ----------------------------------------------------

// ExplainSubjectView names whose access was explained.
type ExplainSubjectView struct {
	Kind profile.AccessSubjectKind `json:"kind"`
	Name string                    `json:"name,omitempty"`
}

// ExplainProfileView is the profile the subject resolved to and where that
// resolution came from (pin, binding, anonymous, ...).
type ExplainProfileView struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// ExplainStepView is one evaluated step of the chain.
type ExplainStepView struct {
	Step   profile.ExplainStep      `json:"step"`
	Status profile.AccessStepStatus `json:"status"`
	Detail string                   `json:"detail"`
}

// Fix is one remediation of the first failing step, in preference order.
type Fix struct {
	Step   profile.ExplainStep `json:"step"`
	Action profile.FixAction   `json:"action"`
	Target string              `json:"target"`
	Label  string              `json:"label"`
	// Profile is set for move_client only: the destination profile slug the fix
	// moves the client to. Target stays the client id (UIs navigate by it) and
	// Label carries the title, so neither can name the slug.
	Profile string `json:"profile,omitempty"`
}

// AccessExplanation is GET /access/explain (FR-035, data-model §7).
type AccessExplanation struct {
	Subject      ExplainSubjectView     `json:"subject"`
	Tool         string                 `json:"tool"`
	Profile      ExplainProfileView     `json:"profile"`
	Steps        []ExplainStepView      `json:"steps"`
	Verdict      profile.ExplainVerdict `json:"verdict"`
	FirstFailure profile.ExplainStep    `json:"first_failure"`
	Fixes        []Fix                  `json:"fixes"`
	// Call is the policy decision of a call (Spec 149 FR-023): on the
	// sample arguments when given, else whether the answer depends on them.
	// Absent without a policy document in force.
	Call *ExplainCallView `json:"call,omitempty"`
}

// ExplainCallView is the decision explain reports for a call.
type ExplainCallView struct {
	// Decision is allowed, refused or depends_on_arguments (no arguments
	// given and a conditional rule applies).
	Decision string `json:"decision"`
	// Gate is the first refusing gate: an access chain step,
	// argument_schema or policy.
	Gate string `json:"gate,omitempty"`
	// Step and Reason are the policy decision's (DecideCall).
	Step   string `json:"step,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Rule is the rule that decided.
	Rule *ExplainRuleView `json:"rule,omitempty"`
	// OtherMatchingRules are the ids of the other rules that select the
	// tool.
	OtherMatchingRules []string `json:"other_matching_rules"`
	Revision           uint64   `json:"revision"`
	SchemaError        string   `json:"schema_error,omitempty"`
	ArgumentsGiven     bool     `json:"arguments_given"`
}

// ExplainRuleView names a rule in an explanation; never a value.
type ExplainRuleView struct {
	ID       string `json:"id"`
	Effect   string `json:"effect"`
	Argument string `json:"argument,omitempty"`
	Matcher  string `json:"matcher,omitempty"`
}

// ProfileEvaluator is everything the profiles service needs from the server
// package's unexported predicates (the profile index, the shared per-tool gate,
// the search index). *server.MCPProxyServer implements it and
// Runtime.SetProfileEvaluator installs it (the SetBindingGuard pattern); an
// unwired evaluator answers ErrEvaluatorUnavailable (503), never an empty
// "allowed".
type ProfileEvaluator interface {
	EffectiveTools(ctx context.Context, name string, opt EffectiveToolsOptions) (*EffectiveToolsResult, error)
	TryProfile(ctx context.Context, draft config.ProfileConfig, query string, limit int) (*TryResult, error)
	Explain(ctx context.Context, subject profile.AccessSubject, tool string) (*AccessExplanation, error)
	ToolCounts(ctx context.Context, name string, viewer ViewerScope) ToolCounts
}

// ErrEvaluatorUnavailable is returned when no ProfileEvaluator is installed.
var ErrEvaluatorUnavailable = errors.New("profile evaluator unavailable")

// --- typed refusals ---------------------------------------------------------

// ProfileNotFoundError is `404 profile not found`.
type ProfileNotFoundError struct{ Name string }

func (e *ProfileNotFoundError) Error() string { return "profile not found" }

// ProfileExistsError is `409 profile_exists`.
type ProfileExistsError struct{ Name string }

func (e *ProfileExistsError) Error() string { return fmt.Sprintf("profile %q already exists", e.Name) }

// Code is the wire `code`.
func (e *ProfileExistsError) Code() string { return profile.ErrorCodeProfileExists }

// NameMismatchError is `409 name_mismatch`: a PUT whose body names another
// profile than its path (a rename has its own route).
type NameMismatchError struct{ Path, Body string }

func (e *NameMismatchError) Error() string {
	return "name must equal the path; use POST /profiles/{name}/rename"
}

// Code is the wire `code`.
func (e *NameMismatchError) Code() string { return profile.ErrorCodeNameMismatch }

// AllowRemoteConflictCode is the wire `code` of AllowRemoteConflictError.
const AllowRemoteConflictCode = "allow_remote_conflict"

// AllowRemoteConflictError is `409 allow_remote_conflict` (Spec 145 FR-020a):
// an update set allow_remote while the stored value differs from the base it
// carried (or, with no base, from the value it sent). Nothing is saved.
type AllowRemoteConflictError struct{ Stored bool }

func (e *AllowRemoteConflictError) Error() string {
	return fmt.Sprintf("allow_remote changed since this profile was loaded (it is now %t); reload the profile and try again", e.Stored)
}

// Code is the wire `code`.
func (e *AllowRemoteConflictError) Code() string { return AllowRemoteConflictCode }

// ProfileInUseError is `409 profile_in_use`: clients or tokens still point at
// the profile and neither reassign_to nor force was given.
type ProfileInUseError struct{ UsedBy UsedBy }

func (e *ProfileInUseError) Error() string { return "profile in use" }

// Code is the wire `code`.
func (e *ProfileInUseError) Code() string { return profile.ErrorCodeProfileInUse }

// ProfileIsAnonymousError is `409 profile_is_anonymous_profile`: the profile is
// the anonymous_profile and reassign_to was not given (force never overrides).
type ProfileIsAnonymousError struct{ UsedBy UsedBy }

func (e *ProfileIsAnonymousError) Error() string {
	return "profile is the anonymous_profile; pass reassign_to or change anonymous_profile first"
}

// Code is the wire `code`.
func (e *ProfileIsAnonymousError) Code() string { return profile.ErrorCodeProfileIsAnonymous }
