package contracts

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// telemetryEnabledFromContract marshals the contract representation of cfg and
// extracts the resolved telemetry.enabled value (or reports it absent).
func telemetryEnabledFromContract(t *testing.T, cfg *config.Config) (enabled, present bool) {
	t.Helper()
	raw, err := json.Marshal(ConvertConfigToContract(cfg))
	require.NoError(t, err)

	var decoded struct {
		Telemetry *struct {
			Enabled *bool `json:"enabled"`
		} `json:"telemetry"`
	}
	require.NoError(t, json.Unmarshal(raw, &decoded))
	if decoded.Telemetry == nil || decoded.Telemetry.Enabled == nil {
		return false, false
	}
	return *decoded.Telemetry.Enabled, true
}

// TestConvertConfigToContract_TelemetryMaterializedOnFreshDefault asserts that
// /api/v1/config exposes the resolved telemetry.enabled value (true) on a fresh
// install where Telemetry is nil, instead of omitting the key (which clients
// coerce to false). Regression test for MCP-2477.
func TestConvertConfigToContract_TelemetryMaterializedOnFreshDefault(t *testing.T) {
	t.Setenv("MCPPROXY_TELEMETRY", "") // ensure no env override
	cfg := config.DefaultConfig()
	require.Nil(t, cfg.Telemetry, "precondition: DefaultConfig leaves Telemetry nil")

	enabled, present := telemetryEnabledFromContract(t, cfg)
	assert.True(t, present, "telemetry.enabled must be present in the API response")
	assert.True(t, enabled, "telemetry.enabled must serialize as true on a fresh default install")

	// Materialization must not mutate the shared config.
	assert.Nil(t, cfg.Telemetry, "ConvertConfigToContract must not mutate the source config")
}

// TestConvertConfigToContract_TelemetryEnabledNilMaterialized covers the case
// where a TelemetryConfig exists but Enabled is nil — it must resolve to true.
func TestConvertConfigToContract_TelemetryEnabledNilMaterialized(t *testing.T) {
	t.Setenv("MCPPROXY_TELEMETRY", "")
	cfg := config.DefaultConfig()
	cfg.Telemetry = &config.TelemetryConfig{AnonymousID: "abc"} // Enabled nil

	enabled, present := telemetryEnabledFromContract(t, cfg)
	assert.True(t, present, "telemetry.enabled must be present when Enabled is nil")
	assert.True(t, enabled, "telemetry.enabled must resolve to true when Enabled is nil")
	assert.Nil(t, cfg.Telemetry.Enabled, "source TelemetryConfig.Enabled must remain nil")
}

// TestConvertConfigToContract_TelemetryExplicitFalsePreserved asserts an
// explicit opt-out is faithfully serialized (not overwritten by the default).
func TestConvertConfigToContract_TelemetryExplicitFalsePreserved(t *testing.T) {
	t.Setenv("MCPPROXY_TELEMETRY", "")
	disabled := false
	cfg := config.DefaultConfig()
	cfg.Telemetry = &config.TelemetryConfig{Enabled: &disabled}

	enabled, present := telemetryEnabledFromContract(t, cfg)
	assert.True(t, present, "telemetry.enabled must be present when explicitly set")
	assert.False(t, enabled, "explicit telemetry opt-out must be preserved")
}

