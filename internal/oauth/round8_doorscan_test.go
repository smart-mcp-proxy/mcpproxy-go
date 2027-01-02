package oauth

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue #1148, round 8 — the structural check the previous seven rounds needed.
//
// Every round of this review found the same shape: a rule applied at one door
// and not at its sibling. Rounds 5, 6, 7 and 8 each fixed the doors that were
// reported and left the next one open, because nothing enumerated the doors. A
// DOOR is any function that puts a server-derived string onto a wire a client
// can read — an MCP tool response, a REST handler, an SSE payload, CLI JSON,
// diagnostics, status/stats, the tray adapter, the server edition.
//
// The scan below finds them from the SOURCE rather than from memory: every
// function in the door packages that puts a secret-bearing leaf of a server
// config / contract (or a raw config struct) into a response map, a
// contracts.* literal, or a publish sink. Each one must appear in
// serverPayloadDoors with the rule it uses — or with the reason it needs none.
//
// A new door therefore cannot be added silently: the scan finds it, the
// inventory does not have it, and this test goes red in the same edit. A door
// that is deleted or renamed fails too, so the inventory cannot rot.

// rawServerLeafDoors is the exemption table for the RAW-LEAF scan: every
// function that still puts an unredacted server leaf into a payload shape, and
// the reason that is correct there. A function NOT in this table that the scan
// finds fails the test — that is the check that would have caught rounds 5, 6,
// 7 and 8 in one go.
//
// Nothing here may be a client-facing wire carrying an unredacted credential.
// Each row is either an INTERNAL projection whose only route to a client runs
// through a named shared-rule door, a value that is not operator-supplied, or a
// payload redacted at the return statement of the same function.
var rawServerLeafDoors = map[string]string{
	// --- internal projections; redacted at the serialization boundary ---
	"internal/runtime/runtime.go:(m).GetAllServers": "the generic server map every REST/SSE consumer reads. " +
		"Masked by oauth.RedactServerSecretFields at httpapi.redactServerSecrets (GET /api/v1/servers and its " +
		"single-server children) and at runtime's /events servers.changed publisher; the MCP door builds its own " +
		"payload from redactedServerView instead. Redacting here as well would double-mask and break the " +
		"reveal_secret_headers opt-out, which is resolved at those boundaries.",
	"internal/runtime/review.go:(m).GetServerReview": "the review server summary is copied into contracts.Server, " +
		"then oauth.RedactServerSecretFields is applied before any field is projected into the response; this door " +
		"always redacts even when reveal_secret_headers is enabled.",
	"internal/runtime/runtime.go:(m).getAllServersLegacy":         "storage fallback of GetAllServers; same boundary, same consumers.",
	"internal/server/server.go:(m).GetAllServers":                 "the tray/legacy projection behind the same httpapi + SSE boundary.",
	"internal/server/server.go:(m).getAllServersLegacy":           "storage fallback of the above; same boundary.",
	"internal/runtime/isolation_projection.go:buildIsolationMaps": "builds the isolation sub-map of GetAllServers; masked by the shared walk in RedactServerSecretFields and by isolationValues on the MCP door.",
	"internal/management/service.go:(m).ListServers": "builds contracts.Server from the runtime projection. Redacted by " +
		"httpapi.redactServerSecrets (personal edition) and by listAdminServers (server edition); both call " +
		"oauth.RedactServerSecretFields.",

	"internal/runtime/config_watcher.go:(m).reloadFromDiskIfChanged": "not a door: the pending-aware config is " +
		"marshalled only to compare it byte-for-byte with the config file on disk (config.FileHoldsConfig); " +
		"the bytes never leave the process (#2186).",
	"internal/runtime/configsvc/service.go:(m).prepareLocked": "Spec 116 two-phase publish: builds the next " +
		"configsvc.Snapshot (the live config itself, not a response). It reaches clients only through the same " +
		"redacting doors as every published snapshot; this is the in-process store, like the updateLocked it replaced.",

	// --- redacted at the return of the same function ---
	"internal/server/server.go:upstreamStatsFromSnapshot": "the per-server entries are built raw and the whole map is " +
		"handed to oauth.RedactUpstreamStats at the single return, reveal-gated. Issue #1148 round 8: this is the " +
		"upstream_stats implementation that actually runs (the StateView path); round 4 masked only the " +
		"upstream.Manager fallback. Issue #1166 extracted this body out of (m).GetUpstreamStats so the entry " +
		"shape is reachable from a test without standing up a Supervisor; the redaction moved with it, and " +
		"GetUpstreamStats now pins reveal=false before delegating here (issue #1167).",

	// --- already-redacted input; the function holds no config ---
	"cmd/mcpproxy-tray/internal/api/adapter.go:(m).GetAllServers": "re-shapes the payload the tray fetched from " +
		"GET /api/v1/servers, which the core redacted before it left the process. The tray has no config and no " +
		"second source for these fields.",
	"cmd/mcpproxy-tray/internal/api/adapter.go:(m).GetQuarantinedServers": "same already-redacted REST payload.",
	"internal/httpapi/activity.go:storageToContractActivity": "activity rows are scrubbed at WRITE " +
		"(server.scrubUpstreamTextForAudit / the audit-policy walk) and masked again on read by " +
		"Server.maskActivityPayloads before this projection is served.",
	"internal/httpapi/activity.go:storageToContractActivityForExport": "same rows, same two passes; the export route adds bodies, not new raw config leaves.",

	"cmd/mcpproxy/tools_approval.go:runToolsApproval": "the flagged value is a list of tool NAMES, kept per server " +
		"for the \"still disabled\" note on stderr; it is not part of the -o json|yaml result. stillDisabledTools reads " +
		"them from GET /api/v1/servers/{id}/tools and returns only the name field, for names the operator typed or " +
		"that wait for review. The CLI reads no url, env, header, argument or error text of a server here.",

	// --- a write request, not a read door ---
	"cmd/mcpproxy/upstream_cmd.go:buildUpstreamPatchBody": "`upstream patch` request body (#2008): the command " +
		"and arguments are what the operator just typed on this command line, on their way INTO PATCH " +
		"/api/v1/servers/{id}. Nothing is read from a stored config, and the printed summary carries counts only.",

	// --- not operator-supplied ---
	"cmd/mcpproxy/upstream_cmd.go:runUpstreamListFromConfig": "health.detail here is prose generated by " +
		"health.CalculateHealth from a fixed disconnected input; no upstream text and no config string reaches it.",
	"cmd/mcpproxy/registry_cmd.go:newRegistrySearchCmd":     "registry SEARCH results are catalogue entries fetched from a remote registry, not operator configuration.",
	"internal/runtime/runtime.go:(m).SearchRegistryServers": "same remote catalogue entries; the urls are the catalogue's.",
	"internal/server/access_explain.go:(m).explainWith": "GET /api/v1/access/explain — every step Detail is a fixed " +
		"string chosen by the evaluator (\"a deny rule matches\", \"the server is quarantined\", a tier or approval " +
		"class name); no configured URL, header, env value or upstream text reaches it.",
	"internal/runtime/attention.go:computeServerItems": "Detail here is AttentionServer.Detail, built exclusively " +
		"by attention_subscriber.go's attentionServerDetail from transport + URL HOST ONLY (e.g. " +
		"\"OAuth · api.githubcopilot.com\", data-model.md §4) — never a path, query, header or credential. " +
		"It is prose derived from an already-public field, not the operator's raw config.",
	"internal/runtime/remote_oauth_report.go:(m).Report": "the Spec 145 doctor section (administrator-only: " +
		"GET /api/v1/oauth/remote/status, doctor, `mcpproxy oauth remote status`) shows the configured public " +
		"origin through config.RemoteOAuthConfig.NormalizedPublicOrigin, which returns \"\" unless the value is " +
		"exactly https://host[:port] — userinfo, path, query and fragment are refused — so no credential can ride in it.",
	"internal/httpapi/server.go:(m).handleGetStatus": "the telemetry field is telemetry.EffectiveState: a bool, " +
		"a fixed source enum (env|config|default) and an env-var-name reason enum. It reads one boolean from the " +
		"running config and the process environment's presence flags; no operator-supplied string, URL, header or " +
		"credential reaches it.",
}

