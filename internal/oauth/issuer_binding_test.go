package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tokenseal"
)

func bindingOf(issuer, target string, src IssuerSource) storage.OAuthIssuerBinding {
	return storage.OAuthIssuerBinding{Issuer: issuer, Target: target, Source: string(src)}
}

// data-model.md "Binding": what each kind of snapshot binds a row to.
func TestSnapshot_Binding(t *testing.T) {
	const pathDoc = "/.well-known/oauth-authorization-server/mcp"
	const originDoc = "/.well-known/oauth-authorization-server"
	for name, tc := range map[string]struct {
		setup func(f *resolverFixture) *config.OAuthConfig
		want  func(f *resolverFixture) storage.OAuthIssuerBinding
	}{
		"PRM names the server": {
			func(f *resolverFixture) *config.OAuthConfig {
				f.prmAS.Store(f.srv.URL + "/tenant")
				f.bodies["/.well-known/oauth-authorization-server/tenant"] = f.doc(f.srv.URL + "/tenant")
				return nil
			},
			func(f *resolverFixture) storage.OAuthIssuerBinding {
				return bindingOf(f.srv.URL+"/tenant", f.srv.URL+"/tenant", IssuerSourceDiscovered)
			}},
		"no PRM, path form": {
			func(f *resolverFixture) *config.OAuthConfig { f.bodies[pathDoc] = f.doc(f.srv.URL); return nil },
			func(f *resolverFixture) storage.OAuthIssuerBinding {
				return bindingOf(f.srv.URL, f.srv.URL+"/mcp", IssuerSourceDiscovered)
			}},
		"no PRM, origin form": {
			func(f *resolverFixture) *config.OAuthConfig { f.bodies[originDoc] = f.doc(f.srv.URL); return nil },
			func(f *resolverFixture) storage.OAuthIssuerBinding {
				return bindingOf(f.srv.URL, f.srv.URL, IssuerSourceDiscovered)
			}},
		"configured": {
			func(f *resolverFixture) *config.OAuthConfig {
				f.bodies["/meta"] = f.doc("https://declared.example/t")
				return &config.OAuthConfig{AuthServerMetadataURL: f.srv.URL + "/meta"}
			},
			func(f *resolverFixture) storage.OAuthIssuerBinding {
				return bindingOf("https://declared.example/t", f.srv.URL+"/meta", IssuerSourceConfigured)
			}},
		"fallback": {
			func(*resolverFixture) *config.OAuthConfig { return nil },
			func(f *resolverFixture) storage.OAuthIssuerBinding {
				return bindingOf(f.srv.URL, f.srv.URL, IssuerSourceFallback)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResolverFixture(t)
			var o *config.OAuthConfig
			f.set(func() { o = tc.setup(f) })
			h, _, snap := f.handler(t, "bind-"+strings.ReplaceAll(strings.ReplaceAll(name, " ", "-"), ",", ""), o)
			_, err := h.GetServerMetadata(context.Background())
			require.NoError(t, err)
			require.NotNil(t, snap())
			assert.Equal(t, tc.want(f), snap().Binding())
		})
	}
}

// With both endpoints set by the operator the binding must not depend on
// whether a metadata document could be fetched, or an outage would look like a
// change of authorization server.
func TestSnapshot_Binding_BothOverridesDoNotFlipOnOutage(t *testing.T) {
	bindings := map[bool]storage.OAuthIssuerBinding{}
	for _, up := range []bool{true, false} {
		f := newResolverFixture(t)
		const path = "/.well-known/oauth-authorization-server"
		f.set(func() {
			if up {
				f.bodies[path] = f.doc(f.srv.URL)
			} else {
				f.status[path] = http.StatusBadGateway
			}
		})
		h, _, snap := f.handler(t, "bind-overrides", &config.OAuthConfig{
			AuthorizationEndpoint: "https://as.example/authorize", TokenEndpoint: "https://as.example/token"})
		_, err := h.GetServerMetadata(context.Background())
		require.NoError(t, err)
		bindings[up] = snap().Binding()
	}
	assert.Equal(t, bindingOf("https://as.example", "https://as.example", IssuerSourceSynthetic), bindings[true])
	assert.Equal(t, bindings[true], bindings[false])
}

