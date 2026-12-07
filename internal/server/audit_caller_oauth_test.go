package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// Spec 145 FR-033: audit lines caused by a remote browser-login token use
// caller kind oauth keyed by grant id; a loopback browser login (Spec 132)
// keeps its agent_token kind.
func TestAuditCaller_RemoteTokenIsOAuthKind(t *testing.T) {
	ac := auth.ClientAuthContext(auth.ClientIdentity{
		ClientID: "rc_abc", AgentName: auth.RemoteClientTokenName("rc_abc"),
		ProfilePin: "phone", ProfileMode: auth.ProfileModeLocked,
		CredentialKind: auth.CredentialKindOAuth, GrantID: "G1234567890abcdefghijk",
		TokenPrefix: "mcp_rat_ab12", TokenGeneration: "G1234567890abcdefghijk",
	})
	ac.Remote = true
	c := auditCallerFromAuthContext(context.Background(), ac)
	assert.Equal(t, "oauth", c.Kind)
	assert.Equal(t, "G1234567890abcdefghijk", c.GrantID)
	assert.Equal(t, "mcp_rat_ab12", c.TokenPrefix)
	assert.Equal(t, "phone", c.ProfilePin)
	assert.Empty(t, c.UserID)

	ac.Remote = false
	c = auditCallerFromAuthContext(context.Background(), ac)
	assert.Equal(t, "agent_token", c.Kind)
	assert.Empty(t, c.GrantID)
}