// openDoors is the third state a door can be in, and the only honest one for a
// leak that is real, known and being fixed somewhere else: NOT exempted (an
// exemption reads as "a decision was made, and the answer is no rule"), NOT
// routed, but recorded, with the issue that owns it.
//
// Every row here is a live defect. The scan still finds them, so when the fix
// lands the row goes stale and the test says so — the same rule that keeps
// rawServerLeafDoors from rotting. Nothing may be added here to silence a
// finding; a row without an issue number fails.
var openDoors = map[string]string{
	"internal/serveredition/api/user_handlers.go:(m).listServers": "#1161 — the server edition's per-user " +
		"server API hands the raw *config.ServerConfig to writeJSON through the ServerResponse wrapper, " +
		"publishing env/headers/url/oauth to the authenticated user. Fixed separately.",
	"internal/serveredition/api/user_handlers.go:(m).getServer":    "#1161 — same wrapper, single-server route.",
	"internal/serveredition/api/user_handlers.go:(m).createServer": "#1161 — same wrapper, create echo.",
	"internal/serveredition/api/user_handlers.go:(m).updateServer": "#1161 — same wrapper, update echo.",
	"internal/serveredition/api/user_handlers.go:(m).enableServer": "#1161 — same wrapper, enable/disable echo. " +
		"Found by the round-9 widening, and NOT among the four handlers the issue names: the shape is " +
		"identical and it needs the same fix.",
}

// routedDoors is the other half of the inventory: the doors that DO put a
// server-derived string on a client-facing wire and route it through the shared
// rules. The raw-leaf scan cannot see them — that is the point — so they are
// pinned here instead: the function must still exist, and its body must still
// call one of the shared rules. Deleting the redaction call from any of them
// fails this test even when the leak it would create is invisible to the scan.
var routedDoors = map[string]string{
	// MCP tool responses
	"internal/server/mcp.go:(m).handleListUpstreams": "upstream_servers list — headers/env/url/args/command from " +
		"redactedServerView, isolation + global docker_isolation from the shared walk, last_error via scrubUpstreamText",
	"internal/server/mcp.go:(m).handleAddServerFromRegistry": "add_from_registry echo — command/url from redactedServerView, args via liveRedaction.Argv",
	"internal/server/mcp.go:(m).handleListRegistries":        "list_registries — registry source url via liveRedaction.URLValue",
	"internal/server/mcp.go:(m).createToolErrorResponse":     "MCP error payload — server_url via liveRedaction.URLValue; error/response_body via scrubUpstreamText; structured error_data via redactValueWith/normalizeForRedaction with liveRedaction",
	"internal/server/mcp.go:(m).handleListQuarantinedUpstreams": "quarantine_security list_quarantined — the " +
		"ORIGINAL #1148 door. Whole server blocks via redactedServerViews (the shared walk).",
	"internal/server/mcp.go:(m).handleInspectQuarantinedTools": "quarantine_security inspect — the analysis " +
		"echoes the upstream's own text; scrubbed with scrubUpstreamText.",
	"internal/server/mcp.go:(m).handleQuarantineSecurity": "the quarantine_security dispatcher — records its own mutation payload through scrubUpstreamTextForAudit.",
	"internal/server/mcp.go:(m).handleUpstreamServers":    "the upstream_servers dispatcher — every add/update/patch payload is recorded through scrubUpstreamTextForAudit.",
	"internal/server/mcp.go:(m).handleUpdateUpstream":     "upstream_servers update — the error it reports carries the upstream URL; scrubUpstreamText.",
	"internal/server/mcp.go:(m).mergeUpstreamPatch":       "upstream_servers update/patch merge inside the Spec 116 config commit — a commit failure can carry the upstream URL; scrubUpstreamText.",
	"internal/server/mcp.go:(m).handleTailLog":            "tail_log — upstream log lines carry whatever the server printed; scrubUpstreamLines/scrubUpstreamText.",
	"internal/httpapi/server.go:(m).handleGetDiagnostics": "GET /api/v1/diagnostics — the same upstream error prose via oauth.ScrubUpstreamText.",

	// REST — the whole-config door and its write twins (round 9)
	"internal/httpapi/server.go:(m).handleGetConfig": "GET /api/v1/config — the WHOLE config " +
		"(every server's env/headers/url/oauth plus the global docker_isolation.extra_args and the api_key) " +
		"through oauth.RedactedConfig, reveal-gated, failing closed when the walk cannot round-trip",
	"internal/httpapi/server.go:(m).handleApplyConfig": "POST /api/v1/config/apply — the write twin of the " +
		"above: oauth.UnmaskLiveConfigDocument reverts what binds to a key and REFUSES what does not, " +
		"before anything is typed or persisted",
	"internal/httpapi/server.go:(m).mergeConfigPatch": "PATCH /api/v1/config (the merge half of handlePatchConfig, " +
		"run inside the config funnel) — oauth.UnmaskLiveConfigTree " +
		"resolves the patch against the stored config BEFORE the deep merge, so an echoed mask is reverted " +
		"or refused instead of being written over the credential",
	"internal/httpapi/import.go:(m).runImport": "POST /api/v1/servers/import{,/json,/path} preview — " +
		"url/command from oauth.RedactedConfigView, args via LiveRedaction.Argv, in parity with the CLI twin",

	// REST
	"internal/httpapi/server.go:(m).handleAddFromRegistry":      "POST registry-add echo — command/url from oauth.RedactedConfigView, args via LiveRedaction.Argv",
	"internal/httpapi/server.go:(m).handleAddRegistrySource":    "registry source echo via redactedRegistrySummary",
	"internal/httpapi/server.go:(m).handleEditRegistrySource":   "registry source echo via redactedRegistrySummary",
	"internal/httpapi/server.go:(m).handleRemoveRegistrySource": "registry source echo via redactedRegistrySummary",
	"internal/httpapi/server.go:(m).handleGetDockerStatus":      "GET /api/v1/docker/status — last_error via oauth.ScrubUpstreamText",

	// server edition
	"internal/serveredition/api/admin_handlers.go:(m).listAdminServers":   "GET /admin/servers — contracts.Server via oauth.RedactServerSecretFields; config-only fallbacks via oauth.RedactedConfigViews",
	"internal/serveredition/api/admin_handlers.go:(m).toggleSharedServer": "PUT /admin/servers/{name}/shared echo via oauth.RedactedConfigView",

	// registry catalogue + CLI + diagnostics
	"internal/runtime/runtime.go:(m).ListRegistries":                    "registry source url/servers_url via oauth.LiveRedaction.URLValue",
	"cmd/mcpproxy/upstream_cmd.go:buildImportedServersOutput":           "`upstream import` preview — url/command from oauth.RedactedConfigView, args via LiveRedaction.Argv",
	"internal/upstream/core/monitoring.go:(m).GetConnectionDiagnostics": "command/args/docker_args via oauth.LiveRedaction",
	"internal/httpapi/diagnostics_per_server.go:redactHealthDetail":     "GET /api/v1/servers/{id}/diagnostics — health.detail via oauth.ScrubUpstreamText",
	"internal/httpapi/diagnostics_per_server.go:redactDiagnosticCause":  "same route — diagnostic.cause via oauth.ScrubUpstreamText",
	"internal/oauth/serverfields.go:RedactServerSecretFields": "the REST + SSE door onto contracts.Server; " +
		"the shared rule itself, built entirely from LiveRedaction",
	"internal/runtime/event_bus.go:(m).redactServerSecrets": "/events servers.changed — oauth.RedactServerSecretFields",
	"internal/httpapi/server.go:redactServerSecretFields":   "GET /api/v1/servers and its children — oauth.RedactServerSecretFields",
	"internal/upstream/manager.go:(m).GetStats":             "upstream_stats fallback — oauth.RedactUpstreamStatsEntry, reveal-gated",
	"internal/management/diagnostics.go:(m).Doctor":         "doctor UpstreamErrors.ErrorMessage via oauth.ScrubUpstreamText",
}

