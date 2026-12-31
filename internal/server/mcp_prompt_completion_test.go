package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// completionUpstream answers completion/complete for its one prompt and
// records what it was asked.
type completionUpstream struct {
	mu     sync.Mutex
	asked  []string
	answer *mcp.Completion
	err    error
}

func (u *completionUpstream) CompletePromptArgument(_ context.Context, name string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asked = append(u.asked, fmt.Sprintf("%s/%s=%s ctx=%v", name, arg.Name, arg.Value, cc.Arguments))
	return u.answer, u.err
}

func (u *completionUpstream) calls() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.asked...)
}

const completionTestPrompt = "review.code"

// completionProxy is a proxy built with aggregation on (or off) in front of
// the named upstreams, each with one prompt that takes a "language" argument.
// An upstream with a nil provider does not advertise completions.
func completionProxy(t *testing.T, aggregate bool, upstreams map[string]*completionUpstream) *MCPProxyServer {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	proxy, _ := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		cfg.EnablePrompts = true
		cfg.AggregateUpstreamPrompts = aggregate
		off := false
		cfg.QuarantineEnabled = &off
	})
	um := newTestUpstreamManager(t, zap.NewNop(), proxy.config, nil, secret.NewTestWildcardResolver(), nil)
	for name, provider := range upstreams {
		opts := []mcpserver.ServerOption{mcpserver.WithPromptCapabilities(true)}
		if provider != nil {
			opts = append(opts, mcpserver.WithCompletions(), mcpserver.WithPromptCompletionProvider(provider))
		}
		srv := mcpserver.NewMCPServer("up", "0.0.1", opts...)
		srv.AddPrompt(mcp.NewPrompt(completionTestPrompt, mcp.WithArgument("language")),
			func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				return &mcp.GetPromptResult{}, nil
			})
		fixture := servertest.NewTestStreamableHTTPServer(srv)
		t.Cleanup(func() { closeHTTPFixture(fixture) })
		stopUpstreamBeforeFixtureClose(t, um, name)
		require.NoError(t, um.AddServerConfig(name, &config.ServerConfig{
			Name: name, Protocol: "streamable-http", URL: fixture.URL, Enabled: true,
		}))
		client, ok := um.GetClient(name)
		require.True(t, ok)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		require.NoError(t, client.Connect(ctx))
		cancel()
	}
	proxy.upstreamManager = um
	proxy.RefreshPrompts()
	return proxy
}

type completionReply struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
		Completion   struct {
			Values  []string `json:"values"`
			Total   int      `json:"total"`
			HasMore bool     `json:"hasMore"`
		} `json:"completion"`
	} `json:"result"`
}

