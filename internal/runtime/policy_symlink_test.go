package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// Spec 152 slice 1: the policy file in a repository (FR-001 to FR-003).

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func assertIsLink(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Lstat(path)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink, "%s is still a link", path)
}

func addPolicyProfile(t *testing.T, rt *Runtime, name string, servers ...string) error {
	t.Helper()
	_, err := rt.MutatePolicy(context.Background(), funnelActor(), PolicySourceREST, 0,
		func(doc *policy.Document) (ChangeHint, error) {
			doc.Profiles[name] = policy.Profile{Servers: servers}
			return ChangeHint{}, nil
		})
	return err
}

// linkPolicy moves the rig's policy file into a repository directory and
// leaves a link in its place.
func linkPolicy(t *testing.T, g *policyRig) (target string) {
	t.Helper()
	target = filepath.Join(t.TempDir(), "dot-policy.yaml")
	data, err := os.ReadFile(g.policyPath())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(target, data, 0o600))
	require.NoError(t, os.Remove(g.policyPath()))
	symlinkOrSkip(t, target, g.policyPath())
	return target
}

func TestPolicySymlink_WriteGoesToTheTarget(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "exchange", true: "fallback"}[fallback], func(t *testing.T) {
			g := newPolicyRig(t, nil)
			target := linkPolicy(t, g)
			policyForceFallback = fallback
			t.Cleanup(func() { policyForceFallback = false })

			require.NoError(t, addPolicyProfile(t, g.rt, "dev", "b"))

			assertIsLink(t, g.policyPath())
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Contains(t, string(data), "dev:")
			assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State)

			g.restart()
			assertIsLink(t, g.policyPath())
			assert.Contains(t, g.rt.PolicySnapshot().Document.Profiles, "dev")
		})
	}
}

func TestPolicySymlink_EditorSaveOfTheTargetIsKeptBesideIt(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "exchange", true: "fallback"}[fallback], func(t *testing.T) {
			g := newPolicyRig(t, nil)
			target := linkPolicy(t, g)
			policyForceFallback = fallback
			policyBeforeReplaceHook = func(string) { editorSave(t, target, []byte("# an editor's save\n")) }
			t.Cleanup(func() { policyForceFallback, policyBeforeReplaceHook = false, nil })

			require.NoError(t, addPolicyProfile(t, g.rt, "dev", "b"))

			assertIsLink(t, g.policyPath())
			h := g.rt.PolicyHealth()
			assert.Equal(t, PolicyStateConflictFile, h.State)
			assert.Equal(t, filepath.Dir(target), filepath.Dir(h.ConflictFile), "the conflict file is beside the target")
			saved, err := os.ReadFile(h.ConflictFile)
			require.NoError(t, err)
			assert.Equal(t, "# an editor's save\n", string(saved))
		})
	}
}

func TestPolicySymlink_DanglingLink(t *testing.T) {
	t.Run("the missing target is created", func(t *testing.T) {
		g := newPolicyRig(t, nil)
		target := linkPolicy(t, g)
		require.NoError(t, os.Remove(target))
		require.NoError(t, addPolicyProfile(t, g.rt, "dev", "b"))
		assertIsLink(t, g.policyPath())
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Contains(t, string(data), "dev:")
	})
	t.Run("a missing directory refuses the write", func(t *testing.T) {
		g := newPolicyRig(t, nil)
		require.NoError(t, os.Remove(g.policyPath()))
		missing := filepath.Join(t.TempDir(), "not-cloned")
		symlinkOrSkip(t, filepath.Join(missing, "policy.yaml"), g.policyPath())
		before := g.rt.PolicySnapshot().Revision

		err := addPolicyProfile(t, g.rt, "dev", "b")
		require.Error(t, err)
		assert.Contains(t, err.Error(), missing, "the message names the directory")
		assertIsLink(t, g.policyPath())
		assert.Equal(t, before, g.rt.PolicySnapshot().Revision)
		_, statErr := os.Stat(missing)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "no directory is made")
	})
	t.Run("a rolled back write leaves the link", func(t *testing.T) {
		g := newPolicyRig(t, nil)
		target := linkPolicy(t, g)
		require.NoError(t, os.Remove(target))
		g.rt.policy.testHooks = &policyTestHooks{afterExchange: func() error { return assert.AnError }}
		require.ErrorIs(t, addPolicyProfile(t, g.rt, "dev", "b"), assert.AnError)
		assertIsLink(t, g.policyPath())
		_, statErr := os.Stat(target)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "the created target is removed again")
	})
}

