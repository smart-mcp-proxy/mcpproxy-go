package server

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
)

// TestRemoteRoute_SignInRoutes pins the Spec 145 PR-2 additions to the remote
// allow-list: each route answers only its own method, the query only where
// the protocol needs one, and the exact request-target.
func TestRemoteRoute_SignInRoutes(t *testing.T) {
	cases := []struct {
		method, target string
		want           remoteRouteKind
		id             string
	}{
		{http.MethodPost, "/oauth/register", remoteRouteRegister, ""},
		{http.MethodPost, "/oauth/token", remoteRouteToken, ""},
		{http.MethodGet, "/oauth/authorize?client_id=a&state=s", remoteRouteAuthorize, ""},
		{http.MethodGet, "/oauth/wait?request=abc", remoteRouteWait, ""},
		{http.MethodPost, "/mcp/oauth/chatgpt", remoteRouteMCP, "chatgpt"},
		{http.MethodGet, "/mcp/oauth/chatgpt", remoteRouteMCP, "chatgpt"},
		{http.MethodDelete, "/mcp/oauth/chatgpt", remoteRouteMCP, "chatgpt"},

		{http.MethodGet, "/oauth/register", remoteRouteNone, ""},
		{http.MethodPost, "/oauth/register?x=1", remoteRouteNone, ""},
		{http.MethodGet, "/oauth/token", remoteRouteNone, ""},
		{http.MethodPost, "/oauth/token?code=x", remoteRouteNone, ""},
		{http.MethodPost, "/oauth/authorize", remoteRouteNone, ""},
		{http.MethodPost, "/oauth/wait?request=abc", remoteRouteNone, ""},
		{http.MethodGet, "/oauth/authorize/", remoteRouteNone, ""},
		{http.MethodGet, "/oauth/approve", remoteRouteNone, ""},
		{http.MethodGet, "/oauth/consent", remoteRouteNone, ""},
		{http.MethodPut, "/mcp/oauth/chatgpt", remoteRouteNone, ""},
		{http.MethodPatch, "/mcp/oauth/chatgpt", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/chatgpt?apikey=x", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/chatgpt/", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/chatgpt/x", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/Chat", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/a%2Fb", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/../../mcp", remoteRouteNone, ""},
		{http.MethodPost, "/mcp", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/s/github", remoteRouteNone, ""},
		{http.MethodGet, "/api/v1/oauth/remote/requests", remoteRouteNone, ""},
		{http.MethodPost, "/mcp/oauth/" + strings.Repeat("a", 57), remoteRouteNone, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "http://h"+c.target, nil)
		r.RequestURI = c.target
		kind, id := remoteRoute(r)
		assert.Equal(t, c.want, kind, "%s %s", c.method, c.target)
		assert.Equal(t, c.id, id, "%s %s", c.method, c.target)
	}
	// A request-target that differs from its parsed path (dot segments,
	// double slashes, absolute form) never matches.
	for _, target := range []string{"//oauth/token", "/oauth/./token", "/x/../oauth/token", "http://h/oauth/token"} {
		r := httptest.NewRequest(http.MethodPost, "http://h/oauth/token", nil)
		r.RequestURI = target
		kind, _ := remoteRoute(r)
		assert.Equal(t, remoteRouteNone, kind, target)
	}
}

// TestRemoteChoke_SignInRoutesNeverReachLocal proves a remote request on a
// sign-in route is answered by the remote router (here without a runtime:
// 404) and never by the local chain, whatever its credential.
func TestRemoteChoke_SignInRoutesNeverReachLocal(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	for _, c := range []struct{ method, target string }{
		{http.MethodPost, "/oauth/register"},
		{http.MethodPost, "/oauth/token"},
		{http.MethodGet, "/oauth/authorize?client_id=a"},
		{http.MethodGet, "/oauth/wait?request=a"},
		{http.MethodPost, "/mcp/oauth/chatgpt"},
	} {
		for _, cred := range []string{"", "Bearer mcp_oat_x", "Bearer mcp_rat_x", "Bearer mcp_agt_x"} {
			r := localReq(c.method, c.target)
			r.Header.Set("CF-Ray", "1")
			if cred != "" {
				r.Header.Set("Authorization", cred)
			}
			rec := rig.serve(r)
			assert.NotEqual(t, http.StatusOK, rec.Code, "%s %s %q", c.method, c.target, cred)
			assert.Empty(t, rec.Header().Get("X-Local"))
		}
	}
	assert.Zero(t, rig.local.Load())
}

func TestRemoteMCPBodyAllowed(t *testing.T) {
	ok := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"retrieve_tools"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":0,"method":"server/discover","params":{}}`,
		`{"jsonrpc":"2.0","id":5,"result":{}}`,
		`{"jsonrpc":"2.0","id":5,"error":{"code":1,"message":"x"}}`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/cancelled"}]`,
		"  \n" + `{"jsonrpc":"2.0","id":1,"method":"ping"}`,
	}
	bad := []string{
		``, `[]`, `null`, `"ping"`, `{`, `{"jsonrpc":"2.0","id":1}`,
		`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"x"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"prompts/get"}`,
		`{"jsonrpc":"2.0","id":1,"method":"logging/setLevel"}`,
		`{"jsonrpc":"2.0","id":1,"method":"completion/complete"}`,
		`{"jsonrpc":"2.0","id":1,"method":"skills/list"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tasks/get"}`,
		`{"jsonrpc":"2.0","id":1,"method":"Tools/List"}`,
		`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen"}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","Method":"prompts/list"}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","method":"prompts/list"}`,
		`{"jsonrpc":"2.0","id":1,"method":1}`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"prompts/list"}]`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"},1]`,
	}
	for _, b := range ok {
		assert.True(t, remoteMCPBodyAllowed([]byte(b)), b)
	}
	for _, b := range bad {
		assert.False(t, remoteMCPBodyAllowed([]byte(b)), b)
	}
}

