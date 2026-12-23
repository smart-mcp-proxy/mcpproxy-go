package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 slice 2 (T022, T023, T029, T030): migration, startup load, hand
// edits, the staged commit and the legacy doors over the policy store.

type policyRig struct {
	t       *testing.T
	dir     string
	cfgPath string
	rt      *Runtime
	stopped bool
	home    string // set: dir is the default data directory of this home
}

// useHome makes the rig's machine the one the process runs on.
func (g *policyRig) useHome() {
	if g.home != "" {
		g.t.Setenv("HOME", g.home)
		g.t.Setenv("USERPROFILE", g.home)
	}
}

func newPolicyRig(t *testing.T, mutate func(cfg *config.Config)) *policyRig {
	t.Helper()
	return newPolicyRigAt(t, false, mutate)
}

// newPolicyRigAt is newPolicyRig; with ownHome the data directory is the
// default one of a home of its own, so the config file does not name it.
func newPolicyRigAt(t *testing.T, ownHome bool, mutate func(cfg *config.Config)) *policyRig {
	t.Helper()
	dir, err := os.MkdirTemp("", "policy-store-*")
	require.NoError(t, err)
	root, home := dir, ""
	t.Cleanup(func() {
		time.Sleep(100 * time.Millisecond)
		_ = os.RemoveAll(root)
	})
	if ownHome {
		home, dir = root, filepath.Join(root, config.DefaultDataDir)
		require.NoError(t, os.Mkdir(dir, 0o700))
	}
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.Listen = "127.0.0.1:9000"
	cfg.Servers = []*config.ServerConfig{{Name: "a", Enabled: true}, {Name: "b", Enabled: true}}
	cfg.Profiles = []config.ProfileConfig{
		{Name: "ro", Servers: []string{"a"}},
		{Name: "full", Servers: []string{"a", "b"}},
	}
	if mutate != nil {
		mutate(cfg)
	}
	rig := &policyRig{t: t, dir: dir, home: home, cfgPath: filepath.Join(dir, "mcp_config.json")}
	rig.useHome()
	require.NoError(t, config.SaveConfig(cfg, rig.cfgPath))
	rig.start()
	t.Cleanup(rig.stop)
	return rig
}

// start (re)starts the runtime from the config file on disk.
func (g *policyRig) start() {
	g.t.Helper()
	g.useHome()
	cfg, err := config.LoadFromFile(g.cfgPath)
	require.NoError(g.t, err)
	rt, err := New(cfg, g.cfgPath, zap.NewNop())
	require.NoError(g.t, err)
	rt.SetBindingGuard(stubGuard{})
	g.rt, g.stopped = rt, false
}

// stop closes the runtime once (Close is not repeatable).
func (g *policyRig) stop() {
	if !g.stopped {
		g.stopped = true
		require.NoError(g.t, g.rt.Close())
	}
}

func (g *policyRig) restart() {
	g.t.Helper()
	g.stop()
	g.start()
}

func (g *policyRig) policyPath() string { return filepath.Join(g.dir, config.DefaultPolicyFileName) }

func (g *policyRig) revisions() []storage.PolicyRevision {
	g.t.Helper()
	revs, err := g.rt.StorageManager().ListPolicyRevisions(100)
	require.NoError(g.t, err)
	return revs
}

func TestPolicyMigration_ConvertsProfilesOnce(t *testing.T) {
	g := newPolicyRig(t, nil)

	data, err := os.ReadFile(g.policyPath())
	require.NoError(t, err, "the migration writes the policy file")
	doc, issues := policy.Parse(data)
	require.NotNil(t, doc, "%v", issues)
	assert.Contains(t, doc.Profiles, "ro")
	assert.Contains(t, doc.Profiles, "full")

	revs := g.revisions()
	require.Len(t, revs, 1)
	assert.Equal(t, PolicySourceMigration, revs[0].Source)
	assert.Equal(t, "initial", revs[0].Label)
	migrated, _, err := g.rt.StorageManager().PolicyMigrated()
	require.NoError(t, err)
	assert.True(t, migrated, "the migration marker is set")

	backups, _ := filepath.Glob(g.cfgPath + policyBackupSuffix + "*.bak")
	assert.Len(t, backups, 1, "the config is backed up before the migration")

	snap := g.rt.PolicySnapshot()
	assert.True(t, snap.Active)
	assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State)

	// A restart loads the same file: no new revision.
	g.restart()
	assert.Len(t, g.revisions(), 1)
	assert.Equal(t, snap.Hash, g.rt.PolicySnapshot().Hash)
}

