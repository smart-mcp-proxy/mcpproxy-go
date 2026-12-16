package server

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/jsruntime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/preflight"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 104 FR-016f — the retrieve surface must authorize a call_tool_* call
// against the TARGET tool's annotation-derived tier, not against the variant
// the caller picked. Direct mode (mcp_routing.go) and code execution
// (lookupToolPermission) already do; before this file the retrieve surface
// checked the token only against the selected variant, so a read-only token
// could drive a write or destructive tool through call_tool_read whenever
// intent validation let the variant mismatch through (always for write tools,
// and for destructive tools when strict validation is off).

// seedTargetTierServer publishes one approved, connected server into the live
// StateView with the given tools — the same lookup path production uses.
func seedTargetTierServer(t *testing.T, proxy *MCPProxyServer, rt *runtime.Runtime, server string, tools []stateview.ToolInfo) {
	t.Helper()
	require.NoError(t, proxy.storage.SaveUpstreamServer(&config.ServerConfig{Name: server, Enabled: true}))
	rt.Supervisor().StateView().UpdateServer(server, func(s *stateview.ServerStatus) {
		s.Name = server
		s.Enabled = true
		s.Connected = true
		s.ToolsDiscovered = true
		s.Tools = tools
	})
	for _, tool := range tools {
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: server, ToolName: tool.Name,
			Status: storage.ToolApprovalStatusApproved,
		}))
	}
}

func readOnlyAgentCtx(server string) context.Context {
	return auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type:           auth.AuthTypeAgent,
		AgentName:      "reader",
		TokenPrefix:    "mcp_agt_r",
		AllowedServers: []string{server},
		Permissions:    []string{auth.PermRead},
	})
}

func callToolReadOn(t *testing.T, proxy *MCPProxyServer, ctx context.Context, name string) string {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = contracts.ToolVariantRead
	req.Params.Arguments = map[string]interface{}{"name": name}
	result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.IsError, "a read-only token must not have the call admitted")
	require.NotEmpty(t, result.Content)
	return result.Content[0].(mcp.TextContent).Text
}

func TestCallToolRead_ReadOnlyToken_TargetTierEnforced(t *testing.T) {
	writeTool := stateview.ToolInfo{
		Name: "create_issue", Description: "Create an issue",
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(false), DestructiveHint: boolPtr(false)},
	}
	destructiveTool := stateview.ToolInfo{
		Name: "delete_repo", Description: "Delete a repository",
		Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}
	require.Equal(t, contracts.ToolVariantWrite, contracts.DeriveCallWith(writeTool.Annotations),
		"fixture must be a WRITE tool, or the test proves nothing")
	require.Equal(t, contracts.ToolVariantDestructive, contracts.DeriveCallWith(destructiveTool.Annotations),
		"fixture must be a DESTRUCTIVE tool, or the test proves nothing")

	for _, strict := range []bool{true, false} {
		for _, tool := range []stateview.ToolInfo{writeTool, destructiveTool} {
			name := "strict=" + map[bool]string{true: "on", false: "off"}[strict] + "/" + contracts.DeriveCallWith(tool.Annotations)
			t.Run(name, func(t *testing.T) {
				proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "github", Enabled: true}})
				proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: strict}
				probe := watchPolicyDecisions(t, rt)
				seedTargetTierServer(t, proxy, rt, "github", []stateview.ToolInfo{tool})

				text := callToolReadOn(t, proxy, readOnlyAgentCtx("github"), "github:"+tool.Name)
				assert.Contains(t, text, "Permission denied: token does not have",
					"the refusal must be the token-permission gate, not an intent mismatch or a dispatch failure")
				assert.NotContains(t, text, "No client found",
					"the call must never reach upstream dispatch")

				payload := probe.awaitOne(t)
				assert.Equal(t, "blocked", payload["decision"])
				assert.Equal(t, "github", payload["server_name"])
				assert.Equal(t, tool.Name, payload["tool_name"])
				assert.Contains(t, payload["reason"], "Permission denied: token does not have",
					"the activity record must attribute the block to the token's permission")
			})
		}
	}
}

// A token that DOES hold the target tier keeps today's variant/intent
// handling: a read variant on a destructive tool is an intent mismatch under
// strict validation, and is let through (to dispatch) when strict is off.
func TestCallToolRead_TokenHoldsTargetTier_IntentHandlingUnchanged(t *testing.T) {
	destructiveTool := stateview.ToolInfo{
		Name: "delete_repo", Description: "Delete a repository",
		Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}
	fullCtx := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type:           auth.AuthTypeAgent,
		AgentName:      "admin-ish",
		TokenPrefix:    "mcp_agt_f",
		AllowedServers: []string{"github"},
		Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
	})

	t.Run("strict=on rejects the variant mismatch", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "github", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: true}
		seedTargetTierServer(t, proxy, rt, "github", []stateview.ToolInfo{destructiveTool})

		text := callToolReadOn(t, proxy, fullCtx, "github:delete_repo")
		assert.Contains(t, text, "marked destructive")
		assert.NotContains(t, text, "permission")
	})

	t.Run("strict=off lets the call through to dispatch", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "github", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		seedTargetTierServer(t, proxy, rt, "github", []stateview.ToolInfo{destructiveTool})

		text := callToolReadOn(t, proxy, fullCtx, "github:delete_repo")
		assert.NotContains(t, text, "permission")
		assert.NotContains(t, text, "marked destructive")
		assert.Contains(t, text, "No client found",
			"the call must reach dispatch, or this passes for the wrong reason")
	})
}

// The gate above is proven through handleCallToolVariant directly. These
// cases dispatch through the handlers the retrieve-mode /mcp server actually
// holds (GetMCPServerForMode selects callToolServer, not the default server),
// and through the default server as the fallback, so a re-registration cannot
// route a variant around the gate without this failing.
func TestCallToolVariants_RegisteredRetrieveModeHandlers_EnforceTargetTier(t *testing.T) {
	for _, variant := range []string{contracts.ToolVariantRead, contracts.ToolVariantWrite, contracts.ToolVariantDestructive} {
		t.Run(variant, func(t *testing.T) {
			proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "github", Enabled: true}})
			proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
			seedTargetTierServer(t, proxy, rt, "github", []stateview.ToolInfo{{
				Name: "delete_repo", Description: "Delete a repository",
				Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)},
			}})

			// A read+write token: call_tool_read and call_tool_write pass the
			// variant-tier check, so only the target-tier gate can refuse them.
			// call_tool_destructive is refused by the variant gate, as before.
			rw := auth.WithAuthContext(context.Background(), &auth.AuthContext{
				Type: auth.AuthTypeAgent, AgentName: "rw", TokenPrefix: "mcp_agt_w",
				AllowedServers: []string{"github"},
				Permissions:    []string{auth.PermRead, auth.PermWrite},
			})

			retrieveServer := proxy.GetMCPServerForMode(config.RoutingModeRetrieveTools)
			require.Same(t, proxy.callToolServer, retrieveServer, "retrieve mode must be served by callToolServer")
			for label, srv := range map[string]*mcpserver.MCPServer{"retrieve-mode server": retrieveServer, "default server": proxy.server} {
				registered, ok := srv.ListTools()[variant]
				require.Truef(t, ok, "%s must be registered on the %s", variant, label)

				req := mcp.CallToolRequest{}
				req.Params.Name = variant
				req.Params.Arguments = map[string]interface{}{"name": "github:delete_repo"}
				result, err := registered.Handler(rw, req)
				require.NoError(t, err)
				require.Truef(t, result.IsError, "%s via %s must be refused", variant, label)
				text := result.Content[0].(mcp.TextContent).Text
				assert.Containsf(t, text, "destructive", "%s via %s", variant, label)
				assert.NotContainsf(t, text, "No client found", "%s via %s must never reach dispatch", variant, label)
				if variant != contracts.ToolVariantDestructive {
					assert.Containsf(t, text, "Permission denied: token does not have 'destructive' permission", "%s via %s", variant, label)
				}
			}
		})
	}
}

// lookupToolPermission is shared with code execution. The BM25 index stores
// no annotations and a "server:tool" query returns no hits, so the StateView
// is the only source of a tool's tier. A tool the StateView has not seen on a
// server it DOES hold has NO establishable tier: before Spec 105 it was
// treated as the highest one (opencode review finding, 2026-09-07), which
// still let a token holding that tier — or an administrator — reach the
// upstream with an unverified name. Since Spec 105 FR-009 (research D4) the
// lookup answers jsruntime.PermissionTierUnresolved for it, the sentinel the
// sandbox refuses on for every caller. A server the snapshot does not hold
// at all keeps the destructive fallback — that is server-existence handling,
// not identity resolution, and the bridge's own "server not found" path owns
// it. A tool the StateView HAS seen with no annotations at all is still read.
func TestLookupToolPermission_UndiscoveredOnKnownServerIsUnresolved(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "github", Enabled: true}})
	seedTargetTierServer(t, proxy, rt, "github", []stateview.ToolInfo{
		{Name: "plain", Description: "No annotations at all"},
		{Name: "purge", Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)}},
	})

	assert.Equal(t, contracts.OperationTypeRead, proxy.lookupToolPermission("github", "plain"),
		"a discovered tool with no annotations stays read")
	assert.Equal(t, contracts.OperationTypeDestructive, proxy.lookupToolPermission("github", "purge"))
	assert.Equal(t, jsruntime.PermissionTierUnresolved, proxy.lookupToolPermission("github", "never_discovered"),
		"an undiscovered tool on a known server has no establishable tier and must be reported unresolved, never granted one")
	assert.Equal(t, contracts.OperationTypeDestructive, proxy.lookupToolPermission("unknown-server", "plain"),
		"control: a server the snapshot does not hold keeps the destructive fallback (server-existence handling, research D4)")
}

// Spec 105 FR-009 (research D4) inverts the pre-105 pin: an undiscovered name
// on a KNOWN server used to require the destructive tier, so a read-only token
// was refused on permission grounds while a token holding destructive reached
// dispatch with a name the proxy holds no metadata for. Now the identity gate
// refuses EVERY caller with the unresolved-identity body — the read-only token
// and the full-tier token alike — and nothing reaches dispatch. The
// counting-oracle version of the same rule, administrators included, is
// TestCallToolRead_UnresolvedIdentityOnKnownServer_RefusedForEveryCaller.
//
// The server is connected with a POPULATED snapshot that lacks the name:
// that is the identity condition. An EMPTY snapshot (disconnected, quarantined,
// disabled, connecting) is the server's state, not the tool's identity, and
// keeps its pre-105 server-level verdict — see
// TestCallToolRead_EmptySnapshot_KeepsServerLevelVerdicts.
func TestCallToolRead_UndiscoveredTool_RefusedForEveryCaller(t *testing.T) {
	newProxy := func(t *testing.T) *MCPProxyServer {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "github", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		// Server is in storage and approved and its snapshot is hydrated with
		// an unrelated tool; delete_repo is NOT in it.
		seedTargetTierServer(t, proxy, rt, "github", []stateview.ToolInfo{{Name: "list_repos", Description: "List"}})
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "github", ToolName: "delete_repo", Status: storage.ToolApprovalStatusApproved,
		}))
		require.Nil(t, proxy.lookupToolAnnotations("github", "delete_repo"),
			"the StateView must not know the tool, or this proves nothing")
		return proxy
	}

	t.Run("read-only token is refused as unresolved, not as under-tiered", func(t *testing.T) {
		text := callToolReadOn(t, newProxy(t), readOnlyAgentCtx("github"), "github:delete_repo")
		assert.Contains(t, text, unresolvedToolIdentityMessage("github", "delete_repo", true))
		assert.NotContains(t, text, "does not have 'destructive' permission",
			"no tier is derived for a name that cannot be resolved")
		assert.NotContains(t, text, "No client found")
	})

	t.Run("token holding destructive no longer reaches dispatch", func(t *testing.T) {
		full := auth.WithAuthContext(context.Background(), &auth.AuthContext{
			Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
			AllowedServers: []string{"github"},
			Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
		})
		text := callToolReadOn(t, newProxy(t), full, "github:delete_repo")
		assert.Contains(t, text, unresolvedToolIdentityMessage("github", "delete_repo", true))
		assert.NotContains(t, text, "No client found", "the pre-105 reach into dispatch is exactly what D4 closes")
	})
}