// TestConvertGenericServersToTyped_OAuth verifies OAuth config is properly extracted
func TestConvertGenericServersToTyped_OAuth(t *testing.T) {
	// Simulate the map structure returned from the management service
	genericServers := []map[string]interface{}{
		{
			"id":            "sentry",
			"name":          "sentry",
			"url":           "https://mcp.sentry.dev/mcp",
			"protocol":      "http",
			"enabled":       true,
			"quarantined":   false,
			"connected":     false,
			"status":        "connecting",
			"authenticated": false,
			"tool_count":    0,
			"created":       time.Date(2025, 11, 29, 15, 49, 25, 0, time.UTC),
			"updated":       time.Date(2025, 11, 29, 15, 49, 25, 0, time.UTC),
			"oauth": map[string]interface{}{
				"discovery": map[string]interface{}{
					"issuer":                 "https://mcp.sentry.dev",
					"authorization_endpoint": "https://mcp.sentry.dev/oauth/authorize",
					"token_endpoint":         "https://mcp.sentry.dev/oauth/token",
				},
				"registered_client_id": "dcr-client",
				"has_refresh_token":    true,
				"client_id":            "test-client-id",
				"scopes":               []interface{}{"read", "write"},
				"extra_params": map[string]interface{}{
					"resource": "https://mcp.sentry.dev/mcp",
					"audience": "sentry-api",
				},
				"redirect_port": 8080,
			},
			"last_error": "OAuth authorization required",
		},
	}

	servers := ConvertGenericServersToTyped(genericServers)

	require.Len(t, servers, 1, "Should convert exactly one server")

	server := servers[0]
	assert.Equal(t, "sentry", server.Name)
	assert.Equal(t, "https://mcp.sentry.dev/mcp", server.URL)
	assert.Equal(t, false, server.Authenticated)

	// The critical assertions: OAuth config should be extracted
	require.NotNil(t, server.OAuth, "OAuth config should not be nil")
	require.NotNil(t, server.OAuth.Discovery)
	assert.Equal(t, "https://mcp.sentry.dev", server.OAuth.Discovery.Issuer)
	assert.Equal(t, "https://mcp.sentry.dev/oauth/authorize", server.OAuth.Discovery.AuthorizationEndpoint)
	assert.Equal(t, "https://mcp.sentry.dev/oauth/token", server.OAuth.Discovery.TokenEndpoint)
	assert.Equal(t, "dcr-client", server.OAuth.RegisteredClientID)
	assert.True(t, server.OAuth.HasRefreshToken)
	assert.Equal(t, "test-client-id", server.OAuth.ClientID)
	assert.Equal(t, []string{"read", "write"}, server.OAuth.Scopes)
	assert.Equal(t, 8080, server.OAuth.RedirectPort)

	require.NotNil(t, server.OAuth.ExtraParams, "ExtraParams should not be nil")
	assert.Equal(t, "https://mcp.sentry.dev/mcp", server.OAuth.ExtraParams["resource"])
	assert.Equal(t, "sentry-api", server.OAuth.ExtraParams["audience"])
}

// TestConvertGenericServersToTyped_EmptyOAuth verifies empty OAuth config creates non-nil OAuth struct
func TestConvertGenericServersToTyped_EmptyOAuth(t *testing.T) {
	genericServers := []map[string]interface{}{
		{
			"id":            "test-server",
			"name":          "test-server",
			"enabled":       true,
			"connected":     false,
			"authenticated": false,
			"tool_count":    0,
			"oauth":         map[string]interface{}{}, // Empty OAuth config
		},
	}

	servers := ConvertGenericServersToTyped(genericServers)

	require.Len(t, servers, 1)
	require.NotNil(t, servers[0].OAuth, "Even empty oauth map should create non-nil OAuth config")
	assert.Nil(t, servers[0].OAuth.Discovery)
	assert.Empty(t, servers[0].OAuth.ClientID)
}

// TestConvertGenericServersToTyped_SourceRegistry verifies registry provenance
// (MCP-901) is carried through the generic-map fallback projection so the
// approval/quarantine view can show a server's origin.
func TestConvertGenericServersToTyped_SourceRegistry(t *testing.T) {
	genericServers := []map[string]interface{}{
		{
			"id":                         "everything",
			"name":                       "everything",
			"enabled":                    true,
			"source_registry_id":         "modelcontextprotocol",
			"source_registry_provenance": "custom",
		},
		{
			// Manually-configured server: both fields absent → empty.
			"id":      "manual",
			"name":    "manual",
			"enabled": true,
		},
	}

	servers := ConvertGenericServersToTyped(genericServers)
	require.Len(t, servers, 2)

	assert.Equal(t, "modelcontextprotocol", servers[0].SourceRegistryID)
	assert.Equal(t, "custom", servers[0].SourceRegistryProvenance)

	assert.Empty(t, servers[1].SourceRegistryID, "manual server carries no registry id")
	assert.Empty(t, servers[1].SourceRegistryProvenance)
}

