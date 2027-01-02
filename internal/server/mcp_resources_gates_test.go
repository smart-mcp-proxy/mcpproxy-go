package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
)

// Spec 139 FR-025/FR-029: before a client is told anything, its credential is
// checked again by its kind; whatever cannot be checked is refused.
func TestResourceListener_CredentialIsCheckedByKind(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) { c.MCPOAuthEnabled = true })
	p := env.proxy
	require.True(t, env.rt.OAuthLoginService().Enabled(), "the grant lookup must be reached")
	p.config.APIKey = "first-key"

	admin := func(kind auth.CredentialKind) context.Context {
		return auth.WithAuthContext(context.Background(), credentialKindContext(auth.AdminContext(), kind))
	}
	listener := func(ctx context.Context) *resourceListener {
		l := &resourceListener{ctx: ctx}
		if h, ok := apiKeyHashFromContext(ctx); ok {
			l.apiKeyHash = h
		}
		return l
	}
	holds := func(l *resourceListener) bool {
		ctx, err := p.listenerContext(l)
		if err != nil {
			assert.ErrorIs(t, err, errListenerCredential)
			assert.Nil(t, ctx, "a refusal hands out no context")
		}
		return err == nil
	}

	apiKey := listener(withAuthenticatedAPIKey(admin(auth.CredentialKindAPIKey), "first-key"))
	assert.True(t, holds(apiKey))
	assert.False(t, holds(listener(admin(auth.CredentialKindAPIKey))), "no record of the key it presented")
	p.config.APIKey = "second-key"
	assert.False(t, holds(apiKey), "a rotated API key")
	p.config.APIKey = ""
	assert.False(t, holds(apiKey), "no API key at all")

	anonymous := listener(auth.WithAuthContext(context.Background(),
		credentialKindContext(auth.AnonymousContext(), auth.CredentialKindAnonymous)))
	assert.True(t, holds(anonymous))
	p.config.RequireMCPAuth = true
	assert.False(t, holds(anonymous), "require_mcp_auth was switched on")

	assert.True(t, holds(listener(admin(auth.CredentialKindSocket))))
	assert.True(t, holds(listener(context.Background())), "in-process caller")
	assert.True(t, holds(listener(admin(""))), "in-process administrator")

	assert.False(t, holds(listener(resAgentCtx("alpha"))), "an agent with no credential kind")
	assert.False(t, holds(listener(admin("something-new"))), "an unknown kind")
	assert.False(t, holds(listener(auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, CredentialKind: auth.CredentialKindOAuth, GrantID: "gone", ClientID: "c",
	}))), "a browser login that is not there")
}