func TestRemoteToolSurface(t *testing.T) {
	allowed := []string{"retrieve_tools", "describe_tool", "call_tool_read", "call_tool_write",
		"call_tool_destructive", "read_cache", "retrieve_skills", "load_skill", "read_skill_file", "github__get_issue"}
	refused := []string{"upstream_servers", "quarantine_security", "code_execution", "profiles",
		"set_profile", "search_servers", "list_registries", "call_tool", "", "__x", "x__"}
	for _, n := range allowed {
		assert.True(t, remoteToolAllowed(n), n)
	}
	for _, n := range refused {
		assert.False(t, remoteToolAllowed(n), n)
	}

	var tools []mcp.Tool
	for _, n := range append(append([]string{}, allowed...), refused...) {
		tools = append(tools, mcp.Tool{Name: n})
	}
	p := &MCPProxyServer{}
	local := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent})
	assert.Len(t, p.filterRemoteToolSurface(local, tools), len(tools), "local callers are untouched")
	assert.Len(t, p.filterRemoteToolSurface(context.Background(), tools), len(tools))

	remote := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent, Remote: true})
	got := p.filterRemoteToolSurface(remote, tools)
	names := make([]string, 0, len(got))
	for _, tl := range got {
		names = append(names, tl.Name)
	}
	assert.ElementsMatch(t, allowed, names)
}

func TestRemotePageHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	remotePage(rec, http.StatusOK, remotePageData{Title: `<script>alert(1)</script>`, Paras: []string{"x"}}, 3)
	h := rec.Header()
	assert.Contains(t, h.Get("Content-Security-Policy"), "default-src 'none'")
	assert.Contains(t, h.Get("Content-Security-Policy"), "frame-ancestors 'none'")
	assert.Equal(t, "DENY", h.Get("X-Frame-Options"))
	assert.Equal(t, "no-referrer", h.Get("Referrer-Policy"))
	assert.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
	assert.Contains(t, h.Get("Cache-Control"), "no-store")
	assert.Equal(t, "3", h.Get("Refresh"))
	assert.NotContains(t, rec.Body.String(), "<script>")
	assert.Equal(t, "text/html; charset=utf-8", h.Get("Content-Type"))
}