// TestConvertServerConfig_SourceRegistry verifies the direct config→contracts
// mapper populates registry provenance (MCP-901).
func TestConvertServerConfig_SourceRegistry(t *testing.T) {
	cfg := &config.ServerConfig{
		Name:                     "everything",
		Protocol:                 "stdio",
		Enabled:                  true,
		SourceRegistryID:         "modelcontextprotocol",
		SourceRegistryProvenance: config.RegistryProvenanceCustom,
	}

	server := ConvertServerConfig(cfg, nil, "ready", true, 3, false)
	require.NotNil(t, server)
	assert.Equal(t, "modelcontextprotocol", server.SourceRegistryID)
	assert.Equal(t, config.RegistryProvenanceCustom, server.SourceRegistryProvenance)

	// Manual server (no source registry) leaves both empty.
	manual := ConvertServerConfig(&config.ServerConfig{Name: "manual", Enabled: true}, nil, "ready", true, 0, false)
	assert.Empty(t, manual.SourceRegistryID)
	assert.Empty(t, manual.SourceRegistryProvenance)
}

// TestConvertGenericServersToTyped_AutoApproveToolChanges verifies the
// per-server auto_approve_tool_changes flag (MCP-2940) survives the
// generic-map fallback projection so the Web UI toggle can read it. A server
// that never set the flag must leave the pointer nil (tri-state), not coerce
// to false.
func TestConvertGenericServersToTyped_AutoApproveToolChanges(t *testing.T) {
	genericServers := []map[string]interface{}{
		{"id": "on", "name": "on", "enabled": true, "auto_approve_tool_changes": true},
		{"id": "off", "name": "off", "enabled": true, "auto_approve_tool_changes": false},
		{"id": "unset", "name": "unset", "enabled": true},
	}

	servers := ConvertGenericServersToTyped(genericServers)
	require.Len(t, servers, 3)

	require.NotNil(t, servers[0].AutoApproveToolChanges)
	assert.True(t, *servers[0].AutoApproveToolChanges)

	require.NotNil(t, servers[1].AutoApproveToolChanges)
	assert.False(t, *servers[1].AutoApproveToolChanges)

	assert.Nil(t, servers[2].AutoApproveToolChanges, "unset flag must stay nil, not coerce to false")
}

// TestConvertServerConfig_AutoApproveToolChanges verifies the direct
// config→contracts mapper carries the auto_approve_tool_changes pointer.
func TestConvertServerConfig_AutoApproveToolChanges(t *testing.T) {
	on := true
	cfg := &config.ServerConfig{Name: "on", Enabled: true, AutoApproveToolChanges: &on}
	server := ConvertServerConfig(cfg, nil, "ready", true, 0, false)
	require.NotNil(t, server.AutoApproveToolChanges)
	assert.True(t, *server.AutoApproveToolChanges)

	unset := ConvertServerConfig(&config.ServerConfig{Name: "unset", Enabled: true}, nil, "ready", true, 0, false)
	assert.Nil(t, unset.AutoApproveToolChanges)
}

// TestConvertServerConfig_InitTimeout verifies the per-server init_timeout
// override (MCP-3322) round-trips through both the direct and generic-map
// converters, and stays nil/omitted when unset.
func TestConvertServerConfig_InitTimeout(t *testing.T) {
	it := config.Duration(120 * time.Second)
	cfg := &config.ServerConfig{Name: "slack", Enabled: true, InitTimeout: &it}
	server := ConvertServerConfig(cfg, nil, "ready", true, 0, false)
	require.NotNil(t, server.InitTimeout)
	assert.Equal(t, 120*time.Second, server.InitTimeout.Duration())

	unset := ConvertServerConfig(&config.ServerConfig{Name: "unset", Enabled: true}, nil, "ready", true, 0, false)
	assert.Nil(t, unset.InitTimeout, "unset init_timeout must stay nil")

	generic := ConvertGenericServersToTyped([]map[string]interface{}{
		{"id": "slack", "name": "slack", "enabled": true, "init_timeout": "120s"},
		{"id": "unset", "name": "unset", "enabled": true},
	})
	require.Len(t, generic, 2)
	require.NotNil(t, generic[0].InitTimeout)
	assert.Equal(t, 120*time.Second, generic[0].InitTimeout.Duration())
	assert.Nil(t, generic[1].InitTimeout)
}

