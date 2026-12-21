package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.etcd.io/bbolt"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

func TestReadCredentialBindingSources(t *testing.T) {
	dir := t.TempDir()

	// No database: no records, nothing created.
	tokens, bindings, err := ReadCredentialBindingSources(dir, time.Second)
	if err != nil || tokens != nil || bindings != nil {
		t.Fatalf("missing db: %v %v %v", tokens, bindings, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a read must never create config.db")
	}

	m, err := NewManager(dir, zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.db.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(AgentTokensBucket))
		if err != nil {
			return err
		}
		if err := b.Put([]byte("h1"), []byte(`{"name":"ci-bot","profile_pin":"ci"}`)); err != nil {
			return err
		}
		if err := b.Put([]byte("h2"), []byte(`not json`)); err != nil {
			return err
		}
		return putOAuthBindingTx(tx, "browser", &OAuthClientBinding{ProfilePin: "ops", ProfileMode: auth.ProfileModeLocked})
	}); err != nil {
		t.Fatal(err)
	}

	// Held by a running core: locked, quickly.
	start := time.Now()
	_, _, err = ReadCredentialBindingSources(dir, 200*time.Millisecond)
	var locked *DatabaseLockedError
	if !errors.As(err, &locked) {
		t.Fatalf("want DatabaseLockedError while the manager holds the db, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the lock wait must honour the timeout")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	before, _ := os.Stat(filepath.Join(dir, "config.db"))
	tokens, bindings, err = ReadCredentialBindingSources(dir, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 1 || tokens[0].Name != "ci-bot" || tokens[0].ProfilePin != "ci" {
		t.Fatalf("tokens: %+v", tokens)
	}
	if b, ok := bindings["browser"]; !ok || b.ProfilePin != "ops" || b.ProfileMode != auth.ProfileModeLocked {
		t.Fatalf("bindings: %+v", bindings)
	}
	after, _ := os.Stat(filepath.Join(dir, "config.db"))
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatal("a read-only read must not modify config.db")
	}
}
