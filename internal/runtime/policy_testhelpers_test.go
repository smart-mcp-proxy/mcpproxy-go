package runtime

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// editPolicyFile is a hand edit of the policy file (Spec 149: the file owns
// profiles and bindings; an edit of the config's mirrored keys is rewritten):
// the head document is changed by mutate, written to the file and loaded.
func editPolicyFile(t *testing.T, rt *Runtime, mutate func(doc *policy.Document)) {
	t.Helper()
	snap := rt.PolicySnapshot()
	require.True(t, snap.Active, "a policy revision is in force")
	doc, err := cloneDocument(snap.Document)
	require.NoError(t, err)
	mutate(doc)
	data, err := policy.CanonicalYAML(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(rt.policy.path, data, 0o600))
	require.NoError(t, rt.ReloadPolicyFile())
}

// dropPolicyProfile removes a profile and the bindings that name it.
func dropPolicyProfile(name string) func(doc *policy.Document) {
	return func(doc *policy.Document) {
		delete(doc.Profiles, name)
		kept := doc.Bindings[:0:0]
		for _, b := range doc.Bindings {
			if b.Profile != name {
				kept = append(kept, b)
			}
		}
		doc.Bindings = kept
	}
}
