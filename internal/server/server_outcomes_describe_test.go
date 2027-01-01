package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// describeSurfaceCase is one surface that answers with server outcomes. id
// writes a github tool the way that surface lists it.
type describeSurfaceCase struct {
	name string
	id   func(tool string) string
	call func(p *MCPProxyServer) mcpserver.ToolHandlerFunc
}

func outcomeDescribeSurfaces() []describeSurfaceCase {
	return []describeSurfaceCase{
		{"default", func(tool string) string { return "github:" + tool },
			func(p *MCPProxyServer) mcpserver.ToolHandlerFunc { return p.handleDescribeTool }},
		{"single-server", func(tool string) string { return tool },
			func(p *MCPProxyServer) mcpserver.ToolHandlerFunc { return p.singleServerDescribeHandler("github") }},
	}
}

func describeText(t *testing.T, ctx context.Context, handler mcpserver.ToolHandlerFunc, args map[string]any) string {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	result, err := handler(ctx, req)
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	return resultText(t, result)
}

func describeOne(t *testing.T, ctx context.Context, handler mcpserver.ToolHandlerFunc, id string) (text string, resp describeToolResponse) {
	t.Helper()
	text = describeText(t, ctx, handler, map[string]any{"tool_ids": []any{id}})
	require.NoError(t, json.Unmarshal([]byte(text), &resp))
	require.Equal(t, 1, len(resp.Definitions)+len(resp.Errors), text)
	assert.NotContains(t, text, "UPSTREAM-SAID-THIS")
	return text, resp
}

// newDescribeOutcomeFixture is the profile fixture with github:create_issue
// held for review, and a read-only sibling that differs from it only in case.
func newDescribeOutcomeFixture(t *testing.T, configure func(*config.Config)) (*MCPProxyServer, *runtime.Runtime) {
	t.Helper()
	proxy, rt := newProfilesV3FixtureWithConfig(t, configure)
	indexEnforcementMatrixFixtureTools(t, proxy)
	readOnly := &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)}
	require.NoError(t, proxy.index.IndexTool(&config.ToolMetadata{
		Name: "github:Create_issue", ServerName: "github", Description: "sibling", ParamsJSON: "{}", Annotations: readOnly,
	}))
	rt.Supervisor().StateView().UpdateServer("github", func(s *stateview.ServerStatus) {
		s.Tools = append(append([]stateview.ToolInfo{}, s.Tools...), stateview.ToolInfo{Name: "Create_issue", Annotations: readOnly})
	})
	for tool, status := range map[string]string{
		"Create_issue": storage.ToolApprovalStatusApproved,
		"create_issue": storage.ToolApprovalStatusPending,
	} {
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "github", ToolName: tool, Status: status,
		}))
	}
	var tools []*config.ToolMetadata
	indexed, err := proxy.index.GetToolsByServer("github")
	require.NoError(t, err)
	for _, tool := range indexed {
		direct := *tool
		direct.Name = strings.TrimPrefix(tool.Name, "github:")
		tools = append(tools, &direct)
	}
	proxy.publishDirectCatalog(buildDirectCatalog(tools, nil))
	return proxy, rt
}

func disconnect(t *testing.T, proxy *MCPProxyServer, name string) {
	t.Helper()
	client, ok := proxy.upstreamManager.GetClient(name)
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	require.False(t, client.IsConnected())
}