// FR-002: the poll is out of the way, so only the directory watch of the
// target can notice the edit.
func TestPolicySymlink_TargetEditIsNoticedByTheWatch(t *testing.T) {
	setPolicyWatchTimings(20*time.Millisecond, time.Hour)
	t.Cleanup(func() { setPolicyWatchTimings(250*time.Millisecond, 2*time.Second) })
	g := newPolicyRig(t, nil)
	target := linkPolicy(t, g)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	g.rt.startPolicyFileWatcher(ctx)

	edit := func(name string) []byte {
		doc, err := cloneDocument(g.rt.PolicySnapshot().Document)
		require.NoError(t, err)
		doc.Profiles[name] = policy.Profile{Servers: []string{"b"}}
		data, err := policy.CanonicalYAML(doc)
		require.NoError(t, err)
		return data
	}
	loaded := func(name string) func() bool {
		return func() bool { _, ok := g.rt.PolicySnapshot().Document.Profiles[name]; return ok }
	}
	editorSave(t, target, edit("dev"))
	require.Eventually(t, loaded("dev"), 5*time.Second, 20*time.Millisecond)
}

// A link that is pointed elsewhere (noticed by the poll at the latest) moves
// the watch along, through every hop.
func TestPolicySymlink_WatchFollowsARetargetedLink(t *testing.T) {
	home, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	link := filepath.Join(home, "policy.yaml")
	symlinkOrSkip(t, filepath.Join(first, "policy.yaml"), link)
	w, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	names := watchPolicyHops(w, link)
	assert.ElementsMatch(t, []string{home, first}, w.WatchList())
	assert.True(t, names["policy.yaml"])

	mid := filepath.Join(second, "mid.yaml")
	require.NoError(t, os.Symlink("real.yaml", mid))
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(mid, link))
	names = watchPolicyHops(w, link)
	assert.ElementsMatch(t, []string{home, second}, w.WatchList())
	assert.Equal(t, map[string]bool{"policy.yaml": true, "mid.yaml": true, "real.yaml": true}, names)
}

// twoMachines gives two data directories with different policy histories that
// share one mcp_config.json and one policy.yaml through links.
func twoMachines(t *testing.T) (a, b *policyRig, cfgFile, policyFile string) {
	t.Helper()
	a = newPolicyRigAt(t, true, nil)
	// Written unsorted, in an order that is not alphabetical.
	require.NoError(t, addPolicyProfile(t, a.rt, "alpha", "b", "a"))
	a.rt.policyAfterBoot()
	b = newPolicyRigAt(t, true, func(cfg *config.Config) {
		cfg.Profiles = []config.ProfileConfig{{Name: "old", Servers: []string{"b"}}}
	})
	for _, n := range []string{"x", "y", "z"} {
		require.NoError(t, addPolicyProfile(t, b.rt, n, "a"))
	}
	a.stop()
	b.stop()
	require.NotEqual(t, a.rt.PolicySnapshot().Revision, b.rt.PolicySnapshot().Revision)

	repo := t.TempDir()
	cfgFile, policyFile = filepath.Join(repo, "mcp_config.json"), filepath.Join(repo, "policy.yaml")
	require.NoError(t, os.Rename(a.cfgPath, cfgFile))
	require.NoError(t, os.Rename(a.policyPath(), policyFile))
	require.NoError(t, os.Remove(b.cfgPath))
	require.NoError(t, os.Remove(b.policyPath()))
	for _, g := range []*policyRig{a, b} {
		symlinkOrSkip(t, cfgFile, g.cfgPath)
		symlinkOrSkip(t, policyFile, g.policyPath())
	}
	return a, b, cfgFile, policyFile
}

// boot starts the rig and runs the boot steps that touch the policy.
func (g *policyRig) boot() {
	g.t.Helper()
	g.start()
	require.NoError(g.t, g.rt.bootReconcile())
	g.rt.policyAfterBoot()
}

func TestPolicyMirror_TwoMachinesDoNotRewriteTheSharedFiles(t *testing.T) {
	a, b, cfgFile, policyFile := twoMachines(t)
	wantCfg, err := os.ReadFile(cfgFile)
	require.NoError(t, err)
	wantPolicy, err := os.ReadFile(policyFile)
	require.NoError(t, err)

	for round := 0; round < 3; round++ {
		for i, g := range []*policyRig{b, a} {
			name := []string{"b", "a"}[i]
			g.boot()
			assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State, "machine %s round %d", name, round)
			assert.Contains(t, g.rt.PolicySnapshot().Document.Profiles, "alpha")
			require.NoError(t, g.rt.persistPolicyMirror())
			g.stop()
			gotCfg, err := os.ReadFile(cfgFile)
			require.NoError(t, err)
			require.Equal(t, string(wantCfg), string(gotCfg), "machine %s round %d rewrote mcp_config.json", name, round)
			gotPolicy, err := os.ReadFile(policyFile)
			require.NoError(t, err)
			require.Equal(t, string(wantPolicy), string(gotPolicy), "machine %s round %d rewrote policy.yaml", name, round)
		}
	}
	assertIsLink(t, a.policyPath())
	assertIsLink(t, b.policyPath())
}

