package httpapi

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-013a/FR-013c at the route: an administrator's review carries
// the pending, approved and invalid title text, the evidence, the rv3
// fingerprint and title_approvable; an agent token gets the emitted
// annotations.title and title_pending only.
func TestServerReviewRoute_ScopedCallerGetsNoTitleReviewFields(t *testing.T) {
	cfg := scopeFixtureConfig(false)
	cfg.Servers = nil
	ctrl := &reviewRedactionController{
		scopeController: scopeController{cfg: cfg, servers: []contracts.Server{{ID: "alpha", Name: "alpha", Protocol: "stdio"}}},
		review: &internalRuntime.ServerReview{
			Server: internalRuntime.ReviewServer{Name: "alpha", Transport: "stdio"},
			Tools: []internalRuntime.ReviewTool{{
				Name:                      "create",
				Annotations:               &config.ToolAnnotations{Title: "Emitted annotation"},
				CurrentHash:               "rv3-0123456789abcdef",
				Title:                     "Emitted top",
				TitlePending:              true,
				TitleApprovable:           true,
				TitleApprovableWithServer: true,
				ApprovedTitle:             "Approved top",
				PendingTitle:              "Pending top",
				TitleEvidence:             &storage.TitleHoldEvidence{Reason: "manual"},
				PendingAnnotationsTitle:   "Pending annotation",
				ApprovedAnnotationsTitle:  "Approved annotation",
				AnnotationsTitleInvalid:   &storage.TitleInvalid{Reason: "control", Preview: "Invalid preview"},
			}},
		},
	}
	srv, token := scopedAgentServer(t, ctrl, []string{"alpha"})
	adminOnly := []string{"Emitted top", "Approved top", "Pending top", "Pending annotation", "Approved annotation", "Invalid preview", "rv3-0123456789abcdef", "title_approvable", "title_evidence"}

	admin := scopeGet(t, srv, "/api/v1/servers/alpha/review", scopeAdminAPIKey)
	require.Equal(t, http.StatusOK, admin.Code, admin.Body.String())
	for _, marker := range adminOnly {
		require.Contains(t, admin.Body.String(), marker, "administrator sees %s", marker)
	}

	scoped := scopeGet(t, srv, "/api/v1/servers/alpha/review", token)
	require.Equal(t, http.StatusOK, scoped.Code, scoped.Body.String())
	for _, marker := range adminOnly {
		require.NotContains(t, scoped.Body.String(), marker, "agent token must not see %s", marker)
	}
	require.Contains(t, scoped.Body.String(), "Emitted annotation")
	require.Contains(t, scoped.Body.String(), `"title_pending":true`)
}
