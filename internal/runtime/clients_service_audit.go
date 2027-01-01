package runtime

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// clients_service_audit.go — Spec 133 PR-1b: the admin_action records of a
// client's API key and browser logins. Each is built from the record the storage transaction
// reported, never from the request.

// recordClientEffect adds one committed client-credential effect to out.
func (s *ClientsService) recordClientEffect(out *adminOutbox, action string, rec *auth.AgentToken, changes []audit.Change) {
	if !s.adminAudit.active() || rec == nil {
		return
	}
	if rec.ClientAudit == nil || !auth.ValidAuditRef(rec.AuditRef) {
		// A store that cannot report the client's stored ref: inventing one
		// would name the same client differently on every line.
		audit.NoteBuildFailure()
		s.logger.Warn("audit: client record has no stored audit ref; admin_action line not written", zap.String("action", action))
		return
	}
	out.add(AdminRecord{
		At: rec.CommittedAt, Action: action, Changes: changes,
		Target: audit.ClientTarget(rec.ClientID, rec.AuditRef, rec.ClientAudit.IDExplicit),
	})
}

func (s *ClientsService) recordClientCreate(out *adminOutbox, rec *auth.AgentToken) {
	changes := []audit.Change{
		audit.Literal(audit.FieldTokenPrefix, nil, audit.TokenPrefix(rec.TokenPrefix)),
		audit.Literal(audit.Path("created_at"), nil, audit.Timestamp(rec.CreatedAt)),
		audit.Literal(audit.Path("revoked"), nil, audit.Bool(false)),
		audit.Literal(audit.FieldExpiresAt, nil, audit.Timestamp(rec.ExpiresAt)),
		audit.AllServersGrantedAmong(audit.Path("allowed_servers"), len(rec.AllowedServers)),
		audit.Withheld(audit.Path("permissions"), audit.WithheldValue),
		audit.Withheld(audit.Path("profile_mode"), audit.WithheldValue),
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"profile_pin", rec.ProfilePin != ""},
		{"display_name", rec.DisplayName != ""},
		{"purpose", rec.Purpose != ""},
		{"issuer", rec.Issuer != nil},
	} {
		if f.set {
			changes = append(changes, audit.Withheld(audit.Path(f.name), audit.WithheldValue))
		}
	}
	s.recordClientEffect(out, audit.ActionClientCreate, rec, changes)
	// A key minted for a client with browser logins can move their binding.
	s.recordClientBind(out, rec)
}

// recordClientBind writes one line when the transaction changed the client's
// effective binding, naming which parts changed and no profile. Connect passes
// no outbox: its lines are still pending in the door registry.
func (s *ClientsService) recordClientBind(out *adminOutbox, rec *auth.AgentToken) {
	f := rec.ClientAudit
	if out == nil || f == nil || (!f.PinChanged && !f.ModeChanged) {
		return
	}
	var changes []audit.Change
	if f.PinChanged {
		changes = append(changes, audit.Withheld(audit.Path("profile_pin"), audit.WithheldValue))
	}
	if f.ModeChanged {
		changes = append(changes, audit.Withheld(audit.Path("profile_mode"), audit.WithheldValue))
	}
	s.recordClientEffect(out, audit.ActionClientBind, rec, changes)
}

func (s *ClientsService) recordClientRotateStage(out *adminOutbox, rec *auth.AgentToken) {
	var before, startedBefore audit.LiteralValue
	if f := rec.ClientAudit; f != nil && f.PriorPendingPrefix != "" {
		before = audit.TokenPrefix(f.PriorPendingPrefix)
		if f.PriorRotationStartedAt != nil {
			startedBefore = audit.Timestamp(*f.PriorRotationStartedAt)
		}
	}
	changes := []audit.Change{audit.Literal(audit.FieldPendingTokenPrefix, before, audit.TokenPrefix(rec.PendingPrefix))}
	if rec.RotationStartedAt != nil {
		changes = append(changes, audit.Literal(audit.Path("rotation_started_at"), startedBefore, audit.Timestamp(*rec.RotationStartedAt)))
	}
	s.recordClientEffect(out, audit.ActionClientRotateStage, rec, changes)
}

func (s *ClientsService) recordClientRotateFinalize(out *adminOutbox, rec *auth.AgentToken) {
	var changes []audit.Change
	if rec.ClientAudit != nil {
		changes = []audit.Change{audit.Literal(audit.FieldTokenPrefix,
			audit.TokenPrefix(rec.ClientAudit.PriorPrefix), audit.TokenPrefix(rec.TokenPrefix))}
	}
	s.recordClientEffect(out, audit.ActionClientRotateFinalize, rec, changes)
}

