package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// --- fakes -------------------------------------------------------------------------

type fakeMarkerStore struct {
	mu       sync.Mutex
	marker   *storage.RemoteOAuthMarker
	writeErr error
	readErr  error
	writes   int
	reads    int
}

func (f *fakeMarkerStore) RemoteOAuthMarker() (*storage.RemoteOAuthMarker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	if f.marker == nil {
		return nil, nil
	}
	c := *f.marker
	return &c, nil
}

func (f *fakeMarkerStore) EnsureRemoteOAuthMarker(headers []string, now time.Time) (*storage.RemoteOAuthMarker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return nil, f.writeErr
	}
	f.writes++
	if f.marker == nil {
		f.marker = &storage.RemoteOAuthMarker{FirstEnabledAt: now}
	}
	for _, h := range headers {
		h = strings.ToLower(h)
		found := false
		for _, x := range f.marker.ClientIPHeaders {
			found = found || x == h
		}
		if !found {
			f.marker.ClientIPHeaders = append(f.marker.ClientIPHeaders, h)
		}
	}
	c := *f.marker
	return &c, nil
}

func (f *fakeMarkerStore) DeleteRemoteOAuthMarker() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marker = nil
	return nil
}

func (f *fakeMarkerStore) present() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.marker != nil
}

// remoteTestRig is a choke point around a local sentinel, with a live config
// the test can swap and a fake marker store.
type remoteTestRig struct {
	s      *Server
	store  *fakeMarkerStore
	cfg    atomic.Pointer[config.Config]
	local  atomic.Int64 // requests that reached the local chain
	h      http.Handler
	bodyRd atomic.Int64 // bytes the local sentinel read
}

const remoteTestOrigin = "https://mcp.example.com"

func remoteOnConfig() *config.Config {
	c := config.DefaultConfig()
	c.MCPOAuthEnabled = true
	c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin}
	return c
}

func newRemoteTestRig(t *testing.T, cfg *config.Config) *remoteTestRig {
	t.Helper()
	rig := &remoteTestRig{store: &fakeMarkerStore{}}
	rig.cfg.Store(cfg)
	rig.s = &Server{logger: zap.NewNop()}
	rig.s.remote = newRemoteMode(func() remoteMarkerStore { return rig.store }, zap.NewNop())
	rig.s.remoteConfigOverride = func() *config.Config { return rig.cfg.Load() }
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.local.Add(1)
		n, _ := io.Copy(io.Discard, r.Body)
		rig.bodyRd.Add(n)
		w.Header().Set("X-Local", "1")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "local "+r.Method+" "+r.URL.Path)
	})
	rig.h = rig.s.remoteChokePoint(local)
	return rig
}

func (rig *remoteTestRig) serve(r *http.Request) *httptest.ResponseRecorder {
	if r.RemoteAddr == "" {
		r.RemoteAddr = "127.0.0.1:40000"
	}
	if r.RequestURI == "" {
		r.RequestURI = r.URL.RequestURI()
	}
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, r)
	return rec
}

func localReq(method, target string) *http.Request {
	r := httptest.NewRequest(method, "http://localhost:8080"+target, nil)
	r.RequestURI = target
	r.RemoteAddr = "127.0.0.1:40000"
	return r
}

// skipUnlessRemoteServes skips tests that need the remote router to answer:
// a server-edition binary never serves remote mode (oauthLoginEditionSupported).
func skipUnlessRemoteServes(t *testing.T) {
	t.Helper()
	if !oauthLoginEditionSupported {
		t.Skip("the server edition never serves remote mode (TestRemoteChoke_ServerEditionNeverServes)")
	}
}

func TestRemoteChoke_ServerEditionNeverServes(t *testing.T) {
	if oauthLoginEditionSupported {
		t.Skip("server edition only")
	}
	rig := newRemoteTestRig(t, remoteOnConfig())
	for _, p := range []string{remoteASMetadataPath, remoteResourceMetadataPath + "claude-code", "/mcp", "/api/v1/status"} {
		r := localReq(http.MethodGet, p)
		r.Header.Set("CF-Ray", "1")
		assert.Equal(t, http.StatusNotFound, rig.serve(r).Code, p)
	}
	assert.Zero(t, rig.local.Load())
}

