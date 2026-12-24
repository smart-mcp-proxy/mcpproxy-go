# Data Model: Auto Routing Mode

All state is in memory and ends with the process.

**Rung** (closed): `direct_full`, `direct_deferred`, `retrieve_compact`, in preference order.

**Reason** (closed): `fitted`, `held_by_hysteresis`, `budget_below_all`,
`catalog_pending`, `tokenizer_unavailable`, `measurement_error`. The last three
are fallbacks: floor served, no history written.

**Scope**: `category` (`unscoped` | `token_scoped` | `profile`) and `profile`
(slug, only for that category). The internal key is a hash of the
authorization and is never exposed.

**Record** (FR-020)

| Field | Notes |
|---|---|
| `rung`, `reason`, `held` | `held`: hysteresis kept the previous rung |
| `candidates[3]` | `rung`, `tokens` (null when unavailable), `unavailable_reason`, `eligible`, `listed_tools`, `listed_servers`, `discoverable_tools`, `discoverable_servers` (null when unavailable) |
| `budget_tokens`, `hysteresis_percent`, `encoding` | |
| `scope`, `revision`, `decided_at` | |
| `previous_rung` | empty without history |
| `prior_eligibility` | three booleans by rung, or null for `no_history` |

**Eligibility** with budget B and band 10%: no history → `t ≤ B`; previously
eligible → `t ≤ 1.10·B`; previously ineligible → `t < 0.90·B`.

**Scope history**: previous rung and eligibility. Dropped after 24 h, on a
budget change (all scopes), and on a scope edit (the key changes).

**Last bound**: per scope label (category and slug), the record a session was
last bound to. Shown as `historical` once the scope expired; never used to decide.

**Bounds**: recent verdicts ≤ 20; cached counts ≤ 256; scopes pruned with their history.
