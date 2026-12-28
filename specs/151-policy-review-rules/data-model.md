# Data model: Review rules in the policy document

## 1. Document (`internal/policy/document.go`)

```go
const FeatureReview = "review"

type Document struct {
    Version  string
    Requires []string
    Review   *Review            `json:"review,omitempty" yaml:"review,omitempty"`   // NEW; nil = absent
    Profiles map[string]Profile
    Bindings []Binding
}

type Review struct {
    Enabled     *bool                   `json:"enabled,omitempty"`      // nil = true
    DefaultMode string                  `json:"default_mode,omitempty"` // "" = scan
    Hold        []string                `json:"hold,omitempty"`         // kinds
    Servers     map[string]ReviewServer `json:"servers,omitempty"`
}

type ReviewServer struct {
    Mode string   `json:"mode"`           // required: auto | scan | manual
    Hold []string `json:"hold,omitempty"` // kinds; only with mode scan
}
```

Kinds: `new_servers`, `new_tools`, `changed_tools`, `prompts`, `skills`, `tool_titles`, `server_instructions`.

### Validation

| Path | Rule | Code |
|---|---|---|
| `/review` | present without `review` in `requires` | `unlisted_feature` |
| `/requires` | `review` listed without a `review` section | warning `unused_feature` |
| `/review/default_mode`, `/review/servers/<n>/mode` | not `auto`, `scan`, `manual` | `invalid_value` |
| `/review/servers/<n>/mode` | missing | `required` |
| `/review/hold[i]`, `/review/servers/<n>/hold[i]` | unknown kind; duplicate | `invalid_value`; `duplicate` |
| `/review/servers/<n>/hold` | non-empty with mode `auto` | `contradiction` |
| `/review/servers/<n>/hold` | non-empty with mode `manual` | warning `no_effect` |
| `/review/servers/<n>` | name is not a configured server | warning `unknown_server` (needs the validation environment's server list) |
| `/review/servers` | more than 2,000 entries | `too_many_values` |
| `/profiles/<p>/review` | any | rejected by the strict decoder (FR-008) |

Canonical form: `hold` lists sorted and de-duplicated; `enabled: true` and `default_mode: scan` are dropped; an empty `review` is dropped together with `review` in `requires`.

## 2. Effective setting (`internal/policy/review.go`)

```go
type Level int // LevelNone < LevelScan < LevelPerson < LevelHeld

type EffectiveSetting struct {
    Enabled    bool
    Mode       string            // auto | scan | manual
    ModeSource string            // "entry" | "default" | "strict" | "legacy"
    Explicit   bool              // the server has an entry
    Levels     map[string]Level  // per kind
    HoldSource map[string]string // per kind: "entry" | "top" | ""
}

func Effective(r *Review, server string) EffectiveSetting
func EffectiveForNewServer(r *Review) EffectiveSetting // the "added later" row
```

Levels (research R7): `none` < `scan` < `person` < `held`.

| Setting | `new_servers` | every other kind |
|---|---|---|
| review off | none | none |
| `auto` | none | none |
| `scan`, entry | scan (held if held) | scan (held if held) |
| `scan`, no entry | held | scan (held if held by the top-level list) |
| `manual` | held | `manualLevel[kind]`: `held`, or `person` where a first-seen baseline pass exists |
| `strict` state | held | held |

`Held(kind)` is true only when `Enabled`, `Mode == scan` and a hold applies, or in the `strict` state.

## 3. Overlay and mirror

`ReviewOverlay(r *Review, servers []string) (enabled bool, modes map[string]string)` gives the live values (research R2). `ReviewMirror(...)` gives the disk values (research R5). Property: for every server and kind, the level an older build derives from the mirror is not below `Effective`, except the pinned FR-015a cases.

## 4. Classification

`ReviewChanges(before, after *Review, names []string) []ReviewChange` returns every (server, kind) whose level changed, with both levels, for every name in `names`, in either section, and for the "added later" row. `ClassifyReview` returns the ones that went down as reasons, plus `review turned off` whenever `enabled` goes from true to false (whatever the cells); an empty result means not looser. A pure rename (entry moved, same content, flagged by the caller) returns nothing. `Classify` appends the reasons to its widening reasons and compares `requires` without the `review` entry.

Diff: `Diff` emits changes with paths `/review/enabled`, `/review/default_mode`, `/review/hold`, `/review/servers/<name>` and `Summary` gains `review_label` (`stricter`, `looser`, or absent) and `review: [{server, kind, before, after}]` (levels), computed in the runtime with the configured server names for every revision source, the file included, and for every proposal when it is created and when it is read, and used by the `policy_change` row, the diff dialog and the proposals panel.

## 5. Snapshot (`internal/runtime/policy_store.go`)

```go
type PolicySnapshot struct {
    // existing fields
    Review      *policy.Review
    ReviewState string // "document" | "legacy" | "strict"
}
func (r *Runtime) ReviewSetting(server string) policy.EffectiveSetting
func (r *Runtime) ReviewEntryMode(server string) (mode string, ok bool) // for projections
func (r *Runtime) AdmissionDefault(server string) (quarantined bool) // from the mode in force for that name
```

## 6. Storage

| Where | What |
|---|---|
| `meta` key `policy_review_owner` | absent, `default` or `document` (research R8) |
| `meta` key `policy_review_pending` | intent of a door write in progress: phase (`reserved`, `applied`), door, kind (add, rename, patch), server names, revision to restore; written before the preflight, cleared in the server commit's storage transaction or on any other exit (research R7) |
| `meta` key `policy_review_notice` | `{revision, dismissed}` |
| tool, prompt, skill, title and instructions review records, and the server admission record | new optional fields `policy_revision uint64`, `decided_by {kind, mode, mode_source, hold_source, verdict}`, `held_for_person bool`; hold reason value `policy_hold` |
| `PolicyProposal` | `review_servers []{name, configured bool}`: the names its review part changes and their state when proposed |
| `ActivityRecord` rows of review events | `policy_revision`; `PolicyChangeRef.Summary` carries the `review` list |

No new bucket. Records without the new fields are valid ("no policy revision was recorded").

## 7. Config (`internal/config`)

No new key. `quarantine_enabled`, `trust_mode`, `auto_approve_tool_changes` and `skip_quarantine` stay in the schema, documented as generated once the policy holds review settings. `ReviewMirrorEdited(cfg, enabled, modes)` reports a hand edit, beside `MirrorEdited`.