// FR-013: target and source class always count, the issuer only in strict
// mode; one trailing slash never does.
func TestBindingMatches(t *testing.T) {
	a := bindingOf("https://a.example", "https://a.example", IssuerSourceDiscovered)
	for _, tc := range []struct {
		name                string
		cur                 storage.OAuthIssuerBinding
		strict, skip, equal bool
	}{
		{"same", a, true, true, true},
		{"trailing slash", bindingOf("https://a.example/", "https://a.example/", IssuerSourceDiscovered), true, true, true},
		{"other issuer, same target", bindingOf("https://b.example", "https://a.example", IssuerSourceDiscovered), false, true, false},
		{"other target", bindingOf("https://a.example", "https://b.example", IssuerSourceDiscovered), false, false, false},
		{"configured, same values", bindingOf("https://a.example", "https://a.example", IssuerSourceConfigured), true, true, true},
		{"fallback, same values", bindingOf("https://a.example", "https://a.example", IssuerSourceFallback), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pair := range [][2]storage.OAuthIssuerBinding{{a, tc.cur}, {tc.cur, a}} {
				assert.Equal(t, tc.strict, BindingMatches(pair[0], pair[1], false), "strict")
				assert.Equal(t, tc.skip, BindingMatches(pair[0], pair[1], true), "skip")
				assert.Equal(t, tc.equal, BindingEqual(pair[0], pair[1]), "equal")
			}
		})
	}
}

type boundFixture struct {
	db   *storage.BoltDB
	key  string
	name string
}

func newBoundFixture(t *testing.T, mutate func(*storage.OAuthTokenRecord)) *boundFixture {
	t.Helper()
	f := &boundFixture{db: newTestBolt(t), name: "ensure-bound"}
	f.key = GenerateServerKey(f.name, "https://mcp.example/mcp")
	rec := &storage.OAuthTokenRecord{ServerName: f.key, DisplayName: f.name, AccessToken: "at", RefreshToken: "rt", ClientID: "cid", ExpiresAt: time.Now().Add(-time.Minute)}
	if mutate != nil {
		mutate(rec)
	}
	require.NoError(t, f.db.SaveOAuthToken(rec))
	return f
}

func (f *boundFixture) load(t *testing.T) *storage.OAuthTokenRecord {
	t.Helper()
	rec, err := f.db.GetOAuthToken(f.key)
	require.NoError(t, err)
	return rec
}

func (f *boundFixture) ensure(rec *storage.OAuthTokenRecord, c IssuerCheck) error {
	return EnsureBound(f.db, f.key, f.name, commitview.CredentialBinding{}, rec, c)
}

var (
	bindA = bindingOf("https://as-a.example/tenant-a", "https://as-a.example/tenant-a", IssuerSourceDiscovered)
	bindB = bindingOf("https://as-b.example/tenant-b", "https://as-b.example/tenant-b", IssuerSourceDiscovered)
)

// FR-011: the first use binds the row, and the caller continues from the
// committed row, so its own write never looks like someone else's.
func TestEnsureBound_LegacyRowBindsOnFirstUse(t *testing.T) {
	f := newBoundFixture(t, nil)
	rec := f.load(t)
	before := rec.Revision
	require.NoError(t, f.ensure(rec, IssuerCheck{Current: bindA}))
	stored := f.load(t)
	got, err := stored.IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, bindA, got)
	assert.Equal(t, stored.Revision, rec.Revision, "the caller holds the committed revision")
	assert.NotEqual(t, before, rec.Revision)

	require.NoError(t, f.ensure(rec, IssuerCheck{Current: bindA}))
	assert.Equal(t, stored.Revision, f.load(t).Revision, "a bound row is not written again")
}