// sharedRuleTokens are the identifiers that mean "this function routed its
// payload through the shared redaction rules".
var sharedRuleTokens = []string{
	"LiveRedaction", "liveRedaction", "auditRedaction",
	"RedactServerSecretFields", "RedactedConfigView", "RedactedConfigViews",
	"RedactUpstreamStats", "RedactUpstreamStatsEntry",
	"ScrubUpstreamText", "scrubUpstreamText", "scrubUpstreamTextForAudit",
	"redactedServerView", "redactedArgs", "redactedRegistrySummary",
	"RedactedConfig", "UnmaskLiveConfigTree", "UnmaskLiveConfigDocument", "viewString",
	"isolationValues", "globalIsolationView", "MaskDetectedSecrets",
}

// doorPackages are the trees scanned for doors: everything that can build a
// client-facing payload out of a server config.
var doorPackages = []string{
	"internal/server",
	"internal/httpapi",
	"internal/runtime",
	"internal/management",
	"internal/upstream",
	"internal/tray",
	"internal/serveredition",
	"cmd",
}

// secretLeafFields are the field names that carry an operator-supplied,
// possibly credential-bearing string on config.ServerConfig / contracts.Server
// and their nested blocks — plus the whole-struct names, so a door that embeds
// a raw config rather than reading its leaves is caught too.
var secretLeafFields = map[string]bool{
	"URL": true, "Env": true, "Headers": true, "Args": true, "Command": true,
	"WorkingDir": true, "OAuth": true, "ExtraArgs": true, "ExtraParams": true,
	"Scopes": true, "ClientSecret": true, "LastError": true,
	"Detail": true, "Cause": true, "Isolation": true, "IsolationDefaults": true,
	"ErrorMessage": true,
	// whole-struct embeds published as a value: `m["isolation"] = cfg.DockerIsolation`
	"DockerIsolation": true,
}

// redactionCalls are the shared rules and their guards. A value handed to one
// of them is not on a wire, so the scan does not descend into the call.
var redactionCalls = map[string]bool{
	"CheckServerWriteMasks": true, "RedactedConfigView": true, "RedactedConfigViews": true,
	"RedactServerSecretFields": true, "RedactUpstreamStats": true, "RedactUpstreamStatsEntry": true,
	"ScrubUpstreamText": true, "scrubUpstreamText": true, "scrubUpstreamTextForAudit": true,
	"scrubbedConnectionStatus": true, "scrubUpstreamLines": true,
	"redactedServerView": true, "redactedServerViews": true, "redactedArgs": true,
	"redactedRegistrySummary": true, "isolationValues": true, "globalIsolationView": true,
	"RedactedConfig": true, "UnmaskLiveConfigTree": true, "UnmaskLiveConfigDocument": true,
	"redactValueWith": true, "redactActivityValue": true, "NormalizeForRedaction": true,
	"normalizeForRedaction": true, "FindMaskMarker": true, "ContainsMaskMarker": true,
	"URLValue": true, "Leaf": true, "Argv": true, "EnvValue": true, "HeaderValue": true,
	"viewField": true, "viewString": true, "viewOr": true,
}

