package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tokenseal"
)

// Server rename: the storage half of Runtime.RenameServer.
//
// A rename is a removal of the old name plus a creation of the new one in the
// same commit, except that the trust and credential state of the old name is
// MOVED to the new name in the same bbolt transaction instead of being
// deleted: tool and prompt approvals, tool hashes, the tool baseline marker,
// skill reviews and files, the OAuth tokens and DCR client (re-keyed and, when
// a key is configured, re-sealed: the envelope's AAD binds the bucket key),
// the integrity baseline and the scan reports and jobs, and the scope of every
// ownerless agent token that names the server. The purge of the old name then
// runs as for a removal, so what was not moved (tool-call history, whose
// identity hashes the name, and transient OAuth completion events) is deleted
// and a later re-add of the old name inherits nothing (Spec 116 PR2).
//
// Nothing is moved that the new name already has: the commit refuses a rename
// onto a stored row, and renameServerTx refuses a key that is already taken,
// so a rename can never merge two servers' records.

// ErrRenameTargetReferenced marks a rename refused because records or token
// scopes already name the new name: moving onto them could merge two servers'
// state or widen a token.
var ErrRenameTargetReferenced = errors.New("the new server name is already referenced")

// ErrRenameScanInProgress marks a rename refused because a security scan of
// the server has not finished: its worker writes under the old name, and
// dropping the job would let an older verdict decide the next approval.
var ErrRenameScanInProgress = errors.New("a security scan of the server is still running")

// RenameReportKey is the PurgeReport key under which a rename reports the
// agent tokens whose scope it rewrote.
const RenameReportKey = "agent_token_scopes"

