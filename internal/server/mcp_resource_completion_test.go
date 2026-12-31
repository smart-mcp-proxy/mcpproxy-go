package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// templateCompletions answers completion/complete for resource templates and
// records what it was asked.
type templateCompletions struct {
	mu     sync.Mutex
	asked  []string
	answer mcp.Completion
	err    error
	onAsk  func()
}

func (u *templateCompletions) CompleteResourceArgument(_ context.Context, uri string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asked = append(u.asked, fmt.Sprintf("%s %s=%s ctx=%v", uri, arg.Name, arg.Value, cc.Arguments))
	if u.onAsk != nil {
		u.onAsk()
	}
	answer := u.answer
	return &answer, u.err
}

func (u *templateCompletions) calls() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.asked...)
}

const completionTestTemplate = "file:///{+path}"

func completeTemplate(pattern, argument string) string {
	return `{"ref":{"type":"ref/resource","uri":"` + pattern + `"},"argument":{"name":"` + argument + `","value":"gu"},"context":{"arguments":{"lang":"en"}}}`
}

func newTemplateCompletionEnv(t *testing.T, answers map[string]*templateCompletions, configure func(*config.Config), names ...string) *resourceTestEnv {
	t.Helper()
	return newResourceTestEnvWith(t, configure, func(f *resourceUpstream) {
		if a := answers[f.label]; a != nil {
			f.completions = a
		}
	}, names...)
}

func TestTemplateCompletion_ForwardedOnEveryAggregatedSurface(t *testing.T) {
	up := &templateCompletions{answer: mcp.Completion{Values: []string{"guide.md", "gulp.md"}, Total: 7, HasMore: true}}
	e := newTemplateCompletionEnv(t, map[string]*templateCompletions{"docs": up}, nil, "docs")

	for label, srv := range map[string]*mcpserver.MCPServer{
		"retrieve": e.proxy.server, "direct": e.proxy.directServer, "code-exec": e.proxy.codeExecServer, "call-tool": e.proxy.callToolServer,
	} {
		t.Run(label, func(t *testing.T) {
			before := len(up.calls())
			assert.Contains(t, sendForCompletion(t, completionAdmin(), srv, "initialize", completionInitParams).Result.Capabilities, "completions")
			got := sendForCompletion(t, completionAdmin(), srv, "completion/complete",
				completeTemplate(resourceaddr.PrefixTemplate("docs", completionTestTemplate), "path"))
			require.Nil(t, got.Error)
			assert.Equal(t, []string{"guide.md", "gulp.md"}, got.Result.Completion.Values)
			assert.Equal(t, 7, got.Result.Completion.Total)
			assert.True(t, got.Result.Completion.HasMore)
			assert.Equal(t, []string{completionTestTemplate + " path=gu ctx=map[lang:en]"}, up.calls()[before:],
				"the upstream must be asked once, under its own pattern")
		})
	}
}

func TestTemplateCompletion_OffByDefault(t *testing.T) {
	e := newTemplateCompletionEnv(t, nil, func(c *config.Config) { c.AggregateUpstreamResources = false }, "docs")
	for label, srv := range map[string]*mcpserver.MCPServer{
		"retrieve": e.proxy.server, "direct": e.proxy.directServer, "code-exec": e.proxy.codeExecServer, "call-tool": e.proxy.callToolServer,
	} {
		assert.NotContains(t, sendForCompletion(t, completionAdmin(), srv, "initialize", completionInitParams).Result.Capabilities, "completions", label)
		got := sendForCompletion(t, completionAdmin(), srv, "completion/complete",
			completeTemplate(resourceaddr.PrefixTemplate("docs", completionTestTemplate), "path"))
		require.NotNil(t, got.Error, label)
		assert.Equal(t, mcp.METHOD_NOT_FOUND, got.Error.Code, label)
	}
}