func TestEnsureBound_OtherServerRefused(t *testing.T) {
	f := newBoundFixture(t, nil)
	require.NoError(t, f.ensure(f.load(t), IssuerCheck{Current: bindA}))

	rec := f.load(t)
	err := f.ensure(rec, IssuerCheck{Current: bindB})
	var changed *IssuerChangedError
	require.ErrorAs(t, err, &changed)
	assert.True(t, RefreshWasNotSent(err))
	assert.Equal(t, diagnostics.OAuthIssuerChanged, diagnostics.Classify(err, diagnostics.ClassifierHints{}))
	assert.Equal(t, diagnostics.OAuthIssuerChanged, diagnostics.Classify(errors.New(ScrubRefreshError(err).Error()), diagnostics.ClassifierHints{}), "the text alone classifies")
	assert.Contains(t, err.Error(), "https://as-a.example → https://as-b.example")
	assert.NotContains(t, err.Error(), "tenant", "issuers are shown as origins only")
	assert.Contains(t, err.Error(), "Sign in again")
	got, _ := f.load(t).IssuerBinding()
	assert.Equal(t, bindA, got, "the stored binding is kept")

	err = f.ensure(rec, IssuerCheck{Current: bindB, Secrets: storage.OAuthStaticSecrets{Values: []string{"s"}}})
	require.ErrorAs(t, err, &changed)
	assert.NotContains(t, err.Error(), "Sign in again")
	assert.Contains(t, err.Error(), "client credentials")
}

// Two issuers on one host would print the same origin twice.
func TestIssuerChangedError_SameOrigin(t *testing.T) {
	err := newIssuerChangedError(bindingOf("https://as.example/a", "https://as.example/a", IssuerSourceDiscovered), bindingOf("https://as.example/b", "https://as.example/b", IssuerSourceDiscovered), false)
	assert.NotContains(t, err.Error(), "→")
	assert.Equal(t, 1, strings.Count(err.Error(), "https://as.example"))
}

// An unclear discovery (a failing metadata URL) cannot prove that the server
// changed: nothing is sent, and it is not reported as a change.
func TestEnsureBound_ProvisionalMismatchIsTransient(t *testing.T) {
	f := newBoundFixture(t, nil)
	require.NoError(t, f.ensure(f.load(t), IssuerCheck{Current: bindA}))
	err := f.ensure(f.load(t), IssuerCheck{Current: bindB, Provisional: true})
	require.Error(t, err)
	var changed *IssuerChangedError
	assert.False(t, errors.As(err, &changed))
	assert.True(t, RefreshWasNotSent(err))
	assert.False(t, errIsTerminal(err))
	require.NoError(t, f.ensure(f.load(t), IssuerCheck{Current: bindA, Provisional: true}))
}

// A lost commit is settled against the row that won, never the one read.
func TestEnsureBound_LostRace(t *testing.T) {
	for name, tc := range map[string]struct {
		winner storage.OAuthIssuerBinding
		ok     bool
	}{"same server": {bindA, true}, "other server": {bindB, false}} {
		t.Run(name, func(t *testing.T) {
			f := newBoundFixture(t, nil)
			stale := f.load(t)
			require.NoError(t, f.ensure(f.load(t), IssuerCheck{Current: tc.winner}))
			err := f.ensure(stale, IssuerCheck{Current: bindA})
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, f.load(t).Revision, stale.Revision)
				return
			}
			var changed *IssuerChangedError
			require.ErrorAs(t, err, &changed)
		})
	}
	t.Run("new grant", func(t *testing.T) {
		f := newBoundFixture(t, nil)
		stale := f.load(t)
		require.NoError(t, f.db.UpdateOAuthToken(f.key, func(r *storage.OAuthTokenRecord) error { r.RefreshToken = "rt-new"; return nil }))
		err := f.ensure(stale, IssuerCheck{Current: bindA})
		require.Error(t, err, "the refresh token that was read is no longer the stored one")
		assert.True(t, RefreshWasNotSent(err))
		assert.False(t, errIsTerminal(err))
	})
}

