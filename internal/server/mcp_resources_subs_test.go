package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

const (
	subURI   = "file:///same.md"
	subProxy = "mcpproxy://upstream/alpha/file:///same.md"
)

// newSubClient is a client session on srv that belongs to base's caller.
func newSubClient(t *testing.T, env *resourceTestEnv, srv *mcpserver.MCPServer, base context.Context, id string) *resListener {
	t.Helper()
	l := newResListener(t, srv, base, id)
	env.proxy.claimResourceSession(l.sess, resourcePrincipalKeyFor(base))
	return l
}

// updated takes the addresses of the resources/updated queued on the session.
func (l *resListener) updated() []string {
	out := []string{}
	for {
		select {
		case n := <-l.sess.ch:
			if n.Method == mcp.MethodNotificationResourceUpdated {
				out = append(out, n.Params.AdditionalFields["uri"].(string))
			}
		default:
			return out
		}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 10*time.Second, 10*time.Millisecond, what)
}

// awaitUpdate pushes uri upstream until l is told (the GET stream opens in
// the background) and returns the address it was told about.
func awaitUpdate(t *testing.T, env *resourceTestEnv, server, uri string, l *resListener) string {
	t.Helper()
	var got []string
	eventually(t, "an update for "+uri, func() bool {
		env.upstreams[server].pushUpdated(uri)
		time.Sleep(20 * time.Millisecond)
		got = append(got, l.updated()...)
		return len(got) > 0
	})
	return got[0]
}

func subCount(p *MCPProxyServer) (upstreams, clients int) {
	p.resourceSubs.mu.Lock()
	defer p.resourceSubs.mu.Unlock()
	for _, up := range p.resourceSubs.upstreams {
		clients += len(up.subs)
	}
	return len(p.resourceSubs.upstreams), clients
}

// FR-028/FR-029: all clients share one upstream subscription; each is told
// with the address it used; the last one to leave releases it.
func TestResourceSubs_SharedAndReleased(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p, up := env.proxy, env.upstreams["alpha"]
	single := p.SingleServerMCP("alpha")
	a := newSubClient(t, env, p.server, adminCtx(), "a")
	b := newSubClient(t, env, p.directServer, adminCtx(), "b")
	c := newSubClient(t, env, single, adminCtx(), "c")
	other := newSubClient(t, env, p.server, adminCtx(), "other")

	require.NoError(t, p.subscribeResource(a.ctx, p.server, subProxy))
	require.NoError(t, p.subscribeResource(a.ctx, p.server, subProxy), "twice is once")
	require.NoError(t, p.subscribeResource(b.ctx, p.directServer, subProxy))
	require.NoError(t, p.subscribeResource(c.ctx, single, subURI))
	assert.Equal(t, []string{"+" + subURI}, up.subRequests())

	assert.Equal(t, subProxy, awaitUpdate(t, env, "alpha", subURI, a))
	assert.Equal(t, subProxy, awaitUpdate(t, env, "alpha", subURI, b))
	assert.Equal(t, subURI, awaitUpdate(t, env, "alpha", subURI, c), "the original URI on /mcp/s/")
	assert.Empty(t, other.updated())

	p.unsubscribeResource(a.ctx, p.server, subProxy)
	p.unsubscribeResource(other.ctx, p.server, subProxy)
	p.server.UnregisterSession(context.Background(), "a")
	p.directServer.UnregisterSession(context.Background(), "b")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, []string{"+" + subURI}, up.subRequests(), "one client is left")
	single.UnregisterSession(context.Background(), "c")
	eventually(t, "the release", func() bool { return len(up.subRequests()) == 2 })
	assert.Equal(t, "-"+subURI, up.subRequests()[1])
	eventually(t, "nothing kept", func() bool { u, n := subCount(p); return u == 0 && n == 0 })
	assert.Empty(t, p.resourceSubs.perSession)
}

