package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOAuthRequests_ApproveSendsTypedCode(t *testing.T) {
	rec := newRESTRecorder(t, map[string]cannedResponse{
		"POST /api/v1/oauth/remote/requests/approve": okResp(`{"request_id":"h1","client_id":"chatgpt","profile":"remote-ro","eligible":true,"status":"approved"}`),
	})
	out, _, err := runCLI(t, GetOAuthCommand, "table", "requests", "approve", "--code", "K7QM-2XFD", "--request", "h1")
	require.NoError(t, err)
	assert.Contains(t, out, "Approved: chatgpt")
	body := rec.all()[0].jsonBody(t)
	assert.Equal(t, "K7QM-2XFD", body["code"])
	assert.Equal(t, "h1", body["request_id"])

	// No code: refused before any request.
	rec = newRESTRecorder(t, map[string]cannedResponse{})
	_, _, err = runCLI(t, GetOAuthCommand, "table", "requests", "approve")
	require.Error(t, err)
	assert.Empty(t, rec.all())
}

func TestOAuthRequests_WrongCodeIsAnError(t *testing.T) {
	newRESTRecorder(t, map[string]cannedResponse{
		"POST /api/v1/oauth/remote/requests/approve": refuse(http.StatusUnprocessableEntity, `{"success":false,"error":"the code does not match a pending remote sign-in request","code":"wrong_code"}`),
	})
	_, _, err := runCLI(t, GetOAuthCommand, "table", "requests", "approve", "--code", "ZZZZ-ZZZZ")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match")
}

func TestOAuthRequests_ListAndDeny(t *testing.T) {
	rec := newRESTRecorder(t, map[string]cannedResponse{
		"GET /api/v1/oauth/remote/requests":          okResp(`{"requests":[{"request_id":"h1","client_id":"chatgpt","profile":"remote-ro","eligible":false,"blocked_by":"allow_remote_off","redirect_host":"chatgpt.com","requester_address":"unknown"},{"request_id":"h2","client_id":"codex","profile":"remote-ro","eligible":true,"redirect_host":"127.0.0.1:61234","requester_address":"unknown","native":true}]}`),
		"POST /api/v1/oauth/remote/requests/h1/deny": okResp(`{"denied":true}`),
	})
	out, _, err := runCLI(t, GetOAuthCommand, "table", "requests", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "chatgpt.com")
	assert.Contains(t, out, "blocked: allow_remote_off")
	assert.Contains(t, out, "KIND")
	assert.Contains(t, out, "web connector (https allow-list)")
	assert.Contains(t, out, "desktop app (loopback return)")
	_, _, err = runCLI(t, GetOAuthCommand, "table", "requests", "deny", "h1")
	require.NoError(t, err)
	assert.Len(t, rec.all(), 2)
}

func TestOAuthRemoteClients_AddAndReset(t *testing.T) {
	rec := newRESTRecorder(t, map[string]cannedResponse{
		"POST /api/v1/oauth/remote/clients": okResp(`{"client_id":"chatgpt","profile":"remote-ro","usable":true,"resource_path":"/mcp/oauth/chatgpt"}`),
		"POST /api/v1/oauth/remote/reset":   okResp(`{"reset":true,"logins_revoked":2}`),
	})
	out, _, err := runCLI(t, GetOAuthCommand, "table", "remote", "clients", "add", "chatgpt", "--profile", "remote-ro", "--name", "ChatGPT")
	require.NoError(t, err)
	assert.Contains(t, out, "/mcp/oauth/chatgpt")
	body := rec.all()[0].jsonBody(t)
	assert.Equal(t, "chatgpt", body["client_id"])
	assert.Equal(t, "remote-ro", body["profile"])
	out, _, err = runCLI(t, GetOAuthCommand, "table", "remote", "reset")
	require.NoError(t, err)
	assert.Contains(t, out, "2 remote login(s) revoked")
}

// Spec 145 PR-3: status prints the doctor's remote sign-in section.
func TestOAuthRemote_Status(t *testing.T) {
	newRESTRecorder(t, map[string]cannedResponse{
		"GET /api/v1/oauth/remote/status": okResp(`{"enabled":false,"marker_present":true,"remote_clients":1,"warnings":[{"code":"remote_off_marker_present","message":"remote mode is off but tunnel traffic is still refused"}]}`),
	})
	out, _, err := runCLI(t, GetOAuthCommand, "table", "remote", "status")
	require.NoError(t, err)
	assert.Contains(t, out, "mcpproxy oauth remote reset")
	assert.Contains(t, out, "Remote clients: 1")
	assert.Contains(t, out, "tunnel traffic is still refused")
}

