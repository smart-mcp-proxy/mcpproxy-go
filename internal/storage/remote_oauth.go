package storage

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"sort"
	"time"
	"unicode/utf8"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// Spec 145 PR-2: remote browser login, storage layer.
//
// Remote clients, registrations and grants live in their own LAZY buckets,
// apart from the Spec 132 ones, so a remote login never touches the loopback
// state (FR-037: no oauth_login_ever_used marker, no loopback sweep, no
// loopback binding) and remote pools and caps are separate (FR-027). Nothing
// is created until a remote write happens.
const (
	// RemoteOAuthClientsBucket holds remote clients, key client id.
	RemoteOAuthClientsBucket = "remote_oauth_clients"
	// RemoteOAuthRegistrationsBucket holds remote dynamic registrations.
	RemoteOAuthRegistrationsBucket = "remote_oauth_registrations"
	// RemoteOAuthGrantsBucket holds remote grants, key grant id.
	RemoteOAuthGrantsBucket = "remote_oauth_grants"
	// RemoteOAuthAccessIndexBucket maps a remote access-token hash to its grant.
	RemoteOAuthAccessIndexBucket = "remote_oauth_access_index"
)

// MaxUngrantedRemoteRegistrations caps remote registrations without a grant;
// at the cap the least recently used one is dropped (FR-027).
const MaxUngrantedRemoteRegistrations = 50

// Remote grant revoke reasons (beyond the Spec 132 ones).
const (
	RemoteRevokeOriginChanged = "origin_changed"
	RemoteRevokeReset         = "reset"
	RemoteRevokeForgotten     = "client_forgotten"
)

// Remote storage errors.
var (
	// ErrRemoteClientIDTaken: the id names a local client (API-key record or
	// browser-login binding), or a remote client when a local one is created.
	ErrRemoteClientIDTaken = errors.New("the client id is already used by another client")
	// ErrRemoteClientNotFound: no remote client with this id.
	ErrRemoteClientNotFound = errors.New("remote client not found")
	// ErrRemoteRegistrationGone: the remote registration is not stored.
	ErrRemoteRegistrationGone = errors.New("remote registration not found")
	// ErrRemoteBindingChanged: the remote client's profile is not the one
	// the approval was made for.
	ErrRemoteBindingChanged = errors.New("remote client binding changed since approval")
)

// RemoteOAuthClient is a remote client (FR-020): no API key, always locked to
// a named profile.
type RemoteOAuthClient struct {
	ClientID    string     `json:"client_id"`
	DisplayName string     `json:"display_name,omitempty"`
	Profile     string     `json:"profile"`
	CreatedAt   time.Time  `json:"created_at"`
	CreatedBy   OAuthActor `json:"created_by"`
	UpdatedAt   time.Time  `json:"updated_at"`
	// Native marks a desktop client: its sign-in may return to a loopback
	// address on the client's own machine (Spec 145 "Desktop clients").
	Native bool `json:"native,omitempty"`
}

// RemoteOAuthRegistration is a dynamic registration made by a remote request.
type RemoteOAuthRegistration struct {
	ClientID        string    `json:"client_id"`
	ReportedName    string    `json:"reported_name,omitempty"`
	RedirectURIs    []string  `json:"redirect_uris"`
	SoftwareID      string    `json:"software_id,omitempty"`
	SoftwareVersion string    `json:"software_version,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	LastUsedAt      time.Time `json:"last_used_at"`
	// Granted: a grant was stored for it; it left the unapproved pool.
	Granted bool `json:"granted,omitempty"`
}

// RemoteOAuthGrant is a remote login. Resource and Issuer are the public ones
// (FR-024); AbsoluteExpiresAt is the 90-day limit.
type RemoteOAuthGrant struct {
	GrantID           string     `json:"grant_id"`
	RegistrationID    string     `json:"registration_id"`
	Client            string     `json:"client"`
	RedirectURI       string     `json:"redirect_uri"`
	Resource          string     `json:"resource"`
	Issuer            string     `json:"issuer"`
	RefreshHash       string     `json:"refresh_hash"`
	RefreshPrefix     string     `json:"refresh_prefix"`
	AccessHash        string     `json:"access_hash"`
	DisplayPrefix     string     `json:"display_prefix"`
	AccessExpiresAt   time.Time  `json:"access_expires_at"`
	RefreshExpiresAt  time.Time  `json:"refresh_expires_at"`
	AbsoluteExpiresAt time.Time  `json:"absolute_expires_at"`
	ApprovedAt        time.Time  `json:"approved_at"`
	ApprovedBy        OAuthActor `json:"approved_by"`
	ApprovedProfile   string     `json:"approved_profile,omitempty"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
	Revoked           bool       `json:"revoked"`
	RevokedAt         *time.Time `json:"revoked_at,omitempty"`
	RevokeReason      string     `json:"revoke_reason,omitempty"`
}