// FR-027: who may not read may not subscribe, and learns nothing: every
// refusal is the read's own, and nothing is sent upstream.
func TestResourceSubs_Refused(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha", "beta")
	p := env.proxy
	admin := newSubClient(t, env, p.server, adminCtx(), "admin")
	scoped := newSubClient(t, env, p.server, resTokenCtx(t, env, "beta"), "scoped")

	for name, tc := range map[string]struct {
		l    *resListener
		addr string
	}{
		"out of reach":     {scoped, subProxy},
		"unknown server":   {admin, "mcpproxy://upstream/nowhere/file:///same.md"},
		"unknown address":  {admin, "mcpproxy://upstream/alpha/notes://x"},
		"withheld":         {admin, "mcpproxy://upstream/alpha/file:///poison.md"},
		"withheld by rule": {admin, "mcpproxy://upstream/alpha/file:///withheld/x"},
		"skill":            {admin, "mcpproxy://upstream/alpha/skill://demo/SKILL.md"},
		"not an address":   {admin, subURI},
	} {
		err := p.subscribeResource(tc.l.ctx, p.server, tc.addr)
		assert.EqualError(t, err, resourceNotFound(tc.l.ctx, tc.addr).Error(), name)
	}
	assert.ErrorIs(t, p.subscribeResource(admin.ctx, p.server, "mcpproxy://upstream/beta/file:///same.md"), errSubscriptionUnsupported)

	// A session another credential initialized, and no session at all.
	stolen := p.server.WithContext(resTokenCtx(t, env, "beta"), admin.sess)
	stolenAnon := p.server.WithContext(auth.WithAuthContext(context.Background(), credentialKindContext(auth.AnonymousContext(), auth.CredentialKindAnonymous)), admin.sess)
	assert.Error(t, p.subscribeResource(stolen, p.server, subProxy))
	assert.ErrorIs(t, p.subscribeResource(stolenAnon, p.server, subProxy), errSubscriptionSession)
	assert.ErrorIs(t, p.subscribeResource(p.server.WithContext(adminCtx(), nil), p.server, subProxy), errSubscriptionSession)

	assert.Empty(t, env.upstreams["alpha"].subRequests())
	_, n := subCount(p)
	assert.Zero(t, n)
}

func TestResourceSubs_SessionLimit(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p := env.proxy
	l := newSubClient(t, env, p.server, adminCtx(), "l")
	for i := range maxResourceSubsPerSession {
		require.NoError(t, p.subscribeResource(l.ctx, p.server, fmt.Sprintf("mcpproxy://upstream/alpha/file:///f%d", i)))
	}
	assert.ErrorIs(t, p.subscribeResource(l.ctx, p.server, subProxy), errSubscriptionLimit)
	p.unsubscribeResource(l.ctx, p.server, "mcpproxy://upstream/alpha/file:///f0")
	assert.NoError(t, p.subscribeResource(l.ctx, p.server, subProxy))
}

// FR-029: reach is decided again at delivery. A revoked token is told
// nothing more, and its subscription goes, upstream included.
func TestResourceSubs_RevokedTokenAtDelivery(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p, up := env.proxy, env.upstreams["alpha"]
	l := newSubClient(t, env, p.server, resTokenCtx(t, env, "alpha"), "l")
	require.NoError(t, p.subscribeResource(l.ctx, p.server, subProxy))
	awaitUpdate(t, env, "alpha", subURI, l)
	time.Sleep(100 * time.Millisecond)
	l.updated()

	require.NoError(t, p.storage.RevokeAgentToken("res-token"))
	up.pushUpdated(subURI)
	eventually(t, "the upstream release", func() bool { return len(up.subRequests()) == 2 })
	assert.Empty(t, l.updated())
}

// The sweep ends a revoked subscription without any update.
func TestResourceSubs_SweepEndsRevoked(t *testing.T) {
	old := resourceSubSweepInterval
	resourceSubSweepInterval = 50 * time.Millisecond
	env := newResourceTestEnv(t, nil, "sub:alpha")
	t.Cleanup(func() { env.proxy.StopResourceRefreshes(5 * time.Second); resourceSubSweepInterval = old })
	l := newSubClient(t, env, env.proxy.server, resTokenCtx(t, env, "alpha"), "l")
	require.NoError(t, env.proxy.subscribeResource(l.ctx, env.proxy.server, subProxy))
	require.NoError(t, env.proxy.storage.RevokeAgentToken("res-token"))
	eventually(t, "the release", func() bool { return len(env.upstreams["alpha"].subRequests()) == 2 })
}