func TestDescribeOutcome_UnavailableServer(t *testing.T) {
	for _, s := range outcomeDescribeSurfaces() {
		for _, connected := range []bool{false, true} {
			name := s.name + "/disconnected"
			if connected {
				name = s.name + "/connected"
			}
			t.Run(name, func(t *testing.T) {
				proxy, rt := newDescribeOutcomeFixture(t, nil)
				// An agent token: /mcp/s/<server> shows an administrator a held
				// tool's definition, today and here.
				call, ctx := s.call(proxy), agentCtx([]string{"github"}, []string{"read", "write"}, "")

				_, resp := describeOne(t, ctx, call, s.id("list_issues"))
				require.Len(t, resp.Definitions, 1, "the server is ready")

				breakServer(rt, "github", signInError)
				if !connected {
					disconnect(t, proxy, "github")
				}
				want := func(tool string) string {
					return `{"definitions":[],"errors":[{"error":"server_unavailable","id":"` + s.id(tool) +
						`","remediation":"Ask the user to sign in to this server in MCPProxy.","status":"sign_in_required"}]}`
				}
				// Held, unknown, and unknown with a listed sibling in another case.
				for _, tool := range []string{"create_issue", "no_such_tool", "LIST_ISSUES"} {
					text, _ := describeOne(t, ctx, call, s.id(tool))
					assert.Equal(t, want(tool), text)
				}
				if connected && s.name == "single-server" {
					_, resp := describeOne(t, adminCtx(), call, s.id("create_issue"))
					assert.Len(t, resp.Definitions, 1, "what this surface returns today")
				}
				text, resp := describeOne(t, ctx, call, s.id("list_issues"))
				if connected {
					assert.Len(t, resp.Definitions, 1, "a usable tool keeps its definition: %s", text)
				} else {
					assert.Equal(t, want("list_issues"), text)
				}
			})
		}
	}
}

func TestDescribeOutcome_PolicyDeniedToolStaysNotFound(t *testing.T) {
	for _, s := range outcomeDescribeSurfaces() {
		t.Run(s.name, func(t *testing.T) {
			proxy, rt := newDescribeOutcomeFixture(t, nil)
			call, ctx := s.call(proxy), urlProfileCtx(proxy, "work-readonly")
			breakServer(rt, "github", signInError)

			want := `{"definitions":[],"errors":[{"error":"not_found","id":"` + s.id("create_issue") +
				`","remediation":"` + describeNotFoundRemediation + `"}]}`
			for _, connected := range []bool{true, false} {
				if !connected {
					disconnect(t, proxy, "github")
				}
				indexed, _ := describeOne(t, ctx, call, s.id("create_issue"))
				assert.Equal(t, want, indexed)
				_, resp := describeOne(t, ctx, call, s.id("list_issues"))
				assert.Equal(t, connected, len(resp.Definitions) == 1, "an admitted tool")
			}
			require.NoError(t, proxy.index.DeleteTool("github", "create_issue"))
			require.Nil(t, proxy.lookupIndexedTool("github", "create_issue"))
			unindexed, _ := describeOne(t, ctx, call, s.id("create_issue"))
			assert.Equal(t, want, unindexed)
		})
	}
}

