package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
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
