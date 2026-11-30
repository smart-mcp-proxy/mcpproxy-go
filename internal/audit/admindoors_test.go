package audit_test

import (
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
)

func TestAdminDoorRegistry_WellFormed(t *testing.T) {
	actions := map[string]bool{}
	for _, a := range audit.AdminActions {
		actions[a] = true
	}
	seen := map[string]bool{}
	for _, d := range audit.AdminDoors {
		key := d.Door + "#" + d.Branch
		if seen[key] {
			t.Errorf("duplicate registry row %s", key)
		}
		seen[key] = true
		if !strings.HasPrefix(d.Door, "REST ") && !strings.HasPrefix(d.Door, "MCP ") && !strings.HasPrefix(d.Door, "CLI ") {
			t.Errorf("%s: door must start with REST, MCP or CLI", d.Door)
		}
		for _, a := range d.Actions {
			if !actions[a] {
				t.Errorf("%s: unknown action %q", key, a)
			}
		}
		switch d.Status {
		case audit.DoorDone:
			if len(d.Actions) == 0 || d.Slice == "" {
				t.Errorf("%s: a done row names its actions and slice", key)
			}
		case audit.DoorPending:
			if d.Slice == "" || len(d.Actions) == 0 {
				t.Errorf("%s: a pending row names its slice and every action it owes (the frozen set is per effect)", key)
			}
			if len(d.PendingActions()) == 0 {
				t.Errorf("%s: every action has shipped; mark the row done", key)
			}
			for _, a := range d.Shipped {
				found := false
				for _, b := range d.Actions {
					found = found || a == b
				}
				if !found {
					t.Errorf("%s: shipped action %q is not one of its actions", key, a)
				}
			}
		case audit.DoorExempt:
			if d.Reason == "" || len(d.Actions) > 0 {
				t.Errorf("%s: an exempt row has a reason and no actions", key)
			}
		default:
			t.Errorf("%s: invalid status %q", key, d.Status)
		}
	}
}

// TestAdminDoorRegistry_PendingOnlyShrinks: the pending set is frozen by
// identity. A slice that ships lines flips its rows to done and removes them
// from AdminDoorsFrozenPending; a new pending row must be added there, in the
// same diff, where review sees it. Swapping one pending door for another
// therefore always shows up.
func TestAdminDoorRegistry_PendingOnlyShrinks(t *testing.T) {
	frozen := map[string]bool{}
	for _, k := range audit.AdminDoorsFrozenPending {
		frozen[k] = true
	}
	pending := map[string]bool{}
	for _, d := range audit.AdminDoors {
		for _, a := range d.PendingActions() {
			k := d.Door + "#" + d.Branch + "#" + a
			pending[k] = true
			if !frozen[k] {
				t.Errorf("pending effect %s is not in AdminDoorsFrozenPending: a new pending effect is a reviewed change", k)
			}
		}
	}
	for k := range frozen {
		if !pending[k] {
			t.Errorf("AdminDoorsFrozenPending lists %s, which is no longer a pending effect: remove it", k)
		}
	}
}

// Round 25: a config apply that changes mcpServers starts a discovery sweep
// (runtime applyConfigInTx → DiscoverAndIndexTools), whose approval
// transitions belong to the door that committed the change.
// Round 28: a secret write restarts the servers that reference it, and the
// restart adopts a pending disk edit (server.update, caller none).
func TestAdminDoorRegistry_SecretRestartAdoption(t *testing.T) {
	for _, door := range []string{"REST POST /api/v1/secrets/", "REST DELETE /api/v1/secrets/{name}", "REST POST /api/v1/servers/{id}/config-to-secret"} {
		found := false
		for _, d := range audit.AdminDoors {
			if d.Door == door && d.Branch == "restart adoption" {
				acts := strings.Join(d.Actions, ",")
				found = strings.Contains(acts, "server.update") && strings.Contains(acts, "server.enable")
			}
		}
		if !found {
			t.Errorf("%s has no restart adoption branch with server.enable and server.update", door)
		}
	}
}

func TestAdminDoorRegistry_ConfigApplyDiscoveryPass(t *testing.T) {
	// Round 27: so does every server mutation (AddServer, PatchServer,
	// RemoveServer, the MCP upstream_servers ops, enable/disable, bulk enable,
	// quarantine, server approval) and a secret write that restarts servers.
	doors := []string{"REST POST /api/v1/config/apply", "REST PATCH /api/v1/config",
		"CLI mcpproxy catalog add",
		"CLI mcpproxy review approve",
		"CLI mcpproxy registry add",
		"CLI mcpproxy security approve",
		"CLI mcpproxy upstream add",
		"CLI mcpproxy upstream add-json",
		"CLI mcpproxy upstream disable",
		"CLI mcpproxy upstream enable",
		"CLI mcpproxy upstream import",
		"CLI mcpproxy upstream patch",
		"CLI mcpproxy upstream remove",
		"MCP quarantine_security",
		"MCP upstream_servers",
		"REST DELETE /api/v1/secrets/{name}",
		"REST DELETE /api/v1/servers/{id}/",
		"REST PATCH /api/v1/servers/{id}/",
		"REST POST /api/v1/registries/{id}/servers/{serverId}/add",
		"REST POST /api/v1/secrets/",
		"REST POST /api/v1/servers",
		"REST POST /api/v1/servers/disable_all",
		"REST POST /api/v1/servers/enable_all",
		"REST POST /api/v1/servers/import",
		"REST POST /api/v1/servers/import/json",
		"REST POST /api/v1/servers/import/path",
		"REST POST /api/v1/servers/{id}/config-to-secret",
		"REST POST /api/v1/servers/{id}/disable",
		"REST POST /api/v1/servers/{id}/enable",
		"REST POST /api/v1/servers/{id}/quarantine",
		"REST POST /api/v1/servers/{id}/security/approve",
		"REST POST /api/v1/servers/{id}/unquarantine",
	}
	for _, door := range doors {
		found := false
		for _, d := range audit.AdminDoors {
			if d.Door != door || d.Branch != "discovery pass" {
				continue
			}
			found = true
			want := map[string]bool{"tool.approve": false, "tool.hold": false, "server.baseline_set": false}
			for _, a := range d.Actions {
				if _, ok := want[a]; ok {
					want[a] = true
				}
			}
			for a, ok := range want {
				if !ok {
					t.Errorf("%s discovery pass lacks %s", door, a)
				}
			}
		}
		if !found {
			t.Errorf("%s has no discovery pass branch", door)
		}
	}
}

