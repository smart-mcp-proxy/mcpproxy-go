package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
)

// Issue #2445: a signed-in server whose URL holds a ${env:...} reference was
// reported as not authenticated, because the status lookup keyed the stored
// token on the configured URL instead of the resolved one.
func TestGetAllServers_ReportsAuthenticatedForAURLWithAReference(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	referenceURLServer(t, rt, "status-ref")
	client, ok := rt.upstreamManager.GetClient("status-ref")
	require.True(t, ok)
	markConnected(t, rt, client.GetConfig(), 3)

	servers, err := rt.GetAllServers()
	require.NoError(t, err)

	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-ref" {
			found = s
		}
	}
	require.NotNil(t, found, "server missing from the list: %v", servers)
	assert.Equal(t, true, found["authenticated"], "signed-in server reported as not authenticated: %v", found)
}

func TestGetAllServers_ReportsAuthenticatedForALiteralURL(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	sc := &config.ServerConfig{
		Name:     "status-literal",
		URL:      "https://upstream.example.invalid/mcp",
		Protocol: "http",
		Enabled:  true,
	}
	saveLiveToken(t, rt, oauth.GenerateServerKey(sc.Name, sc.URL), sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))
	markConnected(t, rt, sc, 3)

	servers, err := rt.GetAllServers()
	require.NoError(t, err)
	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-literal" {
			found = s
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, true, found["authenticated"])
}

// Issue #2461 (gap 1): disabling a signed-in server unregisters its upstream
// client, so GetAllServers must still find the stored OAuth token using the
// manager's remembered resolved key for that configured URL without
// re-resolving secret references.
func TestGetAllServers_ReportsAuthenticatedForDisabledServerWithReferenceURL(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	referenceURLServer(t, rt, "status-disabled-ref")
	client, ok := rt.upstreamManager.GetClient("status-disabled-ref")
	require.True(t, ok)

	disabledCfg := *client.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.RemoveServer("status-disabled-ref")
	_, stillRegistered := rt.upstreamManager.GetClient("status-disabled-ref")
	require.False(t, stillRegistered, "disabled server should have no live client")
	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	servers, err := rt.GetAllServers()
	require.NoError(t, err)

	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-disabled-ref" {
			found = s
		}
	}
	require.NotNil(t, found, "disabled server missing from the list: %v", servers)
	assert.Equal(t, true, found["authenticated"], "disabled signed-in server reported as not authenticated: %v", found)
}

// Issue #2461 (gap 2): when a server's URL is edited concurrently, a lookup
// for the old snapshot URL must not be paired with the new client's resolved
// OAuth key.
func TestOAuthServerKeyForURL_DoesNotPairOldURLWithNewClientKey(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	resolvedOld, _ := referenceURLServer(t, rt, "status-url-edit")

	t.Setenv("TOKEN_KEY_TENANT_NEW", "team-b")
	updated := &config.ServerConfig{
		Name:     "status-url-edit",
		URL:      "https://upstream.example.invalid/${env:TOKEN_KEY_TENANT_NEW}/mcp",
		Protocol: "http",
		Enabled:  true,
	}
	resolvedNew := oauth.GenerateServerKey(updated.Name, "https://upstream.example.invalid/team-b/mcp")
	require.NoError(t, rt.upstreamManager.AddServerConfig(updated.Name, updated))

	// Asking for the new configured URL returns the new client's resolved key.
	assert.Equal(t, resolvedNew, rt.upstreamManager.OAuthServerKeyForURL(updated.Name, updated.URL))

	// Asking for an old snapshot URL must NOT return the new client's key.
	oldSnapshotURL := "https://upstream.example.invalid/${env:TOKEN_KEY_TENANT}/mcp"
	gotForOld := rt.upstreamManager.OAuthServerKeyForURL(updated.Name, oldSnapshotURL)
	assert.NotEqual(t, resolvedNew, gotForOld)
	assert.NotEqual(t, resolvedOld, gotForOld)
	assert.Equal(t, oauth.GenerateServerKey(updated.Name, oldSnapshotURL), gotForOld)
}

