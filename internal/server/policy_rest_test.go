package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T051/T052: REST /api/v1/policy over the real runtime and router.

type policyRESTFixture struct {
	*restV3Fixture
}

func newPolicyRESTFixture(t *testing.T, configure func(*config.Config)) *policyRESTFixture {
	t.Helper()
	f := newProfilesV3RESTFixture(t, func(cfg *config.Config) {
		cfg.RequireMCPAuth = true
		if configure != nil {
			configure(cfg)
		}
	})
	f.wireProfiles()
	f.api.SetPolicyService(f.rt)
	return &policyRESTFixture{f}
}

// req drives the router with optional If-Match and a raw or JSON body.
func (f *policyRESTFixture) req(method, path, key string, ifMatch string, body any, contentType string) (int, map[string]any) {
	f.t.Helper()
	var rdr *bytes.Reader
	switch b := body.(type) {
	case nil:
		rdr = bytes.NewReader(nil)
	case string:
		rdr = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		require.NoError(f.t, err)
		rdr = bytes.NewReader(raw)
	}
	r := httptest.NewRequest(method, path, rdr)
	if contentType == "" {
		contentType = "application/json"
	}
	r.Header.Set("Content-Type", contentType)
	if key != "" {
		r.Header.Set("X-API-Key", key)
	}
	if ifMatch != "" {
		r.Header.Set("If-Match", ifMatch)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out == nil {
		out = map[string]any{"_raw": rec.Body.String()}
	}
	return rec.Code, out
}

func (f *policyRESTFixture) head() uint64 { return f.rt.PolicySnapshot().Revision }

func etag(n uint64) string { return fmt.Sprintf("%q", fmt.Sprint(n)) }

func (f *policyRESTFixture) grant(profile string) {
	f.t.Helper()
	doc, err := policydoc.Clone(f.rt.PolicySnapshot().Document)
	require.NoError(f.t, err)
	p := doc.Profiles[profile]
	p.Capabilities = &policydoc.Capabilities{Policy: policydoc.PolicyCapabilityPropose}
	doc.Profiles[profile] = p
	code, out := f.req(http.MethodPut, "/api/v1/policy", restV3AdminKey, etag(f.head()), map[string]any{"document": doc}, "")
	require.Equal(f.t, http.StatusOK, code, out)
}

func opsBody(ops ...map[string]any) map[string]any {
	list := make([]any, 0, len(ops))
	for _, o := range ops {
		list = append(list, o)
	}
	return map[string]any{"ops": list}
}

func TestPolicyREST_ReadAndConditions(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	code, out := f.req(http.MethodGet, "/api/v1/policy", restV3AdminKey, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	data := dataOf(out)
	assert.EqualValues(t, f.head(), data["revision"])
	assert.Contains(t, data["yaml"], "mcpproxy.policy/v1")

	code, _ = f.req(http.MethodGet, "/api/v1/policy/schema", restV3AdminKey, "", nil, "")
	assert.Equal(t, http.StatusOK, code)

	body := opsBody(denyRuleOp("work-full", "d1", "x:y"))
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, "", body, "")
	assert.Equal(t, http.StatusPreconditionRequired, code, out)

	base := f.head()
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(base), body, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, policydoc.LabelNarrowing, dataOf(out)["label"])
	assert.Equal(t, base+1, f.head())

	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(base), opsBody(denyRuleOp("work-full", "d2", "x:z")), "")
	require.Equal(t, http.StatusConflict, code, out)
	assert.Equal(t, "revision_conflict", out["code"])
	assert.EqualValues(t, base+1, out["current_revision"])

	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(f.head()),
		opsBody(map[string]any{"op": "remove", "profile": "work-full", "id": "missing"}), "")
	require.Equal(t, http.StatusUnprocessableEntity, code, out)
	assert.Equal(t, "policy_invalid", out["code"])
	assert.NotEmpty(t, out["errors"])

	// The rule reads back with its lines.
	code, out = f.req(http.MethodGet, "/api/v1/policy/rules/work-full/d1", restV3AdminKey, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Contains(t, dataOf(out)["yaml"], "d1")

	// History, one revision, its diff, rollback.
	code, out = f.req(http.MethodGet, "/api/v1/policy/revisions", restV3AdminKey, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.GreaterOrEqual(t, len(dataOf(out)["revisions"].([]any)), 2)
	code, out = f.req(http.MethodGet, fmt.Sprintf("/api/v1/policy/revisions/%d/diff", base+1), restV3AdminKey, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	code, out = f.req(http.MethodPost, "/api/v1/policy/rollback", restV3AdminKey, etag(f.head()), map[string]any{"to": base}, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, base+2, f.head())
}

func TestPolicyREST_PutYAMLAndInvalid(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	y, err := policydoc.CanonicalYAML(f.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	code, out := f.req(http.MethodPut, "/api/v1/policy", restV3AdminKey, etag(f.head()), string(y), "application/yaml")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, true, dataOf(out)["no_change"])

	code, out = f.req(http.MethodPut, "/api/v1/policy", restV3AdminKey, etag(f.head()), "version: nope\n", "application/yaml")
	require.Equal(t, http.StatusUnprocessableEntity, code, out)
}

func TestPolicyREST_ScopedCallerSeesOnlyItsOwnProfile(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	key := f.mint("ro-agent", "work-readonly")

	code, out := f.req(http.MethodGet, "/api/v1/policy", key, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	data := dataOf(out)
	assert.Equal(t, "work-readonly", data["profile"])
	raw, _ := json.Marshal(data)
	assert.NotContains(t, string(raw), "work-full\":")
	assert.NotContains(t, string(raw), "bindings")

	code, _ = f.req(http.MethodGet, "/api/v1/policy?view=full", key, "", nil, "")
	assert.Equal(t, http.StatusForbidden, code)

	// Revisions are administrator-only.
	code, _ = f.req(http.MethodGet, "/api/v1/policy/revisions", key, "", nil, "")
	assert.Equal(t, http.StatusForbidden, code)

	// Another profile's rule reads as absent.
	base := f.head()
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(base), opsBody(denyRuleOp("work-full", "d1", "x:y")), "")
	require.Equal(t, http.StatusOK, code, out)
	code, _ = f.req(http.MethodGet, "/api/v1/policy/rules/work-full/d1", key, "", nil, "")
	assert.Equal(t, http.StatusNotFound, code)

	// Without the capability it cannot write or validate.
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", key, etag(f.head()), opsBody(denyRuleOp("work-readonly", "d2", "x:y")), "")
	assert.Equal(t, http.StatusForbidden, code, out)
	code, _ = f.req(http.MethodPost, "/api/v1/policy/validate", key, "", opsBody(denyRuleOp("work-readonly", "d2", "x:y")), "")
	assert.Equal(t, http.StatusForbidden, code)
}

func TestPolicyREST_ProposerSeesOnlyItsOwnProposals(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	f.grant("work-readonly")
	k1 := f.mint("p1", "work-readonly")
	k2 := f.mint("p2", "work-readonly")

	// A whole document or another profile's rule is refused.
	code, out := f.req(http.MethodPatch, "/api/v1/policy/rules", k1, etag(f.head()), opsBody(denyRuleOp("work-full", "d1", "x:y")), "")
	assert.Equal(t, http.StatusForbidden, code, out)
	code, out = f.req(http.MethodPut, "/api/v1/policy", k1, etag(f.head()), map[string]any{"document": f.rt.PolicySnapshot().Document}, "")
	assert.Equal(t, http.StatusForbidden, code, out)

	// Narrowing applies.
	base := f.head()
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", k1, etag(base), opsBody(denyRuleOp("work-readonly", "d1", "x:y")), "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, base+1, f.head())

	// Widening is a 202 proposal, nothing changes.
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", k1, etag(f.head()), opsBody(allowRuleOp("work-readonly", "a1", "x:y")), "")
	require.Equal(t, http.StatusAccepted, code, out)
	prop, _ := dataOf(out)["proposal"].(map[string]any)
	id, _ := prop["id"].(string)
	require.NotEmpty(t, id)
	assert.Equal(t, base+1, f.head())

	code, out = f.req(http.MethodGet, "/api/v1/policy/proposals", k1, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Len(t, dataOf(out)["proposals"], 1)
	code, out = f.req(http.MethodGet, "/api/v1/policy/proposals", k2, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Len(t, dataOf(out)["proposals"], 0)
	code, _ = f.req(http.MethodGet, "/api/v1/policy/proposals/"+id, k2, "", nil, "")
	assert.Equal(t, http.StatusNotFound, code)

	// A proposer cannot approve its own proposal.
	code, _ = f.req(http.MethodPost, "/api/v1/policy/proposals/"+id+"/approve", k1, etag(f.head()), nil, "")
	assert.Equal(t, http.StatusForbidden, code)

	// The administrator approves it.
	code, out = f.req(http.MethodPost, "/api/v1/policy/proposals/"+id+"/approve", restV3AdminKey, etag(f.head()), nil, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, base+2, f.head())
}

func TestPolicyREST_GatesBlockWrites(t *testing.T) {
	f := newPolicyRESTFixture(t, func(c *config.Config) { c.ReadOnlyMode = true })
	base := f.head()
	code, out := f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(base), opsBody(denyRuleOp("work-full", "d1", "x:y")), "")
	require.Equal(t, http.StatusForbidden, code, out)
	assert.True(t, strings.Contains(fmt.Sprint(out["error"]), "read-only"), out)
	assert.Equal(t, base, f.head())
}

func TestPolicyREST_EveryAttemptWritesAPolicyChangeRow(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	before := countPolicyRows(t, f)
	base := f.head()
	code, _ := f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(base), opsBody(denyRuleOp("work-full", "d1", "x:y")), "")
	require.Equal(t, http.StatusOK, code)
	code, _ = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(base), opsBody(denyRuleOp("work-full", "d2", "x:y")), "")
	require.Equal(t, http.StatusConflict, code)
	assert.Equal(t, before+2, countPolicyRows(t, f))
}

