# Data Model: Reviewed Upstream Server Instructions

## Bucket `upstream_instructions`

Key: exact server name (server names cannot contain `:`; no prefix scan is used). Value: JSON `InstructionsRecord`. In the purge set (`purgeServerTx`) and the rename move set (`storage/server_rename.go`).

```go
type InstructionsRecord struct {
    ServerName        string             `json:"server_name"`
    Status            string             `json:"status"`             // checking|pending|approved|changed|unusable|absent
    StatusBeforeCheck string             `json:"status_before_check,omitempty"` // status a `checking` record had
    HashBeforeCheck   string             `json:"hash_before_check,omitempty"`   // its current hash; phase 2 row novelty compares (status, hash)
    Blocked           bool               `json:"blocked,omitempty"`
    OperatorReviewRequired bool          `json:"operator_review_required,omitempty"` // set while the server is quarantined; cleared only by a hash-bound operator approval
    HadText           bool               `json:"had_text"`          // some capture was non-empty (baseline eligibility)
    CaptureBootID     string             `json:"capture_boot_id"`  // runtime boot that wrote the last capture
    UnusableReason    string             `json:"unusable_reason,omitempty"` // size
    Current           string             `json:"current"`            // latest captured text ("" when absent; not stored when unusable:size, only its hash and length)
    CurrentHash       string             `json:"current_hash"`       // in1-<hex>; "" when absent
    CurrentBytes      int                `json:"current_bytes"`
    Approved          *string            `json:"approved,omitempty"`
    ApprovedHash      string             `json:"approved_hash,omitempty"`
    ApprovedAt        time.Time          `json:"approved_at,omitempty"`
    ApprovedBy        string             `json:"approved_by,omitempty"` // baseline|scan|auto|<actor>
    PreviousApproved  *string            `json:"previous_approved,omitempty"`      // approved copy before the last approval (diff of an automatic approval)
    PreviousApprovedHash string          `json:"previous_approved_hash,omitempty"`
    ApprovedHistory   []ApprovedCopy     `json:"approved_history,omitempty"` // last 11 approved copies {text, hash, approved_at, approved_by}
    HashSchemaVersion int                `json:"hash_schema_version"` // 1
    Incarnation       int64              `json:"incarnation"`
    Scan              *InstructionsScan  `json:"scan,omitempty"`         // evidence for Current
    ServedCheck       *InstructionsScan  `json:"served_check,omitempty"` // evidence for Approved (automatic approvals only)
    FirstSeen         time.Time          `json:"first_seen"`
    UpdatedAt         time.Time          `json:"updated_at"`
    CaptureSeq        uint64             `json:"capture_seq"`      // per-boot monotonic; ordered only within CaptureBootID
}

type InstructionsScan struct {
    Hash         string    `json:"hash"`          // the text it scanned
    HoldReason   string    `json:"hold_reason,omitempty"` // e.g. scan_inputs_moving
    BundleDigest string    `json:"bundle_digest"` // returned by the scanner for the snapshot it used
    OwnToolsDigest string  `json:"own_tools_digest"`
    PeersDigest  string    `json:"peers_digest"`
    CaptureSeq   uint64    `json:"capture_seq"` // the capture this scan belongs to
    Verdict      string    `json:"verdict"`       // clean|warnings|dangerous
    Complete     bool      `json:"complete"`
    Signals      []string  `json:"signals,omitempty"`
    Findings     []InstructionsFinding `json:"findings,omitempty"` // rule, severity, offset, evidence; capped like SkillScanFinding
    ScannedAt    time.Time `json:"scanned_at"`
}
```

## Invariants

- `Status == approved` ⇒ `Approved != nil && ApprovedHash == CurrentHash` (guard demotes to `changed` or `pending` and logs at error level).
- `Blocked` is written only by operator block/unblock; `decideInstructions` never touches it.
- A scan is evidence for the current text only when `Scan.Hash == CurrentHash`.
- Within one `CaptureBootID`, `CaptureSeq` only grows and a lower one is dropped; a capture from the current boot always replaces a record from an earlier boot.
- `HadText` is set only by a final (scan-informed or scan-independent) decision on a non-empty text.
- An automatic approval writes `ServedCheck` from the scan that approved it.

## State transitions

```
(no text yet) --first text, quarantined-------> pending(operator_review_required)
pending(operator_review_required) --any automatic rule--> stays pending (auto mode included)
(no text yet) --first text, trusted, clean+complete--> approved(baseline)
(no text yet) --first text, otherwise----------> pending
any capture, phase 1 (scan unknown) never approves in any mode except restore; a scan-dependent text becomes `checking` (no row, no attention)
checking --phase 2, inputs unchanged--> decided by rules 6-8 (row compared with status_before_check)
checking --operator approve(hash)------> approved(<actor>); phase 2 then writes evidence only
checking --phase 2, inputs moved ×3---> rules run with scan incomplete (hold_reason scan_inputs_moving)
approved --different text, auto, phase 2-> approved(auto); served only if served_check clean+complete
pending (no operator flag) --scan mode clean+complete--> approved(scan)
pending|changed --operator approve(hash)-------> approved(<actor>)
approved --different text, manual---------------> changed
approved --different text, scan, clean+complete-> approved(scan), previous_approved = old copy
approved --different text, scan, otherwise------> changed
approved --different text (auto/quarantine off)-> approved(auto)
changed|unusable|absent --text == approved-----> approved (restored)
any --empty text------------------------------> absent
any --oversize--------------------------------> unusable
blocked flag: orthogonal; while set nothing is served
```

## Served text (`ApprovedInstructions`)

| Condition | Served |
|---|---|
| server disabled / quarantined / `upstream_instructions: off` | nothing |
| `Blocked` | nothing |
| status `pending`, `absent`, or `checking` without an approved copy | nothing |
| status `approved`, `changed`, `unusable`, `checking` with an approved copy | approved copy, unless `served_check` of an automatic approval is not clean+complete |

## Activity row `instructions_change` (administrator-only)

Fields: `server`, `action` (baselined|auto_approved|pending|held_changed|restored|approved|blocked|unblocked|unusable|absent|withheld), `previous_hash`, `current_hash`, `reason`, actor (RequestActor or system). Never the text.
