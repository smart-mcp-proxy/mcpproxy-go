package secret

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLocalBusSocketUsesOnlyFirstEndpoint(t *testing.T) {
	require.Empty(t, localBusSocket("tcp:host=localhost;unix:path=/tmp/second"))
	require.Empty(t, localBusSocket("unix:path=relative;unix:path=/tmp/second"))
	require.Equal(t, "/tmp/first", localBusSocket("unix:path=/tmp/first;tcp:host=localhost"))
	require.Equal(t, "\x00first", localBusSocket("unix:abstract=first;unix:path=/tmp/second"))
}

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
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "dbus-run-session", "--", "bash", "-c", privateKeyringScript)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LANG=C", "HOME=" + filepath.Join(dir, "home"),
		"XDG_RUNTIME_DIR=" + filepath.Join(dir, "runtime"), "XDG_DATA_HOME=" + filepath.Join(dir, "data"),
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "FIXTURE_PASSWORD=" + password,
	}
	// Run the reads in this test process so the race detector and Go's
	// coverage profile observe the actual Linux reader. Only the fixture
	// runs in the child. It pauses between changes to the collection.
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	ack, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		_ = ack.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("private keyring fixture: %v", err)
		}
	}()

	lines := bufio.NewScanner(stdout)
	require.True(t, lines.Scan(), "missing private bus address")
	require.NotEmpty(t, lines.Text())
	require.NotEmpty(t, localBusSocket(lines.Text()))
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", lines.Text())
	t.Setenv("CI", "")
	// The fixture bus is a desktop-equivalent session; disable the headless
	// fast path so the status availability probe reaches it.
	t.Setenv("DISPLAY", ":0")
	t.Setenv("WAYLAND_DISPLAY", "")
	r := NewTestWildcardResolver().ForKeyringRecovery()
	ref := Ref{Type: SecretTypeKeyring, Name: "keyring-fixture"}
	statusCfg := struct {
		Token string
	}{Token: "${keyring:keyring-fixture}"}
	for _, step := range []struct {
		phase     string
		want      error
		wantState string
	}{
		{"unavailable", ErrKeyringReadUnavailable, KeyringSecretStateUnknown},
		{"missing", ErrKeyringReadMissing, KeyringSecretStateMissing},
		{"blank", ErrKeyringReadMissing, KeyringSecretStateMissing},
		{"present", nil, KeyringSecretStateSet},
		{"locked", ErrKeyringReadLocked, KeyringSecretStateUnknown},
		{"present", nil, KeyringSecretStateSet},
	} {
		require.True(t, lines.Scan(), "fixture stopped before %s", step.phase)
		require.Equal(t, step.phase, lines.Text())
		value, err := r.Resolve(ctx, ref)
		require.ErrorIs(t, err, step.want, step.phase)
		if step.want == nil {
			require.Equal(t, "synthetic-keyring-fixture", value)
			// A later, working bus must not supply a credential for a different endpoint.
			address := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", "tcp:host=localhost;"+address)
			value, err = r.Resolve(ctx, ref)
			require.ErrorIs(t, err, ErrKeyringReadUnavailable)
			require.Empty(t, value)
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
			t.Setenv("CI", "true")
			_, err = r.Resolve(ctx, ref)
			require.ErrorIs(t, err, ErrKeyringReadUnavailable)
			t.Setenv("CI", "")
		} else {
			require.Empty(t, value)
		}
		if step.phase == "locked" {
			start := time.Now()
			for range 20 {
				_, err = r.Resolve(ctx, ref)
				require.ErrorIs(t, err, ErrKeyringReadLocked)
			}
			require.Less(t, time.Since(start), 5*time.Second, "locked reads waited for a prompt")
		}
		// The REST status snapshot must use the same non-interactive read.
		// Locked/unavailable phases are unknown, not definitely missing; the
		// wire boolean stays false for both false states.
		status, err := r.ExtractConfigSecrets(ctx, &statusCfg)
		require.NoError(t, err)
		require.Len(t, status.Secrets, 1)
		secretStatus := status.Secrets[0]
		require.Equal(t, step.wantState, secretStatus.State, step.phase)
		require.Equal(t, step.wantState == KeyringSecretStateSet, secretStatus.IsSet, step.phase)
		_, err = io.WriteString(ack, "next\n")
		require.NoError(t, err)
	}
}

const privateKeyringScript = `set -euo pipefail
printf '%s\n' "$DBUS_SESSION_BUS_ADDRESS"
probe() { printf '%s\n' "$1"; read -r ack; }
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