// #2388: a "*" servers entry matched nothing before the all-servers scope, so
// the migration drops it. That difference is the migration's own, not a hand
// edit of the generated copy.
func TestPolicyMigration_DroppedStarIsNotAHandEdit(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) {
		cfg.Profiles = append(cfg.Profiles, config.ProfileConfig{Name: "star", Servers: []string{"*"}})
	})
	require.Len(t, g.revisions(), 1)
	assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State, "a first migration reports no hand edit")

	g.rt.policyAfterBoot()
	cfg, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	require.NotNil(t, cfg.PolicyMirror, "the generated copy is still written")
	found := false
	for _, p := range cfg.Profiles {
		if p.Name == "star" {
			found = true
			assert.Empty(t, p.Servers, "the copy carries the migrated profile")
		}
	}
	assert.True(t, found, "the migrated profile stays in the copy")
	assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State, "writing the copy reports no hand edit")

	// The next start reads the generated copy: still no hand edit.
	g.restart()
	assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State)
}

// A write publishes the document as written; a restart reads the stored head
// in its canonical (sorted) form. List order has no meaning, so the generated
// copy written before the restart is not a hand edit after it.
func TestPolicyMirror_ListOrderIsNotAHandEdit(t *testing.T) {
	unsorted := func(doc *policy.Document) {
		p := doc.Profiles["ro"]
		p.Servers = []string{"b", "a", "b"}
		p.SwitchableTo = &[]string{"mid", "full"}
		p.Rules = &[]policy.Rule{
			{ID: "z-allow", Effect: policy.EffectAllow, Tools: []string{"b:y", "a:x"}},
			{ID: "a-allow", Effect: policy.EffectAllow, Tools: []string{"b:z"}},
			{ID: "z-deny", Effect: policy.EffectDeny, Tools: []string{"b:w"}},
			{ID: "a-deny", Effect: policy.EffectDeny, Tools: []string{"b:v"}},
		}
		doc.Profiles["ro"] = p
	}
	writes := map[string]func(t *testing.T, g *policyRig){
		"api write": func(t *testing.T, g *policyRig) {
			doc, err := cloneDocument(g.rt.PolicySnapshot().Document)
			require.NoError(t, err)
			unsorted(doc)
			out, err := g.rt.SubmitPolicy(context.Background(), PolicySubmission{Caller: adminCaller(), Door: PolicySourceREST, Base: headRev(g), Document: doc})
			require.NoError(t, err)
			require.Nil(t, out.Proposal)
		},
		"hand edit of the policy file": func(t *testing.T, g *policyRig) {
			editPolicyFile(t, g.rt, unsorted)
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			g := newPolicyRig(t, func(cfg *config.Config) {
				cfg.Profiles = append(cfg.Profiles, config.ProfileConfig{Name: "mid", Servers: []string{"a"}})
			})
			write(t, g)
			copyOf := func() []config.ProfileConfig {
				cfg, err := config.LoadFromFile(g.cfgPath)
				require.NoError(t, err)
				return cfg.Profiles
			}
			written := copyOf()

			g.restart()
			g.rt.policyAfterBoot()
			assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State)
			assert.Equal(t, written, copyOf(), "the copy is not rewritten")

			// A real edit of the copy is still reported.
			cfg, err := config.LoadFromFile(g.cfgPath)
			require.NoError(t, err)
			for i := range cfg.Profiles {
				if cfg.Profiles[i].Name == "ro" {
					cfg.Profiles[i].Servers = []string{"a"}
				}
			}
			require.NoError(t, config.SaveConfig(cfg, g.cfgPath))
			g.restart()
			assert.Equal(t, PolicyStateMirrorEdited, g.rt.PolicyHealth().State)
		})
	}
}