// TestConvertGenericServersToTyped_NoOAuth verifies servers without OAuth have nil OAuth field
func TestConvertGenericServersToTyped_NoOAuth(t *testing.T) {
	genericServers := []map[string]interface{}{
		{
			"id":            "test-server",
			"name":          "test-server",
			"enabled":       true,
			"connected":     true,
			"authenticated": false,
			"tool_count":    5,
			// No oauth field at all
		},
	}

	servers := ConvertGenericServersToTyped(genericServers)

	require.Len(t, servers, 1)
	assert.Nil(t, servers[0].OAuth, "Servers without OAuth config should have nil OAuth field")
}

// TestConvertGenericToolsToTyped_PreservesInputSchema asserts the management
// tool-list conversion keeps the upstream input schema. Every producer of the
// generic tool map emits the schema under the "inputSchema" key (e.g.
// internal/runtime/runtime.go:2141 GetServerTools, internal/server/server.go:2367),
// so a converter that only reads "schema" silently drops every schema on the
// /api/v1/tools response. Regression guard for MCP-3132/MCP-3167: without real
// schemas the live benchmark baseline is no longer a full-schema token count.
func TestConvertGenericToolsToTyped_PreservesInputSchema(t *testing.T) {
	inputSchema := map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"path": map[string]interface{}{"type": "string"},
		},
	}
	generic := []map[string]interface{}{
		{
			"name":        "read_file",
			"server_name": "fs",
			"description": "Read a file",
			"inputSchema": inputSchema, // key the runtime/server map builders actually emit
		},
	}

	typed := ConvertGenericToolsToTyped(generic)

	require.Len(t, typed, 1)
	assert.Equal(t, inputSchema, typed[0].Schema, "input schema must survive conversion to the /api/v1/tools response")
}

// TestConvertGenericToolsToTyped_SchemaLegacyFallback keeps the historical
// "schema" key working so any in-process caller that still emits it is not
// regressed by the inputSchema fix.
func TestConvertGenericToolsToTyped_SchemaLegacyFallback(t *testing.T) {
	schema := map[string]interface{}{"type": "object"}
	generic := []map[string]interface{}{
		{"name": "t", "server_name": "s", "description": "d", "schema": schema},
	}

	typed := ConvertGenericToolsToTyped(generic)

	require.Len(t, typed, 1)
	assert.Equal(t, schema, typed[0].Schema, "legacy schema key must still be honored")
}

// TestConvertServerConfig_ConcurrencyOverrides verifies the spec-093 per-server
// concurrency overrides round-trip through both converters with tri-state
// semantics intact: absent stays nil (inherit the default set) and an explicit
// 0 is preserved as "disabled for this server", not collapsed into absent.
func TestConvertServerConfig_ConcurrencyOverrides(t *testing.T) {
	maxConc, queueSize := 5, 10
	qt := config.Duration(45 * time.Second)
	cfg := &config.ServerConfig{
		Name: "db", Enabled: true,
		MaxConcurrentRequests: &maxConc,
		QueueSize:             &queueSize,
		QueueTimeout:          &qt,
	}
	server := ConvertServerConfig(cfg, nil, "ready", true, 0, false)
	require.NotNil(t, server.MaxConcurrentRequests)
	assert.Equal(t, 5, *server.MaxConcurrentRequests)
	require.NotNil(t, server.QueueSize)
	assert.Equal(t, 10, *server.QueueSize)
	require.NotNil(t, server.QueueTimeout)
	assert.Equal(t, 45*time.Second, server.QueueTimeout.Duration())

	unset := ConvertServerConfig(&config.ServerConfig{Name: "unset", Enabled: true}, nil, "ready", true, 0, false)
	assert.Nil(t, unset.MaxConcurrentRequests, "absent must stay nil so the server inherits the default set")
	assert.Nil(t, unset.QueueSize)
	assert.Nil(t, unset.QueueTimeout)

	optOut := 0
	disabled := ConvertServerConfig(&config.ServerConfig{Name: "off", Enabled: true, MaxConcurrentRequests: &optOut}, nil, "ready", true, 0, false)
	require.NotNil(t, disabled.MaxConcurrentRequests, "an explicit 0 opt-out must survive the conversion")
	assert.Equal(t, 0, *disabled.MaxConcurrentRequests)

	generic := ConvertGenericServersToTyped([]map[string]interface{}{
		// JSON round-trip shape: numbers arrive as float64.
		{"id": "db", "name": "db", "enabled": true, "max_concurrent_requests": float64(5), "queue_size": float64(0), "queue_timeout": "45s"},
		{"id": "unset", "name": "unset", "enabled": true},
	})
	require.Len(t, generic, 2)
	require.NotNil(t, generic[0].MaxConcurrentRequests)
	assert.Equal(t, 5, *generic[0].MaxConcurrentRequests)
	require.NotNil(t, generic[0].QueueSize, "queue_size 0 is a real value, not an absent key")
	assert.Equal(t, 0, *generic[0].QueueSize)
	require.NotNil(t, generic[0].QueueTimeout)
	assert.Equal(t, 45*time.Second, generic[0].QueueTimeout.Duration())
	assert.Nil(t, generic[1].MaxConcurrentRequests)
	assert.Nil(t, generic[1].QueueSize)
	assert.Nil(t, generic[1].QueueTimeout)
}

