package management

import "github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"

// RemoteOAuthReportOperations is the optional runtime surface behind the
// doctor's remote sign-in section (Spec 145 FR-035).
type RemoteOAuthReportOperations interface {
	// RemoteOAuthReport returns nil while remote mode is off and was never
	// used (FR-003).
	RemoteOAuthReport() *contracts.RemoteOAuthReport
}

// remoteOAuthWarningLine is the runtime-warning line of one actionable
// remote sign-in warning; informational ones stay in the section only.
func remoteOAuthWarningLine(w contracts.RemoteOAuthWarning) string {
	return "Remote sign-in: " + w.Message
}
