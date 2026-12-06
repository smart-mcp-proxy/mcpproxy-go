package contracts

import "time"

// Spec 146: reviewed upstream server instructions, administrator-only REST.

// InstructionsCopy is one approved copy of a server's instructions.
type InstructionsCopy struct {
	Text       string    `json:"text"`
	Hash       string    `json:"hash"`
	ApprovedAt time.Time `json:"approved_at,omitempty"`
	ApprovedBy string    `json:"approved_by,omitempty"`
}

// InstructionsCurrent is the text of the newest handshake. Text is empty for
// an unusable (oversize) text; Hash and Bytes are always kept.
type InstructionsCurrent struct {
	Text  string `json:"text"`
	Hash  string `json:"hash"`
	Bytes int    `json:"bytes"`
}

// InstructionsFinding is one scanner finding about the instructions text.
type InstructionsFinding struct {
	Rule     string   `json:"rule"`
	Severity string   `json:"severity"`
	Evidence string   `json:"evidence,omitempty"`
	Signals  []string `json:"signals,omitempty"`
}

// InstructionsScanView is the evidence of a scan of one text.
type InstructionsScanView struct {
	Hash         string                `json:"hash"`
	BundleDigest string                `json:"bundle_digest,omitempty"`
	Verdict      string                `json:"verdict,omitempty"`
	Complete     bool                  `json:"complete"`
	HoldReason   string                `json:"hold_reason,omitempty"`
	Signals      []string              `json:"signals"`
	Findings     []InstructionsFinding `json:"findings"`
	ScannedAt    time.Time             `json:"scanned_at,omitempty"`
}

// InstructionsResponse is the 200 body of GET /api/v1/servers/{id}/instructions.
type InstructionsResponse struct {
	Server      string `json:"server"`
	Incarnation int64  `json:"incarnation"`
	// Status is none|checking|pending|approved|changed|unusable|absent|blocked|off.
	Status                 string                `json:"status"`
	RecordStatus           string                `json:"record_status,omitempty"`
	Blocked                bool                  `json:"blocked"`
	Approved               *InstructionsCopy     `json:"approved"`
	PreviousApproved       *InstructionsCopy     `json:"previous_approved"`
	ApprovedHistory        []InstructionsCopy    `json:"approved_history"`
	Current                *InstructionsCurrent  `json:"current"`
	UnusableReason         *string               `json:"unusable_reason"`
	OperatorReviewRequired bool                  `json:"operator_review_required"`
	Scan                   *InstructionsScanView `json:"scan"`
	ServedCheck            *InstructionsScanView `json:"served_check"`
	// Served says whether agents receive the approved copy now.
	Served bool `json:"served"`
}

// InstructionsApproveRequest is the body of POST …/instructions/approve.
type InstructionsApproveRequest struct {
	// ExpectedHash is the hash of the reviewed text (required).
	ExpectedHash string `json:"expected_hash"`
	// ExpectedIncarnation binds the approval to the reviewed server; 0 binds
	// to the incarnation current when the request starts.
	ExpectedIncarnation int64 `json:"expected_incarnation,omitempty"`
}

// InstructionsBlockRequest is the body of POST …/instructions/block|unblock.
type InstructionsBlockRequest struct {
	ExpectedIncarnation int64 `json:"expected_incarnation,omitempty"`
}

// InstructionsDecisionResponse is the 200 body of approve, block and unblock.
type InstructionsDecisionResponse struct {
	Status  string `json:"status"`
	Changed bool   `json:"changed"`
}

// InstructionsStaleDetail names what went out of date.
type InstructionsStaleDetail struct {
	Instructions string `json:"instructions"`
}

// InstructionsStaleReviewResponse is the 409 review_out_of_date body of an
// approval whose expected hash is not the current one. Nothing was written.
type InstructionsStaleReviewResponse struct {
	Success     bool                    `json:"success"`
	Error       string                  `json:"error"`
	ErrorCode   string                  `json:"error_code"`
	Stale       InstructionsStaleDetail `json:"stale"`
	CurrentHash string                  `json:"current_hash,omitempty"`
	RequestID   string                  `json:"request_id,omitempty"`
}
