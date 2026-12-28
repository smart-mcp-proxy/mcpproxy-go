//go:build linux

package secret

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/require"
)

// fakeSecretService is a minimal org.freedesktop.secrets implementation that
// only answers the collection-lock properties the non-interactive probe
// reads. It records any Unlock attempt so tests can prove the probe never
// asks for unlocking.
type fakeSecretService struct {
	locked           bool
	unlockCalls      int
	collectionsError *dbus.Error
}

func (f *fakeSecretService) Get(interfaceName, propertyName string) (dbus.Variant, *dbus.Error) {
	switch interfaceName {
	case "org.freedesktop.Secret.Service":
		if propertyName == "Collections" {
			if f.collectionsError != nil {
				return dbus.Variant{}, f.collectionsError
			}
			return dbus.MakeVariant([]dbus.ObjectPath{
				"/org/freedesktop/secrets/collection/login",
			}), nil
		}
	case "org.freedesktop.Secret.Collection":
		if propertyName == "Locked" {
			return dbus.MakeVariant(f.locked), nil
		}
	}
	return dbus.MakeVariant(nil), dbus.MakeFailedError(
		fmt.Errorf("unexpected property %s.%s", interfaceName, propertyName))
}

func (f *fakeSecretService) Unlock(paths []dbus.ObjectPath) ([]dbus.ObjectPath, dbus.ObjectPath, *dbus.Error) {
	f.unlockCalls++
	return paths, "/", nil
}

func startPrivateDBus(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon is required for the private session bus fixture")
	}
	cmd := exec.Command("dbus-daemon", "--session", "--fork", "--print-address=1",
		"--print-pid=1", "--nopidfile", "--nosyslog")
	out, err := cmd.Output()
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	require.Len(t, lines, 2, "expected address and pid, got %q", out)
	t.Cleanup(func() {
		_ = exec.Command("kill", lines[1]).Run()
	})
	return lines[0]
}

func withDesktopSession(t *testing.T, address string) {
	t.Helper()
	t.Setenv("CI", "")
	t.Setenv("SUDO_USER", "")
	t.Setenv("DISPLAY", ":0")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
}