// Issue #2461: permanent removal (and the old-name side of a rename) must drop
// the remembered OAuth key so the map does not grow unboundedly and a purged
// server's key cannot outlive its removal.
func TestOAuthServerKeyForURL_DroppedOnPermanentRemovalAndRename(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	resolvedKey, _ := referenceURLServer(t, rt, "status-remove-ref")
	client, ok := rt.upstreamManager.GetClient("status-remove-ref")
	require.True(t, ok)
	configuredURL := client.GetConfig().URL

	// Confirm the live/remembered key is returned before removal.
	assert.Equal(t, resolvedKey, rt.upstreamManager.OAuthServerKeyForURL("status-remove-ref", configuredURL))

	// Permanent removal via AdvanceGenerations (also used for the old name on rename).
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{Name: "status-remove-ref", Present: false},
	})

	// After removal, the remembered key must be gone (falls back to configured URL hash).
	fallback := oauth.GenerateServerKey("status-remove-ref", configuredURL)
	assert.Equal(t, fallback, rt.upstreamManager.OAuthServerKeyForURL("status-remove-ref", configuredURL))
	assert.NotEqual(t, resolvedKey, fallback)
}

// Issue #2461: logout and config re-apply must clear the remembered OAuth key
// so a disabled server with a rotated reference does not falsely report
// authenticated: true for a token belonging to an earlier endpoint.
func TestOAuthServerKeyForURL_ClearedOnLogoutAndConfigReapply(t *testing.T) {
	t.Run("logout clears remembered key", func(t *testing.T) {
		rt := newStaleTokenRuntime(t)
		resolvedKey, _ := referenceURLServer(t, rt, "status-logout-ref")
		client, ok := rt.upstreamManager.GetClient("status-logout-ref")
		require.True(t, ok)
		configuredURL := client.GetConfig().URL

		_, err := rt.upstreamManager.ClearOAuthTokenForLogout("status-logout-ref")
		require.NoError(t, err)
		rt.upstreamManager.RemoveServer("status-logout-ref")

		// Even though RemoveServer unregistered the client, ClearOAuthTokenForLogout
		// cleared the stored token and remembered key; GetAllServers must not report authenticated.
		disabledCfg := *client.GetConfig()
		disabledCfg.Enabled = false
		require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
		rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
			s.Name = disabledCfg.Name
			s.Config = &disabledCfg
			s.Enabled = false
			s.Connected = false
			s.State = "disabled"
		})
		servers, err := rt.GetAllServers()
		require.NoError(t, err)
		for _, s := range servers {
			if s["name"] == "status-logout-ref" {
				assert.NotEqual(t, true, s["authenticated"])
			}
		}
		_ = resolvedKey
		_ = configuredURL
	})

	t.Run("config re-apply on disabled server clears remembered key", func(t *testing.T) {
		rt := newStaleTokenRuntime(t)
		resolvedKey, _ := referenceURLServer(t, rt, "status-reapply-ref")
		client, ok := rt.upstreamManager.GetClient("status-reapply-ref")
		require.True(t, ok)
		configuredURL := client.GetConfig().URL

		// Disable the server first: remembered key is retained.
		rt.upstreamManager.RemoveServer("status-reapply-ref")
		assert.Equal(t, resolvedKey, rt.upstreamManager.OAuthServerKeyForURL("status-reapply-ref", configuredURL))

		// Re-applying config (e.g. after rotating ${env:TOKEN_KEY_TENANT}) clears the remembered key.
		rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
			{Name: "status-reapply-ref", Present: true, Gen: 2, Replaced: true, Reconnect: true},
		})
		assert.Equal(t, oauth.GenerateServerKey("status-reapply-ref", configuredURL),
			rt.upstreamManager.OAuthServerKeyForURL("status-reapply-ref", configuredURL))
	})
}

