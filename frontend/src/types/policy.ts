// Spec 149: the policy document (`mcpproxy.policy/v1`) and the
// /api/v1/policy routes, as `internal/policy` and `internal/httpapi/policy.go`
// put them on the wire. Hand-written: these types live outside
// internal/contracts, so `make generate-types` does not cover them.

export type PolicyEffect = 'allow' | 'deny' | 'require' | 'ask' | 'limit'
export type PolicyScalar = string | number | boolean | null

export interface PolicyMatcher {
  optional?: boolean
  equals?: PolicyScalar
  not_equals?: PolicyScalar
  one_of?: PolicyScalar[]
  not_one_of?: PolicyScalar[]
  subset_of?: PolicyScalar[]
  prefix?: string
  suffix?: string
  glob?: string
  matches?: string
  not_matches?: string
  path_prefix?: string[]
  min?: number
  max?: number
  max_length?: number
  min_length?: number
  present?: boolean
  forbid?: boolean
  // A kind this build's form does not know stays on the object untouched.
  [key: string]: unknown
}

export interface PolicyRule {
  id: string
  effect: PolicyEffect | string
  description?: string
  tools?: string[]
  match?: { tier: string; [key: string]: unknown }
  args?: Record<string, PolicyMatcher>
  when?: string
  limit?: { per_minute?: number; per_hour?: number; [key: string]: unknown }
  [key: string]: unknown
}

export interface PolicyCapabilities {
  code_execution?: boolean
  management_tools?: boolean
  policy?: string
  [key: string]: unknown
}

export interface PolicyProfile {
  title?: string
  description?: string
  servers: string[]
  max_tier?: string
  unannotated?: string
  classify?: Record<string, string>
  capabilities?: PolicyCapabilities
  switchable_to?: string[]
  tool_response_limit?: number
  allow_remote?: boolean
  rules?: PolicyRule[]
  [key: string]: unknown
}

export interface PolicyBinding {
  subject: { token?: string; client?: string; user?: string; group?: string; anonymous?: boolean }
  profile: string
  mode?: string
}

export interface PolicyDocument {
  version: string
  requires?: string[]
  profiles: Record<string, PolicyProfile>
  bindings?: PolicyBinding[]
  [key: string]: unknown
}

export interface PolicyIssue {
  path: string
  code: string
  message: string
}

export type PolicyHealthState = 'ok' | 'invalid_file' | 'conflict_file' | 'mirror_edited' | 'no_policy' | string

export interface PolicyHealth {
  state: PolicyHealthState
  revision: number
  error?: string
  path?: string
  conflict_file?: string
  // Undismissed one-time notices (administrators only).
  notices?: PolicyNotice[]
}

export interface PolicyNotice {
  id: string
  revision: number
  backup?: string
  at: string
}

// GET /policy (administrator).
export interface PolicyDocumentData {
  revision: number
  hash?: string
  document?: PolicyDocument
  yaml?: string
  health: PolicyHealth
}

export interface PolicyChange {
  op: string
  kind: string
  profile?: string
  field?: string
  rule_id?: string
  subject?: string
  path: string
}

export interface PolicySummary {
  version_changed?: boolean
  requires_changed?: boolean
  profiles_added?: string[]
  profiles_changed?: string[]
  profiles_removed?: string[]
  rules_added?: string[]
  rules_changed?: string[]
  rules_removed?: string[]
  bindings_added?: string[]
  bindings_changed?: string[]
  bindings_removed?: string[]
}

// POST /policy/validate and /policy/diff.
export interface PolicyCandidateView {
  base_revision: number
  valid: boolean
  errors: PolicyIssue[]
  warnings: PolicyIssue[]
  requires?: string[]
  label?: string
  guard_changed?: boolean
  summary?: PolicySummary
  changes?: PolicyChange[]
}

export interface PolicyActor {
  kind: string
  name?: string
  credential_id?: string
}

export interface PolicyRevision {
  id: number
  hash: string
  time: string
  source: string
  actor: PolicyActor
  base: number
  label?: string
  summary?: PolicySummary
  file_hash?: string
}

export interface PolicyRevisionDiff {
  revision: number
  base: number
  base_kept: boolean
  label?: string
  summary?: PolicySummary
  changes?: PolicyChange[]
}

export interface PolicyRuleOp {
  op: 'add' | 'replace' | 'remove'
  profile: string
  id: string
  rule?: PolicyRule
}

export type PolicyProposalState = 'pending' | 'approved' | 'rejected' | 'stale' | string

export interface PolicyProposal {
  id: string
  state: PolicyProposalState
  base: number
  label?: string
  door: string
  reason?: string
  decision_id?: string
  proposer_kind?: string
  proposer_name?: string
  proposer_revoked?: boolean
  ops?: PolicyRuleOp[]
  whole_document?: boolean
  summary: PolicySummary
  changes?: PolicyChange[]
  created: string
  closed?: string
  closed_by?: PolicyActor
  applied?: number
}

// The answer of a policy write: 200 applied (revision, label) or 202 proposal.
export interface PolicyWriteOutcome {
  status: number
  revision?: PolicyRevision | null
  label?: string
  warnings?: PolicyIssue[]
  proposal?: PolicyProposal
  no_change?: boolean
}

// GET /policy/rules/{profile}/{id}: one rule with its lines in the canonical
// document of that revision. `current`: the rule reads the same at the head.
export interface PolicyRuleView {
  rule: PolicyRule
  yaml: string
  lines: { start: number; end: number }
  revision: number
  current: boolean
}

// POST /policy/suggest (data-model §7): ready per-rule patches, each checked
// against the whole access evaluation; submit with If-Match = base.
export interface PolicyCandidate {
  ops: PolicyRuleOp[]
  label: string
  description: string
}

export interface PolicySuggestion {
  decision_id: string
  base: number
  candidates: PolicyCandidate[]
  note?: string
}

// The contract fields POST /policy/explain adds beside the Spec 108
// explanation (FR-023): absent without a policy in force.
export interface PolicyExplainFields {
  decision?: string
  step?: string
  reason?: string
  rule?: { id: string; effect: string; argument?: string; matcher?: string }
  other_matching_rules?: string[]
  revision?: number
}
