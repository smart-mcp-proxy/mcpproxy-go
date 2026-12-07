package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A core whose /mcp is reachable from other hosts and needs no credential lets
// anyone on the network drive every connected server and, unless management is
// disabled, approve quarantined tools and add servers. Doctor and the boot log
// must say so (personal edition; the server edition forces require_mcp_auth).
func TestUnauthenticatedNetworkListenFinding(t *testing.T) {
	cases := []struct {
		name    string
		listen  string
		reqAuth bool
		want    bool
	}{
		{"all interfaces", "0.0.0.0:8080", false, true},
		{"port only", ":8080", false, true},
		{"ipv6 unspecified", "[::]:8080", false, true},
		{"lan address", "192.168.1.20:8080", false, true},
		{"hostname", "kubic.home.arpa:8080", false, true},
		{"random port on all interfaces", "0.0.0.0:0", false, true},
		{"loopback v4", "127.0.0.1:8080", false, false},
		{"loopback v6", "[::1]:8080", false, false},
		{"localhost", "localhost:8080", false, false},
		{"auth required", "0.0.0.0:8080", true, false},
		{"stdio sentinel", ":0", false, false},
		{"no http listener", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Listen: tc.listen, RequireMCPAuth: tc.reqAuth}
			f := UnauthenticatedNetworkListenFinding(cfg)
			if !tc.want {
				assert.Empty(t, f)
				return
			}
			assert.Contains(t, f, tc.listen, "the finding must name the listen address")
			assert.Contains(t, f, "require_mcp_auth", "the finding must name the switch")
			assert.Contains(t, f, "127.0.0.1", "the finding must offer the loopback alternative")
			assert.Equal(t, 1, strings.Count(f, "\n")+1, "one line per finding")
			assert.Contains(t, DoctorFindings(cfg), f, "doctor must report it")
		})
	}
	assert.Empty(t, UnauthenticatedNetworkListenFinding(nil))
}

// Mutual TLS gates every request on a client certificate before /mcp.
func TestUnauthenticatedNetworkListenFinding_SilentUnderMutualTLS(t *testing.T) {
	cfg := &Config{Listen: "0.0.0.0:8443", TLS: &TLSConfig{Enabled: true, RequireClientCert: true}}
	assert.Empty(t, UnauthenticatedNetworkListenFinding(cfg))
	cfg.TLS.RequireClientCert = false
	assert.NotEmpty(t, UnauthenticatedNetworkListenFinding(cfg), "server-only TLS authenticates nobody")
}

// The finding names the default reach and every switch that narrows it,
// rather than computing rights the binding guard and profiles decide per
// request.
func TestUnauthenticatedNetworkListenFinding_NamesRestrictingSwitches(t *testing.T) {
	f := UnauthenticatedNetworkListenFinding(&Config{Listen: "0.0.0.0:8080"})
	for _, want := range []string{"MCP endpoints", "approve quarantined tools", "anonymous_profile", "disable_management", "read_only_mode", "allow_server_add"} {
		assert.Contains(t, f, want)
	}
	assert.Contains(t, UnauthenticatedNetworkListenFinding(&Config{Listen: "0.0.0.0:8080", AnonymousProfile: "guests", DisableManagement: true}), "require_mcp_auth",
		"restrictions narrow anonymous reach but the credential-free listener is still reported")
}