// Issue #2461: HealthRefreshState and commitForgetRefreshState must both find
// refresh coordinator state for a disabled reference-URL server using the
// remembered resolved key (zero binding when no live client exists).
func TestHealthRefreshStateAndCommitForget_DisabledReferenceURL(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	resolvedKey, _ := referenceURLServer(t, rt, "status-refresh-ref")
	clientObj, ok := rt.upstreamManager.GetClient("status-refresh-ref")
	require.True(t, ok)
	cfg := *clientObj.GetConfig()

	coord := oauth.DefaultRefreshCoordinator()
	t.Cleanup(func() { coord.ForgetServer(resolvedKey) })

	// Seed a transient refresh failure under (resolvedKey, zero binding).
	_, _, _ = coord.Do(context.Background(), oauth.RefreshRequest{
		Key:                  resolvedKey,
		ServerName:           "status-refresh-ref",
		ObservedRefreshToken: "rt-1",
		Load: func() (*storage.OAuthTokenRecord, error) {
			return &storage.OAuthTokenRecord{
				ServerName:   resolvedKey,
				AccessToken:  "at-1",
				RefreshToken: "rt-1",
			}, nil
		},
		Refresh: func(_ context.Context, _ *storage.OAuthTokenRecord) (*client.Token, error) {
			return nil, errors.New("connection refused")
		},
	})
	rt.upstreamManager.RemoveServer("status-refresh-ref")

	// HealthRefreshState with no live client must find the state under resolvedKey.
	state := rt.HealthRefreshState("status-refresh-ref", &cfg)
	require.NotNil(t, state, "HealthRefreshState should find refresh state for disabled reference-URL server")
	assert.Equal(t, oauth.RefreshStateRetrying, state.State)

	// commitForgetRefreshState must forget that same resolvedKey.
	tx := &CommitTx{
		base: &configsvc.Snapshot{
			Config: &config.Config{
				Servers: []*config.ServerConfig{&cfg},
			},
		},
	}
	rt.commitForgetRefreshState(tx, map[string]storage.PurgeReport{"status-refresh-ref": {}}, nil)
	assert.Nil(t, rt.HealthRefreshState("status-refresh-ref", &cfg),
		"commitForgetRefreshState should have forgotten refresh state under remembered resolved key")
}

// Issue #2461: disabling a signed-in server through AdvanceGenerations (the
// real Web UI / CLI / REST disable path) must retain the remembered key so
// GetAllServers still reports authenticated: true, while changing the URL in
// the same commit must drop the remembered key.
func TestAdvanceGenerations_DisableReferenceURL(t *testing.T) {
	t.Run("normal disable keeps remembered key and authenticated status", func(t *testing.T) {
		rt := newStaleTokenRuntime(t)
		resolvedKey, _ := referenceURLServer(t, rt, "status-disable-ag-ref")
		clientObj, ok := rt.upstreamManager.GetClient("status-disable-ag-ref")
		require.True(t, ok)

		disabledCfg := *clientObj.GetConfig()
		disabledCfg.Enabled = false
		require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
		rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
			{
				Name:    "status-disable-ag-ref",
				Present: true,
				Gen:     clientObj.Generation() + 1,
				Config:  &disabledCfg,
				Binding: clientObj.CredentialBinding(),
			},
		})

		assert.Equal(t, resolvedKey, rt.upstreamManager.OAuthServerKeyForURL("status-disable-ag-ref", disabledCfg.URL))

		rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
			s.Name = disabledCfg.Name
			s.Config = &disabledCfg
			s.Enabled = false
			s.Connected = false
			s.State = "disabled"
		})
		servers, err := rt.GetAllServers()
		require.NoError(t, err)
		found := false
		for _, s := range servers {
			if s["name"] == "status-disable-ag-ref" {
				found = true
				assert.Equal(t, true, s["authenticated"])
			}
		}
		require.True(t, found)
	})

	t.Run("disable with URL change drops remembered key", func(t *testing.T) {
		rt := newStaleTokenRuntime(t)
		resolvedKey, _ := referenceURLServer(t, rt, "status-disable-urlchange-ref")
		clientObj, ok := rt.upstreamManager.GetClient("status-disable-urlchange-ref")
		require.True(t, ok)
		origURL := clientObj.GetConfig().URL

		editedCfg := *clientObj.GetConfig()
		editedCfg.Enabled = false
		editedCfg.URL = "https://${env:OTHER_TENANT}.example.com/mcp"
		rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
			{
				Name:    "status-disable-urlchange-ref",
				Present: true,
				Gen:     clientObj.Generation() + 1,
				Config:  &editedCfg,
				Binding: clientObj.CredentialBinding(),
			},
		})

		fallback := oauth.GenerateServerKey("status-disable-urlchange-ref", origURL)
		assert.Equal(t, fallback, rt.upstreamManager.OAuthServerKeyForURL("status-disable-urlchange-ref", origURL))
		assert.NotEqual(t, resolvedKey, fallback)
	})
}