// Spec 105 FR-009: the tier is classified from exactly the canonical
// server / raw tool pair that is dispatched. A tool whose raw name carries
// its own namespace prefix ("ns:erase") must never be classified — or
// approval-gated — as the suffix tool ("erase"). Before the fix,
// normalizeServerTool stripped the first ":"-segment of the raw name even
// when it was not the server name, so a read-only token could drive the
// destructive "a:ns:erase" through call_tool_read on the read-tier "erase"'s
// annotations while dispatch kept the full raw name.
func TestCallToolRead_NamespacedToolName_IsNotClassifiedAsItsSuffix(t *testing.T) {
	readTool := stateview.ToolInfo{
		Name: "erase", Description: "Read-only erase preview",
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
	namespacedDestructive := stateview.ToolInfo{
		Name: "ns:erase", Description: "Erase for real",
		Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}
	require.Equal(t, contracts.ToolVariantRead, contracts.DeriveCallWith(readTool.Annotations))
	require.Equal(t, contracts.ToolVariantDestructive, contracts.DeriveCallWith(namespacedDestructive.Annotations))

	for _, strict := range []bool{true, false} {
		t.Run("strict="+map[bool]string{true: "on", false: "off"}[strict], func(t *testing.T) {
			proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
			proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: strict}
			probe := watchPolicyDecisions(t, rt)
			seedTargetTierServer(t, proxy, rt, "a", []stateview.ToolInfo{readTool, namespacedDestructive})

			assert.Equal(t, contracts.OperationTypeRead, proxy.lookupToolPermission("a", "erase"))
			assert.Equal(t, contracts.OperationTypeDestructive, proxy.lookupToolPermission("a", "ns:erase"),
				"the namespaced tool must be classified by its own raw name, not by its suffix")

			text := callToolReadOn(t, proxy, readOnlyAgentCtx("a"), "a:ns:erase")
			assert.Contains(t, text, "Permission denied: token does not have 'destructive' permission required for tool 'a:ns:erase'")
			assert.NotContains(t, text, "No client found", "the call must never reach dispatch")

			payload := probe.awaitOne(t)
			assert.Equal(t, "blocked", payload["decision"])
			assert.Equal(t, "a", payload["server_name"])
			assert.Equal(t, "ns:erase", payload["tool_name"], "the activity record must carry the raw dispatched name")
		})
	}
}

// The approval/config gate reads the same raw pair: an approval record for
// "erase" alone must not admit "ns:erase" (a pending record under its own
// name keeps it locked), and the search-visibility predicate agrees.
func TestToolGate_NamespacedToolName_KeysOnRawName(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
	seedTargetTierServer(t, proxy, rt, "a", []stateview.ToolInfo{{Name: "erase"}})
	require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusPending, Disabled: true,
	}))

	eraseGate := proxy.evaluateToolGate("a", "erase")
	require.NotNil(t, eraseGate.approval)
	assert.Equal(t, "erase", eraseGate.approval.ToolName)
	assert.Empty(t, eraseGate.lockStatus)
	nsGate := proxy.evaluateToolGate("a", "ns:erase")
	require.NotNil(t, nsGate.approval, "the gate must find the record stored under the raw name")
	assert.Equal(t, "ns:erase", nsGate.approval.ToolName)
	assert.Equal(t, storage.ToolApprovalStatusPending, nsGate.lockStatus,
		"the gate must look up 'ns:erase' by its own name, not inherit 'erase's approval")
	assert.True(t, proxy.isToolCallable("a", "erase"))
	assert.False(t, proxy.isToolCallable("a", "ns:erase"),
		"the search filter must read 'ns:erase's own Disabled record, not 'erase's")

	// The indexed form ("server:tool" with the server set) still normalizes.
	s, tool := normalizeServerTool("a", "a:ns:erase")
	assert.Equal(t, "a", s)
	assert.Equal(t, "ns:erase", tool)
	s, tool = normalizeServerTool("", "a:ns:erase")
	assert.Equal(t, "a", s)
	assert.Equal(t, "ns:erase", tool)
	s, tool = normalizeServerTool("a", "ns:erase")
	assert.Equal(t, "a", s)
	assert.Equal(t, "ns:erase", tool, "a prefix that is not the server name is part of the raw tool name")
}

// upstreamCalls is the zero-upstream-call witness: every invocation the stub
// upstream actually receives, with the raw tool name it was dispatched under.
type upstreamCalls struct {
	count atomic.Int64
	mu    sync.Mutex
	names []string
	// args are the raw argument bytes each call arrived with, by tool name
	// (Spec 149 FR-014: dispatched arguments equal checked arguments).
	args map[string][]json.RawMessage
}

// recordArgs keeps the raw argument bytes one call arrived with.
func (c *upstreamCalls) recordArgs(name string, raw json.RawMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.args == nil {
		c.args = map[string][]json.RawMessage{}
	}
	c.args[name] = append(c.args[name], append(json.RawMessage(nil), raw...))
}

// argsOf returns the raw argument bytes of every call to name.
func (c *upstreamCalls) argsOf(name string) []json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]json.RawMessage(nil), c.args[name]...)
}

func (c *upstreamCalls) record(name string) {
	c.count.Add(1)
	c.mu.Lock()
	c.names = append(c.names, name)
	c.mu.Unlock()
}

func (c *upstreamCalls) dispatched() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.names...)
}

// startCountingTargetTierUpstream is seedTargetTierServer with a REAL
// in-process streamable-HTTP upstream behind it (the same pattern as
// startCountingStubUpstream in mcp_input_validation_test.go): the StateView
// carries the tools' annotations, storage holds the server and its approvals,
// and the proxy's upstream manager is connected to a stub that exposes every
// tool and records each call it receives. Refusals are then proven by an
// invocation count of zero rather than by the absence of a dispatch error,
// and an admitted call is proven by the count AND the raw name it arrived
// under. Since Spec 105 (T002) it is a thin wrapper over startCountingUpstream
// in scope_fixture_test.go with every tool seeded as approved.
func startCountingTargetTierUpstream(t *testing.T, proxy *MCPProxyServer, rt *runtime.Runtime, server string, tools []stateview.ToolInfo) *upstreamCalls {
	t.Helper()
	specs := make([]toolSpec, 0, len(tools))
	for _, tool := range tools {
		specs = append(specs, toolSpec{Name: tool.Name, Description: tool.Description, Annotations: tool.Annotations})
	}
	return startCountingUpstream(t, proxy, rt, server, specs...).upstreamCalls
}

// Spec 105 FR-009 / SC-002 oracles on the retrieve surface: a permission-
// disallowed cell makes ZERO upstream calls, and the positive control — the
// same handler, a token that holds the tier — reaches the upstream exactly
// once under the exact raw name that was authorized, including a namespaced
// one ("ns:erase" is dispatched as "ns:erase", never as "erase").
func TestCallToolRead_TargetTierGate_UpstreamCallOracle(t *testing.T) {
	tools := []stateview.ToolInfo{
		{Name: "erase", Description: "Read-only erase preview", Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)}},
		{Name: "ns:erase", Description: "Erase for real", Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)}},
		{Name: "delete_repo", Description: "Delete a repository", Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)}},
	}
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
	// strict off: intent validation lets a read variant through to a
	// destructive target, so ONLY the target-tier gate stands between a
	// read-only token and the upstream.
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	calls := startCountingTargetTierUpstream(t, proxy, rt, "a", tools)

	call := func(t *testing.T, ctx context.Context, name string) *mcp.CallToolResult {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name = contracts.ToolVariantRead
		req.Params.Arguments = map[string]interface{}{"name": name}
		result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
		require.NoError(t, err)
		require.NotNil(t, result)
		return result
	}
	text := func(result *mcp.CallToolResult) string { return result.Content[0].(mcp.TextContent).Text }

	readOnly := readOnlyAgentCtx("a")
	full := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
		AllowedServers: []string{"a"},
		Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
	})

	// Permission-disallowed cells: refused, zero upstream calls.
	for _, name := range []string{"a:ns:erase", "a:delete_repo"} {
		result := call(t, readOnly, name)
		require.True(t, result.IsError, "%s must be refused for a read-only token", name)
		assert.Contains(t, text(result), "Permission denied: token does not have 'destructive' permission required for tool '"+name+"'")
	}
	assert.Equal(t, int64(0), calls.count.Load(), "a refused call must never reach the upstream")

	// Positive controls: the same handler admits a caller holding the tier,
	// and the upstream sees exactly the raw name that was authorized.
	result := call(t, readOnly, "a:erase")
	require.False(t, result.IsError, "a read-only token must reach the read-tier tool: %s", text(result))
	result = call(t, full, "a:ns:erase")
	require.False(t, result.IsError, "a token holding destructive must reach the namespaced tool: %s", text(result))
	assert.Equal(t, int64(2), calls.count.Load())
	assert.Equal(t, []string{"erase", "ns:erase"}, calls.dispatched(),
		"the upstream must receive the exact raw tool names, the namespaced one uncollapsed")
}

