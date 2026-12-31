package storage

import (
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// UpdateOAuthClientBinding rewrites the binding of a client that has a
// browser-login entry, whether or not its API-key record is active (an
// UpdateClientCredentialBinding of a revoked or absent API key refuses). It
// goes through the one binding writer, so an API-key record that exists is kept
// equal. It returns the binding the client held before (the API-key record
// wins, as everywhere on the request path). ErrClientCredentialNotFound means
// the client has no browser-login entry.
func (m *Manager) UpdateOAuthClientBinding(clientID, pin, mode string) (beforePin, beforeMode string, err error) {
	beforePin, beforeMode, _, err = m.UpdateOAuthClientBindingReport(clientID, pin, mode)
	return beforePin, beforeMode, err
}

// UpdateOAuthClientBindingReport is UpdateOAuthClientBinding that also
// returns what the audit line needs (Spec 133): a stand-in record with the
// client's ref and ClientAudit, and no binding of its own.
func (m *Manager) UpdateOAuthClientBindingReport(clientID, pin, mode string) (beforePin, beforeMode string, audited *auth.AgentToken, err error) {
	if !auth.ValidClientID(clientID) {
		return "", "", nil, fmt.Errorf("invalid client id %q", clientID)
	}
	if err := validateClientBinding(pin, mode); err != nil {
		return "", "", nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	err = m.db.db.Update(func(tx *bbolt.Tx) error {
		b, err := getOAuthBindingTx(tx, clientID)
		if err != nil {
			return err
		}
		if b == nil {
			return ErrClientCredentialNotFound
		}
		var exists bool
		beforePin, beforeMode, exists, err = currentClientBindingTx(tx, clientID)
		if err != nil {
			return err
		}
		if !exists {
			return ErrClientCredentialNotFound
		}
		if err := writeClientBindingOptsTx(tx, clientID, pin, mode, true); err != nil {
			return err
		}
		// The API-key record, when there is one, may already hold a ref.
		_, tok, err := findClientTokenRecordLocked(tx, clientID)
		if err != nil {
			return err
		}
		if tok == nil {
			tok = &auth.AgentToken{}
		}
		if err := noteClientChangeTx(tx, clientID, tok); err != nil {
			return err
		}
		tok.ClientAudit.PinChanged, tok.ClientAudit.ModeChanged = beforePin != pin, beforeMode != mode
		audited = &auth.AgentToken{
			Name: auth.ClientTokenName(clientID), Kind: auth.KindClient, ClientID: clientID,
			AuditRef: tok.AuditRef, ClientAudit: tok.ClientAudit,
		}
		return nil
	})
	if err != nil {
		return "", "", nil, err
	}
	audited.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return beforePin, beforeMode, audited, nil
}
