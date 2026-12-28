package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

type recoveryProvider struct {
	available atomic.Bool
	present   atomic.Bool
}

func (p *recoveryProvider) CanResolve(kind string) bool { return kind == "keyring" }
func (p *recoveryProvider) IsAvailable() bool           { return p.available.Load() }
func (p *recoveryProvider) Resolve(_ context.Context, _ secret.Ref) (string, error) {
	if !p.present.Load() {
		return "", errors.New("fixture secret missing")
	}
	return "synthetic-keyring-test", nil
}
func (p *recoveryProvider) Store(context.Context, secret.Ref, string) error {
	return errors.New("unexpected write")
}
func (p *recoveryProvider) Delete(context.Context, secret.Ref) error {
	return errors.New("unexpected delete")
}
func (p *recoveryProvider) List(context.Context) ([]secret.Ref, error) { return nil, nil }

func TestSecretRecoveryAt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("automatic keyring probes require Linux Secret Service")
	}
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	var hits atomic.Int32
	fixture := mcpserver.NewMCPServer("recovery-fixture", "1")
	fixture.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("recovered"), nil
	})
	inner := mcpserver.NewStreamableHTTPServer(fixture)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer synthetic-keyring-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	p := &recoveryProvider{}
	p.present.Store(true)
	resolver := secret.NewResolver()
	resolver.RegisterProvider("keyring", p)
	manager := newGenTestManager(t)
	manager.SetSecretResolver(resolver)
	cfg := &config.ServerConfig{Name: "synthetic-remote", URL: httpServer.URL + "/mcp", Protocol: "http", Enabled: true,
		Headers: map[string]string{"Authorization": "Bearer ${keyring:fixture}"}}
	manager.AdvanceGenerations([]GenerationChange{present(cfg.Name, 1, cfg)})
	require.NoError(t, manager.AddServerConfigAt(cfg.Name, cfg, 1))
	first := registered(t, manager, cfg.Name)
	t.Cleanup(func() {
		if c, ok := manager.GetClient(cfg.Name); ok {
			_ = c.Disconnect()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.Error(t, manager.ConnectServerAt(ctx, cfg.Name, 1))
	require.Zero(t, hits.Load())
	require.Same(t, first, registered(t, manager, cfg.Name))
	// Clear the previous failure's backoff to simulate the next eligible tick.
	first.StateManager.Reset()
	// Provider ready but actual entry absent: no replacement or network call.
	p.available.Store(true)
	p.present.Store(false)
	require.Error(t, manager.ConnectServerAt(ctx, cfg.Name, 1))
	require.Same(t, first, registered(t, manager, cfg.Name))
	require.Zero(t, hits.Load())
	info := first.GetConnectionInfo()
	info.RetryCount = 1000
	info.GaveUp = true
	require.False(t, info.ShouldAutoReconnect(info.LastRetryTime.Add(89*time.Second)))
	require.True(t, info.ShouldAutoReconnect(info.LastRetryTime.Add(121*time.Second)))
	info.RetryAfter = info.LastRetryTime.Add(5 * time.Minute)
	require.False(t, info.ShouldAutoReconnect(info.LastRetryTime.Add(121*time.Second)))

	// The existing supervisor's generation-bound ConnectServerAt path
	// re-resolves and replaces the failed instance without a manual restart.
	first.StateManager.Reset()
	p.present.Store(true)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			err := manager.ConnectServerAt(ctx, cfg.Name, 1)
			if err != nil && !errors.Is(err, ErrStaleGeneration) {
				t.Error("unexpected concurrent recovery error", err)
			}
		})
	}
	wg.Wait()
	require.Eventually(t, func() bool { return registered(t, manager, cfg.Name).IsConnected() }, time.Second, 10*time.Millisecond)
	fresh := registered(t, manager, cfg.Name)
	require.NotSame(t, first, fresh)
	require.True(t, first.Unregistered())
	require.True(t, fresh.IsConnected())
	require.Positive(t, hits.Load())
	out, err := manager.CallTool(ctx, cfg.Name+":echo", map[string]interface{}{})
	require.NoError(t, err)
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(encoded), "recovered")
	require.NoError(t, manager.ConnectServerAt(ctx, cfg.Name, 1))
	require.Same(t, fresh, registered(t, manager, cfg.Name))
}