func countPolicyRows(t *testing.T, f *policyRESTFixture) int {
	t.Helper()
	rows, _, err := f.rt.StorageManager().ListActivities(storage.ActivityFilter{Types: []string{string(storage.ActivityTypePolicyChange)}, Limit: 1000})
	require.NoError(t, err)
	return len(rows)
}

// T058: the Spec 108 doors accept an optional If-Match and report the
// revision in force.
func TestPolicyREST_ExistingDoorsCarryPolicyRevision(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	base := f.head()
	cur := f.profileByNameREST("work-full")
	cur["servers"] = []any{cur["servers"].([]any)[0]}

	code, out := f.req(http.MethodPut, "/api/v1/profiles/work-full", restV3AdminKey, etag(base+7), cur, "")
	require.Equal(t, http.StatusConflict, code, out)
	assert.Equal(t, "revision_conflict", out["code"])
	assert.Equal(t, base, f.head())

	code, out = f.req(http.MethodPut, "/api/v1/profiles/work-full", restV3AdminKey, etag(base), cur, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.EqualValues(t, base+1, out["policy_revision"])

	// Without If-Match it still writes, and reports the revision.
	code, out = f.req(http.MethodPut, "/api/v1/profiles/work-full", restV3AdminKey, "", cur, "")
	require.Equal(t, http.StatusOK, code, out)
	assert.NotNil(t, out["policy_revision"])
}

func (f *policyRESTFixture) profileByNameREST(name string) map[string]any {
	f.t.Helper()
	for _, p := range f.rt.Config().Profiles {
		if p.Name == name {
			raw, err := json.Marshal(p)
			require.NoError(f.t, err)
			out := map[string]any{}
			require.NoError(f.t, json.Unmarshal(raw, &out))
			return out
		}
	}
	f.t.Fatalf("no profile %q", name)
	return nil
}

// T053: one change sent through REST (which the CLI drives) and through the
// MCP policy tool commits the same canonical document, so the same hash.
func TestPolicyDoors_SameChangeSameHash(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	f.proxy.profilesUnclassifiedForTest = false
	base := f.head()
	baseHash := f.rt.PolicySnapshot().Hash
	op := denyRuleOp("work-readonly", "same-hash", "x:y")

	code, out := f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(base), opsBody(op), "")
	require.Equal(t, http.StatusOK, code, out)
	viaREST := f.rt.PolicySnapshot().Hash

	code, out = f.req(http.MethodPost, "/api/v1/policy/rollback", restV3AdminKey, etag(f.head()), map[string]any{"to": base}, "")
	require.Equal(t, http.StatusOK, code, out)
	require.Equal(t, baseHash, f.rt.PolicySnapshot().Hash)

	tool := &policyToolFixture{&profilesToolFixture{f.restV3Fixture}}
	res, isErr, text := tool.callPolicy(apiKeyCtx(), map[string]any{
		"operation": "submit", "base_revision": float64(f.head()), "ops": []any{op},
	})
	require.False(t, isErr, text)
	require.NotNil(t, res["applied"], text)
	viaMCP := f.rt.PolicySnapshot().Hash

	assert.Equal(t, viaREST, viaMCP)
	h, err := policydoc.Hash(f.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	assert.Equal(t, h, viaMCP, "the stored hash is the canonical hash of the document")
}

// T059/T068: explain against a candidate document, with no side effects.
func TestPolicyExplain_CandidateDocument(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	f.proxy.profilesUnclassifiedForTest = false
	head, rows := f.head(), countPolicyRows(t, f)

	explain := func(body map[string]any, key string) (int, map[string]any) {
		return f.req(http.MethodPost, "/api/v1/policy/explain", key, "", body, "")
	}
	code, out := explain(map[string]any{"subject": "profile:work-readonly", "tool": "github:list_issues"}, restV3AdminKey)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, "allowed", dataOf(out)["verdict"])

	cand := clonePolicyDoc(t, f.rt.PolicySnapshot().Document)
	p := cand.Profiles["work-readonly"]
	rules := append(p.RuleList(), policydoc.Rule{ID: "no-list", Effect: policydoc.EffectDeny, Tools: []string{"github:list_issues"}})
	p.Rules = &rules
	cand.Profiles["work-readonly"] = p

	code, out = explain(map[string]any{"subject": "profile:work-readonly", "tool": "github:list_issues", "document": cand}, restV3AdminKey)
	require.Equal(t, http.StatusOK, code, out)
	assert.NotEqual(t, "allowed", dataOf(out)["verdict"], out)

	// The same through the MCP tool.
	f.proxy.SetAdminViews(f.api)
	tool := &policyToolFixture{&profilesToolFixture{f.restV3Fixture}}
	res, isErr, text := tool.callPolicy(apiKeyCtx(), map[string]any{
		"operation": "explain", "subject": "profile:work-readonly", "tool": "github:list_issues", "document": cand,
	})
	require.False(t, isErr, text)
	assert.NotEqual(t, "allowed", res["verdict"], text)

	// An invalid candidate is 422; nothing was written anywhere.
	bad := clonePolicyDoc(t, cand)
	bp := bad.Profiles["work-readonly"]
	bp.MaxTier = "nope"
	bad.Profiles["work-readonly"] = bp
	code, out = explain(map[string]any{"subject": "profile:work-readonly", "tool": "github:list_issues", "document": bad}, restV3AdminKey)
	require.Equal(t, http.StatusUnprocessableEntity, code, out)
	assert.Equal(t, head, f.head())
	assert.Equal(t, rows, countPolicyRows(t, f))
}