// publishSinks are the calls that put a value on a wire.
var publishSinks = map[string]bool{
	"Marshal": true, "MarshalIndent": true, "Encode": true,
	"NewToolResultText": true, "NewToolResultError": true,
	"writeSuccess": true, "writeError": true, "writeJSON": true,
	"Publish": true, "Write": true,
}

func TestNoDoorPublishesARawServerLeaf(t *testing.T) {
	found := scanServerPayloadDoors(t)
	require.NotEmpty(t, found, "the door scan found nothing — it has stopped testing anything")

	for _, key := range sortedKeys(found) {
		if issue, open := openDoors[key]; open {
			assert.Contains(t, issue, "#",
				"openDoors records %s with no issue number. A row here is a live defect somebody owns; "+
					"without an owner it is an exemption wearing a different name.", key)
			continue
		}
		reason, ok := rawServerLeafDoors[key]
		if !assert.True(t, ok,
			"NEW DOOR: %s puts an unredacted %s into a response payload.\n"+
				"Route it through the shared rules (oauth.LiveRedaction / RedactServerSecretFields / "+
				"RedactedConfigView / RedactUpstreamStats / ScrubUpstreamText), or — if it genuinely needs "+
				"none — record it in rawServerLeafDoors with the reason. Seven review rounds of issue #1148 "+
				"were one door fixed and the next one left open; this is the check that stops that.",
			key, found[key]) {
			continue
		}
		assert.NotEmpty(t, reason, "%s is exempted with no reason recorded", key)
	}

	for key := range rawServerLeafDoors {
		_, ok := found[key]
		assert.True(t, ok,
			"rawServerLeafDoors exempts %s, which the scan no longer finds. Delete the row — a stale "+
				"exemption reads as a decision that was made, about code that is gone.", key)
	}

	for key := range openDoors {
		_, ok := found[key]
		assert.True(t, ok,
			"openDoors records %s as a KNOWN OPEN LEAK, and the scan no longer finds it — the fix landed. "+
				"Delete the row (or move it to routedDoors) so the next reader is not told a closed door "+
				"is still open.", key)
	}
}

// The other half of the inventory. A routed door is INVISIBLE to the raw-leaf
// scan by construction, so removing its redaction call would silently reopen
// the leak. Each one is pinned to the source: the function must still exist,
// and it must still reach a shared rule.
func TestRoutedDoors_StillCallASharedRule(t *testing.T) {
	bodies := indexFunctionBodies(t)
	for _, key := range sortedKeys(routedDoors) {
		body, ok := bodies[key]
		if !assert.True(t, ok, "routedDoors records %s, which no longer exists — delete the row or fix the name", key) {
			continue
		}
		// The row's own prose NAMES the rules the door routes through, and
		// each one named must still be there. Round 9: matching "any shared
		// rule token anywhere in the body" was too weak to be a guard —
		// deleting `redactedServerViews` from handleListQuarantinedUpstreams
		// left the test green, because the same body still mentioned
		// `liveRedaction` in an unrelated argument. The documentation is now
		// the assertion.
		required := rulesNamedIn(routedDoors[key])
		if !assert.NotEmpty(t, required,
			"routedDoors records %s with prose that names no shared rule, so nothing about it is checked. "+
				"Name the rule(s) it routes through — that sentence IS the assertion.", key) {
			continue
		}
		for _, rule := range required {
			assert.Contains(t, body, rule,
				"%s no longer calls %s.\n%s\n"+
					"It publishes server-derived strings, so removing the rule republishes them in the clear — "+
					"and the raw-leaf scan cannot see it, because the leaf reaches the payload through a local.",
				key, rule, routedDoors[key])
		}
	}
}

// Round 9 finding 4. routedDoors is the half of the inventory the raw-leaf scan
// CANNOT see, so nothing kept it complete: it was written from the
// implementer's prose and it omitted several doors that prose itself lists as
// routed — including handleListQuarantinedUpstreams, the ORIGINAL #1148 door.
// A pin list with holes is worse than none, because the holes are invisible:
// a door missing from it can have its redaction deleted later with nothing
// going red.
//
// The two halves can no longer drift. A ROUTED DOOR is derivable from the
// source — a function that calls one of the shared rules AND reaches a publish
// sink — and every one the scan derives must be pinned here.
func TestRoutedDoors_AreCompleteAgainstTheSource(t *testing.T) {
	derived := scanSharedRuleDoors(t)
	require.NotEmpty(t, derived, "the routed-door scan found nothing — it has stopped testing anything")

	for _, key := range sortedKeys(derived) {
		_, ok := routedDoors[key]
		assert.True(t, ok,
			"UNPINNED ROUTED DOOR: %s calls a shared redaction rule and publishes the result, but no row in "+
				"routedDoors pins it. The raw-leaf scan is blind to it BY CONSTRUCTION — the leaf reaches the "+
				"payload through a local — so deleting its redaction call would reopen the leak in silence. "+
				"Add the row.", key)
	}
}

// scanSharedRuleDoors derives the routed doors: functions in the door packages
// whose body reaches BOTH a shared redaction rule and a publish sink.
func scanSharedRuleDoors(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	bodies := indexFunctionBodies(t)
	forEachSourceFile(t, doorPackages, func(_, rel string, fset *token.FileSet, file *ast.File) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil {
				name = "(m)." + name
			}
			key := rel + ":" + name
			body, ok := bodies[key]
			if !ok {
				continue
			}
			rule := ""
			for _, token := range sharedRuleTokens {
				if strings.Contains(body, token) {
					rule = token
					break
				}
			}
			if rule == "" {
				continue
			}
			publishes := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && publishSinks[calleeName(call.Fun)] {
					publishes = true
				}
				return true
			})
			if publishes {
				out[key] = rule
			}
		}
		_ = fset
	})
	return out
}

// rulesNamedIn returns the shared-rule tokens a routedDoors row's prose names.
func rulesNamedIn(why string) []string {
	var named []string
	for _, token := range sharedRuleTokens {
		if strings.Contains(why, token) {
			named = append(named, token)
		}
	}
	return named
}

// indexFunctionBodies renders every top-level function in the door packages
// (plus internal/oauth itself) keyed the same way the scan keys them.
func indexFunctionBodies(t *testing.T) map[string]string {
	t.Helper()
	root := repoRoot(t)
	out := map[string]string{}
	for _, pkg := range append(append([]string{}, doorPackages...), "internal/oauth") {
		err := filepath.WalkDir(filepath.Join(root, pkg), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			file, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				name := fn.Name.Name
				if fn.Recv != nil {
					name = "(m)." + name
				}
				var buf bytes.Buffer
				if err := printer.Fprint(&buf, fset, fn.Body); err != nil {
					continue
				}
				out[rel+":"+name] = buf.String()
			}
			return nil
		})
		require.NoError(t, err, "walking %s", pkg)
	}
	return out
}