func sendForCompletion(t *testing.T, ctx context.Context, srv *mcpserver.MCPServer, method, params string) completionReply {
	t.Helper()
	raw, err := json.Marshal(srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`)))
	require.NoError(t, err)
	var reply completionReply
	require.NoError(t, json.Unmarshal(raw, &reply), string(raw))
	return reply
}

const completionInitParams = `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}`

func completeParams(prompt, argument string) string {
	return `{"ref":{"type":"ref/prompt","name":"` + prompt + `"},"argument":{"name":"` + argument + `","value":"py"},"context":{"arguments":{"style":"short"}}}`
}

func completionAdmin() context.Context {
	return auth.WithAuthContext(context.Background(), auth.AdminContext())
}

func completionAgent(servers ...string) context.Context {
	return auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: servers, Permissions: []string{auth.PermRead},
	})
}

func TestPromptCompletion_ForwardedOnEveryAggregatedSurface(t *testing.T) {
	up := &completionUpstream{answer: &mcp.Completion{Values: []string{"python", "pytorch"}, Total: 7, HasMore: true}}
	proxy := completionProxy(t, true, map[string]*completionUpstream{"up": up})
	display := FormatDirectPromptName("up", completionTestPrompt)

	for label, srv := range map[string]*mcpserver.MCPServer{
		"retrieve": proxy.server, "direct": proxy.directServer, "code-exec": proxy.codeExecServer, "call-tool": proxy.callToolServer,
	} {
		t.Run(label, func(t *testing.T) {
			before := len(up.calls())
			assert.Contains(t, sendForCompletion(t, completionAdmin(), srv, "initialize", completionInitParams).Result.Capabilities, "completions")
			got := sendForCompletion(t, completionAdmin(), srv, "completion/complete", completeParams(display, "language"))
			require.Nil(t, got.Error)
			assert.Equal(t, []string{"python", "pytorch"}, got.Result.Completion.Values)
			assert.Equal(t, 7, got.Result.Completion.Total)
			assert.True(t, got.Result.Completion.HasMore)
			assert.Equal(t, []string{completionTestPrompt + "/language=py ctx=map[style:short]"}, up.calls()[before:],
				"the upstream must be asked once, under its own prompt name")
		})
	}
}

func TestPromptCompletion_OffByDefault(t *testing.T) {
	proxy := completionProxy(t, false, nil)
	for label, srv := range map[string]*mcpserver.MCPServer{
		"retrieve": proxy.server, "direct": proxy.directServer, "code-exec": proxy.codeExecServer, "call-tool": proxy.callToolServer,
	} {
		assert.NotContains(t, sendForCompletion(t, completionAdmin(), srv, "initialize", completionInitParams).Result.Capabilities, "completions", label)
		got := sendForCompletion(t, completionAdmin(), srv, "completion/complete", completeParams("setup-new-mcp-server", "x"))
		require.NotNil(t, got.Error, label)
		assert.Equal(t, mcp.METHOD_NOT_FOUND, got.Error.Code, label)
	}
}

func TestPromptCompletion_UnreachablePromptsAnswerAlike(t *testing.T) {
	mine := &completionUpstream{answer: &mcp.Completion{Values: []string{"python"}}}
	hidden := &completionUpstream{answer: &mcp.Completion{Values: []string{"secret-project"}}}
	proxy := completionProxy(t, true, map[string]*completionUpstream{"mine": mine, "hidden": hidden})
	ctx := completionAgent("mine")

	ok := sendForCompletion(t, ctx, proxy.callToolServer, "completion/complete", completeParams(FormatDirectPromptName("mine", completionTestPrompt), "language"))
	require.Nil(t, ok.Error)
	assert.Equal(t, []string{"python"}, ok.Result.Completion.Values)

	refusal := func(name, argument string) string {
		got := sendForCompletion(t, ctx, proxy.callToolServer, "completion/complete", completeParams(name, argument))
		require.NotNil(t, got.Error, name)
		return fmt.Sprintf("%d %s", got.Error.Code, strings.ReplaceAll(got.Error.Message, name, "<name>"))
	}
	hiddenName := FormatDirectPromptName("hidden", completionTestPrompt)
	absent := refusal("mine__nothing", "language")
	assert.Equal(t, absent, refusal(hiddenName, "language"))
	assert.Equal(t, absent, refusal(hiddenName, "undeclared"))
	assert.Empty(t, hidden.calls(), "an unreachable server must not be asked")

	// Aggregation switched off at run time: nothing upstream is reachable,
	// also before the refresh has cleared the registered prompts.
	proxy.config.AggregateUpstreamPrompts = false
	assert.Equal(t, absent, refusal(FormatDirectPromptName("mine", completionTestPrompt), "language"))
}

func TestPromptCompletion_NothingToSuggestIsAnEmptyList(t *testing.T) {
	up := &completionUpstream{answer: &mcp.Completion{Values: []string{"x"}}}
	proxy := completionProxy(t, true, map[string]*completionUpstream{"up": up, "plain": nil})
	for label, params := range map[string]string{
		"built-in prompt":            completeParams("setup-new-mcp-server", "language"),
		"undeclared argument":        completeParams(FormatDirectPromptName("up", completionTestPrompt), "nope"),
		"server without completions": completeParams(FormatDirectPromptName("plain", completionTestPrompt), "language"),
	} {
		got := sendForCompletion(t, completionAdmin(), proxy.callToolServer, "completion/complete", params)
		require.Nil(t, got.Error, label)
		assert.NotNil(t, got.Result.Completion.Values, label)
		assert.Empty(t, got.Result.Completion.Values, label)
	}
	assert.Empty(t, up.calls())

	// A disconnected server is not reconnected for a suggestion.
	client, ok := proxy.upstreamManager.GetClient("up")
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	got := sendForCompletion(t, completionAdmin(), proxy.callToolServer, "completion/complete", completeParams(FormatDirectPromptName("up", completionTestPrompt), "language"))
	require.Nil(t, got.Error)
	assert.Empty(t, got.Result.Completion.Values)
	assert.False(t, client.IsConnected())
}

func TestPromptCompletion_UpstreamErrorTextIsNotForwarded(t *testing.T) {
	up := &completionUpstream{err: errors.New("db password hunter2 rejected")}
	proxy := completionProxy(t, true, map[string]*completionUpstream{"up": up})
	got := sendForCompletion(t, completionAdmin(), proxy.callToolServer, "completion/complete", completeParams(FormatDirectPromptName("up", completionTestPrompt), "language"))
	require.NotNil(t, got.Error)
	assert.NotContains(t, got.Error.Message, "hunter2")
}

func TestPromptCompletion_AnswerIsBounded(t *testing.T) {
	values := []string{strings.Repeat("x", maxCompletionValueBytes+1)}
	for i := range 150 {
		values = append(values, fmt.Sprintf("v%03d", i))
	}
	up := &completionUpstream{answer: &mcp.Completion{Values: values, Total: 151}}
	proxy := completionProxy(t, true, map[string]*completionUpstream{"up": up})
	got := sendForCompletion(t, completionAdmin(), proxy.callToolServer, "completion/complete", completeParams(FormatDirectPromptName("up", completionTestPrompt), "language"))
	require.Nil(t, got.Error)
	require.Len(t, got.Result.Completion.Values, 100)
	assert.Equal(t, "v000", got.Result.Completion.Values[0], "an oversized value is dropped, never cut")
	assert.True(t, got.Result.Completion.HasMore)
	assert.Zero(t, got.Result.Completion.Total)
}

func TestPromptCompletion_OutputPolicy(t *testing.T) {
	const awsKey = "AKIAIOSFODNN7REALKEY"
	display := FormatDirectPromptName("up", completionTestPrompt)
	setup := func(t *testing.T, cfg *config.OutputSanitisationConfig, values ...string) (*MCPProxyServer, func(want int) []runtime.Event) {
		up := &completionUpstream{answer: &mcp.Completion{Values: values, Total: len(values)}}
		proxy := completionProxy(t, true, map[string]*completionUpstream{"up": up})
		proxy.config.OutputSanitisation = cfg
		require.Nil(t, proxy.sanitisationDetector, "the policy is switched on after start")
		rt := proxy.mainServer.runtime
		events := rt.SubscribeEvents()
		t.Cleanup(func() { rt.UnsubscribeEvents(events) })
		// Reads the decisions recorded up to a marker emitted now.
		return proxy, func(want int) []runtime.Event {
			t.Helper()
			proxy.emitActivityPolicyDecision(context.Background(), "marker", "marker", "", "marker", "strip", "marker", "")
			var got []runtime.Event
			deadline := time.After(5 * time.Second)
			for {
				select {
				case evt := <-events:
					if evt.Type != runtime.EventTypeActivityPolicyDecision {
						continue
					}
					if evt.Payload["server_name"] == "marker" {
						require.Len(t, got, want)
						return got
					}
					got = append(got, evt)
				case <-deadline:
					t.Fatal("no marker event")
				}
			}
		}
	}
	ask := func(t *testing.T, proxy *MCPProxyServer) completionReply {
		return sendForCompletion(t, completionAdmin(), proxy.callToolServer, "completion/complete", completeParams(display, "language"))
	}

	t.Run("redact withholds the suggestions it would change", func(t *testing.T) {
		proxy, decisions := setup(t, promptRedactCfg(), "python", awsKey)
		got := ask(t, proxy)
		require.Nil(t, got.Error)
		assert.Equal(t, []string{"python"}, got.Result.Completion.Values)
		row := decisions(1)[0]
		assert.Equal(t, "up", row.Payload["server_name"])
		assert.NotContains(t, fmt.Sprint(row.Payload), awsKey)
	})

	t.Run("strip withholds a suggestion with control sequences", func(t *testing.T) {
		cfg := config.DefaultOutputSanitisationConfig()
		cfg.StripControlChars = true
		proxy, decisions := setup(t, cfg, "python", "a\x1b[31mb")
		got := ask(t, proxy)
		require.Nil(t, got.Error)
		assert.Equal(t, []string{"python"}, got.Result.Completion.Values)
		decisions(1)
	})

	t.Run("block refuses the answer", func(t *testing.T) {
		proxy, decisions := setup(t, promptBlockCfg(), "python", awsKey)
		got := ask(t, proxy)
		require.NotNil(t, got.Error)
		assert.NotContains(t, got.Error.Message, awsKey)
		assert.Equal(t, "blocked", decisions(1)[0].Payload["decision"])
	})

	t.Run("a clean answer leaves no row", func(t *testing.T) {
		proxy, decisions := setup(t, promptRedactCfg(), "python")
		require.Nil(t, ask(t, proxy).Error)
		decisions(0)
	})
}

// A single-server endpoint offers no completion, for prompts or templates.
func TestCompletion_NotOnSingleServerOptions(t *testing.T) {
	proxy, _ := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		cfg.EnablePrompts, cfg.AggregateUpstreamPrompts, cfg.AggregateUpstreamResources = true, true, true
	})
	srv := mcpserver.NewMCPServer("s", "0", proxy.singleServerOpts...)
	assert.NotContains(t, sendForCompletion(t, completionAdmin(), srv, "initialize", completionInitParams).Result.Capabilities, "completions")
}
