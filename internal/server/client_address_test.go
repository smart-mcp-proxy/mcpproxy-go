package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func addrReq(peer string, hdr map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", http.NoBody)
	r.Host = "localhost:8080"
	r.RemoteAddr = peer
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r
}

func asSocket(r *http.Request) *http.Request {
	r.RemoteAddr = "@"
	return r.WithContext(TagConnectionContext(r.Context(), ConnectionSourceTray))
}

func asRemote(r *http.Request, sig remoteingress.Signal) *http.Request {
	return r.WithContext(remoteingress.WithResult(r.Context(), remoteingress.Result{Remote: true, Signal: sig}))
}

// Spec 145 FR-050..FR-052.
func TestResolveClientAddress(t *testing.T) {
	const loop = "127.0.0.1:51000"
	remoteCfg := func(header string) *config.Config {
		c := remoteOnConfig()
		c.RemoteOAuth.ClientIPHeader = header
		return c
	}
	trust := func(entries ...string) *config.Config { return &config.Config{TrustedProxies: entries} }
	local := clientaddr.Info{Kind: clientaddr.KindLocal}
	proxy := clientaddr.Info{Kind: clientaddr.KindProxy}
	unknownRemote := clientaddr.Info{Kind: clientaddr.KindForwarded}
	network := func(a string) clientaddr.Info { return clientaddr.Info{Kind: clientaddr.KindNetwork, Address: a} }
	fwd := func(a, h string) clientaddr.Info {
		return clientaddr.Info{Kind: clientaddr.KindForwarded, Address: a, Header: h}
	}

	for _, tc := range []struct {
		name string
		req  *http.Request
		cfg  *config.Config
		want clientaddr.Info
	}{
		{"loopback peer", addrReq(loop, nil), nil, local},
		{"ipv6 loopback peer", addrReq("[::1]:51000", nil), nil, local},
		{"mapped loopback peer", addrReq("[::ffff:127.0.0.1]:51000", nil), nil, local},
		{"unix socket", asSocket(addrReq("", nil)), nil, local},

		// Remote mode off: a loopback process can write any header it likes.
		{"forged CF header from loopback", addrReq(loop, map[string]string{"CF-Connecting-IP": "203.0.113.7"}), nil, proxy},
		{"forged XFF from loopback", addrReq(loop, map[string]string{"X-Forwarded-For": "203.0.113.7"}), nil, proxy},
		{"forged CF header over the socket", asSocket(addrReq("", map[string]string{"CF-Connecting-IP": "203.0.113.7"})), nil, proxy},
		{"client_ip_header set but remote mode off", addrReq(loop, map[string]string{"CF-Connecting-IP": "203.0.113.7"}),
			&config.Config{RemoteOAuth: &config.RemoteOAuthConfig{ClientIPHeader: "CF-Connecting-IP"}}, proxy},
		{"loopback CF value never reads as local", addrReq(loop, map[string]string{"CF-Connecting-IP": "127.0.0.1"}), nil, proxy},

		{"lan peer", addrReq("192.168.1.20:4000", nil), nil, network("192.168.1.20")},
		{"lan peer forging headers", addrReq("192.168.1.20:4000", map[string]string{"X-Forwarded-For": "8.8.8.8", "CF-Connecting-IP": "8.8.8.8"}), nil, network("192.168.1.20")},
		{"lan peer claiming loopback", addrReq("192.168.1.20:4000", map[string]string{"X-Forwarded-For": "127.0.0.1"}), nil, network("192.168.1.20")},
		{"ipv6 peer", addrReq("[2001:DB8:0:0::1]:4000", nil), nil, network("2001:db8::1")},
		{"ipv6 zone dropped", addrReq("[fe80::1%en0]:4000", nil), nil, network("fe80::1")},
		{"mapped lan peer", addrReq("[::ffff:192.168.1.20]:4000", nil), nil, network("192.168.1.20")},

		// trusted_proxies: the hop the trusted proxy added, not the first.
		{"trusted loopback proxy", addrReq(loop, map[string]string{"X-Forwarded-For": "1.1.1.1, 203.0.113.7"}), trust("127.0.0.1"), fwd("203.0.113.7", "X-Forwarded-For")},
		{"trusted chain", addrReq("10.0.0.2:1", map[string]string{"X-Forwarded-For": "6.6.6.6, 203.0.113.7, 10.0.0.9"}), trust("10.0.0.0/8"), fwd("203.0.113.7", "X-Forwarded-For")},
		{"trusted X-Real-IP", addrReq("10.0.0.2:1", map[string]string{"X-Real-IP": "2001:DB8::0:7"}), trust("10.0.0.2"), fwd("2001:db8::7", "X-Real-IP")},
		{"trusted proxy that says nothing", addrReq("10.0.0.2:1", nil), trust("10.0.0.2"), network("10.0.0.2")},
		{"trusted loopback, garbage header", addrReq(loop, map[string]string{"X-Forwarded-For": "<script>"}), trust("127.0.0.1"), proxy},
		{"trusted loopback without headers", addrReq(loop, nil), trust("127.0.0.1"), local},
		{"trusted report of a loopback address is still a report", addrReq("10.0.0.2:1", map[string]string{"X-Forwarded-For": "127.0.0.1"}), trust("10.0.0.2"), fwd("127.0.0.1", "X-Forwarded-For")},

		// Classified remote by the choke point.
		{"remote, configured header", asRemote(addrReq(loop, map[string]string{"CF-Connecting-IP": "203.0.113.7", "X-Forwarded-For": "9.9.9.9"}), remoteingress.SignalHeader), remoteCfg("cf-connecting-ip"), fwd("203.0.113.7", "CF-Connecting-IP")},
		{"remote, XFF configured: last hop", asRemote(addrReq(loop, map[string]string{"X-Forwarded-For": "1.1.1.1, 203.0.113.7"}), remoteingress.SignalHeader), remoteCfg("X-Forwarded-For"), fwd("203.0.113.7", "X-Forwarded-For")},
		{"remote, no header configured: CF-Connecting-IP", asRemote(addrReq(loop, map[string]string{"CF-Connecting-IP": "2001:DB8::7"}), remoteingress.SignalHeader), remoteCfg(""), fwd("2001:db8::7", "CF-Connecting-IP")},
		{"remote, configured header absent: no fallback", asRemote(addrReq(loop, map[string]string{"CF-Connecting-IP": "203.0.113.7"}), remoteingress.SignalHeader), remoteCfg("X-Visitor"), unknownRemote},
		{"remote, XFF alone is not guessed", asRemote(addrReq(loop, map[string]string{"X-Forwarded-For": "203.0.113.7"}), remoteingress.SignalHeader), remoteCfg(""), unknownRemote},
		{"remote, garbage value", asRemote(addrReq(loop, map[string]string{"CF-Connecting-IP": "x\"><b>"}), remoteingress.SignalHeader), remoteCfg(""), unknownRemote},
		{"remote LAN peer, unusable custom header", asRemote(addrReq("192.168.1.20:5000", map[string]string{"X-My-Client": "junk"}), remoteingress.SignalPeer), remoteCfg("X-My-Client"), fwd("", "")},
		{"remote claiming loopback", asRemote(addrReq(loop, map[string]string{"CF-Connecting-IP": "127.0.0.1"}), remoteingress.SignalHeader), remoteCfg(""), fwd("127.0.0.1", "CF-Connecting-IP")},
		{"remote by public Host only", asRemote(addrReq(loop, nil), remoteingress.SignalAuthority), remoteCfg(""), unknownRemote},
		{"remote lan peer without headers", asRemote(addrReq("192.168.1.20:4000", nil), remoteingress.SignalPeer), remoteCfg(""), network("192.168.1.20")},
		{"remote pod peer with a header that names nobody", asRemote(addrReq("10.0.0.2:1", map[string]string{"CF-Ray": "abc"}), remoteingress.SignalPeer), remoteCfg(""), unknownRemote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveClientAddress(tc.req, tc.cfg))
		})
	}

	t.Run("a repeated header is not an address", func(t *testing.T) {
		r := asRemote(addrReq(loop, nil), remoteingress.SignalHeader)
		r.Header.Add("CF-Connecting-IP", "203.0.113.7")
		r.Header.Add("CF-Connecting-IP", "203.0.113.8")
		assert.Equal(t, unknownRemote, resolveClientAddress(r, remoteCfg("")))
	})
}

