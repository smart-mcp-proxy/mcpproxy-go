package health

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Spec 135 FR-006: refused metadata asks for configuration, never a login
// (which would meet the same document).
func TestOAuthMetadataRefusal_NeedsConfiguration(t *testing.T) {
	const refusal = "failed to create OAuth config: MCPX_OAUTH_METADATA_ISSUER_MISMATCH: the authorization server metadata could not be confirmed as coming from https://as.example: the metadata names another issuer"
	for _, quarantined := range []bool{false, true} {
		for _, state := range []string{"error", "disconnected"} {
			hs := CalculateHealth(HealthCalculatorInput{Enabled: true, Quarantined: quarantined, State: state, OAuthRequired: true, LastError: refusal}, nil)
			assert.Equal(t, LevelUnhealthy, hs.Level)
			assert.Equal(t, ActionConfigure, hs.Action)
			assert.Equal(t, refusal, hs.Detail)
		}
	}
	hs := CalculateHealth(HealthCalculatorInput{Enabled: true, State: "error", LastError: "provider says MCPX_OAUTH_METADATA_ISSUER_MISMATCH"}, nil)
	assert.NotEqual(t, ActionConfigure, hs.Action)
}