func TestEnsureBound_SkipKeepsTheStoredBinding(t *testing.T) {
	f := newBoundFixture(t, nil)
	require.NoError(t, f.ensure(f.load(t), IssuerCheck{Current: bindA}))
	other := bindA
	other.Issuer = "https://elsewhere.example"
	require.NoError(t, f.ensure(f.load(t), IssuerCheck{Current: other, Skip: true}))
	got, _ := f.load(t).IssuerBinding()
	assert.Equal(t, bindA, got)
	var changed *IssuerChangedError
	require.ErrorAs(t, f.ensure(f.load(t), IssuerCheck{Current: other}), &changed, "strict again")
}

// FR-011, FR-011a: a corrupt binding, or a row too large to be sealed with
// one, needs a new sign-in. Nothing is sent and the row stays as it is.
func TestEnsureBound_UnusableRowAsksForANewSignIn(t *testing.T) {
	for name, mutate := range map[string]func(*storage.OAuthTokenRecord){
		"partial binding": func(r *storage.OAuthTokenRecord) { r.Issuer = "https://as-a.example" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoundFixture(t, mutate)
			rev := f.load(t).Revision
			err := f.ensure(f.load(t), IssuerCheck{Current: bindA})
			require.Error(t, err)
			assert.True(t, RefreshWasNotSent(err))
			assert.True(t, errIsTerminal(err))
			assert.Equal(t, diagnostics.OAuthReauthRequired, diagnostics.Classify(errors.New(err.Error()), diagnostics.ClassifierHints{}))
			assert.Equal(t, rev, f.load(t).Revision)
		})
	}
	t.Run("over the seal limit", func(t *testing.T) {
		db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar(), storage.WithOAuthTokenKey(spec123TestKey(t)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		rec := &storage.OAuthTokenRecord{ServerName: "k", DisplayName: "s", RefreshToken: "rt"}
		size, err := json.Marshal(rec)
		require.NoError(t, err)
		rec.AccessToken = strings.Repeat("x", tokenseal.MaxPlaintextLen-len(size)-80)
		require.NoError(t, db.SaveOAuthToken(rec))
		err = EnsureBound(db, "k", "s", commitview.CredentialBinding{}, rec, IssuerCheck{Current: bindA})
		require.Error(t, err)
		assert.True(t, RefreshWasNotSent(err))
		assert.True(t, errIsTerminal(err))
		assert.Less(t, len(err.Error()), 300)
	})
}

// Plan D4: an issuer change is settled per attempt. It is neither latched nor
// cooled down, so the next attempt works once the bound server is back.
func TestRefreshCoordinator_IssuerChangeIsNotRemembered(t *testing.T) {
	for _, trigger := range []RefreshTrigger{RefreshTriggerReactive, RefreshTriggerProactive} {
		f := newCoordFixture(t, "cid")
		c := newTestCoordinator()
		f.mu.Lock()
		f.failErr = MarkRefreshNotSent(newIssuerChangedError(bindA, bindB, false))
		f.mu.Unlock()
		var told []RefreshOutcome
		c.SetCompletionHook(func(o RefreshOutcome) { told = append(told, o) })
		_, _, err := c.Do(context.Background(), f.req(trigger, "rt-0"))
		require.Len(t, told, 1, "the refresh manager learns the reason")
		assert.True(t, told[0].Class.IsTerminal())
		var changed *IssuerChangedError
		require.ErrorAs(t, err, &changed)
		f.mu.Lock()
		f.failErr = nil
		f.mu.Unlock()
		tok, _, err := c.Do(context.Background(), f.req(trigger, "rt-0"))
		require.NoError(t, err, "%s: recovers at once", trigger)
		assert.NotEmpty(t, tok.AccessToken)
	}
}

