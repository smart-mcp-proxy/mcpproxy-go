package runtime

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// T025: hand edits racing the core's own writes (research R9).

// editorSave replaces path the way editors do: write a temp file, rename it
// over the path.
func editorSave(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".editor-tmp"
	require.NoError(t, os.WriteFile(tmp, data, 0o600))
	require.NoError(t, os.Rename(tmp, path))
}

func TestPolicyFileReplace_KeepsAnEditorSave(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		name := map[bool]string{false: "exchange", true: "fallback"}[fallback]
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "policy.yaml")
			require.NoError(t, os.WriteFile(path, []byte("A"), 0o600))
			expect := policyFileHash([]byte("A"))

			policyForceFallback = fallback
			policyBeforeReplaceHook = func(p string) { editorSave(t, p, []byte("EDITOR")) }
			t.Cleanup(func() { policyForceFallback, policyBeforeReplaceHook = false, nil })

			res, err := replacePolicyFile(path, []byte("CORE"), expect, time.Now())
			require.NoError(t, err)
			got, _ := os.ReadFile(path)
			assert.Equal(t, "CORE", string(got))
			require.Len(t, res.Conflicts, 1, "the editor's save is never overwritten")
			saved, _ := os.ReadFile(res.Conflicts[0])
			assert.Equal(t, "EDITOR", string(saved))
			// Windows has no atomic exchange: it always takes the fallback.
			exchange := goruntime.GOOS == "linux" || goruntime.GOOS == "darwin"
			assert.Equal(t, !fallback && exchange, res.Exchanged)
		})
	}
}

func TestPolicyFileReplace_FallbackGivesUpUnderContention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.yaml")
	require.NoError(t, os.WriteFile(path, []byte("A"), 0o600))
	policyForceFallback = true
	n := 0
	policyFallbackBetweenHook = func(p string, _ int) {
		n++
		require.NoError(t, os.WriteFile(p, []byte("EDIT"+string(rune('0'+n))), 0o600))
	}
	t.Cleanup(func() { policyForceFallback, policyFallbackBetweenHook = false, nil })

	res, err := replacePolicyFile(path, []byte("CORE"), policyFileHash([]byte("A")), time.Now())
	require.ErrorIs(t, err, errPolicyFileContended)
	got, _ := os.ReadFile(path)
	assert.NotEqual(t, "CORE", string(got), "the editor's latest save stays at the path")
	assert.Len(t, res.Conflicts, policyReplaceRetries-1, "every earlier save is kept")
}

func TestPolicyFunnel_EditorSaveDuringWriteBecomesAConflictFile(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "exchange", true: "fallback"}[fallback], func(t *testing.T) {
			g := newPolicyRig(t, nil)
			policyForceFallback = fallback
			policyBeforeReplaceHook = func(p string) { editorSave(t, p, []byte("# an editor's save\n")) }
			t.Cleanup(func() { policyForceFallback, policyBeforeReplaceHook = false, nil })

			_, err := g.rt.MutatePolicy(context.Background(), funnelActor(), PolicySourceREST, 0,
				func(doc *policy.Document) (ChangeHint, error) {
					doc.Profiles["dev"] = policy.Profile{Servers: []string{"b"}}
					return ChangeHint{}, nil
				})
			require.NoError(t, err)
			h := g.rt.PolicyHealth()
			assert.Equal(t, PolicyStateConflictFile, h.State)
			require.NotEmpty(t, h.ConflictFile)
			saved, err := os.ReadFile(h.ConflictFile)
			require.NoError(t, err)
			assert.Equal(t, "# an editor's save\n", string(saved))
		})
	}
}

func TestPolicyFunnel_UnloadedEditIsLoadedFirstAndTheStaleWriteConflicts(t *testing.T) {
	g := newPolicyRig(t, nil)
	base := g.rt.PolicySnapshot().Revision
	doc, err := cloneDocument(g.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	p := doc.Profiles["ro"]
	p.Servers = []string{"a", "b"}
	doc.Profiles["ro"] = p
	data, err := policy.CanonicalYAML(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(g.policyPath(), data, 0o600))

	_, err = g.rt.MutatePolicy(context.Background(), funnelActor(), PolicySourceREST, base,
		func(doc *policy.Document) (ChangeHint, error) { return ChangeHint{}, nil })
	require.ErrorIs(t, err, ErrPolicyConflict)
	assert.Equal(t, PolicySourceFile, g.revisions()[0].Source, "the edit was loaded first")
}

func TestPolicyStore_ByteOnlyEditMakesARevision(t *testing.T) {
	g := newPolicyRig(t, nil)
	before := g.rt.PolicySnapshot()
	data, err := os.ReadFile(g.policyPath())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(g.policyPath(), append([]byte("# a comment\n"), data...), 0o600))
	require.NoError(t, g.rt.ReloadPolicyFile())
	after := g.rt.PolicySnapshot()
	assert.Greater(t, after.Revision, before.Revision)
	assert.Equal(t, before.Hash, after.Hash, "same canonical document")
}

func TestPolicyWatcher_LoadsASavedEdit(t *testing.T) {
	policyWatchDebounce, policyWatchPollInterval = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { policyWatchDebounce, policyWatchPollInterval = 250*time.Millisecond, 2*time.Second })
	g := newPolicyRig(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	g.rt.startPolicyFileWatcher(ctx)
	before := g.rt.PolicySnapshot().Revision

	doc, err := cloneDocument(g.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	doc.Profiles["dev"] = policy.Profile{Servers: []string{"b"}}
	data, err := policy.CanonicalYAML(doc)
	require.NoError(t, err)
	editorSave(t, g.policyPath(), data)

	inForce := func() bool {
		for _, p := range g.rt.Config().Profiles {
			if p.Name == "dev" {
				return true
			}
		}
		return false
	}
	require.Eventually(t, func() bool { return g.rt.PolicySnapshot().Revision > before && inForce() },
		5*time.Second, 20*time.Millisecond, "the saved edit is loaded and in force")
}
