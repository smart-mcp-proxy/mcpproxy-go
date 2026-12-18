package connect

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// The pre-rename guard must not wave a write through when it could not read the
// config because another program holds it: the rename would then wait for that
// program and replace whatever it saved. A missing file stays forgiving.
func TestRefuseIfServersSectionRaced_RefusesWhenTheReadIsBlockedByAnotherProgram(t *testing.T) {
	svc, home := testService(t)
	client := FindClient("claude-code")
	cfg := ConfigPath("claude-code", home)
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}

	blocked := errors.New("held by another program")
	old := readBlockedByAnotherProgram
	readBlockedByAnotherProgram = func(err error) bool { return errors.Is(err, blocked) }
	defer func() { readBlockedByAnotherProgram = old }()

	svc.setReadFile(func(string) ([]byte, error) { return nil, blocked })
	if err := svc.refuseIfServersSectionRaced(client, cfg); !errors.Is(err, blocked) {
		t.Fatalf("a blocked read must refuse the write, got %v", err)
	}

	svc.setReadFile(func(string) ([]byte, error) { return nil, fs.ErrNotExist })
	if err := svc.refuseIfServersSectionRaced(client, cfg); err != nil {
		t.Fatalf("a missing file stays forgiving, got %v", err)
	}
}