func TestTemplateCompletion_UnreachableTemplatesAnswerAlike(t *testing.T) {
	mine := &templateCompletions{answer: mcp.Completion{Values: []string{"guide.md"}}}
	hidden := &templateCompletions{answer: mcp.Completion{Values: []string{"secret-project.md"}}}
	e := newTemplateCompletionEnv(t, map[string]*templateCompletions{"mine": mine, "hidden": hidden}, nil, "mine", "hidden")
	ctx := completionAgent("mine")
	mineTemplate := resourceaddr.PrefixTemplate("mine", completionTestTemplate)

	refusal := func(pattern, argument string) string {
		t.Helper()
		got := sendForCompletion(t, ctx, e.proxy.callToolServer, "completion/complete", completeTemplate(pattern, argument))
		require.NotNil(t, got.Error, pattern)
		return fmt.Sprintf("%d %s", got.Error.Code, strings.ReplaceAll(got.Error.Message, pattern, "<uri>"))
	}
	absent := refusal(resourceaddr.PrefixTemplate("mine", "nothing:///{x}"), "x")
	for label, pattern := range map[string]string{
		"hidden server":        resourceaddr.PrefixTemplate("hidden", completionTestTemplate),
		"unknown server":       resourceaddr.PrefixTemplate("nobody", completionTestTemplate),
		"withheld by the scan": resourceaddr.PrefixTemplate("mine", "file:///withheld/{name}"),
		"not namespaced":       completionTestTemplate,
		"an exact resource":    resourceaddr.Encode("mine", "file:///same.md"),
	} {
		assert.Equal(t, absent, refusal(pattern, "path"), label)
	}
	assert.Equal(t, absent, refusal(resourceaddr.PrefixTemplate("hidden", completionTestTemplate), "undeclared"))
	assert.Empty(t, hidden.calls(), "an unreachable server must not be asked")
	assert.Empty(t, mine.calls())

	ok := sendForCompletion(t, ctx, e.proxy.callToolServer, "completion/complete", completeTemplate(mineTemplate, "path"))
	require.Nil(t, ok.Error)
	assert.Equal(t, []string{"guide.md"}, ok.Result.Completion.Values)

	// Switched off at run time, before a refresh has cleared the generation.
	e.proxy.config.AggregateUpstreamResources = false
	assert.Equal(t, absent, refusal(mineTemplate, "path"))
	assert.Len(t, mine.calls(), 1)
}

// A caller that loses reach while the server answers learns nothing of the
// answer, as on the read path.
func TestTemplateCompletion_RevokedWhileTheServerAnswers(t *testing.T) {
	for label, upstreamErr := range map[string]error{"answer": nil, "error": errors.New("failed")} {
		t.Run(label, func(t *testing.T) {
			up := &templateCompletions{answer: mcp.Completion{Values: []string{"AKIAIOSFODNN7REALKEY"}}, err: upstreamErr}
			e := newTemplateCompletionEnv(t, map[string]*templateCompletions{"docs": up}, nil, "docs")
			e.proxy.config.OutputSanitisation = promptBlockCfg()
			events := e.rt.SubscribeEvents()
			t.Cleanup(func() { e.rt.UnsubscribeEvents(events) })
			up.onAsk = func() { e.proxy.config.AggregateUpstreamResources = false }
			got := sendForCompletion(t, completionAdmin(), e.proxy.callToolServer, "completion/complete",
				completeTemplate(resourceaddr.PrefixTemplate("docs", completionTestTemplate), "path"))
			require.NotNil(t, got.Error)
			assert.Contains(t, got.Error.Message, "not found")
			assert.Len(t, up.calls(), 1)
			for len(events) > 0 {
				assert.NotEqual(t, runtime.EventTypeActivityPolicyDecision, (<-events).Type, "a decision derived from the answer was recorded")
			}
		})
	}
}