// --- FR-003: never used = nothing changes -------------------------------------------

func TestRemoteChoke_NeverUsedPassesEverythingThrough(t *testing.T) {
	rig := newRemoteTestRig(t, config.DefaultConfig())
	for _, mod := range []func(*http.Request){
		func(*http.Request) {},
		func(r *http.Request) { r.Header.Set("X-Forwarded-For", "1.2.3.4") },
		func(r *http.Request) { r.Header.Set("CF-Ray", "x") },
		func(r *http.Request) { r.Host = "mcp.example.com" },
		func(r *http.Request) { r.RemoteAddr = "10.1.2.3:4" },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer mcp_rat_x") },
	} {
		r := localReq(http.MethodGet, "/api/v1/status")
		mod(r)
		rec := rig.serve(r)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "1", rec.Header().Get("X-Local"))
		_, classified := remoteingress.FromContext(r.Context())
		require.False(t, classified)
	}
	assert.EqualValues(t, 6, rig.local.Load())
	assert.Zero(t, rig.store.writes, "nothing is written for remote mode")
	assert.False(t, rig.store.present())
}

// OPTIONS * is answered exactly as net/http's own handler answers it while
// remote mode was never used (the server handler for it is disabled).
func TestRemoteChoke_OptionsStarMatchesNetHTTP(t *testing.T) {
	rig := newRemoteTestRig(t, config.DefaultConfig())
	ours := httptest.NewUnstartedServer(rig.h)
	ours.Config.DisableGeneralOptionsHandler = true
	ours.Start()
	defer ours.Close()
	theirs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("net/http must answer OPTIONS * itself")
		w.WriteHeader(500)
	}))
	defer theirs.Close()

	raw := func(addr, req string) string {
		c, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, err = io.WriteString(c, req)
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		require.NoError(t, err)
		b, _ := io.ReadAll(resp.Body)
		resp.Header.Del("Date")
		return fmt.Sprintf("%d %v %q", resp.StatusCode, resp.Header, b)
	}
	for _, req := range []string{
		"OPTIONS * HTTP/1.1\r\nHost: localhost\r\n\r\n",
		"OPTIONS * HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\nhello",
		"OPTIONS * HTTP/1.1\r\nHost: localhost\r\nX-Forwarded-For: 1.2.3.4\r\n\r\n",
	} {
		assert.Equal(t, raw(theirs.Listener.Addr().String(), req), raw(ours.Listener.Addr().String(), req), req)
	}
	assert.Zero(t, rig.local.Load())
}

// --- remote mode on ---------------------------------------------------------------------

func TestRemoteChoke_RemoteGetsOnlyMetadata(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	remote := func(method, target string) *http.Request {
		r := localReq(method, target)
		r.Host = "mcp.example.com"
		r.Header.Set("X-Forwarded-Host", "evil.example")
		r.Header.Set("X-Forwarded-Proto", "http")
		r.Header.Set("Forwarded", "host=evil.example;proto=http")
		return r
	}
	for _, p := range []string{"/api/v1/status", "/mcp", "/mcp/all", "/mcp/s/github", "/mcp/oauth", "/mcp/oauth/chatgpt",
		"/ui/", "/events", "/healthz", "/oauth/register", "/oauth/authorize", "/oauth/token", "/oauth/wait",
		"/.well-known/oauth-protected-resource/mcp/oauth", "/.well-known/openid-configuration", "/", "/metrics"} {
		rec := rig.serve(remote(http.MethodGet, p))
		assert.Equal(t, http.StatusNotFound, rec.Code, p)
		rec = rig.serve(remote(http.MethodPost, p))
		assert.Equal(t, http.StatusNotFound, rec.Code, p)
	}
	assert.Zero(t, rig.local.Load(), "no remote request may reach the local chain")

	rec := rig.serve(remote(http.MethodGet, "/.well-known/oauth-authorization-server"))
	require.Equal(t, http.StatusOK, rec.Code)
	var as map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &as))
	assert.Equal(t, remoteTestOrigin, as["issuer"])
	assert.Equal(t, remoteTestOrigin+"/oauth/authorize", as["authorization_endpoint"])
	assert.Equal(t, true, as["authorization_response_iss_parameter_supported"])
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	rec = rig.serve(remote(http.MethodGet, "/.well-known/oauth-protected-resource/mcp/oauth/chatgpt"))
	require.Equal(t, http.StatusOK, rec.Code)
	var pr map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pr))
	assert.Equal(t, remoteTestOrigin+"/mcp/oauth/chatgpt", pr["resource"])
	assert.Equal(t, []any{remoteTestOrigin}, pr["authorization_servers"])
	assert.True(t, rig.store.present(), "the marker is written before anything is served")
}