// TestBuildIsolationView_TriState pins the wire projection at the contracts
// boundary (GH #1142): `enabled` reports the EFFECTIVE state, the raw
// per-server override travels alongside as a tri-state, and every stdio server
// gets a block even with no override configured.
func TestBuildIsolationView_TriState(t *testing.T) {
	global := &config.DockerIsolationConfig{Enabled: true}
	stdio := func(iso *config.IsolationConfig) *config.ServerConfig {
		return &config.ServerConfig{Name: "srv", Protocol: "stdio", Command: "uvx", Isolation: iso}
	}

	t.Run("inherit reports isolated with no raw override", func(t *testing.T) {
		iso, eff := BuildIsolationView(global, stdio(&config.IsolationConfig{Image: "python:3.12"}))
		require.NotNil(t, iso)
		assert.True(t, iso.Enabled)
		assert.Nil(t, iso.EnabledOverride)
		require.NotNil(t, eff)
		assert.True(t, eff.Inherited)
		assert.Equal(t, "docker", eff.Mode)
	})

	t.Run("no isolation block still yields a view", func(t *testing.T) {
		iso, eff := BuildIsolationView(global, stdio(nil))
		require.NotNil(t, iso)
		assert.True(t, iso.Enabled)
		require.NotNil(t, eff)
		assert.True(t, eff.Inherited)
	})

	t.Run("explicit opt-out is readable and effective", func(t *testing.T) {
		iso, eff := BuildIsolationView(global, stdio(&config.IsolationConfig{Enabled: config.BoolPtr(false)}))
		require.NotNil(t, iso)
		assert.False(t, iso.Enabled)
		require.NotNil(t, iso.EnabledOverride)
		assert.False(t, *iso.EnabledOverride)
		assert.False(t, eff.Inherited)
		assert.Equal(t, config.IsolationSourceServerOptOut, eff.Source)
	})

	t.Run("override pointer does not alias the config", func(t *testing.T) {
		src := &config.IsolationConfig{Enabled: config.BoolPtr(true)}
		iso, _ := BuildIsolationView(global, stdio(src))
		require.NotNil(t, iso.EnabledOverride)
		assert.NotSame(t, src.Enabled, iso.EnabledOverride)
	})

	t.Run("http server has no isolation block", func(t *testing.T) {
		iso, eff := BuildIsolationView(global, &config.ServerConfig{
			Name: "remote", Protocol: "http", URL: "https://example.com/mcp",
		})
		assert.Nil(t, iso)
		assert.Nil(t, eff)
	})

	t.Run("nil global resolves to unisolated", func(t *testing.T) {
		iso, eff := BuildIsolationView(nil, stdio(nil))
		require.NotNil(t, iso)
		assert.False(t, iso.Enabled)
		assert.Equal(t, "none", eff.Mode)
	})
}

