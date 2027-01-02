package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// Spec 137 PR-3: the upstream's listing fields reach agents.

// richUpstream is a real upstream whose one tool sets every listing field.
type richUpstream struct {
	srv  *mcpserver.MCPServer
	url  string
	tool mcp.Tool
}

func newRichUpstream(t *testing.T) *richUpstream {
	t.Helper()
	u := &richUpstream{srv: mcpserver.NewMCPServer("rich-upstream", "1.0.0", mcpserver.WithToolCapabilities(true))}
	u.tool = mcp.NewTool("list_items", mcp.WithDescription("Lists the items"),
		mcp.WithTitleAnnotation("Items hint"), mcp.WithReadOnlyHintAnnotation(true), mcp.WithTaskSupport(mcp.TaskSupportOptional))
	u.tool.Title = "List items"
	u.tool.DeferLoading = true
	u.tool.Icons = []mcp.Icon{{Src: "https://example.com/i.png", MIMEType: "image/png", Sizes: []string{"48x48"}, Theme: mcp.IconThemeDark}}
	u.tool.Meta = &mcp.Meta{AdditionalFields: map[string]any{
		"vendor/id":                    42,
		"vendor/nested":                map[string]any{"title": "kept as data"},
		"anthropic/maxResultSizeChars": 7,
	}}
	u.publish()
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(u.srv))
	t.Cleanup(func() { closeHTTPFixture(hs) })
	u.url = hs.URL
	return u
}

func (u *richUpstream) publish() {
	u.srv.SetTools(mcpserver.ServerTool{Tool: u.tool, Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("none"), nil
	}})
}

