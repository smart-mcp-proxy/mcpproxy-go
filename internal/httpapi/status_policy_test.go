package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// policyStatusController adds the runtime's policy health to the scope fixture.
type policyStatusController struct {
	*scopeController
	health internalRuntime.PolicyHealth
}

func (c *policyStatusController) PolicyHealth() internalRuntime.PolicyHealth { return c.health }

// T033: /status carries the Spec 149 policy block in every state.
func TestStatus_PolicyBlock(t *testing.T) {
	for _, state := range []string{
		internalRuntime.PolicyStateOK,
		internalRuntime.PolicyStateInvalidFile,
		internalRuntime.PolicyStateConflictFile,
		internalRuntime.PolicyStateMirrorEdited,
		internalRuntime.PolicyStateNoPolicy,
	} {
		t.Run(state, func(t *testing.T) {
			ctrl := &policyStatusController{
				scopeController: &scopeController{cfg: scopeFixtureConfig(false), servers: scopeFixtureServers(), withManagement: true},
				health: internalRuntime.PolicyHealth{State: state, Revision: 7, Error: "detail", Path: "/x/policy.yaml",
					ConflictFile: map[bool]string{true: "/x/policy.yaml.conflict-1"}[state == internalRuntime.PolicyStateConflictFile]},
			}
			srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
			rec := scopeGet(t, srv, "/api/v1/status", scopeAdminAPIKey)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var body struct {
				Data struct {
					Policy map[string]any `json:"policy"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			p := body.Data.Policy
			require.NotNil(t, p, rec.Body.String())
			assert.Equal(t, state, p["state"])
			assert.EqualValues(t, 7, p["revision"])
			assert.Equal(t, "detail", p["error"])
			assert.Equal(t, "/x/policy.yaml", p["path"])
		})
	}
}
