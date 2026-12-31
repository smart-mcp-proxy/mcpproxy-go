package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

func warningCodes(r *contracts.RemoteOAuthReport) []string {
	var out []string
	for _, w := range r.Warnings {
		out = append(out, w.Code)
	}
	return out
}

// FR-035 / FR-003: no section while remote mode was never used.
func TestRemoteOAuthReport_NothingWhenNeverUsed(t *testing.T) {
	h := newRemoteHarness(t)
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	assert.Nil(t, h.svc.Report())
	h.svc.SetIngressProbe(func() RemoteIngressProbe { return RemoteIngressProbe{} })
	assert.Nil(t, h.svc.Report())
}

func TestRemoteOAuthReport_OnWithWarnings(t *testing.T) {
	h := newRemoteHarness(t)
	on := true
	h.setConfig(func(c *config.Config) {
		c.Listen = ":8080"
		c.TrustedHosts = []string{"mcp.lan"}
		c.TrustedProxies = []string{"10.0.0.1"}
		c.RequireMCPAuth = false
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "dot-write", MaxTier: "write", AllowRemote: &on})
	})
	h.svc.SetIngressProbe(func() RemoteIngressProbe {
		return RemoteIngressProbe{MarkerPresent: true, OnSince: h.now().Add(-2 * time.Hour),
			Classified: map[string]int{"cf_ray": 0}}
	})
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	h.signIn("chatgpt")
	h.svc.noteCapHit()

	r := h.svc.Report()
	require.NotNil(t, r)
	assert.True(t, r.Enabled)
	assert.Equal(t, remoteOriginT, r.PublicOrigin)
	assert.Equal(t, 1, r.RemoteClients)
	assert.Equal(t, 1, r.ActiveLogins)
	assert.Equal(t, []string{"dot-readonly", "dot-write"}, r.AllowRemoteProfiles)
	assert.Equal(t, []string{
		contracts.RemoteOAuthWarnListenNotLoopback, contracts.RemoteOAuthWarnTrustedHosts, contracts.RemoteOAuthWarnTrustedProxies,
		contracts.RemoteOAuthWarnNoRemoteTraffic, contracts.RemoteOAuthWarnMCPAuthOff, contracts.RemoteOAuthWarnProfileWrites,
		contracts.RemoteOAuthWarnPendingCap,
	}, warningCodes(r))
}

func TestRemoteOAuthReport_QuietWhenWellConfigured(t *testing.T) {
	h := newRemoteHarness(t)
	h.setConfig(func(c *config.Config) { c.Listen = "127.0.0.1:8080"; c.RequireMCPAuth = true })
	h.svc.SetIngressProbe(func() RemoteIngressProbe {
		return RemoteIngressProbe{MarkerPresent: true, OnSince: h.now().Add(-2 * time.Hour), EverClassified: true}
	})
	r := h.svc.Report()
	require.NotNil(t, r)
	assert.Empty(t, r.Warnings)
}

func TestRemoteOAuthReport_OffAfterUse(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	h.signIn("chatgpt")
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	h.svc.SetIngressProbe(func() RemoteIngressProbe { return RemoteIngressProbe{MarkerPresent: true} })
	r := h.svc.Report()
	require.NotNil(t, r)
	assert.False(t, r.Enabled)
	assert.Equal(t, remoteOriginT, r.PublicOrigin, "the configured origin is shown while off (FR-035)")
	assert.Equal(t, []string{contracts.RemoteOAuthWarnProfileModeOff, contracts.RemoteOAuthWarnMarkerModeOff}, warningCodes(r))

	// A cap hit inside the hour is still reported after switching off.
	h.svc.noteCapHit()
	assert.Contains(t, warningCodes(h.svc.Report()), contracts.RemoteOAuthWarnPendingCap)
	capMessage := func() string {
		for _, w := range h.svc.Report().Warnings {
			if w.Code == contracts.RemoteOAuthWarnPendingCap {
				return w.Message
			}
		}
		return ""
	}
	assert.True(t, strings.HasPrefix(capMessage(), "1 remote"), capMessage())
	// Only the last 64 are remembered: past that the count is a lower bound.
	for i := 0; i < remoteCapHitsKept+10; i++ {
		h.svc.noteCapHit()
	}
	assert.True(t, strings.HasPrefix(capMessage(), "At least 64 remote"), capMessage())

	// Another public origin: the old logins are reported as unusable.
	h.setConfig(func(c *config.Config) {
		c.RemoteOAuth.Enabled = true
		c.RemoteOAuth.PublicOrigin = "https://other.example.com"
	})
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.PublicOrigin = remoteOriginT })
	r = h.svc.Report()
	require.NotNil(t, r)
	assert.Equal(t, 0, r.ActiveLogins, "revoked by the origin change (FR-025)")
}

// Spec 145 edge case: a profile deleted while a remote client is bound makes
// the client deny-all; the doctor warns and no longer counts its login.
func TestRemoteOAuthReport_DanglingBinding(t *testing.T) {
	h := newRemoteHarness(t)
	h.setConfig(func(c *config.Config) { c.Listen = "127.0.0.1:8080"; c.RequireMCPAuth = true })
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	h.signIn("chatgpt")
	require.Equal(t, 1, h.svc.Report().ActiveLogins)

	h.setConfig(func(c *config.Config) {
		var kept []config.ProfileConfig
		for _, p := range c.Profiles {
			if p.Name != "dot-readonly" {
				kept = append(kept, p)
			}
		}
		c.Profiles = kept
	})
	r := h.svc.Report()
	require.NotNil(t, r)
	assert.Equal(t, 0, r.ActiveLogins)
	assert.Contains(t, warningCodes(r), contracts.RemoteOAuthWarnClientProfileMissing)
}
