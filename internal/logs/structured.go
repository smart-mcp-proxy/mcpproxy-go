package logs

import "go.uber.org/zap"

// Structured log taxonomy for issue #2434.
//
// These event/category/outcome values are operator-facing query vocabulary
// (Loki LogQL). They are low-cardinality only: never put IDs, IP addresses,
// request bodies, tokens, tool arguments or free-form upstream text in these
// fields. Such values stay in the existing message/field values, which are
// scrubbed and bounded at the producer.
const (
	FieldEvent    = "event"
	FieldCategory = "category"
	FieldOutcome  = "outcome"
	FieldReason   = "reason"
)

const (
	// EventDiscoverySweep is one periodic tools/list sweep summary.
	EventDiscoverySweep = "discovery_sweep"
	// EventRemoteRequestRefused is one refused remote request or sign-in.
	EventRemoteRequestRefused = "remote_request_refused"
	// EventRemoteRequestSummary is the bounded suppression/overflow summary.
	EventRemoteRequestSummary = "remote_request_refused_summary"
	// EventOAuthRefreshFailed is a failed upstream OAuth token refresh/exchange.
	EventOAuthRefreshFailed = "oauth_refresh_failed"
	// EventUpstreamStderr is one raw child-process stderr line.
	EventUpstreamStderr = "upstream_stderr"
)

const (
	// CategoryDiscovery covers discovery sweep reports.
	CategoryDiscovery = "discovery"
	// CategorySecurityAuth covers authentication/authorization refusals and
	// OAuth grant failures.
	CategorySecurityAuth = "security_auth"
	// CategorySecurityRateLimit covers concurrency/rate-limit sheds.
	CategorySecurityRateLimit = "security_rate_limit"
	// CategoryUpstreamChildOutput covers raw output emitted by a child process.
	CategoryUpstreamChildOutput = "upstream_child_output"
	// CategoryProxyOperation covers proxy-side operational failures. Tool-call
	// outcomes additionally carry error_class/fault_domain in audit/activity.
	CategoryProxyOperation = "proxy_operation"
)

const (
	OutcomeRefused           = "refused"
	OutcomeSuppressedSummary = "suppressed_summary"
	OutcomeRefreshRejected   = "refresh_rejected"
	OutcomeStderr            = "stderr"
)

// StructuredEventField builds the event field.
func StructuredEventField(event string) zap.Field {
	return zap.String(FieldEvent, event)
}

// StructuredCategoryField builds the category field.
func StructuredCategoryField(category string) zap.Field {
	return zap.String(FieldCategory, category)
}

// StructuredOutcomeField builds the outcome field.
func StructuredOutcomeField(outcome string) zap.Field {
	return zap.String(FieldOutcome, outcome)
}