// --- round 9: the shapes the round-8 scan was blind to -----------------------
//
// The round-8 scan matched map literals, `contracts.*` literals, map-index
// assignments, and identifiers tainted from an expression whose SOURCE TEXT
// ended in `.Servers`. Round 9 found live doors it could not see, all of them
// one of two shapes:
//
//   - a NAMED STRUCT that embeds or holds a raw config value and is handed to a
//     publish sink (`writeJSON(w, 200, &ServerResponse{...})`), or that copies
//     the leaves out of one (`ImportedServerResponse{URL: imported.Server.URL}`
//     on `POST /api/v1/servers/import`, whose CLI twin round 8 redacted), and
//   - a whole `*config.Config` reaching a publish sink through a call —
//     `contracts.ConvertConfigToContract(cfg)` on `GET /api/v1/config`, which
//     serves every server's env, headers, oauth.client_secret and url
//     credentials plus the global docker_isolation.extra_args in one response.
//
// A guard that cannot see the shape the real defects have is worse than none,
// because it reads as coverage. So the scan no longer judges by source text: it
// indexes the declared TYPES of the scanned trees and derives, at a fixpoint,
// which named types carry a raw `config.Config` / `config.ServerConfig`, which
// expose a secret-bearing leaf field, which actually REACH a publish sink, and
// which functions RETURN a raw config — all from the same source it scans.

// configTypeIndex is that derived index. Every set is keyed by the type's
// PACKAGE-QUALIFIED name (`api.ServerResponse`, `config.ServerConfig`): a bare
// name collides across the tree — a dozen packages declare a `Client` — and a
// collision in a fail-closed scan is noise, which is how an inventory stops
// being kept green.
type configTypeIndex struct {
	// bearing names the types that transitively hold a raw config value:
	// `api.ServerResponse` (it embeds *config.ServerConfig),
	// `api.ServerListResponse` (it holds []*api.ServerResponse), and anything
	// else built the same way.
	bearing map[string]bool
	// leafy names the struct types with a secret-bearing leaf field of their
	// own — the `httpapi.ImportedServerResponse` shape, a response DTO that
	// copies `url` / `command` / `args` out of a config.
	leafy map[string]bool
	// published names the types a value of which actually REACHES a publish
	// sink, derived in two steps below. It is what keeps the widened scan from
	// flagging every internal struct that holds a config: an inventory nobody
	// keeps green is the same fail-open shape as no inventory at all.
	published map[string]bool
	// returning names the functions, methods and interface methods whose
	// declared results include a raw config value, so an identifier assigned
	// from one is known to hold a config without a type checker.
	//
	// Only UNANIMOUS names qualify: `Load` and `ListServers` are each declared
	// a dozen times across this tree, and only some of those return a config,
	// so taking any of them would taint an identifier that holds something
	// else entirely. Without a type checker the call site cannot tell them
	// apart — and a scan whose findings are mostly collisions is a scan whose
	// exemption table stops being read.
	returning map[string]bool
	// fieldsOf and results are the graph the derivations walk. Field type
	// expressions are stored with the package they were written in, since an
	// unqualified name in a field means "this package".
	fieldsOf map[string][]qualifiedExpr
	results  map[string][]string
	// declared / declaredRawConfig count the declarations behind each function
	// name, so `returning` can require unanimity.
	declared          map[string]int
	declaredRawConfig map[string]int
	// containerFields are the struct FIELD names declared as a map or slice of
	// raw configs (`serverConfigs map[string]*config.ServerConfig`). Writing
	// into one is a config write, not a publish — the same judgement
	// rawConfigContainers makes for locals, for the fields a function reaches
	// through its receiver.
	containerFields map[string]bool
}

// qualifiedExpr is a type expression plus the package it was written in.
type qualifiedExpr struct {
	expr ast.Expr
	pkg  string
}

// nonCarryingCalls cannot hand a config onward whatever they are given: they
// return a length or a scalar conversion of it.
var nonCarryingCalls = map[string]bool{
	"len": true, "cap": true, "int": true, "int32": true, "int64": true,
	"uint": true, "uint32": true, "uint64": true, "float64": true, "bool": true,
}

// configTypeTrees are the trees whose type declarations are indexed. The door
// packages and internal/contracts contribute types; internal/config contributes
// only function signatures — its own structs are the INPUT shape, not a
// payload, and indexing them would flag every site that builds a ServerConfig
// from a request body.
var configTypeTrees = append(append([]string{}, doorPackages...), "internal/contracts")

// inConfigTypeTrees reports whether a file contributes STRUCT types to the
// index. internal/config is excluded: its own structs are the INPUT shape, not
// a payload, and indexing them would flag every site that builds a
// ServerConfig from a request body.
func inConfigTypeTrees(rel string) bool {
	for _, tree := range configTypeTrees {
		if rel == tree || strings.HasPrefix(rel, tree+"/") {
			return true
		}
	}
	return false
}

// rawConfigTypes are the qualified names of a raw, unredacted config value.
var rawConfigTypes = map[string]bool{
	"config.Config": true, "config.ServerConfig": true,
}

// namedTypesIn reports every named type a type expression references, qualified
// by `selfPkg` when the source wrote it unqualified. It looks through
// pointers, slices, arrays, maps and variadics.
func namedTypesIn(e ast.Expr, selfPkg string, out func(qualified string)) {
	switch t := e.(type) {
	case *ast.Ident:
		out(selfPkg + "." + t.Name)
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			out(id.Name + "." + t.Sel.Name)
		}
	case *ast.StarExpr:
		namedTypesIn(t.X, selfPkg, out)
	case *ast.ArrayType:
		namedTypesIn(t.Elt, selfPkg, out)
	case *ast.MapType:
		namedTypesIn(t.Key, selfPkg, out)
		namedTypesIn(t.Value, selfPkg, out)
	case *ast.Ellipsis:
		namedTypesIn(t.Elt, selfPkg, out)
	}
}