// What an id outside the outcome step gets must not change, byte for byte.
func TestDescribeOutcome_AnswersThatStay(t *testing.T) {
	admin := func(*MCPProxyServer) context.Context { return adminCtx() }
	no := false
	cases := []struct {
		name      string
		configure func(*config.Config)
		ctx       func(*MCPProxyServer) context.Context
		broken    string
		handler   func(*MCPProxyServer) mcpserver.ToolHandlerFunc
		args      map[string]any
	}{
		{"out of reach", nil, func(p *MCPProxyServer) context.Context { return urlProfileCtx(p, "legacy") }, "notion", nil, map[string]any{"tool_ids": []any{"notion:update_page"}}},
		{"agent token out of reach", nil, func(*MCPProxyServer) context.Context {
			return agentCtx([]string{"github"}, []string{"read"}, "")
		}, "notion", nil, map[string]any{"tool_ids": []any{"notion:update_page"}}},
		{"pinned token out of reach", nil, func(*MCPProxyServer) context.Context {
			return agentCtx([]string{"github", "notion"}, []string{"read"}, "legacy")
		}, "notion", nil, map[string]any{"tool_ids": []any{"notion:update_page"}}},
		{"not configured", nil, admin, "github", nil, map[string]any{"tool_ids": []any{"nowhere:tool"}}},
		{"no server in the id", nil, admin, "github", nil, map[string]any{"tool_ids": []any{"list_issues"}}},
		{"ready server keeps the case hint", nil, admin, "notion", nil, map[string]any{"tool_ids": []any{"github:LIST_ISSUES"}}},
		{"ready server, held tool", nil, admin, "notion", nil, map[string]any{"tool_ids": []any{"github:create_issue"}}},
		{"direct surface", nil, admin, "github",
			func(p *MCPProxyServer) mcpserver.ToolHandlerFunc { return p.describeToolHandler(describeSurfaceDirect) },
			map[string]any{"tool_ids": []any{"github__no_such_tool", "github:no_such_tool"}}},
		{"outcomes off", func(c *config.Config) { c.AgentServerOutcomes = &no }, admin, "github", nil,
			map[string]any{"tool_ids": []any{"github:no_such_tool"}}},
		{"advertising off", func(c *config.Config) { c.AdvertiseUpstreamServers = &no }, admin, "github", nil,
			map[string]any{"tool_ids": []any{"github:no_such_tool"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxy, rt := newDescribeOutcomeFixture(t, tc.configure)
			handler := mcpserver.ToolHandlerFunc(proxy.handleDescribeTool)
			if tc.handler != nil {
				handler = tc.handler(proxy)
			}
			ctx := tc.ctx(proxy)
			before := describeText(t, ctx, handler, tc.args)
			breakServer(rt, tc.broken, signInError)
			assert.Equal(t, before, describeText(t, ctx, handler, tc.args))
			assert.NotContains(t, before, describeErrServerUnavailable)
			if strings.Contains(tc.name, "case hint") {
				assert.Contains(t, before, "did you mean 'github:list_issues'")
			}
		})
	}
}

func TestDescribeOutcome_CheckModeHasNoOutcome(t *testing.T) {
	for _, s := range outcomeDescribeSurfaces() {
		proxy, rt := newDescribeOutcomeFixture(t, nil)
		breakServer(rt, "github", signInError)
		text := describeText(t, adminCtx(), s.call(proxy), map[string]any{"tool_ids": []any{s.id("list_issues")}, "check": true})
		assert.NotContains(t, text, describeErrServerUnavailable, s.name)
	}
}

// A long fleet of unavailable servers must not push out the one named.
func TestDescribeOutcome_NotLimitedByTheListCap(t *testing.T) {
	proxy, rt := newDescribeOutcomeFixture(t, nil)
	for i := range 25 { // more than the list holds, all sorted before notion
		breakServer(rt, fmt.Sprintf("a%02d", i), signInError)
	}
	breakServer(rt, "notion", signInError)
	disconnect(t, proxy, "notion")
	_, resp := describeOne(t, adminCtx(), proxy.handleDescribeTool, "notion:update_page")
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, describeErrServerUnavailable, resp.Errors[0]["error"])
}

// A tool the profile hides and a name that does not exist must get the same
// answer, however the profile hides it.
func TestDescribeOutcome_HiddenToolLooksLikeAnUnknownOne(t *testing.T) {
	for _, s := range outcomeDescribeSurfaces() {
		t.Run(s.name, func(t *testing.T) {
			proxy, rt := newDescribeOutcomeFixture(t, func(c *config.Config) {
				c.Profiles = append(c.Profiles, config.ProfileConfig{
					Name: "no-unannotated", Servers: []string{"github"}, Unannotated: "deny",
				})
			})
			rt.Supervisor().StateView().UpdateServer("github", func(s *stateview.ServerStatus) {
				s.Tools = append(append([]stateview.ToolInfo{}, s.Tools...), stateview.ToolInfo{Name: "hidden_tool"})
			})
			breakServer(rt, "github", signInError)
			call, ctx := s.call(proxy), urlProfileCtx(proxy, "no-unannotated")
			for _, connected := range []bool{true, false} {
				if !connected {
					disconnect(t, proxy, "github")
				}
				hidden, resp := describeOne(t, ctx, call, s.id("hidden_tool"))
				require.Len(t, resp.Errors, 1)
				assert.Equal(t, describeErrNotFound, resp.Errors[0]["error"])
				absent, _ := describeOne(t, ctx, call, s.id("absent_tool"))
				assert.Equal(t, strings.ReplaceAll(hidden, "hidden_tool", "absent_tool"), absent)
			}
			// A tool the profile shows still says why it cannot be used.
			_, resp := describeOne(t, ctx, call, s.id("list_issues"))
			require.Len(t, resp.Errors, 1)
			assert.Equal(t, describeErrServerUnavailable, resp.Errors[0]["error"])
		})
	}
}

