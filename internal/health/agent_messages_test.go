package health

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server/tokens"
)

// Spec 128 FR-010, SC-003: a new display status needs an agent sentence, short
// enough that a list of 20 stays cheap.
func TestAgentMessages_CoverTheDisplayVocabulary(t *testing.T) {
	tok, err := tokens.NewTokenizer("cl100k_base", zap.NewNop().Sugar(), true)
	require.NoError(t, err)

	for _, status := range StatusOrder {
		msg, ok := AgentMessages[status]
		if status == StatusReady {
			assert.False(t, ok, "a ready server is never reported")
			continue
		}
		require.True(t, ok, "status %q has no agent message", status)
		assert.LessOrEqual(t, len(strings.Fields(msg)), 20, status)

		entry, err := json.Marshal(map[string]string{"server": "github-enterprise", "status": status, "message": msg})
		require.NoError(t, err)
		n, err := tok.CountTokens(string(entry))
		require.NoError(t, err)
		assert.LessOrEqual(t, n, 40, "%s: %s", status, entry)
	}
	assert.Len(t, AgentMessages, len(StatusOrder)-1, "a message for an unknown status")

	assert.Equal(t, "Ask the user to sign in to this server in MCPProxy.", AgentMessages[StatusSignInRequired])
	assert.Equal(t, "This server is turned off in MCPProxy.", AgentMessages[StatusDisabled])
}