func clonePolicyDoc(t *testing.T, d *policydoc.Document) *policydoc.Document {
	t.Helper()
	y, err := policydoc.CanonicalYAML(d)
	require.NoError(t, err)
	out, issues := policydoc.Parse(y)
	require.NotNil(t, out, issues)
	return out
}

// Round-1 review: what a scoped proposer's write returns and records.
func TestPolicyREST_ScopedWriteResponseHoldsNoDocument(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	f.grant("work-readonly")
	key := f.mint("p1", "work-readonly")
	code, out := f.req(http.MethodPatch, "/api/v1/policy/rules", key, etag(f.head()), opsBody(denyRuleOp("work-readonly", "d1", "x:y")), "")
	require.Equal(t, http.StatusOK, code, out)
	raw, _ := json.Marshal(out)
	for _, leak := range []string{"canonical", "yaml", "credential_id", "work-full", "bindings"} {
		assert.NotContains(t, string(raw), leak)
	}
	rev, _ := dataOf(out)["revision"].(map[string]any)
	assert.EqualValues(t, f.head(), rev["id"])
}

func TestPolicyREST_ScopedExplainOfAHiddenToolIsNotFound(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	key := f.mint("ro-agent", "work-readonly")
	explain := func() int {
		code, _ := f.req(http.MethodPost, "/api/v1/policy/explain", key, "", map[string]any{"tool": "github:list_issues"}, "")
		return code
	}
	require.Equal(t, http.StatusOK, explain())
	code, out := f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(f.head()), opsBody(denyRuleOp("work-readonly", "hide", "github:list_issues")), "")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, http.StatusNotFound, explain(), "a denied tool answers like an unknown one")

	// A candidate document is for administrators.
	code, _ = f.req(http.MethodPost, "/api/v1/policy/explain", key, "", map[string]any{"tool": "github:list_issues", "document": f.rt.PolicySnapshot().Document}, "")
	assert.Equal(t, http.StatusForbidden, code)
}