// CodeQL follow-up: every value a remote page reflects (title, error text,
// client name, reported name, callback host, code) comes back escaped, in
// element and attribute-adjacent contexts alike.
func TestRemotePageEscapesEveryReflectedValue(t *testing.T) {
	payloads := []string{
		`<script>alert(1)</script>`,
		`"><img src=x onerror=alert(1)>`,
		`' onmouseover='alert(1)`,
		`</p><a href="javascript:alert(1)">x</a>`,
		`&lt;script&gt;`,
	}
	for _, p := range payloads {
		rec := httptest.NewRecorder()
		remotePage(rec, http.StatusOK, remotePageData{Title: p, Paras: []string{p}, Wait: &remoteWaitDetails{
			Name: p, ReportedName: p, RedirectHost: p, Code: p, Minutes: 5,
		}}, 0)
		body := rec.Body.String()
		assert.NotContains(t, body, p, "payload %q reflected unescaped", p)
		// Title, heading, paragraph, name, reported name, callback host and
		// code: seven places, each escaped.
		assert.Equal(t, 7, strings.Count(body, template.HTMLEscapeString(p)), "payload %q", p)
	}
}

// CodeQL follow-up: a remote MCP response is never served as a page.
func TestRemoteSIDWriterForcesNonHTMLContentType(t *testing.T) {
	for ct, want := range map[string]string{
		"":                          "text/plain; charset=utf-8",
		"text/html; charset=utf-8":  "text/plain; charset=utf-8",
		"application/json":          "application/json",
		"text/event-stream":         "text/event-stream",
		"text/plain; charset=utf-8": "text/plain; charset=utf-8",
	} {
		rec := httptest.NewRecorder()
		w := &remoteSIDWriter{ResponseWriter: rec, onHeader: func(http.Header, int) {}}
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(http.StatusOK)
		assert.Equal(t, want, rec.Header().Get("Content-Type"), "from %q", ct)
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	}
}

func TestRemoteStreamSlots(t *testing.T) {
	st := &remoteState{streams: map[string]int{}}
	for i := 0; i < remoteStreamsPerGrant; i++ {
		require.True(t, st.takeStream("g"))
	}
	assert.False(t, st.takeStream("g"), "per-grant cap")
	st.releaseStream("g")
	assert.True(t, st.takeStream("g"))
	for i := 0; i < remoteStreamsPerGrant; i++ {
		st.releaseStream("g")
	}
	assert.Zero(t, st.streamsTotal)
	assert.Empty(t, st.streams)
	n := 0
	for i := 0; st.takeStream("g" + strings.Repeat("x", i/remoteStreamsPerGrant)); i++ {
		n++
	}
	assert.Equal(t, remoteStreamsTotal, n, "total cap")
}

// Review round 1: a remote request may name only a session its own grant
// created; sessions are bounded per grant and in total.
func TestRemoteSessionBinding(t *testing.T) {
	st := &remoteState{streams: map[string]int{}}
	t0 := time.Unix(1000, 0)
	assert.Empty(t, st.bindSession("s1", "g1", t0))
	assert.True(t, st.sessionOwnedBy("s1", "g1"))
	assert.False(t, st.sessionOwnedBy("s1", "g2"), "another login's session")
	assert.False(t, st.sessionOwnedBy("local-session", "g1"), "a session no remote login created")
	var evicted []string
	for i := 0; i < remoteSessionsPerGrant; i++ {
		evicted = append(evicted, st.bindSession(fmt.Sprintf("s%d", i+2), "g1", t0.Add(time.Duration(i+1)*time.Second))...)
	}
	assert.Equal(t, []string{"s1"}, evicted, "the grant's oldest session ends")
	assert.False(t, st.sessionOwnedBy("s1", "g1"))
	st.unbindSession("s2")
	assert.False(t, st.sessionOwnedBy("s2", "g1"))
	for i := 0; i < remoteSessionsTotal+5; i++ {
		st.bindSession(fmt.Sprintf("x%d", i), fmt.Sprintf("grant-%d", i), t0.Add(time.Hour+time.Duration(i)*time.Second))
	}
	assert.LessOrEqual(t, len(st.sessions), remoteSessionsTotal)
}

// Review round 1: two logins of one remote client do not share cache reads.
func TestRemoteCachePrincipalIsPerGrant(t *testing.T) {
	p := &MCPProxyServer{}
	ctxFor := func(grant string) context.Context {
		return auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent,
			AgentName: auth.RemoteClientTokenName("chatgpt"), GrantID: grant, Remote: true})
	}
	a := p.cacheAuthorizationWith(ctxFor("g1"), "", nil, nil)
	b := p.cacheAuthorizationWith(ctxFor("g2"), "", nil, nil)
	assert.NotEqual(t, a.Principal, b.Principal)
	assert.Contains(t, a.Principal, "remote:chatgpt")
}

