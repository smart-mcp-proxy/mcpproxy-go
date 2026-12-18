# Data Model: Policy document (Spec 149)

Go types live in `internal/policy`. JSON and YAML use the same snake_case field names: **every field carries both a `json` and a `yaml` tag** with the same key (the snippets below show only `json` for brevity), and the schema test fails on a field whose two tags differ.

## 1. Document

```go
type Document struct {
    Version  string             `json:"version"`            // "mcpproxy.policy/v1"
    Requires []string           `json:"requires,omitempty"` // args | cel | ask | limit | all_servers | users
    Profiles map[string]Profile `json:"profiles"`           // key = slug (Spec 057 rules)
    Bindings []Binding          `json:"bindings,omitempty"`
}

type Profile struct {
    Title        string            `json:"title,omitempty"`        // <= 80
    Description  string            `json:"description,omitempty"`  // <= 500
    Servers      []string          `json:"servers"`
    MaxTier      string            `json:"max_tier,omitempty"`     // read | write | destructive
    Unannotated  string            `json:"unannotated,omitempty"`  // deny | as_write | as_read
    Classify     map[string]string `json:"classify,omitempty"`     // "server:tool" -> tier
    Capabilities *Capabilities     `json:"capabilities,omitempty"`
    SwitchableTo *[]string         `json:"switchable_to,omitempty"` // nil = legacy, [] = none
    ToolResponseLimit *int         `json:"tool_response_limit,omitempty"`
    AllowRemote  *bool             `json:"allow_remote,omitempty"`
    Rules        []Rule            `json:"rules,omitempty"`
}

type Capabilities struct {
    CodeExecution   *bool  `json:"code_execution,omitempty"`
    ManagementTools *bool  `json:"management_tools,omitempty"`
    Policy          string `json:"policy,omitempty"` // "" | "propose"
}

type Rule struct {
    ID          string             `json:"id"`             // slug, unique in the profile, <= 64
    Effect      string             `json:"effect"`         // allow | deny | require | ask | limit
    Description string             `json:"description,omitempty"`
    Tools       []string           `json:"tools,omitempty"` // "server:tool" globs ('*' only)
    Match       *Match             `json:"match,omitempty"` // exactly one of Tools / Match
    Args        map[string]Matcher `json:"args,omitempty"`  // key = argument path
    When        string             `json:"when,omitempty"`  // CEL
    Limit       *Limit             `json:"limit,omitempty"` // required for effect limit, else forbidden
}

type Match struct{ Tier string `json:"tier"` }            // profile tier of the tool; only on require, ask, limit, conditional deny
type Limit struct {                                        // exactly one > 0, each <= 10000
    PerMinute int `json:"per_minute,omitempty"`
    PerHour   int `json:"per_hour,omitempty"`
}
type Binding struct {
    Subject Subject `json:"subject"`
    Profile string  `json:"profile"`
    Mode    string  `json:"mode,omitempty"` // locked | switchable; not allowed for anonymous
}
type Subject struct {                                      // exactly one set
    Token     string `json:"token,omitempty"`
    Client    string `json:"client,omitempty"`   // API-key and browser-login clients alike
    User      string `json:"user,omitempty"`     // reserved
    Group     string `json:"group,omitempty"`    // reserved
    Anonymous bool   `json:"anonymous,omitempty"`
}
```

`Matcher` has `Optional bool` and exactly one kind field: `Equals`, `NotEquals`, `OneOf`, `NotOneOf`, `SubsetOf`, `Prefix`, `Suffix`, `Glob`, `Matches`, `NotMatches`, `PathPrefix`, `Min`, `Max`, `MaxLength`, `MinLength`, `Present`, `Forbid`. Scalar operands are string, number, boolean or null.

### Features a document must list in `requires`