// Live reports whether the grant can still be used at now.
func (g *RemoteOAuthGrant) Live(now time.Time) bool {
	return g != nil && !g.Revoked && !g.Expired(now)
}

// Expired reports whether the grant's refresh token or absolute lifetime has
// run out at now, whether or not it was revoked.
func (g *RemoteOAuthGrant) Expired(now time.Time) bool {
	return !g.RefreshExpiresAt.After(now) || !g.AbsoluteExpiresAt.After(now)
}

func remoteClientTx(tx *bbolt.Tx, id string) (*RemoteOAuthClient, error) {
	var c RemoteOAuthClient
	ok, err := oauthGetJSON(tx, RemoteOAuthClientsBucket, id, &c)
	if err != nil || !ok {
		return nil, err
	}
	return &c, nil
}

// remoteClientExistsTx reports whether id is a remote client. Local client
// creation (API-key mint, browser-login commit) refuses such an id.
func remoteClientExistsTx(tx *bbolt.Tx, id string) (bool, error) {
	c, err := remoteClientTx(tx, id)
	return c != nil, err
}

func getRemoteGrantTx(tx *bbolt.Tx, id string) (*RemoteOAuthGrant, error) {
	var g RemoteOAuthGrant
	ok, err := oauthGetJSON(tx, RemoteOAuthGrantsBucket, id, &g)
	if err != nil || !ok {
		return nil, err
	}
	return &g, nil
}

func putRemoteGrantTx(tx *bbolt.Tx, g *RemoteOAuthGrant) error {
	return oauthPutJSON(tx, RemoteOAuthGrantsBucket, g.GrantID, g)
}

func putRemoteAccessIndexTx(tx *bbolt.Tx, hash, grantID string) error {
	b, err := tx.CreateBucketIfNotExists([]byte(RemoteOAuthAccessIndexBucket))
	if err != nil {
		return err
	}
	return b.Put([]byte(hash), []byte(grantID))
}

func deleteRemoteAccessIndexTx(tx *bbolt.Tx, hash string) error {
	b := tx.Bucket([]byte(RemoteOAuthAccessIndexBucket))
	if b == nil || hash == "" {
		return nil
	}
	return b.Delete([]byte(hash))
}

func revokeRemoteGrantTx(tx *bbolt.Tx, g *RemoteOAuthGrant, reason string, now time.Time) (bool, error) {
	if g.Revoked {
		return false, nil
	}
	t := now.UTC()
	g.Revoked, g.RevokedAt, g.RevokeReason = true, &t, reason
	if err := deleteRemoteAccessIndexTx(tx, g.AccessHash); err != nil {
		return false, err
	}
	return true, putRemoteGrantTx(tx, g)
}

// --- clients -------------------------------------------------------------------------

// CreateRemoteOAuthClient stores a new remote client. The id must not be a
// remote client already, nor a local one (any API-key record or browser-login
// binding of that id).
func (m *Manager) CreateRemoteOAuthClient(c RemoteOAuthClient) error {
	if !auth.ValidClientID(c.ClientID) {
		return fmt.Errorf("invalid client id %q", c.ClientID)
	}
	if c.Profile == "" {
		return fmt.Errorf("a remote client needs a named profile")
	}
	if utf8.RuneCountInString(c.DisplayName) > auth.MaxClientDisplayName {
		return fmt.Errorf("client display name is too long")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		if ok, err := remoteClientExistsTx(tx, c.ClientID); err != nil {
			return err
		} else if ok {
			return ErrRemoteClientIDTaken
		}
		if _, rec, err := findClientTokenRecordLocked(tx, c.ClientID); err != nil {
			return err
		} else if rec != nil {
			return ErrRemoteClientIDTaken
		}
		if b, err := getOAuthBindingTx(tx, c.ClientID); err != nil {
			return err
		} else if b != nil {
			return ErrRemoteClientIDTaken
		}
		c.CreatedAt = c.CreatedAt.UTC()
		c.UpdatedAt = c.CreatedAt
		return oauthPutJSON(tx, RemoteOAuthClientsBucket, c.ClientID, &c)
	})
}

