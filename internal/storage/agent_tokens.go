package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"go.etcd.io/bbolt"
)

// Bucket names for agent token storage.
const (
	AgentTokensBucket = "agent_tokens" //nolint:gosec // bucket name, not a credential
	// AgentTokenNamesBucket is a LEGACY, owner-blind name->hash index keyed by
	// the bare token name. It is maintained only for tokens with no owner
	// (UserID == ""), i.e. every personal-edition token, so the personal
	// edition is byte-identical on disk and a rollback sees exactly what it
	// wrote. Owner-scoped lookups never consult it — see
	// findAgentTokenHashLocked.
	//
	// Entries left behind by a pre-upgrade server-edition deployment are not
	// read, and are deliberately NOT swept: sweeping them would strand those
	// tokens on a rollback, while every by-name path on the old code already
	// re-checks ownership and can therefore only deny, never act on the wrong
	// tenant's token.
	//
	// For that rollback promise to be true, all THREE maintenance paths must
	// leave a foreign entry alone. Only delete already did, by requiring the
	// entry to point at the very record being removed.
	//
	//   - Create used to Put unconditionally, overwriting whatever the name
	//     pointed at — including a pre-upgrade tenant's entry, the very thing
	//     the paragraph above promises to preserve. It now CLAIMS the slot:
	//     taken when free, or when the entry it holds dangles (its hash is no
	//     longer in agent_tokens); left alone when a live record holds it.
	//   - Regenerate used to repoint unconditionally for any OWNERLESS
	//     rotation (`userID == "" || …`), with the same stomp. It now follows
	//     the entry only when the entry points at the record being rotated, and
	//     otherwise applies create's claim rule.
	AgentTokenNamesBucket = "agent_token_names" //nolint:gosec // bucket name, not a credential
)

// Sentinel errors returned by CreateAgentToken so callers can classify the
// failure without matching on error strings (and without echoing a storage
// message that would disclose another tenant's token name).
var (
	// ErrAgentTokenNameExists is returned when the OWNER already has a token
	// with that name. Names are scoped per owner, so this never fires because
	// of a different tenant's token.
	ErrAgentTokenNameExists = errors.New("agent token with this name already exists")

	// ErrAgentTokenLimitReached is returned when the deployment-wide token cap
	// is reached.
	ErrAgentTokenLimitReached = errors.New("maximum number of agent tokens reached")

	// ErrAgentTokenOwnerLimitReached is returned when one owner reaches the
	// server edition's per-owner quota. It is distinct from the deployment cap
	// because the caller can remedy this condition by permanently deleting one
	// of their own unused tokens.
	ErrAgentTokenOwnerLimitReached = errors.New("maximum number of agent tokens for this owner reached")

	// ErrAgentTokenOwnerInactive is returned by ValidateAgentToken when a
	// token's OWNER is no longer allowed to authenticate — disabled, or gone
	// from the user store entirely. The token record itself may be perfectly
	// valid; the identity it speaks for is not.
	ErrAgentTokenOwnerInactive    = errors.New("token owner is not active")
	ErrAgentTokenScopeUnavailable = errors.New("token entitlement unavailable")

	// ErrAgentTokenNotFound is returned by the owner-scoped mutators when the
	// (owner, name) pair resolves to nothing. Callers MUST NOT distinguish
	// "absent" from "owned by someone else" in their response: the lookup is
	// owner-scoped, so both produce this same error.
	ErrAgentTokenNotFound = errors.New("agent token not found")

	// ErrAgentTokenRevoked is returned by RegenerateAgentTokenForOwner when the
	// named token has been revoked. Rotation refreshes a LIVE credential's
	// secret; it is not an un-revoke.
	//
	// It is safe to report to the token's owner: the lookup that produced it is
	// owner-scoped, so it can only ever describe a record the caller already
	// owns and can already see in their own token list.
	ErrAgentTokenRevoked = errors.New("agent token is revoked")
)