// indexConfigTypes builds the index by parsing the same trees the scan walks.
func indexConfigTypes(t *testing.T) *configTypeIndex {
	t.Helper()
	idx := &configTypeIndex{
		bearing:   map[string]bool{},
		leafy:     map[string]bool{},
		published: map[string]bool{},
		returning: map[string]bool{},
		fieldsOf:  map[string][]qualifiedExpr{},
		results:   map[string][]string{},

		declared:          map[string]int{},
		declaredRawConfig: map[string]int{},
		containerFields:   map[string]bool{},
	}

	// Struct types come from the door packages and internal/contracts; function
	// SIGNATURES are censused across the whole tree, because unanimity can only
	// be judged against every declaration of a name, not against the subset a
	// narrower walk happens to see.
	forEachSourceFile(t, []string{"internal", "cmd"},
		func(_, rel string, _ *token.FileSet, file *ast.File) {
			selfPkg := file.Name.Name
			indexStructs := inConfigTypeTrees(rel)

			recordResults := func(name string, results *ast.FieldList) {
				idx.declared[name]++
				if results == nil {
					return
				}
				raw := false
				for _, res := range results.List {
					namedTypesIn(res.Type, selfPkg, func(q string) {
						if rawConfigTypes[q] {
							raw = true
						}
						idx.results[name] = append(idx.results[name], q)
					})
				}
				if raw {
					idx.declaredRawConfig[name]++
				}
			}

			ast.Inspect(file, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncDecl:
					recordResults(x.Name.Name, x.Type.Results)
				case *ast.InterfaceType:
					for _, m := range x.Methods.List {
						ft, ok := m.Type.(*ast.FuncType)
						if !ok || len(m.Names) == 0 {
							continue
						}
						recordResults(m.Names[0].Name, ft.Results)
					}
				case *ast.TypeSpec:
					st, ok := x.Type.(*ast.StructType)
					if !ok || !indexStructs || st.Fields == nil {
						return true
					}
					name := selfPkg + "." + x.Name.Name
					for _, f := range st.Fields.List {
						idx.fieldsOf[name] = append(idx.fieldsOf[name], qualifiedExpr{f.Type, selfPkg})
						for _, fieldName := range f.Names {
							if secretLeafFields[fieldName.Name] {
								idx.leafy[name] = true
							}
							if isRawConfigContainerType(f.Type, selfPkg) {
								idx.containerFields[fieldName.Name] = true
							}
						}
						if len(f.Names) == 0 {
							// An embedded field: its own name is its type's.
							namedTypesIn(f.Type, selfPkg, func(q string) {
								if secretLeafFields[q[strings.LastIndex(q, ".")+1:]] {
									idx.leafy[name] = true
								}
							})
						}
					}
				}
				return true
			})
		})

	// A type is config-bearing if any field is a raw config value, or is a
	// type that is itself config-bearing. Iterate to a fixpoint so the wrapper
	// of a wrapper is caught.
	for changed := true; changed; {
		changed = false
		for name, fieldTypes := range idx.fieldsOf {
			if idx.bearing[name] {
				continue
			}
			for _, ft := range fieldTypes {
				hit := false
				namedTypesIn(ft.expr, ft.pkg, func(q string) {
					if rawConfigTypes[q] || idx.bearing[q] {
						hit = true
					}
				})
				if hit {
					idx.bearing[name] = true
					changed = true
					break
				}
			}
		}
	}
	for name, n := range idx.declaredRawConfig {
		if n == idx.declared[name] {
			idx.returning[name] = true
		}
	}
	idx.derivePublishedTypes(t)
	return idx
}

// derivePublishedTypes finds the named types a value of which actually reaches
// a wire.
//
// Step 1, the SEED: every argument of every publish sink in the door packages
// whose named type the source makes evident — a composite literal, an
// identifier assigned from one or from a call, or a call whose declared result
// type is known. `s.writeSuccess(w, result)` where `result, err :=
// s.runImport(...)` seeds `httpapi.ImportResponse`.
//
// Step 2, the CLOSURE: a published type publishes its fields' types too, so
// `httpapi.ImportedServerResponse` is published because ImportResponse holds a
// slice of it. That is the hop the round-8 scan had no way to make, and it is
// why the import preview's `url` / `command` / `args` were invisible to it
// while its CLI twin was being redacted.
func (idx *configTypeIndex) derivePublishedTypes(t *testing.T) {
	t.Helper()
	forEachSourceFile(t, doorPackages, func(_, _ string, _ *token.FileSet, file *ast.File) {
		selfPkg := file.Name.Name
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			locals := idx.localTypes(fn, selfPkg)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !publishSinks[calleeName(call.Fun)] {
					return true
				}
				for _, arg := range call.Args {
					if name, ok := idx.exprTypeName(arg, selfPkg, locals); ok {
						idx.published[name] = true
					}
				}
				return true
			})
		}
	})
	for changed := true; changed; {
		changed = false
		for name := range idx.published {
			for _, ft := range idx.fieldsOf[name] {
				namedTypesIn(ft.expr, ft.pkg, func(q string) {
					if _, known := idx.fieldsOf[q]; known && !idx.published[q] {
						idx.published[q] = true
						changed = true
					}
				})
			}
		}
	}
}

// localTypes maps this function's identifiers to the named type they hold,
// where the source says so syntactically.
func (idx *configTypeIndex) localTypes(fn *ast.FuncDecl, selfPkg string) map[string]string {
	locals := map[string]string{}
	for pass := 0; pass < 2; pass++ {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || i >= len(x.Rhs) {
						continue
					}
					if name, ok := idx.exprTypeName(x.Rhs[i], selfPkg, locals); ok {
						locals[id.Name] = name
					}
				}
			case *ast.ValueSpec:
				if x.Type == nil {
					return true
				}
				namedTypesIn(x.Type, selfPkg, func(q string) {
					for _, id := range x.Names {
						locals[id.Name] = q
					}
				})
			}
			return true
		})
	}
	return locals
}

// exprTypeName resolves the qualified named type of an expression from the
// source alone.
func (idx *configTypeIndex) exprTypeName(e ast.Expr, selfPkg string, locals map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return idx.exprTypeName(x.X, selfPkg, locals)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return idx.exprTypeName(x.X, selfPkg, locals)
		}
	case *ast.CompositeLit:
		return litTypeName(x, selfPkg)
	case *ast.Ident:
		if name, ok := locals[x.Name]; ok {
			return name, true
		}
	case *ast.CallExpr:
		for _, name := range idx.results[calleeName(x.Fun)] {
			if _, known := idx.fieldsOf[name]; known {
				return name, true
			}
		}
	}
	return "", false
}

