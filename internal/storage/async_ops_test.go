package storage

import (
	"os"
	"reflect"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// TestSaveServerSyncPreservesAllFields verifies that saveServerSync copies all ServerConfig fields.
// This test guards against regression where new fields are added to ServerConfig but not copied.
// Related issues: #239, #240
func TestSaveServerSyncPreservesAllFields(t *testing.T) {
	// Create a temp database using the Manager pattern
	tmpDir, err := os.MkdirTemp("", "async_ops_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	logger := zaptest.NewLogger(t).Sugar()
	manager, err := NewManager(tmpDir, logger)
	if err != nil {
		t.Fatalf("Failed to create storage manager: %v", err)
	}
	defer manager.Close()

	// Access the BoltDB directly for async manager testing
	am := NewAsyncManager(manager.db, logger)
	am.Start()
	defer am.Stop()

	// Create a ServerConfig with ALL fields populated
	created := time.Now().Add(-24 * time.Hour)
	serverConfig := &config.ServerConfig{
		Name:        "test-server",
		URL:         "https://example.com/mcp",
		Protocol:    "http",
		Command:     "npx",
		Args:        []string{"--verbose", "--config", "/path/to/config"},
		WorkingDir:  "/tmp/workdir",
		Env:         map[string]string{"API_KEY": "secret", "DEBUG": "true"},
		Headers:     map[string]string{"Authorization": "Bearer token", "X-Custom": "value"},
		Enabled:     true,
		Quarantined: false,
		Created:     created,
		Updated:     time.Now(),
		Isolation: &config.IsolationConfig{
			Enabled:     config.BoolPtr(true),
			Mode:        func() *config.IsolationMode { m := config.IsolationModeSandbox; return &m }(),
			Image:       "python:3.11",
			NetworkMode: "bridge",
			ExtraArgs:   []string{"-v", "/host:/container"},
			WorkingDir:  "/app",
			LogDriver:   "json-file",
			LogMaxSize:  "100m",
			LogMaxFiles: "3",
		},
		OAuth: &config.OAuthConfig{
			ClientID:     "test-client-id",
			ClientSecret: "test-client-secret",
			RedirectURI:  "http://localhost:8080/callback",
			Scopes:       []string{"read", "write"},
			PKCEEnabled:  true,
			ExtraParams:  map[string]string{"audience": "api.example.com"},
		},
	}

	// Save the server
	err = am.saveServerSync(serverConfig)
	if err != nil {
		t.Fatalf("Failed to save server: %v", err)
	}

	// Retrieve the server from storage
	record, err := manager.db.GetUpstream(serverConfig.Name)
	if err != nil {
		t.Fatalf("Failed to retrieve server: %v", err)
	}

	// Verify all fields are preserved
	if record.Name != serverConfig.Name {
		t.Errorf("Name mismatch: got %s, want %s", record.Name, serverConfig.Name)
	}
	if record.URL != serverConfig.URL {
		t.Errorf("URL mismatch: got %s, want %s", record.URL, serverConfig.URL)
	}
	if record.Protocol != serverConfig.Protocol {
		t.Errorf("Protocol mismatch: got %s, want %s", record.Protocol, serverConfig.Protocol)
	}
	if record.Command != serverConfig.Command {
		t.Errorf("Command mismatch: got %s, want %s", record.Command, serverConfig.Command)
	}
	if !reflect.DeepEqual(record.Args, serverConfig.Args) {
		t.Errorf("Args mismatch: got %v, want %v", record.Args, serverConfig.Args)
	}
	if record.WorkingDir != serverConfig.WorkingDir {
		t.Errorf("WorkingDir mismatch: got %s, want %s", record.WorkingDir, serverConfig.WorkingDir)
	}
	if !reflect.DeepEqual(record.Env, serverConfig.Env) {
		t.Errorf("Env mismatch: got %v, want %v", record.Env, serverConfig.Env)
	}
	if !reflect.DeepEqual(record.Headers, serverConfig.Headers) {
		t.Errorf("Headers mismatch: got %v, want %v", record.Headers, serverConfig.Headers)
	}
	if record.Enabled != serverConfig.Enabled {
		t.Errorf("Enabled mismatch: got %v, want %v", record.Enabled, serverConfig.Enabled)
	}
	if record.Quarantined != serverConfig.Quarantined {
		t.Errorf("Quarantined mismatch: got %v, want %v", record.Quarantined, serverConfig.Quarantined)
	}

	// Verify Isolation config is preserved (critical - issue #239, #240)
	if record.Isolation == nil {
		t.Fatal("Isolation config is nil - data loss detected!")
	}
	// GH #1142: assert the tri-state POINTER, not a flattened bool — a nil
	// (inherit) override that came back as an explicit false would otherwise
	// pass unnoticed.
	if !reflect.DeepEqual(record.Isolation.Enabled, serverConfig.Isolation.Enabled) {
		t.Errorf("Isolation.Enabled mismatch: got %v, want %v", record.Isolation.Enabled, serverConfig.Isolation.Enabled)
	}
	// MCP-34.2: per-server isolation.mode must survive the BBolt round-trip.
	if !reflect.DeepEqual(record.Isolation.Mode, serverConfig.Isolation.Mode) {
		t.Errorf("Isolation.Mode mismatch: got %v, want %v", record.Isolation.Mode, serverConfig.Isolation.Mode)
	}
	if record.Isolation.Image != serverConfig.Isolation.Image {
		t.Errorf("Isolation.Image mismatch: got %s, want %s", record.Isolation.Image, serverConfig.Isolation.Image)
	}
	if record.Isolation.NetworkMode != serverConfig.Isolation.NetworkMode {
		t.Errorf("Isolation.NetworkMode mismatch: got %s, want %s", record.Isolation.NetworkMode, serverConfig.Isolation.NetworkMode)
	}
	if !reflect.DeepEqual(record.Isolation.ExtraArgs, serverConfig.Isolation.ExtraArgs) {
		t.Errorf("Isolation.ExtraArgs mismatch: got %v, want %v", record.Isolation.ExtraArgs, serverConfig.Isolation.ExtraArgs)
	}
	if record.Isolation.WorkingDir != serverConfig.Isolation.WorkingDir {
		t.Errorf("Isolation.WorkingDir mismatch: got %s, want %s", record.Isolation.WorkingDir, serverConfig.Isolation.WorkingDir)
	}
	if record.Isolation.LogDriver != serverConfig.Isolation.LogDriver {
		t.Errorf("Isolation.LogDriver mismatch: got %s, want %s", record.Isolation.LogDriver, serverConfig.Isolation.LogDriver)
	}
	if record.Isolation.LogMaxSize != serverConfig.Isolation.LogMaxSize {
		t.Errorf("Isolation.LogMaxSize mismatch: got %s, want %s", record.Isolation.LogMaxSize, serverConfig.Isolation.LogMaxSize)
	}
	if record.Isolation.LogMaxFiles != serverConfig.Isolation.LogMaxFiles {
		t.Errorf("Isolation.LogMaxFiles mismatch: got %s, want %s", record.Isolation.LogMaxFiles, serverConfig.Isolation.LogMaxFiles)
	}

	// Verify OAuth config is preserved
	if record.OAuth == nil {
		t.Fatal("OAuth config is nil - data loss detected!")
	}
	if record.OAuth.ClientID != serverConfig.OAuth.ClientID {
		t.Errorf("OAuth.ClientID mismatch: got %s, want %s", record.OAuth.ClientID, serverConfig.OAuth.ClientID)
	}
	if record.OAuth.ClientSecret != serverConfig.OAuth.ClientSecret {
		t.Errorf("OAuth.ClientSecret mismatch: got %s, want %s", record.OAuth.ClientSecret, serverConfig.OAuth.ClientSecret)
	}
	if record.OAuth.RedirectURI != serverConfig.OAuth.RedirectURI {
		t.Errorf("OAuth.RedirectURI mismatch: got %s, want %s", record.OAuth.RedirectURI, serverConfig.OAuth.RedirectURI)
	}
	if !reflect.DeepEqual(record.OAuth.Scopes, serverConfig.OAuth.Scopes) {
		t.Errorf("OAuth.Scopes mismatch: got %v, want %v", record.OAuth.Scopes, serverConfig.OAuth.Scopes)
	}
	if record.OAuth.PKCEEnabled != serverConfig.OAuth.PKCEEnabled {
		t.Errorf("OAuth.PKCEEnabled mismatch: got %v, want %v", record.OAuth.PKCEEnabled, serverConfig.OAuth.PKCEEnabled)
	}
	if !reflect.DeepEqual(record.OAuth.ExtraParams, serverConfig.OAuth.ExtraParams) {
		t.Errorf("OAuth.ExtraParams mismatch: got %v, want %v", record.OAuth.ExtraParams, serverConfig.OAuth.ExtraParams)
	}

	t.Log("All ServerConfig fields are correctly preserved in saveServerSync")
}

// TestAutoApproveToolChangesRoundTrip verifies the per-server
// auto_approve_tool_changes flag (MCP-2940) survives a Save → Get / List
// cycle through BBolt. This is the persistence half of the feature: without
// it, SaveConfiguration (which rebuilds the JSON config from these records)
// would wipe a REST/UI-set toggle on the next mutation. Tri-state *bool — an
// unset flag must stay nil, an explicit false must round-trip as false.
func TestAutoApproveToolChangesRoundTrip(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "async_ops_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	logger := zaptest.NewLogger(t).Sugar()
	manager, err := NewManager(tmpDir, logger)
	if err != nil {
		t.Fatalf("Failed to create storage manager: %v", err)
	}
	defer manager.Close()

	boolPtr := func(b bool) *bool { return &b }
	cases := []struct {
		name string
		flag *bool
	}{
		{"auto-on", boolPtr(true)},
		{"auto-off", boolPtr(false)},
		{"unset", nil},
	}

	for _, tc := range cases {
		sc := &config.ServerConfig{
			Name:                   tc.name,
			URL:                    "https://example.com/mcp",
			Protocol:               "http",
			Enabled:                true,
			Created:                time.Now(),
			AutoApproveToolChanges: tc.flag,
		}
		if err := manager.SaveUpstreamServer(sc); err != nil {
			t.Fatalf("[%s] SaveUpstreamServer: %v", tc.name, err)
		}
	}

	for _, tc := range cases {
		got, err := manager.GetUpstreamServer(tc.name)
		if err != nil {
			t.Fatalf("[%s] GetUpstreamServer: %v", tc.name, err)
		}
		if !reflect.DeepEqual(got.AutoApproveToolChanges, tc.flag) {
			t.Errorf("[%s] Get: AutoApproveToolChanges = %v, want %v",
				tc.name, derefBool(got.AutoApproveToolChanges), derefBool(tc.flag))
		}
	}

	listed, err := manager.ListUpstreamServers()
	if err != nil {
		t.Fatalf("ListUpstreamServers: %v", err)
	}
	byName := map[string]*config.ServerConfig{}
	for _, s := range listed {
		byName[s.Name] = s
	}
	for _, tc := range cases {
		s, ok := byName[tc.name]
		if !ok {
			t.Fatalf("[%s] missing from ListUpstreamServers", tc.name)
		}
		if !reflect.DeepEqual(s.AutoApproveToolChanges, tc.flag) {
			t.Errorf("[%s] List: AutoApproveToolChanges = %v, want %v",
				tc.name, derefBool(s.AutoApproveToolChanges), derefBool(tc.flag))
		}
	}
}

func derefBool(b *bool) interface{} {
	if b == nil {
		return nil
	}
	return *b
}

// TestSaveServerSyncPreservesNilFields verifies that nil nested configs remain nil after save.
func TestSaveServerSyncPreservesNilFields(t *testing.T) {
	// Create a temp database using the Manager pattern
	tmpDir, err := os.MkdirTemp("", "async_ops_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	logger := zaptest.NewLogger(t).Sugar()
	manager, err := NewManager(tmpDir, logger)
	if err != nil {
		t.Fatalf("Failed to create storage manager: %v", err)
	}
	defer manager.Close()

	// Access the BoltDB directly for async manager testing
	am := NewAsyncManager(manager.db, logger)
	am.Start()
	defer am.Stop()

	// Create a minimal ServerConfig with nil nested configs
	serverConfig := &config.ServerConfig{
		Name:      "minimal-server",
		URL:       "https://example.com/mcp",
		Protocol:  "http",
		Enabled:   true,
		Created:   time.Now(),
		Isolation: nil, // Explicitly nil
		OAuth:     nil, // Explicitly nil
	}

	// Save the server
	err = am.saveServerSync(serverConfig)
	if err != nil {
		t.Fatalf("Failed to save server: %v", err)
	}

	// Retrieve the server from storage
	record, err := manager.db.GetUpstream(serverConfig.Name)
	if err != nil {
		t.Fatalf("Failed to retrieve server: %v", err)
	}

	// Verify nil fields remain nil (not empty structs)
	if record.Isolation != nil {
		t.Errorf("Isolation should be nil, got %+v", record.Isolation)
	}
	if record.OAuth != nil {
		t.Errorf("OAuth should be nil, got %+v", record.OAuth)
	}

	t.Log("Nil nested configs are correctly preserved")
}

// TestSaveServerSyncFieldCoverage uses reflection to verify all ServerConfig fields
// are handled in the conversion to UpstreamRecord.
func TestSaveServerSyncFieldCoverage(t *testing.T) {
	// List of ServerConfig fields that ARE expected to be copied
	expectedFields := map[string]bool{
		"Name":           true,
		"URL":            true,
		"Protocol":       true,
		"Command":        true,
		"Args":           true,
		"WorkingDir":     true,
		"Env":            true,
		"Headers":        true,
		"OAuth":          true,
		"Enabled":        true,
		"Quarantined":    true,
		"Created":        true,
		"Updated":        true, // Updated is set by saveServerSync, not copied
		"Isolation":      true,
		"Shared":         true, // Server-edition-only: persisted in JSON config, not in BBolt
		"SkipQuarantine": true, // Spec 032: runtime-only field, not persisted to BBolt
		// MCP-2930/MCP-2940: successor to SkipQuarantine; persisted to BBolt
		// because SaveConfiguration rebuilds the JSON config's server list from
		// these records — without it the REST/UI toggle would be wiped on save.
		"AutoApproveToolChanges": true,
		// Spec 086: per-server trust tier (auto|scan|manual); persisted to BBolt
		// (like AutoApproveToolChanges) so a REST/UI/MCP-set trust_mode survives
		// a SaveConfiguration rebuild of the JSON server list.
		"TrustMode":             true,
		"ToolArgumentErrorMode": true,
		"ReconnectOnUse":        true, // Spec 354: persisted to BBolt for on-demand reconnection
		"LauncherWaitTimeout":   true, // Spec 046: persisted to BBolt so REST-API-added launcher servers survive restarts
		"EnabledTools":          true, // feat/config-tool-allowlist: persisted to BBolt
		"DisabledTools":         true, // feat/config-tool-allowlist: persisted to BBolt
		// MCP-866: persisted to BBolt so a server's registry origin/provenance
		// (and the custom-origin skip_quarantine guard) survive a restart.
		"SourceRegistryID":         true,
		"SourceRegistryProvenance": true,
		// Spec 074: server-edition per-upstream broker config; lives in the JSON
		// config (like Shared), not persisted to the BBolt UpstreamRecord.
		"AuthBroker": true,
		// Spec 074: per-server discovery/health-check overrides; round-tripped
		// through UpstreamRecord so REST/UI-set overrides survive a restart.
		"HealthCheckInterval":   true,
		"ToolDiscoveryInterval": true,
		// MCP-3322: per-server init_timeout override; round-tripped through
		// UpstreamRecord so REST/UI/CLI-set deadlines survive a restart.
		"InitTimeout": true,
		// Spec 084: per-server toon_output override; round-tripped through
		// UpstreamRecord so a REST/UI-set override survives a restart and a
		// SaveConfiguration rebuild of the JSON server list.
		"ToonOutput": true,
		// Spec 093: per-server concurrency-limit overrides; round-tripped
		// through UpstreamRecord so a REST/UI-set limit survives a restart and a
		// SaveConfiguration rebuild of the JSON server list.
		"MaxConcurrentRequests": true,
		"QueueSize":             true,
		"QueueTimeout":          true,
		// Issue #937: unexported parse-time bit recording whether the JSON
		// document carried a "quarantined" key. It describes the DOCUMENT that
		// was parsed, not the server, so it is deliberately NOT persisted — a
		// record read back from BBolt is not a config file and must not claim
		// the operator stated anything.
		"quarantineExplicitlySet": true,
		// Unexported write-only flag on a partial update (`"oauth": null` on
		// PATCH): applyServerUpdates reads it to delete the oauth block. It
		// describes the update, not the server, so it is deliberately NOT
		// persisted; the stored result is simply OAuth == nil.
		"oauthRemoved": true,
		// idleSleepRemoved marks a partial update that CLEARS the per-server
		// idle-sleep override (an explicit null on REST PATCH, Spec 144 FR-037).
		// A nil IdleSleepTimeout alone means "leave unchanged", so the clear
		// needs its own bit, exactly like oauthRemoved. Never decoded or persisted.
		"idleSleepRemoved":     true,
		"ExposePrompts":        true, // persisted to BBolt so the per-server override survives restarts
		"ExposeResources":      true, // Spec 139: persisted to BBolt so excluding a server from resources survives restarts
		"ExposeSkills":         true, // Spec 125: persisted to BBolt so excluding a server from skills survives restarts
		"UpstreamInstructions": true, // Spec 146: persisted so "off" survives restarts
		"ClientFeatures":       true, // #1964: persisted to BBolt so a server's granted client features survive restarts
		"ForwardHeaders":       true, // Spec 112: persisted to BBolt so the header-forwarding allowlist survives restarts and SaveConfiguration rebuilds
		"DependsOn":            true, // persisted to BBolt so a server keeps waiting for its services after restarts and SaveConfiguration rebuilds
		// The idle-sleep timeout round-trips through BBolt so a
		// SaveConfiguration rebuild cannot drop it. JSON tags in both
		// config.ServerConfig and UpstreamRecord: idle_sleep_timeout.
		"IdleSleepTimeout": true,
	}

	// Get all fields from ServerConfig
	serverConfigType := reflect.TypeOf(config.ServerConfig{})
	for i := 0; i < serverConfigType.NumField(); i++ {
		field := serverConfigType.Field(i)
		if !expectedFields[field.Name] {
			t.Errorf("ServerConfig field %q is not handled in saveServerSync. "+
				"Add it to expectedFields if intentionally excluded, or add it to the UpstreamRecord conversion.",
				field.Name)
		}
	}

	// Get all fields from UpstreamRecord
	upstreamRecordType := reflect.TypeOf(UpstreamRecord{})
	upstreamFields := make(map[string]bool)
	for i := 0; i < upstreamRecordType.NumField(); i++ {
		field := upstreamRecordType.Field(i)
		upstreamFields[field.Name] = true
	}

	// Verify expected fields exist in UpstreamRecord (except ID which is derived from Name)
	for fieldName := range expectedFields {
		if fieldName == "Name" {
			// Name maps to both ID and Name in UpstreamRecord
			continue
		}
		if fieldName == "Shared" {
			// Server-edition-only field, persisted in JSON config not BBolt
			continue
		}
		if fieldName == "SkipQuarantine" {
			// Spec 032: runtime-only field, not persisted to BBolt
			continue
		}
		if fieldName == "AuthBroker" {
			// Spec 074: server-edition JSON-config field, not persisted to BBolt
			continue
		}
		if fieldName == "quarantineExplicitlySet" {
			// Issue #937: parse-time-only bit, never persisted (see above)
			continue
		}
		if fieldName == "oauthRemoved" {
			// Write-only update flag, never persisted (see above)
			continue
		}
		if fieldName == "idleSleepRemoved" {
			// Write-only update flag for clearing idle sleep timeout, never persisted (see above)
			continue
		}
		if !upstreamFields[fieldName] {
			t.Errorf("Expected field %q in UpstreamRecord but not found", fieldName)
		}
	}

	t.Logf("ServerConfig has %d fields, all mapped to UpstreamRecord", serverConfigType.NumField())
}

// TestManagerStopAsyncDrainsThenCloseIsIdempotent guards the split shutdown
// sequence behind Spec 080 FR-010: StopAsync must stop the async manager AND
// drain queued operations to the DB (so a caller can perform a final write —
// the telemetry shutdown marker — strictly after all async DB work), and the
// subsequent Close must not re-run the drain, double-cancel, or panic. A
// StopAsync after Close must also be a harmless no-op.
func TestManagerStopAsyncDrainsThenCloseIsIdempotent(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Seed a record, then queue an async write against it.
	if err := manager.SaveUpstreamServer(&config.ServerConfig{
		Name:     "drain-test",
		Protocol: "stdio",
		Command:  "true",
		Enabled:  false,
	}); err != nil {
		t.Fatalf("SaveUpstreamServer: %v", err)
	}
	manager.asyncMgr.EnableServerAsync("drain-test", true)

	// StopAsync must flush the queued write before returning.
	manager.StopAsync()
	got, err := manager.GetUpstreamServer("drain-test")
	if err != nil {
		t.Fatalf("GetUpstreamServer after StopAsync: %v", err)
	}
	if !got.Enabled {
		t.Fatal("queued async write not drained by StopAsync")
	}

	// The DB is still open between StopAsync and Close — this is the window
	// where the shutdown marker is resolved.
	if manager.GetDB() == nil {
		t.Fatal("DB must remain open after StopAsync")
	}

	// Double StopAsync, then Close (whose internal async stop must no-op).
	manager.StopAsync()
	if err := manager.Close(); err != nil {
		t.Fatalf("Close after StopAsync: %v", err)
	}

	// StopAsync and Close after Close must not panic.
	manager.StopAsync()
	if err := manager.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// Spec 112: forward_headers must survive every persistence path — save/get,
// list and the quarantined-servers listing — because SaveConfiguration rebuilds
// the JSON server list from these records.
func TestForwardHeadersRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewManager(tmpDir, zaptest.NewLogger(t).Sugar())
	if err != nil {
		t.Fatalf("Failed to create storage manager: %v", err)
	}
	defer manager.Close()

	want := []string{"X-User-Id", "X-Tenant-Id"}
	for _, sc := range []*config.ServerConfig{
		{Name: "fwd", URL: "https://example.com/mcp", Protocol: "streamable-http", Enabled: true, Created: time.Now(), ForwardHeaders: want},
		{Name: "fwd-q", URL: "https://example.com/mcp", Protocol: "streamable-http", Enabled: true, Quarantined: true, Created: time.Now(), ForwardHeaders: want},
		{Name: "none", URL: "https://example.com/mcp", Protocol: "streamable-http", Enabled: true, Created: time.Now()},
	} {
		if err := manager.SaveUpstreamServer(sc); err != nil {
			t.Fatalf("SaveUpstreamServer(%s): %v", sc.Name, err)
		}
	}

	got, err := manager.GetUpstreamServer("fwd")
	if err != nil || !reflect.DeepEqual(got.ForwardHeaders, want) {
		t.Fatalf("Get: ForwardHeaders = %v (err %v), want %v", got.ForwardHeaders, err, want)
	}
	none, err := manager.GetUpstreamServer("none")
	if err != nil || len(none.ForwardHeaders) != 0 {
		t.Fatalf("Get none: ForwardHeaders = %v (err %v), want empty", none.ForwardHeaders, err)
	}

	listed, err := manager.ListUpstreamServers()
	if err != nil {
		t.Fatalf("ListUpstreamServers: %v", err)
	}
	for _, s := range listed {
		if s.Name == "fwd" && !reflect.DeepEqual(s.ForwardHeaders, want) {
			t.Errorf("List: ForwardHeaders = %v, want %v", s.ForwardHeaders, want)
		}
	}

	quarantined, err := manager.ListQuarantinedUpstreamServers()
	if err != nil {
		t.Fatalf("ListQuarantinedUpstreamServers: %v", err)
	}
	found := false
	for _, s := range quarantined {
		if s.Name == "fwd-q" {
			found = true
			if !reflect.DeepEqual(s.ForwardHeaders, want) {
				t.Errorf("Quarantined list: ForwardHeaders = %v, want %v", s.ForwardHeaders, want)
			}
		}
	}
	if !found {
		t.Error("quarantined server not listed")
	}
}

// TestDependsOnRoundTrip: depends_on survives the BBolt record, because
// SaveConfiguration rebuilds the JSON server list from these records.
func TestDependsOnRoundTrip(t *testing.T) {
	manager, err := NewManager(t.TempDir(), zaptest.NewLogger(t).Sugar())
	if err != nil {
		t.Fatalf("Failed to create storage manager: %v", err)
	}
	defer manager.Close()

	want := []string{"searxng", "browser"}
	for _, sc := range []*config.ServerConfig{
		{Name: "dep", Command: "x", Protocol: "stdio", Enabled: true, Created: time.Now(), DependsOn: want},
		{Name: "dep-q", Command: "x", Protocol: "stdio", Enabled: true, Quarantined: true, Created: time.Now(), DependsOn: want},
	} {
		if err := manager.SaveUpstreamServer(sc); err != nil {
			t.Fatalf("SaveUpstreamServer(%s): %v", sc.Name, err)
		}
	}
	got, err := manager.GetUpstreamServer("dep")
	if err != nil || !reflect.DeepEqual(got.DependsOn, want) {
		t.Fatalf("Get: DependsOn = %v (err %v), want %v", got.DependsOn, err, want)
	}
	listed, err := manager.ListUpstreamServers()
	if err != nil {
		t.Fatal(err)
	}
	quarantined, err := manager.ListQuarantinedUpstreamServers()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append(listed, quarantined...) {
		if !reflect.DeepEqual(s.DependsOn, want) {
			t.Errorf("%s: DependsOn = %v, want %v", s.Name, s.DependsOn, want)
		}
	}
}

// saveServerSync is a second writer of the upstream record and must honour the
// same invariant as Manager.SaveUpstreamServer: it never lowers a recorded
// quarantine without an explicit decision.
func TestSaveServerSync_DoesNotLowerRecordedQuarantine(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	if err != nil {
		t.Fatalf("Failed to create storage manager: %v", err)
	}
	defer manager.Close()

	am := NewAsyncManager(manager.db, logger)
	am.Start()
	defer am.Stop()

	sc := &config.ServerConfig{Name: "s", Command: "true", Protocol: "stdio", Enabled: true, Quarantined: true, Created: time.Now()}
	if err := am.saveServerSync(sc); err != nil {
		t.Fatalf("save: %v", err)
	}

	lower := &config.ServerConfig{Name: "s", Command: "true", Protocol: "stdio", Enabled: true, Created: time.Now()}
	if err := am.saveServerSync(lower); err != nil {
		t.Fatalf("save: %v", err)
	}
	rec, err := manager.db.GetUpstream("s")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !rec.Quarantined {
		t.Fatal("saveServerSync lowered a recorded quarantine without an explicit decision")
	}

	explicit := &config.ServerConfig{Name: "s", Command: "true", Protocol: "stdio", Enabled: true, Created: time.Now()}
	explicit.MarkQuarantineExplicitlySet(true)
	if err := am.saveServerSync(explicit); err != nil {
		t.Fatalf("save: %v", err)
	}
	rec, err = manager.db.GetUpstream("s")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if rec.Quarantined {
		t.Fatal("an explicit decision must lower the quarantine")
	}
}