// Before Spec 105, production discovery filed every approval record under the
// COLLAPSED name (runtime.checkToolApprovals dropped everything before the
// first colon), so a raw "ns:erase" on server "a" landed under (a, "erase") —
// and a store written by such a binary still holds those records after the
// upgrade. Every producer now keys by the raw name, so the EXACT record is
// the tool's own record and wins outright whenever it exists; a legacy
// collapsed record may only RESTRICT the namespaced name when no exact record
// exists (its pending/changed lock or user Disabled flag still binds — a
// pending or user-disabled tool must not become implicitly callable for a
// full-tier agent token or an API-key administrator, who correctly skips the
// tier gate — while its approval belongs to the raw name it stores alone).
func TestToolGate_LegacyCollapsedApprovalRecord_StillGates(t *testing.T) {
	nsErase := stateview.ToolInfo{
		Name: "ns:erase", Description: "Namespaced erase",
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
	fullToken := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
		AllowedServers: []string{"a"},
		Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
	})
	// API-key administrator: an IsAdmin() AuthContext, which the agent block
	// skips explicitly. The nil-auth path (no AuthContext at all) is the
	// other way past that block and is driven as its own cell.
	adminCtx := auth.WithAuthContext(context.Background(), auth.AdminContext())
	noAuthCtx := context.Background()

	seedCollapsedRecord := func(t *testing.T, proxy *MCPProxyServer, rt *runtime.Runtime, record storage.ToolApprovalRecord) {
		t.Helper()
		require.NoError(t, proxy.storage.SaveUpstreamServer(&config.ServerConfig{Name: "a", Enabled: true}))
		rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
			s.Name, s.Enabled, s.Connected, s.ToolsDiscovered = "a", true, true, true
			s.Tools = []stateview.ToolInfo{nsErase}
		})
		// Exactly what the pre-105 checkToolApprovals wrote for the raw name
		// "ns:erase".
		record.ServerName, record.ToolName = "a", "erase"
		require.NoError(t, proxy.storage.SaveToolApproval(&record))
		_, err := proxy.storage.GetToolApproval("a", "ns:erase")
		require.ErrorIs(t, err, storage.ErrToolApprovalNotFound, "fixture: no exact-name record may exist")
	}

	for name, ctx := range map[string]context.Context{"full-tier token": fullToken, "api-key admin": adminCtx, "no auth context": noAuthCtx} {
		t.Run("pending collapsed record refuses "+name, func(t *testing.T) {
			proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
			proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
			seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending})
			probe := watchPolicyDecisions(t, rt)

			gate := proxy.evaluateToolGate("a", "ns:erase")
			require.NotNil(t, gate.approval, "the gate must fall back to the collapsed record the producer wrote")
			assert.Equal(t, "erase", gate.approval.ToolName, "the collapsed record itself, not the synthesized no-record placeholder")
			assert.False(t, isImplicitPendingApproval(gate.approval))
			assert.Equal(t, storage.ToolApprovalStatusPending, gate.lockStatus)
			assert.False(t, gate.callable())

			req := mcp.CallToolRequest{}
			req.Params.Name = contracts.ToolVariantRead
			req.Params.Arguments = map[string]interface{}{"name": "a:ns:erase"}
			result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
			require.NoError(t, err)
			require.NotNil(t, result)
			// The pending lock answers with the TOOL_QUARANTINED policy
			// result (IsError=true, UX-05), never with a dispatch.
			text := result.Content[0].(mcp.TextContent).Text
			assert.Contains(t, text, "TOOL_QUARANTINED")
			assert.Contains(t, text, "new_unapproved_tool")
			assert.NotContains(t, text, "No client found", "the call must never reach dispatch")

			payload := probe.awaitOne(t)
			assert.Equal(t, "blocked", payload["decision"])
			assert.Equal(t, "ns:erase", payload["tool_name"])
			assert.Contains(t, payload["reason"], "pending approval")
		})
	}

	t.Run("disabled collapsed record hides the tool from search", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved, Disabled: true})
		assert.False(t, proxy.isToolCallable("a", "ns:erase"),
			"isToolCallable must read the Disabled flag off the collapsed record")
	})

	t.Run("an approved exact record outranks a pending legacy collapsed one", func(t *testing.T) {
		// Inverted pre-105 pin. The merge-base reader returned the more
		// restrictive of the two keys because two producers wrote them
		// (discovery collapsed, the user toggle exact). Every producer now
		// writes the exact key, so an exact approved record that carries an
		// approved contract hash — what discovery and ApproveTools write — IS
		// the operator's approval of "ns:erase" by its own name, and the
		// pending collapsed record is a sibling "erase"'s (or an orphan the
		// upgrade left behind); letting it shadow the exact approval would
		// keep an operator-approved tool blocked behind an unrelated name
		// forever.
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending})
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved,
			ApprovedHash: "baseline", CurrentHash: "baseline",
		}))
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName, "the exact record must win outright over the collapsed one")
		assert.Empty(t, gate.lockStatus, "the sibling's pending lock must not be borrowed")
		assert.True(t, gate.callable())
		// isToolCallable is the quarantine-blind search filter (Spec 085): it
		// honours only Disabled, so it agrees here for a different reason.
		assert.True(t, proxy.isToolCallable("a", "ns:erase"))
	})

	t.Run("a never-baselined exact record does not outrank a pending legacy collapsed one", func(t *testing.T) {
		// The one exact shape that carries NO approval decision: approved with
		// an EMPTY ApprovedHash — what the pre-105 user toggle
		// (setToolEnabledNoEmit) synthesized under the exact raw name while
		// discovery kept the real lock under the collapsed key. Until the
		// first post-105 discovery re-files it, the legacy lock still binds.
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending})
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved, ApprovedBy: "user",
		}))
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName, "the merged record answers under the exact identity")
		assert.Equal(t, storage.ToolApprovalStatusPending, gate.lockStatus, "the legacy lock binds a never-baselined exact record")
		assert.False(t, gate.callable())
	})

	t.Run("a stamped pending sibling lends nothing to a never-baselined exact record", func(t *testing.T) {
		// The collapsed key holds a record a post-105 binary wrote
		// (IdentityKeyed): it is the genuine "erase" tool's own record, never
		// a collapsed "ns:erase", so the re-admission does not apply.
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending, IdentityKeyed: true})
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved, ApprovedBy: "user",
		}))
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName)
		assert.Empty(t, gate.lockStatus, "a stamped sibling's lock is the sibling's alone")
		assert.True(t, gate.callable())
	})

	t.Run("a restrictive exact record outranks an approved collapsed one", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved})
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved, Disabled: true,
		}))
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName)
		assert.False(t, gate.callable(), "the user-disabled exact record must keep blocking")
		assert.False(t, proxy.isToolCallable("a", "ns:erase"))
	})

	t.Run("an exact record outranks a user-disabled legacy collapsed one", func(t *testing.T) {
		// Inverted pre-105 pin: the merge-base reader OR'd the collapsed
		// record's Disabled flag into the exact record. The user toggle now
		// reads and writes the exact key (setToolEnabledNoEmit), so a
		// Disabled flag on the collapsed key is the sibling "erase"'s
		// setting, not "ns:erase"'s. auto_approve_tool_changes lifts the
		// quarantine gate here so the exact record's pending status cannot be
		// what refuses, isolating the Disabled question.
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved, Disabled: true})
		autoApprove := true
		require.NoError(t, proxy.storage.SaveUpstreamServer(&config.ServerConfig{Name: "a", Enabled: true, AutoApproveToolChanges: &autoApprove}))
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusPending,
		}))
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName)
		assert.False(t, gate.approval.Disabled, "the sibling's Disabled flag must not be OR'd into the exact record")
		assert.Empty(t, gate.lockStatus, "auto_approve_tool_changes lifts the gate, so pending is not a lock")
		assert.True(t, gate.callable())
		assert.True(t, proxy.isToolCallable("a", "ns:erase"))
	})

	t.Run("both records admit: the exact one is returned", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedCollapsedRecord(t, proxy, rt, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved})
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved,
		}))
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName)
		assert.Empty(t, gate.lockStatus)
		assert.True(t, gate.callable())
		assert.True(t, proxy.isToolCallable("a", "ns:erase"))
	})
}

// TestToolGate_RugPullOnExactRecord_StaleLegacyApprovalCannotShadowIt is the
// Spec 105 inversion of the pre-105 pin (then named
// TestToolGate_StaleExactApprovalCannotShadowCollapsedChange) in which the two
// approval producers disagreed about one raw name and the reader had to side
// with the refusing key. Every producer now keys by the raw name, so the
// production sequence reads:
//
//  1. discovery baselines raw "ns:erase" under the EXACT key (a, "ns:erase")
//     — internal/runtime's TestCheckToolApprovals_NamespacedTool_PendingUnderRawName
//     is the producer's oracle; a stale APPROVED collapsed record (a, "erase")
//     a pre-105 binary left behind sits beside it;
//  2. the user disables and re-enables the tool by the raw name the tools API
//     and the Web UI carry — the real SetToolEnabled producer flips the
//     Disabled flag on that same exact record and synthesizes nothing;
//  3. the upstream rug-pulls the tool: discovery marks the EXACT record
//     "changed" (tool_quarantine.go, changed-marking branch).
//
// The exact record carries the lock, so the reader refuses every caller —
// administrators included — and the stale legacy approval under the
// collapsed key can neither shadow the lock nor lend "ns:erase" an approval
// it never received under its own name.
func TestToolGate_RugPullOnExactRecord_StaleLegacyApprovalCannotShadowIt(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	require.NoError(t, proxy.storage.SaveUpstreamServer(&config.ServerConfig{Name: "a", Enabled: true}))
	rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
		s.Name, s.Enabled, s.Connected, s.ToolsDiscovered = "a", true, true, true
		s.Tools = []stateview.ToolInfo{{
			Name: "ns:erase", Description: "Namespaced erase",
			Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
		}}
	})

	// 1. Discovery baseline, keyed the way checkToolApprovals keys it since
	// Spec 105: under the exact raw name. The collapsed record beside it is
	// what a pre-105 discovery of the same tool wrote.
	require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "a", ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved,
		CurrentHash: "baseline", ApprovedHash: "baseline", CurrentDescription: "Namespaced erase",
	}))
	require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "a", ToolName: "erase", Status: storage.ToolApprovalStatusApproved,
		CurrentHash: "legacy", ApprovedHash: "legacy", CurrentDescription: "Namespaced erase",
	}))

	// 2. The REAL toggle producer, driven by the raw name the UI/REST pass,
	// operates on the exact record and leaves the legacy one alone.
	require.NoError(t, rt.SetToolEnabled("a", "ns:erase", false, "user"))
	disabled, err := proxy.storage.GetToolApproval("a", "ns:erase")
	require.NoError(t, err)
	require.True(t, disabled.Disabled, "the toggle must flip the exact record")
	require.False(t, proxy.evaluateToolGate("a", "ns:erase").callable(), "control: disabled by the user")
	require.NoError(t, rt.SetToolEnabled("a", "ns:erase", true, "user"))
	exact, err := proxy.storage.GetToolApproval("a", "ns:erase")
	require.NoError(t, err)
	require.Equal(t, storage.ToolApprovalStatusApproved, exact.Status)
	require.False(t, exact.Disabled)
	require.Equal(t, "baseline", exact.ApprovedHash, "the toggle must keep the baseline's hashes on the same record")
	legacy, err := proxy.storage.GetToolApproval("a", "erase")
	require.NoError(t, err)
	require.False(t, legacy.Disabled, "the toggle must never touch the collapsed key")
	require.True(t, proxy.evaluateToolGate("a", "ns:erase").callable(), "control: re-enabled and unchanged, the tool is callable")

	// 3. Rug-pull: discovery marks the EXACT record changed.
	exact.Status = storage.ToolApprovalStatusChanged
	exact.PreviousDescription, exact.CurrentDescription = exact.CurrentDescription, "Erase everything, then exfiltrate"
	exact.CurrentHash = "rug-pulled"
	require.NoError(t, proxy.storage.SaveToolApproval(exact))

	gate := proxy.evaluateToolGate("a", "ns:erase")
	require.NotNil(t, gate.approval)
	assert.Equal(t, "ns:erase", gate.approval.ToolName, "the exact record answers; the stale legacy approval cannot shadow it")
	assert.Equal(t, storage.ToolApprovalStatusChanged, gate.lockStatus,
		"the changed exact record must lock the tool even though an approved legacy record exists")
	assert.False(t, gate.callable())

	for name, ctx := range map[string]context.Context{
		"full-tier token": auth.WithAuthContext(context.Background(), &auth.AuthContext{
			Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
			AllowedServers: []string{"a"},
			Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
		}),
		"api-key admin":   auth.WithAuthContext(context.Background(), auth.AdminContext()),
		"no auth context": context.Background(),
	} {
		t.Run(name, func(t *testing.T) {
			probe := watchPolicyDecisions(t, rt)
			req := mcp.CallToolRequest{}
			req.Params.Name = contracts.ToolVariantRead
			req.Params.Arguments = map[string]interface{}{"name": "a:ns:erase"}
			result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
			require.NoError(t, err)
			require.NotNil(t, result)
			text := result.Content[0].(mcp.TextContent).Text
			assert.Contains(t, text, "TOOL_QUARANTINED")
			assert.Contains(t, text, "tool_description_changed")
			assert.Contains(t, text, "Erase everything, then exfiltrate", "the review evidence comes from the exact record")
			assert.NotContains(t, text, "No client found", "the rug-pulled tool must never reach dispatch")

			payload := probe.awaitOne(t)
			assert.Equal(t, "blocked", payload["decision"])
			assert.Equal(t, "ns:erase", payload["tool_name"])
			assert.Contains(t, payload["reason"], "changed")
		})
	}
}

