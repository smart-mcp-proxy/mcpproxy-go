//go:build !server

package server

// Spec 133: a client's profile binding changes, one client.bind line per
// client whose binding moved.

import (
	"context"
	"net/http"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/require"
)

func TestAdminActionDoors_ClientBind(t *testing.T) {
	e := newAdminE2E(t)
	seen := 0
	refs := map[string]string{}
	mint := func(id string) {
		t.Helper()
		code, body := e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": id, "profile": "ro"})
		require.Less(t, code, 300, string(body))
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1)
		refs[id] = lines[0]["target"].(map[string]interface{})["ref"].(string)
	}
	// bound checks one client.bind line of an id an administrator typed.
	bound := func(l map[string]interface{}, id string, fields ...string) {
		t.Helper()
		require.Equal(t, "client.bind", l["action"])
		require.Equal(t, map[string]interface{}{"kind": "client", "name": id, "ref": refs[id]}, l["target"])
		ch := auditChanges(l)
		require.Len(t, ch, len(fields))
		for _, f := range fields {
			require.Equal(t, "value", ch[f]["withheld"], f)
		}
	}
	mint("box-a")
	mint("box-b")

	code, body := e.rest(http.MethodPut, "/api/v1/clients/box-a/binding", "req-b1", map[string]any{"profile": "ro", "mode": "switchable"})
	require.Less(t, code, 300, string(body))
	lines := e.adminLines(&seen)
	require.Len(t, lines, 1)
	bound(lines[0], "box-a", "/profile_mode")
	require.Equal(t, "req-b1", lines[0]["request_id"])
	code, _ = e.rest(http.MethodPut, "/api/v1/clients/box-a/binding", "", map[string]any{"profile": "ro", "mode": "switchable"})
	require.Less(t, code, 300)
	require.Empty(t, e.adminLines(&seen), "the same binding again changes nothing")
	code, _ = e.rest(http.MethodPut, "/api/v1/clients/box-a/binding", "", map[string]any{"profile": "no-such-profile"})
	require.GreaterOrEqual(t, code, 400)
	require.Empty(t, e.adminLines(&seen), "refused")

	// Bulk assign: one line per client that moved.
	code, body = e.rest(http.MethodPost, "/api/v1/clients/bulk-assign", "req-b2", map[string]any{"from_profile": "ro", "to_profile": "", "mode": "switchable"})
	require.Less(t, code, 300, string(body))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 2)
	bound(lines[0], "box-a", "/profile_pin")
	bound(lines[1], "box-b", "/profile_pin", "/profile_mode")
	require.Equal(t, "req-b2", lines[0]["request_id"])
	require.Equal(t, "req-b2", lines[1]["request_id"])

	// MCP profiles assign with a policy in force stores a proposal: nothing
	// changed yet, so there is no line.
	tr, err := transport.NewStreamableHTTP(e.base+"/mcp", transport.WithHTTPHeaders(map[string]string{"X-API-Key": adminE2EAPIKey}))
	require.NoError(t, err)
	c := client.NewClient(tr)
	e.env.ConnectClient(c)
	t.Cleanup(func() { _ = c.Close() })
	res, err := c.CallTool(context.Background(), callReq("profiles", map[string]any{"operation": "assign", "client": "box-b", "profile": "ro"}))
	require.NoError(t, err)
	require.False(t, res.IsError, getToolResultText(res))
	require.Empty(t, e.adminLines(&seen))

	// A client with only a browser login: its binding moves, then a key minted
	// with another profile moves it again, next to the client.create.
	seedLogin(t, e, "webonly", "grant-w1", true)
	code, body = e.rest(http.MethodPut, "/api/v1/clients/webonly/binding", "", map[string]any{"profile": "ro"})
	require.Less(t, code, 300, string(body))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 1)
	require.Equal(t, "client.bind", lines[0]["action"])
	require.Equal(t, true, lines[0]["target"].(map[string]interface{})["name_withheld"])
	webRef := lines[0]["target"].(map[string]interface{})["ref"]
	code, body = e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": "webonly", "profile": ""})
	require.Less(t, code, 300, string(body))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 2)
	require.Equal(t, "client.create", lines[0]["action"])
	require.Equal(t, "client.bind", lines[1]["action"])
	require.Equal(t, lines[0]["target"], lines[1]["target"])
	require.Equal(t, webRef, lines[1]["target"].(map[string]interface{})["ref"])
}