// Plan D4: the still-valid access token is served when a refresh fails for a
// passing reason, never when the server it belongs to was replaced.
func TestGetToken_ReactiveRefreshFindsIssuerChange_StillValidTokenNotServed(t *testing.T) {
	db := newTestBolt(t)
	const name, url = "issuer-change-valid", "https://issuer-change-valid.example/mcp"
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{ServerName: GenerateServerKey(name, url), DisplayName: name,
		AccessToken: "at", RefreshToken: "rt", ClientID: "cid", ExpiresAt: time.Now().Add(time.Hour)}))
	rec, err := db.GetOAuthToken(GenerateServerKey(name, url))
	require.NoError(t, err)
	for _, tc := range []struct {
		err    error
		served bool
	}{
		{MarkRefreshNotSent(newIssuerChangedError(bindA, bindB, false)), false},
		{MarkRefreshNotSent(errors.New("metadata unavailable")), true},
	} {
		store := NewPersistentTokenStore(name, url, db).(*PersistentTokenStore)
		// Inside the refresh margin, and still valid.
		store.now = func() time.Time { return rec.ExpiresAt.Add(-time.Minute) }
		require.True(t, BindRefresher(store, RefreshBinding{Refresh: func(context.Context, *storage.OAuthTokenRecord) (*client.Token, error) { return nil, tc.err }}))
		tok, err := store.GetToken(context.Background())
		if tc.served {
			require.NoError(t, err)
			assert.Equal(t, "at", tok.AccessToken)
			continue
		}
		var changed *IssuerChangedError
		require.ErrorAs(t, err, &changed)
		assert.ErrorIs(t, err, transport.ErrOAuthAuthorizationRequired)
		assert.NotErrorIs(t, err, ErrTokenRefreshTransient)
	}
}

// A login writes the server it was made with, and whether its response was
// confirmed by iss, in the same write as the token.
func TestSaveToken_LoginStoresItsIssuer(t *testing.T) {
	db := newTestBolt(t)
	const name, url = "login-binds", "https://login-binds.example/mcp"
	key := GenerateServerKey(name, url)
	store := NewPersistentTokenStore(name, url, db)
	save := func(ctx context.Context, rt string) *storage.OAuthTokenRecord {
		require.NoError(t, store.SaveToken(ctx, &client.Token{AccessToken: "at-" + rt, RefreshToken: rt, ExpiresAt: time.Now().Add(time.Hour)}))
		rec, err := db.GetOAuthToken(key)
		require.NoError(t, err)
		return rec
	}
	withA := WithLoginIssuer(WithLoginClient(context.Background(), LoginClient{ClientID: "client-a", ClientSecret: "secret-a"}), bindA, true)
	rec := save(withA, "rt-1")
	got, err := rec.IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, bindA, got)
	assert.True(t, rec.MixUpProtected)

	// A login whose client id comes from oauth.extra_params stores no
	// registration. The one of another server must not pass for the new one's.
	rec = save(WithLoginIssuer(context.Background(), bindB, false), "rt-2")
	got, err = rec.IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, bindB, got)
	assert.False(t, rec.MixUpProtected)
	assert.Empty(t, rec.ClientID)
	assert.Empty(t, rec.ClientSecret)
}

// "Sign in again" must work: the registration made with another server is not
// offered to this one, so the login registers a new client.
func TestCreateOAuthConfig_ForeignRegistrationNotLoaded(t *testing.T) {
	for name, tc := range map[string]struct {
		binding func(f *resolverFixture) storage.OAuthIssuerBinding
		loaded  bool
	}{
		"bound here": {func(f *resolverFixture) storage.OAuthIssuerBinding {
			return bindingOf(f.srv.URL, f.srv.URL, IssuerSourceDiscovered)
		}, true},
		"unbound":         {func(*resolverFixture) storage.OAuthIssuerBinding { return storage.OAuthIssuerBinding{} }, true},
		"bound elsewhere": {func(*resolverFixture) storage.OAuthIssuerBinding { return bindA }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResolverFixture(t)
			f.set(func() { f.bodies["/.well-known/oauth-authorization-server"] = f.doc(f.srv.URL) })
			server := "foreign-reg-" + strings.ReplaceAll(name, " ", "-")
			stopCallbackServer(t, server)
			db := newTestBolt(t)
			b := tc.binding(f)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			port := ln.Addr().(*net.TCPAddr).Port
			require.NoError(t, ln.Close())
			require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{ServerName: GenerateServerKey(server, f.srv.URL+"/mcp"), DisplayName: server,
				AccessToken: "at", RefreshToken: "rt", ClientID: "stored", ClientSecret: "stored-secret", CallbackPort: port, Issuer: b.Issuer, DiscoveryTarget: b.Target, IssuerSource: b.Source}))
			cfg, err := createOAuthConfigInternal(defaultEnv(), &config.ServerConfig{Name: server, URL: f.srv.URL + "/mcp"}, db, nil, zap.NewNop())
			require.NoError(t, err)
			if tc.loaded {
				assert.Equal(t, "stored", cfg.ClientID)
				return
			}
			assert.Empty(t, cfg.ClientID)
			assert.Empty(t, cfg.ClientSecret)
		})
	}
}

