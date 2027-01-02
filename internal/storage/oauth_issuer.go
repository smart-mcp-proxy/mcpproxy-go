package storage

import (
	stderrors "errors"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
)

// Spec 135 (FR-011–FR-013): which authorization server the credentials of an
// oauth_tokens row belong to. Not to be confused with the Spec 116 credential
// binding in oauth_binding.go, which says which server instance owns the row.

// OAuthIssuerBinding names an authorization server: the issuer, the discovery
// target it was selected from, and how it was found. A binding has all three
// or none.
type OAuthIssuerBinding struct {
	Issuer string
	Target string
	Source string // an oauth.IssuerSource
}

// ErrOAuthIssuerBindingPartial is returned for a binding with some but not
// all of its fields set. Such a stored row is corrupt, never "unbound".
var ErrOAuthIssuerBindingPartial = stderrors.New("oauth issuer binding is incomplete")

// IsZero reports whether b names no authorization server (a legacy row).
func (b OAuthIssuerBinding) IsZero() bool { return b == OAuthIssuerBinding{} }

func (b OAuthIssuerBinding) complete() bool {
	return b.Issuer != "" && b.Target != "" && b.Source != ""
}

// IssuerBinding returns the record's issuer binding, zero when it has none,
// and ErrOAuthIssuerBindingPartial when only part of it is stored.
func (o *OAuthTokenRecord) IssuerBinding() (OAuthIssuerBinding, error) {
	b := OAuthIssuerBinding{Issuer: o.Issuer, Target: o.DiscoveryTarget, Source: o.IssuerSource}
	if !b.IsZero() && !b.complete() {
		return OAuthIssuerBinding{}, ErrOAuthIssuerBindingPartial
	}
	return b, nil
}

// ClearIssuerBinding makes the record unbound. Only for a write that replaces
// both the grant and the client registration: credentials that stay must keep
// the issuer they belong to.
func (o *OAuthTokenRecord) ClearIssuerBinding() {
	o.Issuer, o.DiscoveryTarget, o.IssuerSource, o.MixUpProtected = "", "", "", false
}

// BindOAuthIssuer records issuer on the unbound record at serverKey, on its
// first use (FR-011). It writes only while server's row carries binding and
// the record is still unbound and at observedRev, the revision the caller
// read, in one transaction. It reports whether it bound; on false the caller
// must reload the record and check it against its own issuer, never use the
// credentials it read. A bound record has a new revision. staticSecrets are the
// configured client secrets in use with the record: those with no authorization
// server yet get issuer in the same write.
//
// A record over the seal limit (tokenseal.ErrPlaintextTooLarge, FR-011a) or
// one the key cannot open stays as it is, and the error is returned.
func (b *BoltDB) BindOAuthIssuer(serverKey, server string, binding commitview.CredentialBinding, observedRev uint64, issuer OAuthIssuerBinding, staticSecrets OAuthStaticSecrets) (bool, error) {
	if !issuer.complete() {
		return false, ErrOAuthIssuerBindingPartial
	}
	bound := false
	err := b.db.Update(func(tx *bbolt.Tx) error {
		rec, err := boundClearTx(tx, b.oauthKey, serverKey, server, binding, observedRev)
		if err != nil || rec == nil {
			return err
		}
		stored, err := rec.IssuerBinding()
		if err != nil || !stored.IsZero() {
			return err
		}
		rec.Issuer, rec.DiscoveryTarget, rec.IssuerSource = issuer.Issuer, issuer.Target, issuer.Source
		rec.MixUpProtected = false // no login under this binding checked a callback
		if _, err := bindStaticSecretsTx(tx, b.oauthKey, serverKey, server, binding, staticSecrets, issuer); err != nil {
			return err
		}
		bound = true
		return putOAuthRecord(tx.Bucket([]byte(OAuthTokenBucket)), b.oauthKey, serverKey, rec)
	})
	return bound && err == nil, err
}