| Feature | Needed when |
|---|---|
| `args` | any rule has `args` |
| `cel` | any rule has `when` |
| `ask` | any rule has effect `ask` |
| `limit` | any rule has effect `limit` |
| `all_servers` | any profile has `servers: ["*"]`: every server, present and future (#2315). `"*"` must be the only entry; the scope widens reach only, quarantine, tool approval, `max_tier`, `unannotated`, `capabilities` and rules still apply |
| `users` | any binding has a `user` or `group` subject (not implemented in v1: always rejected) |

`require` with conditions needs `args` and/or `cel`. A document that uses only Spec 108 constructs (unconditional `allow` / `deny`) needs no `requires`.

### Validation (one function, `policy.Validate(doc, env) ([]Issue, []Issue)`)

Errors: unknown field, unknown version, unknown or unlisted feature, `"*"` mixed with server names in `servers` (`all_servers_mixed`), duplicate rule id, bad slug, both or neither of `tools` / `match`, `match` on any `allow` rule or on an unconditional `deny` (use `max_tier` or `tools`), bad glob, `require` without conditions, `limit` block on a non-limit rule or missing on a limit rule, `deny` / `allow` / `ask` with a `limit` block, zero or several kinds in a matcher, more than 64 list values, path longer than 8 segments, `path_prefix` entry not absolute, regex that does not compile under RE2 or is longer than 512 characters, CEL that does not compile, is not boolean, exceeds 2,048 characters or the static cost bound, two bindings for one subject, `mode` on the anonymous binding, every Spec 108 FR-007 error. Size limits of the spec's Edge Cases.

Warnings: rule or binding naming an unknown server, tool, token, client or profile (a binding to a missing profile is a warning; the subject resolves to deny-all); conditional `allow` on a tool the cap already admits; two `require` rules pinning one path to disjoint `equals` / `one_of`; every Spec 108 FR-007 warning.

**Legacy `tools: {}`**: Spec 108 distinguishes an absent `tools` block from an empty one (`IsLegacy`, fingerprint). The document keeps the distinction as an absent `rules` key versus `rules: []`, and the converter maps them both ways.

`Issue` = `{path, code, message}` where `path` is a JSON pointer into the document.

## 2. Compiled policy

```go
type Compiled struct {
    Revision   uint64
    Hash       string
    Profiles   map[string]*CompiledProfile
    Bindings   map[SubjectKey]Binding // lookup by caller identity
    Anonymous  string
}
type CompiledProfile struct {
    Call     *profile.CompiledPolicy // from the projection without conditional allows
    Listing  *profile.CompiledPolicy // conditional allows count as admitting
    Deny, Require, Allow, Ask, Limit []CompiledRule // ALL rules with ids; unconditional glob allow/deny are also in the projections
    Config   config.ProfileConfig    // the projection, feeds the existing profileIndex
}
type CompiledRule struct {
    ID, Effect string
    sel        selector            // globs or tier
    matchers   []compiledMatcher
    program    cel.Program         // nil when no `when`
    limit      Limit
}
```

**Mirror for tier-selected rules** (FR-063): the legacy format has no tier-selected rule. A narrowing rule (`deny`, `require`, `ask`, `limit`) selected by tier T lowers the mirror profile's `max_tier` to the tier below T (for `read` the mirror profile gets no servers) **and removes every `tools.allow` entry from that mirror profile**, because a legacy allow admits a tool above the cap (`internal/profile/policy.go:354`) and the tier of a tool that appears later is unknown. That covers explicitly allowed tools and tools that appear after the downgrade.

`Compile` runs once per revision. The projection (`Document` → `[]config.ProfileConfig` + bindings + anonymous profile) is also what the FR-063 mirror is derived from.

## 3. Decision

```go
type CallInput struct {
    Profile, Server, Tool string
    Tier      profile.Tier
    Annotations ToolHints   // reviewed hints, for CEL `tool.annotations`
    Args      map[string]any
    Caller    Identity // {Kind: token|client|anonymous|admin, Name}
}
type Decision struct {
    Admitted bool
    Step     string // server | deny | require | admission | limit | ask
    Reason   string // spec reasons + the Spec 108 reasons
    Rule     *RuleRef // {Profile, ID, Effect, ArgPath, MatcherKind}; set whenever a rule decided (incl. unconditional deny / allow); nil only for server scope, tier cap, unannotated
    Revision uint64
    NeedsAsk []RuleRef     // set when admitted so far and ask rules match
    release  func()        // gives the limit unit back
}
```

Matcher result: `holds | fails | unevaluable` (spec "Argument matchers"). Rule conditions: all hold → hold; any unevaluable → unevaluable; else fail.

Reasons and block reasons (new values of `profile.BlockReason` / `contracts.BlockReason`):

| Reason | Block reason |
|---|---|
| `denied_by_rule` (conditional) | `policy_deny` |
| `requirement_failed` | `policy_require` |
| `allow_conditions_failed` | `policy_allow_conditions` |
| `rate_limited` | `policy_rate_limit` |
| `approval_denied` | `policy_approval_denied` |
| `approval_unavailable` | `policy_approval_unavailable` |
| `rule_unevaluable` | `policy_unevaluable` |
| generic for scoped readers | `blocked_by_policy` (view only, never stored) |

Unconditional rules keep the Spec 108 reasons and block reasons (`profile_rule`, …) and additionally carry the rule id. The deny step is evaluated by `DecideCall` over unconditional and conditional deny rules together, so the reported rule is the first by id across both.

## 4. Revision and proposal (BBolt)

```go
// bucket policy_revisions, key = big-endian uint64
type Revision struct {
    ID        uint64    `json:"id"`
    Hash      string    `json:"hash"`     // pr1-<sha256>
    Time      time.Time `json:"time"`
    Source    string    `json:"source"`   // file|rest|cli|mcp|ui|migration|rollback|proposal
    Actor     Actor     `json:"actor"`    // caller identity, or {kind:"file"}
    Base      uint64    `json:"base"`
    Label     string    `json:"label"`    // narrowing|widening|initial
    Summary   Summary   `json:"summary"`  // profiles and rule ids added/changed/removed, bindings changed
    Canonical []byte    `json:"canonical"`// canonical JSON
    YAML      []byte    `json:"yaml"`     // the file bytes as written or as read
    FileHash  string    `json:"file_hash"`// sha256 of the raw file bytes (external-save detection)
}

// bucket policy_proposals, key = "pp-" + 12 random base32 chars
type Proposal struct {
    ID        string    `json:"id"`
    Base      uint64    `json:"base"`
    Ops       []RuleOp  `json:"ops,omitempty"`      // per-rule patch, or
    Document  []byte    `json:"document,omitempty"` // whole canonical document
    Diff      Summary   `json:"diff"`
    Proposer  Actor     `json:"proposer"`
    Door      string    `json:"door"`
    Reason    string    `json:"reason"`             // <= 500
    DecisionID string   `json:"decision_id,omitempty"`
    State     string    `json:"state"`              // pending|approved|rejected|stale
    Created, Closed time.Time
    ClosedBy  *Actor
    Applied   uint64    `json:"applied,omitempty"`  // revision made by approval
}
type RuleOp struct {
    Op      string `json:"op"`      // add | replace | remove
    Profile string `json:"profile"`
    ID      string `json:"id"`
    Rule    *Rule  `json:"rule,omitempty"`
}
```

`meta` keys: `policy_head`, `policy_next_id`, `policy_pending` (staged write of research R8, with the previous pins for rollback), `policy_migrated`.

`Actor` = `{Kind, Name, CredentialID}`; `CredentialID` is the id of the credential that authenticated the request (token record id for an API key or agent token; OAuth grant id for a browser-login session, also when the client has a token record too); ownership checks compare it.

`policy_pending` also holds the `policy_change` row, written in the commit transaction (research R8). The funnel carries no credential operations. Credential records gain `reconnect_hold {target_profile}`, which resolves the client to deny-all while the record has a pending secret or the document's binding for it differs from the target (a mixed-direction reconnect in progress, research R8); the stored pin is the sentinel for the same period. It is credential state, not policy.

A proposal from a scoped caller always has `Ops` on the proposer's own effective profile; `Document` proposals come only from an administrator credential on the MCP door.

Proposal states: `pending → approved | rejected`; `pending → stale` when any revision is made after `Base` (checked lazily on read and on approve). A stale per-rule proposal can be rebased by an administrator (its ops are re-applied to the head and re-validated); a stale whole-document proposal must be resubmitted.

## 5. Activity

```go
// storage.ActivityRecord gains:
PolicyRule   *PolicyRuleRef   `json:"policy_rule,omitempty"`   // on policy_decision rows
PolicyChange *PolicyChangeRef `json:"policy_change,omitempty"` // on policy_change rows

type PolicyRuleRef struct {
    Profile, RuleID, Effect, Step string
    Revision uint64
    ArgPath, MatcherKind string
    ArgsComplete bool // false when stored arguments were masked or cut
    Door         string // call_tool | direct | single_server | code_execution | rest_replay
}
type PolicyChangeRef struct {
    Door, Outcome string        // outcome: applied|proposed|approved|rejected_proposal|stale|rejected|invalid_file|conflict_file
    Base, Revision uint64
    Label string
    Summary Summary
    ProposalID string
    Error string
}
```

New `ActivityType`: `policy_change` (administrator-only). The record id of a `policy_decision` row is the **decision id** and is generated by the emitter.

## 6. Config and session additions

- `config.Config.PolicyFile string` (`policy_file`, default `policy.yaml` beside the config; flag `--policy-file`). `config.Config.PolicyMirror *PolicyMirror` (generated marker, R6). `config.Config.PolicyAskClients []string` (override of the supported list, slice 7).
- `SessionInfo` gains `hasElicitation` and the protocol generation, set in `SetSession` (slice 7).

## 7. Suggestion

```go
type Suggestion struct {
    DecisionID string
    Base       uint64
    Candidates []Candidate // may be empty
    Note       string      // why empty, or which candidate was left out
}
type Candidate struct {
    Ops         []RuleOp
    Label       string // narrowing | widening
    Description string
}
```

Each candidate is verified with the whole access evaluation on the candidate policy (research R16) before it is returned, and is submitted against `Base`.
