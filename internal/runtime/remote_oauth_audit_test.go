package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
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
	require.Equal(t, []string{audit.ActionClientBind, audit.ActionLoginApprove, audit.ActionLoginDeny, audit.ActionClientBind,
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
	require.Empty(t, rec.recs)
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
