package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// lockCheckingAuditor fails when a record is written under the service's lock.
type lockCheckingAuditor struct {
	adminRecorder
	t   *testing.T
	svc *RemoteOAuthService
}

func (a *lockCheckingAuditor) AdminAction(ctx context.Context, rec AdminRecord) {
	locker, ok := a.svc.mu.(interface{ TryLock() bool })
	require.True(a.t, ok)
	require.True(a.t, locker.TryLock(), "%s was written under the binding lock", rec.Action)
	a.svc.mu.Unlock()
	a.adminRecorder.AdminAction(ctx, rec)
}

func (h *remoteHarness) audited() *lockCheckingAuditor {
	rec := &lockCheckingAuditor{t: h.t, svc: h.svc}
	h.svc.adminAudit = &adminAuditHolder{}
	h.svc.adminAudit.set(rec)
	return rec
}

func (h *remoteHarness) everyRemoteDoor(client string) {
	h.t.Helper()
	ctx := context.Background()
	_, err := h.svc.CreateClientWith(ctx, h.admin(), client, "", "dot-readonly", RemoteClientOptions{Native: true})
	require.NoError(h.t, err)
	h.signIn(client)
	reg := h.register()
	res, aerr := h.authorize(reg, client)
	require.Nil(h.t, aerr)
	require.NoError(h.t, h.svc.Deny(ctx, h.admin(), res.Handle))
	_, err = h.svc.RebindClient(ctx, h.admin(), client, "dot-readonly")
	require.NoError(h.t, err)
	_, err = h.svc.SetClientNative(ctx, h.admin(), client, false)
	require.NoError(h.t, err)
	n, err := h.svc.RevokeClientLogins(ctx, h.admin(), client)
	require.NoError(h.t, err)
	require.Equal(h.t, 1, n)
	_, err = h.svc.ForgetClient(ctx, h.admin(), client)
	require.NoError(h.t, err)
	_, err = h.svc.CreateClient(ctx, h.admin(), client, "", "dot-readonly")
	require.NoError(h.t, err)
	_, err = h.svc.Reset(ctx)
	require.NoError(h.t, err)
	list, err := h.svc.ListClients()
	require.NoError(h.t, err)
	require.Empty(h.t, list)
}

func TestRemoteOAuthAudit_WrittenAfterTheLock(t *testing.T) {
	h := newRemoteHarness(t)
	rec := h.audited()
	h.everyRemoteDoor("dot")
	var got []string
	for _, r := range rec.recs {
		got = append(got, r.Action)
	}
	require.Equal(t, []string{audit.ActionClientBind, audit.ActionLoginRegister, audit.ActionLoginApprove, audit.ActionLoginIssue,
		audit.ActionLoginRegister, audit.ActionLoginDeny, audit.ActionClientBind,
		audit.ActionLoginRevoke, audit.ActionClientForget, audit.ActionClientBind, audit.ActionClientForget}, got)
}

type noRemoteNameStore struct{ RemoteOAuthStore }

func (noRemoteNameStore) RemoteClientAuditName(string) (string, bool, error) {
	return "", false, errors.New("audit name unavailable")
}

// A client name that cannot be read costs the audit line, never the change.
func TestRemoteOAuthAudit_ChangesWorkWithoutTheName(t *testing.T) {
	h := newRemoteHarness(t)
	rec := h.audited()
	h.svc.store = noRemoteNameStore{h.svc.store}
	failures := audit.BuildFailures()
	h.everyRemoteDoor("dot")
	for _, r := range rec.recs {
		require.Equal(t, audit.ActionLoginRegister, r.Action, "a registration names no client")
	}
	require.Greater(t, audit.BuildFailures(), failures)
}

// The name of a client no administrator is known to have typed stays withheld
// when a remote client takes the id; a remote client's own id is a typed one.
func TestRemoteOAuthAudit_NameOrigin(t *testing.T) {
	h := newRemoteHarness(t)
	earlier, _, err := h.store.ClientAuditName("derived")
	require.NoError(t, err)
	require.NoError(t, h.store.CreateRemoteOAuthClient(storage.RemoteOAuthClient{ClientID: "derived", Profile: "dot-readonly", CreatedAt: h.now()}))
	require.NoError(t, h.store.CreateRemoteOAuthClient(storage.RemoteOAuthClient{ClientID: "typed", Profile: "dot-readonly", CreatedAt: h.now()}))
	ref, explicit, err := h.store.RemoteClientAuditName("derived")
	require.NoError(t, err)
	require.Equal(t, earlier, ref)
	require.False(t, explicit)
	_, explicit, err = h.store.RemoteClientAuditName("typed")
	require.NoError(t, err)
	require.True(t, explicit)
	_, explicit, err = h.store.RemoteClientAuditName("absent")
	require.NoError(t, err)
	require.False(t, explicit)
}