// FR-028: quarantine, disable, opt-out and the feature switch end a
// subscription with the rebuild they cause.
func TestResourceSubs_AdminStateEndsThem(t *testing.T) {
	no := false
	for name, change := range map[string]func(*config.Config){
		"quarantined":   func(c *config.Config) { c.Servers[0].Quarantined = true },
		"disabled":      func(c *config.Config) { c.Servers[0].Enabled = false },
		"opted out":     func(c *config.Config) { c.Servers[0].ExposeResources = &no },
		"served skills": nil,
		"feature off":   func(c *config.Config) { c.AggregateUpstreamResources = false },
	} {
		t.Run(name, func(t *testing.T) {
			env := newResourceTestEnv(t, nil, "sub:alpha")
			l := newSubClient(t, env, env.proxy.server, adminCtx(), "l")
			require.NoError(t, env.proxy.subscribeResource(l.ctx, env.proxy.server, subProxy))
			if change == nil {
				// Not even a rebuild is needed: the record alone decides.
				require.NoError(t, env.proxy.storage.MarkSkillsAnnounced("alpha"))
				env.proxy.settleResourceSubs(false)
			} else {
				change(env.proxy.config)
				env.proxy.RefreshResources()
			}
			eventually(t, "the end", func() bool { u, n := subCount(env.proxy); return u == 0 && n == 0 })
		})
	}
}

// FR-028: across a reconnect the subscription waits for the generation of
// the new connection, and is then made again there.
func TestResourceSubs_Reconnect(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p, up := env.proxy, env.upstreams["alpha"]
	l := newSubClient(t, env, p.server, adminCtx(), "l")
	require.NoError(t, p.subscribeResource(l.ctx, p.server, subProxy))
	c, _ := env.um.GetClient("alpha")
	require.NoError(t, c.Disconnect())
	p.settleResourceSubs(false)
	time.Sleep(100 * time.Millisecond)
	_, n := subCount(p)
	require.Equal(t, 1, n, "a disconnected server keeps it")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	p.settleResourceSubs(false)
	time.Sleep(100 * time.Millisecond)
	assert.Len(t, up.subRequests(), 1, "not before the new generation is published")
	assert.Error(t, p.subscribeResource(newSubClient(t, env, p.server, adminCtx(), "m").ctx, p.server, subProxy),
		"a new subscription is refused as a read is; it asks for the rebuild")

	eventually(t, "the re-subscribe", func() bool { return len(up.subRequests()) == 2 })
	assert.Equal(t, subProxy, awaitUpdate(t, env, "alpha", subURI, l))
}

// Another credential that initializes the session again ends what the
// previous one subscribed to.
func TestResourceSubs_SessionTakenOver(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p := env.proxy
	l := newSubClient(t, env, p.server, adminCtx(), "l")
	require.NoError(t, p.subscribeResource(l.ctx, p.server, subProxy))
	resInitialize(t, p.server, p.server.WithContext(resTokenCtx(t, env, "alpha"), l.sess))
	eventually(t, "the end", func() bool { u, _ := subCount(p); return u == 0 })
}

// subHTTP serves h as ctx's caller.
type subHTTP struct {
	t   *testing.T
	url string
}

func newSubHTTP(t *testing.T, base context.Context, h http.Handler) *subHTTP {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if ac := auth.AuthContextFromContext(base); ac != nil {
			ctx = auth.WithAuthContext(ctx, ac)
		}
		h.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(func() { closeHTTPFixture(hs) })
	return &subHTTP{t: t, url: hs.URL}
}

func (c *subHTTP) post(sid, method string, params any) (int, http.Header, map[string]any) {
	c.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 5, "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, c.url, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		req.Header.Set(mcpserver.HeaderKeySessionID, sid)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, resp.Header, out
}