// A login can already resolve the header while the registered instance
// still has the old missing-secret error. A supervisor tick must leave the
// login's gate alive until its callback has exchanged and stored the token.
func TestSecretRecoveryDuringManualLogin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("automatic keyring probes require Linux Secret Service")
	}
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "1")
	t.Setenv("CI", "")
	srv := oauthserver.Start(t, oauthserver.Options{MCPPerMethodAuth: true})
	t.Cleanup(func() { _ = srv.Shutdown() })
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	const name = "recovery-during-login"
	t.Cleanup(func() {
		if mgr := oauth.GetGlobalCallbackManager(); mgr != nil {
			_ = mgr.StopCallbackServer(name)
		}
	})

	p := &recoveryProvider{}
	r := secret.NewTestWildcardResolver()
	r.RegisterProvider("keyring", p)
	m := NewManager(zap.NewNop(), &config.Config{}, db, r, nil)
	t.Cleanup(func() { m.shutdownCancel(); _ = m.DisconnectAll() })
	cfg := &config.ServerConfig{Name: name, URL: srv.MCPURL, Protocol: "http", Enabled: true,
		Headers: map[string]string{"X-Token": "${keyring:fixture}"},
		OAuth:   &config.OAuthConfig{ClientID: srv.ClientID, ClientSecret: srv.ClientSecret, Scopes: []string{"read"}}}
	m.AdvanceGenerations([]GenerationChange{present(name, 1, cfg)})
	require.NoError(t, m.AddServerConfigAt(name, cfg, 1))
	old := registered(t, m, name)
	require.Error(t, m.ConnectServerAt(t.Context(), name, 1))
	p.available.Store(true)
	p.present.Store(true)
	old.StateManager.Reset() // Allow the supervisor probe to exercise the login pin.
	result, err := m.StartManualOAuthQuick(name)
	require.NoError(t, err)
	require.NotEmpty(t, result.AuthURL)
	require.NoError(t, m.ConnectServerAt(t.Context(), name, 1))
	require.Same(t, old, registered(t, m, name))
	require.False(t, old.Retired())

	completeTestSignIn(t, srv, result.AuthURL)
	require.Eventually(t, func() bool {
		rec, err := db.GetOAuthToken(oauth.GenerateServerKey(name, srv.MCPURL))
		m.mu.RLock()
		defer m.mu.RUnlock()
		return err == nil && rec != nil && rec.AccessToken != "" && m.manualLogins[old.InstanceID()] == 0
	}, 10*time.Second, 25*time.Millisecond, "callback stores the token and releases the login")
}

type blockedKeyring struct {
	recoveryProvider
	entered chan struct{}
	release chan struct{}
	reads   atomic.Int32
}