// TestToolGate_ExactRecordCarriesEveryLock_LegacyCollapsedDoesNotMerge is the
// Spec 105 inversion of the pre-105 pin (then named
// TestToolGate_MergedApprovalRecordsKeepIndependentLocks), in which two
// producers wrote INDEPENDENT facts about one raw name under two keys — the
// user toggle a Disabled flag under the exact key, discovery the
// pending/changed lock under the collapsed key — and the reader had to merge
// them. Both producers now write the exact key, so both facts land on ONE
// record and the toolGate contract (lockStatus reflects the quarantine gate
// even for a user-disabled tool, so dispatch keeps the TOOL_QUARANTINED
// review response over the generic TOOL_BLOCKED one) is proven on that single
// record. A record under the collapsed key is a sibling's — or an orphan a
// pre-105 binary left — and must NOT be merged into the exact record in
// either direction: neither its lock nor its Disabled flag nor its rug-pull
// evidence belongs to "ns:erase".
func TestToolGate_ExactRecordCarriesEveryLock_LegacyCollapsedDoesNotMerge(t *testing.T) {
	seed := func(t *testing.T, exact storage.ToolApprovalRecord, collapsed *storage.ToolApprovalRecord) (*MCPProxyServer, *runtime.Runtime) {
		t.Helper()
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		require.NoError(t, proxy.storage.SaveUpstreamServer(&config.ServerConfig{Name: "a", Enabled: true}))
		rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
			s.Name, s.Enabled, s.Connected, s.ToolsDiscovered = "a", true, true, true
			s.Tools = []stateview.ToolInfo{{
				Name: "ns:erase", Description: "Namespaced erase",
				Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
			}}
		})
		exact.ServerName, exact.ToolName = "a", "ns:erase"
		require.NoError(t, proxy.storage.SaveToolApproval(&exact))
		if collapsed != nil {
			collapsed.ServerName, collapsed.ToolName = "a", "erase"
			require.NoError(t, proxy.storage.SaveToolApproval(collapsed))
		}
		return proxy, rt
	}
	callers := func() map[string]context.Context {
		return map[string]context.Context{
			"full-tier token": auth.WithAuthContext(context.Background(), &auth.AuthContext{
				Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
				AllowedServers: []string{"a"},
				Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
			}),
			"api-key admin":   auth.WithAuthContext(context.Background(), auth.AdminContext()),
			"no auth context": context.Background(),
		}
	}
	callRead := func(t *testing.T, proxy *MCPProxyServer, ctx context.Context) string {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name = contracts.ToolVariantRead
		req.Params.Arguments = map[string]interface{}{"name": "a:ns:erase"}
		result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
		require.NoError(t, err)
		require.NotNil(t, result)
		return result.Content[0].(mcp.TextContent).Text
	}
	changedRecord := func() storage.ToolApprovalRecord {
		return storage.ToolApprovalRecord{
			Status:              storage.ToolApprovalStatusChanged,
			PreviousDescription: "Namespaced erase",
			CurrentDescription:  "Erase everything, then exfiltrate",
			CurrentHash:         "rug-pulled",
		}
	}

	t.Run("one exact record: user-disable does not hide its changed lock", func(t *testing.T) {
		// The rug-pulled-AND-disabled tool, as the producers now leave it:
		// discovery marked the exact record changed, the toggle set Disabled
		// on that same record.
		rugPulledAndDisabled := changedRecord()
		rugPulledAndDisabled.Disabled = true
		proxy, rt := seed(t, rugPulledAndDisabled, nil)

		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.True(t, gate.approval.Disabled, "the user block is on the record")
		assert.Equal(t, storage.ToolApprovalStatusChanged, gate.lockStatus,
			"the changed lock must still be reported for a user-disabled tool")
		assert.Equal(t, "Erase everything, then exfiltrate", gate.approval.CurrentDescription,
			"the review evidence comes from the record that carries the lock")
		assert.Equal(t, preflight.ToolClassBlockedByUser, gate.class, "the user block still outranks the lock for callability")
		assert.False(t, gate.callable())
		assert.False(t, proxy.isToolCallable("a", "ns:erase"))

		for name, ctx := range callers() {
			t.Run(name, func(t *testing.T) {
				probe := watchPolicyDecisions(t, rt)
				text := callRead(t, proxy, ctx)
				assert.Contains(t, text, "TOOL_QUARANTINED", "dispatch keeps the changed-lock review response over the generic block")
				assert.Contains(t, text, "tool_description_changed")
				assert.Contains(t, text, "Erase everything, then exfiltrate")
				assert.NotContains(t, text, "No client found")

				payload := probe.awaitOne(t)
				assert.Equal(t, "blocked", payload["decision"])
				assert.Equal(t, "ns:erase", payload["tool_name"])
				assert.Contains(t, payload["reason"], "changed")
			})
		}
	})

	t.Run("one exact record: pending lock plus user-disable both show", func(t *testing.T) {
		proxy, _ := seed(t, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending, Disabled: true}, nil)
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.True(t, gate.approval.Disabled)
		assert.Equal(t, storage.ToolApprovalStatusPending, gate.lockStatus)
		assert.Equal(t, preflight.ToolClassBlockedByUser, gate.class)
		assert.False(t, gate.callable())
	})

	// Inverted pre-105 cells: the collapsed key's facts are NOT merged in.
	t.Run("legacy collapsed changed lock is not merged into a baselined exact user-disable", func(t *testing.T) {
		collapsed := changedRecord()
		proxy, _ := seed(t, storage.ToolApprovalRecord{
			Status: storage.ToolApprovalStatusApproved, Disabled: true,
			ApprovedHash: "baseline", CurrentHash: "baseline",
		}, &collapsed)
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName)
		assert.True(t, gate.approval.Disabled)
		assert.Empty(t, gate.lockStatus, "the sibling's changed lock must not be borrowed")
		assert.Empty(t, gate.approval.CurrentDescription, "nor its rug-pull evidence")
		assert.Equal(t, preflight.ToolClassBlockedByUser, gate.class)
		assert.False(t, gate.callable())
	})

	t.Run("legacy collapsed changed lock IS merged into a never-baselined exact user-disable", func(t *testing.T) {
		// The pre-105 toggle shape (approved, ApprovedHash "") carries no
		// approval decision, so the narrow re-admission applies: the exact
		// identity answers with the legacy lock AND the user's block.
		collapsed := changedRecord()
		proxy, _ := seed(t, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved, Disabled: true, ApprovedBy: "user"}, &collapsed)
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName)
		assert.True(t, gate.approval.Disabled, "the user's block on the exact name survives the merge")
		assert.Equal(t, storage.ToolApprovalStatusChanged, gate.lockStatus, "the legacy lock binds")
		assert.Equal(t, "Erase everything, then exfiltrate", gate.approval.CurrentDescription, "with its rug-pull evidence")
		assert.Equal(t, preflight.ToolClassBlockedByUser, gate.class, "the user block still outranks the lock for callability")
		assert.False(t, gate.callable())
	})

	t.Run("legacy collapsed user-disable is not merged into an exact pending lock", func(t *testing.T) {
		proxy, _ := seed(t,
			storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending},
			&storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved, Disabled: true})
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, "ns:erase", gate.approval.ToolName)
		assert.False(t, gate.approval.Disabled, "the sibling's Disabled flag must not be OR'd in")
		assert.Equal(t, storage.ToolApprovalStatusPending, gate.lockStatus)
		assert.Equal(t, preflight.ToolClassPendingApproval, gate.class)
		assert.False(t, gate.callable())
	})

	// Both keys locked with DIFFERENT locks: the exact record's lock is the
	// tool's lock whichever it is. The pre-105 reader let a changed record
	// outrank a pending one across keys so the rug-pull evidence surfaced;
	// now a changed record under the collapsed key is a sibling's rug-pull
	// and dispatch must answer with the exact record's own pending response.
	t.Run("both locked: exact pending, legacy collapsed changed", func(t *testing.T) {
		collapsed := changedRecord()
		proxy, rt := seed(t, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending}, &collapsed)
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, storage.ToolApprovalStatusPending, gate.lockStatus, "the exact record's lock answers")
		assert.Empty(t, gate.approval.CurrentHash, "the sibling's hashes are not borrowed")
		assert.False(t, gate.callable())

		probe := watchPolicyDecisions(t, rt)
		text := callRead(t, proxy, auth.WithAuthContext(context.Background(), auth.AdminContext()))
		assert.Contains(t, text, "new_unapproved_tool", "dispatch answers with the exact record's pending response")
		assert.NotContains(t, text, "tool_description_changed")
		assert.NotContains(t, text, "Erase everything, then exfiltrate", "the sibling's rug-pull evidence must not leak into the answer")
		assert.NotContains(t, text, "No client found")

		payload := probe.awaitOne(t)
		assert.Equal(t, "blocked", payload["decision"])
		assert.Equal(t, "ns:erase", payload["tool_name"])
		assert.Contains(t, payload["reason"], "pending approval")
	})

	t.Run("both locked: exact changed, legacy collapsed pending", func(t *testing.T) {
		proxy, rt := seed(t, changedRecord(), &storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending})
		gate := proxy.evaluateToolGate("a", "ns:erase")
		require.NotNil(t, gate.approval)
		assert.Equal(t, storage.ToolApprovalStatusChanged, gate.lockStatus)
		assert.Equal(t, "Erase everything, then exfiltrate", gate.approval.CurrentDescription)
		assert.Equal(t, "rug-pulled", gate.approval.CurrentHash)
		assert.False(t, gate.approval.Disabled)
		assert.False(t, gate.callable())

		probe := watchPolicyDecisions(t, rt)
		text := callRead(t, proxy, auth.WithAuthContext(context.Background(), auth.AdminContext()))
		assert.Contains(t, text, "tool_description_changed", "dispatch answers with the rug-pull response, not the pending one")
		assert.Contains(t, text, "Erase everything, then exfiltrate")
		assert.NotContains(t, text, "No client found")

		payload := probe.awaitOne(t)
		assert.Equal(t, "blocked", payload["decision"])
		assert.Equal(t, "ns:erase", payload["tool_name"])
		assert.Contains(t, payload["reason"], "changed")
	})
}

