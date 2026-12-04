package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 085 US4 T036 — FR-014 / SC-003 / SC-007: the built-in tool surface may
// differ from the pre-feature snapshot by EXACTLY:
//
//  1. one added tool: describe_tool (retrieve_tools-mode surfaces only);
//  2. the added optional `detail` parameter on every retrieve_tools
//     registration (all pre-feature parameters preserved byte-equal);
//  3. the FR-014 description updates on retrieve_tools and the call_tool_*
//     variants (referencing compact signatures + describe_tool instead of
//     instructing agents to read inputSchema from retrieve_tools).
//
// Everything else — tool names, counts, schemas, annotations — must be
// byte-identical to the pre-feature snapshot. No renames, no removals.
//
// The snapshot (testdata/tools_list_prefeature.golden.json) was captured from
// the merge-base commit (95cfcfed, pre-Spec-085) by serializing the same three
// surfaces this test rebuilds: the default server's tools/list, and the
// buildCallToolModeTools / buildCodeExecModeTools routing-mode toolsets.

// surfaceSnapshot is surface name -> tool name -> marshaled mcp.Tool.
type surfaceSnapshot map[string]map[string]json.RawMessage

func loadPreFeatureSurface(t *testing.T) surfaceSnapshot {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "tools_list_prefeature.golden.json"))
	require.NoError(t, err)
	var snap surfaceSnapshot
	// Trailing-newline tolerant by construction: json.Unmarshal ignores
	// surrounding whitespace, so pre-commit newline normalization is harmless.
	require.NoError(t, json.Unmarshal(data, &snap))
	require.NotEmpty(t, snap["default_server"])
	require.NotEmpty(t, snap["call_tool_mode"])
	require.NotEmpty(t, snap["code_execution_mode"])
	return snap
}

func currentSurface(t *testing.T, proxy *MCPProxyServer) surfaceSnapshot {
	t.Helper()
	snap := surfaceSnapshot{
		"default_server":      {},
		"call_tool_mode":      {},
		"code_execution_mode": {},
	}
	for name, st := range proxy.server.ListTools() {
		raw, err := json.Marshal(st.Tool)
		require.NoError(t, err)
		snap["default_server"][name] = raw
	}
	for _, st := range proxy.buildCallToolModeTools() {
		raw, err := json.Marshal(st.Tool)
		require.NoError(t, err)
		snap["call_tool_mode"][st.Tool.Name] = raw
	}
	for _, st := range proxy.buildCodeExecModeTools() {
		raw, err := json.Marshal(st.Tool)
		require.NoError(t, err)
		snap["code_execution_mode"][st.Tool.Name] = raw
	}
	return snap
}

// asMap decodes a marshaled tool into a generic map for structural diffing.
func asMap(t *testing.T, raw json.RawMessage) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func sortedNames(m map[string]json.RawMessage) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// schemaProps returns inputSchema.properties of a decoded tool (may be nil).
func schemaProps(tool map[string]interface{}) map[string]interface{} {
	schema, _ := tool["inputSchema"].(map[string]interface{})
	if schema == nil {
		return nil
	}
	props, _ := schema["properties"].(map[string]interface{})
	return props
}

var callToolVariants = map[string]bool{
	"call_tool_read":        true,
	"call_tool_write":       true,
	"call_tool_destructive": true,
}

