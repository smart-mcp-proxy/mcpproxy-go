package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Spec 149 T075 (research R2, FR-010): the door inventory. Every dispatching
// door decides a call with decideCallPolicy and asks (step 7) with
// askBeforeDispatch; no door keeps a bare CompiledPolicy.Decide of its own.
// A bare Decide is allowed only where nothing is dispatched (listings,
// describe, explain, preflight, the binding guard), each named below with
// its kind, so a new site must be classified before the build passes.

// policyListingDecideSites are the functions that may call .Decide on a
// compiled profile policy without dispatching: "<file> <function>".
var policyListingDecideSites = map[string]string{
	"access_chain.go Evaluate":                           "explain chain (access explain)",
	"access_chain.go EvaluateCall":                       "explain and suggestions: no side effects, never dispatches (T106)",
	"mcp.go handleRetrieveToolsWithMode":                 "listing (retrieve_tools)",
	"mcp.go filterLockedMatchesByPolicy":                 "listing (retrieve_tools)",
	"mcp_annotations.go analyzeSessionRiskForCaller":     "session_risk (retrieve_tools, no dispatch)",
	"mcp_describe_direct.go directEntryVisibleToSession": "describe_tool",
	"mcp_direct_scope.go directPolicyExcludedForListing": "listing (direct tools/list)",
	"mcp_visibility.go toolVisibleToSession":             "listing",
	"mcp_visibility.go toolPolicyExcluded":               "helper of the listings; its callers are classified too",
	"mcp_visibility.go unknownToolMayBeExcluded":         "describe_tool (no dispatch)",
	"server_outcomes_describe.go answer":                 "describe_tool",
	"mcp_visibility.go indexedToolVisible":               "listing",
	"mcp_visibility.go usageStatEligible":                "listing (usage stats)",
	"preflight_glue.go ProfileToolDecision":              "preflight (dry run)",
	"profile_binding_guard.go bindingBypassable":         "binding guard (no dispatch)",
	"profile_evaluator.go TryProfile":                    "explain (try a profile)",
	"profile_rest_discovery.go SearchToolsForProfile":    "REST discovery listing",
	"profile_rest_discovery.go ToolAllowedByProfile":     "REST discovery row check",
	"policy_decide.go decideCallPolicy":                  "THE call decision (Spec 108 floor + DecideCall)",
}

// policyCallDoors are the dispatching doors: each must call decideCallPolicy
// and askBeforeDispatch ("<file> <function>" → the functions holding each
// hook; the nested code_execution door decides in its gate lookup and asks
// in the bridge's dispatch).
var policyCallDoors = []struct {
	door        string
	decideIn    string
	askIn       string
	description string
}{
	{"call_tool_read|write|destructive", "mcp.go handleCallToolVariant", "mcp.go handleCallToolVariant", "MCP call_tool_* (and REST /tools/call through it)"},
	{"direct and /mcp/s/<server>", "mcp_routing.go makeDirectModeHandler", "mcp_routing.go makeDirectModeHandler", "direct surface; single-server registers the same handler"},
	{"REST replay", "server.go ReplayToolCall", "server.go ReplayToolCall", "POST /api/v1/tool-calls/{id}/replay"},
	{"code_execution nested calls", "mcp_code_execution.go handleCodeExecution", "mcp_code_execution.go callTool", "jsruntime ToolGateFunc + bridge dispatch"},
}

// serverFuncCalls maps "<file> <function>" to the names of every function or
// method it calls (closures included), for the package's non-test files.
func serverFuncCalls(t *testing.T) map[string]map[string]int {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]int{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := f + " " + fn.Name.Name
			calls := out[key]
			if calls == nil {
				calls = map[string]int{}
				out[key] = calls
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fun := call.Fun.(type) {
				case *ast.SelectorExpr:
					calls[fun.Sel.Name]++
				case *ast.Ident:
					calls[fun.Name]++
				}
				return true
			})
		}
	}
	return out
}

