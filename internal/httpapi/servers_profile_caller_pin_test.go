package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/management"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 109-l P11 / issue #1437 item 1: GET /servers?profile=<viewed> by a
// caller pinned to a narrower profile must agree with GET /tools?profile=<viewed>
// for the SAME caller: a server outside the caller's own pin disappears, and a
// row's tool_count counts only tools both profiles admit.

var callerPinTools = map[string][]string{
	"github":     {"read_issue", "write_issue"},
	"notion":     {"read_page", "read_db"},
	"filesystem": {"write_file"},
}

type allowAllEvaluator struct{}

func (allowAllEvaluator) Evaluate(_, _ string) profile.AccessVerdict {
	return profile.AccessVerdict{Visible: true, Callable: true}
}

type callerPinMgmt struct {
	*scopeMgmtService
}

func (callerPinMgmt) GetServerTools(_ context.Context, name string) ([]map[string]interface{}, error) {
	return callerPinToolRows(name), nil
}

func callerPinToolRows(name string) []map[string]interface{} {
	var rows []map[string]interface{}
	for _, tool := range callerPinTools[name] {
		rows = append(rows, map[string]interface{}{"name": tool, "server_name": name, "description": tool})
	}
	return rows
}

// callerPinController serves three servers and a caller pinned to
// work-readonly (github read_* tools only).
type callerPinController struct {
	scopeController
	approvals []*storage.ToolApprovalRecord
}

func (c *callerPinController) GetManagementService() management.Service {
	if !c.withManagement {
		return nil
	}
	return callerPinMgmt{&scopeMgmtService{servers: c.servers}}
}

func (c *callerPinController) GetServerTools(name string) ([]map[string]interface{}, error) {
	return callerPinToolRows(name), nil
}

func (c *callerPinController) ResolveViewAs(profile.AccessSubject) (ViewAsEvaluator, error) {
	return allowAllEvaluator{}, nil
}

func (c *callerPinController) ToolAllowedByProfile(ctx context.Context, serverName, toolName string) bool {
	ac := auth.AuthContextFromContext(ctx)
	if ac == nil || ac.IsAdmin() || ac.ProfilePin == "" {
		return true
	}
	return serverName == "github" && strings.HasPrefix(toolName, "read_")
}

func (c *callerPinController) SearchToolsForProfile(context.Context, string, int, func(string) bool) ([]map[string]interface{}, bool, error) {
	return nil, false, nil
}

func callerPinServer(t *testing.T, withManagement bool) (*Server, string) {
	t.Helper()
	cfg := &config.Config{
		Listen: "127.0.0.1:8080",
		APIKey: scopeAdminAPIKey,
		Servers: []*config.ServerConfig{
			{Name: "github", Enabled: true}, {Name: "notion", Enabled: true}, {Name: "filesystem", Enabled: true},
		},
		Profiles: []config.ProfileConfig{
			{Name: "work-readonly", Servers: []string{"github"}},
			{Name: "work-full", Servers: []string{"github", "notion", "filesystem"}},
		},
	}
	servers := []contracts.Server{
		{ID: "github", Name: "github", Enabled: true, Connected: true, ToolCount: 2},
		{ID: "notion", Name: "notion", Enabled: true, Connected: true, ToolCount: 2},
		{ID: "filesystem", Name: "filesystem", Enabled: true, Connected: true, ToolCount: 1},
	}
	ctrl := &callerPinController{scopeController: scopeController{cfg: cfg, servers: servers, withManagement: withManagement}}

	rawToken, err := auth.GenerateToken()
	require.NoError(t, err)
	tmpDir := t.TempDir()
	_, err = auth.GetOrCreateHMACKey(tmpDir)
	require.NoError(t, err)
	agent := &auth.AgentToken{
		Name: "ro-bot", TokenPrefix: auth.TokenPrefix(rawToken), AllowedServers: []string{"*"},
		Permissions: []string{auth.PermRead}, ProfilePin: "work-readonly",
		ExpiresAt: time.Now().Add(time.Hour), CreatedAt: time.Now(),
	}
	store := &testTokenStore{validateFunc: func(token string, _ []byte) (*auth.AgentToken, error) {
		if token == rawToken {
			return agent, nil
		}
		return nil, fmt.Errorf("token not found")
	}}
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	srv.SetTokenStore(store, tmpDir)
	return srv, rawToken
}