// renameServerTx moves old's movable state to newName inside the caller's
// transaction, then purges what is left of old. sc is the new row's config
// (its URL derives the OAuth key) and stamp its stamp (the moved OAuth
// records and skill reviews are re-bound to it).
func renameServerTx(tx *bbolt.Tx, k *tokenseal.Key, oldName, newName string, sc *config.ServerConfig, stamp commitview.ServerGen) (PurgeReport, error) {
	moved := map[string]int{}
	note := func(bucket string, n int) {
		if n > 0 {
			moved[bucket] += n
		}
	}
	setName := map[string]any{"server_name": newName}

	oldPrefix := []byte(oldName + ":")
	for _, bucket := range []string{ToolApprovalBucket, PromptApprovalBucket} {
		n, err := moveKeysTx(tx, bucket, func(key, _ []byte) ([]byte, bool) {
			rest, ok := bytes.CutPrefix(key, oldPrefix)
			return append([]byte(newName+":"), rest...), ok
		}, setName)
		if err != nil {
			return PurgeReport{}, fmt.Errorf("%s: %w", bucket, err)
		}
		note(bucket, n)
	}
	for _, bucket := range []string{ToolHashBucket, OAuthStaticClientBindingsBucket} {
		n, err := moveKeysTx(tx, bucket, func(key, _ []byte) ([]byte, bool) {
			rest, ok := bytes.CutPrefix(key, oldPrefix)
			return append([]byte(newName+":"), rest...), ok
		}, nil)
		if err != nil {
			return PurgeReport{}, fmt.Errorf("%s: %w", bucket, err)
		}
		note(bucket, n)
	}

	n, err := moveKeysTx(tx, SkillApprovalBucket, func(key, v []byte) ([]byte, bool) {
		if !skillRecordBelongsTo(key, v, oldName) {
			return nil, false
		}
		return append([]byte(newName+":"), key[len(oldPrefix):]...), true
	}, map[string]any{"server_name": newName, "incarnation": stamp.Incarnation})
	if err != nil {
		return PurgeReport{}, fmt.Errorf("%s: %w", SkillApprovalBucket, err)
	}
	note(SkillApprovalBucket, n)
	n, err = moveKeysTx(tx, SkillFileBucket, func(key, _ []byte) ([]byte, bool) {
		digest, ok := skillFileKeyDigest(key, oldName)
		return []byte(newName + ":" + digest), ok
	}, nil)
	if err != nil {
		return PurgeReport{}, fmt.Errorf("%s: %w", SkillFileBucket, err)
	}
	note(SkillFileBucket, n)

	exact := func(key, _ []byte) ([]byte, bool) { return []byte(newName), string(key) == oldName }
	for _, bucket := range []string{SkillsAnnouncedBucket, ToolBaselineDecisionsBucket} {
		n, err := moveKeysTx(tx, bucket, exact, nil)
		if err != nil {
			return PurgeReport{}, fmt.Errorf("%s: %w", bucket, err)
		}
		note(bucket, n)
	}
	// Spec 146 FR-002: the instructions record moves and takes the
	// destination's incarnation.
	n, err = moveKeysTx(tx, InstructionsBucket, exact, map[string]any{"server_name": newName, "incarnation": stamp.Incarnation})
	if err != nil {
		return PurgeReport{}, fmt.Errorf("%s: %w", InstructionsBucket, err)
	}
	note(InstructionsBucket, n)
	n, err = moveKeysTx(tx, IntegrityBaselinesBucket, exact, setName)
	if err != nil {
		return PurgeReport{}, fmt.Errorf("%s: %w", IntegrityBaselinesBucket, err)
	}
	note(IntegrityBaselinesBucket, n)

	// Scan reports and jobs are keyed by id, not by name: only the record's
	// server_name moves. Jobs and reports are also re-bound to the new row's
	// incarnation, since the approval flow counts a scan only when its job
	// carries the server's current incarnation (scanner reportIsForIncarnation).
	// So only jobs of the server's current incarnation move, with their
	// reports and index entries (a scan of an earlier server under this name
	// must not become evidence for this one; it is purged with the name), and
	// an unfinished one refuses the rename (movableScanJobsTx).
	scanJobs, err := movableScanJobsTx(tx, oldName)
	if err != nil {
		return PurgeReport{}, fmt.Errorf("%s: %w", ScanJobsBucket, err)
	}
	rebind := map[string]any{"server_name": newName, "incarnation": stamp.Incarnation}
	for _, bucket := range []string{ScanReportsBucket, ScanJobsBucket, ScanJobIndexBucket} {
		fields := rebind
		if bucket == ScanJobIndexBucket {
			fields = setName
		}
		n, err := moveKeysTx(tx, bucket, func(key, v []byte) ([]byte, bool) {
			var r struct {
				ID         string `json:"id"`
				JobID      string `json:"job_id"`
				ServerName string `json:"server_name"`
			}
			if json.Unmarshal(v, &r) != nil || r.ServerName != oldName {
				return nil, false
			}
			job := r.ID
			if bucket == ScanReportsBucket {
				job = r.JobID
			}
			return key, scanJobs[job]
		}, fields)
		if err != nil {
			return PurgeReport{}, fmt.Errorf("%s: %w", bucket, err)
		}
		note(bucket, n)
	}

	n, err = moveOAuthStateTx(tx, k, oldName, newName, sc, stamp)
	if err != nil {
		return PurgeReport{}, fmt.Errorf("%s: %w", OAuthTokenBucket, err)
	}
	note(OAuthTokenBucket, n)

	n, err = renameTokenScopesTx(tx, oldName, newName)
	if err != nil {
		return PurgeReport{}, fmt.Errorf("%s: %w", AgentTokensBucket, err)
	}
	note(RenameReportKey, n)

	rep, err := purgeServerTx(tx, oldName)
	if err != nil {
		return rep, err
	}
	rep.RenamedTo = newName
	rep.Moved = moved
	return rep, nil
}