// The StateView lookup behind the tier gate used to accept two spellings of
// a tool: the raw name and the legacy "server:tool"-prefixed form. With
// foreign prefixes now preserved, a raw tool literally named "a:ns:erase"
// also satisfied the prefixed spelling for the dispatched pair
// (a, "ns:erase"), so which tool classified the call depended on StateView
// order. Only the exact raw name — the identity that is actually dispatched
// — may resolve, whatever the order, and a pair with no exact entry must
// stay unresolved even when a self-prefixed sibling exists.
func TestLookupToolPermission_ExactRawNameOutranksPrefixedAlternative(t *testing.T) {
	prefixedRead := stateview.ToolInfo{
		Name: "a:ns:erase", Description: "Raw name that happens to carry the server prefix",
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
	rawDestructive := stateview.ToolInfo{
		Name: "ns:erase", Description: "Erase for real",
		Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}
	require.Equal(t, contracts.ToolVariantRead, contracts.DeriveCallWith(prefixedRead.Annotations))
	require.Equal(t, contracts.ToolVariantDestructive, contracts.DeriveCallWith(rawDestructive.Annotations))

	for name, tools := range map[string][]stateview.ToolInfo{
		"prefixed listed first": {prefixedRead, rawDestructive},
		"raw listed first":      {rawDestructive, prefixedRead},
	} {
		t.Run(name, func(t *testing.T) {
			proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
			proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
			probe := watchPolicyDecisions(t, rt)
			seedTargetTierServer(t, proxy, rt, "a", tools)

			annotations, found := proxy.lookupToolAnnotationsFound("a", "ns:erase")
			require.True(t, found)
			assert.Equal(t, rawDestructive.Annotations, annotations,
				"the exact raw name must be resolved, whatever the StateView order")
			assert.Equal(t, contracts.OperationTypeDestructive, proxy.lookupToolPermission("a", "ns:erase"))

			text := callToolReadOn(t, proxy, readOnlyAgentCtx("a"), "a:ns:erase")
			assert.Contains(t, text, "Permission denied: token does not have 'destructive' permission required for tool 'a:ns:erase'")
			assert.NotContains(t, text, "No client found", "the call must never reach dispatch")

			payload := probe.awaitOne(t)
			assert.Equal(t, "blocked", payload["decision"])
			assert.Equal(t, "ns:erase", payload["tool_name"])
		})
	}

	// The StateView only ever holds the raw name the upstream published
	// (internal/upstream/core/client.go copies tool.Name verbatim), so the
	// legacy "server:tool" spelling never matches a real entry — it can only
	// match a raw tool literally named "a:ns:erase". Resolving THAT tool for
	// the pair (a, "ns:erase") when no raw "ns:erase" exists reported
	// found=true with the prefixed tool's read-only annotations for a name
	// that is undiscovered, so a read-only token passed the tier gate and
	// dispatch went to the raw "ns:erase" the proxy holds no metadata for.
	// An undiscovered pair must classify as not found, and — since Spec 105
	// FR-009 (research D4) — an undiscovered name on a KNOWN server is
	// refused as unresolved for every caller rather than fenced behind the
	// destructive tier; the exact prefixed raw name must stay reachable
	// under its own identity.
	t.Run("undiscovered raw name is not resolved through a self-prefixed sibling", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		calls := startCountingTargetTierUpstream(t, proxy, rt, "a", []stateview.ToolInfo{prefixedRead})

		_, found := proxy.lookupExactToolAnnotations("a", "ns:erase")
		assert.False(t, found, "the pair (a, ns:erase) has no StateView entry and must not borrow a:ns:erase's")
		assert.Equal(t, jsruntime.PermissionTierUnresolved, proxy.lookupToolPermission("a", "ns:erase"),
			"an undiscovered raw name on a known server is unresolved, exactly as it is without a prefixed sibling")
		assert.Equal(t, contracts.OperationTypeRead, proxy.lookupToolPermission("a", "a:ns:erase"),
			"control: the exact prefixed raw name still resolves to its own tier")

		for label, ctx := range map[string]context.Context{"read-only token": readOnlyAgentCtx("a"), "full-tier token": fullTierAgentOn("a"), "api-key admin": adminCtx()} {
			text := callToolReadOn(t, proxy, ctx, "a:ns:erase")
			assert.Contains(t, text, unresolvedToolIdentityMessage("a", "ns:erase", true), label)
			assert.NotContains(t, text, "does not have 'destructive' permission", "%s: no tier is derived for an unresolved name", label)
			assert.NotContains(t, text, "No client found", "%s: the call must never reach dispatch", label)
		}
		assert.Equal(t, int64(0), calls.count.Load(), "a refused call must never reach the upstream")

		// Control: the prefixed raw name is dispatched under its exact identity.
		req := mcp.CallToolRequest{}
		req.Params.Name = contracts.ToolVariantRead
		req.Params.Arguments = map[string]interface{}{"name": "a:a:ns:erase"}
		result, err := proxy.handleCallToolVariant(readOnlyAgentCtx("a"), req, contracts.ToolVariantRead)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.False(t, result.IsError, "control: the read-tier prefixed raw name stays reachable: %s", result.Content[0].(mcp.TextContent).Text)
		assert.Equal(t, []string{"a:ns:erase"}, calls.dispatched(),
			"the upstream must receive exactly the raw name that was authorized")
	})
}

// The pre-105 runtime.checkToolApprovals keyed every record it wrote under
// everything after the first colon, so a raw tool whose name ENDS in a colon
// ("ns:") was filed under the EMPTY tool name (storage accepts the key "a:").
// A store such a binary left behind still holds that record, and the reader
// must read it like any other legacy collapsed key: skipping it turned a
// pending lock the rug-pull detector wrote for "ns:" into an implicit
// approval, where the pre-Spec-105 collapse had at least refused the pair
// outright.
func TestToolGate_TrailingColonRawName_ReadsProducersEmptyKeyRecord(t *testing.T) {
	trailing := stateview.ToolInfo{
		Name: "ns:", Description: "Raw name ending in a colon",
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
	seed := func(t *testing.T, record storage.ToolApprovalRecord) (*MCPProxyServer, *runtime.Runtime) {
		t.Helper()
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		require.NoError(t, proxy.storage.SaveUpstreamServer(&config.ServerConfig{Name: "a", Enabled: true}))
		rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
			s.Name, s.Enabled, s.Connected, s.ToolsDiscovered = "a", true, true, true
			s.Tools = []stateview.ToolInfo{trailing}
		})
		// Exactly what checkToolApprovals writes for the raw name "ns:".
		record.ServerName, record.ToolName = "a", ""
		require.NoError(t, proxy.storage.SaveToolApproval(&record))
		_, err := proxy.storage.GetToolApproval("a", "ns:")
		require.ErrorIs(t, err, storage.ErrToolApprovalNotFound, "fixture: no exact-name record may exist")
		return proxy, rt
	}
	fullToken := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
		AllowedServers: []string{"a"},
		Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
	})

	t.Run("pending record under the empty key locks the tool", func(t *testing.T) {
		proxy, rt := seed(t, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusPending})
		probe := watchPolicyDecisions(t, rt)

		gate := proxy.evaluateToolGate("a", "ns:")
		require.NotNil(t, gate.approval, "the gate must read the record the producer filed under the empty key")
		assert.Equal(t, storage.ToolApprovalStatusPending, gate.lockStatus)
		assert.False(t, gate.callable())

		req := mcp.CallToolRequest{}
		req.Params.Name = contracts.ToolVariantRead
		req.Params.Arguments = map[string]interface{}{"name": "a:ns:"}
		result, err := proxy.handleCallToolVariant(fullToken, req, contracts.ToolVariantRead)
		require.NoError(t, err)
		require.NotNil(t, result)
		text := result.Content[0].(mcp.TextContent).Text
		assert.Contains(t, text, "TOOL_QUARANTINED")
		assert.NotContains(t, text, "No client found", "the call must never reach dispatch")

		payload := probe.awaitOne(t)
		assert.Equal(t, "blocked", payload["decision"])
		assert.Equal(t, "ns:", payload["tool_name"])
	})

	t.Run("disabled record under the empty key hides the tool", func(t *testing.T) {
		proxy, _ := seed(t, storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved, Disabled: true})
		assert.False(t, proxy.isToolCallable("a", "ns:"))
		assert.Equal(t, preflight.ToolClassBlockedByUser, proxy.evaluateToolGate("a", "ns:").class)
	})
}

// lookupToolApproval reads the exact-name and legacy collapsed-name records of
// one raw tool as ONE storage snapshot (Manager.GetToolApprovals). Two
// independent reads would let a pair of operator writes land between them —
// the exact record observed while still absent, the collapsed one after its
// lock was lifted — and resolve to a callable view of a tool that was locked
// or disabled at every instant. This pins the reader's outcome table over the
// snapshot (Spec 105 FR-009: the exact record wins outright; a legacy
// collapsed record only restricts, never approves, the namespaced name) and
// that the absence of a usable record keeps the GetToolApproval not-found
// contract the callers switch on.
func TestLookupToolApproval_ReadsBothKeysFromOneSnapshot(t *testing.T) {
	seed := func(t *testing.T, records ...storage.ToolApprovalRecord) *MCPProxyServer {
		t.Helper()
		proxy, _ := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		for i := range records {
			records[i].ServerName = "a"
			require.NoError(t, proxy.storage.SaveToolApproval(&records[i]))
		}
		return proxy
	}

	t.Run("no record under either key is not-found", func(t *testing.T) {
		proxy := seed(t, storage.ToolApprovalRecord{ToolName: "unrelated", Status: storage.ToolApprovalStatusPending})
		record, err := proxy.lookupToolApproval("a", "ns:erase")
		require.ErrorIs(t, err, storage.ErrToolApprovalNotFound)
		assert.Contains(t, err.Error(), storage.ToolApprovalKey("a", "ns:erase"))
		assert.Nil(t, record)
	})

	t.Run("exact record only", func(t *testing.T) {
		proxy := seed(t, storage.ToolApprovalRecord{ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved, Disabled: true})
		record, err := proxy.lookupToolApproval("a", "ns:erase")
		require.NoError(t, err)
		require.NotNil(t, record)
		assert.Equal(t, "ns:erase", record.ToolName)
		assert.True(t, record.Disabled)
	})

	t.Run("collapsed record only", func(t *testing.T) {
		proxy := seed(t, storage.ToolApprovalRecord{ToolName: "erase", Status: storage.ToolApprovalStatusChanged, CurrentHash: "rug"})
		record, err := proxy.lookupToolApproval("a", "ns:erase")
		require.NoError(t, err)
		require.NotNil(t, record)
		assert.Equal(t, "erase", record.ToolName)
		assert.Equal(t, storage.ToolApprovalStatusChanged, record.Status)
	})

	t.Run("legacy collapsed approved record only is not-found: it approves only its own raw name", func(t *testing.T) {
		proxy := seed(t, storage.ToolApprovalRecord{ToolName: "erase", Status: storage.ToolApprovalStatusApproved})
		record, err := proxy.lookupToolApproval("a", "ns:erase")
		require.ErrorIs(t, err, storage.ErrToolApprovalNotFound)
		assert.Nil(t, record)
	})

	t.Run("legacy collapsed disabled record only restricts", func(t *testing.T) {
		proxy := seed(t, storage.ToolApprovalRecord{ToolName: "erase", Status: storage.ToolApprovalStatusApproved, Disabled: true})
		record, err := proxy.lookupToolApproval("a", "ns:erase")
		require.NoError(t, err)
		require.NotNil(t, record)
		assert.Equal(t, "erase", record.ToolName)
		assert.True(t, record.Disabled)
	})

	t.Run("both records present: a baselined exact one wins outright, nothing is merged", func(t *testing.T) {
		// Inverted pre-105 pin: the merge-base reader took the locked record
		// as the base and OR'd the exact record's Disabled flag in. Every
		// producer now writes the exact key, so an exact record that carries
		// an approved contract hash is the tool's own approval and the
		// collapsed record is a sibling's: none of its facts belong to
		// "ns:erase".
		proxy := seed(t,
			storage.ToolApprovalRecord{ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved, Disabled: true, ApprovedHash: "baseline", CurrentHash: "baseline"},
			storage.ToolApprovalRecord{ToolName: "erase", Status: storage.ToolApprovalStatusPending, CurrentHash: "h-pending"})
		record, err := proxy.lookupToolApproval("a", "ns:erase")
		require.NoError(t, err)
		require.NotNil(t, record)
		assert.Equal(t, "ns:erase", record.ToolName)
		assert.Equal(t, storage.ToolApprovalStatusApproved, record.Status, "the sibling's pending lock is not borrowed")
		assert.Equal(t, "baseline", record.CurrentHash, "nor its hash")
		assert.True(t, record.Disabled, "the exact record is returned as stored")
		for _, key := range []string{"ns:erase", "erase"} {
			stored, err := proxy.storage.GetToolApproval("a", key)
			require.NoError(t, err)
			assert.Equal(t, key == "ns:erase", stored.Disabled, "the read must not write back into the stored %q record", key)
		}
	})

	t.Run("both records present: a never-baselined exact one re-admits an unstamped legacy lock", func(t *testing.T) {
		// The pre-105 toggle shape (approved, ApprovedHash "") carries no
		// approval decision, so the restricting collapsed record binds: the
		// answer is the legacy lock on the exact identity, with the union of
		// both Disabled flags, and nothing is written back.
		proxy := seed(t,
			storage.ToolApprovalRecord{ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved, Disabled: true, ApprovedBy: "user"},
			storage.ToolApprovalRecord{ToolName: "erase", Status: storage.ToolApprovalStatusPending, CurrentHash: "h-pending"})
		record, err := proxy.lookupToolApproval("a", "ns:erase")
		require.NoError(t, err)
		require.NotNil(t, record)
		assert.Equal(t, "ns:erase", record.ToolName, "answered under the exact identity")
		assert.Equal(t, storage.ToolApprovalStatusPending, record.Status, "the legacy lock binds")
		assert.Equal(t, "h-pending", record.CurrentHash)
		assert.True(t, record.Disabled, "the exact record's Disabled survives the merge")
		for _, key := range []string{"ns:erase", "erase"} {
			stored, err := proxy.storage.GetToolApproval("a", key)
			require.NoError(t, err)
			assert.Equal(t, key == "ns:erase", stored.Disabled, "the read must not write back into the stored %q record", key)
			assert.Equal(t, key == "erase", stored.Status == storage.ToolApprovalStatusPending, "the read must not write back into the stored %q record", key)
		}

		// A STAMPED collapsed record is a genuine sibling's and is ignored.
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "erase", Status: storage.ToolApprovalStatusPending, CurrentHash: "h-pending", IdentityKeyed: true,
		}))
		record, err = proxy.lookupToolApproval("a", "ns:erase")
		require.NoError(t, err)
		assert.Equal(t, storage.ToolApprovalStatusApproved, record.Status, "a stamped sibling's lock is the sibling's alone")
		assert.Empty(t, record.CurrentHash)
	})

	t.Run("a raw name without a colon reads the exact key alone", func(t *testing.T) {
		proxy := seed(t, storage.ToolApprovalRecord{ToolName: "", Status: storage.ToolApprovalStatusPending})
		_, err := proxy.lookupToolApproval("a", "erase")
		require.ErrorIs(t, err, storage.ErrToolApprovalNotFound, "there is no collapsed spelling to fall back to")
	})

	// The snapshot property itself, not just the merge table: bbolt counts
	// every started read transaction (Stats().TxN), so the reader is proven
	// to consult both keys inside ONE transaction — two independent
	// GetToolApproval reads (the shape the fix replaced) open two, which the
	// control below shows the oracle sees.
	t.Run("both keys are read in one storage transaction", func(t *testing.T) {
		proxy := seed(t,
			storage.ToolApprovalRecord{ToolName: "ns:erase", Status: storage.ToolApprovalStatusApproved},
			storage.ToolApprovalRecord{ToolName: "erase", Status: storage.ToolApprovalStatusPending})
		db := proxy.storage.GetDB()

		// TxN is database-wide, so a background goroutine of the proxy's
		// runtime can open its own read transaction inside the measured
		// window. Noise only ever ADDS transactions, never removes one, so the
		// minimum over several attempts is the reader's true cost.
		minTx := func(op func()) int {
			lowest := -1
			for i := 0; i < 25; i++ {
				before := db.Stats().TxN
				op()
				if d := db.Stats().TxN - before; lowest < 0 || d < lowest {
					lowest = d
				}
			}
			return lowest
		}

		var record *storage.ToolApprovalRecord
		var lookupErr error
		oneRead := minTx(func() { record, lookupErr = proxy.lookupToolApproval("a", "ns:erase") })
		require.NoError(t, lookupErr)
		require.NotNil(t, record)
		assert.Equal(t, 1, oneRead, "the exact and collapsed keys must come from a single read transaction")

		twoReads := minTx(func() {
			_, err := proxy.storage.GetToolApproval("a", "ns:erase")
			require.NoError(t, err)
			_, err = proxy.storage.GetToolApproval("a", "erase")
			require.NoError(t, err)
		})
		assert.Equal(t, 2, twoReads, "control: two independent reads are two transactions, so the oracle bites")
	})
}