// GetRemoteOAuthClient returns the remote client, or nil when there is none.
func (m *Manager) GetRemoteOAuthClient(id string) (*RemoteOAuthClient, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out *RemoteOAuthClient
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		var err error
		out, err = remoteClientTx(tx, id)
		return err
	})
	return out, err
}

// ListRemoteOAuthClients returns every remote client, sorted by id.
func (m *Manager) ListRemoteOAuthClients() ([]RemoteOAuthClient, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []RemoteOAuthClient
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		return oauthForEach(tx, RemoteOAuthClientsBucket, func(_ string, c RemoteOAuthClient) error {
			out = append(out, c)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ClientID < out[j].ClientID })
	return out, err
}

// SetRemoteOAuthClientProfile rebinds a remote client to profile.
func (m *Manager) SetRemoteOAuthClientProfile(id, profile string, now time.Time) error {
	if profile == "" {
		return fmt.Errorf("a remote client needs a named profile")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		c, err := remoteClientTx(tx, id)
		if err != nil {
			return err
		}
		if c == nil {
			return ErrRemoteClientNotFound
		}
		c.Profile, c.UpdatedAt = profile, now.UTC()
		return oauthPutJSON(tx, RemoteOAuthClientsBucket, id, c)
	})
}

// SetRemoteOAuthClientNative sets or clears the desktop-client flag.
func (m *Manager) SetRemoteOAuthClientNative(id string, native bool, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		c, err := remoteClientTx(tx, id)
		if err != nil {
			return err
		}
		if c == nil {
			return ErrRemoteClientNotFound
		}
		c.Native, c.UpdatedAt = native, now.UTC()
		return oauthPutJSON(tx, RemoteOAuthClientsBucket, id, c)
	})
}

// RenameRemoteOAuthClientsProfile moves every remote client bound to from to
// to (a profile rename keeps the binding, FR-020a). It returns how many moved.
func (m *Manager) RenameRemoteOAuthClientsProfile(from, to string, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		if tx.Bucket([]byte(RemoteOAuthClientsBucket)) == nil {
			return nil
		}
		var moved []RemoteOAuthClient
		if err := oauthForEach(tx, RemoteOAuthClientsBucket, func(_ string, c RemoteOAuthClient) error {
			if c.Profile == from {
				c.Profile, c.UpdatedAt = to, now.UTC()
				moved = append(moved, c)
			}
			return nil
		}); err != nil {
			return err
		}
		for i := range moved {
			if err := oauthPutJSON(tx, RemoteOAuthClientsBucket, moved[i].ClientID, &moved[i]); err != nil {
				return err
			}
		}
		n = len(moved)
		return nil
	})
	return n, err
}

// DeleteRemoteOAuthClient forgets a remote client: its grants are revoked and
// deleted with it. It returns the grants that were not revoked, expired ones
// included.
func (m *Manager) DeleteRemoteOAuthClient(id string, now time.Time) ([]RemoteOAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var revoked []RemoteOAuthGrant
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		c, err := remoteClientTx(tx, id)
		if err != nil {
			return err
		}
		if c == nil {
			return ErrRemoteClientNotFound
		}
		var gone []RemoteOAuthGrant
		if err := oauthForEach(tx, RemoteOAuthGrantsBucket, func(_ string, g RemoteOAuthGrant) error {
			if g.Client == id {
				gone = append(gone, g)
			}
			return nil
		}); err != nil {
			return err
		}
		gb := tx.Bucket([]byte(RemoteOAuthGrantsBucket))
		for i := range gone {
			g := gone[i]
			if !g.Revoked {
				revoked = append(revoked, g)
			}
			if err := deleteRemoteAccessIndexTx(tx, g.AccessHash); err != nil {
				return err
			}
			if gb != nil {
				if err := gb.Delete([]byte(g.GrantID)); err != nil {
					return err
				}
			}
		}
		// The registrations of the deleted grants go back to the ungranted
		// pool (capped, least recently used dropped first) unless another
		// grant still uses them, so forgotten clients leave no rows that
		// never age out.
		regs := map[string]bool{}
		for _, g := range gone {
			regs[g.RegistrationID] = true
		}
		if err := oauthForEach(tx, RemoteOAuthGrantsBucket, func(_ string, g RemoteOAuthGrant) error {
			delete(regs, g.RegistrationID)
			return nil
		}); err != nil {
			return err
		}
		for rid := range regs {
			var reg RemoteOAuthRegistration
			ok, err := oauthGetJSON(tx, RemoteOAuthRegistrationsBucket, rid, &reg)
			if err != nil {
				return err
			}
			if ok && reg.Granted {
				reg.Granted = false
				if err := oauthPutJSON(tx, RemoteOAuthRegistrationsBucket, rid, &reg); err != nil {
					return err
				}
			}
		}
		if len(regs) > 0 {
			if err := trimUngrantedRemoteRegistrationsTx(tx, MaxUngrantedRemoteRegistrations); err != nil {
				return err
			}
		}
		return tx.Bucket([]byte(RemoteOAuthClientsBucket)).Delete([]byte(id))
	})
	return revoked, err
}