// isPayloadLitType reports whether a named struct type is a response payload:
// a value of it reaches a publish sink (directly, or as a field of something
// that does) AND it carries a secret-bearing leaf field or a raw config of its
// own.
//
// Both halves are needed. Without "reaches a sink" the scan flags every
// internal struct with a `URL` field, including the REQUEST bodies the write
// doors parse; without "carries a leaf" it flags every DTO on the tree.
func (idx *configTypeIndex) isPayloadLitType(name string) bool {
	return idx.published[name] && (idx.leafy[name] || idx.bearing[name])
}

// forEachSourceFile parses every non-test .go file of the given trees. Build
// tags are deliberately NOT honoured: `internal/serveredition` is behind
// `//go:build server`, and a door that only exists in one edition is still a
// door.
func forEachSourceFile(t *testing.T, trees []string, visit func(pkg, rel string, fset *token.FileSet, file *ast.File)) {
	t.Helper()
	root := repoRoot(t)
	for _, pkg := range trees {
		err := filepath.WalkDir(filepath.Join(root, pkg), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			file, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			visit(pkg, filepath.ToSlash(rel), fset, file)
			return nil
		})
		require.NoError(t, err, "walking %s", pkg)
	}
}

// scanServerPayloadDoors parses the door packages and returns, per function,
// the secret-bearing leaves it puts into a response map, a payload struct, or a
// publish sink.
func scanServerPayloadDoors(t *testing.T) map[string]string {
	t.Helper()
	idx := indexConfigTypes(t)
	require.NotEmpty(t, idx.bearing, "the type index found no config-bearing type — the widened scan is inert")
	require.NotEmpty(t, idx.published, "the type index found no published type — the widened scan is inert")
	out := map[string]string{}

	forEachSourceFile(t, doorPackages, func(_, rel string, _ *token.FileSet, file *ast.File) {
		selfPkg := file.Name.Name
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if leaves := scanFuncForPublishedLeaves(fn, selfPkg, idx); len(leaves) > 0 {
				name := fn.Name.Name
				if fn.Recv != nil {
					name = "(m)." + name
				}
				out[rel+":"+name] = strings.Join(leaves, ", ")
			}
		}
	})
	return out
}

// scanFuncForPublishedLeaves reports the secret-bearing leaves this function
// puts on a wire.
//
// Four shapes are matched. A SELECTOR on one of secretLeafFields used as a
// value in a response literal, assigned into a map index, or passed to a
// publish sink — that is `serverMap["url"] = cfg.URL`, the shape every leak on
// this issue has had. A bare IDENTIFIER holding a raw config value — from a raw
// config collection, from a function DECLARED to return one, or from a
// `config.Config{}` literal. A COMPOSITE LITERAL of a config-bearing named type
// — `&ServerResponse{ServerConfig: sc}`, which no source-text rule could see.
// And a CALL carrying a raw config into a payload —
// `contracts.ConvertConfigToContract(cfg)` on `GET /api/v1/config`.
func scanFuncForPublishedLeaves(fn *ast.FuncDecl, selfPkg string, idx *configTypeIndex) []string {
	rawIdents := rawConfigIdents(fn, selfPkg, idx)
	containers := rawConfigContainers(fn, selfPkg)
	seen := map[string]bool{}
	var leaves []string

	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		leaves = append(leaves, name)
	}

	var record func(ast.Expr)
	record = func(e ast.Expr) {
		switch x := e.(type) {
		case *ast.ParenExpr:
			record(x.X)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				record(x.X)
			}
		case *ast.SelectorExpr:
			switch {
			case secretLeafFields[x.Sel.Name]:
				add(x.Sel.Name)
			case isRawConfigExpr(renderExpr(x)):
				// A whole raw config collection published as a value —
				// `writeJSON(w, 200, h.config.Servers)`, the shape the server
				// edition's admin API had.
				add("raw config collection (" + renderExpr(x) + ")")
			}
		case *ast.Ident:
			if rawIdents[x.Name] {
				add("raw config value (" + x.Name + ")")
			}
		case *ast.CompositeLit:
			// Gated on `published` for the same reason isPayloadLitType is:
			// plenty of internal structs hold a config and never reach a wire.
			// A bearing type newly handed to a sink is published BY that hand-
			// off, so the gate costs the scan nothing it needs.
			if name, ok := litTypeName(x, selfPkg); ok && idx.bearing[name] && idx.published[name] {
				add("named type holding a raw config (" + name + ")")
			}
		case *ast.CallExpr:
			if redactionCalls[calleeName(x.Fun)] || nonCarryingCalls[calleeName(x.Fun)] {
				return
			}
			// A raw config carried into a payload through a call. The call is
			// not a redaction rule — the scan checked — so whatever it returns
			// still holds the operator's credentials.
			for _, arg := range x.Args {
				if id, ok := arg.(*ast.Ident); ok && rawIdents[id.Name] {
					add("raw config value (" + calleeName(x.Fun) + "(" + id.Name + "))")
				}
			}
		}
	}

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			if !isResponseLit(x, selfPkg, idx) {
				return true
			}
			for _, el := range x.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					record(kv.Value)
					continue
				}
				record(el)
			}
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				ix, ok := lhs.(*ast.IndexExpr)
				if !ok || i >= len(x.Rhs) {
					continue
				}
				// `updated.Servers[i] = stamped` and
				// `storedServerMap[name] = storedServer` write INTO a config or
				// a map of them; they do not publish one. Only the response-map
				// shape (`payload["url"] = …`) is a door.
				base := renderExpr(ix.X)
				if strings.HasSuffix(base, ".Servers") || containers[base] ||
					idx.containerFields[base[strings.LastIndex(base, ".")+1:]] {
					continue
				}
				record(x.Rhs[i])
			}
		case *ast.CallExpr:
			callee := calleeName(x.Fun)
			if redactionCalls[callee] {
				// The payload is BEING redacted (or checked). Its arguments are
				// not on a wire; descending would flag the fix as the defect.
				return false
			}
			if !publishSinks[callee] {
				return true
			}
			for _, arg := range x.Args {
				record(arg)
			}
		}
		return true
	})
	sort.Strings(leaves)
	return leaves
}

// litTypeName returns the package-qualified name of a composite literal's type.
func litTypeName(x *ast.CompositeLit, selfPkg string) (string, bool) {
	switch t := x.Type.(type) {
	case *ast.Ident:
		return selfPkg + "." + t.Name, true
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name + "." + t.Sel.Name, true
		}
	}
	return "", false
}

