package secret

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestKeyringRecoveryKeepsOrdinaryProvider(t *testing.T) {
	clearHeadlessEnv(t)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	require.NoError(t, os.Unsetenv("DBUS_SESSION_BUS_ADDRESS"))
	require.Equal(t, "/run/user/"+strconv.Itoa(os.Getuid())+"/bus", localBusSocket(os.Getenv("DBUS_SESSION_BUS_ADDRESS")))
	require.Empty(t, localBusSocket("tcp:host=invalid"))
	require.Equal(t, "/tmp/test bus", localBusSocket("unix:path=/tmp/test%20bus,guid=test"))

	withKeyringMocks(t, func(_, _ string) (string, error) {
		return "  synthetic value  ", nil
	}, nil, nil)
	r := NewTestWildcardResolver()
	background := r.ForKeyringRecovery()
	env := struct{ Env map[string]string }{map[string]string{"TOKEN": "${keyring:fixture}"}}
	require.Empty(t, r.ExpandStructSecretsCollectErrors(t.Context(), &env))
	require.Equal(t, "  synthetic value  ", env.Env["TOKEN"])

	// An invalid explicit address must fail closed in the background,
	// without falling through to the working interactive provider.
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "missing"))
	ref := Ref{Type: SecretTypeKeyring, Name: "fixture"}
	_, err := background.Resolve(t.Context(), ref)
	require.ErrorIs(t, err, ErrKeyringReadUnavailable)
	v, err := r.Resolve(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, "  synthetic value  ", v)
}

// Run against a private D-Bus and a disposable GNOME login collection, not
// the developer's desktop bus or their credentials. No GUI is necessary.
func TestLinuxKeyringPrivateSession(t *testing.T) {
	if phase := os.Getenv("MCPPROXY_PRIVATE_KEYRING_PHASE"); phase != "" {
		r := NewResolverWithOptions(ResolverOptions{Scope: ScopeUpstream}).ForKeyringRecovery()
		value, err := r.Resolve(context.Background(), Ref{Type: "keyring", Name: "keyring-fixture"})
		want := map[string]error{"unavailable": ErrKeyringReadUnavailable, "missing": ErrKeyringReadMissing, "blank": ErrKeyringReadMissing, "locked": ErrKeyringReadLocked, "present": nil}
		expected, known := want[phase]
		if !known || !errors.Is(err, expected) {
			t.Fatalf("phase %s: unexpected diagnostic %s", phase, KeyringReadReason(err))
		}
		if phase == "present" && value != "synthetic-keyring-fixture" {
			t.Fatal("wrong fixture secret")
		}
		if phase != "present" && value != "" {
			t.Fatal("secret returned during failure")
		}
		if phase == "present" {
			t.Setenv("CI", "true")
			value, err = r.Resolve(context.Background(), Ref{Type: "keyring", Name: "keyring-fixture"})
			if value != "" || !errors.Is(err, ErrKeyringReadUnavailable) {
				t.Fatal("CI should not read the user's keyring")
			}
		}
		if phase == "locked" {
			start := time.Now()
			for range 20 {
				_, err := r.Resolve(context.Background(), Ref{Type: "keyring", Name: "keyring-fixture"})
				if !errors.Is(err, ErrKeyringReadLocked) {
					t.Fatal("locked state changed during read-only probes")
				}
			}
			if time.Since(start) > 5*time.Second {
				t.Fatal("locked reads waited for a prompt")
			}
		}
		return
	}
	for _, tool := range []string{"dbus-run-session", "gnome-keyring-daemon", "secret-tool", "busctl", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("private fixture requires %s", tool)
		}
	}
	dir := t.TempDir()
	for _, name := range []string{"home", "runtime", "data", "config"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	password := filepath.Join(dir, "password")
	if err := os.WriteFile(password, []byte("synthetic-fixture-password"), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "dbus-run-session", "--", "bash", "-c", privateKeyringScript)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LANG=C", "HOME=" + filepath.Join(dir, "home"),
		"XDG_RUNTIME_DIR=" + filepath.Join(dir, "runtime"), "XDG_DATA_HOME=" + filepath.Join(dir, "data"),
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "FIXTURE_EXE=" + exe, "FIXTURE_PASSWORD=" + password,
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("private keyring fixture: %v\n%s", err, out)
	}
}

const privateKeyringScript = `set -euo pipefail
probe() { MCPPROXY_PRIVATE_KEYRING_PHASE="$1" "$FIXTURE_EXE" -test.run '^TestLinuxKeyringPrivateSession$'; }
pid=""
stop() { if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; pid=""; fi; }
trap stop EXIT
start() {
  gnome-keyring-daemon --foreground --login --control-directory="$XDG_RUNTIME_DIR/keyring" < "$FIXTURE_PASSWORD" >/dev/null 2>&1 &
  pid=$!
  for i in $(seq 1 50); do
    [[ -S "$XDG_RUNTIME_DIR/keyring/control" ]] && break
    sleep .1
  done
  gnome-keyring-daemon --start --components=secrets --control-directory="$XDG_RUNTIME_DIR/keyring" >/dev/null
}
locked() { busctl --address="$DBUS_SESSION_BUS_ADDRESS" get-property org.freedesktop.secrets /org/freedesktop/secrets/collection/login org.freedesktop.Secret.Collection Locked; }
probe unavailable
start
[[ "$(locked)" == "b false" ]]
probe missing
printf '  \t ' | secret-tool store --label="MCPProxy synthetic fixture" service mcpproxy username keyring-fixture
probe blank
printf '%s' synthetic-keyring-fixture | secret-tool store --label="MCPProxy synthetic fixture" service mcpproxy username keyring-fixture
probe present
busctl --address="$DBUS_SESSION_BUS_ADDRESS" call org.freedesktop.secrets /org/freedesktop/secrets org.freedesktop.Secret.Service Lock ao 1 /org/freedesktop/secrets/collection/login >/dev/null
[[ "$(locked)" == "b true" ]]
probe locked
stop
start
[[ "$(locked)" == "b false" ]]
probe present
`