// On /mcp/s/<server> a hidden tool whose own name starts with "<server>__"
// must not change how the id is read.
func TestDescribeOutcome_HiddenPrefixedNameIsReadAsUnknown(t *testing.T) {
	ask := func(listed bool) string {
		proxy, rt := newDescribeOutcomeFixture(t, func(c *config.Config) {
			c.Profiles = append(c.Profiles, config.ProfileConfig{
				Name: "no-archive", Servers: []string{"github"},
				Tools: &config.ProfileToolRules{Deny: []string{"github:github__archive"}},
			})
		})
		if listed {
			tool := config.ToolMetadata{Name: "github__archive", ServerName: "github", ParamsJSON: "{}"}
			proxy.publishDirectCatalog(buildDirectCatalog([]*config.ToolMetadata{&tool}, nil))
			rt.Supervisor().StateView().UpdateServer("github", func(s *stateview.ServerStatus) {
				s.Tools = append(append([]stateview.ToolInfo{}, s.Tools...), stateview.ToolInfo{Name: tool.Name})
			})
		}
		breakServer(rt, "github", signInError)
		text, _ := describeOne(t, urlProfileCtx(proxy, "no-archive"), proxy.singleServerDescribeHandler("github"), "github__archive")
		return text
	}
	assert.Equal(t, ask(false), ask(true))
}

// A batch over the limit is refused before any per-id work: the recorded ids
// are still the ones the caller sent, not qualified with the server's name.
func TestSingleServerDescribe_OversizedBatchIsNotResolved(t *testing.T) {
	proxy, rt := newDescribeOutcomeFixture(t, nil)
	events := rt.SubscribeEvents()
	defer rt.UnsubscribeEvents(events)
	ids := make([]any, maxDescribeToolIDs+1)
	for i := range ids {
		ids[i] = "list_issues"
	}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"tool_ids": ids}
	result, err := proxy.singleServerDescribeHandler("github")(adminCtx(), req)
	require.NoError(t, err)
	assert.True(t, result.IsError)
	for {
		select {
		case evt := <-events:
			if evt.Type != runtime.EventTypeActivityInternalToolCall {
				continue
			}
			row, err := json.Marshal(evt.Payload)
			require.NoError(t, err)
			assert.Contains(t, string(row), "list_issues")
			assert.NotContains(t, string(row), "github:list_issues")
			return
		default:
			t.Fatal("no activity event for the refused batch")
		}
	}
}

// check mode takes more ids than a definition batch; each is still read as
// this server's tool.
func TestSingleServerDescribe_CheckTakesMoreThanADefinitionBatch(t *testing.T) {
	proxy, _ := newDescribeOutcomeFixture(t, nil)
	verdicts := func(ids ...any) []any {
		text := describeText(t, adminCtx(), proxy.singleServerDescribeHandler("github"), map[string]any{"tool_ids": ids, "check": true})
		var resp map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &resp))
		out, ok := resp["results"].([]any)
		require.True(t, ok, text)
		require.Len(t, out, len(ids), text)
		return out
	}
	names := []any{"list_issues", "create_issue", "Create_issue", "no_such_1", "no_such_2", "no_such_3"}
	require.Greater(t, len(names), maxDescribeToolIDs)
	var single []any
	for _, name := range names {
		single = append(single, verdicts(name)...)
	}
	assert.Equal(t, single, verdicts(names...))
}
