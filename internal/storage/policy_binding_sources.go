package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// ReadCredentialBindingSources reads the two stores that hold Spec 108
// bindings — agent token records (pins, client pins and modes) and the
// browser-login binding store — from dataDir/config.db opened READ-ONLY, for
// `mcpproxy policy migrate --dry-run` (Spec 149). It writes nothing, creates
// no bucket and never creates the database: a missing config.db reads as no
// records. A database another process holds (a running core) returns a
// *DatabaseLockedError after timeout, so the caller can ask that core over
// REST instead. Unparseable records are skipped, as the regular listings do.
func ReadCredentialBindingSources(dataDir string, timeout time.Duration) ([]auth.AgentToken, map[string]OAuthClientBinding, error) {
	dbPath := filepath.Join(dataDir, "config.db")
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	db, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{ReadOnly: true, Timeout: timeout})
	if err != nil {
		if errors.Is(err, bbolterrors.ErrTimeout) {
			return nil, nil, &DatabaseLockedError{Path: dbPath, Err: err}
		}
		return nil, nil, fmt.Errorf("failed to open %s read-only: %w", dbPath, err)
	}
	defer db.Close()

	var tokens []auth.AgentToken
	bindings := map[string]OAuthClientBinding{}
	err = db.View(func(tx *bbolt.Tx) error {
		if b := tx.Bucket([]byte(AgentTokensBucket)); b != nil {
			if err := b.ForEach(func(_, v []byte) error {
				var t auth.AgentToken
				if json.Unmarshal(v, &t) == nil {
					tokens = append(tokens, t)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return oauthForEach(tx, OAuthClientBindingsBucket, func(k string, b OAuthClientBinding) error {
			bindings[k] = b
			return nil
		})
	})
	if err != nil {
		return nil, nil, err
	}
	return tokens, bindings, nil
}