// trimUngrantedRemoteRegistrationsTx drops the least recently used ungranted
// registrations until at most keep remain.
func trimUngrantedRemoteRegistrationsTx(tx *bbolt.Tx, keep int) error {
	var ungranted []RemoteOAuthRegistration
	if err := oauthForEach(tx, RemoteOAuthRegistrationsBucket, func(_ string, r RemoteOAuthRegistration) error {
		if !r.Granted {
			ungranted = append(ungranted, r)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(ungranted) <= keep {
		return nil
	}
	sort.Slice(ungranted, func(i, j int) bool {
		if ungranted[i].LastUsedAt.Equal(ungranted[j].LastUsedAt) {
			return ungranted[i].ClientID < ungranted[j].ClientID
		}
		return ungranted[i].LastUsedAt.Before(ungranted[j].LastUsedAt)
	})
	rb := tx.Bucket([]byte(RemoteOAuthRegistrationsBucket))
	for _, r := range ungranted[:len(ungranted)-keep] {
		if err := rb.Delete([]byte(r.ClientID)); err != nil {
			return err
		}
	}
	return nil
}

// --- registrations ----------------------------------------------------------------------

// CreateRemoteOAuthRegistration stores a remote registration. At the cap of
// MaxUngrantedRemoteRegistrations the least recently used ungranted one is
// dropped first; granted registrations never count and are never dropped.
func (m *Manager) CreateRemoteOAuthRegistration(reg RemoteOAuthRegistration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		var exists RemoteOAuthRegistration
		if ok, err := oauthGetJSON(tx, RemoteOAuthRegistrationsBucket, reg.ClientID, &exists); err != nil {
			return err
		} else if ok {
			return ErrOAuthRegistrationExists
		}
		if err := trimUngrantedRemoteRegistrationsTx(tx, MaxUngrantedRemoteRegistrations-1); err != nil {
			return err
		}
		reg.CreatedAt = reg.CreatedAt.UTC()
		if reg.LastUsedAt.IsZero() {
			reg.LastUsedAt = reg.CreatedAt
		}
		reg.Granted = false
		return oauthPutJSON(tx, RemoteOAuthRegistrationsBucket, reg.ClientID, &reg)
	})
}

// GetRemoteOAuthRegistration returns the registration, or nil.
func (m *Manager) GetRemoteOAuthRegistration(id string) (*RemoteOAuthRegistration, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out *RemoteOAuthRegistration
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		var r RemoteOAuthRegistration
		ok, err := oauthGetJSON(tx, RemoteOAuthRegistrationsBucket, id, &r)
		if ok {
			out = &r
		}
		return err
	})
	return out, err
}

// TouchRemoteOAuthRegistration stamps the registration's last use (LRU).
func (m *Manager) TouchRemoteOAuthRegistration(id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		var r RemoteOAuthRegistration
		ok, err := oauthGetJSON(tx, RemoteOAuthRegistrationsBucket, id, &r)
		if err != nil || !ok {
			return err
		}
		r.LastUsedAt = at.UTC()
		return oauthPutJSON(tx, RemoteOAuthRegistrationsBucket, id, &r)
	})
}

// --- grants -----------------------------------------------------------------------------

