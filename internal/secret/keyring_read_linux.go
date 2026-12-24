package secret

import (
	"context"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/zalando/go-keyring/secret_service"
)

// A recovery attempt must never prompt for unlock or activate a service.
// Use an owned, deadline-bound connection to the local user bus.
func readUpstreamKeyring(parent context.Context, provider *KeyringProvider, ref Ref) (string, error, bool) {
	// Keep the provider's CI opt-out, including on runners with a session bus.
	switch strings.ToLower(os.Getenv("CI")) {
	case "1", "true", "yes":
		return "", ErrKeyringReadUnavailable, true
	}
	ctx, cancel := context.WithTimeout(parent, keyringOpTimeout)
	defer cancel()
	bus, err := openUserSecretBus(ctx)
	if err != nil {
		return "", err, true
	}
	defer bus.Close()
	const name = "org.freedesktop.secrets"
	const service = "org.freedesktop.Secret.Service"
	const collection = "org.freedesktop.Secret.Collection"
	const item = "org.freedesktop.Secret.Item"
	root := bus.Object(name, "/org/freedesktop/secrets")
	prop := func(obj dbus.BusObject, iface, key string) (dbus.Variant, error) {
		var value dbus.Variant
		err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", dbus.FlagNoAutoStart, iface, key).Store(&value)
		return value, err
	}
	// Preserve go-keyring's login collection preference and default alias.
	value, err := prop(root, service, "Collections")
	if err != nil {
		return "", ErrKeyringReadUnavailable, true
	}
	paths, ok := value.Value().([]dbus.ObjectPath)
	if !ok {
		return "", ErrKeyringReadUnavailable, true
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
		if root.CallWithContext(ctx, service+".ReadAlias", dbus.FlagNoAutoStart, "default").Store(&selected) != nil || selected == "/" {
			return "", ErrKeyringReadUnavailable, true
		}
	}
	col := bus.Object(name, selected)
	checkUnlocked := func(obj dbus.BusObject, iface string) error {
		value, err := prop(obj, iface, "Locked")
		if err != nil {
			return ErrKeyringReadUnavailable
		}
		locked, ok := value.Value().(bool)
		if !ok {
			return ErrKeyringReadUnavailable
		}
		if locked {
			return ErrKeyringReadLocked
		}
		return nil
	}
	if err := checkUnlocked(col, collection); err != nil {
		return "", err, true
	}
	var matches []dbus.ObjectPath
	if col.CallWithContext(ctx, collection+".SearchItems", dbus.FlagNoAutoStart, map[string]string{
		"service": provider.serviceName, "username": ref.Name,
	}).Store(&matches) != nil {
		return "", ErrKeyringReadUnavailable, true
	}
	if len(matches) == 0 {
		return "", ErrKeyringReadMissing, true
	}
	if len(matches) != 1 {
		return "", ErrKeyringReadAmbiguous, true
	}
	obj := bus.Object(name, matches[0])
	if err := checkUnlocked(obj, item); err != nil {
		return "", err, true
	}

	var output dbus.Variant
	var session dbus.ObjectPath
	if root.CallWithContext(ctx, service+".OpenSession", dbus.FlagNoAutoStart, "plain", dbus.MakeVariant("")).Store(&output, &session) != nil {
		return "", ErrKeyringReadUnavailable, true
	}
	defer bus.Object(name, session).CallWithContext(ctx, "org.freedesktop.Secret.Session.Close", dbus.FlagNoAutoStart)
	var result ss.Secret
	if obj.CallWithContext(ctx, item+".GetSecret", dbus.FlagNoAutoStart, session).Store(&result) != nil {
		// A lock may have appeared since the check. Never issue Unlock.
		if err := checkUnlocked(obj, item); err == ErrKeyringReadLocked {
			return "", err, true
		}
		return "", ErrKeyringReadUnavailable, true
	}
	valueText := string(result.Value)
	if strings.TrimSpace(valueText) == "" {
		return "", ErrKeyringReadMissing, true
	}
	return valueText, nil, true
}

// openUserSecretBus dials and authenticates to the local user session bus
// without activating any D-Bus service. The connection is bound to the
// deadline of ctx. Callers must Close the returned connection.
func openUserSecretBus(ctx context.Context) (*dbus.Conn, error) {
	address := localBusSocket(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if address == "" {
		return nil, ErrKeyringReadUnavailable
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "unix", address)
	if err != nil {
		return nil, ErrKeyringReadUnavailable
	}
	deadline, _ := ctx.Deadline()
	if err := raw.SetDeadline(deadline); err != nil {
		_ = raw.Close()
		return nil, ErrKeyringReadUnavailable
	}
	bus, err := dbus.NewConn(raw, dbus.WithContext(ctx))
	if err != nil {
		_ = raw.Close()
		return nil, ErrKeyringReadUnavailable
	}
	if err := bus.Auth([]dbus.Auth{dbus.AuthExternal(strconv.Itoa(os.Getuid()))}); err != nil {
		_ = bus.Close()
		return nil, ErrKeyringReadUnavailable
	}
	if err := bus.Hello(); err != nil {
		_ = bus.Close()
		return nil, ErrKeyringReadUnavailable
	}
	return bus, nil
}

func localBusSocket(address string) string {
	// systemd user services may inherit no address. Never fall back to a
	// different bus when the caller supplied an explicit address.
	if address == "" {
		return "/run/user/" + strconv.Itoa(os.Getuid()) + "/bus"
	}
	// godbus may connect to the first endpoint. Skipping it could read
	// a credential from a different session bus than the ordinary provider.
	endpoint, _, _ := strings.Cut(address, ";")
	attributes, ok := strings.CutPrefix(endpoint, "unix:")
	if !ok {
		return ""
	}
	for _, attribute := range strings.Split(attributes, ",") {
		key, raw, ok := strings.Cut(attribute, "=")
		if !ok {
			continue
		}
		value, err := url.PathUnescape(raw)
		if err != nil || strings.ContainsRune(value, 0) {
			continue
		}
		switch key {
		case "path":
			if strings.HasPrefix(value, "/") {
				return value
			}
		case "abstract":
			if value != "" {
				return "\x00" + value
			}
		}
	}
	return ""
}