// The display-only fallback must not move the rate-limit bucket or the
// refusal log off "unknown" (FR-031 unchanged).
func TestClientAddressFallbackLeavesRateLimitAddress(t *testing.T) {
	r := asRemote(addrReq("127.0.0.1:1", map[string]string{"CF-Connecting-IP": "203.0.113.7"}), remoteingress.SignalHeader)
	assert.Equal(t, "unknown", remoteClientAddr(r, remoteOnConfig()))
}

func TestSessionClientAddress_PersistedAndUpdatedOnChange(t *testing.T) {
	store, mgr := newPersistStore(t)
	first := &clientaddr.Info{Kind: clientaddr.KindForwarded, Address: "203.0.113.7", Header: "CF-Connecting-IP"}
	store.SetSession("s1", "openai-mcp", "1.0", false, false, nil)
	store.UpdateSessionAddress("s1", first)
	store.EnsurePersisted("s1", nil)
	rec, err := mgr.GetSessionByID("s1")
	require.NoError(t, err)
	require.Equal(t, first, rec.From)

	second := &clientaddr.Info{Kind: clientaddr.KindLocal}
	store.UpdateSessionAddress("s1", second)
	rec, err = mgr.GetSessionByID("s1")
	require.NoError(t, err)
	require.Equal(t, second, rec.From)

	// Unchanged and unknown values write nothing.
	require.NoError(t, mgr.SetSessionAddress("s1", first))
	store.UpdateSessionAddress("s1", &clientaddr.Info{Kind: clientaddr.KindLocal})
	store.UpdateSessionAddress("s1", nil)
	rec, err = mgr.GetSessionByID("s1")
	require.NoError(t, err)
	require.Equal(t, first, rec.From)

	// An address the retention pass removed comes back once the idle session
	// is used again from the same place.
	require.NoError(t, mgr.SetSessionAddress("s1", nil))
	store.mu.Lock()
	store.sessions["s1"].fromWrittenAt = time.Now().Add(-2 * sessionAddressRefresh)
	store.mu.Unlock()
	store.UpdateSessionAddress("s1", second)
	rec, err = mgr.GetSessionByID("s1")
	require.NoError(t, err)
	require.Equal(t, second, rec.From)
}

