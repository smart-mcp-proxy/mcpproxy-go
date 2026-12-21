package server

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 149 T084 (FR-021a): GET /policy/rules/{profile}/{id} resolves a rule
// reference from a refusal: source text and line range at the head and at a
// kept revision, `current` says whether the rule is unchanged at the head,
// an unknown revision is revision_not_kept, a scoped caller reads only its
// own profile's rules.
func TestPolicyRuleReference(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	code, out := f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(f.head()), opsBody(denyRuleOp("work-readonly", "d1", "github:delete_repo")), "")
	require.Equal(t, http.StatusOK, code, out)
	made := f.head()

	get := func(path, key string) (int, map[string]any) {
		return f.req(http.MethodGet, path, key, "", nil, "")
	}

	code, out = get("/api/v1/policy/rules/work-readonly/d1", restV3AdminKey)
	require.Equal(t, http.StatusOK, code, out)
	data := dataOf(out)
	assert.Equal(t, true, data["current"])
	assert.EqualValues(t, made, data["revision"])
	assert.Contains(t, data["yaml"], "d1")
	lines := data["lines"].(map[string]any)
	assert.Greater(t, lines["start"], float64(0))
	assert.GreaterOrEqual(t, lines["end"], lines["start"])

	// Another rule changes: d1 at the old revision is still current.
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(f.head()), opsBody(denyRuleOp("work-full", "d2", "x:z")), "")
	require.Equal(t, http.StatusOK, code, out)
	code, out = get(fmt.Sprintf("/api/v1/policy/rules/work-readonly/d1?revision=%d", made), restV3AdminKey)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, true, dataOf(out)["current"], "an unchanged rule at a kept revision is current")
	assert.EqualValues(t, made, dataOf(out)["revision"])

	// d1 itself changes: the old revision's d1 is no longer current.
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(f.head()),
		opsBody(map[string]any{"op": "replace", "profile": "work-readonly", "id": "d1", "rule": map[string]any{"effect": "deny", "tools": []any{"github:delete_branch"}}}), "")
	require.Equal(t, http.StatusOK, code, out)
	code, out = get(fmt.Sprintf("/api/v1/policy/rules/work-readonly/d1?revision=%d", made), restV3AdminKey)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, false, dataOf(out)["current"])
	assert.Contains(t, dataOf(out)["yaml"], "github:delete_repo")

	// A revision that is not kept.
	code, out = get("/api/v1/policy/rules/work-readonly/d1?revision=999999", restV3AdminKey)
	assert.Equal(t, http.StatusNotFound, code, out)
	assert.Equal(t, "revision_not_kept", out["code"])

	// Scoped: its own profile's rule reads; another profile's is absent,
	// exactly like a rule that does not exist.
	key := f.mint("ro-agent", "work-readonly")
	code, out = get("/api/v1/policy/rules/work-readonly/d1", key)
	require.Equal(t, http.StatusOK, code, out)
	codeForeign, foreign := get("/api/v1/policy/rules/work-full/d2", key)
	codeMissing, missing := get("/api/v1/policy/rules/work-readonly/nope", key)
	assert.Equal(t, http.StatusNotFound, codeForeign)
	assert.Equal(t, codeMissing, codeForeign)
	assert.Equal(t, missing["error"], foreign["error"])
}