func TestPolicyREST_RefusedAndUnchangedAttemptsWriteRows(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	before := countPolicyRows(t, f)
	// No If-Match: 428 precondition_required, one row.
	code, out := f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, "", opsBody(denyRuleOp("work-full", "d1", "x:y")), "")
	require.Equal(t, http.StatusPreconditionRequired, code, out)
	assert.Equal(t, "precondition_required", out["code"])
	assert.Equal(t, before+1, countPolicyRows(t, f))
	// The document in force again: no_change, one row.
	y, err := policydoc.CanonicalYAML(f.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	code, out = f.req(http.MethodPut, "/api/v1/policy", restV3AdminKey, etag(f.head()), string(y), "application/yaml")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, before+2, countPolicyRows(t, f))
}

func TestPolicyREST_GateRefusalWritesARow(t *testing.T) {
	f := newPolicyRESTFixture(t, func(cfg *config.Config) { cfg.ReadOnlyMode = true })
	before := countPolicyRows(t, f)
	code, _ := f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(f.head()), opsBody(denyRuleOp("work-full", "d1", "x:y")), "")
	require.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, before+1, countPolicyRows(t, f))
}

// Spec 149 T154 (SC-012): a rejected attempt on a Spec 108 door has a
// policy_change row too, also when the door refuses it on a stale or
// malformed If-Match before the write reaches the runtime.
func TestPolicyREST_ExistingDoorRefusalLeavesOneRow(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	base := f.head()
	cur := f.profileByNameREST("work-full")
	cur["servers"] = []any{cur["servers"].([]any)[0]}

	for name, ifMatch := range map[string]string{"stale": etag(base + 7), "malformed": `"abc"`} {
		before := countPolicyRows(t, f)
		code, out := f.req(http.MethodPut, "/api/v1/profiles/work-full", restV3AdminKey, ifMatch, cur, "")
		require.GreaterOrEqual(t, code, 400, "%s: %v", name, out)
		assert.Equal(t, before+1, countPolicyRows(t, f), "%s: one policy_change row for the rejected attempt", name)
		rows, _, err := f.rt.StorageManager().ListActivities(storage.ActivityFilter{Types: []string{string(storage.ActivityTypePolicyChange)}, Limit: 1})
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		assert.Equal(t, storage.PolicyChangeRejected, rows[0].PolicyChange.Outcome, name)
	}
}

