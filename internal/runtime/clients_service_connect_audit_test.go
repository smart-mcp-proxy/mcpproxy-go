package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
)

func takeActions(c *capturingAuditor) []string {
	out := []string{}
	for _, r := range c.take() {
		out = append(out, r.Action)
	}
	return out
}

func auditedClients(s *ClientsService) *capturingAuditor {
	c := &capturingAuditor{}
	s.adminAudit = &adminAuditHolder{}
	s.adminAudit.set(c)
	return c
}

// failRestoreStore lets the forward binding move through and fails every later
// write of a commit.
type failRestoreStore struct {
	ClientCredentialStore
	moved bool
}

func (*failRestoreStore) FinalizeClientCredentialRotation(string) (*auth.AgentToken, error) {
	return nil, errors.New("disk full")
}

func (s *failRestoreStore) UpdateClientCredentialBinding(id, pin, mode string) (before, after *auth.AgentToken, err error) {
	if s.moved {
		return nil, nil, errors.New("disk full")
	}
	s.moved = true
	return s.ClientCredentialStore.UpdateClientCredentialBinding(id, pin, mode)
}

// Spec 133: whatever step a connect stops at, the audit stream holds exactly
// the steps that persisted.
func TestConnectMinter_AuditsEachPersistedStep(t *testing.T) {
	full := connect.CredentialIntent{Profile: strp("full"), ActorKind: "api_key", Surface: "api"}

	t.Run("rotation aborted", func(t *testing.T) {
		h := newSvcHarness(t)
		rec := auditedClients(h.svc)
		h.mint("cursor", "ro", nil)
		require.Equal(t, []string{audit.ActionClientCreate}, takeActions(rec))
		m := h.svc.ConnectMinter()
		issued, err := m.Issue("cursor", full)
		require.NoError(t, err)
		require.Equal(t, []string{audit.ActionClientRotateStage}, takeActions(rec), "written before the config file is")
		require.NoError(t, m.Abort("cursor", full, issued))
		require.Equal(t, []string{audit.ActionClientRotateRollback}, takeActions(rec))
		require.Error(t, m.Abort("cursor", full, issued))
		require.Empty(t, takeActions(rec))
	})

	t.Run("write outcome unknown", func(t *testing.T) {
		h := newSvcHarness(t)
		rec := auditedClients(h.svc)
		m := h.svc.ConnectMinter()
		issued, err := m.Issue("cursor", full)
		require.NoError(t, err)
		m.Release("cursor", issued)
		require.Equal(t, []string{audit.ActionClientCreate}, takeActions(rec))
	})

	t.Run("finalize fails, binding put back", func(t *testing.T) {
		h := newSvcHarness(t)
		h.mint("cursor", "ro", nil)
		rec := auditedClients(h.svc)
		m := h.svc.ConnectMinter()
		issued, err := m.Issue("cursor", full)
		require.NoError(t, err)
		h.svc.store = failFinalizeStore{h.svc.store}
		require.Error(t, m.Commit("cursor", full, issued))
		require.Equal(t, []string{audit.ActionClientRotateStage, audit.ActionClientBind, audit.ActionClientBind}, takeActions(rec))
	})

	t.Run("finalize fails after the caller hung up", func(t *testing.T) {
		h := newSvcHarness(t)
		h.mint("cursor", "ro", nil)
		rec := auditedClients(h.svc)
		m := h.svc.ConnectMinter()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		gone := full
		gone.Context = ctx
		issued, err := m.Issue("cursor", gone)
		require.NoError(t, err)
		before := len(h.changes())
		h.svc.store = failFinalizeStore{h.svc.store}
		require.ErrorContains(t, m.Commit("cursor", gone, issued), "disk full")
		require.Equal(t, []string{audit.ActionClientRotateStage, audit.ActionClientBind, audit.ActionClientBind}, takeActions(rec))
		require.Len(t, h.changes(), before+2, "the move and the restore")
		view, err := h.svc.Get("cursor")
		require.NoError(t, err)
		require.Equal(t, "ro", view.Profile, "the earlier binding is back")
	})

	t.Run("finalize fails and so does the restore", func(t *testing.T) {
		h := newSvcHarness(t)
		h.mint("cursor", "ro", nil)
		rec := auditedClients(h.svc)
		m := h.svc.ConnectMinter()
		issued, err := m.Issue("cursor", full)
		require.NoError(t, err)
		h.svc.store = &failRestoreStore{ClientCredentialStore: h.svc.store}
		require.Error(t, m.Commit("cursor", full, issued))
		require.Equal(t, []string{audit.ActionClientRotateStage, audit.ActionClientBind}, takeActions(rec), "the move stands")
	})

	// The replaced record was revoked and no login uses its binding, so putting
	// it back on the tombstone changes nobody's access.
	t.Run("fresh mint over a revoked key aborted", func(t *testing.T) {
		h := newSvcHarness(t)
		h.mint("cursor", "ro", nil)
		_, err := h.sm.ForgetClientCredential("cursor")
		require.NoError(t, err)
		rec := auditedClients(h.svc)
		m := h.svc.ConnectMinter()
		issued, err := m.Issue("cursor", full)
		require.NoError(t, err)
		require.NoError(t, m.Abort("cursor", full, issued))
		require.Equal(t, []string{audit.ActionClientCreate, audit.ActionClientKeyRevoke}, takeActions(rec))
	})
}

func TestConnectRollback_AuditsTheRestoredBinding(t *testing.T) {
	fx, m, issued := rollbackFixture(t)
	rec := auditedClients(fx.clients)
	require.NoError(t, m.Abort("cursor", connect.CredentialIntent{}, issued))
	require.Equal(t, []string{audit.ActionClientKeyRevoke, audit.ActionClientBind}, takeActions(rec))

	fx, m, issued = rollbackFixture(t)
	rec = auditedClients(fx.clients)
	fx.guard = StrictOfflineBindingGuard{}
	fx.cfg.RequireMCPAuth = false
	require.NoError(t, m.Abort("cursor", connect.CredentialIntent{}, issued))
	require.Equal(t, []string{audit.ActionClientKeyRevoke}, takeActions(rec), "the guard refused the restore")
}

type failForgetStore struct{ ClientCredentialStore }

func (failForgetStore) ForgetClientCredentialRestoringPrior(string) (*auth.AgentToken, error) {
	return nil, errors.New("disk full")
}

// An undo cancels approved sign-ins first. They stay cancelled, and recorded,
// when the key itself could not be revoked.
func TestConnectUndo_AuditsCancelledSignInsWhenTheRevokeFails(t *testing.T) {
	h := newSvcHarness(t)
	h.mint("cursor", "ro", nil)
	rec := auditedClients(h.svc)
	h.svc.cancelLogins = func(string) []AdminRecord {
		return []AdminRecord{{Action: audit.ActionLoginCancel}}
	}
	h.svc.store = failForgetStore{h.svc.store}
	_, err := h.svc.ConnectMinter().ForgetUnheld("cursor", "", connect.CredentialIntent{})
	require.Error(t, err)
	require.Equal(t, []string{audit.ActionLoginCancel}, takeActions(rec))
}
