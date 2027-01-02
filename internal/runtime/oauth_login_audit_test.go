package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

type adminRecorder struct{ recs []AdminRecord }

func (r *adminRecorder) AdminAction(_ context.Context, rec AdminRecord) { r.recs = append(r.recs, rec) }

// An approval that a cancellation overtakes before Approve's final check was
// still made: it keeps its record although Approve answers with an error.
func TestOAuthApprove_RecordedWhenCancelledBeforeTheFinalCheck(t *testing.T) {
	fx := newOAuthFx(t)
	rec := &adminRecorder{}
	fx.svc.adminAudit = &adminAuditHolder{}
	fx.svc.adminAudit.set(rec)
	id := fx.authorize(fx.register(), "")
	rec.recs = nil // the registration's own record
	var cancelled []AdminRecord
	fx.svc.testHookApproveAfterStore = func() { cancelled = fx.svc.CancelForClient("box") }
	_, err := fx.svc.Approve(fx.ctx(), id, ApprovalChoice{
		Client: ClientChoice{New: &NewClientChoice{ID: "box"}}, Profile: oauthStrp("ro")})
	require.ErrorIs(t, err, ErrOAuthRequestNotFound)
	require.Len(t, rec.recs, 1)
	require.Equal(t, audit.ActionLoginApprove, rec.recs[0].Action)
	require.Len(t, cancelled, 1)
	require.Equal(t, audit.ActionLoginCancel, cancelled[0].Action)
	require.Equal(t, rec.recs[0].Target, cancelled[0].Target)
	require.Empty(t, fx.changeRows("approve"), "the activity row is not written for a lost approval")
}

type noAuditNameStore struct{ OAuthLoginStore }

func (noAuditNameStore) ClientAuditName(string) (string, bool, error) {
	return "", false, errors.New("audit name unavailable")
}

// A client name that cannot be read costs the audit line, never the login or
// the revoke of a replayed one.
func TestOAuthTokenEndpoint_WorksWithoutTheClientsAuditName(t *testing.T) {
	fx := newOAuthFx(t)
	rec := &adminRecorder{}
	reg := fx.register()
	redirect, err := fx.svc.Approve(fx.ctx(), fx.authorize(reg, ""), ApprovalChoice{
		Client: ClientChoice{New: &NewClientChoice{ID: "box"}}, Profile: oauthStrp("ro")})
	require.NoError(t, err)
	fx.svc.store = noAuditNameStore{fx.svc.store}
	fx.svc.adminAudit = &adminAuditHolder{}
	fx.svc.adminAudit.set(rec)
	in := fx.tokenInput(reg, oauthCodeOf(t, redirect))
	failures := audit.BuildFailures()
	_, terr := fx.svc.Exchange(context.Background(), in)
	require.Nil(t, terr)
	_, terr = fx.svc.Exchange(context.Background(), in)
	require.NotNil(t, terr)
	grants, err := fx.svc.ListGrants("box")
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.True(t, grants[0].Revoked, "the replayed login is revoked")
	require.Empty(t, rec.recs)
	require.Equal(t, failures+2, audit.BuildFailures())
}

type failingRegistrationStore struct{ OAuthLoginStore }

func (failingRegistrationStore) CreateOAuthRegistration(storage.OAuthRegistration) error {
	return errors.New("disk full")
}

// Only a stored registration is recorded.
func TestOAuthRegister_RecordedOnlyWhenStored(t *testing.T) {
	fx := newOAuthFx(t)
	rec := &adminRecorder{}
	fx.svc.adminAudit = &adminAuditHolder{}
	fx.svc.adminAudit.set(rec)
	req := mcplogin.RegistrationRequest{RedirectURIs: []string{oauthTestRedirect}, ClientName: "x"}
	store := fx.svc.store
	fx.svc.store = failingRegistrationStore{store}
	_, rerr, err := fx.svc.Register(context.Background(), req)
	require.Nil(t, rerr)
	require.Error(t, err)
	require.Empty(t, rec.recs)

	fx.svc.store = store
	_, rerr, err = fx.svc.Register(context.Background(), req)
	require.Nil(t, rerr)
	require.NoError(t, err)
	require.Len(t, rec.recs, 1)
	require.Equal(t, audit.ActionLoginRegister, rec.recs[0].Action)
}