func TestRemoteChoke_RemoteRouteIsExact(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	bad := []struct{ method, target string }{
		{http.MethodHead, "/.well-known/oauth-authorization-server"},
		{http.MethodOptions, "/.well-known/oauth-authorization-server"},
		{http.MethodPost, "/.well-known/oauth-authorization-server"},
		{http.MethodGet, "/.well-known/oauth-authorization-server/"},
		{http.MethodGet, "/.well-known/oauth-authorization-server?x=1"},
		{http.MethodGet, "/.well-known/oauth-authorization-server?"},
		{http.MethodGet, "//.well-known/oauth-authorization-server"},
		{http.MethodGet, "/.well-known/./oauth-authorization-server"},
		{http.MethodGet, "/x/../.well-known/oauth-authorization-server"},
		{http.MethodGet, "/.well-known/oauth-authorization%2Dserver"},
		{http.MethodGet, "/%2Ewell-known/oauth-authorization-server"},
		{http.MethodGet, "/.WELL-KNOWN/oauth-authorization-server"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp/oauth/"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp/oauth/chatgpt/"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp/oauth/a%2Fb"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp/oauth/a/b"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp/oauth/../../../api/v1/status"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp/oauth/" + strings.Repeat("a", 300)},
	}
	for _, b := range bad {
		r := localReq(http.MethodGet, "/")
		r.Method = b.method
		r.RequestURI = b.target
		u, err := r.URL.Parse(b.target)
		if err == nil {
			r.URL = u
		}
		r.Header.Set("CF-Ray", "1")
		rec := rig.serve(r)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s", b.method, b.target)
	}
	assert.Zero(t, rig.local.Load())
}

func TestRemoteChoke_RemoteCredentialOnLocalRequestIs401(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	for _, set := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer mcp_rat_abc") },
		func(r *http.Request) { r.Header.Set("X-API-Key", "mcp_rrt_abc") },
		func(r *http.Request) { r.URL.RawQuery = "apikey=mcp_rac_abc"; r.RequestURI = "/mcp?apikey=mcp_rac_abc" },
	} {
		r := localReq(http.MethodPost, "/mcp")
		set(r)
		rec := rig.serve(r)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	}
	assert.Zero(t, rig.local.Load())
	// A loopback token on a local request is the local chain's business.
	r := localReq(http.MethodPost, "/mcp")
	r.Header.Set("Authorization", "Bearer mcp_oat_abc")
	assert.Equal(t, http.StatusOK, rig.serve(r).Code)
}

func TestRemoteChoke_LocalStillServedWhileOn(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	r := localReq(http.MethodPost, "/mcp")
	rec := rig.serve(r)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.EqualValues(t, 1, rig.local.Load())
}

// FR-025a: off after use -> every remote request 404, local unchanged, until
// reset; reset is refused while on.
func TestRemoteChoke_OffAfterUseAndReset(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	r := localReq(http.MethodGet, "/.well-known/oauth-authorization-server")
	r.Header.Set("CF-Ray", "1")
	require.Equal(t, http.StatusOK, rig.serve(r).Code)

	require.ErrorIs(t, rig.s.remote.reset(rig.cfg.Load), errRemoteModeOn)

	off := remoteOnConfig()
	off.RemoteOAuth.Enabled = false
	rig.cfg.Store(off)
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/api/v1/status", "/mcp"} {
		r = localReq(http.MethodGet, p)
		r.Header.Set("CF-Ray", "1")
		assert.Equal(t, http.StatusNotFound, rig.serve(r).Code, p)
	}
	// Removing the block entirely does not change that.
	none := config.DefaultConfig()
	rig.cfg.Store(none)
	r = localReq(http.MethodGet, "/mcp")
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)
	assert.Zero(t, rig.local.Load())
	r = localReq(http.MethodGet, "/mcp")
	assert.Equal(t, http.StatusOK, rig.serve(r).Code, "local unchanged")

	require.NoError(t, rig.s.remote.reset(rig.cfg.Load))
	assert.False(t, rig.store.present())
	r = localReq(http.MethodGet, "/mcp")
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	assert.Equal(t, http.StatusOK, rig.serve(r).Code, "after reset the previous behaviour returns")
}

