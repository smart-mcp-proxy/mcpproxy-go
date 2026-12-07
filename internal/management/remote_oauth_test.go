package management

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

type remoteReportRuntime struct {
	*mockRuntimeOperations
	rep *contracts.RemoteOAuthReport
}

func (r *remoteReportRuntime) RemoteOAuthReport() *contracts.RemoteOAuthReport { return r.rep }

// Spec 145 FR-035: the doctor section is for administrators only; actionable
// warnings become runtime warnings, informational ones stay in the section;
// a never-used remote mode adds nothing (FR-003).
func TestDoctor_RemoteOAuthSection(t *testing.T) {
	rt := &remoteReportRuntime{mockRuntimeOperations: newMockRuntime(), rep: &contracts.RemoteOAuthReport{
		Enabled: true, PublicOrigin: "https://mcp.example.com",
		Warnings: []contracts.RemoteOAuthWarning{
			{Code: contracts.RemoteOAuthWarnListenNotLoopback, Message: "listens beyond loopback"},
			{Code: contracts.RemoteOAuthWarnProfileModeOff, Message: "profile allows writes", Informational: true},
		},
	}}
	svc := NewService(rt, &config.Config{Listen: "127.0.0.1:8080"}, "", &mockEventEmitter{}, nil, zap.NewNop().Sugar())

	diag, err := svc.Doctor(auth.WithAuthContext(context.Background(), auth.AdminContext()))
	require.NoError(t, err)
	require.NotNil(t, diag.RemoteOAuth)
	assert.Contains(t, diag.RuntimeWarnings, "Remote sign-in: listens beyond loopback")
	assert.NotContains(t, diag.RuntimeWarnings, "Remote sign-in: profile allows writes")

	scoped := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "scoped", TokenPrefix: "mcp_agt_ab12", AllowedServers: []string{"a"},
		Permissions: []string{auth.PermRead},
	})
	diag, err = svc.Doctor(scoped)
	require.NoError(t, err)
	assert.Nil(t, diag.RemoteOAuth)
	assert.NotContains(t, diag.RuntimeWarnings, "Remote sign-in: listens beyond loopback")

	rt.rep = nil
	diag, err = svc.Doctor(auth.WithAuthContext(context.Background(), auth.AdminContext()))
	require.NoError(t, err)
	assert.Nil(t, diag.RemoteOAuth)
}