// Issue #2477: when a disabled server's URL holds a secret reference, rotating
// the referenced value outside mcpproxy while the server stays disabled must
// not keep reporting authenticated: true for the token stored under the old
// resolved address.
func TestGetAllServers_DisabledReferenceURLRotatedDoesNotReportOldAuthenticated(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	resolvedKey, _ := referenceURLServer(t, rt, "status-disabled-rotated-ref")
	clientObj, ok := rt.upstreamManager.GetClient("status-disabled-rotated-ref")
	require.True(t, ok)

	disabledCfg := *clientObj.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{
			Name:    "status-disabled-rotated-ref",
			Present: true,
			Gen:     clientObj.Generation() + 1,
			Config:  &disabledCfg,
			Binding: clientObj.CredentialBinding(),
		},
	})
	_, stillRegistered := rt.upstreamManager.GetClient("status-disabled-rotated-ref")
	require.False(t, stillRegistered, "disabled server should have no live client")

	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	found := findServer(t, rt, "status-disabled-rotated-ref")
	require.Equal(t, true, found["authenticated"])

	// Rotate the referenced value outside mcpproxy while the server stays disabled.
	t.Setenv("TOKEN_KEY_TENANT", "team-b")

	found = findServer(t, rt, "status-disabled-rotated-ref")
	assert.Equal(t, false, found["authenticated"],
		"disabled server with rotated reference URL must not report authenticated for the old address")
	assert.NotEqual(t, string(oauth.OAuthStatusAuthenticated), found["oauth_status"])
	// Read paths must not delete the remembered key; commitForgetRefreshState still needs it.
	assert.Equal(t, resolvedKey, rt.upstreamManager.OAuthServerKeyForURL("status-disabled-rotated-ref", disabledCfg.URL))

	// Rotating back to the original value matches the retained remembered key again.
	t.Setenv("TOKEN_KEY_TENANT", "team-a")
	found = findServer(t, rt, "status-disabled-rotated-ref")
	assert.Equal(t, true, found["authenticated"])
}

