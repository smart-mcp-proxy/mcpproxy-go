package runtime

import (
	"context"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// remote_oauth_audit.go — Spec 133 PR-1b: the admin_action records of remote
// sign-in (Spec 145): the administrator doors, and what a remote client does
// at the public addresses, where the proxy decides. Each door collects its
// records under its locks and writes them after releasing them.

// remoteAuditName is how the audit lines of one door name its remote client.
type remoteAuditName struct {
	id, ref  string
	explicit bool
}

// auditName reads the client's name, or returns nil when audit is off or the
// name cannot be read: that costs the line, never the change. Call it while
// the client is stored.
func (s *RemoteOAuthService) auditName(clientID string) *remoteAuditName {
	if !s.adminAudit.active() {
		return nil
	}
	ref, explicit, err := s.store.RemoteClientAuditName(clientID)
	if err != nil {
		audit.NoteBuildFailure()
		s.logger.Warn("audit: cannot read the remote client's audit ref; admin_action line not written", zap.Error(err))
		return nil
	}
	return &remoteAuditName{id: clientID, ref: ref, explicit: explicit}
}

func (n *remoteAuditName) client(out *adminOutbox, action string, at time.Time, changes []audit.Change) {
	if n == nil {
		return
	}
	out.add(AdminRecord{At: at, Action: action, Changes: changes, Target: audit.ClientTarget(n.id, n.ref, n.explicit)})
}

func (n *remoteAuditName) decision(out *adminOutbox, action, handle string, at time.Time) {
	if n == nil {
		return
	}
	out.add(AdminRecord{At: at, Action: action, Target: audit.AuthorizationTarget(handle, n.id, n.ref, n.explicit)})
}

// created is the client's first binding. No key exists, so it is client.bind,
// as for a client that a browser login creates.
func (n *remoteAuditName) created(out *adminOutbox, c *storage.RemoteOAuthClient) {
	changes := []audit.Change{
		audit.Literal(audit.Path("created_at"), nil, audit.Timestamp(c.CreatedAt)),
		audit.Literal(audit.Path("native"), nil, audit.Bool(c.Native)),
		audit.Withheld(audit.Path("profile_pin"), audit.WithheldValue),
		audit.Withheld(audit.Path("profile_mode"), audit.WithheldValue),
	}
	if c.DisplayName != "" {
		changes = append(changes, audit.Withheld(audit.Path("display_name"), audit.WithheldValue))
	}
	n.client(out, audit.ActionClientBind, c.CreatedAt, changes)
}

// forgotten covers the client and its logins in one line.
func (n *remoteAuditName) forgotten(out *adminOutbox, logins int, at time.Time) {
	var changes []audit.Change
	if logins > 0 {
		changes = []audit.Change{audit.Literal(audit.FieldLogins, audit.Count(logins), audit.Count(0))}
	}
	n.client(out, audit.ActionClientForget, at, changes)
}

// issued is the login an exchange stored for an approval.
func (n *remoteAuditName) issued(out *adminOutbox, g *storage.RemoteOAuthGrant, handle string) {
	if n == nil {
		return
	}
	out.add(AdminRecord{At: g.ApprovedAt, Action: audit.ActionLoginIssue,
		Target: audit.IssuedLoginTarget(g.GrantID, handle, n.id, n.ref, n.explicit)})
}

func (n *remoteAuditName) revoked(out *adminOutbox, grants []storage.RemoteOAuthGrant, at time.Time) {
	if n == nil {
		return
	}
	for i := range grants {
		recordLoginRevoke(out, &storage.RevokedLogin{GrantID: grants[i].GrantID, ClientID: n.id,
			ClientRef: n.ref, IDExplicit: n.explicit, RevokedAt: at, CommittedAt: at})
	}
}

// cancelForClient ends the client's open requests and records the approved
// ones, whose code stops working. A pending request granted nothing yet.
func (s *RemoteOAuthService) cancelForClient(clientID string, n *remoteAuditName, out *adminOutbox) {
	reqs := s.existingRequests()
	if reqs == nil {
		return
	}
	var approved cancelledRemote
	reqs.CancelWhere(func(r mcplogin.RemoteRequest) bool {
		if r.ClientID != clientID {
			return false
		}
		approved.note(r, s.now())
		return true
	})
	approved.record(out, func(string) *remoteAuditName { return n })
}

// cancelledRemote collects the approved requests of one cancellation, inside
// the request store's critical section.
type cancelledRemote []mcplogin.CancelledApproval

func (c *cancelledRemote) note(r mcplogin.RemoteRequest, at time.Time) {
	if r.Status == mcplogin.StatusApproved {
		*c = append(*c, mcplogin.CancelledApproval{RequestID: r.Handle, ClientID: r.ClientID, At: at})
	}
}

// record adds one login.cancel per request; name finds a request's client.
func (c cancelledRemote) record(out *adminOutbox, name func(clientID string) *remoteAuditName) {
	sort.Slice(c, func(i, j int) bool { return c[i].RequestID < c[j].RequestID })
	for _, a := range c {
		name(a.ClientID).decision(out, audit.ActionLoginCancel, a.RequestID, a.At)
	}
}

// auditNames is auditName that reads each client once.
func (s *RemoteOAuthService) auditNames() func(clientID string) *remoteAuditName {
	seen := map[string]*remoteAuditName{}
	return func(clientID string) *remoteAuditName {
		n, ok := seen[clientID]
		if !ok {
			n = s.auditName(clientID)
			seen[clientID] = n
		}
		return n
	}
}

// resetAuditNames names every stored remote client before a reset deletes
// them; empty while audit is off.
func (s *RemoteOAuthService) resetAuditNames() []*remoteAuditName {
	if !s.adminAudit.active() {
		return nil
	}
	list, err := s.store.ListRemoteOAuthClients()
	if err != nil {
		audit.NoteBuildFailure()
		s.logger.Warn("audit: cannot list the remote clients; admin_action lines of the reset not written", zap.Error(err))
		return nil
	}
	names := make([]*remoteAuditName, 0, len(list))
	for i := range list {
		names = append(names, s.auditName(list[i].ClientID))
	}
	return names
}

// flushAudit writes what a door collected; deferred before its locks, so it
// runs after they are released.
func (s *RemoteOAuthService) flushAudit(ctx context.Context, out *adminOutbox) {
	out.flush(ctx, s.adminAudit)
}