// CommitRemoteOAuthGrant stores a remote login in one transaction: the
// registration must exist, the client must still be a remote client bound to
// expectProfile (the profile the approval was made for), and the grant is
// stored with its access index; the registration leaves the unapproved pool.
func (m *Manager) CommitRemoteOAuthGrant(g RemoteOAuthGrant, expectProfile string) error {
	if g.GrantID == "" || g.RegistrationID == "" || !auth.ValidClientID(g.Client) || g.AccessHash == "" || g.RefreshHash == "" {
		return fmt.Errorf("invalid remote login")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		var reg RemoteOAuthRegistration
		ok, err := oauthGetJSON(tx, RemoteOAuthRegistrationsBucket, g.RegistrationID, &reg)
		if err != nil {
			return err
		}
		if !ok {
			return ErrRemoteRegistrationGone
		}
		c, err := remoteClientTx(tx, g.Client)
		if err != nil {
			return err
		}
		if c == nil || c.Profile != expectProfile {
			return ErrRemoteBindingChanged
		}
		if prev, err := getRemoteGrantTx(tx, g.GrantID); err != nil {
			return err
		} else if prev != nil {
			return fmt.Errorf("grant %s already exists", g.GrantID)
		}
		g.Revoked, g.RevokedAt, g.RevokeReason = false, nil, ""
		if err := putRemoteGrantTx(tx, &g); err != nil {
			return err
		}
		if err := putRemoteAccessIndexTx(tx, g.AccessHash, g.GrantID); err != nil {
			return err
		}
		reg.Granted = true
		reg.LastUsedAt = g.ApprovedAt.UTC()
		return oauthPutJSON(tx, RemoteOAuthRegistrationsBucket, reg.ClientID, &reg)
	})
}

// GetRemoteOAuthGrant returns the grant, or ErrOAuthGrantNotFound.
func (m *Manager) GetRemoteOAuthGrant(id string) (*RemoteOAuthGrant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var g *RemoteOAuthGrant
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		var err error
		g, err = getRemoteGrantTx(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if g == nil {
		return nil, ErrOAuthGrantNotFound
	}
	return g, nil
}

// ListRemoteOAuthGrants returns every remote grant (clientID "" = all),
// newest approval first.
func (m *Manager) ListRemoteOAuthGrants(clientID string) ([]RemoteOAuthGrant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []RemoteOAuthGrant
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		return oauthForEach(tx, RemoteOAuthGrantsBucket, func(_ string, g RemoteOAuthGrant) error {
			if clientID == "" || g.Client == clientID {
				out = append(out, g)
			}
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ApprovedAt.After(out[j].ApprovedAt) })
	return out, err
}

// AuthenticateRemoteOAuthAccess resolves a remote access-token hash to a live
// grant (access, refresh and absolute lifetimes all after now, not revoked).
// Every failure is ErrOAuthGrantNotFound.
func (m *Manager) AuthenticateRemoteOAuthAccess(hash string, now time.Time) (*RemoteOAuthGrant, error) {
	if hash == "" {
		return nil, ErrOAuthGrantNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var g *RemoteOAuthGrant
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		idx := tx.Bucket([]byte(RemoteOAuthAccessIndexBucket))
		if idx == nil {
			return nil
		}
		id := idx.Get([]byte(hash))
		if id == nil {
			return nil
		}
		cand, err := getRemoteGrantTx(tx, string(id))
		if err != nil || cand == nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(cand.AccessHash), []byte(hash)) == 1 {
			g = cand
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if g == nil || !g.Live(now) || !g.AccessExpiresAt.After(now) {
		return nil, ErrOAuthGrantNotFound
	}
	return g, nil
}

// RotateRemoteOAuthRefresh is the remote refresh exchange in one transaction,
// with RotateOAuthRefresh's rules; the new refresh lifetime never passes the
// grant's absolute expiry.
func (m *Manager) RotateRemoteOAuthRefresh(grantID, presentedSecretHash, newRefreshHash, newRefreshPrefix, newAccessHash, newDisplayPrefix string, now time.Time, accessTTL, refreshTTL time.Duration) (RefreshOutcome, RemoteOAuthGrant, error) {
	now = now.UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	live := false
	if err := m.db.db.View(func(tx *bbolt.Tx) error {
		g, err := getRemoteGrantTx(tx, grantID)
		live = err == nil && presentedSecretHash != "" && g.Live(now)
		return err
	}); err != nil {
		return RefreshInvalid, RemoteOAuthGrant{}, err
	}
	if !live {
		return RefreshInvalid, RemoteOAuthGrant{}, nil
	}
	outcome := RefreshInvalid
	var result RemoteOAuthGrant
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		g, err := getRemoteGrantTx(tx, grantID)
		if err != nil {
			return err
		}
		if !g.Live(now) {
			return nil
		}
		if subtle.ConstantTimeCompare([]byte(presentedSecretHash), []byte(g.RefreshHash)) == 1 {
			if err := deleteRemoteAccessIndexTx(tx, g.AccessHash); err != nil {
				return err
			}
			g.RefreshHash, g.RefreshPrefix, g.AccessHash, g.DisplayPrefix = newRefreshHash, newRefreshPrefix, newAccessHash, newDisplayPrefix
			g.AccessExpiresAt = minTime(now.Add(accessTTL), g.AbsoluteExpiresAt)
			g.RefreshExpiresAt = minTime(now.Add(refreshTTL), g.AbsoluteExpiresAt)
			if err := putRemoteGrantTx(tx, g); err != nil {
				return err
			}
			if err := putRemoteAccessIndexTx(tx, g.AccessHash, g.GrantID); err != nil {
				return err
			}
			outcome, result = RefreshRotated, *g
			return nil
		}
		if _, err := revokeRemoteGrantTx(tx, g, OAuthRevokeReplay, now); err != nil {
			return err
		}
		outcome, result = RefreshReplay, *g
		return nil
	})
	if err != nil {
		return RefreshInvalid, RemoteOAuthGrant{}, err
	}
	return outcome, result, nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// RevokeRemoteOAuthGrant revokes one remote grant; it reports whether it
// changed.
func (m *Manager) RevokeRemoteOAuthGrant(id, reason string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		g, err := getRemoteGrantTx(tx, id)
		if err != nil {
			return err
		}
		if g == nil {
			return ErrOAuthGrantNotFound
		}
		changed, err = revokeRemoteGrantTx(tx, g, reason, now)
		return err
	})
	return changed, err
}

