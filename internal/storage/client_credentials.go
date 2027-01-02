package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"go.etcd.io/bbolt"
)

// AgentTokenPendingBucket indexes a staged rotation's NEW secret hash to the
// PRIMARY (current) hash key of the client-credential record it belongs to
// (FR-021a, data-model.md §3/§9): both the old and the pending secret must
// authenticate while a rotation is staged, and the primary record moves
// under the AgentTokensBucket key only at finalize.
const AgentTokenPendingBucket = "agent_token_pending" //nolint:gosec // bucket name, not a credential

// Sentinel errors for the client-credential mint/rotation surface (FR-021,
// FR-021a).
var (
	// ErrClientCredentialConflict is returned when the token name
	// "client-<id>" is already held by a GRANDFATHERED kind=agent token
	// (research D8). Minting never touches such a record.
	ErrClientCredentialConflict = errors.New("token name is held by a regular agent token")

	// ErrClientCredentialActive is returned by MintClientCredential when an
	// ACTIVE (non-revoked, non-expired) kind=client record already holds the
	// name: minting over an active credential is a staged rotation
	// (StageClientCredentialRotation), never an immediate replace.
	ErrClientCredentialActive = errors.New("client credential is active; use rotation instead of mint")

	// ErrClientCredentialNotActive is returned by StageClientCredentialRotation
	// when the kind=client record exists but is revoked or expired: there is
	// no active credential to rotate, so the caller must mint a fresh one.
	ErrClientCredentialNotActive = errors.New("client credential is revoked or expired; mint a new one")

	// ErrClientCredentialNotFound is returned by rotation/forget operations
	// when no client-<id> record exists at all.
	ErrClientCredentialNotFound = errors.New("client credential not found")

	// ErrClientCredentialNotRotating is returned by FinalizeClientCredentialRotation
	// when no rotation is staged. Callers treat this as an idempotent no-op
	// success (a second finalize is a 200 no-op), not a hard error.
	ErrClientCredentialNotRotating = errors.New("client credential has no rotation in progress")

	// ErrClientCredentialRegenerateRefused is returned by
	// RegenerateAgentTokenForOwner when the resolved record is a kind=client
	// credential. The generic regenerate path mints a fresh mcp_agt_ secret
	// and leaves Kind/ClientID/ProfileMode untouched, which would permanently
	// brick the credential: ValidateTokenInvariants requires the presented
	// secret's prefix to match the stored record's kind on every subsequent
	// authentication, so the new mcp_agt_ secret would fail closed forever
	// while the record stays non-revoked (MintClientCredential also refuses
	// to replace an active record with ErrClientCredentialActive). Client
	// credentials rotate only through StageClientCredentialRotation /
	// FinalizeClientCredentialRotation, never through the generic name-based
	// regenerate used by admin token management.
	ErrClientCredentialRegenerateRefused = errors.New("client credential cannot be regenerated via this endpoint; use client-credential rotation instead")
)

// findClientTokenRecordLocked resolves the token record currently named
// "client-"+clientID, regardless of its Kind — the caller distinguishes a
// grandfathered kind=agent record (conflict) from a kind=client one. Mirrors
// findAgentTokenHashLocked's ownerless scan; client credentials are always
// ownerless (UserID == ""), matching the connect surface they are minted
// from.
func findClientTokenRecordLocked(tx *bbolt.Tx, clientID string) (hash []byte, token *auth.AgentToken, err error) {
	tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
	if tokenBucket == nil {
		return nil, nil, nil
	}
	name := auth.ClientTokenName(clientID)
	c := tokenBucket.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		var t auth.AgentToken
		if unmarshalErr := json.Unmarshal(v, &t); unmarshalErr != nil {
			continue // skip unparseable rows, matching findAgentTokenHashLocked
		}
		if t.Name == name {
			hashCopy := append([]byte(nil), k...)
			return hashCopy, &t, nil
		}
	}
	return nil, nil, nil
}