// findAgentTokenHashLocked resolves an (owner, name) pair to the hash key of
// the authoritative record inside the given transaction. It scans the
// agent_tokens bucket, which always carries both Name and UserID, rather than
// consulting the legacy owner-blind name index. Returns (nil, nil) when the
// pair does not resolve.
//
// A scan is correct and cheap here: the bucket is capped at auth.MaxTokens
// entries and only low-frequency management operations resolve by name (the
// authentication hot path resolves by hash). It is also constant-time with
// respect to ownership — the whole bucket is walked regardless — so it adds no
// timing oracle for "does another tenant own this name?".
//
// The caller must complete this scan before mutating the bucket: bbolt forbids
// mutating a bucket while iterating it.
//
// A record that fails to unmarshal is SKIPPED, not fatal. Because this walks
// the whole bucket rather than reading one indexed record, aborting on the
// first bad row would let a single unparseable entry — a truncated write, a
// hand-edited DB, a record from a future schema — turn create, revoke, delete
// and regenerate into a 500 for EVERY tenant of the deployment, which the
// indexed read it replaced could not do. Skipping degrades the blast radius to
// "that one token is unresolvable": the corrupt row's own (owner, name) stops
// resolving, so its management operations answer not-found, and every other
// token keeps working. The skip is logged at WARN with the bucket key so an
// operator can find the row; that key is an HMAC hash, not a credential.
func (m *Manager) findAgentTokenHashLocked(tx *bbolt.Tx, userID, name string) ([]byte, *auth.AgentToken, error) {
	tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
	if tokenBucket == nil {
		return nil, nil, nil
	}

	var (
		foundHash  []byte
		foundToken *auth.AgentToken
	)

	err := tokenBucket.ForEach(func(k, v []byte) error {
		if foundToken != nil {
			return nil
		}
		var token auth.AgentToken
		if err := json.Unmarshal(v, &token); err != nil {
			if m.logger != nil {
				m.logger.Warnw("skipping unparseable agent token record",
					"bucket", AgentTokensBucket, "key", string(k), "error", err)
			}
			return nil
		}
		if token.Name != name || token.UserID != userID {
			return nil
		}
		// bbolt page memory is only valid for the life of the transaction and
		// the key may be reused; copy it before returning.
		foundHash = append([]byte(nil), k...)
		foundToken = &token
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	return foundHash, foundToken, nil
}

// countAgentTokensForOwnerLocked counts stored records belonging to userID.
// Revoked tokens count deliberately: revocation is a soft delete, so excluding
// them would let repeated mint-and-revoke cycles grow the bucket without bound.
// Permanent deletion is the operation that frees both storage and quota.
//
// The bucket is bounded by auth.MaxTokens, and this runs only on the
// low-frequency management path inside the same transaction as creation.
func (m *Manager) countAgentTokensForOwnerLocked(tx *bbolt.Tx, userID string) (int, error) {
	tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
	if tokenBucket == nil || userID == "" {
		return 0, nil
	}

	count := 0
	err := tokenBucket.ForEach(func(k, v []byte) error {
		var token auth.AgentToken
		if err := json.Unmarshal(v, &token); err != nil {
			if m.logger != nil {
				m.logger.Warnw("skipping unparseable agent token record while counting owner quota",
					"bucket", AgentTokensBucket, "key", string(k), "error", err)
			}
			return nil
		}
		if token.UserID == userID {
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// CreateAgentToken stores a new agent token. It hashes the raw token using
// the provided HMAC key and stores the AgentToken record keyed by hash in the
// "agent_tokens" bucket.
//
// Token names are unique PER OWNER (token.UserID), not globally: two tenants
// can each hold a token called "ci". Ownerless tokens (UserID == "", every
// personal-edition token) additionally get a bare-name entry in the legacy
// "agent_token_names" index so the personal edition is unchanged on disk.
//
// Returns ErrAgentTokenNameExists if the same owner already has that name, or
// ErrAgentTokenLimitReached if the deployment-wide cap is reached.
func (m *Manager) CreateAgentToken(token auth.AgentToken, rawToken string, hmacKey []byte) error {
	_, err := m.CreateAgentTokenReport(token, rawToken, hmacKey)
	return err
}

// CreateAgentTokenReport is CreateAgentToken that also returns the record as
// the transaction stored it. A zero CreatedAt is stamped inside the
// transaction, and CommittedAt carries that time (Spec 133: the token.create
// line's ts is the commit time).
func (m *Manager) CreateAgentTokenReport(token auth.AgentToken, rawToken string, hmacKey []byte) (*auth.AgentToken, error) {
	if token.Name == "" {
		return nil, fmt.Errorf("agent token name cannot be empty")
	}
	// FR-021: the "client-" name prefix is reserved for kind=client
	// credentials, minted only through MintClientCredential. A regular
	// token created through this door must never claim it — a grandfathered
	// pre-108 token that already holds such a name is untouched (this guard
	// only refuses NEW creates).
	if token.Kind != auth.KindClient && strings.HasPrefix(token.Name, "client-") {
		return nil, fmt.Errorf("token names starting with \"client-\" are reserved for client credentials")
	}

	hash := auth.HashToken(rawToken, hmacKey)
	token.TokenHash = hash
	token.TokenPrefix = auth.TokenPrefix(rawToken)

	// Spec 133: the stable audit ref is assigned at create.
	auth.EnsureAuditRef(&token)

	m.mu.Lock()
	defer m.mu.Unlock()

	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		if token.CreatedAt.IsZero() {
			token.CreatedAt = time.Now().UTC()
		}
		tokenBucket, err := tx.CreateBucketIfNotExists([]byte(AgentTokensBucket))
		if err != nil {
			return fmt.Errorf("failed to create agent_tokens bucket: %w", err)
		}

		nameBucket, err := tx.CreateBucketIfNotExists([]byte(AgentTokenNamesBucket))
		if err != nil {
			return fmt.Errorf("failed to create agent_token_names bucket: %w", err)
		}

		// Check for a duplicate name WITHIN THIS OWNER's namespace. Scanning
		// must finish before any Put below: bbolt forbids mutating a bucket
		// while it is being iterated.
		existingHash, _, err := m.findAgentTokenHashLocked(tx, token.UserID, token.Name)
		if err != nil {
			return err
		}
		if existingHash != nil {
			return ErrAgentTokenNameExists
		}

		// Enforce the per-owner server-edition quota before the deployment cap,
		// so a caller who has filled their own allocation gets the actionable
		// owner-specific error. Ownerless personal-edition tokens retain the
		// long-standing deployment-only limit.
		if token.UserID != "" {
			ownerCount, err := m.countAgentTokensForOwnerLocked(tx, token.UserID)
			if err != nil {
				return err
			}
			if ownerCount >= auth.MaxTokensPerOwner {
				return ErrAgentTokenOwnerLimitReached
			}
		}

		// Preserve the deployment-wide storage bound. This is intentionally a
		// raw record count: revoked records remain stored until permanent delete.
		count := tokenBucket.Stats().KeyN
		if count >= auth.MaxTokens {
			return ErrAgentTokenLimitReached
		}

		// Marshal and store
		data, err := json.Marshal(token)
		if err != nil {
			return fmt.Errorf("failed to marshal agent token: %w", err)
		}

		if err := tokenBucket.Put([]byte(hash), data); err != nil {
			return fmt.Errorf("failed to store agent token: %w", err)
		}

		// Maintain the legacy owner-blind index only for ownerless tokens, so
		// the personal edition is byte-identical. A user-owned name must never
		// claim the global slot, or one tenant's name would shadow another's.
		//
		// The slot is CLAIMED, not overwritten. An unconditional Put stomps
		// whatever the name already pointed at — including the pre-upgrade
		// server-edition entry the bucket comment above promises to leave
		// intact for a rollback, which on the old code is a live tenant's
		// token. A DANGLING entry (its hash no longer in agent_tokens) is fair
		// game: nothing can resolve through it, on this code or a rollback.
		// Declining the Put costs the new token nothing —
		// findAgentTokenHashLocked resolves by scan and never reads this index.
		if token.UserID == "" {
			if claimAgentTokenNameSlot(tx, nameBucket, token.Name) {
				if err := nameBucket.Put([]byte(token.Name), []byte(hash)); err != nil {
					return fmt.Errorf("failed to store agent token name mapping: %w", err)
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	// Spec 133 FR-016b: stamped after the transaction committed, still under
	// m.mu, so no other token write can commit between the two.
	token.CommittedAt = time.Now().UTC()
	return &token, nil
}

// claimAgentTokenNameSlot reports whether the legacy owner-blind name index may
// be pointed at a newly created OWNERLESS token.
//
// True when the name is unclaimed, or when the entry it holds DANGLES — its
// hash is absent from agent_tokens, so nothing resolves through it on this code
// or on a rollback. False when a live record already holds the slot, which in
// practice means a pre-upgrade server-edition tenant's token: overwriting that
// is precisely the rollback stranding the bucket comment promises not to cause.
func claimAgentTokenNameSlot(tx *bbolt.Tx, nameBucket *bbolt.Bucket, name string) bool {
	indexed := nameBucket.Get([]byte(name))
	if indexed == nil {
		return true
	}
	tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
	if tokenBucket == nil {
		return true
	}
	return tokenBucket.Get(indexed) == nil
}

// GetAgentTokenByName retrieves an OWNERLESS agent token by its name — that
// is, GetAgentTokenByOwnerAndName("", name). Every personal-edition token is
// ownerless, so this is unchanged for the personal edition; it deliberately
// does NOT resolve a server-edition user's token, because token names are
// unique only within an owner and a bare name is therefore ambiguous.
// Returns nil if not found.
func (m *Manager) GetAgentTokenByName(name string) (*auth.AgentToken, error) {
	return m.GetAgentTokenByOwnerAndName("", name)
}

// GetAgentTokenByOwnerAndName retrieves the token called name owned by userID.
// Use "" as userID for ownerless (personal-edition) tokens.
//
// Returns nil when the pair does not resolve — whether because no such token
// exists or because the name belongs to a different owner. Callers must not
// distinguish those two cases in a response: doing so turns the endpoint into
// an oracle for other tenants' token names.
func (m *Manager) GetAgentTokenByOwnerAndName(userID, name string) (*auth.AgentToken, error) {
	if name == "" {
		return nil, fmt.Errorf("agent token name cannot be empty")
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var token *auth.AgentToken

	err := m.db.db.View(func(tx *bbolt.Tx) error {
		_, found, err := m.findAgentTokenHashLocked(tx, userID, name)
		if err != nil {
			return err
		}
		token = found
		return nil
	})

	return token, err
}

// GetAgentTokenByHash retrieves an agent token by its HMAC hash.
// Returns nil if not found.
func (m *Manager) GetAgentTokenByHash(hash string) (*auth.AgentToken, error) {
	if hash == "" {
		return nil, fmt.Errorf("agent token hash cannot be empty")
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var token *auth.AgentToken

	err := m.db.db.View(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return nil
		}

		data := tokenBucket.Get([]byte(hash))
		if data == nil {
			return nil
		}

		token = &auth.AgentToken{}
		if err := json.Unmarshal(data, token); err != nil {
			return fmt.Errorf("failed to unmarshal agent token: %w", err)
		}

		return nil
	})

	return token, err
}

// ListAgentTokens returns all stored agent tokens.
//
// A record that fails to unmarshal is SKIPPED, not fatal, for the same reason
// findAgentTokenHashLocked skips one: this walks the whole bucket, so aborting
// on the first bad row lets a single unparseable entry — a truncated write, a
// hand-edited DB, a record from a future schema — turn every listing into a
// 500 for EVERY tenant of the deployment, and for the operator's own
// `mcpproxy token list` with it. Skipping degrades the blast radius to "that
// one token is not listed". The skip is logged at WARN with the bucket key so
// an operator can find the row; that key is an HMAC hash, not a credential.
func (m *Manager) ListAgentTokens() ([]auth.AgentToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var tokens []auth.AgentToken

	err := m.db.db.View(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return nil
		}

		return tokenBucket.ForEach(func(k, v []byte) error {
			var token auth.AgentToken
			if err := json.Unmarshal(v, &token); err != nil {
				if m.logger != nil {
					m.logger.Warnw("skipping unparseable agent token record",
						"bucket", AgentTokensBucket, "key", string(k), "error", err)
				}
				return nil
			}
			tokens = append(tokens, token)
			return nil
		})
	})

	return tokens, err
}

// RevokeAgentToken marks an OWNERLESS agent token as revoked by name.
// Equivalent to RevokeAgentTokenForOwner("", name).
func (m *Manager) RevokeAgentToken(name string) error {
	return m.RevokeAgentTokenForOwner("", name)
}

// RevokeAgentTokenForOwner marks the token called name owned by userID as
// revoked. Returns ErrAgentTokenNotFound when the (owner, name) pair does not
// resolve, whether because it is absent or because it belongs to someone else.
func (m *Manager) RevokeAgentTokenForOwner(userID, name string) error {
	_, _, err := m.RevokeAgentTokenReport(userID, name)
	return err
}

// RevokeAgentTokenReport is RevokeAgentTokenForOwner that also returns the
// record as it was and as it is now, so a caller can tell whether the revoke
// changed anything (Spec 115: revoking an already-revoked token is changed:
// false). RevokedAt is stamped (UTC) the first time the token is revoked and is
// never overwritten by a later revoke.
func (m *Manager) RevokeAgentTokenReport(userID, name string) (before, after *auth.AgentToken, err error) {
	if name == "" {
		return nil, nil, fmt.Errorf("agent token name cannot be empty")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	err = m.db.db.Update(func(tx *bbolt.Tx) error {
		// Resolve first; the scan must finish before the Put below.
		hash, token, err := m.findAgentTokenHashLocked(tx, userID, name)
		if err != nil {
			return err
		}
		if token == nil {
			return ErrAgentTokenNotFound
		}

		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrAgentTokenNotFound
		}

		// Spec 133: a legacy record gets its audit ref the first time a
		// reported transaction touches it, persisted with the revoke.
		if token.Kind == auth.KindClient {
			if err := noteClientChangeTx(tx, token.ClientID, token); err != nil {
				return err
			}
		}
		auth.EnsureAuditRef(token)
		prior := *token
		before = &prior
		markRevoked(token, time.Now())

		updatedData, err := json.Marshal(token)
		if err != nil {
			return fmt.Errorf("failed to marshal agent token: %w", err)
		}

		if err := tokenBucket.Put(hash, updatedData); err != nil {
			return err
		}
		after = token
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	after.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return before, after, nil
}

// markRevoked flips Revoked and stamps RevokedAt the first time only (Spec 115
// data-model §1: RevokedAt is never overwritten). A legacy record that was
// revoked before RevokedAt existed keeps no stamp: the true time is unknown.
func markRevoked(t *auth.AgentToken, now time.Time) {
	if t.Revoked {
		return
	}
	t.Revoked = true
	at := now.UTC()
	t.RevokedAt = &at
}

// RevokeAgentTokensForOwner marks every token owned by userID as revoked and
// returns how many it changed. An owner with no tokens is not an error.
//
// It is the credential half of disabling a user. The owner gate
// (SetAgentTokenOwnerGate) already stops a disabled user's tokens the moment
// they are disabled, but the gate is a live check: RE-ENABLING the account
// would hand every previously minted token straight back, including the one
// that caused the disable. Since disabling is the documented remediation for a
// compromised account, the credentials minted under it are burned outright.
// Revoked is a soft delete — the records stay, so the operator can still see
// what existed — and the owner mints new tokens after being re-enabled.
//
// userID must not be empty: "" is the OWNERLESS namespace, i.e. every
// personal-edition token, and a bulk revoke of it would be an outage rather
// than a remediation.
func (m *Manager) RevokeAgentTokensForOwner(userID string) (int, error) {
	if userID == "" {
		return 0, fmt.Errorf("agent token owner cannot be empty")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	revoked := 0

	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return nil
		}

		// Collect first: bbolt forbids mutating a bucket while iterating it.
		type pending struct {
			hash  []byte
			token auth.AgentToken
		}
		var todo []pending

		err := tokenBucket.ForEach(func(k, v []byte) error {
			var token auth.AgentToken
			if err := json.Unmarshal(v, &token); err != nil {
				// Same tolerance as every other full-bucket walk here: one
				// corrupt row must not abort a security remediation for the
				// rows that ARE parseable.
				if m.logger != nil {
					m.logger.Warnw("skipping unparseable agent token record",
						"bucket", AgentTokensBucket, "key", string(k), "error", err)
				}
				return nil
			}
			if token.UserID != userID || token.Revoked {
				return nil
			}
			todo = append(todo, pending{hash: append([]byte(nil), k...), token: token})
			return nil
		})
		if err != nil {
			return err
		}

		now := time.Now()
		for i := range todo {
			markRevoked(&todo[i].token, now)
			data, err := json.Marshal(todo[i].token)
			if err != nil {
				return fmt.Errorf("failed to marshal agent token: %w", err)
			}
			if err := tokenBucket.Put(todo[i].hash, data); err != nil {
				return fmt.Errorf("failed to revoke agent token: %w", err)
			}
			revoked++
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	return revoked, nil
}

// DeleteAgentToken permanently removes an agent token, deleting both the record
// in the "agent_tokens" bucket and the name->hash mapping in "agent_token_names".
// Unlike RevokeAgentToken (a soft delete that keeps the record), this frees the
// name so a new token can be created with the same name. Returns an error if the
// token does not exist.
func (m *Manager) DeleteAgentToken(name string) error {
	return m.DeleteAgentTokenForOwner("", name)
}

// DeleteAgentTokenForOwner permanently removes the token called name owned by
// userID. Returns ErrAgentTokenNotFound when the (owner, name) pair does not
// resolve, whether because it is absent or because it belongs to someone else.
func (m *Manager) DeleteAgentTokenForOwner(userID, name string) error {
	_, err := m.DeleteAgentTokenReport(userID, name)
	return err
}

// DeleteAgentTokenReport is DeleteAgentTokenForOwner that also returns the
// record the transaction deleted (Spec 133 rule 1: the audit line reports
// what the storage transaction changed). A legacy record with no audit ref
// gets one for the report; it is not persisted, the record is gone.
func (m *Manager) DeleteAgentTokenReport(userID, name string) (*auth.AgentToken, error) {
	if name == "" {
		return nil, fmt.Errorf("agent token name cannot be empty")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	var deleted *auth.AgentToken
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		// Resolve first; the scan must finish before any Delete below.
		hash, token, err := m.findAgentTokenHashLocked(tx, userID, name)
		if err != nil {
			return err
		}
		if token == nil {
			return ErrAgentTokenNotFound
		}

		// Drop the legacy owner-blind index entry only when it points at THIS
		// record, so a delete can never remove another owner's mapping. For an
		// ownerless token that is the entry CreateAgentToken wrote; for a
		// user-owned token it clears a stale pre-upgrade entry, if any.
		if nameBucket := tx.Bucket([]byte(AgentTokenNamesBucket)); nameBucket != nil {
			if indexed := nameBucket.Get([]byte(name)); indexed != nil && string(indexed) == string(hash) {
				if err := nameBucket.Delete([]byte(name)); err != nil {
					return fmt.Errorf("failed to delete agent token name mapping: %w", err)
				}
			}
		}

		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket != nil {
			if err := tokenBucket.Delete(hash); err != nil {
				return fmt.Errorf("failed to delete agent token: %w", err)
			}
		}

		if token.Kind == auth.KindClient {
			if err := noteClientChangeTx(tx, token.ClientID, token); err != nil {
				return err
			}
		}
		auth.EnsureAuditRef(token)
		deleted = token
		return nil
	})
	if err != nil {
		return nil, err
	}
	deleted.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return deleted, nil
}

// RegenerateAgentToken creates a new hash for an existing token, preserving
// configuration (name, permissions, allowed servers, expiry). It removes the
// old hash entry and creates a new one with the new raw token's hash.
// Returns the updated token record.
func (m *Manager) RegenerateAgentToken(name string, newRawToken string, hmacKey []byte) (*auth.AgentToken, error) {
	return m.RegenerateAgentTokenForOwner("", name, newRawToken, hmacKey, nil)
}

// RegenerateAgentTokenForOwner regenerates the token called name owned by
// userID. Returns ErrAgentTokenNotFound when the (owner, name) pair does not
// resolve, whether because it is absent or because it belongs to someone else.
//
// narrowScope, when non-nil, is applied to the stored AllowedServers inside the
// same transaction that rotates the hash, and its result is persisted. It exists
// because a token's server scope is decided once, at mint time, and nothing
// re-checks it afterwards: un-sharing a server does not revoke the grants
// already written into live tokens. Rotation is the one moment the owner's
// current entitlement is known, so the server edition passes a filter that drops
// anything they may no longer reach (see resolveTokenServerScope).
//
// The hook can only ever NARROW, and that is ENFORCED here rather than merely
// documented: whatever it returns is intersected with the token's stored
// AllowedServers by intersectAllowedServers before anything is persisted. A
// future caller that returned a wider list — or a constant, or the entitled set
// itself — therefore cannot turn rotation, the one operation that is supposed to
// be scope-neutral, into a privilege escalation. Hooks are still expected to
// behave; the intersection is what makes misbehaving harmless instead of
// load-bearing on a comment.
//
// The hook MUST NOT do I/O: it runs inside a write transaction while m.mu is
// held, so the caller computes the entitled set before the call and passes a
// pure filter.
func (m *Manager) RegenerateAgentTokenForOwner(userID, name string, newRawToken string, hmacKey []byte, narrowScope func([]string) []string) (*auth.AgentToken, error) {
	_, after, err := m.RegenerateAgentTokenReport(userID, name, newRawToken, hmacKey, narrowScope)
	return after, err
}

// RegenerateAgentTokenReport is RegenerateAgentTokenForOwner that also returns
// the record as the rotating transaction read it (Spec 133: the old display
// prefix comes from the transaction, not from a read before it). A legacy
// record gets its audit ref here, persisted with the rotation.
func (m *Manager) RegenerateAgentTokenReport(userID, name string, newRawToken string, hmacKey []byte, narrowScope func([]string) []string) (before, after *auth.AgentToken, err error) {
	if name == "" {
		return nil, nil, fmt.Errorf("agent token name cannot be empty")
	}

	newHash := auth.HashToken(newRawToken, hmacKey)
	newPrefix := auth.TokenPrefix(newRawToken)

	m.mu.Lock()
	defer m.mu.Unlock()

	var updated, prior *auth.AgentToken

	err = m.db.db.Update(func(tx *bbolt.Tx) error {
		// Resolve first; the scan must finish before the Delete/Put below.
		oldHash, token, err := m.findAgentTokenHashLocked(tx, userID, name)
		if err != nil {
			return err
		}
		if token == nil {
			return ErrAgentTokenNotFound
		}

		// A kind=client record must never go through the generic, name-based
		// regenerate path: it mints an mcp_agt_ secret and leaves
		// Kind/ClientID/ProfileMode as-is, which bricks the credential
		// forever (see ErrClientCredentialRegenerateRefused). Checked before
		// the Revoked branch below since this is a structural kind mismatch,
		// not a revocation state.
		if token.Kind == auth.KindClient {
			return ErrClientCredentialRegenerateRefused
		}

		// A revoked token is BURNED, and rotation must not resurrect it.
		//
		// This used to set Revoked = false, which quietly made regenerate an
		// un-revoke by another name — and across a privilege boundary.
		// Disabling a user revokes every token they minted precisely so that
		// re-enabling the account cannot hand back the credential that may be
		// why it was disabled (see RevokeAgentTokensForOwner and the enableUser
		// handler, which documents exactly that). But regenerate is a TENANT
		// operation: once re-enabled, the owner could name the burned token and
		// get a working secret for the very record an admin had burned,
		// contradicting the guarantee enable makes. Deletion frees the name, so
		// creating a fresh token is the supported path and nothing is stuck.
		if token.Revoked {
			return ErrAgentTokenRevoked
		}

		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrAgentTokenNotFound
		}

		auth.EnsureAuditRef(token)
		snapshot := *token
		prior = &snapshot

		// Remove old hash entry
		if err := tokenBucket.Delete(oldHash); err != nil {
			return fmt.Errorf("failed to delete old agent token hash: %w", err)
		}

		// Update token with new hash and prefix. Revoked is deliberately NOT
		// touched: it is false here, because a revoked token was refused above.
		token.TokenHash = newHash
		token.TokenPrefix = newPrefix
		rotatedAt := time.Now().UTC()
		token.RotatedAt = &rotatedAt

		// Re-apply the caller's current server entitlement, if they supplied
		// one. Narrowing only, enforced by the intersection below rather than
		// trusted from the hook; see the doc comment.
		if narrowScope != nil {
			token.AllowedServers = intersectAllowedServers(token.AllowedServers, narrowScope(token.AllowedServers))
		}

		updatedData, err := json.Marshal(token)
		if err != nil {
			return fmt.Errorf("failed to marshal agent token: %w", err)
		}

		// Store with new hash key
		if err := tokenBucket.Put([]byte(newHash), updatedData); err != nil {
			return fmt.Errorf("failed to store regenerated agent token: %w", err)
		}

		// Keep the legacy owner-blind index in step, without ever stomping an
		// entry that belongs to somebody else.
		//
		// Two ways to earn the Put, and `userID == ""` is not one of them. That
		// disjunct claimed the slot for any ownerless rotation regardless of
		// what the entry held — including the pre-upgrade server-edition entry
		// the AgentTokenNamesBucket comment promises to leave intact, which on
		// a rollback is a live tenant's token. It also contradicted the two
		// sibling paths: create goes through claimAgentTokenNameSlot and delete
		// requires the entry to point at the record being removed, so regenerate
		// was the one maintenance path that could strand a rollback.
		//
		//  1. The entry still points at THIS record (its hash is oldHash) —
		//     true for an owned token whose name predates per-owner scoping,
		//     and the ordinary case for an ownerless one. Keeping it in step is
		//     the whole point of the index.
		//  2. The token is ownerless AND the slot is free or DANGLES — the same
		//     rule create applies, so an ownerless token whose index entry went
		//     missing can re-establish it without displacing a live record.
		//     Evaluated after the Delete/Put above, so an entry pointing at
		//     oldHash already reads as dangling; case 1 is what makes the
		//     intent explicit rather than incidental.
		//
		// Declining the Put costs this token nothing: findAgentTokenHashLocked
		// resolves by scan and never reads this index.
		if nameBucket := tx.Bucket([]byte(AgentTokenNamesBucket)); nameBucket != nil {
			indexed := nameBucket.Get([]byte(name))
			repoint := indexed != nil && string(indexed) == string(oldHash)
			if !repoint && userID == "" {
				repoint = claimAgentTokenNameSlot(tx, nameBucket, name)
			}
			if repoint {
				if err := nameBucket.Put([]byte(name), []byte(newHash)); err != nil {
					return fmt.Errorf("failed to update agent token name mapping: %w", err)
				}
			}
		}

		updated = token
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	updated.CommittedAt = time.Now().UTC() // after the commit, under m.mu
	return prior, updated, nil
}

// intersectAllowedServers returns the entries of proposed that the token's
// current scope already granted. It is the storage-side enforcement of the
// narrow-only contract on RegenerateAgentTokenForOwner's hook: the result can
// never grant a server the token could not already reach, whatever the hook
// returns.
//
// A stored "*" is treated as granting everything, so replacing it with a
// concrete list is a narrowing and survives the intersection intact. That case
// is not hypothetical: it is exactly how a token minted before per-owner
// scoping existed — carrying a bare "*" — gets its unbounded grant converted
// into a bounded one on its first rotation. Without the wildcard rule the
// intersection would empty such a token instead, quietly bricking it.
//
// Order and duplicates follow proposed, so the hook still decides the shape of
// the list it is allowed to produce.
//
// The result is NEVER nil (Spec 107 FR-006): an empty intersection and an
// empty `proposed` both return []string{}, so no consumer can read "nothing
// survived" as "no restriction" (the preflight two-semantics trap).
func intersectAllowedServers(current, proposed []string) []string {
	if len(proposed) == 0 {
		return []string{}
	}

	granted := make(map[string]struct{}, len(current))
	wildcard := false
	for _, name := range current {
		if name == "*" {
			wildcard = true
		}
		granted[name] = struct{}{}
	}

	out := make([]string, 0, len(proposed))
	seen := make(map[string]struct{}, len(proposed))
	for _, name := range proposed {
		if !wildcard {
			if _, ok := granted[name]; !ok {
				continue
			}
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}

	return out
}

// UpdateAgentTokenLastUsed updates the LastUsedAt timestamp for an OWNERLESS
// token identified by name.
//
// Deprecated: token names are unique only within an owner, so a bare name is
// ambiguous in the server edition. Authentication paths hold the validated
// record and must call UpdateAgentTokenLastUsedByHash instead.
func (m *Manager) UpdateAgentTokenLastUsed(name string) error {
	if name == "" {
		return fmt.Errorf("agent token name cannot be empty")
	}

	m.mu.RLock()
	token, err := func() (*auth.AgentToken, error) {
		defer m.mu.RUnlock()
		var found *auth.AgentToken
		err := m.db.db.View(func(tx *bbolt.Tx) error {
			_, t, err := m.findAgentTokenHashLocked(tx, "", name)
			found = t
			return err
		})
		return found, err
	}()
	if err != nil {
		return err
	}
	if token == nil {
		return ErrAgentTokenNotFound
	}

	return m.UpdateAgentTokenLastUsedByHash(token.TokenHash)
}

// UpdateAgentTokenLastUsedByHash updates the LastUsedAt timestamp for the token
// stored under the given HMAC hash. The hash is the authoritative, unambiguous
// key: unlike a name it is unique across owners, so this cannot stamp another
// tenant's token.
func (m *Manager) UpdateAgentTokenLastUsedByHash(hash string) error {
	if hash == "" {
		return fmt.Errorf("agent token hash cannot be empty")
	}

	now := time.Now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	return m.db.db.Update(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return ErrAgentTokenNotFound
		}

		data := tokenBucket.Get([]byte(hash))
		if data == nil {
			return ErrAgentTokenNotFound
		}

		var token auth.AgentToken
		if err := json.Unmarshal(data, &token); err != nil {
			return fmt.Errorf("failed to unmarshal agent token: %w", err)
		}

		token.LastUsedAt = &now

		updatedData, err := json.Marshal(token)
		if err != nil {
			return fmt.Errorf("failed to marshal agent token: %w", err)
		}

		return tokenBucket.Put([]byte(hash), updatedData)
	})
}

// GetAgentTokenCount returns the number of stored agent tokens.
func (m *Manager) GetAgentTokenCount() (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var count int

	err := m.db.db.View(func(tx *bbolt.Tx) error {
		tokenBucket := tx.Bucket([]byte(AgentTokensBucket))
		if tokenBucket == nil {
			return nil
		}
		count = tokenBucket.Stats().KeyN
		return nil
	})

	return count, err
}

// OwnerResolution is the single answer the server edition gives about an
// owned token's owner on every authentication (Spec 107 FR-004,
// contracts/entitlement-predicate.md §2, data-model.md §6). It replaces the
// two callbacks that used to run in sequence (an owner gate returning only
// `active`, then a scope resolver that loaded the same user record again):
// one store read now yields the owner's liveness, identity, live role and
// the NARROWED grant together.
type OwnerResolution struct {
	// Active is false when the owner record is missing or disabled — the
	// token is refused with ErrAgentTokenOwnerInactive.
	Active bool
	// UserID, Email, Provider and Role describe the owner as of now; Role is
	// derived live from admin_emails. They are stamped on the returned
	// token's non-persisted Owner* fields, never written to the store.
	UserID, Email  string
	Provider, Role string
	// Entitled is the ALREADY NARROWED grant: narrowScopeToEntitled(granted,
	// entitledServerNamesFor(user, isAdmin), isAdmin). Non-nil. ["*"] stays
	// literal for an administrator, is materialised into the entitlement set
	// for a tenant, and is [] when nothing survives. It MUST NOT be the raw
	// whole-configuration list: intersectAllowedServers treats a stored "*"
	// as "take every entry of proposed", so an administrator's literal star
	// would be frozen into a snapshot of the current configuration (FR-009).
	Entitled []string
}

// AgentTokenOwnerResolver answers OwnerResolution for the owner of a token
// whose stored grant is `granted`. It is consulted on the authentication hot
// path — exactly ONCE per ValidateAgentToken — so it must be one keyed store
// read and the entitlement computation, no more. It is called ONLY for owned
// tokens (UserID != ""), never for the personal edition's ownerless ones.
//
// Errors fail CLOSED: a resolver that cannot answer denies the token
// (ErrAgentTokenScopeUnavailable), or ErrAgentTokenOwnerInactive when the
// error wraps that sentinel (the resolver's own owner-store read failed —
// "cannot read the owner" and "owner is gone" refuse the same way).
type AgentTokenOwnerResolver func(userID string, granted []string) (OwnerResolution, error)

// SetAgentTokenOwnerResolver installs the single owner resolution
// ValidateAgentToken consults for every OWNED agent token. Passing nil
// removes it. Safe to call at any time.
//
// It exists because a token's authorisation is decided once, when the token
// is minted, and nothing re-checked the identity behind it afterwards.
// Disabling a user is the documented remediation for a compromised account
// — it revokes their sessions and stops their JWTs — but the agent tokens
// they minted are separate records that kept authenticating. The resolver
// closes that (the token is only as live as its owner) and, in the same
// read, re-derives the owner's current entitlement so every authentication
// receives a fresh, narrow-only intersection (Spec 106 FR-004).
//
// It FAILS CLOSED. The personal edition installs no resolver and is
// unaffected — its tokens are all ownerless.
func (m *Manager) SetAgentTokenOwnerResolver(resolve AgentTokenOwnerResolver) {
	m.ownerResolver.Store(resolve)
}

// agentTokenOwnerResolver returns the installed resolver, or nil.
func (m *Manager) agentTokenOwnerResolver() AgentTokenOwnerResolver {
	v := m.ownerResolver.Load()
	if v == nil {
		return nil
	}
	resolve, _ := v.(AgentTokenOwnerResolver)
	return resolve
}

// tokenGeneration is a short, collision-resistant id of a secret, taken from
// its keyed hash. It reveals nothing a holder of the hash did not have.
func tokenGeneration(hash string) string {
	const n = 24 // 96 bits of the hex-encoded HMAC
	if len(hash) <= n {
		return hash
	}
	return hash[:n]
}

// ValidateAgentToken hashes the raw token and looks it up in storage.
// Returns the token if found and valid (not expired, not revoked) and its owner
// is still allowed to authenticate.
// Returns an error describing why validation failed.
func (m *Manager) ValidateAgentToken(rawToken string, hmacKey []byte) (*auth.AgentToken, error) {
	claimedKind, ok := auth.ValidateAnyTokenFormat(rawToken)
	if !ok {
		return nil, fmt.Errorf("invalid token format")
	}

	hash := auth.HashToken(rawToken, hmacKey)

	token, err := m.GetAgentTokenByHash(hash)
	if err != nil {
		return nil, fmt.Errorf("failed to look up token: %w", err)
	}
	if token == nil {
		// A client credential mid staged-rotation authenticates by its
		// pending hash too (FR-021a): both the old and new secrets are
		// valid until finalize. Checked only when the primary hash misses,
		// so an already-promoted secret never pays this extra lookup.
		if claimedKind == auth.KindClient {
			if pending, perr := m.getAgentTokenByPendingHashLocked(hash); perr == nil && pending != nil {
				token = pending
				// Spec 124 FR-009: the request carries the prefix of the
				// secret it presented, not the old secret's.
				token.MatchedPrefix = pending.PendingPrefix
			}
		}
		if token == nil {
			return nil, fmt.Errorf("token not found")
		}
	}

	// Spec 124 FR-009: the generation of the secret that authenticated, from
	// its hash (primary or pending), so two secrets of one credential never
	// share a work session even when their display prefixes collide.
	token.MatchedGeneration = tokenGeneration(hash)

	if token.IsRevoked() {
		return nil, fmt.Errorf("token has been revoked")
	}

	if token.IsExpired() {
		return nil, fmt.Errorf("token has expired")
	}

	return m.checkValidatedToken(token, claimedKind)
}

// RevalidateAgentToken re-checks, without the raw secret, a credential that
// authenticated earlier with the secret of the given generation (Spec 139
// PR-2: a long-lived MCP listener before each notification). The record
// called name (owned by userID; "" for personal-edition tokens) must still
// hold that secret, as its primary or (for a client credential mid staged
// rotation) pending hash, and pass every check ValidateAgentToken applies
// after the lookup: not revoked, not expired, the FR-021 invariants and a
// live owner with the narrowed grant.
func (m *Manager) RevalidateAgentToken(userID, name, generation string) (*auth.AgentToken, error) {
	return m.RevalidateAgentTokenKind(userID, name, generation, "")
}

// RevalidateAgentTokenKind is RevalidateAgentToken that also requires the
// record to still be of the kind that authenticated (KindAgent or
// KindClient; "" checks nothing).
func (m *Manager) RevalidateAgentTokenKind(userID, name, generation, kind string) (*auth.AgentToken, error) {
	if generation == "" {
		return nil, fmt.Errorf("token generation missing")
	}
	token, err := m.GetAgentTokenByOwnerAndName(userID, name)
	if err != nil {
		return nil, fmt.Errorf("failed to look up token: %w", err)
	}
	if token == nil {
		return nil, fmt.Errorf("token not found")
	}
	claimedKind := token.Kind
	if claimedKind == "" {
		claimedKind = auth.KindAgent
	}
	if kind != "" && kind != claimedKind {
		return nil, fmt.Errorf("token kind changed")
	}
	switch {
	case token.TokenHash != "" && tokenGeneration(token.TokenHash) == generation:
	case claimedKind == auth.KindClient && token.PendingHash != "" && tokenGeneration(token.PendingHash) == generation:
		token.MatchedPrefix = token.PendingPrefix
	default:
		return nil, fmt.Errorf("token secret changed")
	}
	token.MatchedGeneration = generation
	if token.IsRevoked() {
		return nil, fmt.Errorf("token has been revoked")
	}
	if token.IsExpired() {
		return nil, fmt.Errorf("token has expired")
	}
	return m.checkValidatedToken(token, claimedKind)
}

// checkValidatedToken is the part of authentication that follows the lookup:
// the FR-021 invariants and the owner gate.
func (m *Manager) checkValidatedToken(token *auth.AgentToken, claimedKind string) (*auth.AgentToken, error) {
	// FR-021 fail-closed invariants, checked on EVERY authentication (not
	// only at mint time): a violation never degrades to a regular wildcard
	// agent token.
	if err := auth.ValidateTokenInvariants(token, claimedKind); err != nil {
		if m.logger != nil {
			m.logger.Warnw("denying malformed credential record",
				"name", token.Name, "token_prefix", token.TokenPrefix)
		}
		return nil, err
	}

	// The identity behind the token must still be live, and its grant must
	// be re-narrowed to the owner's CURRENT entitlement. Checked LAST so a
	// revoked or expired token keeps its own, more specific answer, and so
	// the resolver is not consulted for credentials that were going to be
	// refused anyway. One resolver call per authentication (Spec 107
	// FR-004): liveness, identity, live role and the narrowed grant come
	// from the same store read.
	if token.UserID != "" {
		if resolve := m.agentTokenOwnerResolver(); resolve != nil {
			granted := append([]string(nil), token.AllowedServers...)
			res, err := resolve(token.UserID, append([]string(nil), granted...))
			if err != nil {
				// Fail closed: a user store that cannot answer must not mean
				// "yes". The owner-store failure keeps the owner-inactive
				// sentinel; anything else is the entitlement being unavailable.
				if m.logger != nil {
					m.logger.Warnw("denying agent token: owner resolution failed",
						"user_id", token.UserID, "token_prefix", token.TokenPrefix, "error", err)
				}
				if errors.Is(err, ErrAgentTokenOwnerInactive) {
					return nil, ErrAgentTokenOwnerInactive
				}
				return nil, ErrAgentTokenScopeUnavailable
			}
			if !res.Active {
				return nil, ErrAgentTokenOwnerInactive
			}
			// res.Entitled is already the narrowed grant; the intersection is
			// the storage-side narrow-only fence (intersect(["*"], ["*"]) =
			// ["*"], so an administrator's literal star survives).
			token.AllowedServers = intersectAllowedServers(granted, res.Entitled)
			token.OwnerEmail = res.Email
			token.OwnerProvider = res.Provider
			token.OwnerRole = res.Role
		}
	}

	return token, nil
}
