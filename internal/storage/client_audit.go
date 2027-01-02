package storage

import (
	"encoding/json"
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// ClientAuditBucket keeps, per client id, how audit lines name the client
// (Spec 133 T031). It belongs to the client, not to one credential: it stays
// when the API-key record is replaced or deleted.
const ClientAuditBucket = "client_audit"

// clientAuditRecord is the stored form. IDExplicit is true only when an
// administrator typed the id; an entry without it (a client from before this
// record existed) is of unknown origin and its id is withheld.
type clientAuditRecord struct {
	Ref        string `json:"ref"`
	IDExplicit bool   `json:"id_explicit,omitempty"`
}

// stampClientAuditTx sets the client's stable audit ref on its API-key record
// tok and returns whether the id may be shown, creating the entry on first
// use. typed records that an administrator chose the id; it counts only when
// the entry is created, and the caller passes it only for a client with no
// other earlier trace.
func stampClientAuditTx(tx *bbolt.Tx, clientID string, tok *auth.AgentToken, typed bool) (idExplicit bool, err error) {
	if clientID == "" { // a malformed record: nothing to key an entry by
		auth.EnsureAuditRef(tok)
		return false, nil
	}
	b, err := tx.CreateBucketIfNotExists([]byte(ClientAuditBucket))
	if err != nil {
		return false, fmt.Errorf("failed to create %s bucket: %w", ClientAuditBucket, err)
	}
	var rec clientAuditRecord
	if data := b.Get([]byte(clientID)); data != nil {
		typed = false // the origin was settled when the entry was made
		if err := json.Unmarshal(data, &rec); err != nil {
			// An unreadable entry must not block a revoke: start over, with
			// the id withheld.
			rec = clientAuditRecord{}
		}
	}
	stored := rec
	if !auth.ValidAuditRef(rec.Ref) {
		// A record the token doors already named keeps that ref.
		auth.EnsureAuditRef(tok)
		rec.Ref = tok.AuditRef
	}
	rec.IDExplicit = rec.IDExplicit || typed
	tok.AuditRef = rec.Ref
	if rec == stored {
		return rec.IDExplicit, nil
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return false, err
	}
	return rec.IDExplicit, b.Put([]byte(clientID), data)
}

// RevokedLogin is one browser login a committed transaction revoked, as its
// audit line names it.
type RevokedLogin struct {
	GrantID     string
	ClientID    string
	ClientRef   string
	IDExplicit  bool
	RevokedAt   time.Time
	CommittedAt time.Time
}

// noteLoginRevokeTx names a grant this transaction revoked.
func noteLoginRevokeTx(tx *bbolt.Tx, g *OAuthGrant) (*RevokedLogin, error) {
	ref, explicit, err := clientAuditNameTx(tx, g.Client)
	if err != nil {
		return nil, err
	}
	l := &RevokedLogin{GrantID: g.GrantID, ClientID: g.Client, ClientRef: ref, IDExplicit: explicit}
	if g.RevokedAt != nil {
		l.RevokedAt = *g.RevokedAt
	}
	return l, nil
}

// clientAuditNameTx returns how audit lines name a client, creating its entry
// on first use.
func clientAuditNameTx(tx *bbolt.Tx, clientID string) (ref string, idExplicit bool, err error) {
	// The API-key record may already hold a ref the token doors named.
	_, tok, err := findClientTokenRecordLocked(tx, clientID)
	if err != nil {
		return "", false, err
	}
	if tok == nil {
		tok = &auth.AgentToken{Kind: auth.KindClient, ClientID: clientID}
	}
	idExplicit, err = stampClientAuditTx(tx, clientID, tok, false)
	return tok.AuditRef, idExplicit, err
}

// ClientAuditName returns the client's stable audit ref and whether its id may
// be shown. A client named here for the first time (a sign-in approved before
// anything is stored for it) gets its ref now, so its later lines join; the
// origin of its id counts as unknown.
func (m *Manager) ClientAuditName(clientID string) (ref string, idExplicit bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	err = m.db.db.Update(func(tx *bbolt.Tx) error {
		var terr error
		ref, idExplicit, terr = clientAuditNameTx(tx, clientID)
		return terr
	})
	return ref, idExplicit, err
}

// RemoteClientAuditName is ClientAuditName for a stored remote client (Spec
// 145). Only an administrator creates one, so its id is a typed one unless the
// id was already named with another origin.
func (m *Manager) RemoteClientAuditName(clientID string) (ref string, idExplicit bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	err = m.db.db.Update(func(tx *bbolt.Tx) error {
		stored, terr := remoteClientExistsTx(tx, clientID)
		if terr != nil {
			return terr
		}
		tok := &auth.AgentToken{Kind: auth.KindClient, ClientID: clientID}
		idExplicit, terr = stampClientAuditTx(tx, clientID, tok, stored)
		ref = tok.AuditRef
		return terr
	})
	return ref, idExplicit, err
}

// noteClientChangeTx records on tok what the transaction read, with the
// client's stable ref. Call it before changing tok.
func noteClientChangeTx(tx *bbolt.Tx, clientID string, tok *auth.AgentToken) error {
	facts := clientAuditFacts(tok)
	var err error
	if facts.IDExplicit, err = stampClientAuditTx(tx, clientID, tok, false); err != nil {
		return err
	}
	tok.ClientAudit = facts
	return nil
}