func callerPinGet(t *testing.T, srv *Server, path, key string) map[string]interface{} {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
	req.Header.Set("X-API-Key", key)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var env struct {
		Data map[string]interface{} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	return env.Data
}

func serverRows(data map[string]interface{}) map[string]float64 {
	out := map[string]float64{}
	rows, _ := data["servers"].([]interface{})
	for _, r := range rows {
		m := r.(map[string]interface{})
		count, _ := m["tool_count"].(float64)
		out[m["name"].(string)] = count
	}
	return out
}

func TestServersProfileCallerPin(t *testing.T) {
	for _, branch := range []struct {
		name           string
		withManagement bool
	}{{"management service", true}, {"legacy fallback", false}} {
		t.Run(branch.name, func(t *testing.T) {
			srv, token := callerPinServer(t, branch.withManagement)

			// Spec 118 FR-012 (supersedes the #1437 reading): a pinned caller
			// may name only its own pin on ?profile=; a wider profile answers
			// the same non-disclosing 404 an unknown one does, even though it
			// contains a server the caller may see.
			wide := scopeGet(t, srv, "/api/v1/servers?profile=work-full", token)
			assert.Equal(t, http.StatusNotFound, wide.Code, wide.Body.String())
			assert.Equal(t, http.StatusNotFound, scopeGet(t, srv, "/api/v1/tools?profile=work-full", token).Code)

			rows := serverRows(callerPinGet(t, srv, "/api/v1/servers?profile=work-readonly", token))
			assert.Equal(t, map[string]float64{"github": 1}, rows,
				"notion and filesystem are outside the caller's own pin; github counts only read_* tools")

			// /servers and /tools must agree for the same caller.
			tools := callerPinGet(t, srv, "/api/v1/tools?profile=work-readonly", token)
			githubRows := 0
			for _, tr := range tools["tools"].([]interface{}) {
				if tr.(map[string]interface{})["server"] == "github" || tr.(map[string]interface{})["server_name"] == "github" {
					githubRows++
				}
			}
			assert.Equal(t, githubRows, int(rows["github"]), "tool_count equals the GET /tools github row count")

			stats := callerPinGet(t, srv, "/api/v1/servers?profile=work-readonly", token)["stats"].(map[string]interface{})
			assert.Equal(t, float64(1), stats["total_servers"])
			assert.Equal(t, float64(1), stats["total_tools"])

			// The administrator path is unchanged: every viewed-profile server and tool.
			admin := serverRows(callerPinGet(t, srv, "/api/v1/servers?profile=work-full", scopeAdminAPIKey))
			assert.Equal(t, map[string]float64{"github": 2, "notion": 2, "filesystem": 1}, admin)
		})
	}
}

// Issue #1682: a bare GET /servers (no ?profile=) by a profile-pinned token must
// be held to the caller's own pin, as GET /tools is. Before the fix the token's
// AllowedServers ("*") was the only gate, so every configured server listed.
func TestServersBareListHeldToCallerPin(t *testing.T) {
	for _, branch := range []struct {
		name           string
		withManagement bool
	}{{"management service", true}, {"legacy fallback", false}} {
		t.Run(branch.name, func(t *testing.T) {
			srv, token := callerPinServer(t, branch.withManagement)

			data := callerPinGet(t, srv, "/api/v1/servers", token)
			assert.Equal(t, map[string]float64{"github": 1}, serverRows(data),
				"notion and filesystem are outside the caller's pin; github counts only read_* tools")

			stats := data["stats"].(map[string]interface{})
			assert.Equal(t, float64(1), stats["total_servers"], "stats must narrow with the list")
			assert.Equal(t, float64(1), stats["total_tools"])

			// Bare listing equals the listing the same caller gets for its own pin.
			own := serverRows(callerPinGet(t, srv, "/api/v1/servers?profile=work-readonly", token))
			assert.Equal(t, own, serverRows(data))

			// The administrator path is unchanged.
			admin := serverRows(callerPinGet(t, srv, "/api/v1/servers", scopeAdminAPIKey))
			assert.Len(t, admin, 3, "an administrator still lists every configured server")
		})
	}
}

func (c *callerPinController) ListToolApprovals(name string) ([]*storage.ToolApprovalRecord, error) {
	var out []*storage.ToolApprovalRecord
	for _, rec := range c.approvals {
		if rec.ServerName == name {
			out = append(out, rec)
		}
	}
	return out, nil
}

func (c *callerPinController) DiscoveredToolNames(name string) (map[string]bool, bool) {
	names := map[string]bool{}
	for _, tool := range callerPinTools[name] {
		names[tool] = true
	}
	return names, true
}

// Issue #2490: the quarantine block of a pinned caller counts only tools its
// profile admits (read_* on github), on REST and in the servers.changed embed.
func TestServersQuarantineCountsHeldToCallerPin(t *testing.T) {
	approvals := []*storage.ToolApprovalRecord{
		{ServerName: "github", ToolName: "read_issue", Disabled: true, Status: storage.ToolApprovalStatusApproved},
		{ServerName: "github", ToolName: "write_issue", Disabled: true, Status: storage.ToolApprovalStatusChanged},
		{ServerName: "github", ToolName: "write_new", Status: storage.ToolApprovalStatusPending},
	}
	for _, branch := range []struct {
		name           string
		withManagement bool
	}{{"management service", true}, {"legacy fallback", false}} {
		t.Run(branch.name, func(t *testing.T) {
			srv, token := callerPinServer(t, branch.withManagement)
			ctrl := srv.controller.(*callerPinController)
			ctrl.approvals = approvals
			quarantine := func(key string) interface{} {
				rows := callerPinGet(t, srv, "/api/v1/servers", key)["servers"].([]interface{})
				for _, r := range rows {
					if m := r.(map[string]interface{}); m["name"] == "github" {
						return m["quarantine"]
					}
				}
				t.Fatal("github row missing")
				return nil
			}
			assert.Equal(t, map[string]interface{}{"pending_count": 0.0, "changed_count": 0.0, "blocked_count": 1.0}, quarantine(token))
			assert.Equal(t, map[string]interface{}{"pending_count": 1.0, "changed_count": 1.0, "blocked_count": 2.0}, quarantine(scopeAdminAPIKey))

			ctrl.approvals = approvals[1:]
			assert.Nil(t, quarantine(token), "counts of tools outside the pin must not leave an empty block behind")
		})
	}

	t.Run("servers.changed embed", func(t *testing.T) {
		srv, _ := callerPinServer(t, true)
		ctrl := srv.controller.(*callerPinController)
		ctrl.approvals = approvals
		shared := []contracts.Server{{
			Name: "github", Enabled: true, Connected: true, ToolCount: 2,
			Quarantine: &contracts.QuarantineStats{PendingCount: 1, ChangedCount: 1, BlockedCount: 2},
		}}
		evt := internalRuntime.Event{Type: internalRuntime.EventTypeServersChanged, Payload: map[string]any{
			"reason": "tools_changed", "servers": shared, "stats": &contracts.ServerStats{TotalServers: 1, TotalTools: 2},
		}}
		ctx := auth.WithAuthContext(context.Background(), &auth.AuthContext{
			Type: auth.AuthTypeAgent, AgentName: "ro-bot", AllowedServers: []string{"github"},
			Permissions: []string{auth.PermRead}, ProfilePin: "work-readonly",
		})
		out := srv.renderEventPayloadForCaller(ctx, evt)
		rows := out["servers"].([]contracts.Server)
		require.Len(t, rows, 1)
		assert.Equal(t, 1, rows[0].ToolCount, "the embed must agree with GET /servers")
		assert.Equal(t, &contracts.QuarantineStats{BlockedCount: 1}, rows[0].Quarantine)
		assert.Equal(t, 1, out["stats"].(*contracts.ServerStats).TotalTools)
		assert.Equal(t, 2, shared[0].Quarantine.BlockedCount, "the shared payload must not be edited")
		assert.Equal(t, 2, shared[0].ToolCount)
	})
}

// Only a pin narrows the counts: an administrator and an unpinned --servers
// token read the same numbers as before, on REST and in the embed.
func TestServersQuarantineCountsUnchangedWithoutPin(t *testing.T) {
	f := pinBoundaryServer(t, true)
	f.ctrl.approvals = []*storage.ToolApprovalRecord{
		{ServerName: "github", ToolName: "read_issue", Disabled: true, Status: storage.ToolApprovalStatusApproved},
		{ServerName: "github", ToolName: "write_issue", Disabled: true, Status: storage.ToolApprovalStatusChanged},
		{ServerName: "github", ToolName: "write_new", Status: storage.ToolApprovalStatusPending},
	}
	for name, key := range map[string]string{"admin": scopeAdminAPIKey, "unpinned token": f.legacy} {
		row := callerPinGet(t, f.srv, "/api/v1/servers", key)["servers"].([]interface{})[0].(map[string]interface{})
		require.Equal(t, "github", row["name"], name)
		assert.Equal(t, 2.0, row["tool_count"], name)
		assert.Equal(t, map[string]interface{}{"pending_count": 1.0, "changed_count": 1.0, "blocked_count": 2.0}, row["quarantine"], name)
	}

	embed := []contracts.Server{{
		Name: "github", Enabled: true, Connected: true, ToolCount: 2,
		Quarantine: &contracts.QuarantineStats{PendingCount: 1, ChangedCount: 1, BlockedCount: 2},
	}}
	evt := internalRuntime.Event{Type: internalRuntime.EventTypeServersChanged, Payload: map[string]any{"servers": embed}}
	for name, ac := range map[string]*auth.AuthContext{
		"admin":          auth.AdminContext(),
		"unpinned token": {Type: auth.AuthTypeAgent, AgentName: "legacy", AllowedServers: []string{"github"}, Permissions: []string{auth.PermRead}},
	} {
		out := f.srv.renderEventPayloadForCaller(auth.WithAuthContext(context.Background(), ac), evt)
		assert.Equal(t, embed, out["servers"], name)
	}
}