// A replayed refresh token is revoked and recorded after the lock, and stays
// revoked when its client cannot be named.
func TestRemoteOAuthAudit_Replay(t *testing.T) {
	for _, named := range []bool{true, false} {
		h := newRemoteHarness(t)
		ctx := context.Background()
		_, err := h.svc.CreateClient(ctx, h.admin(), "dot", "", "dot-readonly")
		require.NoError(t, err)
		tok, reg := h.signIn("dot")
		rec := h.audited()
		if !named {
			h.svc.store = noRemoteNameStore{h.svc.store}
		}
		next, terr := h.svc.Refresh(ctx, RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
		require.Nil(t, terr)
		require.Empty(t, rec.recs)
		for range 2 {
			_, terr = h.svc.Refresh(ctx, RemoteTokenInput{RefreshToken: tok.RefreshToken, ClientID: reg})
			require.NotNil(t, terr)
		}
		_, terr = h.svc.Refresh(ctx, RemoteTokenInput{RefreshToken: next.RefreshToken, ClientID: reg})
		require.NotNil(t, terr, "the login is revoked")
		if !named {
			require.Empty(t, rec.recs)
			continue
		}
		require.Len(t, rec.recs, 1)
		require.Equal(t, audit.ActionLoginRevoke, rec.recs[0].Action)
		require.Equal(t, loginPolicy(audit.PolicyLoginReplay), rec.recs[0].Decider)
	}
}

type noRemoteCommitStore struct{ RemoteOAuthStore }

func (noRemoteCommitStore) CommitRemoteOAuthGrant(storage.RemoteOAuthGrant, string) error {
	return errors.New("disk full")
}

// Only an exchange that used up the approved code is a login.cancel: one
// refused while the profile is paused leaves the code usable.
func TestRemoteOAuthAudit_ExchangeFailure(t *testing.T) {
	h := newRemoteHarness(t)
	ctx := context.Background()
	_, err := h.svc.CreateClient(ctx, h.admin(), "dot", "", "dot-readonly")
	require.NoError(t, err)
	code, reg := h.approvedCode("dot")
	rec := h.audited()
	in := RemoteTokenInput{Code: code, RedirectURI: remoteRedirectT, ClientID: reg, CodeVerifier: remoteVerifier}
	on := true
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	_, terr := h.svc.Exchange(ctx, in)
	require.NotNil(t, terr)
	require.Empty(t, rec.recs, "nothing changed")
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = &on })

	store := h.svc.store
	h.svc.store = noRemoteCommitStore{store}
	_, terr = h.svc.Exchange(ctx, in)
	require.Equal(t, errTokenServer, terr)
	h.svc.store = store
	_, terr = h.svc.Exchange(ctx, in)
	require.NotNil(t, terr, "the code is used up")
	require.Len(t, rec.recs, 1)
	require.Equal(t, audit.ActionLoginCancel, rec.recs[0].Action)
	require.Equal(t, loginPolicy(audit.PolicyLoginExchange), rec.recs[0].Decider)
}

// Removing a redirect URI from the configuration cancels only the sign-ins
// that use it, and only an approved one is a login.cancel.
func TestRemoteOAuthAudit_RedirectURIRemoved(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "dot", "", "dot-readonly")
	require.NoError(t, err)
	h.approvedCode("dot")
	_, aerr := h.authorize(h.register(), "dot")
	require.Nil(t, aerr)
	h.audited()
	change := func(keep []string) []AdminRecord {
		prev := h.config()
		next := *prev
		ro := *prev.RemoteOAuth
		ro.RedirectURIs = keep
		next.RemoteOAuth = &ro
		out := adminOutbox{}
		release, published := h.svc.beginConfigChange(prev, &next, &out)
		h.cfg = &next
		published()
		release()
		return out.recs
	}
	require.Empty(t, change([]string{remoteRedirectT, "https://other.example.com/cb"}))
	require.Empty(t, change([]string{remoteRedirectT}), "no sign-in used the removed one")
	recs := change([]string{"https://other.example.com/cb"})
	require.Len(t, recs, 1)
	require.Equal(t, audit.ActionLoginCancel, recs[0].Action)
}