// moveKeysTx re-keys every record of bucket that newKey accepts. A record
// whose new key is already taken aborts the move: a rename never overwrites
// another server's record. With fields, the value is a JSON object whose
// top-level fields are replaced (unknown fields are kept). The keys are
// collected before any write (bbolt forbids writes while ForEach iterates).
func moveKeysTx(tx *bbolt.Tx, bucket string, newKey func(k, v []byte) ([]byte, bool), fields map[string]any) (int, error) {
	b := tx.Bucket([]byte(bucket))
	if b == nil {
		return 0, nil
	}
	type move struct{ from, to, value []byte }
	var moves []move
	if err := b.ForEach(func(k, v []byte) error {
		if v == nil {
			return nil
		}
		to, ok := newKey(k, v)
		if !ok {
			return nil
		}
		moves = append(moves, move{from: append([]byte(nil), k...), to: to, value: append([]byte(nil), v...)})
		return nil
	}); err != nil {
		return 0, err
	}
	for _, m := range moves {
		if !bytes.Equal(m.from, m.to) && b.Get(m.to) != nil {
			return 0, fmt.Errorf("key %q is already taken: %w", m.to, ErrRenameTargetReferenced)
		}
	}
	for _, m := range moves {
		value := m.value
		if fields != nil {
			var err error
			if value, err = setJSONFields(value, fields); err != nil {
				return 0, fmt.Errorf("record %q: %w", m.from, err)
			}
		}
		if !bytes.Equal(m.from, m.to) {
			if err := b.Delete(m.from); err != nil {
				return 0, err
			}
		}
		if err := b.Put(m.to, value); err != nil {
			return 0, err
		}
	}
	return len(moves), nil
}

// setJSONFields replaces top-level fields of the JSON object data, keeping
// every other field as it was.
func setJSONFields(data []byte, fields map[string]any) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	for name, v := range fields {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		obj[name] = raw
	}
	return json.Marshal(obj)
}

// oauthServerKey is oauth.GenerateServerKey (storage cannot import oauth): the
// server name, "_" and the first 16 hex digits of sha256("name|url").
// TestRename_MovesTrustStateAndPurgesTheRest pins the two together.
func oauthServerKey(name, url string) string {
	sum := sha256.Sum256([]byte(name + "|" + url))
	return name + "_" + hex.EncodeToString(sum[:])[:oauthKeySuffixLen]
}

// moveOAuthStateTx moves old's oauth_tokens records to newName: a legacy key
// (the bare name) to the new bare name, a hashed key to the new hashed key.
// Each record is decoded and written again through the bucket's codec, so a
// sealed record is re-sealed for its new key, and it is re-bound to the new
// row's OAuth epoch. A record that cannot be decoded refuses the rename: it
// can only be read under the key it was sealed for.
func moveOAuthStateTx(tx *bbolt.Tx, k *tokenseal.Key, oldName, newName string, sc *config.ServerConfig, stamp commitview.ServerGen) (int, error) {
	b := tx.Bucket([]byte(OAuthTokenBucket))
	if b == nil {
		return 0, nil
	}
	url := ""
	if sc != nil {
		url = sc.URL
	}
	rows, err := collectOAuthRows(b)
	if err != nil {
		return 0, err
	}
	keys := make(map[string]bool, len(rows))
	var mine []string
	for _, row := range rows {
		keys[row.key] = true
		if oauthKeyBelongsTo(row.key, oldName) {
			mine = append(mine, row.key)
		}
	}
	for _, oldKey := range mine {
		rec, err := getOAuthRecordTx(b, k, oldKey)
		if err != nil {
			return 0, err
		}
		newKey := newName
		if oldKey != oldName {
			newKey = oauthServerKey(newName, url)
		}
		if keys[newKey] {
			return 0, fmt.Errorf("key %q is already taken: %w", newKey, ErrRenameTargetReferenced)
		}
		keys[newKey] = true
		rec.ServerName = newKey
		rec.DisplayName = newName
		rec.OAuthEpoch = stamp.OAuthEpoch
		if err := b.Delete([]byte(oldKey)); err != nil {
			return 0, err
		}
		if err := putOAuthRecord(b, k, newKey, rec); err != nil {
			return 0, err
		}
	}
	return len(mine), nil
}

