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

type staticSecretEntry struct {
	Issuer string `json:"issuer"`
	Target string `json:"target"`
	Source string `json:"source"`
}

func staticSecretKey(server, secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return []byte(server + ":" + hex.EncodeToString(sum[:]))
}

// OAuthStaticSecretIssuers returns, for each secret, the authorization server
// it belongs to, zero when none is known yet. It writes nothing.
func (b *BoltDB) OAuthStaticSecretIssuers(serverKey, server string, binding commitview.CredentialBinding, secrets []string) ([]OAuthIssuerBinding, error) {
	var out []OAuthIssuerBinding
	err := b.db.View(func(tx *bbolt.Tx) error {
		var err error
		out, err = staticSecretIssuersTx(tx, b.oauthKey, serverKey, server, binding, secrets)
		return err
	})
	return out, err
}

// BindOAuthStaticSecrets records issuer for every secret that has no
// authorization server yet and returns the one of each, which the caller must
// compare with its own. It writes only while server's row carries binding.
func (b *BoltDB) BindOAuthStaticSecrets(serverKey, server string, binding commitview.CredentialBinding, secrets []string, issuer OAuthIssuerBinding) ([]OAuthIssuerBinding, error) {
	if !issuer.complete() {
		return nil, ErrOAuthIssuerBindingPartial
	}
	var out []OAuthIssuerBinding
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
func bindStaticSecretsTx(tx *bbolt.Tx, k *tokenseal.Key, serverKey, server string, binding commitview.CredentialBinding, secrets []string, issuer OAuthIssuerBinding) ([]OAuthIssuerBinding, error) {
	out, err := staticSecretIssuersTx(tx, k, serverKey, server, binding, secrets)
	if err != nil || len(secrets) == 0 {
		return nil, err
	}
	configured := map[string]bool{}
	for i, s := range secrets {
		if out[i].IsZero() {
			out[i] = issuer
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
	for i, s := range secrets {
		data, err := json.Marshal(staticSecretEntry(out[i]))
		if err != nil {
			return nil, err
		}
		if err := bucket.Put(staticSecretKey(server, s), data); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func staticSecretIssuersTx(tx *bbolt.Tx, k *tokenseal.Key, serverKey, server string, binding commitview.CredentialBinding, secrets []string) ([]OAuthIssuerBinding, error) {
	bucket := tx.Bucket([]byte(OAuthStaticClientBindingsBucket))
	out := make([]OAuthIssuerBinding, len(secrets))
	for i, s := range secrets {
		data := bucket.Get(staticSecretKey(server, s))
		if data == nil {
			continue
		}
		var e staticSecretEntry
		if err := json.Unmarshal(data, &e); err != nil {
			return nil, fmt.Errorf("decode the authorization server of a client secret: %w", err)
		}
		if out[i] = OAuthIssuerBinding(e); !out[i].complete() {
			return nil, ErrOAuthIssuerBindingPartial
		}
	}
	prefix := []byte(server + ":")
	if key, _ := bucket.Cursor().Seek(prefix); bytes.HasPrefix(key, prefix) {
		return out, nil
	}
	// Nothing recorded for this server yet. A sign-in that is bound already
	// used these secrets with its server: changing them clears it.
	rec, err := getOAuthRecordTx(tx.Bucket([]byte(OAuthTokenBucket)), k, serverKey)
	if err != nil || rec == nil || !OAuthRecordVisible(rec, binding) {
		return out, err
	}
	stored, err := rec.IssuerBinding()
	if err != nil {
		return out, nil // refused, and replaced by a new sign-in, as a row
	}
	for i := range out {
		out[i] = stored
	}
	return out, nil
}
