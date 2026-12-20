package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// T024 (SC-005): no broken policy file ever changes a scoped decision. Each
// file of the corpus under internal/policy/testdata/invalid is saved over the
// policy file and reloaded: the reload is refused, the revision in force and
// its projection stay as they were, a covered credential resolves exactly as
// before, and the next write is refused rather than overwriting the edit.
func TestPolicyInvalidFileCorpus_NeverChangesADecision(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "policy", "testdata", "invalid", "*.yaml"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(files), 200, "the corpus holds at least 200 broken files")

	g := newPolicyRig(t, nil)
	unlock := g.rt.LockBindingWrites()
	_, err = g.rt.StorageManager().MintClientCredential("cursor", "mcp_cli_policy_corpus_000000000", funnelKey, auth.ProfileModeLocked, "ro", time.Now().Add(time.Hour))
	require.NoError(t, err)
	unlock()

	before := g.rt.PolicySnapshot()
	require.True(t, before.Active)
	probe := func() *auth.AuthContext {
		return g.rt.ApplyPolicyBinding(&auth.AuthContext{Type: auth.AuthTypeAgent, TokenKind: auth.KindClient,
			ClientID: "cursor", AgentName: "client-cursor", ProfilePin: "ro", ProfileMode: auth.ProfileModeLocked})
	}
	want := probe()

	// The oversized case is generated rather than kept in the corpus.
	big := filepath.Join(t.TempDir(), "oversized.yaml")
	require.NoError(t, os.WriteFile(big, []byte("version: mcpproxy.policy/v1\nprofiles: {}\n#"+strings.Repeat("x", 1<<20)+"\n"), 0o600))
	files = append(files, big)
	require.Equal(t, "ro", want.ProfilePin)

	for _, f := range files {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(g.policyPath(), data, 0o600))
		rerr := g.rt.ReloadPolicyFile()
		name := filepath.Base(f)
		require.Error(t, rerr, name)
		assert.True(t, errors.Is(rerr, ErrPolicyFileInvalid), "%s: %v", name, rerr)

		snap := g.rt.PolicySnapshot()
		assert.Equal(t, before.Revision, snap.Revision, name)
		assert.Equal(t, before.Hash, snap.Hash, name)
		assert.False(t, config.MirrorEdited(g.rt.Config(), before.Profiles, before.AnonymousProfile), name)
		got := probe()
		if got.ProfilePin != storage.PolicyPendingPin {
			assert.Equal(t, want.ProfilePin, got.ProfilePin, name)
			assert.Equal(t, want.ProfileMode, got.ProfileMode, name)
		}
		assert.Equal(t, PolicyStateInvalidFile, g.rt.PolicyHealth().State, name)
	}
}
