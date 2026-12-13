package server

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2247: every refused remote request and failed remote sign-in leaves
// one structured, bounded log line, written where the refusal is counted.

// fakeClock is a settable clock for the refusal log.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// observeRefusals swaps the rig's refusal log for one writing to an observer,
// with a settable clock and a captured flush timer.
func observeRefusals(m *remoteMode) (*observer.ObservedLogs, *fakeClock, *func()) {
	core, logs := observer.New(zapcore.DebugLevel)
	clk := &fakeClock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	var flush func()
	m.refusals = newRemoteRefusalLog(zap.New(core), clk.now)
	m.refusals.afterFunc = func(_ time.Duration, f func()) func() bool {
		flush = f
		return func() bool { return true }
	}
	return logs, clk, &flush
}

func refusalLines(logs *observer.ObservedLogs) []observer.LoggedEntry {
	return logs.FilterMessage(remoteRefusalMessage).AllUntimed()
}

func fieldString(e observer.LoggedEntry, key string) string {
	v, ok := e.ContextMap()[key]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

func fieldInt(e observer.LoggedEntry, key string) int64 {
	switch v := e.ContextMap()[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	}
	return -1
}

func remoteOnWithIPHeader() *config.Config {
	c := remoteOnConfig()
	c.RemoteOAuth.ClientIPHeader = "CF-Connecting-IP"
	return c
}

// Every choke-point refusal reason: the counter and the log line move
// together, and the line carries what an operator or a ban tool needs.
func TestRemoteRefusalLog_EveryChokeReasonCountsAndLogs(t *testing.T) {
	skipUnlessRemoteServes(t)
	type tc struct {
		name, reason, signal string
		status               int
		method, wantPath     string
		wantIP               string
		setup                func(rig *remoteTestRig) *http.Request
	}
	remoteReq := func(method, target string) *http.Request {
		r := localReq(method, target)
		r.Header.Set("CF-Connecting-IP", "203.0.113.7")
		return r
	}
	cases := []tc{
		{name: "outside the allow-list", reason: "not_allowed", signal: "header", status: 404, method: "GET", wantPath: "/.env", wantIP: "203.0.113.7",
			setup: func(*remoteTestRig) *http.Request { return remoteReq(http.MethodGet, "/.env") }},
		{name: "public host, no header", reason: "not_allowed", signal: "authority", status: 404, method: "GET", wantPath: "/api/v1/status", wantIP: "unknown",
			setup: func(*remoteTestRig) *http.Request {
				r := localReq(http.MethodGet, "/api/v1/status")
				r.Host = "mcp.example.com"
				return r
			}},
		{name: "body on a GET route", reason: "body", signal: "header", status: 413, method: "GET", wantPath: "/.well-known/oauth-authorization-server", wantIP: "203.0.113.7",
			setup: func(*remoteTestRig) *http.Request {
				r := remoteReq(http.MethodGet, "/.well-known/oauth-authorization-server")
				r.ContentLength = 3
				r.Body = http.NoBody
				return r
			}},
		{name: "in-flight cap", reason: "busy", signal: "header", status: 429, method: "GET", wantPath: "/.well-known/oauth-authorization-server", wantIP: "203.0.113.7",
			setup: func(rig *remoteTestRig) *http.Request {
				rig.s.remote.inflight.Store(remoteMaxInFlight)
				return remoteReq(http.MethodGet, "/.well-known/oauth-authorization-server")
			}},
		{name: "remote credential on a local request", reason: "remote_credential", signal: "local", status: 401, method: "GET", wantPath: "/api/v1/status", wantIP: "unknown",
			setup: func(*remoteTestRig) *http.Request {
				r := localReq(http.MethodGet, "/api/v1/status")
				r.Header.Set("Authorization", "Bearer mcp_rat_secretvalue")
				return r
			}},
		{name: "remote mode off after use", reason: "mode_off", signal: "header", status: 404, method: "GET", wantPath: "/.well-known/oauth-authorization-server", wantIP: "unknown",
			setup: func(rig *remoteTestRig) *http.Request {
				rig.serve(localReq(http.MethodGet, "/api/v1/status")) // marker written
				rig.cfg.Store(config.DefaultConfig())                 // then off: no header configured any more
				return remoteReq(http.MethodGet, "/.well-known/oauth-authorization-server")
			}},
		{name: "marker unwritable", reason: "marker_unwritable", signal: "header", status: 404, method: "GET", wantPath: "/x", wantIP: "203.0.113.7",
			setup: func(rig *remoteTestRig) *http.Request {
				rig.store.writeErr = errors.New("disk full")
				return remoteReq(http.MethodGet, "/x")
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newRemoteTestRig(t, remoteOnWithIPHeader())
			logs, _, _ := observeRefusals(rig.s.remote)
			r := c.setup(rig)
			before := rig.s.remote.counters.snapshot(24 * time.Hour).Refused[c.reason+"/"+c.signal]
			rec := rig.serve(r)
			require.Equal(t, c.status, rec.Code)
			after := rig.s.remote.counters.snapshot(24 * time.Hour).Refused[c.reason+"/"+c.signal]
			lines := refusalLines(logs)
			require.Len(t, lines, 1, "one line per refusal")
			assert.Equal(t, 1, after-before, "the counter moves with the line")
			e := lines[0]
			assert.Equal(t, zapcore.WarnLevel, e.Level)
			assert.Equal(t, c.reason, fieldString(e, "reason"))
			assert.Equal(t, c.signal, fieldString(e, "signal"))
			assert.EqualValues(t, c.status, fieldInt(e, "status"))
			assert.Equal(t, c.method, fieldString(e, "method"))
			assert.Equal(t, c.wantPath, fieldString(e, "path"))
			assert.Equal(t, c.wantIP, fieldString(e, "client_ip"))
			assert.Equal(t, "127.0.0.1", fieldString(e, "peer"))
			assert.NotContains(t, logText(lines), "secretvalue")
		})
	}
}

func logText(lines []observer.LoggedEntry) string {
	var b strings.Builder
	for _, e := range lines {
		b.WriteString(e.Message)
		for k, v := range e.ContextMap() {
			b.WriteString(" " + k + "=")
			if s, ok := v.(string); ok {
				b.WriteString(s)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// The client IP comes only from the configured header, as one parseable
// address; anything else is "unknown". The peer is always the TCP peer.
func TestRemoteRefusalLog_ClientIPResolution(t *testing.T) {
	skipUnlessRemoteServes(t)
	cases := []struct {
		name   string
		header string
		values []string
		want   string
	}{
		{"configured header", "CF-Connecting-IP", []string{"203.0.113.9"}, "203.0.113.9"},
		{"ipv6 normalised", "CF-Connecting-IP", []string{"2001:DB8::1"}, "2001:db8::1"},
		{"header absent", "", nil, "unknown"},
		{"not an address", "CF-Connecting-IP", []string{"evil\nfake line"}, "unknown"},
		{"repeated header", "CF-Connecting-IP", []string{"203.0.113.1", "203.0.113.2"}, "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newRemoteTestRig(t, remoteOnWithIPHeader())
			logs, _, _ := observeRefusals(rig.s.remote)
			r := localReq(http.MethodGet, "/wp-login.php")
			r.Host = "mcp.example.com"
			r.RemoteAddr = "[::ffff:127.0.0.1]:51000"
			for _, v := range c.values {
				r.Header.Add(c.header, v)
			}
			rig.serve(r)
			lines := refusalLines(logs)
			require.Len(t, lines, 1)
			assert.Equal(t, c.want, fieldString(lines[0], "client_ip"))
			assert.Equal(t, "127.0.0.1", fieldString(lines[0], "peer"))
		})
	}
}

// The path is the raw target without its query, bounded, and every byte that
// could break a line or a log parser is escaped.
func TestRemoteRefusalLog_PathIsBoundedAndSafe(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnWithIPHeader())
	logs, _, _ := observeRefusals(rig.s.remote)

	send := func(target string) observer.LoggedEntry {
		t.Helper()
		logs.TakeAll()
		r := localReq(http.MethodGet, "/x")
		r.Header.Set("CF-Connecting-IP", "198.51.100.4")
		r.RequestURI = target
		rig.serve(r)
		lines := refusalLines(logs)
		require.Len(t, lines, 1)
		return lines[0]
	}

	e := send("/a\r\nWARN fake line\x1b[31m\"\\\x00é?code=topsecret&token=mcp_rat_zz")
	p := fieldString(e, "path")
	for _, bad := range []string{"\r", "\n", "\x1b", "\x00", "\"", "\\", "?", "topsecret", "mcp_rat_zz", "é"} {
		assert.NotContains(t, p, bad)
	}
	assert.True(t, strings.HasPrefix(p, "/a%0D%0AWARN%20fake%20line%1B"), p)

	e = send("/" + strings.Repeat("A", 5000))
	p = fieldString(e, "path")
	assert.LessOrEqual(t, len(p), remoteRefusalMaxPath)
	assert.Equal(t, true, e.ContextMap()["path_truncated"])

	// Truncation never splits an escape.
	e = send("/" + strings.Repeat("\n", 400))
	p = fieldString(e, "path")
	assert.LessOrEqual(t, len(p), remoteRefusalMaxPath)
	assert.True(t, strings.HasSuffix(p, "%0A"), p)

	// A method is bounded and escaped too.
	logs.TakeAll()
	r := localReq(http.MethodGet, "/x")
	r.Method = "X\x7fLONGMETHODNAMETHATGOESON"
	r.Header.Set("CF-Connecting-IP", "198.51.100.4")
	rig.serve(r)
	lines := refusalLines(logs)
	require.Len(t, lines, 1)
	m := fieldString(lines[0], "method")
	assert.LessOrEqual(t, len(m), remoteRefusalMaxMethod)
	assert.NotContains(t, m, "\x7f")
}

// Per client IP and reason: the first remoteRefusalBurst lines of a minute are
// written at once, the rest collapse into one "suppressed" line when the
// minute ends, written by the next refusal or by the flush timer.
func TestRemoteRefusalLog_CollapsePerIPAndReason(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnWithIPHeader())
	logs, clk, flush := observeRefusals(rig.s.remote)
	probe := func(ip, target string) {
		r := localReq(http.MethodGet, target)
		r.Header.Set("CF-Connecting-IP", ip)
		rig.serve(r)
	}
	for range 20 {
		probe("203.0.113.1", "/.env")
	}
	for range 3 {
		probe("203.0.113.2", "/.env")
	}
	assert.Len(t, refusalLines(logs), remoteRefusalBurst+3, "first hits per IP are written at once")
	assert.Equal(t, 23, rig.s.remote.counters.snapshot(time.Hour).Refused["not_allowed/header"], "every refusal is still counted")
	assert.Empty(t, logs.FilterMessage(remoteRefusalSuppressedMessage).AllUntimed())
	require.NotNil(t, *flush, "a flush is armed once lines are suppressed")

	// The timer fires after the minute: one summary for the suppressed IP.
	clk.advance(61 * time.Second)
	(*flush)()
	sums := logs.FilterMessage(remoteRefusalSuppressedMessage).AllUntimed()
	require.Len(t, sums, 1)
	assert.Equal(t, "203.0.113.1", fieldString(sums[0], "client_ip"))
	assert.Equal(t, "not_allowed", fieldString(sums[0], "reason"))
	assert.EqualValues(t, 20-remoteRefusalBurst, fieldInt(sums[0], "suppressed"))

	// A new minute: the IP gets its first lines again.
	logs.TakeAll()
	probe("203.0.113.1", "/.env")
	assert.Len(t, refusalLines(logs), 1)

	// Without a timer, the next refusal after the minute writes the summary.
	for range 10 {
		probe("203.0.113.1", "/.env")
	}
	logs.TakeAll()
	clk.advance(61 * time.Second)
	probe("203.0.113.1", "/.env")
	sums = logs.FilterMessage(remoteRefusalSuppressedMessage).AllUntimed()
	require.Len(t, sums, 1)
	assert.EqualValues(t, 11-remoteRefusalBurst, fieldInt(sums[0], "suppressed"))
	assert.Len(t, refusalLines(logs), 1)

	// Another reason from the same IP is its own key.
	logs.TakeAll()
	r := localReq(http.MethodGet, "/api/v1/status")
	r.Header.Set("Authorization", "Bearer mcp_rat_x")
	rig.serve(r)
	assert.Len(t, refusalLines(logs), 1)
}

// The whole log is bounded: a global line budget per minute and a bound on
// the tracked keys, with one overflow line for what neither could hold.
func TestRemoteRefusalLog_GlobalBudgetAndKeyCap(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	clk := &fakeClock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	l := newRemoteRefusalLog(zap.New(core), clk.now)
	var flush func()
	l.afterFunc = func(_ time.Duration, f func()) func() bool { flush = f; return func() bool { return true } }
	l.globalBudget = 10
	l.maxKeys = 4
	ev := func(ip string) remoteRefusalEvent {
		return remoteRefusalEvent{reason: "not_allowed", signal: "header", status: 404, method: "GET", path: "/x", clientIP: ip, peer: "127.0.0.1"}
	}
	// 4 keys × 5 = 20 wanted lines, budget 10; a 5th and 6th key are over the cap.
	for i := range 6 {
		for range 5 {
			l.log(ev("203.0.113." + string(rune('1'+i))))
		}
	}
	assert.Len(t, refusalLines(logs), 10, "the global budget holds")
	clk.advance(61 * time.Second)
	require.NotNil(t, flush)
	flush()
	over := logs.FilterMessage(remoteRefusalOverflowMessage).AllUntimed()
	require.Len(t, over, 1)
	sums := logs.FilterMessage(remoteRefusalSuppressedMessage).AllUntimed()
	var suppressed int64
	for _, s := range sums {
		suppressed += fieldInt(s, "suppressed")
	}
	suppressed += fieldInt(over[0], "suppressed")
	assert.EqualValues(t, 30-10, suppressed, "every event is either written or accounted for")
	assert.LessOrEqual(t, len(sums)+len(over), 10+1, "summaries share the budget; one overflow line")
	assert.Empty(t, l.keys, "expired keys are dropped")
}

// One site: the refusal counter is incremented only by the refusal recorder,
// which also writes the log line, so the two cannot drift.
func TestRemoteRefusalLog_CounterIncrementedOnlyByRecorder(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var sites []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		file, err := parser.ParseFile(fset, f, src, 0)
		require.NoError(t, err)
		for _, d := range file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "refuse" {
					return true
				}
				if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "counters" {
					sites = append(sites, f+":"+fd.Name.Name)
				}
				return true
			})
		}
	}
	assert.Equal(t, []string{"remote_refusal_log.go:recordRefusal"}, sites)
}