// MintClientCredential mints a fresh mcp_cli_ credential for clientID bound
// to (mode, pin) with the given expiry (FR-021). It replaces an existing
// revoked/expired kind=client record for the same clientID IN THE SAME
// TRANSACTION (names stay reserved by soft-revoked records); it never
// touches a kind=agent record (ErrClientCredentialConflict); minting over an
// ACTIVE client record is refused with ErrClientCredentialActive — the
// caller must use StageClientCredentialRotation/FinalizeClientCredentialRotation
// instead.
func (m *Manager) MintClientCredential(clientID, rawToken string, hmacKey []byte, mode, pin string, expiresAt time.Time) (*auth.AgentToken, error) {
	return m.MintClientCredentialNamed(clientID, rawToken, hmacKey, mode, pin, expiresAt, "")
}

// MintClientCredentialNamed is MintClientCredential for a CUSTOM client that
// also carries a display name (Spec 108-f FR-021). The name is validated with
// the rest of the record's invariants.
func (m *Manager) MintClientCredentialNamed(clientID, rawToken string, hmacKey []byte, mode, pin string, expiresAt time.Time, displayName string) (*auth.AgentToken, error) {
	return m.MintClientCredentialWith(clientID, rawToken, hmacKey, ClientMintOptions{
		Mode: mode, Pin: pin, ExpiresAt: expiresAt, DisplayName: displayName,
	})
}

// ClientMintOptions are the fields of a client credential mint. Issuer and
// Purpose are the Spec 115 issuance fields (data-model §1); a connect mint
// leaves them empty.
type ClientMintOptions struct {
	Mode        string
	Pin         string
	ExpiresAt   time.Time
	DisplayName string
	Issuer      *auth.CredentialIssuer
	Purpose     string
	// IDTyped is true when an administrator typed the client id (POST /clients,
	// MCP create_client) or it is a connect registry constant, so audit lines
	// may show it (Spec 133).
	IDTyped bool
}