func TestMenuSurface_ExactDeltaFromPreFeature(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	pre := loadPreFeatureSurface(t)
	cur := currentSurface(t, proxy)

	// describe_tool is the ONLY addition, and only on the retrieve_tools-mode
	// surfaces (FR-011: not code_execution, not direct).
	//
	// code_execution is the other addition, on default_server only: the
	// pre-feature snapshot was captured with enable_code_execution=false and
	// registerTools has always gated on the flag, so the default surface never
	// carried the tool. Since v0.66.0 the flag ships ON, so the fixture
	// (DefaultConfig) now registers the live tool there.
	//
	// profiles is the Spec 108-h administrator tool (FR-017): registered on the
	// default, call-tool and code-execution servers (never the direct one), and
	// listed only to an administrator credential (visibility is per session).
	// credentials is the Spec 115 administrator tool, registered and filtered
	// exactly like profiles.
	wantAdded := map[string][]string{
		"default_server":      {"code_execution", "credentials", "describe_tool", "profiles"},
		"call_tool_mode":      {"credentials", "describe_tool", "profiles"},
		"code_execution_mode": {"credentials", "profiles"},
	}
	// Nothing is removed. The two routing-mode surfaces carried a "Code
	// Execution (Disabled)" stub in the pre-feature snapshot; a disabled
	// feature is no longer advertised at all (issue #1236), but with the flag
	// on by default the same name is now the LIVE tool, so it is a
	// modification (assertCodeExecutionLive), not a removal.
	wantRemoved := map[string][]string{
		"default_server":      {},
		"call_tool_mode":      {},
		"code_execution_mode": {},
	}

	for surface, preTools := range pre {
		surface, preTools := surface, preTools
		t.Run(surface, func(t *testing.T) {
			curTools := cur[surface]

			// --- Name-set delta: exactly the expected additions and removals.
			var added, removed []string
			for n := range curTools {
				if _, ok := preTools[n]; !ok {
					added = append(added, n)
				}
			}
			for n := range preTools {
				if _, ok := curTools[n]; !ok {
					removed = append(removed, n)
				}
			}
			sort.Strings(added)
			sort.Strings(removed)
			assert.Equal(t, wantAdded[surface], func() []string {
				if added == nil {
					return []string{}
				}
				return added
			}(), "surface %s: only describe_tool may be added (FR-014/SC-007)", surface)
			assert.Equal(t, wantRemoved[surface], func() []string {
				if removed == nil {
					return []string{}
				}
				return removed
			}(), "surface %s: only the disabled code_execution stub may be removed (issue #1236); nothing else may be removed or renamed (FR-014)", surface)

			for _, name := range sortedNames(preTools) {
				name := name
				rawPre, rawCur := preTools[name], curTools[name]
				if rawCur == nil {
					continue // removal already reported above
				}
				preM, curM := asMap(t, rawPre), asMap(t, rawCur)

				switch {
				case name == "retrieve_tools":
					assertRetrieveToolsDelta(t, surface, preM, curM)
				case callToolVariants[name]:
					assertCallToolVariantDelta(t, surface, name, preM, curM)
				case name == "quarantine_security":
					assertQuarantineSecurityDelta(t, surface, preM, curM)
				case name == "upstream_servers":
					assertUpstreamServersDelta(t, surface, preM, curM)
				case name == "code_execution":
					assertCodeExecutionLive(t, surface, preM, curM)
				case name == "search_servers":
					assertSearchServersDelta(t, surface, preM, curM)
				case name == "list_registries":
					assertListRegistriesDelta(t, surface, preM, curM)
				default:
					assert.Equal(t, preM, curM,
						"surface %s: tool %q must be byte-identical to the pre-feature snapshot (SC-003)", surface, name)
				}
			}
		})
	}
}

// Spec 094 FR-009 widens the controlled delta by exactly two things: the
// default registration gains the three annotation-filter parameters it never
// exposed (the discoverability gap the field report started from), and all
// three descriptions gain the diagnostics mention plus one fixed caveat
// sentence. Nothing else about the surface may move.

// spec094FilterParams are the annotation-filter parameters every
// retrieve_tools registration must now expose, from one shared helper.
var spec094FilterParams = []string{"exclude_destructive", "exclude_open_world", "read_only_only"}

// spec094WindowCaveat is the verbatim sentence every retrieve_tools
// description must carry: diagnostics describe ONE call's candidate window,
// not the whole catalog, so an agent never reads the counts as index-wide.
const spec094WindowCaveat = "Filter diagnostics describe this call's candidate window, not the whole catalog."

// addedRetrieveToolsParams is the exact allowed parameter delta per surface.
// All three surfaces expose the upstream selector (#1824). Code execution
// still omits `detail` because it does not expose describe_tool (Spec 085 FR-011).
var addedRetrieveToolsParams = map[string][]string{
	"default_server":      {"detail", "exclude_destructive", "exclude_open_world", "read_only_only", "server"},
	"call_tool_mode":      {"detail", "server"},
	"code_execution_mode": {"server"},
}