// rawListedTool is the named tool of a tools/list answer, as sent.
func rawListedTool(t *testing.T, c *client.Client, name string) map[string]json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.GetTransport().SendRequest(ctx, transport.JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId("raw-" + name), Method: "tools/list"})
	require.NoError(t, err)
	require.Nil(t, resp.Error)
	var list struct {
		Tools []map[string]json.RawMessage `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &list))
	for _, tool := range list.Tools {
		if string(tool["name"]) == `"`+name+`"` {
			return tool
		}
	}
	return nil
}

func callForEntry(t *testing.T, c *client.Client, tool string, args map[string]any, list string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := mcp.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = tool, args
	res, err := c.CallTool(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, fwdText(res))
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(fwdText(res)), &body))
	entries, _ := body[list].([]any)
	require.Len(t, entries, 1, "%s: %s", tool, fwdText(res))
	return entries[0].(map[string]any)
}

func TestListingExtras_AgentsSeeWhatTheUpstreamSent(t *testing.T) {
	for _, mode := range []string{config.DirectToolResponseModeFull, config.DirectToolResponseModeDeferred} {
		t.Run(mode, func(t *testing.T) {
			up := newRichUpstream(t)
			env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("rich", up.url)}, func(cfg *config.Config, _ string) {
				cfg.DirectToolResponseMode = mode
			})

			for path, name := range map[string]string{"/mcp/all": "rich__list_items", "/mcp/s/rich": "list_items"} {
				c := env.fwdClient(path, nil)
				require.Eventually(t, func() bool { return rawListedTool(t, c, name)["title"] != nil }, 20*time.Second, 50*time.Millisecond, path)
				got := rawListedTool(t, c, name)
				assert.JSONEq(t, `"List items"`, string(got["title"]), path)
				assert.JSONEq(t, `true`, string(got["defer_loading"]), path)
				assert.JSONEq(t, `[{"src":"https://example.com/i.png","mimeType":"image/png","sizes":["48x48"],"theme":"dark"}]`, string(got["icons"]), path)
				assert.Contains(t, string(got["annotations"]), `"Items hint"`, path)
				assert.NotContains(t, got, "execution", path)
				var meta map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(got["_meta"], &meta), path)
				assert.Equal(t, `42`, string(meta["vendor/id"]), path)
				assert.JSONEq(t, `{"title":"kept as data"}`, string(meta["vendor/nested"]), path)
				assert.NotContains(t, meta, directToolStampMetaKey, path)
				assert.NotEqual(t, "7", string(meta[maxResultSizeCharsMetaKey]), "%s: the upstream cannot set mcpproxy's own key", path)

				d := callForEntry(t, c, "describe_tool", map[string]any{"tool_ids": []any{name}}, "definitions")
				assertDescribedExtras(t, d, path)
			}

			c := env.fwdClient("/mcp", nil)
			assertDescribedExtras(t, callForEntry(t, c, "describe_tool", map[string]any{"tool_ids": []any{"rich:list_items"}}, "definitions"), "/mcp")
			for _, path := range []string{"/mcp", "/mcp/code"} {
				c := env.fwdClient(path, nil)
				full := callForEntry(t, c, "retrieve_tools", map[string]any{"query": "lists items", "detail": "full"}, "tools")
				assert.Equal(t, "List items", full["title"], path)
				for _, k := range []string{"icons", "_meta", "meta", "defer_loading", "task_support", "execution"} {
					assert.NotContains(t, full, k, path)
				}
			}
			// The code-execution surface always answers in full form.
			compact := callForEntry(t, c, "retrieve_tools", map[string]any{"query": "lists items", "detail": "compact"}, "tools")
			for _, k := range []string{"title", "icons", "_meta", "meta", "defer_loading", "task_support", "execution"} {
				assert.NotContains(t, compact, k)
			}
		})
	}
}

func assertDescribedExtras(t *testing.T, d map[string]any, path string) {
	t.Helper()
	assert.Equal(t, "List items", d["title"], path)
	assert.Equal(t, true, d["defer_loading"], path)
	assert.Equal(t, "optional", d["task_support"], path)
	for _, k := range []string{"icons", "_meta", "meta", "execution"} {
		assert.NotContains(t, d, k, path)
	}
}

// SC-006: a discovery pass that finds only an extra changed publishes it.
func TestListingExtras_ExtrasOnlyChangeReachesDirectClients(t *testing.T) {
	up := newRichUpstream(t)
	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("rich", up.url)}, nil)
	c := env.fwdClient("/mcp/all", nil)
	require.Eventually(t, func() bool { return rawListedTool(t, c, "rich__list_items")["icons"] != nil }, 20*time.Second, 50*time.Millisecond)

	up.tool.Icons = nil
	up.tool.DeferLoading = false
	up.publish()
	require.NoError(t, env.proxyServer.runtime.DiscoverAndIndexTools(context.Background()))
	require.Eventually(t, func() bool {
		got := rawListedTool(t, c, "rich__list_items")
		return got != nil && got["icons"] == nil && got["defer_loading"] == nil
	}, 20*time.Second, 50*time.Millisecond)
}

func TestForwardedToolMeta(t *testing.T) {
	encode := func(raw string) string {
		b, err := json.Marshal(forwardedToolMeta(json.RawMessage(raw)))
		require.NoError(t, err)
		return string(b)
	}
	assert.Equal(t, `{"vendor/id":9007199254740993}`, encode(`{"vendor/id":9007199254740993}`), "numbers keep their digits")
	for _, raw := range []string{``, `{}`, `not json`, `{"anthropic/maxResultSizeChars":1,"app.mcpproxy/direct-tool-identity":{}}`} {
		assert.Nil(t, forwardedToolMeta(json.RawMessage(raw)), raw)
	}
}

func extrasTool(l *config.ToolListingExtras) *config.ToolMetadata {
	tool := skewTool("gh", "create", "Create an issue", `{"type":"object"}`, &config.ToolAnnotations{ReadOnlyHint: boolPtr(false)})
	tool.Listing = l
	return tool
}

// Which changes tell clients to list again, on both direct mounts.
func TestListingExtras_ListChangedOnlyForVisibleChanges(t *testing.T) {
	base := func() *config.ToolListingExtras {
		return &config.ToolListingExtras{TaskSupport: "optional", Meta: json.RawMessage(`{"vendor/x":1,"anthropic/maxResultSizeChars":1}`)}
	}
	cases := map[string]struct {
		change func(*config.ToolListingExtras)
		told   int
	}{
		"nothing":             {func(*config.ToolListingExtras) {}, 0},
		"icon":                {func(l *config.ToolListingExtras) { l.Icons = []toollisting.Icon{{Src: "https://example.com/i.png"}} }, 1},
		"meta value":          {func(l *config.ToolListingExtras) { l.Meta = json.RawMessage(`{"vendor/x":2}`) }, 1},
		"owned meta key only": {func(l *config.ToolListingExtras) { l.Meta = json.RawMessage(`{"vendor/x":1}`) }, 0},
		"defer_loading":       {func(l *config.ToolListingExtras) { l.DeferLoading = true }, 1},
		"task support":        {func(l *config.ToolListingExtras) { l.TaskSupport = "required" }, 0},
		"withheld title":      {func(l *config.ToolListingExtras) { l.Title = "Unreviewed" }, 0},
		"task support and icon": {func(l *config.ToolListingExtras) {
			l.TaskSupport = ""
			l.Icons = []toollisting.Icon{{Src: "https://example.com/i.png"}}
		}, 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			tool := extrasTool(base())
			p := newSkewFixture(t, []*config.ToolMetadata{tool}).proxy
			p.titleSource = func(string, string) (string, string) { return "", "" }
			p.directDiscovery = func(context.Context) ([]*config.ToolMetadata, []string, error) {
				mu.Lock()
				defer mu.Unlock()
				return []*config.ToolMetadata{tool}, nil, nil
			}
			single := newSingleServerSurfaceForTest(t, p, "gh")
			p.RefreshDirectModeTools()
			sessions := map[string]*notifyingSession{}
			for mount, srv := range map[string]*mcpserver.MCPServer{"/mcp/all": p.directServer, "/mcp/s/gh": single.server} {
				sessions[mount] = newNotifyingSession("watcher")
				require.NoError(t, srv.RegisterSession(context.Background(), sessions[mount]))
			}

			l := base()
			tc.change(l)
			mu.Lock()
			tool = extrasTool(l)
			mu.Unlock()
			p.RefreshDirectModeTools()
			p.RefreshDirectModeTools()
			for mount, s := range sessions {
				assert.Equal(t, tc.told, s.drainListChanged(), mount)
			}

			// describe_tool follows every change, announced or not.
			want := any(l.TaskSupport)
			if l.TaskSupport == "" {
				want = nil
			}
			d := callDescribeDirect(t, p, adminCtx(), []interface{}{"gh__create"})
			require.Len(t, d.Definitions, 1)
			assert.Equal(t, want, d.Definitions[0]["task_support"])
			assert.NotContains(t, d.Definitions[0], "title")
			req := mcp.CallToolRequest{}
			req.Params.Arguments = map[string]any{"tool_ids": []any{"create"}}
			res, err := p.singleServerDescribeHandler("gh")(adminCtx(), req)
			require.NoError(t, err)
			var own describeToolResponse
			require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &own))
			require.Len(t, own.Definitions, 1)
			assert.Equal(t, want, own.Definitions[0]["task_support"])
		})
	}
}

// FR-017b: direct describe_tool serves a rendered title only while it is the
// emitted one, and never a newer one the catalog did not render.
func TestListingExtras_DirectTitleIsCheckedAtResponseTime(t *testing.T) {
	emitted := map[string][2]string{"gh:create": {"Top", ""}}
	p := titleProxy(emitted)
	meta := &config.ToolMetadata{ServerName: "gh", Name: "gh:create", Listing: &config.ToolListingExtras{Title: "Top"}}
	for _, opts := range []toolEntryOpts{{direct: true}, {direct: true, annotationsOverride: &config.ToolAnnotations{}}} {
		emitted["gh:create"] = [2]string{"Top", ""}
		assert.Equal(t, "Top", p.buildFullToolEntry(&config.SearchResult{Tool: meta}, opts)["title"])
		for _, now := range [][2]string{{"", ""}, {"Newer", "Newer"}} {
			emitted["gh:create"] = now
			assert.NotContains(t, p.buildFullToolEntry(&config.SearchResult{Tool: meta}, opts), "title")
		}
	}
}

func TestReadCache_TopLevelTitleIsCheckedAgain(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	seedEntryBuilderFixture(t, proxy)
	proxy.config.QuarantineEnabled = new(bool)
	top, ann := "Top title", "Hint title"
	proxy.titleSource = func(string, string) (string, string) { return top, ann }
	ctx := context.Background()
	key := cachedListing(t, proxy, ctx)
	page := func() string { return resultText(t, readCachePage(t, proxy, ctx, key, 0, 50)) }

	got := page()
	assert.Contains(t, got, "Top title")
	assert.Contains(t, got, "Hint title")

	top = ""
	got = page()
	assert.NotContains(t, got, "Top title", "withheld since")
	assert.Contains(t, got, "Hint title")
}

// SC-003: a top-level title that is no longer approved leaves the wire of both
// direct mounts without a rebuild.
func TestListingExtras_WithdrawnTopTitleLeavesTheWire(t *testing.T) {
	top := "Approved top"
	p := newSkewFixture(t, nil).proxy
	p.titleSource = func(string, string) (string, string) { return top, "" }
	require.NoError(t, p.storage.SaveUpstreamServer(&config.ServerConfig{Name: "gh", Enabled: true}))
	require.NoError(t, p.storage.SaveToolApproval(&storage.ToolApprovalRecord{ServerName: "gh", ToolName: "create", Status: storage.ToolApprovalStatusApproved}))
	p.directDiscovery = func(context.Context) ([]*config.ToolMetadata, []string, error) {
		return []*config.ToolMetadata{extrasTool(&config.ToolListingExtras{Title: "Approved top"})}, nil, nil
	}
	p.RefreshDirectModeTools()
	single := newSingleServerSurfaceForTest(t, p, "gh")
	list := func(srv *mcpserver.MCPServer) string {
		raw, err := json.Marshal(srv.HandleMessage(withDirectRequestKindBox(adminCtx()), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
		require.NoError(t, err)
		return string(raw)
	}
	for mount, srv := range map[string]*mcpserver.MCPServer{"/mcp/all": p.directServer, "/mcp/s/gh": single.server} {
		top = "Approved top"
		assert.Contains(t, list(srv), `"title":"Approved top"`, mount)
		top = ""
		got := list(srv)
		assert.Contains(t, got, "Create an issue", mount)
		assert.NotContains(t, got, "Approved top", mount)
	}
}

// FR-020: the REST fallback rows carry the extras, scanner input never does.
func TestListingExtras_NotInScannerInput(t *testing.T) {
	s := newAdmissionTestServer(t, newFakeSecurityScanner(), &config.ServerConfig{Name: "srv", Enabled: true})
	s.runtime.Supervisor().StateView().UpdateServer("srv", func(st *stateview.ServerStatus) {
		st.Connected = true
		st.Tools = []stateview.ToolInfo{{Name: "rich", Listing: &config.ToolListingExtras{DeferLoading: true}}}
	})
	rows, err := s.serverToolMaps("srv", false)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.NotNil(t, rows[0]["listing"])
	rows, err = s.serverToolMaps("srv", true)
	require.NoError(t, err)
	assert.NotContains(t, rows[0], "listing")

	peers, err := (&configServerInfoProvider{server: s, cfg: s.runtime.Config()}).GetAllServerTools()
	require.NoError(t, err)
	require.Len(t, peers["srv"], 1)
	assert.NotContains(t, peers["srv"][0], "listing")
}
