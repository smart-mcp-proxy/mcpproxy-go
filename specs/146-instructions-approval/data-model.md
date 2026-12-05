# Data Model: Reviewed Upstream Server Instructions

## Bucket `upstream_instructions`

Key: exact server name (server names cannot contain `:`; no prefix scan is used). Value: JSON `InstructionsRecord`. In the purge set (`purgeServerTx`) and the rename move set (`storage/server_rename.go`).

```go
type InstructionsRecord struct {
    ServerName        string             `json:"server_name"`
    Status            string             `json:"status"`             // pending|approved|changed|unusable|absent
    Blocked           bool               `json:"blocked,omitempty"`
    UnusableReason    string             `json:"unusable_reason,omitempty"` // size|encoding
    Current           string             `json:"current"`            // latest captured text ("" when absent; not stored when unusable:size, only its hash and length)
    CurrentHash       string             `json:"current_hash"`       // in1-<hex>; "" when absent
    CurrentBytes      int                `json:"current_bytes"`
    Approved          *string            `json:"approved,omitempty"`
    ApprovedHash      string             `json:"approved_hash,omitempty"`
    ApprovedAt        time.Time          `json:"approved_at,omitempty"`
    ApprovedBy        string             `json:"approved_by,omitempty"` // baseline|scan|auto|<actor>
    HashSchemaVersion int                `json:"hash_schema_version"` // 1
    Incarnation       int64              `json:"incarnation"`
    Scan              *InstructionsScan  `json:"scan,omitempty"`
    FirstSeen         time.Time          `json:"first_seen"`
    UpdatedAt         time.Time          `json:"updated_at"`
    CaptureSeq        uint64             `json:"capture_seq"`
}

type InstructionsScan struct {
    Hash         string    `json:"hash"`          // the text it scanned
    BundleDigest string    `json:"bundle_digest"`
    Verdict      string    `json:"verdict"`       // clean|warnings|dangerous
    Complete     bool      `json:"complete"`
    Signals      []string  `json:"signals,omitempty"`
    Findings     []InstructionsFinding `json:"findings,omitempty"` // rule, severity, offset, evidence; capped like SkillScanFinding
    ScannedAt    time.Time `json:"scanned_at"`
    Withheld     bool      `json:"withheld_by_bundle,omitempty"` // FR-011, automatic approvals only
}
```

## Invariants

- `Status == approved` ⇒ `Approved != nil && ApprovedHash == CurrentHash` (guard demotes to `changed` or `pending` and logs at error level).
- `Blocked` is written only by operator block/unblock; `decideInstructions` never touches it.
- A scan is evidence for the current text only when `Scan.Hash == CurrentHash`.
- `CaptureSeq` only grows; a capture with a lower sequence is dropped.

## State transitions

```
(none) --first capture, trusted, clean+complete--> approved(baseline)
(none) --first capture, otherwise--------------> pending
pending --scan mode clean+complete-------------> approved(scan)
pending|changed --operator approve(hash)-------> approved(<actor>)
approved --different text (manual/scan)--------> changed           [Q1]
approved --different text (auto/quarantine off)-> approved(auto)
changed|unusable|absent --text == approved-----> approved (restored)
any --empty text------------------------------> absent
any --oversize/invalid------------------------> unusable
blocked flag: orthogonal; while set nothing is served
```

## Served text (`ApprovedInstructions`)

| Condition | Served |
|---|---|
| server disabled / quarantined / `upstream_instructions: off` | nothing |
| `Blocked` | nothing |
| status `pending` or `absent` | nothing |
| status `approved`, `changed`, `unusable` with an approved copy | approved copy, unless FR-011 withholds an automatic approval |

## Activity row `instructions_change` (administrator-only)

Fields: `server`, `action` (baselined|auto_approved|pending|held_changed|restored|approved|blocked|unblocked|unusable|absent), `previous_hash`, `current_hash`, `reason`, actor (RequestActor or system). Never the text.