func (p *blockedKeyring) Resolve(ctx context.Context, ref secret.Ref) (string, error) {
	p.reads.Add(1)
	p.entered <- struct{}{}
	select {
	case <-p.release:
		return p.recoveryProvider.Resolve(ctx, ref)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (p *blockedKeyring) waitForRead(t *testing.T) {
	t.Helper()
	select {
	case <-p.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("keyring read did not start")
	}
}

func TestSecretRecoveryQueuedOncePerInstance(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("automatic keyring probes require Linux Secret Service")
	}
	m := newGenTestManager(t)
	p := &blockedKeyring{entered: make(chan struct{}, 2), release: make(chan struct{})}
	finishRead := sync.OnceFunc(func() { close(p.release) })
	r := secret.NewTestWildcardResolver()
	r.RegisterProvider("keyring", p)
	m.SetSecretResolver(r)
	cfg := &config.ServerConfig{Name: "queued", URL: "http://127.0.0.1:1", Protocol: "http", Enabled: true,
		Headers: map[string]string{"X-Token": "${keyring:fixture}"}}
	m.AdvanceGenerations([]GenerationChange{present(cfg.Name, 1, cfg)})
	require.NoError(t, m.AddServerConfigAt(cfg.Name, cfg, 1))
	client := registered(t, m, cfg.Name)
	p.available.Store(true)

	// Leave no capacity for the first attempt. Only the duplicate can finish.
	for range cap(keyringRecoverySlots) {
		keyringRecoverySlots <- struct{}{}
	}
	release := sync.OnceFunc(func() {
		for range cap(keyringRecoverySlots) {
			<-keyringRecoverySlots
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		release()
		finishRead()
		wg.Wait()
	}()
	done := make(chan error, 2)
	for range 2 {
		wg.Go(func() { done <- m.ConnectServerAt(ctx, cfg.Name, 1) })
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("duplicate queued behind the shared limit")
	}

	// A new deadline while queued must prevent both the lookup and a stale dial.
	client.StateManager.SetRetryAfter(time.Now().Add(time.Minute))
	release()
	require.NoError(t, <-done)
	require.Zero(t, p.reads.Load())
	require.Zero(t, client.GetConnectionInfo().RetryCount)

	// Once eligible, keep the same guard while the read is in progress.
	client.StateManager.Reset()
	wg.Go(func() { done <- m.ConnectServerAt(ctx, cfg.Name, 1) })
	p.waitForRead(t)
	duplicate, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	require.NoError(t, m.ConnectServerAt(duplicate, cfg.Name, 1))
	finishRead()
	require.Error(t, <-done)

	// A stale tick after the failed read must respect the new backoff.
	require.NoError(t, m.ConnectServerAt(ctx, cfg.Name, 1))
	require.EqualValues(t, 1, p.reads.Load())
}

func TestSecretRecoverySharedLimit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("automatic keyring probes require Linux Secret Service")
	}
	const servers = 20
	m := newGenTestManager(t)
	p := &blockedKeyring{entered: make(chan struct{}, servers), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(p.release) })
	defer release()
	r := secret.NewTestWildcardResolver()
	r.RegisterProvider("keyring", p)
	m.SetSecretResolver(r)
	for i := range servers {
		name := fmt.Sprintf("waiting-%d", i)
		cfg := &config.ServerConfig{Name: name, URL: "http://127.0.0.1:1", Protocol: "http", Enabled: true,
			Headers: map[string]string{"X-Token": "${keyring:fixture}"}}
		m.AdvanceGenerations([]GenerationChange{present(name, 1, cfg)})
		require.NoError(t, m.AddServerConfigAt(name, cfg, 1))
	}
	p.available.Store(true) // The provider now responds, but the item is missing.
	var wg sync.WaitGroup
	for i := range servers {
		wg.Go(func() {
			if err := m.ConnectServerAt(t.Context(), fmt.Sprintf("waiting-%d", i), 1); err == nil {
				t.Error("missing keyring entry should keep the client blocked")
			}
		})
	}
	for range cap(keyringRecoverySlots) {
		p.waitForRead(t)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, m.ConnectServerAt(ctx, "waiting-0", 1), context.Canceled)
	select {
	case <-p.entered:
		t.Fatal("more than the shared limit entered the keyring")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	wg.Wait()
	require.EqualValues(t, servers, p.reads.Load())
}

func TestSecretRecoveryChangeDuringLookup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("automatic keyring probes require Linux Secret Service")
	}
	for _, action := range []string{"logout", "remove", "disable", "quarantine", "restamp"} {
		t.Run(action, func(t *testing.T) {
			m := newGenTestManager(t)
			p := &blockedKeyring{entered: make(chan struct{}, 8), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(p.release) })
			defer release()
			r := secret.NewTestWildcardResolver()
			r.RegisterProvider("keyring", p)
			m.SetSecretResolver(r)
			cfg := &config.ServerConfig{Name: "changing", URL: "http://127.0.0.1:1", Protocol: "http", Enabled: true,
				Headers: map[string]string{"X-One": "${keyring:one}", "X-Two": "${keyring:two}"}}
			m.AdvanceGenerations([]GenerationChange{present(cfg.Name, 1, cfg)})
			require.NoError(t, m.AddServerConfigAt(cfg.Name, cfg, 1))
			old := registered(t, m, cfg.Name)
			p.available.Store(true)
			p.present.Store(true)
			done := make(chan error, 1)
			go func() { done <- m.ConnectServerAt(t.Context(), cfg.Name, 1) }()
			p.waitForRead(t)
			switch action {
			case "logout":
				m.MarkCurrentUserLoggedOut(cfg.Name)
			case "remove":
				m.AdvanceGenerations([]GenerationChange{{Name: cfg.Name, Present: false}})
			default:
				next := config.CopyServerConfig(cfg)
				next.Enabled = action != "disable"
				next.Quarantined = action == "quarantine"
				change := present(cfg.Name, 2, next)
				change.Reconnect = action != "restamp"
				m.AdvanceGenerations([]GenerationChange{change})
			}
			release()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("lookup did not stop after the administrative change")
			}
			require.EqualValues(t, 1, p.reads.Load(), "do not look up the second reference")
			current, _ := m.GetClient(cfg.Name)
			if action == "logout" || action == "restamp" {
				require.Same(t, old, current)
			} else {
				require.Nil(t, current, "a completed probe must not reinstall a removed client")
			}
		})
	}
}