func notices(out map[string]any) []any {
	h, _ := dataOf(out)["health"].(map[string]any)
	n, _ := h["notices"].([]any)
	return n
}

func TestPolicyREST_MigrationNoticeAndDismiss(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	key := f.mint("ro-agent", "work-readonly")

	code, out := f.req(http.MethodGet, "/api/v1/policy", restV3AdminKey, "", nil, "")
	require.Equal(t, http.StatusOK, code, out)
	ns := notices(out)
	require.Len(t, ns, 1, out)
	n := ns[0].(map[string]any)
	assert.Equal(t, "policy_migration", n["id"])
	assert.EqualValues(t, 1, n["revision"])
	assert.NotEmpty(t, n["at"])

	// Scoped callers never see notices, on /policy or /status.
	code, out = f.req(http.MethodGet, "/api/v1/policy", key, "", nil, "")
	require.Equal(t, http.StatusOK, code)
	raw, _ := json.Marshal(out)
	assert.NotContains(t, string(raw), "notices")
	code, out = f.req(http.MethodGet, "/api/v1/status", key, "", nil, "")
	require.Equal(t, http.StatusOK, code)
	raw, _ = json.Marshal(out)
	assert.NotContains(t, string(raw), "notices")

	// Dismiss is administrator-only.
	code, _ = f.req(http.MethodPost, "/api/v1/policy/notices/policy_migration/dismiss", key, "", nil, "")
	assert.Equal(t, http.StatusForbidden, code)
	_, out = f.req(http.MethodGet, "/api/v1/policy", restV3AdminKey, "", nil, "")
	require.Len(t, notices(out), 1)

	for i := 0; i < 2; i++ { // idempotent
		code, out = f.req(http.MethodPost, "/api/v1/policy/notices/policy_migration/dismiss", restV3AdminKey, "", nil, "")
		require.Equal(t, http.StatusOK, code, out)
	}
	_, out = f.req(http.MethodGet, "/api/v1/policy", restV3AdminKey, "", nil, "")
	assert.Empty(t, notices(out))

	code, _ = f.req(http.MethodPost, "/api/v1/policy/notices/nope/dismiss", restV3AdminKey, "", nil, "")
	assert.Equal(t, http.StatusNotFound, code)
}
