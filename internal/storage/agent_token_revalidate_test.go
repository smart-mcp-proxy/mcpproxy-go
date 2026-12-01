package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 139 PR-2: a long-lived MCP listener re-validates the credential it was
// registered with before each notification. The live record must still hold
// the secret that authenticated (same generation), not be revoked or
// expired, and pass the same checks ValidateAgentToken applies.
func TestRevalidateAgentToken(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()

	tok, raw := makeTestToken("ci")
	require.NoError(t, m.CreateAgentToken(tok, raw, testHMACKey))
	validated, err := m.ValidateAgentToken(raw, testHMACKey)
	require.NoError(t, err)
	gen := validated.MatchedGeneration
	require.NotEmpty(t, gen)

	got, err := m.RevalidateAgentToken("", "ci", gen)
	require.NoError(t, err)
	assert.Equal(t, "ci", got.Name)
	assert.Equal(t, gen, got.MatchedGeneration)

	_, err = m.RevalidateAgentToken("", "ci", "000000000000000000000000")
	assert.Error(t, err, "another secret's generation is not this credential")
	_, err = m.RevalidateAgentToken("", "nope", gen)
	assert.Error(t, err)
	_, err = m.RevalidateAgentToken("", "ci", "")
	assert.Error(t, err)

	_, newRaw := makeTestToken("x")
	_, err = m.RegenerateAgentToken("ci", newRaw, testHMACKey)
	require.NoError(t, err)
	_, err = m.RevalidateAgentToken("", "ci", gen)
	assert.Error(t, err, "a regenerated token no longer holds the old secret")

	tok2, raw2 := makeTestToken("ops")
	require.NoError(t, m.CreateAgentToken(tok2, raw2, testHMACKey))
	v2, err := m.ValidateAgentToken(raw2, testHMACKey)
	require.NoError(t, err)
	require.NoError(t, m.RevokeAgentToken("ops"))
	_, err = m.RevalidateAgentToken("", "ops", v2.MatchedGeneration)
	assert.Error(t, err, "a revoked token is refused")
}

// The kind that authenticated must still be the record's kind.
func TestRevalidateAgentToken_KindMustMatch(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	tok, raw := makeTestToken("ci")
	require.NoError(t, m.CreateAgentToken(tok, raw, testHMACKey))
	v, err := m.ValidateAgentToken(raw, testHMACKey)
	require.NoError(t, err)
	_, err = m.RevalidateAgentTokenKind("", "ci", v.MatchedGeneration, "client")
	assert.Error(t, err)
	_, err = m.RevalidateAgentTokenKind("", "ci", v.MatchedGeneration, "agent")
	assert.NoError(t, err)
}