// A conditional deny is wider in the running projection than in the generated
// copy, so a reordering of the projection pasted into the file is an edit.
func TestPolicyMirror_ReorderedProjectionIsStillReported(t *testing.T) {
	g := newPolicyRig(t, nil)
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		doc.Requires = append(doc.Requires, policy.FeatureArgs)
		p := doc.Profiles["full"]
		p.Rules = &[]policy.Rule{{ID: "d", Effect: policy.EffectDeny, Tools: []string{"b:x"},
			Args: map[string]policy.Matcher{"repo": {Glob: strPtr("acme/*")}}}}
		doc.Profiles["full"] = p
	})

	cfg, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	cfg.Profiles = cloneProfileList(g.rt.PolicySnapshot().Profiles)
	for i := range cfg.Profiles {
		slices.Reverse(cfg.Profiles[i].Servers)
	}
	cfg.AnonymousProfile = g.rt.PolicySnapshot().AnonymousProfile
	require.NoError(t, config.SaveConfig(cfg, g.cfgPath))
	require.NoError(t, g.rt.ReloadConfiguration())

	assert.Equal(t, PolicyStateMirrorEdited, g.rt.PolicyHealth().State)
}

func TestPolicyMigration_NothingToMigrateWritesNoFile(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) { cfg.Profiles = nil })
	_, err := os.Stat(g.policyPath())
	assert.True(t, errors.Is(err, os.ErrNotExist), "no profiles, no bindings: no policy file")
	assert.False(t, g.rt.PolicySnapshot().Active)
	assert.Equal(t, PolicyStateNoPolicy, g.rt.PolicyHealth().State)
	assert.Empty(t, g.revisions())
}

func TestPolicyMigration_FirstProfileWriteCreatesThePolicy(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) { cfg.Profiles = nil })
	_, _, err := g.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.Profiles = append(d.Profiles, config.ProfileConfig{Name: "ro", Servers: []string{"a"}})
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)
	assert.True(t, g.rt.PolicySnapshot().Active)
	_, err = os.Stat(g.policyPath())
	assert.NoError(t, err)
}

func TestPolicyMigration_MirrorMarkerInConfig(t *testing.T) {
	g := newPolicyRig(t, nil)
	g.rt.policyAfterBoot()
	cfg, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	require.NotNil(t, cfg.PolicyMirror, "the config file carries the mirror marker")
	assert.Equal(t, config.NewPolicyMirror(), cfg.PolicyMirror, "nothing counted per database (Spec 152 FR-003)")
	assert.Len(t, cfg.Profiles, 2, "the mirror keeps the Spec 108 keys for older binaries")
}

func TestPolicyStore_HandEditIsLoadedAsARevision(t *testing.T) {
	g := newPolicyRig(t, nil)
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		p := doc.Profiles["ro"]
		p.Servers = []string{"a", "b"}
		doc.Profiles["ro"] = p
	})
	revs := g.revisions()
	require.Len(t, revs, 2)
	assert.Equal(t, PolicySourceFile, revs[0].Source)
	for _, p := range g.rt.Config().Profiles {
		if p.Name == "ro" {
			assert.Equal(t, []string{"a", "b"}, p.Servers, "the edit is in force")
		}
	}
}