// MintClientCredentialWith is MintClientCredentialNamed with the Spec 115
// issuance fields. It returns the committed record (the caller projects its
// view from it, never from a second store read).
func (m *Manager) MintClientCredentialWith(clientID, rawToken string, hmacKey []byte, opts ClientMintOptions) (*auth.AgentToken, error) {
	mode, pin, expiresAt, displayName := opts.Mode, opts.Pin, opts.ExpiresAt, opts.DisplayName
	if !auth.ValidClientID(clientID) {
		return nil, fmt.Errorf("invalid client id %q", clientID)
	}
	if mode != auth.ProfileModeLocked && mode != auth.ProfileModeSwitchable {
		return nil, fmt.Errorf("invalid profile mode %q", mode)
	}
	if mode == auth.ProfileModeLocked && pin == "" {
		return nil, fmt.Errorf("a locked client credential requires a non-empty profile")
	}

	hash := auth.HashToken(rawToken, hmacKey)
	now := time.Now().UTC()

	// FR-021: "expiry ≤ 365 days (default 365)" is enforced at mint time
	// too, not only by the fail-closed ValidateTokenInvariants check that
	// runs on every later authentication. Rejecting an out-of-bounds
	// expiresAt HERE means a caller gets an actionable error immediately,
	// rather than minting a record that would then fail closed
	// ("malformed credential record") on its very first authentication —
	// and, because MintClientCredential refuses to replace an ACTIVE
	// record (ErrClientCredentialActive), such a record could never be
	// re-minted over either.
	if !expiresAt.After(now) {
		return nil, fmt.Errorf("client credential expiry must be in the future")
	}
	if expiresAt.Sub(now) > auth.MaxTokenExpiry {
		return nil, fmt.Errorf("client credential expiry cannot exceed 365 days")
	}

	token := auth.AgentToken{
		Name:           auth.ClientTokenName(clientID),
		Kind:           auth.KindClient,
		ClientID:       clientID,
		ProfileMode:    mode,
		ProfilePin:     pin,
		AllowedServers: []string{"*"},
		Permissions:    []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
		ExpiresAt:      expiresAt,
		CreatedAt:      now,
		ConnectedAt:    &now,
		TokenHash:      hash,
		TokenPrefix:    auth.TokenPrefix(rawToken),
		DisplayName:    displayName,
		Issuer:         opts.Issuer,
		Purpose:        opts.Purpose,
	}
	if err := auth.ValidateTokenInvariants(&token, auth.KindClient); err != nil {
		return nil, fmt.Errorf("mint produced an invalid client credential record: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	facts := &auth.ClientAuditFacts{}
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket, err := tx.CreateBucketIfNotExists([]byte(AgentTokensBucket))
		if err != nil {
			return fmt.Errorf("failed to create agent_tokens bucket: %w", err)
		}

		// Spec 145 FR-020: a remote client never holds an API key.
		if remote, err := remoteClientExistsTx(tx, clientID); err != nil {
			return err
		} else if remote {
			return ErrRemoteClientIDTaken
		}
		existingHash, existing, err := findClientTokenRecordLocked(tx, clientID)
		if err != nil {
			return err
		}
		// An id with an earlier trace may have come from elsewhere: typing it
		// again to issue a key does not show who chose it.
		idTyped := opts.IDTyped
		if existing != nil {
			if existing.Kind != auth.KindClient {
				return ErrClientCredentialConflict
			}
			if !clientCredentialUnusable(existing) {
				return ErrClientCredentialActive
			}
			idTyped = false
			token.AuditRef = existing.AuditRef
			// Soft-revoked/expired: replace in the same transaction. The name
			// stays reserved by the record we are about to write. Keep the
			// replaced binding so an aborted/undone connect can restore it.
			token.PriorProfilePin, token.PriorProfileMode = existing.ProfilePin, existing.ProfileMode
			if err := tokenBucket.Delete(existingHash); err != nil {
				return fmt.Errorf("failed to delete stale client credential: %w", err)
			}
			pendingBucket := tx.Bucket([]byte(AgentTokenPendingBucket))
			if pendingBucket != nil && existing.PendingHash != "" {
				_ = pendingBucket.Delete([]byte(existing.PendingHash))
			}
		}
		ob, obErr := getOAuthBindingTx(tx, clientID)
		if obErr != nil {
			return obErr
		}
		if ob != nil {
			// The logins already use a binding, and the mint rewrites it. The
			// key record's copy wins, as everywhere on the request path.
			prevPin, prevMode := ob.ProfilePin, ob.ProfileMode
			if existing != nil {
				prevPin, prevMode = existing.ProfilePin, existing.ProfileMode
			}
			facts.PinChanged, facts.ModeChanged = prevPin != pin, prevMode != mode
		}
		if existing == nil && ob != nil {
			// A client with only browser logins: snapshot its binding so an
			// aborted or undone connect can put it back on the OAuth entry
			// (Spec 132 R4). With no OAuth entry nothing is read or written.
			token.PriorProfilePin, token.PriorProfileMode = ob.ProfilePin, ob.ProfileMode
			idTyped = false
		}

		count := tokenBucket.Stats().KeyN
		if count >= auth.MaxTokens {
			return ErrAgentTokenLimitReached
		}
		if facts.IDExplicit, err = stampClientAuditTx(tx, clientID, &token, idTyped); err != nil {
			return err
		}

		data, err := json.Marshal(token)
		if err != nil {
			return fmt.Errorf("failed to marshal client credential: %w", err)
		}
		if err := tokenBucket.Put([]byte(hash), data); err != nil {
			return err
		}
		// Keep one binding: the requested pin/mode also goes to the client's
		// OAuth entry when it has one (Spec 132 R4).
		return writeClientBindingTx(tx, clientID, pin, mode)
	})
	if err != nil {
		return nil, err
	}
	token.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	token.ClientAudit = facts
	return &token, nil
}

