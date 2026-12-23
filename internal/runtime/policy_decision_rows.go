package runtime

import (
	"encoding/json"
	"strings"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// Spec 149 FR-021 / research R10: a refusal by a policy rule is written
// synchronously, so the decision id a refusal returns always resolves to a
// row. The bus event that follows is only for SSE subscribers; the activity
// service does not persist it a second time.

// PolicyRuleRefusalArgsCap is the most argument bytes (as JSON) a rule
// refusal row stores (research R10).
const PolicyRuleRefusalArgsCap = 16 * 1024

// payloadKeyPersisted marks a bus event whose row was already written.
const payloadKeyPersisted = "_persisted"

// payloadKeyPolicyRule carries the rule reference on a policy_decision event.
const payloadKeyPolicyRule = "policy_rule"

// payloadKeyPolicyAdmission carries what admitted a call on a
// tool_call.completed or tool_call.rejected event (Spec 149 FR-021b), as a
// *storage.PolicyAdmissionRef that nobody modifies.
const payloadKeyPolicyAdmission = "policy_admission"

func (a ActivityAttribution) putPolicyAdmission(payload map[string]any) {
	if a.PolicyAdmission != nil {
		payload[payloadKeyPolicyAdmission] = a.PolicyAdmission
	}
}

func policyAdmissionFromPayload(payload map[string]any) *storage.PolicyAdmissionRef {
	ref, _ := payload[payloadKeyPolicyAdmission].(*storage.PolicyAdmissionRef)
	return ref
}

// PolicyRuleRefusal is one refusal by a policy rule.
type PolicyRuleRefusal struct {
	ServerName, ToolName string
	SessionID, RequestID string
	// Message is the refusal text the caller received.
	Message string
	// BlockReason is the typed cause (profile.BlockReason).
	BlockReason string
	// Args are the upstream arguments as they were checked.
	Args map[string]any
	// Rule is the rule reference; ArgsComplete is computed here.
	Rule storage.PolicyRuleRef
	// Companion marks a refusal next to a tool_call row of the same attempt.
	Companion bool
	// OmitArgs stores no arguments (Spec 149 FR-050: the rows of the ask
	// step record request and answer without argument values).
	OmitArgs bool
}

// RecordPolicyRuleRefusal writes the policy_decision row of a rule refusal
// synchronously and returns its id (the decision id). The row stores the
// arguments masked by sensitive-data detection, without `_auth_*` keys and
// capped at PolicyRuleRefusalArgsCap; Rule.ArgsComplete says whether they
// are whole. An SSE event follows the write.
func (r *Runtime) RecordPolicyRuleRefusal(in PolicyRuleRefusal, attr ActivityAttribution) (string, error) {
	if r == nil || r.activityService == nil {
		return "", ErrActivityUnavailable
	}
	telemetry.RecordErrorOn(r.TelemetryRegistry(), telemetry.ErrCatToolQuarantineBlocked)
	rec, err := r.activityService.recordPolicyRuleRefusal(in, attr)
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"id":                           rec.ID,
		"server_name":                  rec.ServerName,
		"tool_name":                    rec.ToolName,
		"session_id":                   rec.SessionID,
		"request_id":                   rec.RequestID,
		"decision":                     rec.Status,
		"reason":                       in.Message,
		storage.MetadataKeyBlockReason: in.BlockReason,
		payloadKeyPersisted:            true,
		payloadKeyPolicyRule:           policyRulePayload(rec.PolicyRule),
	}
	if in.Companion {
		payload["companion"] = true
	}
	if a := attr.payload(); a != nil {
		payload[attributionPayloadKey] = a
	}
	r.publishEvent(newEvent(EventTypeActivityPolicyDecision, payload))
	return rec.ID, nil
}

// policyRulePayload renders a rule reference for an event payload.
func policyRulePayload(ref *storage.PolicyRuleRef) map[string]any {
	if ref == nil {
		return nil
	}
	out := map[string]any{
		"profile":       ref.Profile,
		"rule_id":       ref.RuleID,
		"effect":        ref.Effect,
		"step":          ref.Step,
		"reason":        ref.Reason,
		"revision":      ref.Revision,
		"args_complete": ref.ArgsComplete,
		"door":          ref.Door,
	}
	if ref.ArgPath != "" {
		out["arg_path"] = ref.ArgPath
	}
	if ref.MatcherKind != "" {
		out["matcher_kind"] = ref.MatcherKind
	}
	return out
}

func (s *ActivityService) recordPolicyRuleRefusal(in PolicyRuleRefusal, attr ActivityAttribution) (*storage.ActivityRecord, error) {
	if s == nil || s.storage == nil {
		return nil, ErrActivityUnavailable
	}
	if !s.enterWrite() {
		return nil, ErrActivityUnavailable
	}
	defer s.workersWG.Done()

	args, complete := policyRefusalArgs(s.detector, in.Args)
	if in.OmitArgs {
		args, complete = nil, false
	}
	ref := in.Rule
	ref.ArgsComplete = complete
	metadata := map[string]interface{}{
		"decision": "blocked",
		"reason":   in.Message,
	}
	if in.BlockReason != "" {
		metadata[storage.MetadataKeyBlockReason] = in.BlockReason
	}
	rec := &storage.ActivityRecord{
		Type:          storage.ActivityTypePolicyDecision,
		ServerName:    in.ServerName,
		ToolName:      in.ToolName,
		Status:        "blocked",
		Arguments:     args,
		Metadata:      s.withClientInfo(metadata, in.SessionID),
		SessionID:     in.SessionID,
		RequestID:     in.RequestID,
		WorkSessionID: s.resolveWorkSession(in.SessionID),
		BlockReason:   in.BlockReason,
		PolicyRule:    &ref,
	}
	attr.Companion = in.Companion
	attr.PolicyRefusal = true
	applyAttribution(rec, attr)
	if err := s.storage.SaveActivity(rec); err != nil {
		s.logger.Error("Failed to save policy rule refusal",
			zap.Error(err), zap.String("server_name", in.ServerName), zap.String("rule_id", in.Rule.RuleID))
		return nil, err
	}
	if s.usage != nil {
		s.usage.Apply(rec)
	}
	return rec, nil
}