func TestTemplateCompletion_NothingToSuggestIsAnEmptyList(t *testing.T) {
	up := &templateCompletions{answer: mcp.Completion{Values: []string{"x"}}}
	e := newTemplateCompletionEnv(t, map[string]*templateCompletions{"docs": up}, nil, "docs", "plain")
	for label, params := range map[string]string{
		"undeclared argument":        completeTemplate(resourceaddr.PrefixTemplate("docs", completionTestTemplate), "nope"),
		"server without completions": completeTemplate(resourceaddr.PrefixTemplate("plain", completionTestTemplate), "path"),
	} {
		got := sendForCompletion(t, completionAdmin(), e.proxy.callToolServer, "completion/complete", params)
		require.Nil(t, got.Error, label)
		assert.NotNil(t, got.Result.Completion.Values, label)
		assert.Empty(t, got.Result.Completion.Values, label)
	}
	assert.Empty(t, up.calls())
}

func TestTemplateCompletion_UpstreamErrorTextIsNotForwarded(t *testing.T) {
	const signed = "https://store.example/doc?X-Amz-Signature=3f1c9ab27d"
	up := &templateCompletions{err: errors.New("db password hunter2 rejected by " + signed)}
	e := newTemplateCompletionEnv(t, map[string]*templateCompletions{"docs": up}, nil, "docs")
	core, logs := observer.New(zap.DebugLevel)
	e.proxy.logger = zap.New(core)
	got := sendForCompletion(t, completionAdmin(), e.proxy.callToolServer, "completion/complete",
		completeTemplate(resourceaddr.PrefixTemplate("docs", completionTestTemplate), "path"))
	require.NotNil(t, got.Error)
	assert.NotContains(t, got.Error.Message, "hunter2")
	assert.NotContains(t, got.Error.Message, "not found")
	entries := logs.FilterMessage("resource template argument completion failed").All()
	require.Len(t, entries, 1)
	assert.Contains(t, fmt.Sprint(entries[0].ContextMap()), "store.example")
	assert.NotContains(t, fmt.Sprint(entries[0].ContextMap()), "3f1c9ab27d")
}

func TestTemplateCompletion_BoundedAndChecked(t *testing.T) {
	const awsKey = "AKIAIOSFODNN7REALKEY"
	values := []string{awsKey}
	for i := range 150 {
		values = append(values, fmt.Sprintf("v%03d", i))
	}
	up := &templateCompletions{answer: mcp.Completion{Values: values, Total: 151}}
	e := newTemplateCompletionEnv(t, map[string]*templateCompletions{"docs": up}, nil, "docs")
	events := e.rt.SubscribeEvents()
	t.Cleanup(func() { e.rt.UnsubscribeEvents(events) })
	ask := func() completionReply {
		return sendForCompletion(t, completionAdmin(), e.proxy.callToolServer, "completion/complete",
			completeTemplate(resourceaddr.PrefixTemplate("docs", completionTestTemplate), "path"))
	}
	decision := func() runtime.Event {
		t.Helper()
		for {
			select {
			case evt := <-events:
				if evt.Type == runtime.EventTypeActivityPolicyDecision {
					return evt
				}
			default:
				t.Fatal("no policy decision recorded")
			}
		}
	}

	got := ask()
	require.Nil(t, got.Error)
	assert.Len(t, got.Result.Completion.Values, 100)
	assert.True(t, got.Result.Completion.HasMore)

	e.proxy.config.OutputSanitisation = promptRedactCfg()
	got = ask()
	require.Nil(t, got.Error)
	assert.Len(t, got.Result.Completion.Values, 99)
	assert.NotContains(t, got.Result.Completion.Values, awsKey)
	row := decision()
	assert.Equal(t, "docs", row.Payload["server_name"])
	assert.Contains(t, fmt.Sprint(row.Payload), "resource template argument suggestion")
	assert.NotContains(t, fmt.Sprint(row.Payload), awsKey)

	e.proxy.config.OutputSanitisation = promptBlockCfg()
	got = ask()
	require.NotNil(t, got.Error)
	assert.NotContains(t, got.Error.Message, awsKey)
	assert.Equal(t, "blocked", decision().Payload["decision"])
}