func TestPolicyDoorInventory(t *testing.T) {
	calls := serverFuncCalls(t)

	// Every .Decide / .DecideCall site is classified. toolPolicyExcluded wraps
	// a bare Decide, so a call to it counts as one.
	var unclassified []string
	for key, c := range calls {
		if c["Decide"] == 0 && c["DecideCall"] == 0 && c["toolPolicyExcluded"] == 0 {
			continue
		}
		if _, ok := policyListingDecideSites[key]; !ok {
			unclassified = append(unclassified, key)
		}
	}
	sort.Strings(unclassified)
	if len(unclassified) > 0 {
		t.Fatalf("unclassified policy Decide sites (a dispatching door must use decideCallPolicy; a listing must be added to policyListingDecideSites): %v", unclassified)
	}
	// DecideCall has exactly one caller: decideCallPolicy.
	for key, c := range calls {
		if c["DecideCall"] > 0 && key != "policy_decide.go decideCallPolicy" && key != "access_chain.go EvaluateCall" {
			t.Errorf("%s calls DecideCall directly; doors decide through decideCallPolicy (EvaluateCall only evaluates)", key)
		}
	}
	// No dispatching door keeps a bare Decide.
	for _, door := range policyCallDoors {
		for _, key := range []string{door.decideIn, door.askIn} {
			if calls[key]["Decide"] > 0 || calls[key]["toolPolicyExcluded"] > 0 {
				t.Errorf("door %s: %s still calls a bare Decide", door.door, key)
			}
		}
		if calls[door.decideIn]["decideCallPolicy"] == 0 {
			t.Errorf("door %s: %s does not call decideCallPolicy", door.door, door.decideIn)
		}
		if calls[door.askIn]["askBeforeDispatch"] == 0 {
			t.Errorf("door %s: %s does not call askBeforeDispatch", door.door, door.askIn)
		}
	}
	// Every caller of decideCallPolicy is a listed door, or step 7's second
	// run after an acceptance (FR-050), which only askBeforeDispatch reaches.
	listed := map[string]bool{"policy_ask.go recheckAfterApproval": true}
	for _, door := range policyCallDoors {
		listed[door.decideIn] = true
	}
	for key, c := range calls {
		if c["decideCallPolicy"] > 0 && !listed[key] {
			t.Errorf("%s calls decideCallPolicy but is not in policyCallDoors", key)
		}
	}
	// Every function that dispatches to an upstream is a door, or a helper
	// only doors call. handleCallTool is the unregistered legacy call_tool
	// handler (Spec 018): it must stay unreferenced.
	dispatchers := map[string]string{
		"mcp.go handleCallToolVariant":           "door",
		"mcp.go dispatchOnEpoch":                 "helper of handleCallToolVariant",
		"mcp_routing.go makeDirectModeHandler":   "door",
		"mcp_code_execution.go callTool":         "door (nested dispatch)",
		"mcp_code_execution.go CallToolWithGate": "routes to callTool",
		"server.go ReplayToolCall":               "door",
		"mcp.go handleCallTool":                  "unregistered legacy handler",
	}
	for key, c := range calls {
		if c["CallToolOnEpoch"] == 0 && c["CallTool"] == 0 && c["dispatchOnEpoch"] == 0 && c["ReplayToolCallWithOptions"] == 0 {
			continue
		}
		if _, ok := dispatchers[key]; !ok {
			t.Errorf("%s dispatches to an upstream (or calls a CallTool) but is not classified", key)
		}
	}
	for key, c := range calls {
		if c["handleCallTool"] > 0 {
			t.Errorf("%s references the legacy handleCallTool, which decides no policy", key)
		}
	}
	if calls["mcp.go dispatchOnEpoch"] == nil {
		t.Error("dispatchOnEpoch moved: re-check its callers")
	}
	for key, c := range calls {
		if c["dispatchOnEpoch"] > 0 && key != "mcp.go handleCallToolVariant" {
			t.Errorf("%s calls dispatchOnEpoch but is not a classified door", key)
		}
	}

	// The single-server surface registers the direct handler (one door).
	if calls["mcp_single_server.go buildSingleServerTools"]["makeDirectModeHandler"] == 0 {
		found := false
		for key, c := range calls {
			if strings.HasPrefix(key, "mcp_single_server.go ") && c["makeDirectModeHandler"] > 0 {
				found = true
			}
		}
		if !found {
			t.Error("/mcp/s/<server> no longer registers makeDirectModeHandler: add its door to policyCallDoors")
		}
	}
}