func TestPolicyStore_InvalidEditKeepsRevisionAndRefusesWrites(t *testing.T) {
	g := newPolicyRig(t, nil)
	before := g.rt.PolicySnapshot()
	require.NoError(t, os.WriteFile(g.policyPath(), []byte("version: mcpproxy.policy/v1\nprofiles: [oops\n"), 0o600))
	err := g.rt.ReloadPolicyFile()
	require.ErrorIs(t, err, ErrPolicyFileInvalid)
	assert.Equal(t, PolicyStateInvalidFile, g.rt.PolicyHealth().State)
	assert.Equal(t, before.Revision, g.rt.PolicySnapshot().Revision, "the previous revision stays in force")

	_, _, err = g.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.Profiles = append(d.Profiles, config.ProfileConfig{Name: "x", Servers: []string{"a"}})
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.ErrorIs(t, err, ErrPolicyFileInvalid, "an unloaded invalid edit is never overwritten")
	data, _ := os.ReadFile(g.policyPath())
	assert.Contains(t, string(data), "[oops", "the edit is still on disk")

	// Restart with the invalid file: the stored head stays in force.
	g.restart()
	assert.Equal(t, before.Revision, g.rt.PolicySnapshot().Revision)
	assert.Equal(t, PolicyStateInvalidFile, g.rt.PolicyHealth().State)
}