// Spec 139 FR-028: a server that comes back without resources.subscribe ends
// the subscriptions to it; its clients are not kept waiting for updates that
// cannot come.
func TestResourceSubs_ServerStopsSupportingThem(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p, up := env.proxy, env.upstreams["alpha"]
	l := newSubClient(t, env, p.server, adminCtx(), "l")
	require.NoError(t, p.subscribeResource(l.ctx, p.server, subProxy))

	c, _ := env.um.GetClient("alpha")
	require.NoError(t, c.Disconnect())
	mcpserver.WithResourceCapabilities(false, false)(up.srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	p.RefreshResources()

	eventually(t, "the end", func() bool { u, n := subCount(p); return u == 0 && n == 0 })
	assert.Equal(t, []string{"+" + subURI}, up.subRequests(), "nothing is asked of a server that does not support it")
}

// Spec 139 FR-009: binary items are held to the same address rules as text
// items: each goes out under the namespace, and one the caller may not read
// by itself refuses the whole answer.
func TestResources_BinaryItemAddresses(t *testing.T) {
	const asked = "file:///alpha.md"
	env := newResourceTestEnv(t, nil, "alpha")
	blob := func(uri string) mcp.ResourceContents {
		return mcp.BlobResourceContents{URI: uri, MIMEType: "image/png", Blob: "AP8A/w=="}
	}
	read := func(items ...mcp.ResourceContents) map[string]any {
		env.upstreams["alpha"].answer = func(string) []mcp.ResourceContents { return items }
		return resRPC(t, env.proxy.server, adminCtx(), "resources/read", readParams("mcpproxy://upstream/alpha/"+asked))
	}

	got := read(blob(asked), blob("file:///same.md"))
	require.Nil(t, got["error"], "%v", got)
	var uris []any
	for _, item := range got["result"].(map[string]any)["contents"].([]any) {
		uris = append(uris, item.(map[string]any)["uri"])
		assert.Equal(t, "AP8A/w==", item.(map[string]any)["blob"])
	}
	assert.Equal(t, []any{"mcpproxy://upstream/alpha/" + asked, "mcpproxy://upstream/alpha/file:///same.md"}, uris)

	for name, uri := range map[string]string{
		"skill file":               "skill://demo/SKILL.md",
		"withheld":                 "file:///poison.md",
		"under a withheld pattern": "file:///withheld/x",
	} {
		got := read(blob(asked), blob(uri))
		require.NotNil(t, got["error"], name)
		refusal := got["error"].(map[string]any)
		assert.EqualValues(t, mcp.RESOURCE_NOT_FOUND, refusal["code"], name)
		assert.Equal(t, resourceNotFound(adminCtx(), "mcpproxy://upstream/alpha/"+asked).Error(), refusal["message"], name)
		b, _ := json.Marshal(got)
		assert.NotContains(t, string(b), "AP8A", name)
		assert.NotContains(t, string(b), uri, name)
	}
}

// Spec 139 FR-009/FR-011: what a read may carry along is decided by one
// generation.
func TestResourceAggregation_AdmitsResult(t *testing.T) {
	var cur upstream.ResourceStamp
	agg := &resourceAggregation{
		stamp:             map[string]upstream.ResourceStamp{"s": cur},
		exact:             map[string]map[string]struct{}{"s": {"file:///a": {}}},
		templates:         map[string]map[string]*mcp.URITemplate{"s": {"doc:///{id}": mustUpstreamTemplate(t, "doc:///{id}"), "nil": nil}},
		withheld:          map[string]map[string]struct{}{"s": {"doc:///secret": {}}},
		withheldTemplates: map[string][]*mcp.URITemplate{"s": {mustUpstreamTemplate(t, "doc:///hidden/{id}")}},
		complete:          map[string]bool{},
	}
	for name, tc := range map[string]struct {
		uri, tmpl string
		items     []string
		want      bool
	}{
		"exact":                               {"file:///a", "", []string{"file:///a"}, true},
		"through a template":                  {"doc:///1", "doc:///{id}", nil, true},
		"extra item of a template":            {"file:///a", "", []string{"doc:///2"}, true},
		"extra item nobody listed":            {"file:///a", "", []string{"file:///b"}, false},
		"extra item withheld":                 {"file:///a", "", []string{"doc:///secret"}, false},
		"extra item is a skill":               {"file:///a", "", []string{"skill://x/SKILL.md"}, false},
		"withheld":                            {"doc:///secret", "doc:///{id}", nil, false},
		"template gone":                       {"doc:///1", "old:///{id}", nil, false},
		"template does not fit":               {"file:///a", "doc:///{id}", nil, false},
		"exact gone":                          {"file:///b", "", nil, false},
		"extra item under a withheld pattern": {"file:///a", "", []string{"doc:///hidden/1"}, false},
	} {
		assert.Equal(t, tc.want, agg.admitsResult("s", tc.uri, tc.tmpl, tc.items, cur), name)
	}

	// A whole listing admits an extra item it does not name, so here only the
	// rule itself can refuse one.
	agg.complete["s"] = true
	assert.True(t, agg.admitsResult("s", "file:///a", "", []string{"file:///b"}, cur))
	assert.False(t, agg.admitsResult("s", "file:///a", "", []string{"skill://x/SKILL.md"}, cur), "a skill file")
	assert.False(t, agg.admitsResult("s", "file:///a", "", []string{"doc:///secret"}, cur), "withheld")
	assert.False(t, agg.admitsResult("s", "file:///a", "", []string{"doc:///hidden/1"}, cur), "under a withheld pattern")

	agg.exact["unlisted"] = agg.exact["s"]
	assert.False(t, agg.admitsResult("unlisted", "file:///a", "", nil, cur), "a server with no session in the generation")
}

// A long upstream error is cut at the limit, never inside a character.
func TestBoundResourceErrorText(t *testing.T) {
	short := strings.Repeat("x", maxResourceErrorText)
	assert.Equal(t, short, boundResourceErrorText(short))
	long := "x" + strings.Repeat("é", maxResourceErrorText)
	got, marked := strings.CutSuffix(boundResourceErrorText(long), "…")
	assert.True(t, marked, "the cut is visible")
	assert.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasPrefix(long, got))
	assert.LessOrEqual(t, len(got), maxResourceErrorText)
	assert.Greater(t, len(got), maxResourceErrorText-2*utf8.UTFMax, "no more is cut than needed")
}
