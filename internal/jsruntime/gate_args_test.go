package jsruntime

import (
	"context"
	"reflect"
	"testing"
)

// Spec 149 FR-014: the gate lookup decides on the arguments the call
// dispatches with, the very same map.
func TestToolGateFunc_SeesTheDispatchedArguments(t *testing.T) {
	caller := &gatedMockCaller{mockToolCaller: *newMockToolCaller()}
	var seen map[string]interface{}
	lookup := func(serverName, toolName string, args map[string]interface{}) (string, ToolGate) {
		seen = args
		return "read", &gateToken{server: serverName, tool: toolName}
	}
	result := Execute(context.Background(), caller, `call_tool("s", "t", {"path": "/w/a", "n": 3})`, ExecutionOptions{ToolGateFunc: lookup})
	if !result.Ok {
		t.Fatalf("execution failed: %+v", result.Error)
	}
	if len(caller.calls) != 1 {
		t.Fatalf("want 1 dispatch, got %d", len(caller.calls))
	}
	if !reflect.DeepEqual(seen, caller.calls[0].args) {
		t.Fatalf("checked args %#v != dispatched args %#v", seen, caller.calls[0].args)
	}
	if seen["path"] != "/w/a" {
		t.Fatalf("lookup saw %#v", seen)
	}
}

// releasableGate records ReleaseGate.
type releasableGate struct{ released int }

func (g *releasableGate) ReleaseGate() { g.released++ }

// A gate the sandbox refuses after the lookup is released (Spec 149 limit
// units are given back for a call that never dispatches).
func TestToolGateFunc_RefusedAfterLookupReleasesTheGate(t *testing.T) {
	for name, tier := range map[string]string{"permission": "destructive", "unresolved": PermissionTierUnresolved} {
		t.Run(name, func(t *testing.T) {
			caller := &gatedMockCaller{mockToolCaller: *newMockToolCaller()}
			gate := &releasableGate{}
			lookup := func(string, string, map[string]interface{}) (string, ToolGate) { return tier, gate }
			result := Execute(context.Background(), caller, `call_tool("s", "t", {})`, ExecutionOptions{
				ToolGateFunc: lookup,
				AuthContext:  &AuthInfo{Type: "agent", AgentName: "a", AllowedServers: []string{"s"}, Permissions: []string{"read"}},
			})
			_ = result
			if len(caller.calls) != 0 {
				t.Fatalf("refused call dispatched %d times", len(caller.calls))
			}
			if gate.released != 1 {
				t.Fatalf("gate released %d times, want 1", gate.released)
			}
		})
	}
}

// A panic in the call_tools() pre-dispatch pass gives back the gates of the
// elements it already accepted: none of them is dispatched (Spec 149 limit
// units are not left held).
func TestCallTools_PanicBeforeDispatchReleasesAcceptedGates(t *testing.T) {
	caller := &gatedMockCaller{mockToolCaller: *newMockToolCaller()}
	first := &releasableGate{}
	lookup := func(_ string, tool string, _ map[string]interface{}) (string, ToolGate) {
		if tool == "boom" {
			panic("lookup failed")
		}
		return "read", first
	}
	_ = Execute(context.Background(), caller, `call_tools([{server: "s", tool: "t", args: {}}, {server: "s", tool: "boom", args: {}}])`, ExecutionOptions{ToolGateFunc: lookup})
	if len(caller.calls) != 0 {
		t.Fatalf("dispatched %d calls after a pre-dispatch panic", len(caller.calls))
	}
	if first.released != 1 {
		t.Fatalf("accepted gate released %d times, want 1", first.released)
	}
}