// assertRetrieveToolsDelta: the parameter delta is exactly the surface's
// entry in addedRetrieveToolsParams, every pre-feature parameter is preserved
// unchanged, and the description carries the spec-094 diagnostics mention (all
// surfaces) plus the spec-085 signatures/describe_tool text (retrieve_tools
// surfaces only).
func assertRetrieveToolsDelta(t *testing.T, surface string, preM, curM map[string]interface{}) {
	t.Helper()

	preProps, curProps := schemaProps(preM), schemaProps(curM)
	require.NotNil(t, curProps, "surface %s: retrieve_tools lost its inputSchema", surface)

	var added []string
	for p := range curProps {
		if _, ok := preProps[p]; !ok {
			added = append(added, p)
		}
	}
	sort.Strings(added)
	if added == nil {
		added = []string{}
	}
	assert.Equal(t, addedRetrieveToolsParams[surface], added,
		"surface %s: exact retrieve_tools parameter delta (SC-003 / FR-009)", surface)

	// All pre-feature params preserved byte-equal — including the filter
	// params the routing surfaces already had, which must survive the move to
	// the shared helper untouched.
	for p, preSchema := range preProps {
		assert.Equal(t, preSchema, curProps[p],
			"surface %s: pre-feature retrieve_tools parameter %q must be preserved unchanged (SC-003)", surface, p)
	}

	assert.Equal(t, map[string]interface{}{
		"type": "string", "description": "Restrict results to the exact configured upstream server name.",
	}, curProps["server"], "surface %s: the selector schema is shared", surface)

	// Added params stay optional: the required list is unchanged.
	preSchema, _ := preM["inputSchema"].(map[string]interface{})
	curSchema, _ := curM["inputSchema"].(map[string]interface{})
	assert.Equal(t, preSchema["required"], curSchema["required"],
		"surface %s: retrieve_tools required params unchanged", surface)

	// Annotations unchanged.
	assert.Equal(t, preM["annotations"], curM["annotations"],
		"surface %s: retrieve_tools annotations unchanged", surface)

	preDesc, _ := preM["description"].(string)
	curDesc, _ := curM["description"].(string)
	assert.NotEqual(t, preDesc, curDesc,
		"surface %s: retrieve_tools description must be updated", surface)
	assert.Contains(t, curDesc, "filter_diagnostics",
		"surface %s: retrieve_tools description must name the diagnostics block (FR-009)", surface)
	assert.Contains(t, curDesc, spec094WindowCaveat,
		"surface %s: retrieve_tools description must carry the candidate-window caveat verbatim (FR-009)", surface)

	if surface == "code_execution_mode" {
		// Spec 085 §Out-of-scope / FR-011: no describe_tool on this surface, so
		// no detail param and no compact-signature prose.
		assert.NotContains(t, curProps, "detail",
			"surface %s: code_execution retrieve_tools must not expose detail (spec 085 FR-011)", surface)
		return
	}

	detail, ok := curProps["detail"].(map[string]interface{})
	require.True(t, ok, "surface %s: retrieve_tools must carry the 'detail' parameter (spec 085 FR-005)", surface)
	assert.ElementsMatch(t, []interface{}{"compact", "full"}, detail["enum"],
		"surface %s: detail enum is {compact, full}", surface)

	// Spec 085 FR-014: description references signatures + describe_tool.
	assert.Contains(t, curDesc, "describe_tool",
		"surface %s: retrieve_tools description must reference describe_tool (spec 085 FR-014)", surface)
	assert.Contains(t, strings.ToLower(curDesc), "signature",
		"surface %s: retrieve_tools description must reference compact signatures (spec 085 FR-014)", surface)
}

// quarantineScanOperations are the operations that made TPA scanning reachable
// from quarantine_security — the surface agents already use for held servers.
var quarantineScanOperations = []string{"scan_server", "get_scan_report"}

// schemaWithout copies a JSON-schema fragment minus the named keys, so a
// comparison can freeze "everything except the parts this feature is allowed to
// move". A nil fragment copies to an empty map, so a lost parameter compares
// unequal to a present one instead of silently matching.
func schemaWithout(schema map[string]interface{}, drop ...string) map[string]interface{} {
	out := make(map[string]interface{}, len(schema))
	for k, v := range schema {
		out[k] = v
	}
	for _, k := range drop {
		delete(out, k)
	}
	return out
}