// A configured client-IP header keeps classifying after it is removed.
func TestRemoteChoke_ClientIPHeaderIsRemembered(t *testing.T) {
	cfg := remoteOnConfig()
	cfg.RemoteOAuth.ClientIPHeader = "X-Visitor-Addr"
	rig := newRemoteTestRig(t, cfg)
	r := localReq(http.MethodGet, "/mcp")
	r.Header.Set("X-Visitor-Addr", "1.2.3.4")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)

	rig.cfg.Store(config.DefaultConfig())
	r = localReq(http.MethodGet, "/mcp")
	r.Header.Set("x-visitor-addr", "1.2.3.4")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code, "the header name is kept in the marker")
	assert.Zero(t, rig.local.Load())
}

// A marker that cannot be written: remote mode does not serve, everything
// remote is refused, local continues.
func TestRemoteChoke_MarkerWriteFailureRefusesRemote(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	rig.store.writeErr = errors.New("disk full")
	r := localReq(http.MethodGet, "/.well-known/oauth-authorization-server")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)
	assert.Equal(t, http.StatusOK, rig.serve(localReq(http.MethodGet, "/mcp")).Code)

	rig.store.mu.Lock()
	rig.store.writeErr = nil
	rig.store.mu.Unlock()
	r = localReq(http.MethodGet, "/.well-known/oauth-authorization-server")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusOK, rig.serve(r).Code, "served once the marker is written")
}

// A marker that cannot be read counts as present (fail closed).
func TestRemoteChoke_MarkerReadFailureClassifies(t *testing.T) {
	rig := newRemoteTestRig(t, config.DefaultConfig())
	rig.store.readErr = errors.New("io")
	r := localReq(http.MethodGet, "/mcp")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)
	assert.Equal(t, http.StatusOK, rig.serve(localReq(http.MethodGet, "/mcp")).Code)
}

// A config that switches remote mode on but is not usable (it would fail
// validation) classifies but never serves.
func TestRemoteChoke_UnusableConfigNeverServes(t *testing.T) {
	cfg := remoteOnConfig()
	cfg.MCPOAuthEnabled = false
	rig := newRemoteTestRig(t, cfg)
	r := localReq(http.MethodGet, "/.well-known/oauth-authorization-server")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)
	cfg = remoteOnConfig()
	cfg.RemoteOAuth.PublicOrigin = "http://insecure.example"
	rig.cfg.Store(cfg)
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)
}

func TestRemoteChoke_CountersAndInflight(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	r := localReq(http.MethodGet, "/api/v1/status")
	r.Header.Set("CF-Ray", "1")
	rig.serve(r)
	r = localReq(http.MethodGet, "/api/v1/status")
	r.Host = "evil.example"
	rig.serve(r)
	snap := rig.s.remote.counters.snapshot(24 * time.Hour)
	assert.Equal(t, 1, snap.Classified[remoteingress.SignalHeader])
	assert.Equal(t, 1, snap.Classified[remoteingress.SignalAuthority])
	assert.Equal(t, 1, snap.Refused["not_allowed/header"])
	assert.Equal(t, 1, snap.Refused["not_allowed/authority"])

	rig.s.remote.inflight.Store(remoteMaxInFlight)
	r = localReq(http.MethodGet, "/.well-known/oauth-authorization-server")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusTooManyRequests, rig.serve(r).Code)
	rig.s.remote.inflight.Store(0)
	assert.Equal(t, http.StatusOK, rig.serve(r).Code)
}