func TestLinuxKeyringStatusProbe_CollectionStateWithoutUnlock(t *testing.T) {
	address := startPrivateDBus(t)
	withDesktopSession(t, address)

	conn, err := openUserSecretBus(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	fake := &fakeSecretService{locked: true}
	root := dbus.ObjectPath("/org/freedesktop/secrets")
	collection := dbus.ObjectPath("/org/freedesktop/secrets/collection/login")
	require.NoError(t, conn.Export(fake, root, "org.freedesktop.DBus.Properties"))
	require.NoError(t, conn.Export(fake, root, "org.freedesktop.Secret.Service"))
	require.NoError(t, conn.Export(fake, collection, "org.freedesktop.DBus.Properties"))
	// The probe addresses the well-known name, so the fake must own it.
	reply, err := conn.RequestName("org.freedesktop.secrets", 0)
	require.NoError(t, err)
	require.Equal(t, dbus.RequestNameReplyPrimaryOwner, reply)

	provider := NewKeyringProvider()

	ok, reason := provider.IsAvailableWithReasonContext(t.Context())
	require.False(t, ok, "locked collection must report unavailable")
	require.Contains(t, reason, "lock")
	require.Zero(t, fake.unlockCalls, "status probe must never call Unlock")

	fake.locked = false
	ok, reason = provider.IsAvailableWithReasonContext(t.Context())
	require.True(t, ok, "unlocked collection should report available, reason=%q", reason)
	require.Empty(t, reason)
	require.Zero(t, fake.unlockCalls, "status probe must never call Unlock")
}

func TestLinuxKeyringStatusProbe_NoServiceOnBus(t *testing.T) {
	address := startPrivateDBus(t)
	withDesktopSession(t, address)
	t.Setenv("XDG_DATA_DIRS", t.TempDir())

	ok, reason, outcome := keyringStatusProbe(t.Context(), NewKeyringProvider())
	require.False(t, ok)
	require.NotEmpty(t, reason)
	require.Equal(t, keyringProbeAbsent, outcome)
}

func TestLinuxKeyringStatusProbe_ActivatableServiceWithoutOwner(t *testing.T) {
	dataDir := t.TempDir()
	serviceDir := filepath.Join(dataDir, "dbus-1", "services")
	require.NoError(t, os.MkdirAll(serviceDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(serviceDir, "org.freedesktop.secrets.service"), []byte(`[D-BUS Service]
Name=org.freedesktop.secrets
Exec=/bin/false
`), 0o644))
	t.Setenv("XDG_DATA_DIRS", dataDir)

	address := startPrivateDBus(t)
	withDesktopSession(t, address)

	ok, reason, outcome := keyringStatusProbe(t.Context(), NewKeyringProvider())
	require.False(t, ok)
	require.Equal(t, keyringProbeActivatable, outcome)
	require.Contains(t, reason, "not running")
}

func TestLinuxKeyringStatusProbe_BackendErrorIsNotNoService(t *testing.T) {
	address := startPrivateDBus(t)
	withDesktopSession(t, address)

	conn, err := openUserSecretBus(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	fake := &fakeSecretService{
		collectionsError: dbus.MakeFailedError(fmt.Errorf("access denied")),
	}
	root := dbus.ObjectPath("/org/freedesktop/secrets")
	require.NoError(t, conn.Export(fake, root, "org.freedesktop.DBus.Properties"))
	require.NoError(t, conn.Export(fake, root, "org.freedesktop.Secret.Service"))
	reply, err := conn.RequestName("org.freedesktop.secrets", 0)
	require.NoError(t, err)
	require.Equal(t, dbus.RequestNameReplyPrimaryOwner, reply)

	ok, reason, outcome := keyringStatusProbe(t.Context(), NewKeyringProvider())
	require.False(t, ok)
	require.Equal(t, keyringStatusUnreachableReason, reason)
	require.Equal(t, keyringProbeUnavailable, outcome)
}

func TestLinuxKeyringStatusProbe_HeadlessMatchesWriteGate(t *testing.T) {
	// No DISPLAY/WAYLAND_DISPLAY: the status answer must agree with Store's
	// headless rejection (IsAvailable), so the Web UI never offers storage
	// that POST /secrets would fail. No session bus is needed because the
	// headless fast path returns before probing.
	t.Setenv("CI", "")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")

	provider := NewKeyringProvider()

	ok, reason := provider.IsAvailableWithReasonContext(t.Context())
	require.False(t, ok)
	require.Equal(t, headlessUnavailableReason(), reason)

	// The CLI write preflight shares the same headless answer.
	ok, reason = provider.IsAvailableWithReason()
	require.False(t, ok)
	require.Equal(t, headlessUnavailableReason(), reason)
}

func TestLinuxKeyringStatusProbe_MissingBusIsDefinitive(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("DISPLAY", ":0")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "missing"))

	// The status path must not fall back to the go-keyring Get probe, which
	// could prompt for unlock; that mock must never be invoked.
	withKeyringMocks(t,
		func(_, _ string) (string, error) {
			t.Fatal("legacy go-keyring probe must not run on Linux status path")
			return "", nil
		},
		nil, nil,
	)

	provider := NewKeyringProvider()
	ok, reason := provider.IsAvailableWithReasonContext(t.Context())
	require.False(t, ok)
	require.NotEmpty(t, reason)
}

func TestLinuxKeyringWriteGateContext_OutcomeMapping(t *testing.T) {
	tests := []struct {
		name    string
		outcome keyringProbeOutcome
		reason  string
		wantOK  bool
	}{
		{name: "definitely absent", outcome: keyringProbeAbsent, reason: keyringStatusNoServiceReason, wantOK: false},
		{name: "transient unavailable", outcome: keyringProbeUnavailable, reason: keyringStatusUnreachableReason, wantOK: false},
		{name: "idle but activatable", outcome: keyringProbeActivatable, reason: keyringStatusIdleServiceReason, wantOK: true},
		{name: "locked running service", outcome: keyringProbeLocked, reason: keyringStatusLockedReason, wantOK: true},
		{name: "available service", outcome: keyringProbeAvailable, reason: "", wantOK: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearHeadlessEnv(t)
			withProbeOutcome(t, false, tt.reason, tt.outcome)
			provider := NewKeyringProvider()

			ok, reason := provider.WriteGateContext(t.Context())
			require.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				require.Equal(t, tt.reason, reason)
			} else {
				require.Empty(t, reason)
			}
		})
	}
}

func TestLinuxKeyringStatusProbe_DirectMissingBusOutcome(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("DISPLAY", ":0")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "missing"))

	ok, _, outcome := keyringStatusProbe(t.Context(), NewKeyringProvider())
	require.False(t, ok)
	require.Equal(t, keyringProbeUnavailable, outcome)
}