// upstreamServersRedactionMarker is the verbatim marker the upstream_servers
// description must carry. Issue #1146 made update/patch mask secret-bearing
// values in the `changes` diff they return — an agent that reads the diff back
// to verify what it wrote observes that, so the surface has to say so. The
// literal is pinned here so the sentence cannot be silently dropped or reworded
// into something an agent would miss.
const upstreamServersRedactionMarker = "REDACTION (update/patch):"

// assertUpstreamServersDelta permits the appended redaction note and exactly
// the two optional inputs named below. All other schema fields remain frozen.
//
// Spec 112 adds exactly ONE parameter, forward_headers_json (a string holding a
// JSON array of header names), for the per-server client header forwarding
// allowlist. It is enumerated here so any other parameter movement still fails.
// Argument privacy adds tool_argument_error_mode, an optional string enum.
func assertUpstreamServersDelta(t *testing.T, surface string, preM, curM map[string]interface{}) {
	t.Helper()

	const spec112Param = "forward_headers_json"
	curProps := schemaProps(curM)
	if assert.Contains(t, curProps, spec112Param,
		"surface %s: upstream_servers must expose the Spec 112 forward_headers_json parameter", surface) {
		prop, _ := curProps[spec112Param].(map[string]interface{})
		assert.Equal(t, "string", prop["type"], "surface %s: forward_headers_json is a JSON-array string", surface)
		assert.NotContains(t, requiredParams(curM), spec112Param, "surface %s: forward_headers_json is optional", surface)
	}
	assertArgumentErrorModeSchema(t, surface, curM)
	stripServerRenameDelta(t, surface, preM, curM)
	// Spec 125 adds the optional boolean expose_skills.
	if assert.Contains(t, curProps, "expose_skills",
		"surface %s: upstream_servers must expose the spec 125 expose_skills parameter", surface) {
		prop, _ := curProps["expose_skills"].(map[string]interface{})
		assert.Equal(t, "boolean", prop["type"], "surface %s: expose_skills is a boolean", surface)
		assert.NotContains(t, requiredParams(curM), "expose_skills", "surface %s: expose_skills is optional", surface)
	}
	// Spec 139 adds the optional boolean expose_resources.
	if assert.Contains(t, curProps, "expose_resources",
		"surface %s: upstream_servers must expose the spec 139 expose_resources parameter", surface) {
		prop, _ := curProps["expose_resources"].(map[string]interface{})
		assert.Equal(t, "boolean", prop["type"], "surface %s: expose_resources is a boolean", surface)
		assert.NotContains(t, requiredParams(curM), "expose_resources", "surface %s: expose_resources is optional", surface)
	}
	// Services add the optional depends_on_json string (a JSON array of names).
	if assert.Contains(t, curProps, "depends_on_json",
		"surface %s: upstream_servers must expose the depends_on_json parameter", surface) {
		prop, _ := curProps["depends_on_json"].(map[string]interface{})
		assert.Equal(t, "string", prop["type"], "surface %s: depends_on_json is a JSON-array string", surface)
		assert.NotContains(t, requiredParams(curM), "depends_on_json", "surface %s: depends_on_json is optional", surface)
	}
	// Compare the two schemas with only the validated additions removed from the
	// current side; everything else must be identical apart from the description.
	curWithout := schemaWithout(curM, "description")
	if schema, ok := curWithout["inputSchema"].(map[string]interface{}); ok {
		trimmed := make(map[string]interface{}, len(schema))
		for k, v := range schema {
			trimmed[k] = v
		}
		if props, ok := schema["properties"].(map[string]interface{}); ok {
			np := make(map[string]interface{}, len(props))
			for k, v := range props {
				if k != spec112Param && k != "tool_argument_error_mode" && k != "expose_skills" && k != "expose_resources" && k != "depends_on_json" {
					np[k] = v
				}
			}
			// oauth_json's description moved when update/patch began replacing
			// the whole OAuth block, as REST PATCH does; its type did not.
			if prop, ok := np["oauth_json"].(map[string]interface{}); ok {
				desc, _ := prop["description"].(string)
				assert.Contains(t, desc, "REPLACES the whole stored OAuth block",
					"surface %s: oauth_json must tell agents it replaces the block", surface)
				preProp, _ := schemaProps(preM)["oauth_json"].(map[string]interface{})
				onlyDesc := make(map[string]interface{}, len(prop))
				for k, v := range prop {
					onlyDesc[k] = v
				}
				onlyDesc["description"] = preProp["description"]
				np["oauth_json"] = onlyDesc
			}
			trimmed["properties"] = np
		}
		curWithout["inputSchema"] = trimmed
	}
	assert.Equal(t, schemaWithout(preM, "description"), curWithout,
		"surface %s: only upstream_servers' description, oauth_json's description, forward_headers_json, tool_argument_error_mode, expose_skills, expose_resources and depends_on_json may move", surface)

	assert.Contains(t, curM["description"], upstreamServersRedactionMarker,
		"surface %s: upstream_servers must document that update/patch mask secret values in the diff", surface)

	preDesc, _ := preM["description"].(string)
	curDesc, _ := curM["description"].(string)
	assert.True(t, strings.HasPrefix(curDesc, preDesc),
		"surface %s: the redaction note is APPENDED — no pre-feature prose may be rewritten", surface)
}