func TestRemoteChoke_BodyOnMetadataIsRefusedUnread(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	var read atomic.Int64
	body := readCounter{n: &read, r: strings.NewReader(strings.Repeat("x", 1000))}
	r := httptest.NewRequest(http.MethodGet, "http://localhost/.well-known/oauth-authorization-server", body)
	r.RequestURI = "/.well-known/oauth-authorization-server"
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("CF-Ray", "1")
	r.ContentLength = 1000
	assert.Equal(t, http.StatusRequestEntityTooLarge, rig.serve(r).Code)
	assert.Zero(t, read.Load(), "the body must not be read")
}

type readCounter struct {
	n *atomic.Int64
	r io.Reader
}

func (c readCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// The pre-publish observer path and concurrent requests while the config
// flips; -race checks the shared state. Once used, no remote request ever
// reaches the local chain.
func TestRemoteChoke_ReloadRace(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	r := localReq(http.MethodGet, "/.well-known/oauth-authorization-server")
	r.Header.Set("CF-Ray", "1")
	require.Equal(t, http.StatusOK, rig.serve(r).Code)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		on, off := remoteOnConfig(), config.DefaultConfig()
		hdr := remoteOnConfig()
		hdr.RemoteOAuth.ClientIPHeader = "X-Visitor"
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			switch i % 3 {
			case 0:
				rig.cfg.Store(on)
			case 1:
				rig.cfg.Store(off)
			default:
				rig.cfg.Store(hdr)
				_, _ = rig.s.remote.ensure("x-visitor")
			}
			_ = rig.s.remote.reset(rig.cfg.Load) // refused unless off; may race enables
		}
	}()
	var leaked atomic.Int64
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				r := localReq(http.MethodGet, "/api/v1/status")
				r.Header.Set("CF-Ray", "1")
				if rec := rig.serve(r); rec.Code == http.StatusOK {
					leaked.Add(1)
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	// A reset while off is a legitimate return to the previous behaviour, so
	// leaks are possible only through a reset; with reset disabled there must
	// be none. Re-run without resets:
	rig.cfg.Store(remoteOnConfig())
	_, _ = rig.s.remote.ensure("")
	rig.local.Store(0)
	stop = make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		on, off := remoteOnConfig(), config.DefaultConfig()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				rig.cfg.Store(on)
			} else {
				rig.cfg.Store(off)
			}
		}
	}()
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				r := localReq(http.MethodGet, "/api/v1/status")
				r.Header.Set("CF-Ray", "1")
				rig.serve(r)
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	assert.Zero(t, rig.local.Load(), "no remote request reached the local chain without a reset")
}

// --- review round 1 ---------------------------------------------------------------

// The pre-publish observer has written the marker for an enable that is not
// published yet: reset must be refused, or the marker would be gone while
// the enabled config goes live.
func TestRemoteChoke_ResetRefusedBetweenObserverAndPublish(t *testing.T) {
	rig := newRemoteTestRig(t, config.DefaultConfig())
	rig.s.remote.observe(remoteOnConfig()) // about to be published
	assert.True(t, rig.store.present())
	err := rig.s.remote.reset(rig.cfg.Load) // live config is still off
	assert.ErrorIs(t, err, errRemoteModeOn)
	assert.True(t, rig.store.present())

	rig.s.remote.observe(config.DefaultConfig()) // publication of an off config
	require.NoError(t, rig.s.remote.reset(rig.cfg.Load))
	assert.False(t, rig.store.present())
}

// The first marker write fails and remote mode is switched off before a
// retry succeeds: this process still classifies (and keeps trying to write
// the marker), so the tunnel never reaches the local chain.
func TestRemoteChoke_FailedFirstWriteThenOffStillClassifies(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	rig.store.writeErr = errors.New("disk full")
	rig.s.remote.observe(remoteOnConfig())
	r := localReq(http.MethodGet, "/mcp")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)

	rig.cfg.Store(config.DefaultConfig())
	rig.s.remote.observe(config.DefaultConfig())
	r = localReq(http.MethodGet, "/mcp")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code, "used in this process: still classified")
	assert.Zero(t, rig.local.Load())

	rig.store.mu.Lock()
	rig.store.writeErr = nil
	rig.store.mu.Unlock()
	r = localReq(http.MethodGet, "/mcp")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)
	assert.True(t, rig.store.present(), "the marker is written once storage recovers")
}

