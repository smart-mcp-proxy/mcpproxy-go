package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tokenseal"
)

// OAuthStaticClientBindingsBucket records the authorization server each
// configured client credential was first used with (Spec 135 FR-012), apart
// from the sign-in, so that a logout does not free it for another server. The
// key is "<server>:<sha256 of the credential>". Entries follow a rename and go
// when the server is deleted or replaced, or when a new credential is recorded
// and theirs is no longer configured.
const OAuthStaticClientBindingsBucket = "oauth_static_client_bindings"

// ErrOAuthBindingSuperseded is returned to an instance whose server was
// replaced, or whose OAuth configuration changed, since it started.
var ErrOAuthBindingSuperseded = stderrors.New("the server's configuration changed meanwhile")

// OAuthStaticSecrets are the configured client credentials of a server's token
// requests, and the origin (scheme and host) those requests go to.
type OAuthStaticSecrets struct {
	Values      []string
	TokenOrigin string
}

// OAuthSecretIssuer is the authorization server a configured credential
// belongs to, and the origin of the token endpoint it was first used with. The
// latter matters when oauth.token_endpoint is configured: it then does not
// follow from the issuer.
type OAuthSecretIssuer struct {
	OAuthIssuerBinding
	TokenOrigin string
}

type staticSecretEntry struct {
	Issuer      string `json:"issuer"`
	Target      string `json:"target"`
	Source      string `json:"source"`
	TokenOrigin string `json:"token_origin,omitempty"`
}

func staticSecretKey(server, secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return []byte(server + ":" + hex.EncodeToString(sum[:]))
}

// OAuthStaticSecretIssuers returns the authorization server of each secret,
// zero when none is known yet. recorded reports that every one was read from
// its own entry, and not inferred from the stored sign-in, which a logout
// deletes. It writes nothing.
func (b *BoltDB) OAuthStaticSecretIssuers(serverKey, server string, binding commitview.CredentialBinding, secrets OAuthStaticSecrets) (issuers []OAuthSecretIssuer, recorded bool, err error) {
	err = b.db.View(func(tx *bbolt.Tx) error {
		issuers, recorded, err = staticSecretIssuersTx(tx, b.oauthKey, serverKey, server, binding, secrets)
		return err
	})
	return issuers, recorded, err
}

// BindOAuthStaticSecrets records issuer for every secret that has no
// authorization server yet and returns the one of each, which the caller must
// compare with its own. It writes only while server's row carries binding.
func (b *BoltDB) BindOAuthStaticSecrets(serverKey, server string, binding commitview.CredentialBinding, secrets OAuthStaticSecrets, issuer OAuthIssuerBinding) ([]OAuthSecretIssuer, error) {
	if !issuer.complete() {
		return nil, ErrOAuthIssuerBindingPartial
	}
	var out []OAuthSecretIssuer
	err := b.db.Update(func(tx *bbolt.Tx) error {
		allowed, _, err := oauthWriteAllowedTx(tx, server, binding)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrOAuthBindingSuperseded
		}
		out, err = bindStaticSecretsTx(tx, b.oauthKey, serverKey, server, binding, secrets, issuer)
		return err
	})
	return out, err
}

// bindStaticSecretsTx is BindOAuthStaticSecrets for a caller that has checked
// the credential binding.
func bindStaticSecretsTx(tx *bbolt.Tx, k *tokenseal.Key, serverKey, server string, binding commitview.CredentialBinding, secrets OAuthStaticSecrets, issuer OAuthIssuerBinding) ([]OAuthSecretIssuer, error) {
	if len(secrets.Values) == 0 {
		return nil, nil
	}
	out, _, err := staticSecretIssuersTx(tx, k, serverKey, server, binding, secrets)
	if err != nil {
		return nil, err
	}
	configured := map[string]bool{}
	for i, s := range secrets.Values {
		if out[i].IsZero() {
			out[i] = OAuthSecretIssuer{OAuthIssuerBinding: issuer, TokenOrigin: secrets.TokenOrigin}
		}
		configured[string(staticSecretKey(server, s))] = true
	}
	prefix := []byte(server + ":")
	if _, err := deleteKeysTx(tx, OAuthStaticClientBindingsBucket, func(key, _ []byte) bool {
		return bytes.HasPrefix(key, prefix) && !configured[string(key)]
	}); err != nil {
		return nil, err
	}
	bucket := tx.Bucket([]byte(OAuthStaticClientBindingsBucket))
	for i, s := range secrets.Values {
		data, err := json.Marshal(staticSecretEntry{Issuer: out[i].Issuer, Target: out[i].Target, Source: out[i].Source, TokenOrigin: out[i].TokenOrigin})
		if err != nil {
			return nil, err
		}
		if err := bucket.Put(staticSecretKey(server, s), data); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func staticSecretIssuersTx(tx *bbolt.Tx, k *tokenseal.Key, serverKey, server string, binding commitview.CredentialBinding, secrets OAuthStaticSecrets) (out []OAuthSecretIssuer, recorded bool, err error) {
	bucket := tx.Bucket([]byte(OAuthStaticClientBindingsBucket))
	out = make([]OAuthSecretIssuer, len(secrets.Values))
	recorded = true
	for i, s := range secrets.Values {
		data := bucket.Get(staticSecretKey(server, s))
		if data == nil {
			recorded = false
			continue
		}
		var e staticSecretEntry
		if err := json.Unmarshal(data, &e); err != nil {
			return nil, false, fmt.Errorf("decode the authorization server of a client secret: %w", err)
		}
		out[i] = OAuthSecretIssuer{OAuthIssuerBinding: OAuthIssuerBinding{Issuer: e.Issuer, Target: e.Target, Source: e.Source}, TokenOrigin: e.TokenOrigin}
		if !out[i].complete() {
			return nil, false, ErrOAuthIssuerBindingPartial
		}
	}
	prefix := []byte(server + ":")
	if key, _ := bucket.Cursor().Seek(prefix); bytes.HasPrefix(key, prefix) {
		return out, recorded, nil
	}
	// Nothing recorded for this server yet. A sign-in that is bound already
	// used these secrets with its server: changing them, or the configured
	// token endpoint, clears it.
	rec, err := getOAuthRecordTx(tx.Bucket([]byte(OAuthTokenBucket)), k, serverKey)
	if err != nil || rec == nil || !OAuthRecordVisible(rec, binding) {
		return out, recorded, err
	}
	stored, err := rec.IssuerBinding()
	if err != nil || stored.IsZero() {
		return out, recorded, nil // an incomplete row is refused as a row
	}
	for i := range out {
		out[i] = OAuthSecretIssuer{OAuthIssuerBinding: stored, TokenOrigin: secrets.TokenOrigin}
	}
	return out, recorded, nil
}