// FR-026/FR-030 over HTTP: announced, answered, delivered on the GET stream;
// a closed stream keeps the subscription, the session's end releases it.
func TestResourceSubs_OverHTTP(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p, up := env.proxy, env.upstreams["alpha"]
	s := &Server{mcpProxy: p}
	c := newSubHTTP(t, adminCtx(), s.withResourceSubscriptions(
		mcpserver.NewStreamableHTTPServer(p.server, clientFacingStreamableOptions(nil)...)))

	_, h, init := c.post("", "initialize", map[string]any{"protocolVersion": "2025-11-25",
		"capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "0"}})
	sid := h.Get(mcpserver.HeaderKeySessionID)
	require.NotEmpty(t, sid)
	caps := init["result"].(map[string]any)["capabilities"].(map[string]any)["resources"].(map[string]any)
	assert.Equal(t, true, caps["subscribe"])

	uri := map[string]any{"uri": subProxy}
	status, _, _ := c.post("mcp-session-unknown", "resources/subscribe", uri)
	assert.GreaterOrEqual(t, status, 400, "the transport's own session check applies")
	_, _, bad := c.post(sid, "resources/subscribe", map[string]any{})
	assert.EqualValues(t, mcp.INVALID_PARAMS, bad["error"].(map[string]any)["code"])
	_, _, nf := c.post(sid, "resources/subscribe", map[string]any{"uri": "mcpproxy://upstream/x/file:///y"})
	assert.EqualValues(t, mcp.RESOURCE_NOT_FOUND, nf["error"].(map[string]any)["code"])
	assert.Empty(t, up.subRequests())

	_, _, ok := c.post(sid, "resources/subscribe", uri)
	require.Nil(t, ok["error"], "%v", ok)
	assert.Equal(t, map[string]any{}, ok["result"])

	for range 2 { // the second stream is a reopened one
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.url, http.NoBody)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set(mcpserver.HeaderKeySessionID, sid)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		got := make(chan string, 64)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if strings.Contains(sc.Text(), mcp.MethodNotificationResourceUpdated) {
					got <- sc.Text()
				}
			}
		}()
		eventually(t, "an update on the stream", func() bool {
			up.pushUpdated(subURI)
			select {
			case line := <-got:
				return strings.Contains(line, subProxy)
			case <-time.After(50 * time.Millisecond):
				return false
			}
		})
		cancel()
		resp.Body.Close()
	}
	assert.Equal(t, []string{"+" + subURI}, up.subRequests())

	req, _ := http.NewRequest(http.MethodDelete, c.url, http.NoBody)
	req.Header.Set(mcpserver.HeaderKeySessionID, sid)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	eventually(t, "the release", func() bool { return len(up.subRequests()) == 2 })
}

// FR-004: with the feature off nothing changes on the wire.
func TestResourceSubs_FeatureOffIsTheTransports(t *testing.T) {
	proxy, _ := createTestProxyWithRuntime(t, nil)
	bare := mcpserver.NewStreamableHTTPServer(proxy.server, clientFacingStreamableOptions(nil)...)
	for _, h := range []http.Handler{bare, (&Server{mcpProxy: proxy}).withResourceSubscriptions(bare)} {
		c := newSubHTTP(t, adminCtx(), h)
		_, hdr, init := c.post("", "initialize", map[string]any{"protocolVersion": "2025-11-25",
			"capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "0"}})
		assert.NotContains(t, init["result"].(map[string]any)["capabilities"], "resources")
		_, _, out := c.post(hdr.Get(mcpserver.HeaderKeySessionID), "resources/subscribe", map[string]any{"uri": subProxy})
		assert.EqualValues(t, mcp.METHOD_NOT_FOUND, out["error"].(map[string]any)["code"])
	}
}

// Every MCP endpoint answers subscriptions in front of its transport; only
// the remote address does not.
func TestResourceSubs_EveryEndpointWired(t *testing.T) {
	bare := 0
	for _, f := range []string{"server.go", "auto_routing_serve.go"} {
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		for _, call := range strings.Split(string(src), "s.idleSessions.guard(")[1:] {
			args, _, _ := strings.Cut(call, "\n")
			switch {
			case strings.Contains(args, "s.withResourceSubscriptions("), strings.HasPrefix(args, "ep.transport, next,"):
			case strings.HasPrefix(args, "remoteStreamable, remoteStreamable,"):
				bare++
			default:
				t.Errorf("%s: an endpoint without subscriptions: %s", f, args)
			}
		}
	}
	assert.Equal(t, 1, bare)
}

const initParams = `{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"0"}}`

func (c *subHTTP) raw(method, sid, body string) (int, string) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, c.url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcpserver.HeaderKeySessionID, sid)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body) // a stream ends with the timeout
	return resp.StatusCode, string(b)
}