// A client-IP header configured only while remote mode is off after use is
// recorded in the marker, so removing the block later keeps the signal.
func TestRemoteChoke_HeaderConfiguredWhileOffIsRecorded(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	rig.s.remote.observe(remoteOnConfig())
	off := config.DefaultConfig()
	off.RemoteOAuth = &config.RemoteOAuthConfig{ClientIPHeader: "X-Visitor-IP"}
	rig.cfg.Store(off)
	rig.s.remote.observe(off)
	rig.store.mu.Lock()
	hs := append([]string(nil), rig.store.marker.ClientIPHeaders...)
	rig.store.mu.Unlock()
	assert.Contains(t, hs, "x-visitor-ip")

	// a fresh process (empty caches) with the block removed
	rig2 := newRemoteTestRig(t, config.DefaultConfig())
	rig2.store = rig.store
	rig2.s.remote = newRemoteMode(func() remoteMarkerStore { return rig.store }, zap.NewNop())
	rig2.h = rig2.s.remoteChokePoint(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { rig2.local.Add(1) }))
	r := localReq(http.MethodGet, "/mcp")
	r.Header.Set("X-Visitor-IP", "1.2.3.4")
	assert.Equal(t, http.StatusNotFound, rig2.serve(r).Code)
	assert.Zero(t, rig2.local.Load())
}

// A header recorded in this process survives a marker that later becomes
// unreadable.
func TestRemoteChoke_StickyHeaderSurvivesReadFailure(t *testing.T) {
	cfg := remoteOnConfig()
	cfg.RemoteOAuth.ClientIPHeader = "X-Visitor-IP"
	rig := newRemoteTestRig(t, cfg)
	rig.s.remote.observe(cfg)
	rig.cfg.Store(config.DefaultConfig())
	rig.s.remote.observe(config.DefaultConfig())
	rig.store.mu.Lock()
	rig.store.readErr = errors.New("io")
	rig.store.mu.Unlock()
	rig.s.remote.view.Store(nil)
	r := localReq(http.MethodGet, "/mcp")
	r.Header.Set("X-Visitor-IP", "1.2.3.4")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)
}

// --- review round 2 ---------------------------------------------------------------

// A header whose marker write failed reaches the marker on the next
// successful write, even after the remote_oauth block is gone.
func TestRemoteChoke_StickyHeaderIsWrittenAfterRecovery(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	rig.s.remote.observe(remoteOnConfig()) // marker without a header
	require.True(t, rig.store.present())

	withHdr := remoteOnConfig()
	withHdr.RemoteOAuth.ClientIPHeader = "X-Visitor-IP"
	rig.store.mu.Lock()
	rig.store.writeErr = errors.New("disk full")
	rig.store.mu.Unlock()
	rig.s.remote.observe(withHdr) // write fails

	rig.store.mu.Lock()
	rig.store.writeErr = nil
	rig.store.mu.Unlock()
	rig.cfg.Store(config.DefaultConfig()) // block removed
	rig.s.remote.observe(config.DefaultConfig())
	r := localReq(http.MethodGet, "/mcp")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusNotFound, rig.serve(r).Code)

	rig.store.mu.Lock()
	hs := append([]string(nil), rig.store.marker.ClientIPHeaders...)
	rig.store.mu.Unlock()
	assert.Contains(t, hs, "x-visitor-ip", "the sticky header is persisted once storage recovers")
}

// A request that read the marker view before a reset must not recreate the
// marker after the reset has deleted it.
func TestRemoteChoke_OffRequestDoesNotUndoReset(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	rig.s.remote.observe(remoteOnConfig())
	rig.cfg.Store(config.DefaultConfig())
	rig.s.remote.observe(config.DefaultConfig())
	require.NoError(t, rig.s.remote.reset(rig.cfg.Load))
	// the racing request reaches ensureOffAfterUse after the reset
	v := rig.s.remote.ensureOffAfterUse("")
	assert.False(t, v.present)
	assert.False(t, rig.store.present(), "reset stays effective")
}