// An absolute-form target is logged without its userinfo (review round 1).
func TestRemoteRefusalLog_AbsoluteFormDropsUserinfo(t *testing.T) {
	cases := map[string]string{
		"http://user:hunter2@evil.example/x?q=1": "http://evil.example/x",
		"http://evil.example":                    "http://evil.example",
		"evil.example:443":                       "evil.example:443",
		"*":                                      "*",
		"http://%zz@x/":                          "-",
	}
	for target, want := range cases {
		r, _ := http.NewRequest(http.MethodGet, "http://localhost/", nil)
		r.RequestURI = target
		assert.Equal(t, want, requestPathForLog(r), target)
	}
}

// A suppressed line for a request without a client IP names the peer as
// the peer, never as client_ip (a ban tool must not ban the connector), and
// shutdown reports what is still held back (review round 1).
func TestRemoteRefusalLog_PeerSummaryAndCloseFlush(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	clk := &fakeClock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	l := newRemoteRefusalLog(zap.New(core), clk.now)
	l.afterFunc = func(time.Duration, func()) func() bool { return func() bool { return true } }
	for range 8 {
		l.log(remoteRefusalEvent{reason: "not_allowed", signal: "authority", status: 404, method: "GET", path: "/", clientIP: "unknown", peer: "127.0.0.1"})
	}
	for range 7 {
		l.log(remoteRefusalEvent{reason: "not_allowed", signal: "header", status: 404, method: "GET", path: "/", clientIP: "203.0.113.8", peer: "127.0.0.1"})
	}
	l.maxKeys = 2
	l.log(remoteRefusalEvent{reason: "body", signal: "header", status: 413, method: "GET", path: "/", clientIP: "203.0.113.9", peer: "127.0.0.1"})
	require.Len(t, refusalLines(logs), 10)
	budget := l.globalBudget
	l.flushAll() // before any window ended
	sums := logs.FilterMessage(remoteRefusalSuppressedMessage).AllUntimed()
	require.Len(t, sums, 2)
	byIP := map[string]observer.LoggedEntry{}
	for _, s := range sums {
		byIP[fieldString(s, "client_ip")] = s
	}
	assert.Equal(t, "127.0.0.1", fieldString(byIP["unknown"], "peer"))
	assert.EqualValues(t, 3, fieldInt(byIP["unknown"], "suppressed"))
	assert.EqualValues(t, 2, fieldInt(byIP["203.0.113.8"], "suppressed"))
	over := logs.FilterMessage(remoteRefusalOverflowMessage).AllUntimed()
	require.Len(t, over, 1)
	assert.EqualValues(t, 1, fieldInt(over[0], "suppressed"))
	// flushAll does not lift the budget for what follows (a restarted listener).
	assert.Equal(t, budget, l.globalBudget)
	logs.TakeAll()
	clk.advance(remoteRefusalWindow) // a new budget window, not one flushAll opened
	l.globalBudget, l.maxKeys = 3, 100
	for i := range 6 {
		l.log(remoteRefusalEvent{reason: "x", clientIP: fmt.Sprintf("203.0.113.%d", 20+i)})
	}
	assert.Len(t, refusalLines(logs), 3)
	// flushAll keeps the running window: nothing more this minute.
	l.flushAll()
	l.log(remoteRefusalEvent{reason: "x", clientIP: "203.0.113.99"})
	assert.Len(t, refusalLines(logs), 3)
}