func TestPolicyStore_InvalidFileWithoutRevisionRefusesScopedCallers(t *testing.T) {
	dir, err := os.MkdirTemp("", "policy-refuse-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.DefaultPolicyFileName), []byte("not: [valid"), 0o600))
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.Listen = "127.0.0.1:9000"
	rt, err := New(cfg, filepath.Join(dir, "mcp_config.json"), zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	assert.True(t, rt.PolicySnapshot().Refuse)
	ac := rt.ApplyPolicyBinding(&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot"})
	assert.Equal(t, storage.PolicyPendingPin, ac.ProfilePin, "FR-027: scoped callers are refused")
	admin := &auth.AuthContext{Type: auth.AuthTypeAdmin}
	assert.Same(t, admin, rt.ApplyPolicyBinding(admin), "administrators connect")
}

func TestPolicyStore_MissingFileKeepsHeadAndNextWriteRecreates(t *testing.T) {
	g := newPolicyRig(t, nil)
	require.NoError(t, os.Remove(g.policyPath()))
	g.restart()
	assert.True(t, g.rt.PolicySnapshot().Active)
	assert.Equal(t, PolicyStateInvalidFile, g.rt.PolicyHealth().State)
	_, _, err := g.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.Profiles = append(d.Profiles, config.ProfileConfig{Name: "x", Servers: []string{"a"}})
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)
	_, err = os.Stat(g.policyPath())
	assert.NoError(t, err)
	assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State)
}

func TestPolicyStore_MirrorEditIsRewritten(t *testing.T) {
	g := newPolicyRig(t, nil)
	cfg, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	cfg.Profiles = append(cfg.Profiles, config.ProfileConfig{Name: "sneaky", Servers: []string{"a", "b"}})
	require.NoError(t, config.SaveConfig(cfg, g.cfgPath))
	require.NoError(t, g.rt.ReloadConfiguration())

	for _, p := range g.rt.Config().Profiles {
		assert.NotEqual(t, "sneaky", p.Name, "an edit of the mirror never takes effect")
	}
	assert.Equal(t, PolicyStateMirrorEdited, g.rt.PolicyHealth().State)
	disk, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	for _, p := range disk.Profiles {
		assert.NotEqual(t, "sneaky", p.Name, "the mirror is rewritten")
	}
}

func TestPolicyStore_ServerRenameFoldsIntoPolicy(t *testing.T) {
	g := newPolicyRig(t, nil)
	_, err := g.rt.Commit("rename_server", func(tx *CommitTx) error {
		return tx.MutateGlobal(func(c *config.Config) error {
			for i := range c.Profiles {
				for j, s := range c.Profiles[i].Servers {
					if s == "b" {
						c.Profiles[i].Servers[j] = "b2"
					}
				}
			}
			return nil
		})
	})
	require.NoError(t, err)
	doc := g.rt.PolicySnapshot().Document
	assert.Contains(t, doc.Profiles["full"].Servers, "b2", "a runtime profile rewrite becomes a revision")
	assert.Equal(t, PolicySourceConfig, g.revisions()[0].Source)
}

// T029: crash injection at each staged-commit step leaves the previous
// policy in force, the file as it was and the stored pins as they were.
func TestPolicyFunnel_FailureAtEachStepRollsBack(t *testing.T) {
	steps := map[string]func(h *policyTestHooks, err error){
		"after_stage":         func(h *policyTestHooks, err error) { h.afterStage = func() error { return err } },
		"after_closed_mirror": func(h *policyTestHooks, err error) { h.afterClosedMirror = func() error { return err } },
		"after_exchange":      func(h *policyTestHooks, err error) { h.afterExchange = func() error { return err } },
	}
	for name, arm := range steps {
		t.Run(name, func(t *testing.T) {
			g := newPolicyRig(t, nil)
			_, err := g.rt.StorageManager().MintClientCredential("cursor", "mcp_cli_policy_rollback_00000000", funnelKey, auth.ProfileModeLocked, "ro", time.Now().Add(time.Hour))
			require.NoError(t, err)
			g.rt.policyAfterBoot() // sync the new binding into the document
			before := g.rt.PolicySnapshot()
			fileBefore, err := os.ReadFile(g.policyPath())
			require.NoError(t, err)

			hooks := &policyTestHooks{}
			arm(hooks, errors.New("injected"))
			g.rt.policy.testHooks = hooks
			_, err = g.rt.MutatePolicy(context.Background(), funnelActor(), PolicySourceREST, 0,
				func(doc *policy.Document) (ChangeHint, error) {
					for i := range doc.Bindings {
						if doc.Bindings[i].Subject.Client == "cursor" {
							doc.Bindings[i].Profile = "full"
						}
					}
					return ChangeHint{}, nil
				})
			require.ErrorContains(t, err, "injected")
			g.rt.policy.testHooks = nil

			assert.Equal(t, before.Revision, g.rt.PolicySnapshot().Revision)
			fileAfter, err := os.ReadFile(g.policyPath())
			require.NoError(t, err)
			assert.Equal(t, string(fileBefore), string(fileAfter), "the file is put back")
			pin, mode, found, err := g.rt.StorageManager().CurrentClientBinding("cursor")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, "ro", pin, "the stored pin is restored")
			assert.Equal(t, auth.ProfileModeLocked, mode)
			p, err := g.rt.StorageManager().GetPolicyPending()
			require.NoError(t, err)
			assert.Nil(t, p, "nothing is left staged")
		})
	}
}

// A crash between the file exchange and the commit is rolled forward at the
// next start (the file holds the staged bytes); before the exchange it is
// rolled back.
func TestPolicyStore_RecoversInterruptedWrite(t *testing.T) {
	for _, forward := range []bool{true, false} {
		t.Run(map[bool]string{true: "roll_forward", false: "roll_back"}[forward], func(t *testing.T) {
			g := newPolicyRig(t, nil)
			head := g.rt.PolicySnapshot()
			doc, err := cloneDocument(head.Document)
			require.NoError(t, err)
			p := doc.Profiles["ro"]
			p.Servers = []string{"a", "b"}
			doc.Profiles["ro"] = p
			yaml, err := policy.CanonicalYAML(doc)
			require.NoError(t, err)
			canonical, err := policy.CanonicalJSON(doc)
			require.NoError(t, err)
			hash, err := policy.Hash(doc)
			require.NoError(t, err)
			_, err = g.rt.StorageManager().StagePolicyRevision(&storage.PolicyPending{Revision: storage.PolicyRevision{
				Hash: hash, Time: time.Now(), Source: PolicySourceREST, Canonical: canonical, YAML: yaml,
				FileHash: policyFileHash(yaml),
			}})
			require.NoError(t, err)
			if forward {
				require.NoError(t, os.WriteFile(g.policyPath(), yaml, 0o600))
			}
			g.restart()
			pend, err := g.rt.StorageManager().GetPolicyPending()
			require.NoError(t, err)
			assert.Nil(t, pend)
			if forward {
				assert.Equal(t, hash, g.rt.PolicySnapshot().Hash, "rolled forward")
			} else {
				assert.Equal(t, head.Hash, g.rt.PolicySnapshot().Hash, "rolled back")
			}
		})
	}
}

// T030: the Spec 108 doors keep their contracts and make revisions.
func TestPolicyLegacyDoors_ProfileWritesBecomeRevisions(t *testing.T) {
	g := newPolicyRig(t, nil)
	svc := g.rt.ProfilesService()
	ctx := context.Background()
	_, err := svc.Create(ctx, funnelActor(), config.ProfileConfig{Name: "dev", Servers: []string{"b"}})
	require.NoError(t, err)
	revs := g.revisions()
	require.GreaterOrEqual(t, len(revs), 2)
	assert.Equal(t, PolicySourceREST, revs[0].Source)
	assert.Contains(t, g.rt.PolicySnapshot().Document.Profiles, "dev")

	data, err := os.ReadFile(g.policyPath())
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(data), "dev:"), "the file has the new profile")
}