// While remote mode stays on, a header whose write failed is retried even
// after the configuration stops naming it.
func TestRemoteChoke_StickyHeaderRetriedWhileOn(t *testing.T) {
	skipUnlessRemoteServes(t)
	rig := newRemoteTestRig(t, remoteOnConfig())
	rig.s.remote.observe(remoteOnConfig())
	withHdr := remoteOnConfig()
	withHdr.RemoteOAuth.ClientIPHeader = "X-Visitor-IP"
	rig.store.mu.Lock()
	rig.store.writeErr = errors.New("disk full")
	rig.store.mu.Unlock()
	rig.s.remote.observe(withHdr) // write fails

	rig.store.mu.Lock()
	rig.store.writeErr = nil
	rig.store.mu.Unlock()
	rig.cfg.Store(remoteOnConfig()) // header removed, mode still on
	r := localReq(http.MethodGet, "/.well-known/oauth-authorization-server")
	r.Header.Set("CF-Ray", "1")
	assert.Equal(t, http.StatusOK, rig.serve(r).Code)
	rig.store.mu.Lock()
	hs := append([]string(nil), rig.store.marker.ClientIPHeaders...)
	rig.store.mu.Unlock()
	assert.Contains(t, hs, "x-visitor-ip")
}

// TestRemoteChoke_ResetPurgesBeforeMarker: reset removes the remote sign-in
// state first, only while remote mode is off, and keeps the marker (tunnel
// traffic refused) when the purge fails.
func TestRemoteChoke_ResetPurgesBeforeMarker(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	r := localReq(http.MethodGet, "/")
	r.Header.Set("CF-Ray", "1")
	rig.serve(r)
	require.True(t, rig.store.present())

	calls := 0
	purge := func() (int, error) { calls++; return 2, nil }
	_, err := rig.s.remote.resetWith(rig.cfg.Load, purge)
	require.ErrorIs(t, err, errRemoteModeOn)
	assert.Zero(t, calls, "never purged while on")

	off := remoteOnConfig()
	off.RemoteOAuth.Enabled = false
	rig.cfg.Store(off)
	rig.s.remote.observe(off)
	_, err = rig.s.remote.resetWith(rig.cfg.Load, func() (int, error) { return 0, errors.New("disk") })
	require.Error(t, err)
	assert.True(t, rig.store.present(), "a failed purge keeps the marker")

	// purge runs outside the remote-mode lock: a config commit holds the
	// runtime locks purge needs while its pre-publish observer takes it.
	n, err := rig.s.remote.resetWith(rig.cfg.Load, func() (int, error) {
		rig.s.remote.observe(rig.cfg.Load())
		return purge()
	})
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, 1, calls)
	assert.False(t, rig.store.present())
}

// Spec 145 FR-035: the doctor's view of the ingress state.
func TestRemoteIngressProbe(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	p := rig.s.remote.ingressProbe()
	assert.True(t, p.OnSince.IsZero(), "not observed on yet")
	assert.False(t, p.MarkerPresent)

	rig.s.remote.observe(remoteOnConfig())
	p = rig.s.remote.ingressProbe()
	assert.False(t, p.OnSince.IsZero())
	assert.True(t, p.MarkerPresent, "the enable wrote the marker")
	assert.False(t, p.EverClassified)

	r := localReq(http.MethodGet, "/api/v1/status")
	r.Host = "mcp.example.com"
	rig.serve(r)
	p = rig.s.remote.ingressProbe()
	assert.True(t, p.EverClassified)
	total := 0
	for _, n := range p.Classified {
		total += n
	}
	assert.Equal(t, 1, total)
	assert.NotEmpty(t, p.Refused, "the refused /api request is counted")

	off := remoteOnConfig()
	off.RemoteOAuth.Enabled = false
	rig.s.remote.observe(off)
	p = rig.s.remote.ingressProbe()
	assert.True(t, p.OnSince.IsZero())
	assert.True(t, p.MarkerPresent, "off after use keeps the marker")
}