// The shared config is never written, not even for a moment, while the pulled
// policy waits to be loaded.
func TestPolicyMirror_PulledFilesAreNotRewrittenBeforeTheyLoad(t *testing.T) {
	_, b, cfgFile, _ := twoMachines(t)
	want, err := os.ReadFile(cfgFile)
	require.NoError(t, err)
	b.start()
	got, err := os.ReadFile(cfgFile)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
	_, _, err = b.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.ToolsLimit++
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)
	cfg, err := config.LoadFromFile(cfgFile)
	require.NoError(t, err)
	names := []string{}
	for _, p := range cfg.Profiles {
		names = append(names, p.Name)
	}
	assert.Contains(t, names, "alpha")
	assert.NotContains(t, names, "old")
}

// A pull while the core runs, in either order of the two watchers: nothing is
// reported, and neither file is written over.
func TestPolicyMirror_PullWhileRunning(t *testing.T) {
	t.Run("config first", func(t *testing.T) {
		testPullWhileRunning(t, (*Runtime).ReloadConfiguration, (*Runtime).ReloadPolicyFile)
	})
	t.Run("policy first", func(t *testing.T) {
		testPullWhileRunning(t, (*Runtime).ReloadPolicyFile, (*Runtime).ReloadConfiguration)
	})
}

func testPullWhileRunning(t *testing.T, reloads ...func(*Runtime) error) {
	a, b, cfgFile, policyFile := twoMachines(t)
	b.boot()
	oldCfg, err := os.ReadFile(cfgFile)
	require.NoError(t, err)
	oldPolicy, err := os.ReadFile(policyFile)
	require.NoError(t, err)

	// Machine a's change, made on its own copies.
	for _, p := range []string{a.cfgPath, a.policyPath()} {
		require.NoError(t, os.Remove(p))
	}
	require.NoError(t, os.WriteFile(a.cfgPath, oldCfg, 0o600))
	require.NoError(t, os.WriteFile(a.policyPath(), oldPolicy, 0o600))
	a.boot()
	require.NoError(t, addPolicyProfile(t, a.rt, "beta", "b", "a"))
	_, _, err = a.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.ToolsLimit = 7
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)
	a.stop()
	newCfg, err := os.ReadFile(a.cfgPath)
	require.NoError(t, err)
	newPolicy, err := os.ReadFile(a.policyPath())
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(policyFile, newPolicy, 0o600))
	require.NoError(t, os.WriteFile(cfgFile, newCfg, 0o600))
	b.useHome()
	for _, reload := range reloads {
		require.NoError(t, reload(b.rt))
		assert.Equal(t, PolicyStateOK, b.rt.PolicyHealth().State)
	}
	assert.Equal(t, 7, b.rt.Config().ToolsLimit, "the pulled setting is in force")
	assert.Contains(t, b.rt.PolicySnapshot().Document.Profiles, "beta")
	got, err := os.ReadFile(cfgFile)
	require.NoError(t, err)
	assert.Equal(t, string(newCfg), string(got))
}

// A pulled policy the binding guard or the parser refuses is not in force, so
// its copy in the config goes back to the policy in force.
func TestPolicyMirror_RefusedPullRestoresTheCopyInForce(t *testing.T) {
	_, b, cfgFile, policyFile := twoMachines(t)
	b.start()
	require.NoError(t, os.WriteFile(policyFile, []byte("not: a policy\n"), 0o600))
	b.rt.policyAfterBoot()
	assert.Equal(t, PolicyStateInvalidFile, b.rt.PolicyHealth().State)
	data, err := os.ReadFile(cfgFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"old"`)
	assert.NotContains(t, string(data), `"alpha"`)
}

func TestPolicyMirror_DependsOnContentOnly(t *testing.T) {
	g := newPolicyRig(t, nil)
	g.rt.policyAfterBoot()
	data, err := os.ReadFile(g.cfgPath)
	require.NoError(t, err)
	i := strings.Index(string(data), `"policy_mirror"`)
	require.GreaterOrEqual(t, i, 0)
	block := string(data)[i : i+strings.Index(string(data)[i:], "}")]
	assert.NotContains(t, block, "revision")

	// A marker written by v0.78 is no reason to write the file.
	old := strings.Replace(string(data), `"policy_mirror": {`, `"policy_mirror": {"revision": 41, "hash": "pr1-x",`, 1)
	require.NotEqual(t, string(data), old)
	g.stop()
	require.NoError(t, os.WriteFile(g.cfgPath, []byte(old), 0o600))
	g.boot()
	got, err := os.ReadFile(g.cfgPath)
	require.NoError(t, err)
	assert.Equal(t, old, string(got))
	assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State)
}