// UpdateClientCredentialBinding rewrites the (profile pin, mode) of the ACTIVE
// kind=client credential named "client-"+clientID in one transaction and
// returns the record as it was and as it is now. The secret is untouched, so
// the client's config never changes (FR-026: a binding is server-side state).
// The result must still satisfy ValidateTokenInvariants (a locked binding
// needs a non-empty pin); otherwise nothing is written.
func (m *Manager) UpdateClientCredentialBinding(clientID, pin, mode string) (before, after *auth.AgentToken, err error) {
	if !auth.ValidClientID(clientID) {
		return nil, nil, fmt.Errorf("invalid client id %q", clientID)
	}
	if mode != auth.ProfileModeLocked && mode != auth.ProfileModeSwitchable {
		return nil, nil, fmt.Errorf("invalid profile mode %q", mode)
	}
	if mode == auth.ProfileModeLocked && pin == "" {
		return nil, nil, fmt.Errorf("a locked client credential requires a non-empty profile")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	err = m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrClientCredentialNotFound
		}
		_, existing, err := findClientTokenRecordLocked(tx, clientID)
		if err != nil {
			return err
		}
		if existing == nil {
			return ErrClientCredentialNotFound
		}
		if existing.Kind != auth.KindClient {
			return ErrClientCredentialConflict
		}
		if clientCredentialUnusable(existing) {
			return ErrClientCredentialNotActive
		}
		snapshot := *existing
		updated := *existing
		updated.ProfilePin = pin
		updated.ProfileMode = mode
		// The mint-time snapshot is stale once the binding moves: undoing a
		// later connect must keep the current binding, not resurrect it.
		updated.PriorProfilePin, updated.PriorProfileMode = "", ""
		if err := auth.ValidateTokenInvariants(&updated, auth.KindClient); err != nil {
			return fmt.Errorf("binding update produced an invalid client credential record: %w", err)
		}
		// `updated` only validates the result and is returned as the new
		// snapshot; the stored write is the one binding writer, which also
		// keeps the client's OAuth entry equal.
		if err := writeClientBindingOptsTx(tx, clientID, pin, mode, true); err != nil {
			return err
		}
		if err := noteClientChangeTx(tx, clientID, &updated); err != nil {
			return err
		}
		updated.ClientAudit.PinChanged = snapshot.ProfilePin != pin
		updated.ClientAudit.ModeChanged = snapshot.ProfileMode != mode
		before, after = &snapshot, &updated
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	after.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return before, after, nil
}

// StageClientCredentialRotation begins a staged rotation (FR-021a) over the
// ACTIVE client credential named "client-"+clientID: it adds a pending
// secret while leaving the current one valid, so an in-flight config write
// on the client side is never invalidated mid-flight. Both the old and the
// new secret authenticate until FinalizeClientCredentialRotation (or a
// caller-driven rollback) resolves it.
func (m *Manager) StageClientCredentialRotation(clientID, newRawToken string, hmacKey []byte) (*auth.AgentToken, error) {
	if !auth.ValidClientID(clientID) {
		return nil, fmt.Errorf("invalid client id %q", clientID)
	}
	pendingHash := auth.HashToken(newRawToken, hmacKey)
	now := time.Now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	var updated *auth.AgentToken
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrClientCredentialNotFound
		}
		primaryHash, existing, err := findClientTokenRecordLocked(tx, clientID)
		if err != nil {
			return err
		}
		if existing == nil {
			return ErrClientCredentialNotFound
		}
		if existing.Kind != auth.KindClient {
			return ErrClientCredentialConflict
		}
		if clientCredentialUnusable(existing) {
			return ErrClientCredentialNotActive
		}

		pendingBucket, err := tx.CreateBucketIfNotExists([]byte(AgentTokenPendingBucket))
		if err != nil {
			return fmt.Errorf("failed to create agent_token_pending bucket: %w", err)
		}
		// Drop any previously staged pending hash before staging a new one,
		// so a second reconnect before finalize never leaves a dangling
		// pending-index entry.
		if existing.PendingHash != "" {
			_ = pendingBucket.Delete([]byte(existing.PendingHash))
		}

		if err := noteClientChangeTx(tx, clientID, existing); err != nil {
			return err
		}

		existing.PendingHash = pendingHash
		existing.PendingPrefix = auth.TokenPrefix(newRawToken)
		existing.RotationStartedAt = &now

		data, err := json.Marshal(existing)
		if err != nil {
			return fmt.Errorf("failed to marshal client credential: %w", err)
		}
		if err := tokenBucket.Put(primaryHash, data); err != nil {
			return fmt.Errorf("failed to store staged rotation: %w", err)
		}
		if err := pendingBucket.Put([]byte(pendingHash), primaryHash); err != nil {
			return fmt.Errorf("failed to index pending hash: %w", err)
		}
		updated = existing
		return nil
	})
	if err != nil {
		return nil, err
	}
	updated.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return updated, nil
}

