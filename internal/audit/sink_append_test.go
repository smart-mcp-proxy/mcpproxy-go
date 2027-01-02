package audit

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// An offline command appends to the core's file and leaves its rotation alone:
// a file already past the core's limit is not rotated, and the backups stay.
func TestNewAppendSink_NeverRotatesOrDeletes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	old := append(bytes.Repeat([]byte("x"), 101<<20), '\n') // past lumberjack's own 100 MB default
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, "audit-2020-01-01T00-00-00.000.jsonl")
	if err := os.WriteFile(backup, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewAppendSink(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Write([]byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(old) + len(`{"a":1}`) + 1); st.Size() != want {
		t.Fatalf("size = %d, want %d", st.Size(), want)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("want the file and its backup, got %v", files)
	}
}

// A line a crashed process left unfinished keeps its own line.
func TestNewAppendSink_RepairsATornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(path, []byte(`{"cut`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewAppendSink(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Write([]byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"cut\n{\"a\":1}\n"; string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
