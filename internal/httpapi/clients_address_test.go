//go:build !server

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func clientAddressServer() (*Server, *clientPresenceController) {
	at := time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	fwd := clientaddr.Info{Kind: clientaddr.KindForwarded, Address: "203.0.113.7", Header: "CF-Connecting-IP"}
	lan := clientaddr.Info{Kind: clientaddr.KindNetwork, Address: "192.168.1.20"}
	ctrl := &clientPresenceController{
		state: &storage.OnboardingState{
			ClientLastSeen: map[string]time.Time{"cursor": at, "openai-mcp": at},
			ClientLastFrom: map[string]storage.ClientAddressSighting{
				"cursor":     {Info: clientaddr.Info{Kind: clientaddr.KindLocal}, At: at},
				"openai-mcp": {Info: fwd, At: at},
			},
		},
		sessions: []*contracts.MCPSession{
			// Newer than the stored sighting: wins.
			{ID: "new", ClientName: "cursor", Status: "active", StartTime: at, LastActivity: at.Add(time.Minute), From: &lan},
			// Older: does not.
			{ID: "old", ClientName: "cursor", Status: "closed", StartTime: at.Add(-time.Hour), LastActivity: at.Add(-time.Hour), From: &fwd},
			{ID: "none", ClientName: "legacy-client", Status: "closed", StartTime: at, LastActivity: at},
		},
	}
	return NewServer(ctrl, zap.NewNop().Sugar(), nil), ctrl
}

func getAsAdmin(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-API-Key", "clients-admin-key")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return rec
}

// Spec 145 FR-055: the newest sighting's address is on the row, each session
// carries its own, and a row without one has no field.
func TestClients_ShowWhereTheyConnectFrom(t *testing.T) {
	srv, _ := clientAddressServer()
	byName := map[string]map[string]any{}
	for _, raw := range successData(t, getAsAdmin(t, srv, "/api/v1/clients"))["clients"].([]any) {
		row := raw.(map[string]any)
		byName[row["display_name"].(string)] = row
	}
	require.Equal(t, map[string]any{"kind": "network", "address": "192.168.1.20"}, byName["Cursor"]["from"])
	require.Equal(t, map[string]any{"kind": "forwarded", "address": "203.0.113.7", "header": "CF-Connecting-IP"}, byName["openai-mcp"]["from"])
	require.NotContains(t, byName["legacy-client"], "from")

	detail := successData(t, getAsAdmin(t, srv, "/api/v1/clients/cursor"))
	sessions := detail["sessions"].([]any)
	require.Len(t, sessions, 2)
	require.Equal(t, "network", sessions[0].(map[string]any)["from"].(map[string]any)["kind"])
	require.Equal(t, "forwarded", sessions[1].(map[string]any)["from"].(map[string]any)["kind"])
}

func TestOnboardingDocumentLeavesClientAddressesOut(t *testing.T) {
	srv, ctrl := clientAddressServer()
	rec := getAsAdmin(t, srv, "/api/v1/onboarding/state")
	require.NotContains(t, rec.Body.String(), "203.0.113.7")
	require.NotContains(t, rec.Body.String(), "client_last_from")
	require.NotEmpty(t, ctrl.state.ClientLastFrom, "the stored record is untouched")
}
