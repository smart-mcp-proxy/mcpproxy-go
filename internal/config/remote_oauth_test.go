package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func remoteCfg(r *RemoteOAuthConfig) *Config {
	c := DefaultConfig()
	c.MCPOAuthEnabled = true
	c.RemoteOAuth = r
	return c
}

func fieldsOf(errs []ValidationError) []string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Field)
	}
	return out
}

func TestRemoteOAuth_DefaultIsOffAndValid(t *testing.T) {
	c := DefaultConfig()
	if c.RemoteOAuthEnabled() {
		t.Fatal("remote mode must be off by default")
	}
	if errs := c.remoteOAuthErrors(); len(errs) != 0 {
		t.Fatalf("default config has remote_oauth errors: %v", errs)
	}
	// An absent block must not appear in the serialised config (FR-003:
	// nothing new is written for a user who never turns it on).
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "remote_oauth") {
		t.Fatalf("default config serialises remote_oauth: %s", b)
	}
}

func TestRemoteOAuth_Validation(t *testing.T) {
	if isServerEditionBuild {
		t.Skip("personal edition only: the server edition refuses remote_oauth (TestRemoteOAuth_ServerEditionRefused)")
	}
	ok := "https://mcp.example.com"
	cases := []struct {
		name   string
		mcpOff bool
		r      RemoteOAuthConfig
		field  string // "" = valid
	}{
		{name: "valid", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok}},
		{name: "valid with port", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://mcp.example.com:8443"}},
		{name: "off with nothing", r: RemoteOAuthConfig{}},
		{name: "off with bad origin is fine", r: RemoteOAuthConfig{PublicOrigin: "http://x"}},
		{name: "needs mcp_oauth_enabled", mcpOff: true, r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok}, field: "remote_oauth.enabled"},
		{name: "origin required", r: RemoteOAuthConfig{Enabled: true}, field: "remote_oauth.public_origin"},
		{name: "http origin", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "http://mcp.example.com"}, field: "remote_oauth.public_origin"},
		{name: "trailing slash", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok + "/"}, field: "remote_oauth.public_origin"},
		{name: "path", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok + "/mcp"}, field: "remote_oauth.public_origin"},
		{name: "query", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok + "?a=b"}, field: "remote_oauth.public_origin"},
		{name: "empty query", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok + "?"}, field: "remote_oauth.public_origin"},
		{name: "fragment", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok + "#x"}, field: "remote_oauth.public_origin"},
		{name: "userinfo", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://u@mcp.example.com"}, field: "remote_oauth.public_origin"},
		{name: "localhost", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://localhost"}, field: "remote_oauth.public_origin"},
		{name: "localhost dot", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://localhost."}, field: "remote_oauth.public_origin"},
		{name: "sub.localhost", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://a.localhost"}, field: "remote_oauth.public_origin"},
		{name: "127.0.0.1", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://127.0.0.1"}, field: "remote_oauth.public_origin"},
		{name: "hex address", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://0x7f000001"}, field: "remote_oauth.public_origin"},
		{name: "decimal address", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://2130706433"}, field: "remote_oauth.public_origin"},
		{name: "public ip", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://203.0.113.7"}, field: "remote_oauth.public_origin"},
		{name: "hex last label", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://1.2.3.0x4"}, field: "remote_oauth.public_origin"},
		{name: "bracketed name", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://[mcp.example.com]"}, field: "remote_oauth.public_origin"},
		{name: "underscore", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://mcp_x.example.com"}, field: "remote_oauth.public_origin"},
		{name: "empty label", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://mcp..example.com"}, field: "remote_oauth.public_origin"},
		{name: "single label", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://intranet"}, field: "remote_oauth.public_origin"},
		{name: "127.1", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://127.1"}, field: "remote_oauth.public_origin"},
		{name: "::1", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://[::1]"}, field: "remote_oauth.public_origin"},
		{name: "mapped", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://[::ffff:127.0.0.1]"}, field: "remote_oauth.public_origin"},
		{name: "bad port", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://mcp.example.com:99999"}, field: "remote_oauth.public_origin"},
		{name: "empty port", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://mcp.example.com:"}, field: "remote_oauth.public_origin"},
		{name: "space", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: " https://mcp.example.com"}, field: "remote_oauth.public_origin"},
		{name: "empty redirect list", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok, RedirectURIs: []string{}}, field: "remote_oauth.redirect_uris"},
		{name: "http redirect", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok, RedirectURIs: []string{"http://a.example/cb"}}, field: "remote_oauth.redirect_uris[0]"},
		{name: "redirect with query", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok, RedirectURIs: []string{"https://a.example/cb?x=1"}}, field: "remote_oauth.redirect_uris[0]"},
		{name: "bad header name", r: RemoteOAuthConfig{ClientIPHeader: "CF Connecting IP"}, field: "remote_oauth.client_ip_header"},
		{name: "Host as header", r: RemoteOAuthConfig{ClientIPHeader: "host"}, field: "remote_oauth.client_ip_header"},
		{name: "good header", r: RemoteOAuthConfig{Enabled: true, PublicOrigin: ok, ClientIPHeader: "CF-Connecting-IP"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.r
			c := remoteCfg(&r)
			c.MCPOAuthEnabled = !tc.mcpOff
			errs := c.remoteOAuthErrors()
			if tc.field == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			for _, f := range fieldsOf(errs) {
				if f == tc.field {
					return
				}
			}
			t.Fatalf("want an error on %s, got %v", tc.field, errs)
		})
	}
}

// FR-002: Validate (load and reload) refuses an enabled-but-invalid block.
func TestRemoteOAuth_ValidateIsFatal(t *testing.T) {
	if isServerEditionBuild {
		t.Skip("personal edition only: the server edition refuses remote_oauth (TestRemoteOAuth_ServerEditionRefused)")
	}
	c := remoteCfg(&RemoteOAuthConfig{Enabled: true, PublicOrigin: "http://insecure.example"})
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "remote_oauth.public_origin") {
		t.Fatalf("Validate must fail on the origin, got %v", err)
	}
	c = remoteCfg(&RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://mcp.example.com"})
	c.MCPOAuthEnabled = false
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "mcp_oauth_enabled") {
		t.Fatalf("Validate must require mcp_oauth_enabled, got %v", err)
	}
}

func TestRemoteOAuth_NormalizedOriginAndDefaults(t *testing.T) {
	r := &RemoteOAuthConfig{Enabled: true, PublicOrigin: "HTTPS://MCP.Example.COM:8443"}
	if got := r.NormalizedPublicOrigin(); got != "https://mcp.example.com:8443" {
		t.Fatalf("normalized origin = %q", got)
	}
	if got := r.EffectiveRedirectURIs(); len(got) != len(DefaultRemoteOAuthRedirectURIs) {
		t.Fatalf("default redirect list = %v", got)
	}
	for _, u := range DefaultRemoteOAuthRedirectURIs {
		if msg := remoteRedirectURIProblem(u); msg != "" {
			t.Fatalf("default entry %s invalid: %s", u, msg)
		}
	}
}

func TestRemoteOAuth_EnvOverrideIsProcessOnly(t *testing.T) {
	if isServerEditionBuild {
		t.Skip("personal edition only: the server edition refuses remote_oauth (TestRemoteOAuth_ServerEditionRefused)")
	}
	t.Setenv(EnvRemoteOAuthEnabled, "")
	t.Setenv(EnvRemoteOAuthPublicOrigin, "")
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	base := DefaultConfig()
	base.MCPOAuthEnabled = true
	if err := SaveConfig(base, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvRemoteOAuthEnabled, "true")
	t.Setenv(EnvRemoteOAuthPublicOrigin, "https://env.example.com")
	t.Cleanup(ResetProcessOverrides)
	cfg, err := LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RemoteOAuthEnabled() || cfg.RemoteOAuth.PublicOrigin != "https://env.example.com" {
		t.Fatalf("env override not applied: %+v", cfg.RemoteOAuth)
	}
	if err := SaveConfig(cfg, path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "env.example.com") || strings.Contains(string(raw), "remote_oauth") {
		t.Fatalf("env override persisted: %s", raw)
	}
}

func TestRemoteOAuth_ServerEditionRefused(t *testing.T) {
	if !isServerEditionBuild {
		t.Skip("server edition only")
	}
	c := DefaultConfig()
	c.MCPOAuthEnabled = true
	c.RemoteOAuth = &RemoteOAuthConfig{Enabled: true, PublicOrigin: "https://mcp.example.com"}
	found := false
	for _, e := range c.remoteOAuthErrors() {
		found = found || e.Field == "remote_oauth.enabled"
	}
	if !found {
		t.Fatalf("the server edition must refuse remote_oauth.enabled: %v", c.remoteOAuthErrors())
	}
}