// TestConvertGenericServersToTyped_Health verifies the unified health object
// (including the Spec 109 status/usable/actions fields) survives the legacy
// /api/v1/servers fallback projection instead of being silently dropped.
func TestConvertGenericServersToTyped_Health(t *testing.T) {
	want := HealthStatus{
		Level:      "degraded",
		AdminState: "enabled",
		Summary:    "Token expired",
		Detail:     "re-login available",
		Action:     "login",
		Status:     "sign_in_required",
		Usable:     false,
		Actions:    []string{"login", "view_logs"},
	}

	t.Run("pointer", func(t *testing.T) {
		h := want
		servers := ConvertGenericServersToTyped([]map[string]interface{}{
			{"name": "a", "health": &h},
		})
		require.Len(t, servers, 1)
		require.NotNil(t, servers[0].Health)
		assert.Equal(t, want, *servers[0].Health)
	})

	t.Run("value", func(t *testing.T) {
		servers := ConvertGenericServersToTyped([]map[string]interface{}{
			{"name": "a", "health": want},
		})
		require.Len(t, servers, 1)
		require.NotNil(t, servers[0].Health)
		assert.Equal(t, want, *servers[0].Health)
	})

	t.Run("json-decoded map", func(t *testing.T) {
		servers := ConvertGenericServersToTyped([]map[string]interface{}{
			{"name": "a", "health": map[string]interface{}{
				"level":       "degraded",
				"admin_state": "enabled",
				"summary":     "Token expired",
				"detail":      "re-login available",
				"action":      "login",
				"status":      "sign_in_required",
				"usable":      false,
				"actions":     []interface{}{"login", "view_logs"},
			}},
		})
		require.Len(t, servers, 1)
		require.NotNil(t, servers[0].Health)
		assert.Equal(t, want, *servers[0].Health)
	})

	t.Run("absent or nil", func(t *testing.T) {
		var nilHealth *HealthStatus
		servers := ConvertGenericServersToTyped([]map[string]interface{}{
			{"name": "none"},
			{"name": "nilptr", "health": nilHealth},
		})
		require.Len(t, servers, 2)
		assert.Nil(t, servers[0].Health)
		assert.Nil(t, servers[1].Health)
	})
}

// TestConvertServerConfig_ExposeSkills: the per-server expose_skills override
// round-trips through the direct and generic-map converters; unset stays nil.
func TestConvertServerConfig_ExposeSkills(t *testing.T) {
	off := false
	cfg := &config.ServerConfig{Name: "s", Enabled: true, ExposeSkills: &off}
	server := ConvertServerConfig(cfg, nil, "ready", true, 0, false)
	require.NotNil(t, server.ExposeSkills)
	assert.False(t, *server.ExposeSkills)

	unset := ConvertServerConfig(&config.ServerConfig{Name: "u", Enabled: true}, nil, "ready", true, 0, false)
	assert.Nil(t, unset.ExposeSkills)

	typed := ConvertGenericServersToTyped([]map[string]interface{}{
		{"name": "g", "expose_skills": true},
		{"name": "n"},
	})
	require.Len(t, typed, 2)
	require.NotNil(t, typed[0].ExposeSkills)
	assert.True(t, *typed[0].ExposeSkills)
	assert.Nil(t, typed[1].ExposeSkills)
}

// TestConvertServerConfig_ExposeResources: the per-server expose_resources override
// round-trips through the direct and generic-map converters; unset stays nil.
func TestConvertServerConfig_ExposeResources(t *testing.T) {
	off := false
	cfg := &config.ServerConfig{Name: "s", Enabled: true, ExposeResources: &off}
	server := ConvertServerConfig(cfg, nil, "ready", true, 0, false)
	require.NotNil(t, server.ExposeResources)
	assert.False(t, *server.ExposeResources)

	unset := ConvertServerConfig(&config.ServerConfig{Name: "u", Enabled: true}, nil, "ready", true, 0, false)
	assert.Nil(t, unset.ExposeResources)

	typed := ConvertGenericServersToTyped([]map[string]interface{}{
		{"name": "g", "expose_resources": true},
		{"name": "n"},
	})
	require.Len(t, typed, 2)
	require.NotNil(t, typed[0].ExposeResources)
	assert.True(t, *typed[0].ExposeResources)
	assert.Nil(t, typed[1].ExposeResources)
}