// Validate the privacy exception before removing it in historical comparisons.
func assertArgumentErrorModeSchema(t *testing.T, surface string, tool map[string]interface{}) {
	t.Helper()
	const name = "tool_argument_error_mode"
	props := schemaProps(tool)
	if assert.Contains(t, props, name, "surface %s: upstream_servers exposes the privacy policy", surface) {
		prop, ok := props[name].(map[string]interface{})
		if assert.True(t, ok, "surface %s: policy is a schema object", surface) {
			assert.Equal(t, "string", prop["type"], "surface %s: policy is a string", surface)
			// No empty-string member: Google Gemini rejects it (#1576).
			assert.ElementsMatch(t, []string{"detailed", "redacted"}, prop["enum"], "surface %s: exact policy enum", surface)
		}
	}
	assert.NotContains(t, requiredParams(tool), name, "surface %s: policy is optional", surface)
}

// assertSearchServersDelta: Spec 109 FR-067 makes 'registry' OPTIONAL (was
// required) and updates its description, plus the tool's own description,
// to the "search every catalog source" wording. The catalog follow-up also
// documents that non-empty 'tag' values are rejected. No parameter is added
// or removed, and every parameter OTHER than 'registry' and 'tag' is identical.
func assertSearchServersDelta(t *testing.T, surface string, preM, curM map[string]interface{}) {
	t.Helper()

	preDesc, _ := preM["description"].(string)
	curDesc, _ := curM["description"].(string)
	assert.NotEqual(t, preDesc, curDesc,
		"surface %s: search_servers.description must be regenerated with the FR-067 catalog wording", surface)

	preProps := schemaProps(preM)
	curProps := schemaProps(curM)
	assert.ElementsMatch(t, keysOf(preProps), keysOf(curProps),
		"surface %s: search_servers must keep the same parameter set — FR-067 changes registry's requiredness/description only", surface)

	for name, preProp := range preProps {
		if name == "registry" || name == "tag" {
			continue
		}
		assert.Equal(t, preProp, curProps[name],
			"surface %s: search_servers.%s must be unchanged (only 'registry' may move, FR-067)", surface, name)
	}

	preRequired := requiredParams(preM)
	curRequired := requiredParams(curM)
	assert.Contains(t, preRequired, "registry",
		"surface %s: precondition — pre-feature search_servers required 'registry'", surface)
	assert.NotContains(t, curRequired, "registry",
		"surface %s: 'registry' must become optional (FR-067)", surface)

	preTag, ok := preProps["tag"].(map[string]interface{})
	assert.True(t, ok, "surface %s: precondition — search_servers has tag parameter", surface)
	curTag, ok := curProps["tag"].(map[string]interface{})
	assert.True(t, ok, "surface %s: search_servers must keep tag parameter", surface)
	assert.Equal(t, "Catalog entries do not carry tags. Omit this parameter or pass an empty value; non-empty values return an error.", curTag["description"],
		"surface %s: tag must explain the unsupported filter behavior", surface)
	assert.NotEqual(t, preTag["description"], curTag["description"],
		"surface %s: tag description delta must be explicit", surface)
}

