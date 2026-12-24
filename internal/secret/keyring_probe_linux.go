//go:build linux

package secret

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/godbus/dbus/v5"
)

// User-facing reasons for the non-interactive status probe. They never name a
// secret or depend on a prompt being answered.
const (
	keyringStatusLockedReason      = "the OS keyring is locked; unlock it in your desktop session and try again"
	keyringStatusNoServiceReason   = "no OS keyring service is available on this session"
	keyringStatusIdleServiceReason = "the OS keyring service is not running yet; an explicit save can start it"
	keyringStatusUnreachableReason = "the OS keyring did not respond to a non-interactive status probe"
)

// keyringStatusProbe is the Linux status probe. Tests replace it to stay
// independent of the developer's session bus.
var keyringStatusProbe = probeLinuxKeyringStatus

// probeLinuxKeyringStatus reports whether the Secret Service login/default
// collection exists and is unlocked, without activating the service or ever
// calling Unlock.
//
// Every Linux result is definitive (including an unreachable user bus): the
// status path must never fall back to the go-keyring Get probe, which can
// raise an unlock prompt.
func probeLinuxKeyringStatus(parent context.Context, _ *KeyringProvider) (available bool, reason string, outcome keyringProbeOutcome) {
	switch strings.ToLower(os.Getenv("CI")) {
	case "1", "true", "yes":
		// The headless fast path reports the CI reason before this runs.
		return false, "", keyringProbeFallback
	}
	ctx, cancel := context.WithTimeout(parent, keyringProbeTimeout)
	defer cancel()

	bus, err := openUserSecretBus(ctx)
	if err != nil {
		return false, keyringStatusUnreachableReason, keyringProbeUnavailable
	}
	defer bus.Close()

	const (
		name       = "org.freedesktop.secrets"
		service    = "org.freedesktop.Secret.Service"
		collection = "org.freedesktop.Secret.Collection"
	)
	root := bus.Object(name, "/org/freedesktop/secrets")
	property := func(obj dbus.BusObject, iface, key string) (dbus.Variant, error) {
		var value dbus.Variant
		err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get",
			dbus.FlagNoAutoStart, iface, key).Store(&value)
		return value, err
	}

	value, err := property(root, service, "Collections")
	if err != nil {
		// ServiceUnknown means no Secret Service owns the name; FlagNoAutoStart
		// means we did not activate one. Timeouts, permission denials and
		// malformed replies are unreachable backend failures, not absence.
		var dbusErr dbus.Error
		if errors.As(err, &dbusErr) && (dbusErr.Name == "org.freedesktop.DBus.Error.ServiceUnknown" ||
			dbusErr.Name == "org.freedesktop.DBus.Error.NameHasNoOwner") {
			if secretServiceActivatable(ctx, bus) {
				return false, keyringStatusIdleServiceReason, keyringProbeActivatable
			}
			return false, keyringStatusNoServiceReason, keyringProbeAbsent
		}
		return false, keyringStatusUnreachableReason, keyringProbeUnavailable
	}
	paths, ok := value.Value().([]dbus.ObjectPath)
	if !ok {
		return false, keyringStatusUnreachableReason, keyringProbeUnavailable
	}

	selected := dbus.ObjectPath("/org/freedesktop/secrets/collection/login")
	found := false
	for _, path := range paths {
		if path == selected {
			found = true
			break
		}
	}
	if !found {
		var alias dbus.ObjectPath
		if err := root.CallWithContext(ctx, service+".ReadAlias",
			dbus.FlagNoAutoStart, "default").Store(&alias); err != nil || alias == "/" {
			return false, keyringStatusUnreachableReason, keyringProbeUnavailable
		}
		selected = alias
	}

	col := bus.Object(name, selected)
	lockedValue, err := property(col, collection, "Locked")
	if err != nil {
		return false, keyringStatusUnreachableReason, keyringProbeUnavailable
	}
	locked, ok := lockedValue.Value().(bool)
	if !ok {
		return false, keyringStatusUnreachableReason, keyringProbeUnavailable
	}
	if locked {
		return false, keyringStatusLockedReason, keyringProbeLocked
	}
	return true, "", keyringProbeAvailable
}

// secretServiceActivatable checks D-Bus activation metadata without starting
// the service. ListActivatableNames is a bus-daemon query and does not invoke
// the service's Exec command.
func secretServiceActivatable(ctx context.Context, bus *dbus.Conn) bool {
	var names []string
	err := bus.Object("org.freedesktop.DBus", "/org/freedesktop/DBus").
		CallWithContext(ctx, "org.freedesktop.DBus.ListActivatableNames", dbus.FlagNoAutoStart).
		Store(&names)
	if err != nil {
		return false
	}
	for _, name := range names {
		if name == "org.freedesktop.secrets" {
			return true
		}
	}
	return false
}