// Review round 2: an evicted remote session is ended in the transport too,
// not only in the MCP server's table.
func TestEndRemoteSessionEndsTransportState(t *testing.T) {
	hooks := &mcpserver.Hooks{}
	var ended []string
	hooks.AddOnUnregisterSession(func(_ context.Context, cs mcpserver.ClientSession) { ended = append(ended, cs.SessionID()) })
	ms := mcpserver.NewMCPServer("t", "1", mcpserver.WithHooks(hooks))
	st := mcpserver.NewStreamableHTTPServer(ms)
	s := &Server{remoteMCPServer: ms, remoteStreamable: st}
	post := func(sid, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set(mcpserver.HeaderKeySessionID, sid)
			req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
		}
		rec := httptest.NewRecorder()
		st.ServeHTTP(rec, req)
		return rec
	}
	initRec := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`)
	sid := initRec.Header().Get(mcpserver.HeaderKeySessionID)
	require.NotEmpty(t, sid)
	require.Equal(t, http.StatusOK, post(sid, `{"jsonrpc":"2.0","id":2,"method":"ping"}`).Code)
	s.endRemoteSession(sid)
	require.Equal(t, []string{sid}, ended, "the transport's DELETE path ran")
}

// A desktop client's waiting page says so and names the loopback address the
// browser returns to; other clients' pages do not carry that note.
func TestRemoteWaitPageNamesDesktopClients(t *testing.T) {
	render := func(native bool) string {
		rec := httptest.NewRecorder()
		remotePage(rec, http.StatusOK, remotePageData{Title: "Waiting for approval", Wait: &remoteWaitDetails{
			Name: "Codex", RedirectHost: "127.0.0.1:61234", Code: "ABCD-EFGH", Minutes: 5, Native: native,
		}}, 0)
		return rec.Body.String()
	}
	page := render(true)
	assert.Contains(t, page, "a desktop app")
	assert.Contains(t, page, "127.0.0.1:61234")
	assert.Contains(t, page, "loopback address")
	assert.NotContains(t, render(false), "desktop app")
}

// ChatGPT (2026-12-06 tunnel log) opens a new session and a long-lived GET
// stream per conversation and never closes the old ones. Listening streams
// have their own slots, apart from requests, and a sign-in's new stream ends
// its own oldest one, so idle streams can never starve tools/call.
func TestRemoteListenSlots(t *testing.T) {
	st := &remoteState{streams: map[string]int{}}
	var ended []int
	var held []*remoteListen
	for i := 0; i < remoteListensPerGrant+3; i++ {
		i := i
		l, ok, evicted := st.takeListen("g", func() { ended = append(ended, i) })
		require.True(t, ok, "a sign-in can always open a new stream")
		for _, c := range evicted {
			c()
		}
		held = append(held, l)
	}
	assert.Equal(t, []int{0, 1, 2}, ended, "the sign-in's oldest streams end, in order")
	assert.Equal(t, remoteListensPerGrant, st.listensTotal)
	assert.Equal(t, 3, st.listensClosingTotal, "an evicted stream counts as closing until its handler returns")
	for i := 0; i < remoteStreamsPerGrant; i++ {
		require.True(t, st.takeStream("g"), "requests are not crowded out by streams")
	}
	assert.False(t, st.takeStream("g"), "a flood of concurrent requests is still refused")
	for _, l := range held[:3] {
		st.releaseListen("g", l)
	}
	assert.Equal(t, remoteListensPerGrant, st.listensTotal)
	for _, l := range held[3:] {
		st.releaseListen("g", l)
	}
	assert.Zero(t, st.listensTotal)
	assert.Empty(t, st.listens)
	assert.Empty(t, st.listensClosing)

	// Review round 2: evicted handlers that never return (a client that
	// stopped reading) bound the sign-in at twice the per-grant cap.
	st3 := &remoteState{streams: map[string]int{}}
	opened := 0
	for i := 0; i < 4*remoteListensPerGrant; i++ {
		_, ok, _ := st3.takeListen("g", func() {})
		if !ok {
			break
		}
		opened++
	}
	assert.Equal(t, 2*remoteListensPerGrant, opened, "live + closing never exceed twice the cap")

	// Another sign-in's streams are never ended to make room; past the total
	// a new stream is refused.
	st2 := &remoteState{streams: map[string]int{}}
	n := 0
	for i := 0; ; i++ {
		_, ok, evicted := st2.takeListen(fmt.Sprintf("grant-%d", i), func() {})
		require.Empty(t, evicted)
		if !ok {
			break
		}
		n++
	}
	assert.Equal(t, remoteListensTotal, n, "total cap")

	// Review (limits PR) round 1: with every slot taken, a sign-in that holds
	// streams replaces its own oldest one; a sign-in with none is refused.
	st4 := &remoteState{streams: map[string]int{}}
	full := remoteListensTotal / remoteListensPerGrant
	for g := 0; g < full; g++ {
		for i := 0; i < remoteListensPerGrant; i++ {
			_, ok, _ := st4.takeListen(fmt.Sprintf("g%d", g), func() {})
			require.True(t, ok)
		}
	}
	require.Equal(t, remoteListensTotal, st4.listensTotal)
	_, ok, evicted := st4.takeListen("g0", func() {})
	assert.True(t, ok, "a sign-in at the full pool replaces its own oldest stream")
	assert.Len(t, evicted, 1)
	assert.Equal(t, remoteListensTotal, st4.listensTotal)
	_, ok, evicted = st4.takeListen("newcomer", func() {})
	assert.False(t, ok, "a sign-in with no stream gets no slot from another")
	assert.Empty(t, evicted)
	// Closing streams are bounded in total as well.
	for i := 0; i < 4*remoteListensTotal; i++ {
		if _, ok, _ := st4.takeListen(fmt.Sprintf("g%d", i%full), func() {}); !ok {
			break
		}
	}
	assert.LessOrEqual(t, st4.listensClosingTotal, remoteListensTotal)
	assert.LessOrEqual(t, st4.listensTotal, remoteListensTotal)
}

// ChatGPT (2026-12-06 tunnel log) runs 10 tool calls at once, each in a full
// new session: server/discover, initialize (often twice), initialized, a GET
// stream, tools/call. One sign-in must carry that wave with no 429, and a
// flood beyond it must still be refused.
func TestRemoteLimitsCarryParallelSessions(t *testing.T) {
	const parallel, perCall = 10, 6
	st := &remoteState{streams: map[string]int{}, grantLimiter: mcplogin.NewLimiter(nil)}
	for i := 0; i < parallel*perCall; i++ {
		ok, _ := st.grantLimiter.Allow(mcplogin.EndpointRemoteMCP, "grant:g")
		require.True(t, ok, "request %d of the wave", i)
	}
	// Every call of the wave, plus its handshake requests, in flight at once.
	for i := 0; i < parallel+parallel/2; i++ {
		require.True(t, st.takeStream("g"), "concurrent request %d", i)
	}
	for i := 0; i < parallel; i++ {
		_, ok, evicted := st.takeListen("g", func() {})
		require.True(t, ok, "stream %d", i)
		require.Empty(t, evicted, "no stream of the wave is ended")
	}
	for i := 0; i < parallel; i++ {
		assert.Empty(t, st.bindSession(fmt.Sprintf("s%d", i), "g", time.Unix(int64(i), 0)), "no session of the wave is ended")
	}
	// A flood is still refused.
	for st.takeStream("g") {
	}
	assert.Equal(t, remoteStreamsPerGrant, st.streams["g"])
	refused := false
	for i := 0; i < 1000 && !refused; i++ {
		ok, _ := st.grantLimiter.Allow(mcplogin.EndpointRemoteMCP, "grant:g")
		refused = !ok
	}
	assert.True(t, refused, "a request flood is refused")
}

// A rate-limited MCP request is refused the MCP way: JSON-RPC error with
// Retry-After, not the OAuth error body.
func TestRemoteMCPRateRefusalIsJSONRPC(t *testing.T) {
	s := &Server{}
	st := s.remoteRuntimeState()
	for {
		if ok, _ := st.grantLimiter.Allow(mcplogin.EndpointRemoteMCP, "grant:g"); !ok {
			break
		}
	}
	rec := httptest.NewRecorder()
	assert.False(t, s.remoteMCPAllow(rec, "g"))
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "2.0", out["jsonrpc"])
	errObj, _ := out["error"].(map[string]any)
	require.NotNil(t, errObj, "%v", out)
	assert.EqualValues(t, -32002, errObj["code"])
}