// rawConfigIdents returns the local identifiers that hold a RAW config value.
//
// Four sources, each derived rather than asserted: an expression that renders
// as `<something-config>.Servers`; a call to a function whose DECLARED results
// include a `config.Config` / `config.ServerConfig` — that is what makes
// `cfg, err := s.desiredConfigForPatch()` visible without a type checker; a
// `config.Config{}` literal or a `var cfg config.Config` declaration, which is
// how the config WRITE doors receive one; and one hop of aliasing or ranging
// off any of those, so `for _, sc := range h.config.Servers { found = sc }`
// taints `found` too.
func rawConfigIdents(fn *ast.FuncDecl, selfPkg string, idx *configTypeIndex) map[string]bool {
	tainted := map[string]bool{}
	isRawSource := func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				return isRawConfigLit(x.X, selfPkg)
			}
		case *ast.CompositeLit:
			return isRawConfigLit(x, selfPkg)
		case *ast.CallExpr:
			if idx.returning[calleeName(x.Fun)] {
				return true
			}
		}
		rendered := renderExpr(e)
		return isRawConfigExpr(rendered) || tainted[rendered]
	}
	redacted := map[string]bool{}
	for pass := 0; pass < 2; pass++ {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				// A value handed to a shared rule has been masked IN PLACE.
				// `s.redactServerSecrets(serverValues)` is the whole reason
				// GET /api/v1/servers is safe, so the identifier it masked is
				// no longer a raw config on the wire.
				if redactionCalls[calleeName(x.Fun)] {
					for _, arg := range x.Args {
						if id, ok := arg.(*ast.Ident); ok {
							redacted[id.Name] = true
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || i >= len(x.Rhs) {
						continue
					}
					// `published = oauth.RedactedConfig(cfg)` — the identifier
					// now holds the MASKED copy, whatever it held before.
					if call, ok := x.Rhs[i].(*ast.CallExpr); ok && redactionCalls[calleeName(call.Fun)] {
						redacted[id.Name] = true
						continue
					}
					if isRawSource(x.Rhs[i]) {
						tainted[id.Name] = true
					}
				}
			case *ast.ValueSpec:
				for _, id := range x.Names {
					if x.Type != nil && isRawConfigTypeExpr(x.Type, selfPkg) {
						tainted[id.Name] = true
					}
				}
			case *ast.RangeStmt:
				if x.Value != nil && isRawSource(x.X) {
					if id, ok := x.Value.(*ast.Ident); ok {
						tainted[id.Name] = true
					}
				}
			}
			return true
		})
	}
	for name := range redacted {
		delete(tainted, name)
	}
	delete(tainted, "_")
	return tainted
}

// isRawConfigContainerType reports whether a type expression is a map or slice
// of raw configs.
func isRawConfigContainerType(e ast.Expr, selfPkg string) bool {
	switch t := e.(type) {
	case *ast.MapType:
		return isRawConfigTypeExpr(t.Value, selfPkg)
	case *ast.ArrayType:
		return isRawConfigTypeExpr(t.Elt, selfPkg)
	}
	return false
}

// rawConfigContainers returns the rendered expressions that name a MAP or
// SLICE of raw configs — `storedServerMap := make(map[string]*config.ServerConfig)`,
// `w.servers = make(map[string]*config.ServerConfig, n)`.
//
// Writing into one of those is a config write, not a publish, so the
// response-map rule (`payload["url"] = cfg.URL`) must not fire on it. The
// container is identified from the source that BUILDS it, so a map nobody can
// see the type of still counts as a response map and still fails closed.
func rawConfigContainers(fn *ast.FuncDecl, selfPkg string) map[string]bool {
	containers := map[string]bool{}
	isContainerType := func(e ast.Expr) bool { return isRawConfigContainerType(e, selfPkg) }
	isContainerSource := func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "make" && len(x.Args) > 0 {
				return isContainerType(x.Args[0])
			}
		case *ast.CompositeLit:
			return x.Type != nil && isContainerType(x.Type)
		}
		return false
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if i < len(x.Rhs) && isContainerSource(x.Rhs[i]) {
					containers[renderExpr(lhs)] = true
				}
			}
		case *ast.ValueSpec:
			if x.Type != nil && isContainerType(x.Type) {
				for _, id := range x.Names {
					containers[id.Name] = true
				}
			}
		}
		return true
	})
	return containers
}

// isRawConfigTypeExpr reports whether a type expression names a raw config value.
func isRawConfigTypeExpr(e ast.Expr, selfPkg string) bool {
	raw := false
	namedTypesIn(e, selfPkg, func(q string) {
		if rawConfigTypes[q] {
			raw = true
		}
	})
	return raw
}

// isRawConfigLit reports whether a composite literal builds a raw config value.
func isRawConfigLit(e ast.Expr, selfPkg string) bool {
	lit, ok := e.(*ast.CompositeLit)
	if !ok || lit.Type == nil {
		return false
	}
	return isRawConfigTypeExpr(lit.Type, selfPkg)
}

// isRawConfigExpr reports whether a rendered expression names a raw config
// server collection — `h.config.Servers`, `cfg.Servers`, `currentConfig.Servers`.
func isRawConfigExpr(rendered string) bool {
	return strings.HasSuffix(rendered, ".Servers") && strings.Contains(strings.ToLower(rendered), "config")
}

// renderExpr prints an expression back to source text.
func renderExpr(e ast.Expr) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, token.NewFileSet(), e); err != nil {
		return ""
	}
	return buf.String()
}

// isResponseLit reports whether a composite literal is a response payload: a
// map, a contracts.* struct, a payload struct type (round 9), or a nested
// element of one.
//
// The payload-struct arm is round 9's widening. `ImportedServerResponse{URL:
// …}` — the import preview's response DTO — is a plain named struct, so the
// round-8 rule (map / contracts / nested) walked straight past it while its
// CLI twin was being redacted.
func isResponseLit(x *ast.CompositeLit, selfPkg string, idx *configTypeIndex) bool {
	if x.Type == nil {
		return true
	}
	if _, ok := x.Type.(*ast.MapType); ok {
		return true
	}
	if t, ok := x.Type.(*ast.SelectorExpr); ok {
		if id, ok := t.X.(*ast.Ident); ok && id.Name == "contracts" {
			return true
		}
	}
	name, ok := litTypeName(x, selfPkg)
	return ok && idx.isPayloadLitType(name)
}

func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// repoRoot walks up from this package to the directory holding go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir := packageDir(t)
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		dir = filepath.Dir(dir)
	}
	t.Fatal("could not locate the repository root (no go.mod above " + packageDir(t) + ")")
	return ""
}