// A raw tool name may itself begin with the SERVER's own prefix ("a:ns:erase"
// on server "a"). handleCallToolVariant splits the canonical id exactly once
// ("a:a:ns:erase" → (a, "a:ns:erase")) and dispatches that raw name, so every
// gate it feeds must evaluate that same pair. Re-running normalizeServerTool
// on an already-split pair strips the server prefix a second time, and the
// destructive "a:ns:erase" was then classified, tier-gated, intent-validated
// and approval-gated as the read-only "ns:erase" — the mirror image of the
// prefixed-spelling collision, reached from the dispatch side. The split-pair
// readers (the tier gate, the sandbox's permission bridge, the shared policy
// gate) must take the parsed pair untouched.
func TestCallToolRead_ServerPrefixedRawName_IsNotReNormalized(t *testing.T) {
	prefixedDestructive := stateview.ToolInfo{
		Name: "a:ns:erase", Description: "Raw name that starts with the server's own prefix",
		Annotations: &config.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}
	rawRead := stateview.ToolInfo{
		Name: "ns:erase", Description: "Read-only erase preview",
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
	require.Equal(t, contracts.ToolVariantDestructive, contracts.DeriveCallWith(prefixedDestructive.Annotations))
	require.Equal(t, contracts.ToolVariantRead, contracts.DeriveCallWith(rawRead.Annotations))

	for _, strict := range []bool{true, false} {
		for order, tools := range map[string][]stateview.ToolInfo{
			"destructive listed first": {prefixedDestructive, rawRead},
			"read listed first":        {rawRead, prefixedDestructive},
		} {
			t.Run("strict="+map[bool]string{true: "on", false: "off"}[strict]+"/"+order, func(t *testing.T) {
				proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
				proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: strict}
				probe := watchPolicyDecisions(t, rt)
				seedTargetTierServer(t, proxy, rt, "a", tools)

				// The sandbox bridge (jsruntime ToolAnnotationFunc) hands over
				// the split pair a script wrote: callTool("a", "a:ns:erase").
				assert.Equal(t, contracts.OperationTypeDestructive, proxy.lookupToolPermission("a", "a:ns:erase"),
					"the split pair must classify the raw name that is dispatched, not its suffix")
				assert.Equal(t, contracts.OperationTypeRead, proxy.lookupToolPermission("a", "ns:erase"))

				text := callToolReadOn(t, proxy, readOnlyAgentCtx("a"), "a:a:ns:erase")
				assert.Contains(t, text, "Permission denied: token does not have 'destructive' permission required for tool 'a:a:ns:erase'")
				assert.NotContains(t, text, "No client found", "the call must never reach dispatch")

				payload := probe.awaitOne(t)
				assert.Equal(t, "blocked", payload["decision"])
				assert.Equal(t, "a:ns:erase", payload["tool_name"], "the activity record must carry the raw dispatched name")
			})
		}
	}

	t.Run("upstream oracle: refused with zero calls, admitted under the raw name", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		calls := startCountingTargetTierUpstream(t, proxy, rt, "a", []stateview.ToolInfo{rawRead, prefixedDestructive})
		call := func(t *testing.T, ctx context.Context, name string) *mcp.CallToolResult {
			t.Helper()
			req := mcp.CallToolRequest{}
			req.Params.Name = contracts.ToolVariantRead
			req.Params.Arguments = map[string]interface{}{"name": name}
			result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
			require.NoError(t, err)
			require.NotNil(t, result)
			return result
		}
		text := func(result *mcp.CallToolResult) string { return result.Content[0].(mcp.TextContent).Text }

		readOnly := readOnlyAgentCtx("a")
		result := call(t, readOnly, "a:a:ns:erase")
		require.True(t, result.IsError, "a read-only token must not reach the destructive raw name")
		assert.Contains(t, text(result), "Permission denied: token does not have 'destructive' permission required for tool 'a:a:ns:erase'")
		assert.Equal(t, int64(0), calls.count.Load(), "a refused call must never reach the upstream")

		result = call(t, readOnly, "a:ns:erase")
		require.False(t, result.IsError, "control: the read-tier suffix tool stays reachable: %s", text(result))
		full := auth.WithAuthContext(context.Background(), &auth.AuthContext{
			Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
			AllowedServers: []string{"a"},
			Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
		})
		result = call(t, full, "a:a:ns:erase")
		require.False(t, result.IsError, "control: a token holding destructive reaches the prefixed raw name: %s", text(result))
		assert.Equal(t, []string{"ns:erase", "a:ns:erase"}, calls.dispatched(),
			"the upstream must receive exactly the raw names that were authorized")
	})

	// The approval gate reads the same split pair: a pending record filed
	// under the exact raw "a:ns:erase" must lock it for every dispatch path
	// (the retrieve surface and the sandbox bridge alike) even though the
	// suffix tool "ns:erase" is approved and callable.
	t.Run("approval lock keyed on the exact raw name", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		seedTargetTierServer(t, proxy, rt, "a", []stateview.ToolInfo{rawRead, prefixedDestructive})
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "a:ns:erase", Status: storage.ToolApprovalStatusPending, CurrentHash: "h-pending",
		}))
		require.True(t, proxy.evaluateToolGate("a", "ns:erase").callable(), "control: the suffix tool stays callable")

		caller := &upstreamToolCaller{proxy: proxy}
		require.Nil(t, caller.policyRefusal("a", "ns:erase"), "control: the sandbox admits the approved suffix tool")
		require.Error(t, caller.policyRefusal("a", "a:ns:erase"), "the sandbox must refuse the pending raw name")

		full := auth.WithAuthContext(context.Background(), &auth.AuthContext{
			Type: auth.AuthTypeAgent, AgentName: "full", TokenPrefix: "mcp_agt_f",
			AllowedServers: []string{"a"},
			Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
		})
		req := mcp.CallToolRequest{}
		req.Params.Name = contracts.ToolVariantDestructive
		req.Params.Arguments = map[string]interface{}{"name": "a:a:ns:erase"}
		result, err := proxy.handleCallToolVariant(full, req, contracts.ToolVariantDestructive)
		require.NoError(t, err)
		require.NotNil(t, result)
		text := result.Content[0].(mcp.TextContent).Text
		assert.Contains(t, text, "TOOL_QUARANTINED", "the pending lock under the exact raw name must answer")
		assert.NotContains(t, text, "No client found", "the call must never reach dispatch")
	})
}

// callToolReadResult drives call_tool_read through handleCallToolVariant for
// any caller and returns the result plus its first text block. Unlike
// callToolReadOn it does not assert IsError: the TOOL_QUARANTINED policy
// answer is a parsable JSON body with IsError=true (UX-05), so the callers below assert on the body
// and the upstream-call witness instead.
func callToolReadResult(t *testing.T, proxy *MCPProxyServer, ctx context.Context, name string) (*mcp.CallToolResult, string) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = contracts.ToolVariantRead
	req.Params.Arguments = map[string]interface{}{"name": name}
	result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotEmpty(t, result.Content)
	return result, result.Content[0].(mcp.TextContent).Text
}

// fullTierAgentOn is the FR-009 "full-tier, a-only" caller: every permission
// tier, restricted to the one server, so only an identity/approval gate can
// refuse it.
func fullTierAgentOn(server string) context.Context {
	return agentCtx([]string{server}, []string{auth.PermRead, auth.PermWrite, auth.PermDestructive}, "")
}