// Round 29: a failed upgrade revokes the credential it minted (contract §P1
// counts the compensation as its own effect).
func TestAdminDoorRegistry_UpgradeAdminKeyHoldersCompensation(t *testing.T) {
	for _, door := range []string{"CLI mcpproxy client upgrade-admin-key-holders", "REST POST /api/v1/clients/upgrade-admin-key-holders"} {
		found := false
		for _, d := range audit.AdminDoors {
			if d.Door == door && strings.Contains(strings.Join(d.Actions, ","), "client.key_revoke") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s lacks the client.key_revoke compensation", door)
		}
	}
}

// Round 30: a scan of a disconnected server restarts it before any verdict
// exists, so every scan door owns the restart's adoption and discovery; a
// secret write's restarts schedule prompt and skill refreshes.
func TestAdminDoorRegistry_ScanPreparationAndSecretRefresh(t *testing.T) {
	want := map[string][]string{
		"CLI mcpproxy security rescan":        {"scan preparation", "discovery pass"},
		"CLI mcpproxy security scan":          {"scan preparation", "discovery pass"},
		"REST POST /api/v1/security/scan-all": {"scan preparation", "discovery pass"},
		"REST POST /api/v1/servers/{id}/scan": {"scan preparation", "discovery pass"},
		"MCP quarantine_security":             {"scan_server preparation"},
		"REST POST /api/v1/secrets/":          {"triggered refresh"},
		"REST DELETE /api/v1/secrets/{name}":  {"triggered refresh"},
	}
	for door, branches := range want {
		for _, b := range branches {
			found := false
			for _, d := range audit.AdminDoors {
				if d.Door == door && d.Branch == b {
					found = true
				}
			}
			if !found {
				t.Errorf("%s has no %q branch", door, b)
			}
		}
	}
}

// Round 32: a tool decision's post-write reindex can fall back to a live
// refresh that holds a changed tool, and a profile commit's config.reloaded
// runs RefreshPrompts; daemon startup can re-enable a bundled scanner. Every
// door with such an effect accounts for the follow-on effect on some branch.
func TestAdminDoorRegistry_FollowOnEffectsAccounted(t *testing.T) {
	acts := map[string]map[string]bool{}
	for _, d := range audit.AdminDoors {
		if acts[d.Door] == nil {
			acts[d.Door] = map[string]bool{}
		}
		for _, a := range d.Actions {
			acts[d.Door][a] = true
		}
	}
	for door, set := range acts {
		if set["tool.approve"] || set["tool.block"] || set["tool.enable"] || set["tool.disable"] {
			// Round 33: the reindex fallback is a full discovery pass, and
			// the decision's servers.changed refreshes prompts.
			for _, follow := range []string{"tool.hold", "tool.approve", "prompt.hold"} {
				if !set[follow] {
					t.Errorf("%s decides tools but accounts for no %s", door, follow)
				}
			}
		}
		// Round 34: a server added in quarantine under trust_mode scan is
		// released by its first clean admission scan.
		if set["server.add"] && !set["server.unquarantine"] {
			t.Errorf("%s adds servers but accounts for no admission server.unquarantine", door)
		}
		// Round 35: an add can quarantine a different, existing server (the
		// REST door POST /api/v1/servers lists it); every door that adds
		// servers inherits it.
		if set["server.add"] && !set["server.quarantine"] {
			t.Errorf("%s adds servers but accounts for no server.quarantine", door)
		}
		// Any discovery pass emits servers.changed when it completes, whose
		// listener runs RefreshPrompts.
		if set["tool.hold"] && !set["prompt.hold"] {
			t.Errorf("%s runs discovery but accounts for no prompt.hold", door)
		}
		for a := range set {
			if strings.HasPrefix(a, "profile.") && !set["prompt.hold"] {
				t.Errorf("%s commits a profile change but accounts for no prompt.hold", door)
				break
			}
		}
	}
	for _, door := range []string{"CLI mcpproxy", "CLI mcpproxy serve"} {
		for _, startup := range []string{"scanner.enable", "server.quarantine", "tool.approve", "server.baseline_set", "prompt.hold", "skill.hold"} {
			if !acts[door][startup] {
				t.Errorf("%s does not account for the startup %s", door, startup)
			}
		}
	}
}