// renameTokenScopesTx replaces oldName by newName in the allowed_servers of
// every ownerless agent token and client credential, revoked and expired ones
// included. Owned (server-edition) tokens are left alone, as a profile repin
// leaves them: their scope is tenant state.
func renameTokenScopesTx(tx *bbolt.Tx, oldName, newName string) (int, error) {
	b := tx.Bucket([]byte(AgentTokensBucket))
	if b == nil {
		return 0, nil
	}
	return moveKeysTxFunc(b, func(v []byte) ([]byte, bool, error) {
		var t struct {
			Name           string   `json:"name"`
			UserID         string   `json:"user_id"`
			AllowedServers []string `json:"allowed_servers"`
		}
		if json.Unmarshal(v, &t) != nil {
			return nil, false, nil
		}
		// A token that already names the new name would start to reach the
		// renamed server: refuse rather than widen it.
		if slices.Contains(t.AllowedServers, newName) {
			return nil, false, fmt.Errorf("agent token %q already names %q: %w", t.Name, newName, ErrRenameTargetReferenced)
		}
		if t.UserID != "" {
			return nil, false, nil
		}
		changed := false
		for i, s := range t.AllowedServers {
			if s == oldName {
				t.AllowedServers[i] = newName
				changed = true
			}
		}
		if !changed {
			return nil, false, nil
		}
		out, err := setJSONFields(v, map[string]any{"allowed_servers": t.AllowedServers})
		return out, err == nil, err
	})
}

// moveKeysTxFunc rewrites, in place, every value of b that rewrite changes.
func moveKeysTxFunc(b *bbolt.Bucket, rewrite func(v []byte) ([]byte, bool, error)) (int, error) {
	type put struct{ key, value []byte }
	var puts []put
	if err := b.ForEach(func(k, v []byte) error {
		if v == nil {
			return nil
		}
		out, ok, err := rewrite(v)
		if err != nil {
			return fmt.Errorf("record %q: %w", k, err)
		}
		if ok {
			puts = append(puts, put{key: append([]byte(nil), k...), value: out})
		}
		return nil
	}); err != nil {
		return 0, err
	}
	for _, p := range puts {
		if err := b.Put(p.key, p.value); err != nil {
			return 0, err
		}
	}
	return len(puts), nil
}

// movableScanJobsTx returns the ids of name's scan jobs a rename may move:
// those bound to the incarnation of name's stored row, or unbound (0, written
// before incarnations existed). Such a job that has not finished refuses the
// rename (ErrRenameScanInProgress); startup marks a job a crash interrupted
// as failed, so the refusal never outlives the scan.
func movableScanJobsTx(tx *bbolt.Tx, name string) (map[string]bool, error) {
	var inc int64
	if b := tx.Bucket([]byte(UpstreamsBucket)); b != nil {
		if data := b.Get([]byte(name)); data != nil {
			rec := &UpstreamRecord{}
			if err := rec.UnmarshalBinary(data); err != nil {
				return nil, err
			}
			inc = rec.Incarnation
		}
	}
	out := map[string]bool{}
	b := tx.Bucket([]byte(ScanJobsBucket))
	if b == nil {
		return out, nil
	}
	err := b.ForEach(func(_, v []byte) error {
		var j struct {
			ID          string `json:"id"`
			ServerName  string `json:"server_name"`
			Status      string `json:"status"`
			Incarnation int64  `json:"incarnation"`
		}
		if json.Unmarshal(v, &j) != nil || j.ServerName != name || j.ID == "" {
			return nil
		}
		if j.Incarnation != 0 && j.Incarnation != inc {
			return nil
		}
		switch j.Status {
		case scanner.ScanJobStatusCompleted, scanner.ScanJobStatusFailed, scanner.ScanJobStatusCancelled:
			out[j.ID] = true
		default:
			return fmt.Errorf("scan job %s is %s: %w", j.ID, j.Status, ErrRenameScanInProgress)
		}
		return nil
	})
	return out, err
}