func TestPolicyBindings_MintedPinIsSyncedIntoTheDocument(t *testing.T) {
	g := newPolicyRig(t, nil)
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	unlock := g.rt.LockBindingWrites()
	require.NoError(t, g.rt.StorageManager().CreateAgentToken(auth.AgentToken{
		Name: "bot", AllowedServers: []string{"*"}, Permissions: []string{auth.PermRead},
		ExpiresAt: time.Now().Add(time.Hour), ProfilePin: "ro",
	}, raw, funnelKey))
	unlock() // the binding sync runs before the lock is released

	b := g.rt.PolicySnapshot().Compiled.Bindings[policy.SubjectKey("token:bot")]
	assert.Equal(t, "ro", b.Profile)
	assert.Equal(t, PolicySourceCredential, g.revisions()[0].Source)

	ac := g.rt.ApplyPolicyBinding(&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot", ProfilePin: "ro"})
	assert.Equal(t, "ro", ac.ProfilePin, "a record that agrees with the document keeps its pin")
	assert.Equal(t, g.rt.PolicySnapshot().Revision, ac.PolicyRevision)

	ac = g.rt.ApplyPolicyBinding(&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot", ProfilePin: "full"})
	assert.Equal(t, storage.PolicyPendingPin, ac.ProfilePin, "a disagreement resolves to deny-all")
}

// The sentinel pin a disagreement resolves to must never name a profile: it
// resolves deny-all as a dangling pin does (Spec 108 FR-020).
func TestPolicyPendingPinIsNeverAProfileName(t *testing.T) {
	assert.False(t, config.IsValidProfileSlug(storage.PolicyPendingPin))
}

func TestPolicyMigration_RecordsNoticeOnce(t *testing.T) {
	g := newPolicyRig(t, nil)

	notices := g.rt.PolicyHealth().Notices
	require.Len(t, notices, 1)
	n := notices[0]
	assert.Equal(t, "policy_migration", n.ID)
	assert.Equal(t, g.revisions()[0].ID, n.Revision)
	backups, _ := filepath.Glob(g.cfgPath + policyBackupSuffix + "*.bak")
	require.Len(t, backups, 1)
	assert.Equal(t, backups[0], n.Backup)
	assert.False(t, n.At.IsZero())

	// A restart does not invent a second one; dismissal sticks.
	found, err := g.rt.DismissPolicyNotice("policy_migration")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Empty(t, g.rt.PolicyHealth().Notices, "dismissed notices are not reported")
	g.restart()
	assert.Empty(t, g.rt.PolicyHealth().Notices)

	found, err = g.rt.DismissPolicyNotice("nope")
	require.NoError(t, err)
	assert.False(t, found)
}

func TestPolicyMigration_NothingMigratedNoNotice(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) { cfg.Profiles = nil })
	assert.Empty(t, g.rt.PolicyHealth().Notices)
}