// assertListRegistriesDelta: Spec 109 FR-067 changes ONLY list_registries'
// description (pointing at search_servers' all-sources default and using
// "catalog source" wording). The tool takes no parameters, so its schema
// must otherwise be byte-identical.
func assertListRegistriesDelta(t *testing.T, surface string, preM, curM map[string]interface{}) {
	t.Helper()

	assert.Equal(t, schemaWithout(preM, "description"), schemaWithout(curM, "description"),
		"surface %s: only list_registries' description may move (FR-067)", surface)

	preDesc, _ := preM["description"].(string)
	curDesc, _ := curM["description"].(string)
	assert.NotEqual(t, preDesc, curDesc,
		"surface %s: list_registries.description must be regenerated with the FR-067 catalog wording", surface)
}

// keysOf returns m's top-level keys, order-independent (paired with
// assert.ElementsMatch).
func keysOf(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// assertQuarantineSecurityDelta: quarantine_security may grow the two scan
// operations and the prose that documents them, and NOTHING else. In
// particular it takes no new parameter — both operations reuse `name` — so the
// parameter SET and every parameter schema except `operation` must be
// byte-identical to the pre-feature snapshot.
func assertQuarantineSecurityDelta(t *testing.T, surface string, preM, curM map[string]interface{}) {
	t.Helper()

	preProps, curProps := schemaProps(preM), schemaProps(curM)
	require.NotNil(t, curProps, "surface %s: quarantine_security lost its inputSchema", surface)
	assert.Equal(t, sortedKeys(preProps), sortedKeys(curProps),
		"surface %s: the scan operations reuse existing parameters — none may be added", surface)

	for p, preSchema := range preProps {
		if p == "operation" {
			continue
		}
		if p == "name" {
			// `name` is now required for the scan ops too, so its description
			// lists them; EVERY other key of its schema must be byte-equal.
			// Comparing only `type` here would let a later regeneration slip a
			// new `pattern`, `enum` or `default` onto the parameter unnoticed —
			// the exact drift these frozen goldens exist to catch.
			preName, _ := preSchema.(map[string]interface{})
			curName, _ := curProps[p].(map[string]interface{})
			require.NotNil(t, curName, "surface %s: quarantine_security lost its name parameter", surface)
			assert.Equal(t, schemaWithout(preName, "description"), schemaWithout(curName, "description"),
				"surface %s: only name's description may move — every other constraint is frozen", surface)
			for _, op := range quarantineScanOperations {
				assert.Contains(t, curName["description"], op,
					"surface %s: name must document that %s requires it", surface, op)
			}
			continue
		}
		assert.Equal(t, preSchema, curProps[p],
			"surface %s: pre-feature quarantine_security parameter %q must be preserved unchanged", surface, p)
	}

	// The operation enum grows by exactly the scan operations, appended after
	// every pre-feature value in its original order.
	preOp, _ := preProps["operation"].(map[string]interface{})
	curOp, _ := curProps["operation"].(map[string]interface{})
	require.NotNil(t, curOp, "surface %s: quarantine_security lost its operation parameter", surface)
	preEnum, _ := preOp["enum"].([]interface{})
	curEnum, _ := curOp["enum"].([]interface{})
	wantEnum := append([]interface{}{}, preEnum...)
	for _, op := range quarantineScanOperations {
		wantEnum = append(wantEnum, op)
	}
	assert.Equal(t, wantEnum, curEnum,
		"surface %s: the operation enum grows by exactly %v", surface, quarantineScanOperations)

	// …and the REST of the operation schema is frozen. Checking only the enum
	// would let `type` change, or a new constraint appear beside it, on the one
	// parameter this feature is allowed to touch — the widest blind spot the
	// helper could have.
	assert.Equal(t, schemaWithout(preOp, "enum", "description"), schemaWithout(curOp, "enum", "description"),
		"surface %s: apart from the enum and its prose, operation's schema is frozen", surface)

	// Annotations and required list unchanged.
	assert.Equal(t, preM["annotations"], curM["annotations"],
		"surface %s: quarantine_security annotations unchanged", surface)
	preSchema, _ := preM["inputSchema"].(map[string]interface{})
	curSchema, _ := curM["inputSchema"].(map[string]interface{})
	assert.Equal(t, preSchema["required"], curSchema["required"],
		"surface %s: quarantine_security required params unchanged", surface)

	// The tool description must actually advertise scanning — the discovery
	// gap this change exists to close (the tool never mentioned scanning, so
	// agents never found the scanner).
	curDesc, _ := curM["description"].(string)
	assert.Contains(t, strings.ToLower(curDesc), "scan",
		"surface %s: quarantine_security description must mention scanning", surface)
	for _, op := range quarantineScanOperations {
		assert.Contains(t, curDesc, op,
			"surface %s: quarantine_security description must name %s", surface, op)
	}
}

// FR-009: the three registrations are built independently, which is exactly
// how the default one drifted into omitting the filter parameters. They must
// now come from one shared helper — asserted by deep-comparing the produced
// schemas rather than by trusting the call sites.
func TestMenuSurface_AnnotationFilterParamsShared(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	cur := currentSurface(t, proxy)

	surfaces := []string{"default_server", "call_tool_mode", "code_execution_mode"}
	var reference map[string]interface{}
	referenceSurface := ""

	for _, surface := range surfaces {
		raw, ok := cur[surface]["retrieve_tools"]
		require.True(t, ok, "surface %s: retrieve_tools must be registered", surface)
		tool := asMap(t, raw)
		props := schemaProps(tool)
		require.NotNil(t, props, "surface %s: retrieve_tools lost its inputSchema", surface)

		got := map[string]interface{}{}
		for _, name := range spec094FilterParams {
			schema, present := props[name]
			require.True(t, present,
				"surface %s: retrieve_tools must expose the %q filter (FR-009)", surface, name)
			got[name] = schema
		}
		if reference == nil {
			reference, referenceSurface = got, surface
			continue
		}
		assert.Equal(t, reference, got,
			"surface %s: annotation-filter schemas must be identical to %s — they come from one shared helper",
			surface, referenceSurface)

		desc, _ := tool["description"].(string)
		assert.Contains(t, desc, "filter_diagnostics",
			"surface %s: description must name the diagnostics block (FR-009)", surface)
		assert.Contains(t, desc, spec094WindowCaveat,
			"surface %s: description must carry the candidate-window caveat verbatim (FR-009)", surface)
	}
}

// assertCallToolVariantDelta: only the tool description and the 'args'
// parameter description may change (FR-014); the new text references
// signatures + describe_tool and no longer instructs reading inputSchema from
// retrieve_tools. Issue #1364 additionally moved the 'args' schema shape from
// {"properties":{}} to {"additionalProperties":true} (open object); that one
// transition is pinned below. Everything else is byte-equal.
func assertCallToolVariantDelta(t *testing.T, surface, name string, preM, curM map[string]interface{}) {
	t.Helper()

	preDesc, _ := preM["description"].(string)
	curDesc, _ := curM["description"].(string)
	preProps, curProps := schemaProps(preM), schemaProps(curM)
	require.NotNil(t, curProps, "surface %s: %s lost its inputSchema", surface, name)

	preArgs, _ := preProps["args"].(map[string]interface{})
	curArgs, _ := curProps["args"].(map[string]interface{})
	require.NotNil(t, preArgs, "golden %s has no args param", name)
	require.NotNil(t, curArgs, "surface %s: %s lost its args param", surface, name)
	preArgsDesc, _ := preArgs["description"].(string)
	curArgsDesc, _ := curArgs["description"].(string)

	// FR-014: the combined agent-facing text must now route schema needs
	// through signatures/describe_tool, not "inputSchema from retrieve_tools".
	combined := curDesc + " " + curArgsDesc
	assert.NotEqual(t, preDesc+" "+preArgsDesc, combined,
		"surface %s: %s descriptions must be updated (FR-014)", surface, name)
	assert.Contains(t, combined, "describe_tool",
		"surface %s: %s must reference describe_tool (FR-014)", surface, name)
	assert.Contains(t, strings.ToLower(combined), "sig",
		"surface %s: %s must reference the compact signature (FR-014)", surface, name)
	assert.NotContains(t, combined, "inputSchema from retrieve_tools",
		"surface %s: %s must no longer instruct reading inputSchema from retrieve_tools (FR-014)", surface, name)

	// Everything except the two description strings is byte-equal: normalize
	// the descriptions on deep copies, then compare whole maps.
	preNorm := asMap(t, mustRemarshal(t, preM))
	curNorm := asMap(t, mustRemarshal(t, curM))
	preNorm["description"], curNorm["description"] = "", ""
	preNormArgs := schemaOf(preNorm)["args"].(map[string]interface{})
	curNormArgs := schemaOf(curNorm)["args"].(map[string]interface{})
	preNormArgs["description"], curNormArgs["description"] = "", ""
	// Issue #1364: args must be an OPEN object now (grammar-constrained clients
	// read an empty "properties" map as "no keys allowed"). Pin the exact
	// transition, then normalise it away so the rest stays byte-equal.
	assert.Equal(t, map[string]interface{}{}, preNormArgs["properties"],
		"golden %s args should still be the frozen empty-properties shape", name)
	assert.Equal(t, true, curNormArgs["additionalProperties"],
		"surface %s: %s args must allow arbitrary keys (#1364)", surface, name)
	assert.NotContains(t, curNormArgs, "properties",
		"surface %s: %s args must not carry an empty properties map (#1364)", surface, name)
	delete(preNormArgs, "properties")
	delete(curNormArgs, "additionalProperties")
	assert.Equal(t, preNorm, curNorm,
		"surface %s: %s may differ from pre-feature ONLY in description texts (SC-003)", surface, name)
}

func schemaOf(tool map[string]interface{}) map[string]interface{} {
	return tool["inputSchema"].(map[string]interface{})["properties"].(map[string]interface{})
}

func mustRemarshal(t *testing.T, m map[string]interface{}) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	return raw
}