// policyRefusalArgs is what a rule refusal row stores of the arguments:
// `_auth_*` keys dropped, every string leaf masked, and nothing above the
// cap. complete is false when any of that changed something, or when a
// number could not be stored exactly (a decoded json.Number with more
// precision than a double keeps when the row is read back).
func policyRefusalArgs(det *security.Detector, args map[string]any) (map[string]any, bool) {
	if len(args) == 0 {
		return args, true
	}
	complete := true
	stripped := security.StripInternalArgs(args)
	if len(stripped) != len(args) {
		complete = false
	}
	if det == nil {
		det = security.NewDetector(nil)
	}
	masked := det.MaskArguments(stripped)
	if !jsonEqual(masked, stripped) {
		complete = false
	}
	if !numbersExact(masked) {
		complete = false
	}
	raw, err := json.Marshal(masked)
	if err != nil || len(raw) > PolicyRuleRefusalArgsCap {
		return nil, false
	}
	return masked, complete
}

// numbersExact reports whether every number in v survives a round trip
// through float64 (how a stored row is read back): a decoded json.Number
// with at most 15 significant digits does.
func numbersExact(v any) bool {
	switch t := v.(type) {
	case json.Number:
		return significantDigits(string(t)) <= 15
	case map[string]any:
		for _, x := range t {
			if !numbersExact(x) {
				return false
			}
		}
	case []any:
		for _, x := range t {
			if !numbersExact(x) {
				return false
			}
		}
	}
	return true
}

// significantDigits counts the digits of a JSON number literal's mantissa
// without leading or trailing zeros.
func significantDigits(lit string) int {
	if i := strings.IndexAny(lit, "eE"); i >= 0 {
		lit = lit[:i]
	}
	lit = strings.Replace(strings.TrimLeft(lit, "-"), ".", "", 1)
	lit = strings.TrimLeft(lit, "0")
	lit = strings.TrimRight(lit, "0")
	return len(lit)
}

// Statuses of the policy_decision rows of the ask step (Spec 149 FR-050).
// Neither is a blocking decision (storage.AttemptRoleOf): the attempt is
// counted by its tool_call row, or by the refusal row when the person did
// not approve.
const (
	PolicyApprovalRequested = "approval_requested"
	PolicyApprovalApproved  = "approved"
)

// PolicyApprovalEvent is a prompt sent for an ask rule, or its approval.
type PolicyApprovalEvent struct {
	ServerName, ToolName string
	SessionID, RequestID string
	// Status is PolicyApprovalRequested or PolicyApprovalApproved.
	Status string
	// Message describes the event; it never carries an argument value.
	Message string
	Rule    storage.PolicyRuleRef
	// Companion marks a row next to a tool_call row of the same attempt.
	Companion bool
}

// RecordPolicyApproval writes the policy_decision row of an approval prompt
// or of its approval synchronously and returns its id. The row stores no
// arguments (FR-050).
func (r *Runtime) RecordPolicyApproval(in PolicyApprovalEvent, attr ActivityAttribution) (string, error) {
	if r == nil || r.activityService == nil {
		return "", ErrActivityUnavailable
	}
	s := r.activityService
	if s.storage == nil || !s.enterWrite() {
		return "", ErrActivityUnavailable
	}
	defer s.workersWG.Done()
	ref := in.Rule
	ref.ArgsComplete = false
	rec := &storage.ActivityRecord{
		Type:          storage.ActivityTypePolicyDecision,
		ServerName:    in.ServerName,
		ToolName:      in.ToolName,
		Status:        in.Status,
		Metadata:      s.withClientInfo(map[string]interface{}{"decision": in.Status, "reason": in.Message}, in.SessionID),
		SessionID:     in.SessionID,
		RequestID:     in.RequestID,
		WorkSessionID: s.resolveWorkSession(in.SessionID),
		PolicyRule:    &ref,
	}
	attr.Companion = in.Companion
	applyAttribution(rec, attr)
	if err := s.storage.SaveActivity(rec); err != nil {
		s.logger.Error("Failed to save policy approval row", zap.Error(err), zap.String("rule_id", in.Rule.RuleID))
		return "", err
	}
	payload := map[string]any{
		"id":                 rec.ID,
		"server_name":        rec.ServerName,
		"tool_name":          rec.ToolName,
		"session_id":         rec.SessionID,
		"request_id":         rec.RequestID,
		"decision":           rec.Status,
		"reason":             in.Message,
		payloadKeyPersisted:  true,
		payloadKeyPolicyRule: policyRulePayload(rec.PolicyRule),
	}
	if in.Companion {
		payload["companion"] = true
	}
	if a := attr.payload(); a != nil {
		payload[attributionPayloadKey] = a
	}
	r.publishEvent(newEvent(EventTypeActivityPolicyDecision, payload))
	return rec.ID, nil
}