// RevokeRemoteOAuthGrantsWhere revokes every unrevoked remote grant match
// selects, expired ones included, and returns them.
func (m *Manager) RevokeRemoteOAuthGrantsWhere(match func(RemoteOAuthGrant) bool, reason string, now time.Time) ([]RemoteOAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []RemoteOAuthGrant
	// View first: nothing to revoke opens no write transaction.
	any := false
	if err := m.db.db.View(func(tx *bbolt.Tx) error {
		return oauthForEach(tx, RemoteOAuthGrantsBucket, func(_ string, g RemoteOAuthGrant) error {
			if !g.Revoked && match(g) {
				any = true
			}
			return nil
		})
	}); err != nil || !any {
		return nil, err
	}
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		var hit []RemoteOAuthGrant
		if err := oauthForEach(tx, RemoteOAuthGrantsBucket, func(_ string, g RemoteOAuthGrant) error {
			if !g.Revoked && match(g) {
				hit = append(hit, g)
			}
			return nil
		}); err != nil {
			return err
		}
		for i := range hit {
			if _, err := revokeRemoteGrantTx(tx, &hit[i], reason, now); err != nil {
				return err
			}
		}
		out = hit
		return nil
	})
	return out, err
}

// TouchRemoteOAuthGrant stamps a grant's last use (best effort).
func (m *Manager) TouchRemoteOAuthGrant(id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		g, err := getRemoteGrantTx(tx, id)
		if err != nil || g == nil {
			return err
		}
		t := at.UTC()
		g.LastUsedAt = &t
		return putRemoteGrantTx(tx, g)
	})
}

// RemoteOAuthBuckets lists the remote buckets (reset deletes them all).
var RemoteOAuthBuckets = []string{RemoteOAuthClientsBucket, RemoteOAuthRegistrationsBucket, RemoteOAuthGrantsBucket, RemoteOAuthAccessIndexBucket}

// ResetRemoteOAuthState deletes every remote client, registration and grant
// (FR-025a `oauth remote reset`). It returns the grants that were not
// revoked, expired ones included.
func (m *Manager) ResetRemoteOAuthState() ([]RemoteOAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var live []RemoteOAuthGrant
	present := false
	if err := m.db.db.View(func(tx *bbolt.Tx) error {
		for _, b := range RemoteOAuthBuckets {
			if tx.Bucket([]byte(b)) != nil {
				present = true
			}
		}
		return nil
	}); err != nil || !present {
		return nil, err
	}
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		if err := oauthForEach(tx, RemoteOAuthGrantsBucket, func(_ string, g RemoteOAuthGrant) error {
			if !g.Revoked {
				live = append(live, g)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, b := range RemoteOAuthBuckets {
			if tx.Bucket([]byte(b)) == nil {
				continue
			}
			if err := tx.DeleteBucket([]byte(b)); err != nil {
				return err
			}
		}
		return nil
	})
	return live, err
}