func TestGetAllServers_DisabledFileReferenceURLRotatedAndUnsetDoesNotReportOldAuthenticated(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "tenant")
	require.NoError(t, os.WriteFile(secretFile, []byte("team-a"), 0o600))

	cfgPath := filepath.Join(dir, "mcp_config.json")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{"mcpServers":[]}`), 0o600))

	dirs := config.SecretFileDirs{secretDir}
	cfg := &config.Config{
		DataDir:        dir,
		Listen:         "127.0.0.1:0",
		SecretFileDirs: &dirs,
		Servers:        []*config.ServerConfig{},
	}
	rt, err := New(cfg, cfgPath, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	sc := &config.ServerConfig{
		Name:     "status-disabled-file-ref",
		URL:      fmt.Sprintf("https://upstream.example.invalid/${file:%s}/mcp", secretFile),
		Protocol: "http",
		Enabled:  true,
	}
	resolvedKey := oauth.GenerateServerKey(sc.Name, "https://upstream.example.invalid/team-a/mcp")
	saveLiveToken(t, rt, resolvedKey, sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	clientObj, ok := rt.upstreamManager.GetClient(sc.Name)
	require.True(t, ok)

	disabledCfg := *clientObj.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{
			Name:    sc.Name,
			Present: true,
			Gen:     clientObj.Generation() + 1,
			Config:  &disabledCfg,
			Binding: clientObj.CredentialBinding(),
		},
	})
	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	found := findServer(t, rt, sc.Name)
	require.Equal(t, true, found["authenticated"])

	t.Run("missing file reference does not report old authenticated", func(t *testing.T) {
		require.NoError(t, os.Remove(secretFile))
		found := findServer(t, rt, sc.Name)
		assert.Equal(t, false, found["authenticated"])
		assert.NotEqual(t, string(oauth.OAuthStatusAuthenticated), found["oauth_status"])
	})

	t.Run("rotated file reference does not report old authenticated and keeps remembered key", func(t *testing.T) {
		require.NoError(t, os.WriteFile(secretFile, []byte("team-b"), 0o600))
		found := findServer(t, rt, sc.Name)
		assert.Equal(t, false, found["authenticated"])
		assert.NotEqual(t, string(oauth.OAuthStatusAuthenticated), found["oauth_status"])
		assert.Equal(t, resolvedKey, rt.upstreamManager.OAuthServerKeyForURL(sc.Name, disabledCfg.URL))

		// Writing back the original value matches the retained remembered key again.
		require.NoError(t, os.WriteFile(secretFile, []byte("team-a"), 0o600))
		found = findServer(t, rt, sc.Name)
		assert.Equal(t, true, found["authenticated"])
	})
}

func TestGetAllServers_DisabledEnvReferenceUnsetDoesNotReportOldAuthenticated(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	resolvedKey, _ := referenceURLServer(t, rt, "status-disabled-unset-ref")
	clientObj, ok := rt.upstreamManager.GetClient("status-disabled-unset-ref")
	require.True(t, ok)

	disabledCfg := *clientObj.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{
			Name:    "status-disabled-unset-ref",
			Present: true,
			Gen:     clientObj.Generation() + 1,
			Config:  &disabledCfg,
			Binding: clientObj.CredentialBinding(),
		},
	})
	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	found := findServer(t, rt, "status-disabled-unset-ref")
	require.Equal(t, true, found["authenticated"])

	// Unset the env var while the server stays disabled.
	t.Setenv("TOKEN_KEY_TENANT", "")
	found = findServer(t, rt, "status-disabled-unset-ref")
	assert.Equal(t, false, found["authenticated"],
		"disabled server with unresolvable reference URL must not report authenticated for the old address")
	assert.NotEqual(t, string(oauth.OAuthStatusAuthenticated), found["oauth_status"])
	assert.Equal(t, resolvedKey, rt.upstreamManager.OAuthServerKeyForURL("status-disabled-unset-ref", disabledCfg.URL))
}

// Issue #2477 review point 3: rotating a disabled server's reference URL and
// polling status must not drop the remembered key, so removing the server still
// lets commitForgetRefreshState forget the old key's coordinator state.
func TestCommitForgetRefreshState_DisabledReferenceURLRotatedStillForgetsOldKey(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	const name = "status-rotate-then-remove-ref"
	resolvedKey, _ := referenceURLServer(t, rt, name)
	clientObj, ok := rt.upstreamManager.GetClient(name)
	require.True(t, ok)

	coord := oauth.DefaultRefreshCoordinator()
	t.Cleanup(func() { coord.ForgetServer(resolvedKey) })

	// Seed a transient refresh failure under (resolvedKey, zero binding).
	_, _, _ = coord.Do(context.Background(), oauth.RefreshRequest{
		Key:                  resolvedKey,
		ServerName:           name,
		ObservedRefreshToken: "rt-1",
		Load: func() (*storage.OAuthTokenRecord, error) {
			return &storage.OAuthTokenRecord{
				ServerName:   resolvedKey,
				AccessToken:  "at-1",
				RefreshToken: "rt-1",
			}, nil
		},
		Refresh: func(_ context.Context, _ *storage.OAuthTokenRecord) (*client.Token, error) {
			return nil, errors.New("connection refused")
		},
	})
	_, seeded := coord.TransientRefreshStatus(resolvedKey, commitview.CredentialBinding{})
	require.True(t, seeded, "transient refresh status should be seeded before disable/rotate")

	disabledCfg := *clientObj.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{
			Name:    name,
			Present: true,
			Gen:     clientObj.Generation() + 1,
			Config:  &disabledCfg,
			Binding: clientObj.CredentialBinding(),
		},
	})
	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	// Rotate the referenced value while disabled, then poll both status readers.
	t.Setenv("TOKEN_KEY_TENANT", "team-b")
	found := findServer(t, rt, name)
	assert.Equal(t, false, found["authenticated"])
	assert.Nil(t, rt.HealthRefreshState(name, &disabledCfg))
	assert.Equal(t, resolvedKey, rt.upstreamManager.OAuthServerKeyForURL(name, disabledCfg.URL))

	// Removing the server runs commitForgetRefreshState before AdvanceGenerations drops oauthKeys.
	tx := &CommitTx{
		base: &configsvc.Snapshot{
			Config: &config.Config{
				Servers: []*config.ServerConfig{&disabledCfg},
			},
		},
	}
	rt.commitForgetRefreshState(tx, map[string]storage.PurgeReport{name: {}}, nil)
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{Name: name, Present: false},
	})

	_, stillPresent := coord.TransientRefreshStatus(resolvedKey, commitview.CredentialBinding{})
	assert.False(t, stillPresent, "commitForgetRefreshState must forget coordinator state under the old resolved key")
}

type countingSecretProvider struct {
	inner    secret.Provider
	secretTy string
	calls    atomic.Int32
	val      atomic.Value
}

func (p *countingSecretProvider) CanResolve(secretType string) bool {
	return secretType == p.secretTy
}

func (p *countingSecretProvider) Resolve(ctx context.Context, ref secret.Ref) (string, error) {
	p.calls.Add(1)
	if p.inner != nil {
		return p.inner.Resolve(ctx, ref)
	}
	if v, ok := p.val.Load().(string); ok {
		return v, nil
	}
	return "", errors.New("missing secret")
}

func (p *countingSecretProvider) Store(_ context.Context, _ secret.Ref, _ string) error {
	return errors.New("not supported")
}

func (p *countingSecretProvider) Delete(_ context.Context, _ secret.Ref) error {
	return errors.New("not supported")
}

func (p *countingSecretProvider) List(_ context.Context) ([]secret.Ref, error) {
	return nil, nil
}

func (p *countingSecretProvider) IsAvailable() bool {
	if p.inner != nil {
		return p.inner.IsAvailable()
	}
	return true
}

// Issue #2477 review point 1: status polls must not read ${keyring:} references
// (non-Linux backends can raise OS keychain prompts from background reads).
func TestGetAllServers_DisabledKeyringReferenceURLDoesNotReadKeyring(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	keyringStub := &countingSecretProvider{secretTy: secret.SecretTypeKeyring}
	keyringStub.val.Store("team-a")
	rt.secretResolver.Load().RegisterProvider(secret.SecretTypeKeyring, keyringStub)

	sc := &config.ServerConfig{
		Name:     "status-disabled-keyring-ref",
		URL:      "https://upstream.example.invalid/${keyring:tenant_key}/mcp",
		Protocol: "http",
		Enabled:  true,
	}
	resolvedKey := oauth.GenerateServerKey(sc.Name, "https://upstream.example.invalid/team-a/mcp")
	saveLiveToken(t, rt, resolvedKey, sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	clientObj, ok := rt.upstreamManager.GetClient(sc.Name)
	require.True(t, ok)

	disabledCfg := *clientObj.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{
			Name:    sc.Name,
			Present: true,
			Gen:     clientObj.Generation() + 1,
			Config:  &disabledCfg,
			Binding: clientObj.CredentialBinding(),
		},
	})
	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	keyringStub.calls.Store(0)
	keyringStub.val.Store("team-b")

	found := findServer(t, rt, sc.Name)
	assert.Equal(t, true, found["authenticated"], "keyring-referenced disabled server keeps its remembered key")
	assert.Nil(t, rt.HealthRefreshState(sc.Name, &disabledCfg))
	assert.Equal(t, int32(0), keyringStub.calls.Load(), "status polls must not invoke the keyring provider")
}

// Issue #2477 review point 2: GetAllServers must resolve a disabled reference-URL
// server's key once per list and share it with refresh-health calculation.
func TestGetAllServers_DisabledReferenceURLResolvesOncePerList(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	require.NotNil(t, rt.refreshManager, "refresh manager must be active so refresh health runs during GetAllServers")

	envCounter := &countingSecretProvider{
		inner:    secret.NewEnvProvider(true),
		secretTy: secret.SecretTypeEnv,
	}
	rt.secretResolver.Load().RegisterProvider(secret.SecretTypeEnv, envCounter)

	referenceURLServer(t, rt, "status-disabled-resolve-once")
	clientObj, ok := rt.upstreamManager.GetClient("status-disabled-resolve-once")
	require.True(t, ok)

	disabledCfg := *clientObj.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.AdvanceGenerations([]upstream.GenerationChange{
		{
			Name:    "status-disabled-resolve-once",
			Present: true,
			Gen:     clientObj.Generation() + 1,
			Config:  &disabledCfg,
			Binding: clientObj.CredentialBinding(),
		},
	})
	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	envCounter.calls.Store(0)
	found := findServer(t, rt, "status-disabled-resolve-once")
	assert.Equal(t, true, found["authenticated"])
	assert.Equal(t, int32(1), envCounter.calls.Load(), "GetAllServers should resolve a disabled server's reference URL only once per list")
}
