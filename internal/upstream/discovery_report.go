package upstream

import (
	"context"
	"errors"
	"net"
	"strings"

	uptransport "github.com/mark3labs/mcp-go/client/transport"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
)

const (
	DiscoveryOutcomeHealthyNoDue      = "healthy_no_due"
	DiscoveryOutcomeNoEligibleServers = "no_eligible_servers"
	DiscoveryOutcomeSkippedOther      = "skipped_other"
	DiscoveryOutcomeEmptyInventory    = "empty_inventory"
	DiscoveryOutcomeCompleted         = "completed"
	DiscoveryOutcomePartialFailed     = "partial_failed"
	DiscoveryOutcomeFailed            = "failed"
)

// DiscoveryReport summarizes one tools/list sweep. It contains only low
// cardinality counters and failure classes for structured logs.
type DiscoveryReport struct {
	DueOnly         bool
	EligibleServers int
	DueServers      int
	ListedSuccess   int
	EmptySuccess    int
	FailedList      int
	SkippedNotDue   int
	SkippedOther    int
	Failures        []DiscoveryFailure
}

// DiscoveryFailure identifies a server whose tools/list failed and the low
// cardinality class used in logs and queries.
type DiscoveryFailure struct {
	Server      string
	ReasonClass string
}

// Outcome classifies the sweep for structured logging without changing the
// discovery, indexing, or stamping behavior.
func (r DiscoveryReport) Outcome() string {
	if r.FailedList > 0 && r.ListedSuccess > 0 {
		return DiscoveryOutcomePartialFailed
	}
	if r.FailedList > 0 && r.ListedSuccess == 0 {
		return DiscoveryOutcomeFailed
	}
	if r.ListedSuccess > 0 && r.EmptySuccess == r.ListedSuccess {
		return DiscoveryOutcomeEmptyInventory
	}
	if r.ListedSuccess == 0 && r.FailedList == 0 && r.EligibleServers == 0 {
		return DiscoveryOutcomeNoEligibleServers
	}
	if r.DueOnly && r.DueServers == 0 {
		if r.SkippedOther > 0 {
			return DiscoveryOutcomeSkippedOther
		}
		return DiscoveryOutcomeHealthyNoDue
	}
	return DiscoveryOutcomeCompleted
}

// Reason gives the concrete low-cardinality reason behind Outcome.
func (r DiscoveryReport) Reason() string {
	switch r.Outcome() {
	case DiscoveryOutcomeHealthyNoDue:
		return "skipped_not_due"
	case DiscoveryOutcomeNoEligibleServers:
		if r.SkippedOther > 0 {
			return "skipped_other"
		}
		return "no_eligible_servers"
	case DiscoveryOutcomeSkippedOther:
		return "skipped_other"
	case DiscoveryOutcomeEmptyInventory:
		return "empty_inventory"
	case DiscoveryOutcomeFailed:
		return "list_failed"
	case DiscoveryOutcomePartialFailed:
		return "partial_failed"
	default:
		return "tools_listed"
	}
}

func classifyDiscoveryListError(err error) string {
	if err == nil {
		return "unknown"
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}

	// Shutdown/reload cancellation is distinct from a real deadline.
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}

	// mcp-go surfaces OAuth/401 refusals as typed errors or sentinels, often
	// wrapped by the transport layer. Match them before generic text fallbacks
	// so a "transport error" wrapper does not hide the authorization class.
	if errors.Is(err, uptransport.ErrAuthorizationRequired) ||
		errors.Is(err, uptransport.ErrOAuthAuthorizationRequired) ||
		errors.Is(err, uptransport.ErrUnauthorized) {
		return "auth_rejected"
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}

	switch diagnostics.Classify(err, diagnostics.ClassifierHints{Transport: "http"}) {
	case diagnostics.HTTPUnauth, diagnostics.HTTPForbidden:
		return "auth_rejected"
	case diagnostics.HTTPTimeout, diagnostics.HTTPCanceled:
		return "timeout"
	case diagnostics.HTTPConnRefuse, diagnostics.HTTPConnReset,
		diagnostics.HTTPDNSFailed, diagnostics.HTTPTLSFailed:
		return "transport_unavailable"
	case diagnostics.HTTPServerErr, diagnostics.HTTPRateLimited,
		diagnostics.HTTPClientErr, diagnostics.HTTPNotFound, diagnostics.HTTPLegacySSE:
		return "invalid_response"
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "invalid_grant"),
		strings.Contains(msg, " 401"),
		strings.Contains(msg, " 403"),
		strings.Contains(msg, "status 401"),
		strings.Contains(msg, "status 403"):
		return "auth_rejected"
	case strings.Contains(msg, "timeout"),
		strings.Contains(msg, "timed out"),
		strings.Contains(msg, "i/o timeout"):
		return "timeout"
	// Decode/malformed-response evidence is checked before the generic
	// "transport error" wrapper, which mcp-go prepends around decode failures.
	case strings.Contains(msg, "invalid response"),
		strings.Contains(msg, "failed to decode response"),
		strings.Contains(msg, "unexpected end of json"),
		strings.Contains(msg, "invalid json"),
		strings.Contains(msg, "decode"):
		return "invalid_response"
	case strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "no such host"),
		strings.Contains(msg, "dial tcp"),
		strings.Contains(msg, "broken pipe"),
		strings.Contains(msg, "network is unreachable"),
		strings.Contains(msg, "transport error"):
		return "transport_unavailable"
	default:
		return "unknown"
	}
}