// assertCodeExecutionLive pins the one stub→live transition the v0.66.0
// default flip introduces. The pre-feature snapshot holds the refusing
// "Code Execution (Disabled)" stub (readOnly, a lone required `code`
// parameter, a description telling the agent to enable the flag). With
// enable_code_execution on by default the surface now carries the real tool,
// so the checks are the live tool's contract, not byte-identity with a stub
// that could never run: the stub's `code` parameter survives, the spec-097
// `script` alternative is present with `code` no longer schema-required, the
// annotations say what the tool really does, and the description no longer
// claims the feature is disabled.
func assertCodeExecutionLive(t *testing.T, surface string, preM, curM map[string]interface{}) {
	t.Helper()

	preDesc, _ := preM["description"].(string)
	require.Contains(t, preDesc, "disabled",
		"surface %s: the pre-feature baseline is expected to hold the disabled stub — if it moved, this delta helper is measuring the wrong thing", surface)

	preProps, curProps := schemaProps(preM), schemaProps(curM)
	require.NotNil(t, curProps, "surface %s: code_execution lost its inputSchema", surface)
	for p := range preProps {
		assert.Contains(t, curProps, p,
			"surface %s: stub parameter %q must survive on the live tool", surface, p)
	}
	for _, p := range []string{"code", "script", "input", "language", "options"} {
		assert.Contains(t, curProps, p,
			"surface %s: live code_execution must expose %q", surface, p)
	}

	curSchema, _ := curM["inputSchema"].(map[string]interface{})
	assert.Empty(t, curSchema["required"],
		"surface %s: code must not be schema-required, or a script-only call is rejected before the handler can explain the rule (spec 097)", surface)

	curAnn, _ := curM["annotations"].(map[string]interface{})
	assert.Equal(t, "Code Execution", curAnn["title"],
		"surface %s: live tool title", surface)
	assert.Equal(t, false, curAnn["readOnlyHint"],
		"surface %s: the live tool executes code and must not claim to be read-only", surface)

	curDesc, _ := curM["description"].(string)
	assert.NotContains(t, curDesc, "disabled",
		"surface %s: the live description must not claim the feature is disabled", surface)
	assert.Contains(t, curDesc, "script",
		"surface %s: the live description must document stored scripts (spec 097 FR-008)", surface)
}