// Real requests against the daemon: the address reaches the session row and the
// client's last-seen record, a forged header from a loopback process does not,
// and the MCP profiles tool's client list leaves it out.
func TestClientAddress_RecordedFromRealRequests(t *testing.T) {
	env := NewTestEnvironmentWithOptions(t, TestEnvironmentOptions{
		Mutate: func(cfg *config.Config, _ string) { cfg.TrustedProxies = nil },
	})
	t.Cleanup(env.Cleanup)
	rt := env.proxyServer.runtime

	connectAs := func(name string, hdr map[string]string) *client.Client {
		tr, err := transport.NewStreamableHTTP(env.proxyAddr, transport.WithHTTPHeaders(hdr))
		require.NoError(t, err)
		c := client.NewClient(tr)
		t.Cleanup(func() { _ = c.Close() })
		require.NoError(t, c.Start(context.Background()))
		init := mcp.InitializeRequest{}
		init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		init.Params.ClientInfo = mcp.Implementation{Name: name, Version: "1.0"}
		_, err = c.Initialize(context.Background(), init)
		require.NoError(t, err)
		return c
	}
	work := func(c *client.Client) {
		req := mcp.CallToolRequest{}
		req.Params.Name = "retrieve_tools"
		req.Params.Arguments = map[string]any{"query": "anything"}
		_, err := c.CallTool(context.Background(), req)
		require.NoError(t, err)
	}
	sessionFrom := func(name string) *clientaddr.Info {
		sessions, _, err := rt.GetRecentSessions(storage.SessionFilter{Limit: 100})
		require.NoError(t, err)
		for _, s := range sessions {
			if s.ClientName == name {
				return s.From
			}
		}
		return nil
	}

	local := &clientaddr.Info{Kind: clientaddr.KindLocal}
	work(connectAs("cursor", nil))
	assert.Equal(t, local, sessionFrom("cursor"))

	forged := &clientaddr.Info{Kind: clientaddr.KindProxy}
	work(connectAs("zed", map[string]string{"CF-Connecting-IP": "203.0.113.7", "X-Forwarded-For": "203.0.113.7"}))
	assert.Equal(t, forged, sessionFrom("zed"), "a header nobody trusts is not an address")

	state, err := rt.GetOnboardingState()
	require.NoError(t, err)
	assert.Equal(t, *local, state.ClientLastFrom["cursor"].Info)
	assert.False(t, state.ClientLastFrom["cursor"].At.IsZero())
	for name, seen := range state.ClientLastFrom {
		assert.NotContains(t, seen.Address, "203.0.113.7", name)
	}
}