// The access token goes to the MCP server, so metadata that is only partly
// available neither stops it nor decides where an unbound row belongs.
func TestAccessTokenAllowed_ProvisionalMetadata(t *testing.T) {
	for name, tc := range map[string]struct {
		stored, cur storage.OAuthIssuerBinding
		provisional bool
		ok          bool
		after       storage.OAuthIssuerBinding
	}{
		"unbound, provisional":   {storage.OAuthIssuerBinding{}, bindA, true, true, storage.OAuthIssuerBinding{}},
		"elsewhere, provisional": {bindB, bindA, true, true, bindB},
		"unbound":                {storage.OAuthIssuerBinding{}, bindA, false, true, bindA},
		"elsewhere":              {bindB, bindA, false, false, bindB},
	} {
		t.Run(name, func(t *testing.T) {
			db := newTestBolt(t)
			require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{ServerName: "k", DisplayName: "s", AccessToken: "at",
				Issuer: tc.stored.Issuer, DiscoveryTarget: tc.stored.Target, IssuerSource: tc.stored.Source}))
			rec, err := db.GetOAuthToken("k")
			require.NoError(t, err)
			err = AccessTokenAllowed(db, "k", "s", commitview.CredentialBinding{}, rec, IssuerCheck{Current: tc.cur, Provisional: tc.provisional})
			assert.Equal(t, tc.ok, err == nil)
			assert.Equal(t, !tc.ok, SignInRefused(err) != nil)
			now, err := db.GetOAuthToken("k")
			require.NoError(t, err)
			got, err := now.IssuerBinding()
			require.NoError(t, err)
			assert.Equal(t, tc.after, got)
		})
	}
}