// Desktop clients: --native on add, set-native on|off later; the flag shows
// in the client view and in the request view.
func TestOAuthRemoteClients_Native(t *testing.T) {
	rec := newRESTRecorder(t, map[string]cannedResponse{
		"POST /api/v1/oauth/remote/clients":             okResp(`{"client_id":"codex","profile":"remote-ro","usable":true,"native":true,"resource_path":"/mcp/oauth/codex"}`),
		"PUT /api/v1/oauth/remote/clients/codex/native": okResp(`{"client_id":"codex","profile":"remote-ro","usable":true,"native":false,"resource_path":"/mcp/oauth/codex"}`),
		"GET /api/v1/oauth/remote/clients":              okResp(`{"clients":[{"client_id":"codex","profile":"remote-ro","usable":true,"native":true}]}`),
	})
	out, _, err := runCLI(t, GetOAuthCommand, "table", "remote", "clients", "add", "codex", "--profile", "remote-ro", "--native")
	require.NoError(t, err)
	assert.Contains(t, out, "desktop app")
	body := rec.all()[0].jsonBody(t)
	assert.Equal(t, true, body["native"])

	out, _, err = runCLI(t, GetOAuthCommand, "table", "remote", "clients", "set-native", "codex", "off")
	require.NoError(t, err)
	assert.Contains(t, out, "web connector")
	body = rec.all()[1].jsonBody(t)
	assert.Equal(t, false, body["native"])

	out, _, err = runCLI(t, GetOAuthCommand, "table", "remote", "clients", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "desktop")

	// Anything but on/off is refused before a request.
	n := len(rec.all())
	_, _, err = runCLI(t, GetOAuthCommand, "table", "remote", "clients", "set-native", "codex", "yes")
	require.Error(t, err)
	assert.Len(t, rec.all(), n)

	// Without --native the field is not sent at all.
	_, _, err = runCLI(t, GetOAuthCommand, "table", "remote", "clients", "add", "codex", "--profile", "remote-ro")
	require.NoError(t, err)
	_, sent := rec.all()[n].jsonBody(t)["native"]
	assert.False(t, sent)
}

// The address to paste into the client shows on add, show and list; without
// remote mode the CLI says why instead of printing a half-built address.
func TestOAuthRemoteClients_MCPURL(t *testing.T) {
	newRESTRecorder(t, map[string]cannedResponse{
		"POST /api/v1/oauth/remote/clients":      okResp(`{"client_id":"chatgpt","profile":"remote-ro","usable":true,"resource_path":"/mcp/oauth/chatgpt","mcp_url":"https://mcp.example.com/mcp/oauth/chatgpt"}`),
		"GET /api/v1/oauth/remote/clients":       okResp(`{"clients":[{"client_id":"chatgpt","profile":"remote-ro","usable":true,"resource_path":"/mcp/oauth/chatgpt","mcp_url":"https://mcp.example.com/mcp/oauth/chatgpt"},{"client_id":"codex","profile":"remote-ro","usable":false,"blocked_by":"remote_disabled","resource_path":"/mcp/oauth/codex"}]}`),
		"GET /api/v1/oauth/remote/clients/codex": okResp(`{"client_id":"codex","profile":"remote-ro","usable":false,"blocked_by":"remote_disabled","resource_path":"/mcp/oauth/codex"}`),
	})
	out, _, err := runCLI(t, GetOAuthCommand, "table", "remote", "clients", "add", "chatgpt", "--profile", "remote-ro")
	require.NoError(t, err)
	assert.Contains(t, out, "https://mcp.example.com/mcp/oauth/chatgpt")

	out, _, err = runCLI(t, GetOAuthCommand, "table", "remote", "clients", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "URL")
	assert.Contains(t, out, "https://mcp.example.com/mcp/oauth/chatgpt")
	assert.Contains(t, out, "remote mode off")

	out, _, err = runCLI(t, GetOAuthCommand, "table", "remote", "clients", "show", "codex")
	require.NoError(t, err)
	assert.Contains(t, out, "/mcp/oauth/codex")
	assert.Contains(t, out, "remote mode off")
	assert.NotContains(t, out, "https://")

	out, _, err = runCLI(t, GetOAuthCommand, "json", "remote", "clients", "list")
	require.NoError(t, err)
	assert.Contains(t, out, `"mcp_url"`)
}
