package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 145 FR-020a: `allow_remote` is off by default, a whole-profile save
// that omits it leaves it unchanged, and a save that sets it must carry the
// value it expects to replace (`allow_remote_base`).

func bptr(b bool) *bool { return &b }

func (h *profilesHarness) storedAllowRemote(name string) bool {
	h.t.Helper()
	cfg := h.rt.Config()
	for _, p := range cfg.Profiles {
		if p.Name == name {
			require.Nil(h.t, p.AllowRemoteBase, "allow_remote_base is write-only and never stored")
			return p.AllowRemote != nil && *p.AllowRemote
		}
	}
	h.t.Fatalf("profile %s not found", name)
	return false
}

func TestProfileAllowRemote_DefaultOffAndOmitKeeps(t *testing.T) {
	h := newProfilesHarness(t)
	ctx := context.Background()
	_, err := h.svc.Create(ctx, h.actor(), config.ProfileConfig{Name: "remote-ro", MaxTier: "read"})
	require.NoError(t, err)
	require.False(t, h.storedAllowRemote("remote-ro"), "default off")

	// Switch on with the expected base.
	res, err := h.svc.Update(ctx, h.actor(), "remote-ro", config.ProfileConfig{Name: "remote-ro", MaxTier: "read",
		AllowRemote: bptr(true), AllowRemoteBase: bptr(false)})
	require.NoError(t, err)
	require.True(t, h.storedAllowRemote("remote-ro"))
	require.NotNil(t, res.Profile.AllowRemote)
	require.True(t, *res.Profile.AllowRemote)

	// A Web UI / macOS save of an unrelated field (no allow_remote) keeps it.
	_, err = h.svc.Update(ctx, h.actor(), "remote-ro", config.ProfileConfig{Name: "remote-ro", MaxTier: "read", Title: "RO"})
	require.NoError(t, err)
	require.True(t, h.storedAllowRemote("remote-ro"), "omitted allow_remote must not drop the switch")

	// Re-sending the stored value with no base is a harmless no-op.
	_, err = h.svc.Update(ctx, h.actor(), "remote-ro", config.ProfileConfig{Name: "remote-ro", MaxTier: "read", AllowRemote: bptr(true)})
	require.NoError(t, err)
}

func TestProfileAllowRemote_StaleBaseConflicts(t *testing.T) {
	h := newProfilesHarness(t)
	ctx := context.Background()
	_, err := h.svc.Create(ctx, h.actor(), config.ProfileConfig{Name: "pr"})
	require.NoError(t, err)

	// Stale base (editor opened when it was on, now off): refused, nothing saved.
	_, err = h.svc.Update(ctx, h.actor(), "pr", config.ProfileConfig{Name: "pr", Title: "changed",
		AllowRemote: bptr(true), AllowRemoteBase: bptr(true)})
	var conflict *AllowRemoteConflictError
	require.True(t, errors.As(err, &conflict), "got %v", err)
	require.Equal(t, AllowRemoteConflictCode, conflict.Code())
	require.False(t, h.storedAllowRemote("pr"))
	v, err := h.svc.Get(ctx, "pr", ViewerScope{})
	require.NoError(t, err)
	require.Empty(t, v.Title, "the whole update is refused")

	// No base, value differs from stored: refused too.
	_, err = h.svc.Update(ctx, h.actor(), "pr", config.ProfileConfig{Name: "pr", AllowRemote: bptr(true)})
	require.True(t, errors.As(err, &conflict), "got %v", err)
	require.False(t, h.storedAllowRemote("pr"))

	// Switching off with the right base works and keeps the stored form clean.
	_, err = h.svc.Update(ctx, h.actor(), "pr", config.ProfileConfig{Name: "pr", AllowRemote: bptr(true), AllowRemoteBase: bptr(false)})
	require.NoError(t, err)
	_, err = h.svc.Update(ctx, h.actor(), "pr", config.ProfileConfig{Name: "pr", AllowRemote: bptr(false), AllowRemoteBase: bptr(true)})
	require.NoError(t, err)
	require.False(t, h.storedAllowRemote("pr"))
}

func TestProfileAllowRemote_RenameKeepsSwitch(t *testing.T) {
	h := newProfilesHarness(t)
	ctx := context.Background()
	_, err := h.svc.Create(ctx, h.actor(), config.ProfileConfig{Name: "a", AllowRemote: bptr(true), AllowRemoteBase: bptr(false)})
	require.NoError(t, err)
	require.True(t, h.storedAllowRemote("a"))
	_, err = h.svc.Rename(ctx, h.actor(), "a", "b")
	require.NoError(t, err)
	require.True(t, h.storedAllowRemote("b"))
}

func TestProfileAllowRemote_DiffRecorded(t *testing.T) {
	d := diffProfileFields(config.ProfileConfig{Name: "p"}, config.ProfileConfig{Name: "p", AllowRemote: bptr(true)})
	require.Contains(t, d, "allow_remote")
}