// FinalizeClientCredentialRotation promotes the staged pending secret to
// primary and drops the old one. Idempotent: a second finalize (no rotation
// in progress) returns the current record and ErrClientCredentialNotRotating,
// which callers MUST treat as a 200 no-op, never a hard failure.
func (m *Manager) FinalizeClientCredentialRotation(clientID string) (*auth.AgentToken, error) {
	if !auth.ValidClientID(clientID) {
		return nil, fmt.Errorf("invalid client id %q", clientID)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	var result *auth.AgentToken
	var notRotating bool
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrClientCredentialNotFound
		}
		primaryHash, existing, err := findClientTokenRecordLocked(tx, clientID)
		if err != nil {
			return err
		}
		if existing == nil {
			return ErrClientCredentialNotFound
		}
		if existing.PendingHash == "" {
			result = existing
			notRotating = true
			return nil
		}

		if err := noteClientChangeTx(tx, clientID, existing); err != nil {
			return err
		}

		pendingBucket := tx.Bucket([]byte(AgentTokenPendingBucket))
		newHash := existing.PendingHash
		existing.PriorProfilePin, existing.PriorProfileMode = "", ""
		existing.TokenHash = newHash
		existing.TokenPrefix = existing.PendingPrefix
		existing.PendingHash = ""
		existing.PendingPrefix = ""
		existing.RotationStartedAt = nil

		data, err := json.Marshal(existing)
		if err != nil {
			return fmt.Errorf("failed to marshal client credential: %w", err)
		}
		if err := tokenBucket.Delete(primaryHash); err != nil {
			return fmt.Errorf("failed to delete old primary hash: %w", err)
		}
		if err := tokenBucket.Put([]byte(newHash), data); err != nil {
			return fmt.Errorf("failed to store finalized client credential: %w", err)
		}
		if pendingBucket != nil {
			_ = pendingBucket.Delete([]byte(newHash))
		}
		result = existing
		return nil
	})
	if err != nil {
		return nil, err
	}
	if notRotating {
		return result, ErrClientCredentialNotRotating
	}
	result.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return result, nil
}

// RollbackClientCredentialRotation discards a staged pending secret,
// keeping the old one valid — the reconciler path for "config write failed,
// old secret still in the client's config" (FR-021a). Idempotent: a no-op
// when no rotation is in progress.
func (m *Manager) RollbackClientCredentialRotation(clientID string) (*auth.AgentToken, error) {
	if !auth.ValidClientID(clientID) {
		return nil, fmt.Errorf("invalid client id %q", clientID)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	var result *auth.AgentToken
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrClientCredentialNotFound
		}
		primaryHash, existing, err := findClientTokenRecordLocked(tx, clientID)
		if err != nil {
			return err
		}
		if existing == nil {
			return ErrClientCredentialNotFound
		}
		if existing.PendingHash == "" {
			result = existing
			return nil
		}
		pendingBucket := tx.Bucket([]byte(AgentTokenPendingBucket))
		if pendingBucket != nil {
			_ = pendingBucket.Delete([]byte(existing.PendingHash))
		}
		if err := noteClientChangeTx(tx, clientID, existing); err != nil {
			return err
		}
		existing.PendingHash = ""
		existing.PendingPrefix = ""
		existing.RotationStartedAt = nil

		data, err := json.Marshal(existing)
		if err != nil {
			return fmt.Errorf("failed to marshal client credential: %w", err)
		}
		if err := tokenBucket.Put(primaryHash, data); err != nil {
			return fmt.Errorf("failed to store rolled-back client credential: %w", err)
		}
		result = existing
		return nil
	})
	if err != nil {
		return nil, err
	}
	result.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return result, nil
}

// getAgentTokenByPendingHashLocked resolves a raw secret's hash through the
// pending-hash index to the record it is staged against, verifying the
// record's own PendingHash still agrees (defends against a stale index entry
// left by a crash between the two writes in StageClientCredentialRotation —
// they are in the same transaction, so this should not happen, but the
// caller (ValidateAgentToken) must fail closed rather than trust the index
// alone).
func (m *Manager) getAgentTokenByPendingHashLocked(pendingHash string) (*auth.AgentToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var token *auth.AgentToken
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		pendingBucket := tx.Bucket([]byte(AgentTokenPendingBucket))
		if pendingBucket == nil {
			return nil
		}
		primaryHash := pendingBucket.Get([]byte(pendingHash))
		if primaryHash == nil {
			return nil
		}
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return nil
		}
		data := tokenBucket.Get(primaryHash)
		if data == nil {
			return nil
		}
		var t auth.AgentToken
		if err := json.Unmarshal(data, &t); err != nil {
			return fmt.Errorf("failed to unmarshal agent token: %w", err)
		}
		if t.PendingHash != pendingHash {
			return nil // stale index entry; do not authenticate against it
		}
		token = &t
		return nil
	})
	return token, err
}