// A notification queued while no stream is open goes out with the answer to
// the next request, a subscription request included.
func TestResourceSubs_QueuedNotificationSurvivesTheProbe(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p := env.proxy
	c := newSubHTTP(t, adminCtx(), (&Server{mcpProxy: p}).withResourceSubscriptions(
		mcpserver.NewStreamableHTTPServer(p.server, clientFacingStreamableOptions(nil)...)))
	_, h, _ := c.post("", "initialize", json.RawMessage(initParams))
	sid := h.Get(mcpserver.HeaderKeySessionID)
	_, _, ok := c.post(sid, "resources/subscribe", map[string]any{"uri": subProxy})
	require.Nil(t, ok["error"])
	p.server.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, nil)

	status, body := c.raw(http.MethodPost, sid,
		`{"jsonrpc":"2.0","id":9,"method":"resources/unsubscribe","params":{"uri":"mcpproxy://upstream/alpha/file:///other"}}`)
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, mcp.MethodNotificationToolsListChanged)
	events := strings.Split(strings.TrimSpace(body), "\n\n")
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":9,"result":{}}`, strings.TrimPrefix(events[len(events)-1], "event: message\ndata: "))
}

// A session's stream carries its owner's resource addresses, so another
// credential that knows the session id gets none of it, whatever it sends.
func TestResourceSubs_SessionOfAnotherCredential(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	h := (&Server{mcpProxy: env.proxy}).withResourceSubscriptions(
		mcpserver.NewStreamableHTTPServer(env.proxy.server, clientFacingStreamableOptions(nil)...))
	owner := newSubHTTP(t, adminCtx(), h)
	other := newSubHTTP(t, resTokenCtx(t, env, "beta"), h)
	_, hdr, _ := owner.post("", "initialize", json.RawMessage(initParams))
	sid := hdr.Get(mcpserver.HeaderKeySessionID)
	_, _, ok := owner.post(sid, "resources/subscribe", map[string]any{"uri": subProxy})
	require.Nil(t, ok["error"])

	for _, tc := range [][2]string{
		{http.MethodGet, ""}, {http.MethodDelete, ""},
		{http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` + initParams + `}`},
	} {
		status, _ := other.raw(tc[0], sid, tc[1])
		assert.Equal(t, http.StatusNotFound, status, tc)
	}
	status, _ := owner.raw(http.MethodPost, sid, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	assert.Equal(t, http.StatusOK, status)
	_, n := subCount(env.proxy)
	assert.Equal(t, 1, n)
}

// A generation that could not list the server whole says nothing about its
// addresses: the subscription waits for the next one.
func TestResourceSubs_IncompleteListingKeepsThem(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p := env.proxy
	l := newSubClient(t, env, p.server, adminCtx(), "l")
	require.NoError(t, p.subscribeResource(l.ctx, p.server, subProxy))
	agg := &p.resourceAgg
	agg.mu.Lock()
	agg.exact, agg.templates, agg.complete = nil, nil, map[string]bool{}
	agg.mu.Unlock()
	cur, _ := p.currentResourceStamp("alpha")
	assert.Equal(t, subscriptionPending, agg.subscriptionOffer("alpha", subURI, cur))
	p.settleResourceSubs(false)
	time.Sleep(50 * time.Millisecond)
	_, n := subCount(p)
	assert.Equal(t, 1, n)
}

// A repeated subscribe that fails takes nothing away.
func TestResourceSubs_FailedRepeatKeepsTheFirst(t *testing.T) {
	env := newResourceTestEnv(t, nil, "sub:alpha")
	p := env.proxy
	l := newSubClient(t, env, p.server, adminCtx(), "l")
	require.NoError(t, p.subscribeResource(l.ctx, p.server, subProxy))
	p.resourceSubs.mu.Lock()
	up := p.resourceSubs.upstreams[resourceUpstreamKey{server: "alpha", uri: subURI}]
	p.resourceSubs.mu.Unlock()
	up.lock <- struct{}{}
	ctx, cancel := context.WithTimeout(l.ctx, 50*time.Millisecond)
	defer cancel()
	assert.Error(t, p.subscribeResource(ctx, p.server, subProxy))
	<-up.lock
	_, n := subCount(p)
	assert.Equal(t, 1, n)
}
