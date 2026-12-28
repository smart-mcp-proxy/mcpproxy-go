package runtime

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 149 research R9: the policy file is replaced without ever overwriting
// a directory entry the core has not read, so an editor's save that lands
// between the funnel's re-read and its replace is never lost.

// policyReplaceRetries bounds the fallback's exclusive-create retries.
const policyReplaceRetries = 3

// Test seams (policy_watch_test.go).
var (
	// policyForceFallback makes replacePolicyFile skip the atomic exchange.
	policyForceFallback bool
	// policyBeforeReplaceHook runs after the temp file is written and before
	// the exchange or the fallback's first step (an editor saving there).
	policyBeforeReplaceHook func(path string)
	// policyFallbackBetweenHook runs in the fallback between moving the
	// current entry aside and the exclusive create (attempt counts from 0).
	policyFallbackBetweenHook func(path string, attempt int)
)

// errPolicyFileContended is returned when the fallback ran out of retries
// because the file kept being replaced; the editor's latest file is left in
// place.
var errPolicyFileContended = errors.New("the policy file kept changing while it was being written; the editor's file was kept")

// replaceResult reports what replacePolicyFile found at the path.
type replaceResult struct {
	// Conflicts are editor saves moved aside as policy.yaml.conflict-<time>.
	Conflicts []string
	// Exchanged is set when the atomic exchange was used.
	Exchanged bool
}

func randomSuffix() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func writeTempFile(dir, base string, data []byte) (string, error) {
	tmp := filepath.Join(dir, "."+base+".tmp-"+randomSuffix())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func fileHashOf(path string) (string, bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, policyFileReadLimit+1))
	if err != nil {
		return "", false, err
	}
	return policyFileHash(data), true, nil
}

// conflictName returns a free policy.yaml.conflict-<UTC time> name.
func conflictName(path string, now time.Time) string {
	base := path + ".conflict-" + now.UTC().Format("20060102T150405Z")
	name := base
	for i := 2; ; i++ {
		if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
			return name
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
}

// keepAside inspects a file moved away from the path: when its bytes are the
// ones the caller read (expectHash) it is deleted, otherwise it is an
// editor's save and is kept as a conflict file.
func keepAside(aside, path, expectHash string, now time.Time, res *replaceResult) error {
	h, ok, err := fileHashOf(aside)
	if err == nil && !ok {
		return nil
	}
	// A file that cannot be inspected is kept as a conflict file: it is never
	// deleted unread.
	if err == nil && h == expectHash {
		return os.Remove(aside)
	}
	name := conflictName(path, now)
	if err := os.Rename(aside, name); err != nil {
		return err
	}
	res.Conflicts = append(res.Conflicts, name)
	return nil
}

// replacePolicyFile puts data at path, or in the file the user's own link at
// path points to (Spec 152 FR-001, config.OwnedSymlinkTarget). expectHash is
// the raw-byte hash of the file the caller read before deciding to write (""
// when there was no file). Whatever else is found at the path is saved as a conflict file.
//
// With an atomic exchange (Linux, macOS) the new file is swapped in and the
// entry that was there at that instant is inspected. Without one the current
// entry is moved aside first and the new file is put in place with an
// exclusive create, which fails when an editor saved in between; that save is
// then moved aside the same way and the create retried, at most
// policyReplaceRetries times. When the retries are used up the editor's
// latest file is left at the path and errPolicyFileContended is returned.
func replacePolicyFile(path string, data []byte, expectHash string, now time.Time) (replaceResult, error) {
	var res replaceResult
	target, err := config.OwnedSymlinkTarget(path)
	if err != nil {
		return res, err
	}
	if target == path {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return res, err
		}
	}
	// From here on everything (the temp file, the exchange, a conflict file)
	// happens beside the target, so the link stays.
	path = target
	dir, base := filepath.Dir(path), filepath.Base(path)
	tmp, err := writeTempFile(dir, base, data)
	if err != nil {
		return res, err
	}
	ownTmp := true // false once tmp names the file displaced by an exchange
	defer func() {
		if ownTmp {
			_ = os.Remove(tmp)
		}
	}()

	if h := policyBeforeReplaceHook; h != nil {
		h(path)
	}

	if !policyForceFallback {
		if _, statErr := os.Lstat(path); statErr == nil {
			ok, xerr := exchangeFiles(tmp, path)
			if xerr == nil && ok {
				res.Exchanged = true
				// tmp now names what was at the path: keepAside deletes it only
				// when it holds the bytes the caller read, and a failure leaves
				// it where it is rather than deleting it.
				ownTmp = false
				return res, keepAside(tmp, path, expectHash, now, &res)
			}
			if xerr != nil && !errors.Is(xerr, os.ErrNotExist) {
				return res, xerr
			}
		}
	}

	for attempt := 0; attempt < policyReplaceRetries; attempt++ {
		aside := fmt.Sprintf("%s.prev.%d", path, os.Getpid())
		moved := false
		if err := os.Rename(path, aside); err == nil {
			moved = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		if moved {
			if err := keepAside(aside, path, expectHash, now, &res); err != nil {
				return res, err
			}
			// After the first move, anything else found at the path is a save
			// made during this write: never the content the caller read.
			expectHash = "\x00moved"
		}
		if h := policyFallbackBetweenHook; h != nil {
			h(path, attempt)
		}
		if err := exclusiveCreate(tmp, path, data); err == nil {
			return res, nil
		} else if !errors.Is(err, os.ErrExist) {
			return res, err
		}
	}
	return res, errPolicyFileContended
}

// exclusiveCreate puts the temp file's content at path only when path does
// not exist: a hard link when the filesystem has them, else an O_EXCL create.
func exclusiveCreate(tmp, path string, data []byte) error {
	err := os.Link(tmp, path)
	if err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	f, cerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if cerr != nil {
		return cerr
	}
	if _, werr := f.Write(data); werr != nil {
		_ = f.Close()
		return werr
	}
	if serr := f.Sync(); serr != nil {
		_ = f.Close()
		return serr
	}
	return f.Close()
}

// removeIfHash removes path (the file the user's own link points to, never
// the link) when its bytes hash to wantHash (the core's own write), leaving
// any other content alone.
func removeIfHash(path, wantHash string) error {
	path, err := config.OwnedSymlinkTarget(path)
	if err != nil {
		return err
	}
	h, ok, err := fileHashOf(path)
	if err != nil || !ok || h != wantHash {
		return err
	}
	return os.Remove(path)
}