// recordClientRotateRollback names only the dropped key: the active one keeps
// working. A rollback that found nothing staged writes nothing.
func (s *ClientsService) recordClientRotateRollback(out *adminOutbox, rec *auth.AgentToken) {
	f := rec.ClientAudit
	if f == nil || f.PriorPendingPrefix == "" {
		return
	}
	changes := []audit.Change{audit.Literal(audit.FieldPendingTokenPrefix, audit.TokenPrefix(f.PriorPendingPrefix), nil)}
	if f.PriorRotationStartedAt != nil {
		changes = append(changes, audit.Literal(audit.Path("rotation_started_at"), audit.Timestamp(*f.PriorRotationStartedAt), nil))
	}
	s.recordClientEffect(out, audit.ActionClientRotateRollback, rec, changes)
}

// recordClientKeyRevoke writes nothing when the transaction found the key
// already revoked: only a committed false -> true is an effect.
func (s *ClientsService) recordClientKeyRevoke(out *adminOutbox, rec *auth.AgentToken) {
	if f := rec.ClientAudit; f != nil && f.PriorRevoked {
		return
	}
	s.recordClientEffect(out, audit.ActionClientKeyRevoke, rec, keyRevokeChanges(rec))
}

// recordLoginRevoke adds one revoked browser login to out.
func recordLoginRevoke(out *adminOutbox, l *storage.RevokedLogin) {
	if out == nil || l == nil {
		return
	}
	changes := []audit.Change{audit.Literal(audit.Path("revoked"), audit.Bool(false), audit.Bool(true))}
	if !l.RevokedAt.IsZero() {
		changes = append(changes, audit.Literal(audit.Path("revoked_at"), nil, audit.Timestamp(l.RevokedAt)))
	}
	out.add(AdminRecord{
		At: l.CommittedAt, Action: audit.ActionLoginRevoke, Changes: changes,
		Target: audit.LoginTarget(l.GrantID, l.ClientID, l.ClientRef, l.IDExplicit),
	})
}

// recordLoginDecision adds one decision on a sign-in that has no grant yet.
// clientID is empty when the request names no client.
func (s *OAuthLoginService) recordLoginDecision(out *adminOutbox, action, requestID, clientID string, at time.Time) {
	if !s.adminAudit.active() {
		return
	}
	var ref string
	var explicit bool
	if clientID != "" {
		var ok bool
		if ref, explicit, ok = s.clientAuditName(action, clientID); !ok {
			return
		}
	}
	out.add(AdminRecord{At: at, Action: action, Target: audit.AuthorizationTarget(requestID, clientID, ref, explicit)})
}

// --- the public token endpoint ---
//
// The proxy decides these effects, so each names its policy. They are recorded
// after the login's own transaction and outside every lock: a client name that
// cannot be read costs the line, never the exchange or the replay revoke.

func loginPolicy(policy string) *Decider {
	return &Decider{Kind: DeciderInternal, Trigger: audit.TriggerPolicy, Policy: policy}
}

// clientAuditName is storage.ClientAuditName with a failure counted.
func (s *OAuthLoginService) clientAuditName(action, clientID string) (ref string, explicit, ok bool) {
	ref, explicit, err := s.store.ClientAuditName(clientID)
	if err != nil {
		audit.NoteBuildFailure()
		s.logger.Warn("audit: cannot read the client's audit ref; admin_action line not written",
			zap.String("action", action), zap.Error(err))
	}
	return ref, explicit, err == nil
}