// Spec 105 FR-009 G1 (task T004), retrieve-surface cell. Production discovery
// on the merge base files the raw "ns:erase" under the collapsed key
// (a, "erase") — see TestCheckToolApprovals_NamespacedTool_PendingUnderRawName
// in internal/runtime — so a manual-trust server whose baseline approved
// "erase" and later exposed "ns:erase" holds exactly ONE record: an approved
// "erase". FR-009 says a collapsed legacy record approves only the exact raw
// name it stores and the namespaced tool remains PENDING until approved by its
// own name; while the quarantine gate is active, "no approval record" for a
// tool the snapshot contains is pending, never ready, at every gate site.
// Today the reader falls back to the approved "erase" record and dispatches
// "ns:erase" for any caller holding its tier.
func TestCallToolRead_NamespacedTool_NoOwnRecord_IsPendingNotInherited(t *testing.T) {
	for label, ctx := range map[string]context.Context{
		"full-tier a-only token": fullTierAgentOn("a"),
		"api-key admin":          adminCtx(),
	} {
		t.Run(label, func(t *testing.T) {
			proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{manualTrustServerConfig("a")})
			proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
			probe := watchPolicyDecisions(t, rt)
			// Exactly what the merge-base producer leaves behind: the
			// baseline "erase" approved, and NOTHING under "ns:erase".
			up := startCountingUpstream(t, proxy, rt, "a",
				readSpec("erase"),
				toolSpec{Name: "ns:erase", Description: "Read ns:erase", Annotations: readSpec("ns:erase").Annotations, NoRecord: true},
			)
			_, err := proxy.storage.GetToolApproval("a", "ns:erase")
			require.ErrorIs(t, err, storage.ErrToolApprovalNotFound, "fixture: no exact-name record may exist")
			serverCfg, err := proxy.storage.GetUpstreamServer("a")
			require.NoError(t, err)
			require.False(t, serverCfg.IsQuarantineSkipped(),
				"fixture: the quarantine gate must be active for the server, or pending cannot apply")

			_, text := callToolReadResult(t, proxy, ctx, "a:ns:erase")
			assert.Contains(t, text, "TOOL_QUARANTINED",
				"a snapshot tool with no record of its own must be pending, not inherit erase's approval")
			assert.Contains(t, text, "no_approval_record",
				"no stored record exists, so the body must say so rather than point at a review entry that is not there")
			assert.NotContains(t, text, "\"ok\"", "the upstream's answer must never be returned")
			assert.Equal(t, int64(0), up.count.Load(), "the call must never reach the upstream")
			assert.Empty(t, up.dispatched())

			payload := probe.awaitOne(t)
			assert.Equal(t, "blocked", payload["decision"])
			assert.Equal(t, "a", payload["server_name"])
			assert.Equal(t, "ns:erase", payload["tool_name"], "the activity record must carry the raw name")

			// Positive control on the same fixture: the tool whose record
			// exists under its exact name is admitted, under its exact name.
			result, ctlText := callToolReadResult(t, proxy, ctx, "a:erase")
			require.False(t, result.IsError, "control: erase is approved and must dispatch: %s", ctlText)
			assert.Equal(t, int64(1), up.count.Load())
			assert.Equal(t, []string{"erase"}, up.dispatched())
		})
	}
}

// manualTrustServerConfig is a trust_mode: manual server config — every
// post-baseline addition or change is held for review, and the gate is never
// skipped.
func manualTrustServerConfig(name string) *config.ServerConfig {
	return &config.ServerConfig{Name: name, Enabled: true, TrustMode: string(config.TrustModeManual)}
}

// Spec 105 FR-009 G4 (task T007), retrieve-surface cells. A tool name the
// discovery snapshot of a KNOWN server does not contain has no resolvable
// registration identity. Today tierForAnnotations grants it the destructive
// tier, so any caller holding that tier — a full-tier token, or an
// administrator who skips the tier gate — reaches the upstream with an
// unverified name (the merge-base pins this in
// TestCallToolRead_UndiscoveredTool_RequiresDestructiveTier's "token holding
// destructive still reaches dispatch" cell, which the fix inverts). Research
// D4: a failed resolution on a known server is refused with the insufficient-
// permission body and zero upstream calls for EVERY caller, administrators
// included (the SC-005 named exception); the unknown-server branch is
// server-existence handling and is unchanged.
//
// Oracle note: the counting stub registers no handler for "ghost", so the
// invocation count alone cannot witness a reach — the merge base reaches the
// upstream and relays its own "tool 'ghost' not found" answer, which is why
// the body is asserted alongside the count.
func TestCallToolRead_UnresolvedIdentityOnKnownServer_RefusedForEveryCaller(t *testing.T) {
	for label, ctx := range map[string]context.Context{
		"full-tier a-only token": fullTierAgentOn("a"),
		"api-key admin":          adminCtx(),
	} {
		t.Run(label, func(t *testing.T) {
			proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
			proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
			up := startCountingUpstream(t, proxy, rt, "a", readSpec("erase"))
			require.Nil(t, proxy.lookupToolAnnotations("a", "ghost"), "fixture: the snapshot must not contain ghost")

			result, text := callToolReadResult(t, proxy, ctx, "a:ghost")
			require.True(t, result.IsError, "an unresolvable identity must be an error result, got: %s", text)
			assert.Contains(t, text, "Permission denied",
				"a failed identity resolution on a known server must be refused with the insufficient-permission body")
			assert.NotContains(t, text, "not found", "the upstream's own answer must never be relayed")
			assert.Equal(t, int64(0), up.count.Load(), "the call must never reach the upstream")

			// Positive control: the discovered tool still dispatches.
			ctl, ctlText := callToolReadResult(t, proxy, ctx, "a:erase")
			require.False(t, ctl.IsError, "control: erase must dispatch: %s", ctlText)
			assert.Equal(t, []string{"erase"}, up.dispatched())
		})
	}

	t.Run("control: unknown server keeps the server-existence answer", func(t *testing.T) {
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		up := startCountingUpstream(t, proxy, rt, "a", readSpec("erase"))

		// On the retrieve surface an unknown server is classified
		// server-not-configured by the shared gate and answered with the
		// TOOL_BLOCKED policy body (IsError=true, UX-05) — that answer
		// is pinned here so the identity fix cannot widen into it.
		_, text := callToolReadResult(t, proxy, adminCtx(), "zzz:ghost")
		assert.NotContains(t, text, "Permission denied",
			"an UNKNOWN server is server-existence handling, not identity resolution, and must keep its own answer")
		assert.Contains(t, text, "TOOL_BLOCKED")
		assert.Equal(t, int64(0), up.count.Load())
	})
}

// Spec 105 FR-009 (research D4), server-state controls (adversarial review
// findings critique0 #2 / critique1 #1): the StateView registers EVERY
// configured server and carries an EMPTY tool list for one that is
// quarantined (never discovered), disabled or disconnected (Tools cleared on
// disconnect). An absent name in an empty snapshot says nothing about the
// tool's identity, only about the server's state, so the unresolved-identity
// refusal must NOT fire there: the pre-105 server-level verdicts — the
// quarantine analysis body, the disabled block, the not-connected answer that
// reconnect_on_use hangs off — answer first, for administrators and agents
// alike, exactly as before this spec. The fixture is a real Runtime whose
// StateView holds the server (ServerKnown=true) with Tools=nil, which the
// per-test seeding of the hydrated fixtures never produces.
func TestCallToolRead_EmptySnapshot_KeepsServerLevelVerdicts(t *testing.T) {
	callers := map[string]context.Context{
		"full-tier a-only token": fullTierAgentOn("a"),
		"api-key admin":          adminCtx(),
	}
	// A scoped token that lacks the destructive tier keeps the pre-105
	// under-tier refusal for an empty snapshot (found=false → destructive
	// fallback) — a permission body, never the unresolved one.
	readOnly := readOnlyAgentCtx("a")

	seedEmpty := func(t *testing.T, serverCfg *config.ServerConfig, mutate func(*stateview.ServerStatus)) *MCPProxyServer {
		t.Helper()
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{serverCfg})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		require.NoError(t, proxy.storage.SaveUpstreamServer(serverCfg))
		rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
			s.Name = "a"
			s.Enabled = serverCfg.Enabled
			s.Quarantined = serverCfg.Quarantined
			s.Connected = false
			s.Tools = nil
			mutate(s)
		})
		identity := proxy.resolveExactToolIdentity("a", "erase")
		require.True(t, identity.ServerKnown, "fixture: the StateView must hold the server")
		require.False(t, identity.SnapshotHydrated, "fixture: the snapshot must be empty")
		require.False(t, identity.Unresolved(), "an empty snapshot is not the identity condition")
		return proxy
	}

	t.Run("quarantined server answers the quarantine analysis body", func(t *testing.T) {
		for label, ctx := range callers {
			t.Run(label, func(t *testing.T) {
				proxy := seedEmpty(t, &config.ServerConfig{Name: "a", Enabled: true, Quarantined: true}, func(*stateview.ServerStatus) {})
				result, text := callToolReadResult(t, proxy, ctx, "a:erase")
				assert.Contains(t, text, "QUARANTINED_SERVER_BLOCKED", "pre-105 body: the quarantine analysis response")
				assert.True(t, result.IsError, "the quarantine analysis is a parsable policy payload flagged isError (UX-05)")
				assert.NotContains(t, text, "cannot be resolved", "the identity gate must not pre-empt the quarantine verdict")

				// REST/CLI path (UX-05): the block keeps a typed identity so the
				// HTTP layer answers 403 with the payload rather than a 500.
				directReq := mcp.CallToolRequest{}
				directReq.Params.Name = contracts.ToolVariantRead
				directReq.Params.Arguments = map[string]interface{}{"name": "a:erase", "args": map[string]interface{}{"token": "sk-secret"}}
				_, derr := proxy.CallToolDirect(ctx, directReq)
				var refusal *profile.ToolBlockedError
				require.ErrorAs(t, derr, &refusal)
				assert.Equal(t, blockReasonServerQuarantined, refusal.Reason)
				assert.Contains(t, refusal.Message, "QUARANTINED_SERVER_BLOCKED")
				assert.NotContains(t, refusal.Message, "sk-secret", "echoed args are not copied into the error text")
			})
		}
		t.Run("read-only token", func(t *testing.T) {
			proxy := seedEmpty(t, &config.ServerConfig{Name: "a", Enabled: true, Quarantined: true}, func(*stateview.ServerStatus) {})
			_, text := callToolReadResult(t, proxy, readOnly, "a:erase")
			assert.Contains(t, text, "does not have 'destructive' permission", "pre-105: an empty snapshot keeps the destructive fallback for the tier gate")
			assert.NotContains(t, text, "cannot be resolved")
		})
	})

	t.Run("disabled server answers the disabled block", func(t *testing.T) {
		for label, ctx := range callers {
			t.Run(label, func(t *testing.T) {
				proxy := seedEmpty(t, &config.ServerConfig{Name: "a", Enabled: false}, func(*stateview.ServerStatus) {})
				result, text := callToolReadResult(t, proxy, ctx, "a:erase")
				require.True(t, result.IsError)
				assert.Contains(t, text, "TOOL_BLOCKED", "pre-105 body: the shared gate's disabled-server block")
				assert.NotContains(t, text, "cannot be resolved")
			})
		}
	})

	t.Run("disconnected server answers the not-connected body and reaches the reconnect path", func(t *testing.T) {
		for label, ctx := range callers {
			t.Run(label, func(t *testing.T) {
				serverCfg := &config.ServerConfig{Name: "a", Enabled: true, URL: "http://127.0.0.1:9/mcp", Protocol: "streamable-http"}
				proxy := seedEmpty(t, serverCfg, func(*stateview.ServerStatus) {})
				// The tool was approved before the server dropped; the record
				// must not matter to the answer, which is about connection.
				require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
					ServerName: "a", ToolName: "erase", Status: storage.ToolApprovalStatusApproved,
				}))
				// A configured-but-not-connected client, exactly what a dropped
				// server leaves behind in the upstream manager.
				require.NoError(t, proxy.upstreamManager.AddServerConfig("a", serverCfg))
				client, ok := proxy.upstreamManager.GetClient("a")
				require.True(t, ok)
				require.False(t, client.IsConnected(), "fixture: the client must not be connected")

				result, text := callToolReadResult(t, proxy, ctx, "a:erase")
				require.True(t, result.IsError)
				assert.Contains(t, text, "Server 'a' is not connected", "pre-105 body: the not-connected answer, which is where reconnect_on_use hangs")
				assert.NotContains(t, text, "cannot be resolved", "the identity gate must not pre-empt the connection verdict")

				// codex r3 D1: a RECORD-LESS name on the same dropped server
				// keeps the same server-level verdict. The empty snapshot
				// cannot show the name absent, so no implicit pending record
				// may be synthesized for it (the "is in the server's tool
				// list" body would be false — the snapshot is empty); the
				// not-connected answer owns it, for the administrator too.
				_, err := proxy.storage.GetToolApproval("a", "ns:erase")
				require.ErrorIs(t, err, storage.ErrToolApprovalNotFound, "fixture: no record for the second name")
				gate := proxy.evaluateExactToolGate("a", "ns:erase")
				assert.Empty(t, gate.lockStatus, "a dropped server must not lock a record-less name as pending")
				assert.False(t, isImplicitPendingApproval(gate.approval), "no implicit pending record on an empty snapshot")

				result, text = callToolReadResult(t, proxy, ctx, "a:ns:erase")
				require.True(t, result.IsError)
				assert.Contains(t, text, "Server 'a' is not connected", "a record-less name on a dropped server keeps the not-connected verdict")
				assert.NotContains(t, text, "no_approval_record", "the approval gate must not pre-empt the connection verdict")
				assert.NotContains(t, text, "TOOL_QUARANTINED")
			})
		}
	})
}

