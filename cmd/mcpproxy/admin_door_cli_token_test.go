package main

// Spec 133 FR-023 for the CLI token doors: each `mcpproxy token …` command
// the door registry marks done drives its real Cobra handler against a fake
// daemon, and must send exactly the REST request whose door row is done
// with the same action — the daemon's line for that door is pinned by
// internal/server/admin_action_token_doors_test.go. A CLI that sent revoke's
// soft route for `token delete` would fail here.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

func TestAdminDoors_CLITokenCommandsHitTheirDoneRESTDoors(t *testing.T) {
	var mu sync.Mutex
	var got []string
	var createBody map[string]interface{}
	handler := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Method != http.MethodGet && r.Header.Get("X-API-Key") != "test-key" {
			// The real daemon rejects a TCP mutation without the API key
			// before any audit line is written.
			mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		surface := r.Header.Get("X-MCPProxy-Surface")
		if r.Method != http.MethodGet && (!strings.HasPrefix(r.Header.Get("X-MCPProxy-Client"), "cli/") || (surface != "" && surface != "cli")) {
			// Without the CLI's own client header the line would say
			// client.surface: api, not cli.
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// The escaped path, as chi routes on it (round 28): a CLI that sent
		// "%63i" for "ci" reaches a different token on the real door.
		got = append(got, r.Method+" "+r.URL.EscapedPath())
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/tokens" {
			// As strict as the real door (decodeIssuanceBody): one JSON
			// object and nothing after it.
			dec := json.NewDecoder(r.Body)
			if err := dec.Decode(&createBody); err != nil || dec.More() {
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, err := dec.Token(); err != io.EOF {
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(contracts.NewSuccessResponse(map[string]interface{}{
				"name": "ci", "token": "mcp_agt_deadbeefcafe0123456789", "allowed_servers": []string{"*"},
				"permissions": []string{"read"}, "expires_at": "2027-01-01T00:00:00Z",
			}))
		case r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(contracts.NewSuccessResponse(map[string]interface{}{"name": "ci", "token": "mcp_agt_feedfacecafe0123456789"}))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
	// newTokenTestDaemon writes the CLI config and routes /api/v1/tokens;
	// the per-name doors live below it, so point the CLI at a daemon whose
	// mux serves the whole subtree.
	// The fake daemon expects the config's key: clear the overrides the
	// CLI would otherwise send instead.
	t.Setenv("MCPPROXY_API_KEY", "")
	t.Setenv("MCPPROXY_API_KEY_FILE", "")
	newTokenTestDaemon(t, handler)
	cfgPath := tokenConfigPath
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "data": map[string]interface{}{"running": true}})
	})
	mux.HandleFunc("/api/v1/tokens", handler)
	mux.HandleFunc("/api/v1/tokens/", handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("MCPPROXY_TRAY_ENDPOINT", srv.URL)

	// Each command is executed through the registered Cobra tree, so a
	// command wired to the wrong handler fails here.
	execute := func(args ...string) func() error {
		return func() error {
			root := newRootCmd()
			t.Cleanup(func() { root.RemoveCommand(root.Commands()...) })
			// newRootCmd re-binds the flag variables to their defaults: set
			// the config path and the create flags after it.
			tokenConfigPath = cfgPath
			root.SetArgs(args)
			return root.Execute()
		}
	}
	cases := []struct {
		cli, restDoor, request string
		run                    func() error
	}{
		{"CLI mcpproxy token create", "REST POST /api/v1/tokens/", "POST /api/v1/tokens", execute("token", "create", "--name", "ci", "--servers", "*", "--permissions", "read", "--expires", "30d")},
		{"CLI mcpproxy token regenerate", "REST POST /api/v1/tokens/{name}/regenerate", "POST /api/v1/tokens/ci/regenerate", execute("token", "regenerate", "ci")},
		{"CLI mcpproxy token revoke", "REST DELETE /api/v1/tokens/{name}/", "DELETE /api/v1/tokens/ci", execute("token", "revoke", "ci")},
		{"CLI mcpproxy token delete", "REST DELETE /api/v1/tokens/{name}/permanent", "DELETE /api/v1/tokens/ci/permanent", execute("token", "delete", "ci")},
	}
	for _, tc := range cases {
		t.Run(tc.cli, func(t *testing.T) {
			mu.Lock()
			got = nil
			mu.Unlock()
			captureTokenStdout(t, tc.run)
			mu.Lock()
			sent := append([]string(nil), got...)
			mu.Unlock()
			var mutations []string
			for _, s := range sent {
				if s != "GET /api/v1/status" {
					mutations = append(mutations, s)
				}
			}
			require.Equal(t, []string{tc.request}, mutations, "the command sends exactly its door's request")
			if tc.cli == "CLI mcpproxy token create" {
				mu.Lock()
				body := createBody
				mu.Unlock()
				require.Equal(t, "ci", body["name"], "the create request carries the name the REST door needs")
				require.Equal(t, "30d", body["expires_in"])
				require.Equal(t, []interface{}{"*"}, body["allowed_servers"], "--servers is sent as the allow-list")
				require.Equal(t, []interface{}{"read"}, body["permissions"], "--permissions read is sent as read")
				// Nothing else: a recognised extra field (an unknown profile,
				// say) can make the real door refuse the request (round 25).
				keys := make([]string, 0, len(body))
				for k := range body {
					keys = append(keys, k)
				}
				require.ElementsMatch(t, []string{"name", "expires_in", "allowed_servers", "permissions"}, keys, "the create request carries only the fields the command was given")
			}

			cliActions := doneActions(tc.cli, "")
			if len(cliActions) == 0 {
				cliActions = doneActions(tc.cli, "agent token")
			}
			require.NotEmpty(t, cliActions, "%s is a done registry row", tc.cli)
			restActions := doneActions(tc.restDoor, "")
			if len(restActions) == 0 {
				restActions = doneActions(tc.restDoor, "agent token")
			}
			require.Equal(t, cliActions, restActions, "the CLI row and the REST door it reaches record the same action")
		})
	}
}

func doneActions(door, branch string) []string {
	for _, d := range audit.AdminDoors {
		if d.Door == door && d.Branch == branch && d.Status == audit.DoorDone {
			return d.Actions
		}
	}
	return nil
}