func TestSecretRecoveryAdministrativeFence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("automatic keyring probes require Linux Secret Service")
	}
	for _, action := range []string{"logout", "disable", "quarantine", "remove"} {
		t.Run(action, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer srv.Close()
			p := &recoveryProvider{}
			resolver := secret.NewResolver()
			resolver.RegisterProvider("keyring", p)
			m := newGenTestManager(t)
			m.SetSecretResolver(resolver)
			cfg := &config.ServerConfig{Name: "fixture", URL: srv.URL, Protocol: "http", Enabled: true,
				Headers: map[string]string{"Authorization": "Bearer ${keyring:fixture}"}}
			m.AdvanceGenerations([]GenerationChange{present(cfg.Name, 1, cfg)})
			require.NoError(t, m.AddServerConfigAt(cfg.Name, cfg, 1))
			old := registered(t, m, cfg.Name)
			require.Error(t, m.ConnectServerAt(context.Background(), cfg.Name, 1))
			p.available.Store(true)
			p.present.Store(true)
			switch action {
			case "logout":
				marked, ok, wasLoggedOut := m.MarkCurrentUserLoggedOut(cfg.Name)
				require.False(t, wasLoggedOut)
				require.True(t, ok)
				require.Same(t, old, marked)
				require.NoError(t, m.ConnectServerAt(context.Background(), cfg.Name, 1))
				require.Same(t, old, registered(t, m, cfg.Name))
				require.True(t, old.IsUserLoggedOut())
			case "remove":
				m.AdvanceGenerations([]GenerationChange{{Name: cfg.Name, Present: false}})
				require.ErrorIs(t, m.ConnectServerAt(context.Background(), cfg.Name, 1), ErrStaleGeneration)
			default:
				next := config.CopyServerConfig(cfg)
				if action == "disable" {
					next.Enabled = false
				} else {
					next.Quarantined = true
				}
				m.AdvanceGenerations([]GenerationChange{{Name: cfg.Name, Gen: 2, Present: true, Reconnect: true, Config: next}})
				require.ErrorIs(t, m.ConnectServerAt(context.Background(), cfg.Name, 1), ErrStaleGeneration)
			}
			require.Zero(t, hits.Load())
		})
	}
}