// ForgetClientCredential revokes the client credential named
// "client-"+clientID (disconnect, FR-030 change=forget). Returns
// ErrClientCredentialNotFound when no such record exists.
func (m *Manager) ForgetClientCredential(clientID string) (*auth.AgentToken, error) {
	return m.forgetClientCredential(clientID, false)
}

// ForgetClientCredentialRestoringPrior revokes like ForgetClientCredential and,
// when the record replaced a revoked/expired tombstone, puts that tombstone's
// binding back. It is for rolling back a connect that never took effect (abort,
// undo): a plain forget would leave the tombstone with the aborted connect's
// binding and a later profileless reconnect could re-mint with it.
func (m *Manager) ForgetClientCredentialRestoringPrior(clientID string) (*auth.AgentToken, error) {
	return m.forgetClientCredential(clientID, true)
}

func (m *Manager) forgetClientCredential(clientID string, restorePrior bool) (*auth.AgentToken, error) {
	if !auth.ValidClientID(clientID) {
		return nil, fmt.Errorf("invalid client id %q", clientID)
	}

	// Resolve and revoke inside ONE transaction under the manager lock, like
	// every other client-credential mutation, so a concurrent mint cannot slip
	// between the read and the revoke and leave the caller a stale record.
	m.mu.Lock()
	defer m.mu.Unlock()

	var revoked *auth.AgentToken
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrClientCredentialNotFound
		}
		primaryHash, tok, err := findClientTokenRecordLocked(tx, clientID)
		if err != nil {
			return err
		}
		if tok == nil || tok.Kind != auth.KindClient {
			return ErrClientCredentialNotFound
		}
		if err := noteClientChangeTx(tx, clientID, tok); err != nil {
			return err
		}
		markRevoked(tok, time.Now())
		priorPin, priorMode := tok.PriorProfilePin, tok.PriorProfileMode
		tok.PriorProfilePin, tok.PriorProfileMode = "", ""
		data, err := json.Marshal(tok)
		if err != nil {
			return fmt.Errorf("failed to marshal client credential: %w", err)
		}
		if err := tokenBucket.Put(primaryHash, data); err != nil {
			return fmt.Errorf("failed to store revoked client credential: %w", err)
		}
		if restorePrior && priorMode != "" {
			// Roll back the aborted connect's binding on BOTH records through
			// the one binding writer; browser-login grants are not touched.
			ob, err := getOAuthBindingTx(tx, clientID)
			if err != nil {
				return err
			}
			if ob != nil {
				// As at the mint: only logins still use the binding.
				tok.ClientAudit.PinChanged = tok.ProfilePin != priorPin
				tok.ClientAudit.ModeChanged = tok.ProfileMode != priorMode
			}
			if err := writeClientBindingTx(tx, clientID, priorPin, priorMode); err != nil {
				return err
			}
			tok.ProfilePin, tok.ProfileMode = priorPin, priorMode
		}
		revoked = tok
		return nil
	})
	if err != nil {
		return nil, err
	}
	revoked.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return revoked, nil
}

// clientAuditFacts captures rec as a transaction read it.
func clientAuditFacts(rec *auth.AgentToken) *auth.ClientAuditFacts {
	return &auth.ClientAuditFacts{
		PriorPrefix: rec.TokenPrefix, PriorPendingPrefix: rec.PendingPrefix, PriorRevoked: rec.Revoked,
		PriorRotationStartedAt: rec.RotationStartedAt,
	}
}

// clientCredentialUnusable reports whether a kind=client record can no longer
// authenticate: revoked, past its expiry, or with no expiry at all. A client
// credential must carry an expiry (auth.ValidateTokenInvariants), so a zero
// ExpiresAt is not "never expires" here, unlike on a regular agent token.
func clientCredentialUnusable(t *auth.AgentToken) bool {
	return t.IsRevoked() || t.IsExpired() || t.ExpiresAt.IsZero()
}