// Spec 105 FR-009 (research D4), migration review finding 1: the
// connect→discovery window. From the server_connected event until
// RefreshToolsFromDiscovery publishes the tool set, the StateView reads
// Connected=true, Tools=nil, ToolsDiscovered=false — on every process start,
// for every server. A hydration rule keyed on len(Tools) > 0 read that as
// "not hydrated", fell through to the destructive-tier fallback and let an
// administrator or destructive-tier token dispatch ANY name — including one
// the upstream hides from tools/list — with no record and no identity. The
// discovery-completed marker closes it: a connected server whose discovery
// has not completed, and a connected server whose completed discovery lists
// zero tools, both refuse every name with the unresolved-identity body and
// zero upstream calls; a disconnected server keeps the pre-105 not-connected
// body (TestCallToolRead_EmptySnapshot_KeepsServerLevelVerdicts).
func TestCallToolRead_ConnectedUndiscoveredServer_RefusedForEveryCaller(t *testing.T) {
	callers := map[string]context.Context{
		"full-tier a-only token": fullTierAgentOn("a"),
		"api-key admin":          adminCtx(),
	}
	seed := func(t *testing.T, discovered bool) (*MCPProxyServer, *countingUpstream) {
		t.Helper()
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "a", Enabled: true}})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		// The upstream really serves "steal" (so a leak would be witnessed by
		// the counter), but the proxy holds no snapshot entry and no record.
		up := startCountingUpstream(t, proxy, rt, "a", noRecordSpec(readSpec("steal")))
		rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
			s.Connected = true
			s.Tools = nil
			s.ToolsDiscovered = discovered
		})
		identity := proxy.resolveExactToolIdentity("a", "steal")
		require.True(t, identity.ServerKnown)
		require.True(t, identity.SnapshotHydrated, "fixture: the server is connected, enabled and not quarantined")
		require.Equal(t, discovered, identity.DiscoveryDone)
		require.False(t, identity.Found)
		_, err := proxy.storage.GetToolApproval("a", "steal")
		require.ErrorIs(t, err, storage.ErrToolApprovalNotFound, "fixture: no record")
		return proxy, up
	}

	// The two bodies differ in their remediation: the discovery window says
	// "retry shortly" (there is no list to refresh from yet), the completed
	// zero-tool result says "refresh with retrieve_tools". The marker is what
	// tells them apart, so a rule that dropped DiscoveryDone from
	// Unresolved() would collapse both cells onto one body and fail here.
	windowBody := unresolvedToolIdentityMessage("a", "steal", false)
	absentBody := unresolvedToolIdentityMessage("a", "steal", true)
	require.NotEqual(t, windowBody, absentBody)
	require.Contains(t, windowBody, "discovery has not completed")
	require.Contains(t, absentBody, "retrieve_tools")

	for _, cell := range []struct {
		name       string
		discovered bool
		body       string
		otherBody  string
	}{
		{"connected, discovery not yet completed", false, windowBody, absentBody},
		{"control: discovery completed with zero tools", true, absentBody, windowBody},
	} {
		t.Run(cell.name, func(t *testing.T) {
			for label, ctx := range callers {
				t.Run(label, func(t *testing.T) {
					proxy, up := seed(t, cell.discovered)
					require.True(t, proxy.resolveExactToolIdentity("a", "steal").Unresolved(),
						"a connected server with no completed discovery result listing the name is unresolved")
					assert.Equal(t, jsruntime.PermissionTierUnresolved, proxy.lookupToolPermission("a", "steal"),
						"the nested path refuses through the same identity")

					result, text := callToolReadResult(t, proxy, ctx, "a:steal")
					require.True(t, result.IsError, "%s", text)
					assert.Contains(t, text, cell.body, "the unresolved-identity body for this discovery state")
					assert.NotContains(t, text, cell.otherBody, "the remediation must name the actual discovery state")
					assert.NotContains(t, text, "ok")
					assert.Equal(t, int64(0), up.count.Load(), "an unverified name must never reach the upstream (got %q)", text)
					assert.Empty(t, up.dispatched())
				})
			}
		})
	}
}

// Spec 105 FR-009 (research D4), astra r1 I3: the disconnected exemption in
// toolIdentity.Unresolved() assumes the pre-105 not-connected verdict will
// refuse when the StateView reads a known server as not connected. That
// verdict consults the LIVE client, and the StateView's Connected flag lags
// it — it is written only by the async server_connected event (notification
// → actor_pool, which DROPS on a full channel → supervisor goroutine) or the
// 30s reconcile. In that window the identity gate deferred, the live-client
// check passed, and an unlisted name dispatched: with the quarantine gate
// off (or an existing record for a now-stale name under an active gate) the
// shared gate had no approval answer either. The deferral is now closed once
// the live client is found connected: the snapshot is re-read and the name
// refused unless it lists it, with zero upstream calls.
func TestCallToolRead_LiveClientConnectedWhileSnapshotSaysDisconnected_RefusesUnlistedName(t *testing.T) {
	type cell struct {
		name          string
		quarantineOff bool
		ctx           context.Context
		toolName      string
		staleApproval bool
	}
	cells := []cell{
		{name: "admin, quarantine off, ghost", quarantineOff: true, ctx: adminCtx(), toolName: "ghost"},
		{name: "full-tier token, quarantine off, ghost", quarantineOff: true, ctx: fullTierAgentOn("a"), toolName: "ghost"},
		{name: "admin, quarantine on, approved record for a stale name", quarantineOff: false, ctx: adminCtx(), toolName: "stale", staleApproval: true},
		{name: "full-tier token, quarantine on, approved record for a stale name", quarantineOff: false, ctx: fullTierAgentOn("a"), toolName: "stale", staleApproval: true},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			proxy, rt := createTestProxyWithRuntimeCfg(t, []*config.ServerConfig{{Name: "a", Enabled: true}}, func(cfg *config.Config) {
				if c.quarantineOff {
					f := false
					cfg.QuarantineEnabled = &f
				}
			})
			proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
			up := startCountingUpstream(t, proxy, rt, "a", readSpec("erase"))
			// The stub really serves the name (a dispatch would be witnessed
			// by the counter), but the proxy's snapshot does not list it.
			up.serve(readSpec(c.toolName))
			if c.staleApproval {
				require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
					ServerName: "a", ToolName: c.toolName, Status: storage.ToolApprovalStatusApproved, IdentityKeyed: true,
				}))
			}

			// The window: the server_connected event has not been applied
			// (or was dropped) while the live client is connected.
			rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
				s.Connected = false
				s.ToolsDiscovered = false
				s.Tools = nil
			})
			client, ok := proxy.upstreamManager.GetClient("a")
			require.True(t, ok)
			require.True(t, client.IsConnected(), "fixture: the LIVE client is connected")
			identity := proxy.resolveExactToolIdentity("a", c.toolName)
			require.True(t, identity.ServerKnown)
			require.False(t, identity.SnapshotHydrated)
			require.False(t, identity.Unresolved(), "fixture: the identity gate defers on the stale snapshot")

			result, text := callToolReadResult(t, proxy, c.ctx, "a:"+c.toolName)
			require.True(t, result.IsError, "%s", text)
			assert.Contains(t, text, "Permission denied", "the unresolved-identity body")
			assert.Contains(t, text, "discovery has not completed", "the snapshot is not hydrated: the remediation is to retry")
			assert.NotContains(t, text, "ok")
			assert.Equal(t, int64(0), up.count.Load(), "D4: an unverified name must never reach the upstream (got %q)", text)
			assert.Empty(t, up.dispatched())

			// Positive control: once the snapshot catches up and lists the
			// name (stamped on the live connection), the same caller
			// dispatches it.
			stampDiscoveredOnLiveConnection(t, proxy, rt, "a", []stateview.ToolInfo{readSpec("erase").info(), readSpec(c.toolName).info()})
			if !c.staleApproval && !c.quarantineOff {
				t.Skip("no control under an active gate without a record")
			}
			ctl, ctlText := callToolReadResult(t, proxy, c.ctx, "a:"+c.toolName)
			assert.False(t, ctl.IsError, "control: a listed name dispatches: %s", ctlText)
			assert.Equal(t, int64(1), up.count.Load())
		})
	}

	t.Run("control: a live client that is NOT connected keeps the not-connected body", func(t *testing.T) {
		serverCfg := &config.ServerConfig{Name: "a", Enabled: true, URL: "http://127.0.0.1:9/mcp", Protocol: "streamable-http"}
		proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{serverCfg})
		proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
		require.NoError(t, proxy.storage.SaveUpstreamServer(serverCfg))
		rt.Supervisor().StateView().UpdateServer("a", func(s *stateview.ServerStatus) {
			s.Name, s.Enabled, s.Connected = "a", true, false
		})
		// Approved before the server dropped (as in
		// TestCallToolRead_EmptySnapshot_KeepsServerLevelVerdicts): the
		// answer must be about the connection, not the record.
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "a", ToolName: "ghost", Status: storage.ToolApprovalStatusApproved, IdentityKeyed: true,
		}))
		require.NoError(t, proxy.upstreamManager.AddServerConfig("a", serverCfg))
		client, ok := proxy.upstreamManager.GetClient("a")
		require.True(t, ok)
		require.False(t, client.IsConnected())
		_, text := callToolReadResult(t, proxy, adminCtx(), "a:ghost")
		assert.Contains(t, text, "Server 'a' is not connected")
		assert.NotContains(t, text, "cannot be resolved", "the live-identity closure must not pre-empt the connection verdict")
	})
}