// recordLoginIssue writes the stored login, the client's first binding when
// the login created the client, and the login it replaced.
func (s *OAuthLoginService) recordLoginIssue(ctx context.Context, req mcplogin.Request, g storage.OAuthGrant, rep storage.CommitLoginReport) {
	if !s.adminAudit.active() {
		return
	}
	ref, explicit, ok := s.clientAuditName(audit.ActionLoginIssue, g.Client)
	if !ok {
		return
	}
	out := adminOutbox{decider: loginPolicy(audit.PolicyLoginExchange)}
	out.add(AdminRecord{At: rep.CommittedAt, Action: audit.ActionLoginIssue,
		Target: audit.IssuedLoginTarget(g.GrantID, req.ID, g.Client, ref, explicit)})
	if req.Decision.NewClient {
		// Any other client already had a binding, which the login only copies.
		changes := []audit.Change{audit.Withheld(audit.Path("profile_mode"), audit.WithheldValue)}
		if req.Decision.Profile != "" {
			changes = append(changes, audit.Withheld(audit.Path("profile_pin"), audit.WithheldValue))
		}
		out.add(AdminRecord{At: rep.CommittedAt, Action: audit.ActionClientBind, Changes: changes,
			Target: audit.ClientTarget(g.Client, ref, explicit)})
	}
	if rep.ReplacedGrantID != "" {
		out.decider = loginPolicy(audit.PolicyLoginReplaced)
		recordLoginRevoke(&out, &storage.RevokedLogin{GrantID: rep.ReplacedGrantID, ClientID: g.Client,
			ClientRef: ref, IDExplicit: explicit, RevokedAt: g.ApprovedAt, CommittedAt: rep.CommittedAt})
	}
	out.flush(ctx, s.adminAudit)
}

// recordExchangeFailed writes the approval whose code a failed exchange
// consumed without storing a login.
func (s *OAuthLoginService) recordExchangeFailed(ctx context.Context, requestID, clientID string, at time.Time) {
	out := adminOutbox{decider: loginPolicy(audit.PolicyLoginExchange)}
	s.recordLoginDecision(&out, audit.ActionLoginCancel, requestID, clientID, at)
	out.flush(ctx, s.adminAudit)
}

// recordReplayRevoke writes a login revoked because its code or an old refresh
// token was presented again.
func (s *OAuthLoginService) recordReplayRevoke(ctx context.Context, g storage.OAuthGrant) {
	if !s.adminAudit.active() || g.RevokedAt == nil {
		return
	}
	ref, explicit, ok := s.clientAuditName(audit.ActionLoginRevoke, g.Client)
	if !ok {
		return
	}
	out := adminOutbox{decider: loginPolicy(audit.PolicyLoginReplay)}
	recordLoginRevoke(&out, &storage.RevokedLogin{GrantID: g.GrantID, ClientID: g.Client,
		ClientRef: ref, IDExplicit: explicit, RevokedAt: *g.RevokedAt, CommittedAt: *g.RevokedAt})
	out.flush(ctx, s.adminAudit)
}

// recordClientForget covers the key and the browser logins in one line. A
// forget that found neither a live key nor a login writes nothing.
func (s *ClientsService) recordClientForget(out *adminOutbox, rec *auth.AgentToken) {
	changes := keyRevokeChanges(rec)
	if f := rec.ClientAudit; f != nil {
		if f.PriorRevoked && f.Logins == 0 && !f.BindingDeleted {
			return
		}
		if f.Logins > 0 {
			changes = append(changes, audit.Literal(audit.FieldLogins, audit.Count(f.Logins), audit.Count(0)))
		}
	}
	s.recordClientEffect(out, audit.ActionClientForget, rec, changes)
}

// recordClientDelete is the permanent delete of the client's key record.
func (s *ClientsService) recordClientDelete(out *adminOutbox, rec *auth.AgentToken) {
	var changes []audit.Change
	if rec.TokenPrefix != "" {
		changes = append(changes, audit.Literal(audit.FieldTokenPrefix, audit.TokenPrefix(rec.TokenPrefix), nil))
	}
	if rec.PendingPrefix != "" {
		changes = append(changes, audit.Literal(audit.FieldPendingTokenPrefix, audit.TokenPrefix(rec.PendingPrefix), nil))
	}
	s.recordClientEffect(out, audit.ActionTokenDelete, rec, changes)
}

// keyRevokeChanges is what revoking the API key changed; nothing when it was
// already revoked.
func keyRevokeChanges(rec *auth.AgentToken) []audit.Change {
	var changes []audit.Change
	if f := rec.ClientAudit; f != nil && !f.PriorRevoked {
		changes = []audit.Change{
			audit.Literal(audit.FieldTokenPrefix, audit.TokenPrefix(f.PriorPrefix), nil),
			audit.Literal(audit.Path("revoked"), audit.Bool(false), audit.Bool(true)),
		}
		if f.PriorPendingPrefix != "" {
			// Both secrets worked during the overlap and both stop here.
			changes = append(changes, audit.Literal(audit.FieldPendingTokenPrefix, audit.TokenPrefix(f.PriorPendingPrefix), nil))
		}
		if rec.RevokedAt != nil {
			changes = append(changes, audit.Literal(audit.Path("revoked_at"), nil, audit.Timestamp(*rec.RevokedAt)))
		}
	}
	return changes
}
