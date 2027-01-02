package health

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Spec 135 contracts/diagnostics-codes.md: a changed authorization server is
// red, says so, and offers a sign-in, or the configuration when the refused
// credential is a configured one.
func TestOAuthIssuerChanged(t *testing.T) {
	const sentence = "MCPX_OAUTH_ISSUER_CHANGED: this server now uses a different authorization server (https://a.example → https://b.example). "
	const login = sentence + "Sign in again to use it."
	const configure = sentence + "The configured client credentials belong to the old one. Update them for the new server, or revert the upstream."
	for _, tc := range []struct{ text, action string }{{login, ActionLogin}, {configure, ActionConfigure}} {
		pending := "OAuth authentication required for s: " + tc.text + " login available via Web UI"
		for name, in := range map[string]HealthCalculatorInput{
			"pending":        {State: "pending auth", OAuthRequired: true, LastError: pending},
			"error":          {State: "error", OAuthRequired: true, LastError: pending},
			"disconnected":   {State: "disconnected", OAuthRequired: true, LastError: pending},
			"quarantined":    {State: "pending auth", Quarantined: true, OAuthRequired: true, LastError: pending},
			"refresh failed": {State: "connected", Connected: true, OAuthRequired: true, OAuthStatus: "authenticated", RefreshState: RefreshStateFailed, RefreshLastError: tc.text},
			"expired":        {State: "connected", Connected: true, OAuthRequired: true, OAuthStatus: "expired", RefreshState: RefreshStateFailed, RefreshLastError: tc.text},
		} {
			in.Enabled = true
			hs := CalculateHealth(in, nil)
			assert.Equal(t, LevelUnhealthy, hs.Level, name)
			assert.Equal(t, tc.action, hs.Action, name)
			assert.Equal(t, "Authorization server changed", hs.Summary, name)
			assert.Contains(t, hs.Detail, "https://a.example → https://b.example", name)
		}
	}
	hs := CalculateHealth(HealthCalculatorInput{Enabled: true, State: "error", LastError: "provider says MCPX_OAUTH_ISSUER_CHANGED"}, nil)
	assert.NotEqual(t, "Authorization server changed", hs.Summary)
}