// What GetToken does with each answer of the check.
func TestGetToken_CheckOutcomes(t *testing.T) {
	const url = "https://check-outcomes.example/mcp"
	setup := func(t *testing.T, left time.Duration) (*PersistentTokenStore, *storage.BoltDB, string) {
		name := strings.ReplaceAll(strings.ToLower(t.Name()), "/", "-")
		db, key := newTestBolt(t), GenerateServerKey(name, url)
		require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{ServerName: key, DisplayName: name,
			AccessToken: "at", RefreshToken: "rt", ClientID: "cid", ExpiresAt: time.Now().Add(left)}))
		return NewPersistentTokenStore(name, url, db).(*PersistentTokenStore), db, key
	}
	noRefresh := func(context.Context, *storage.OAuthTokenRecord) (*client.Token, error) {
		return nil, errors.New("no refresh is due")
	}
	t.Run("a passing error keeps the stored token", func(t *testing.T) {
		store, _, _ := setup(t, time.Hour)
		checked := false
		require.True(t, BindRefresher(store, RefreshBinding{Refresh: noRefresh, Check: func(*storage.OAuthTokenRecord) error { checked = true; return errors.New("disk full") }}))
		tok, err := store.GetToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "at", tok.AccessToken)
		assert.True(t, checked)
	})
	t.Run("a token that was replaced meanwhile is not served", func(t *testing.T) {
		store, db, key := setup(t, time.Hour)
		require.True(t, BindRefresher(store, RefreshBinding{Refresh: noRefresh, Check: func(*storage.OAuthTokenRecord) error {
			require.NoError(t, db.UpdateOAuthToken(key, func(rec *storage.OAuthTokenRecord) error { rec.AccessToken = "at-2"; return nil }))
			return errors.New("replaced")
		}}))
		_, err := store.GetToken(context.Background())
		assert.ErrorIs(t, err, ErrTokenRefreshTransient)
	})
	// Each case: a refresh runs, and the row changes before its token is used.
	const invalidGrant = "invalid_grant"
	for name, tc := range map[string]struct {
		left     time.Duration
		fails    string                                     // the refresh's own outcome, "" for success
		during   func(rec *storage.OAuthTokenRecord)        // someone else's write while it runs
		after    func(db *storage.BoltDB, key string) error // and after it returned
		failErr  error                                      // what the refresh fails with instead
		reload   bool                                       // the check finds a newer row
		refuseAt string                                     // the access token the check refuses
		from     int                                        // from this check on
		want     error
		token    string
	}{
		"the token found stored is checked": {left: -time.Minute, refuseAt: "at-b",
			during: signedInElsewhere, want: transport.ErrOAuthAuthorizationRequired},
		"the token found stored, then signed out": {left: -time.Minute, refuseAt: "at-b",
			during: signedInElsewhere, after: func(db *storage.BoltDB, key string) error { return db.DeleteOAuthToken(key) }, want: ErrTokenRefreshTransient},
		"the check reloaded another token": {left: -time.Minute, reload: true, want: ErrTokenRefreshTransient},
		"refresh found the sign-in unusable": {left: time.Minute, failErr: errIncompleteBinding(),
			want: transport.ErrOAuthAuthorizationRequired},
		"refresh failed, token still good": {left: time.Minute, fails: invalidGrant, token: "at"},
		"refresh failed, sign-in refused meanwhile": {left: time.Minute, fails: invalidGrant, refuseAt: "at", from: 2,
			want: transport.ErrOAuthAuthorizationRequired},
	} {
		t.Run(name, func(t *testing.T) {
			store, db, key := setup(t, time.Hour)
			rec, err := db.GetOAuthToken(key)
			require.NoError(t, err)
			clock := rec.ExpiresAt.Add(-tc.left)
			store.now = func() time.Time { return clock }
			checks := 0
			require.True(t, BindRefresher(store, RefreshBinding{
				Check: func(rec *storage.OAuthTokenRecord) error {
					checks++
					if tc.reload && rec.AccessToken == "at-2" {
						rec.AccessToken = "at-3"
					}
					if rec.AccessToken == tc.refuseAt && checks >= tc.from {
						return newIssuerChangedError(bindB, bindA, false)
					}
					return nil
				},
				Refresh: func(context.Context, *storage.OAuthTokenRecord) (*client.Token, error) {
					if tc.during != nil {
						assert.NoError(t, db.UpdateOAuthToken(key, func(rec *storage.OAuthTokenRecord) error { tc.during(rec); return nil }))
					}
					if tc.failErr != nil {
						return nil, tc.failErr
					}
					if tc.fails != "" {
						return nil, &RefreshFailure{Class: RefreshClassInvalidGrant, Message: tc.fails}
					}
					tok := &client.Token{AccessToken: "at-2", RefreshToken: "rt-2", ExpiresAt: time.Now().Add(time.Hour)}
					if tc.during != nil {
						return tok, nil
					}
					return tok, store.SaveToken(context.Background(), tok)
				},
			}))
			if tc.after != nil {
				loads := store.storage
				afterRefreshFlightHook = func() { assert.NoError(t, tc.after(loads, key)) }
				t.Cleanup(func() { afterRefreshFlightHook = nil })
			}
			for range 2 { // the second time the failure is remembered
				tok, err := store.GetToken(context.Background())
				if tc.want != nil {
					require.ErrorIs(t, err, tc.want)
					if tc.failErr != nil {
						continue
					}
					break
				}
				require.NoError(t, err)
				assert.Equal(t, tc.token, tok.AccessToken)
			}
		})
	}
}

func signedInElsewhere(rec *storage.OAuthTokenRecord) {
	rec.AccessToken, rec.RefreshToken, rec.ExpiresAt = "at-b", "rt-b", time.Now().Add(time.Hour)
}
