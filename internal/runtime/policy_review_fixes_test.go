package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Regression tests for the slice-2 cross-review round 1.

func mintPinned(t *testing.T, rt *Runtime, name, pin string) {
	t.Helper()
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	unlock := rt.LockBindingWrites()
	require.NoError(t, rt.StorageManager().CreateAgentToken(auth.AgentToken{
		Name: name, AllowedServers: []string{"*"}, Permissions: []string{auth.PermRead},
		ExpiresAt: time.Now().Add(time.Hour), ProfilePin: pin,
	}, raw, funnelKey))
	unlock()
}

func storedPin(t *testing.T, rt *Runtime, name string) string {
	t.Helper()
	tok, err := rt.StorageManager().GetAgentTokenByName(name)
	require.NoError(t, err)
	require.NotNil(t, tok)
	return tok.ProfilePin
}

// Force-deleting a profile leaves its credentials pinned to the missing
// profile (deny-all, Spec 108), never unpinned.
func TestPolicyReview_ForceDeleteKeepsDanglingBinding(t *testing.T) {
	g := newPolicyRig(t, nil)
	mintPinned(t, g.rt, "bot", "ro")
	_, err := g.rt.ProfilesService().Delete(context.Background(), funnelActor(), "ro", "", true)
	require.NoError(t, err)
	assert.NotContains(t, g.rt.PolicySnapshot().Document.Profiles, "ro")
	assert.Equal(t, "ro", g.rt.PolicySnapshot().Compiled.Bindings[policy.SubjectKey("token:bot")].Profile,
		"the binding stays, dangling")
	assert.Equal(t, "ro", storedPin(t, g.rt, "bot"), "the stored pin is not cleared")
	ac := g.rt.ApplyPolicyBinding(&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot", ProfilePin: "ro"})
	assert.Equal(t, "ro", ac.ProfilePin, "the credential resolves to the missing profile")
}

// A legacy edit that does not touch a profile's tool rules keeps the
// document's rule ids and descriptions.
func TestPolicyReview_LegacyEditKeepsRuleMetadata(t *testing.T) {
	g := newPolicyRig(t, nil)
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		p := doc.Profiles["ro"]
		rules := []policy.Rule{{ID: "deny-export", Effect: policy.EffectDeny, Description: "no exports", Tools: []string{"a:export"}}}
		p.Rules = &rules
		doc.Profiles["ro"] = p
	})
	var cur config.ProfileConfig
	for _, p := range g.rt.Config().Profiles {
		if p.Name == "ro" {
			cur = p
		}
	}
	cur.Title = "Read only"
	_, err := g.rt.ProfilesService().Update(context.Background(), funnelActor(), "ro", cur)
	require.NoError(t, err)
	p := g.rt.PolicySnapshot().Document.Profiles["ro"]
	assert.Equal(t, "Read only", p.Title)
	require.NotNil(t, p.Rules)
	require.Len(t, *p.Rules, 1)
	assert.Equal(t, "deny-export", (*p.Rules)[0].ID)
	assert.Equal(t, "no exports", (*p.Rules)[0].Description)
}

// The binding sync loads an unloaded hand edit first and must not put back
// the pin that edit changed.
func TestPolicyReview_SyncDoesNotUndoAnUnloadedEdit(t *testing.T) {
	g := newPolicyRig(t, nil)
	mintPinned(t, g.rt, "bot", "full")
	doc, err := cloneDocument(g.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	for i, b := range doc.Bindings {
		if b.Subject.Token == "bot" {
			doc.Bindings[i].Profile = "ro"
		}
	}
	data, err := policy.CanonicalYAML(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(g.policyPath(), data, 0o600)) // not reloaded yet

	mintPinned(t, g.rt, "other", "full") // its sync loads the edit first
	assert.Equal(t, "ro", g.rt.PolicySnapshot().Compiled.Bindings[policy.SubjectKey("token:bot")].Profile)
	assert.Equal(t, "ro", storedPin(t, g.rt, "bot"))
	assert.Equal(t, "full", g.rt.PolicySnapshot().Compiled.Bindings[policy.SubjectKey("token:other")].Profile)
}

// A document binding for a credential that does not exist yet is kept when
// that credential is created without a profile: it takes the binding.
func TestPolicyReview_NewCredentialTakesTheDocumentBinding(t *testing.T) {
	g := newPolicyRig(t, nil)
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		doc.Bindings = append(doc.Bindings, policy.Binding{Subject: policy.Subject{Token: "later"}, Profile: "ro"})
	})
	mintPinned(t, g.rt, "later", "")
	assert.Equal(t, "ro", g.rt.PolicySnapshot().Compiled.Bindings[policy.SubjectKey("token:later")].Profile)
	assert.Equal(t, "ro", storedPin(t, g.rt, "later"))

	// An explicit profile chosen at creation is kept and written to the document.
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		doc.Bindings = append(doc.Bindings, policy.Binding{Subject: policy.Subject{Token: "chosen"}, Profile: "ro"})
	})
	mintPinned(t, g.rt, "chosen", "full")
	assert.Equal(t, "full", g.rt.PolicySnapshot().Compiled.Bindings[policy.SubjectKey("token:chosen")].Profile)
}

// An edit found at startup goes through the binding guard like a live reload.
func TestPolicyReview_StartupEditRunsTheBindingGuard(t *testing.T) {
	g := newPolicyRig(t, nil)
	head := g.rt.PolicySnapshot().Revision
	require.NoError(t, g.rt.Close())
	doc, err := cloneDocument(mustHeadDoc(t, g))
	require.NoError(t, err)
	p := doc.Profiles["ro"]
	p.Servers = []string{"a", "b"}
	doc.Profiles["ro"] = p
	data, err := policy.CanonicalYAML(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(g.policyPath(), data, 0o600))

	g.start()
	assert.Equal(t, head, g.rt.PolicySnapshot().Revision, "the head stays until the guarded load")
	g.rt.SetBindingGuard(stubGuard{refuse: &BindingGuardError{Bindings: []BindingRef{{TokenName: "x", Profile: "ro"}}}})
	g.rt.policyAfterBoot()
	assert.Equal(t, head, g.rt.PolicySnapshot().Revision, "the guard refused the edit")
	assert.Equal(t, PolicyStateInvalidFile, g.rt.PolicyHealth().State)

	g.restart()
	g.rt.policyAfterBoot()
	assert.Greater(t, g.rt.PolicySnapshot().Revision, head, "without a refusal the edit is loaded")
}

func mustHeadDoc(t *testing.T, g *policyRig) *policy.Document {
	t.Helper()
	cfg, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	_ = cfg
	data, err := os.ReadFile(g.policyPath())
	require.NoError(t, err)
	doc, err := loadDocument(data)
	require.NoError(t, err)
	return doc
}

// A malformed first file found while running (no revision) refuses scoped
// callers (FR-027); removing it returns to no policy.
func TestPolicyReview_FirstInvalidFileAtRuntimeRefuses(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) { cfg.Profiles = nil })
	require.False(t, g.rt.PolicySnapshot().Active)
	require.NoError(t, os.WriteFile(g.policyPath(), []byte("not: [valid"), 0o600))
	require.ErrorIs(t, g.rt.ReloadPolicyFile(), ErrPolicyFileInvalid)
	ac := g.rt.ApplyPolicyBinding(&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot"})
	assert.Equal(t, storage.PolicyPendingPin, ac.ProfilePin)

	require.NoError(t, os.Remove(g.policyPath()))
	require.NoError(t, g.rt.ReloadPolicyFile())
	assert.False(t, g.rt.PolicySnapshot().Refuse)
	ac = g.rt.ApplyPolicyBinding(&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot"})
	assert.Equal(t, "", ac.ProfilePin)
}

// A displaced file that cannot be read is kept as a conflict file, never
// deleted unread.
func TestPolicyReview_UnreadableDisplacedFileIsKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.yaml")
	aside := filepath.Join(dir, "aside")
	require.NoError(t, os.WriteFile(aside, []byte("editor save"), 0o000))
	var res replaceResult
	require.NoError(t, keepAside(aside, path, "whatever", time.Now(), &res))
	require.Len(t, res.Conflicts, 1)
	_, err := os.Stat(res.Conflicts[0])
	assert.NoError(t, err)
}

// A request that turns require_mcp_auth on and clears anonymous_profile
// commits the authentication change first, and reports both fields.
func TestPolicyReview_AuthOnCommitsBeforeAnonymousIsCleared(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) {
		cfg.RequireMCPAuth = false
		cfg.AnonymousProfile = "ro"
	})
	var sawAuthOff bool
	g.rt.policy.testHooks = &policyTestHooks{afterStage: func() error {
		if !g.rt.Config().RequireMCPAuth {
			sawAuthOff = true
		}
		return nil
	}}
	t.Cleanup(func() { g.rt.policy.testHooks = nil })
	res, _, err := g.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.RequireMCPAuth = true
		d.AnonymousProfile = ""
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)
	assert.False(t, sawAuthOff, "the anonymous profile is never cleared while authentication is off")
	assert.True(t, g.rt.Config().RequireMCPAuth)
	assert.Equal(t, "", g.rt.Config().AnonymousProfile)
	assert.Contains(t, res.ChangedFields, "anonymous_profile")
}

// Round 2: a request whose policy half is refused applies nothing.
func TestPolicyReview_RefusedPolicyHalfAppliesNothing(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) { cfg.RequireMCPAuth = false })
	_, _, err := g.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.RequireMCPAuth = true
		d.Profiles = append(d.Profiles, config.ProfileConfig{Name: "Bad Name", Servers: []string{"a"}})
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.Error(t, err)
	assert.False(t, g.rt.Config().RequireMCPAuth, "the authentication change is not applied either")
}

// Round 2: changing one tool rule keeps the ids of the unchanged ones.
func TestPolicyReview_ChangedToolRulesKeepUnchangedRuleIDs(t *testing.T) {
	g := newPolicyRig(t, nil)
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		p := doc.Profiles["ro"]
		rules := []policy.Rule{{ID: "deny-export", Effect: policy.EffectDeny, Description: "no exports", Tools: []string{"a:export"}}}
		p.Rules = &rules
		doc.Profiles["ro"] = p
	})
	var cur config.ProfileConfig
	for _, p := range g.rt.Config().Profiles {
		if p.Name == "ro" {
			cur = p
		}
	}
	require.NotNil(t, cur.Tools)
	tools := *cur.Tools // a copy: cur.Tools points into the live config
	cur.Tools = &tools
	cur.Tools.Deny = append(cur.Tools.Deny, "a:wipe")
	_, err := g.rt.ProfilesService().Update(context.Background(), funnelActor(), "ro", cur)
	require.NoError(t, err)
	p := g.rt.PolicySnapshot().Document.Profiles["ro"]
	require.NotNil(t, p.Rules)
	var ids []string
	for _, r := range *p.Rules {
		ids = append(ids, r.ID)
	}
	assert.Contains(t, ids, "deny-export", "the unchanged rule keeps its id")
}

// Round 2: a rejected first file restored after a removal refuses again.
func TestPolicyReview_RestoredRejectedFileRefusesAgain(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) { cfg.Profiles = nil })
	bad := []byte("not: [valid")
	require.NoError(t, os.WriteFile(g.policyPath(), bad, 0o600))
	require.Error(t, g.rt.ReloadPolicyFile())
	require.NoError(t, os.Remove(g.policyPath()))
	require.NoError(t, g.rt.ReloadPolicyFile())
	require.False(t, g.rt.PolicySnapshot().Refuse)
	require.NoError(t, os.WriteFile(g.policyPath(), bad, 0o600))
	require.Error(t, g.rt.ReloadPolicyFile())
	assert.True(t, g.rt.PolicySnapshot().Refuse)
	assert.Equal(t, PolicyStateInvalidFile, g.rt.PolicyHealth().State, "and reports why")
	assert.NotEmpty(t, g.rt.PolicyHealth().Error)
}

// Round 2: a record whose pin is cleared removes its document binding.
func TestPolicyReview_ClearedPinRemovesTheBinding(t *testing.T) {
	creds := []policy.CredentialBinding{{Kind: policy.SubjectKindClient, Name: "cursor", Profile: "", Mode: auth.ProfileModeSwitchable}}
	live := map[policy.SubjectKey]bool{policy.SubjectKey("client:cursor"): true}
	doc := &policy.Document{Version: policy.Version, Profiles: map[string]policy.Profile{"ro": {Servers: []string{"a"}}},
		Bindings: []policy.Binding{{Subject: policy.Subject{Client: "cursor"}, Profile: "ro", Mode: auth.ProfileModeLocked}}}
	out, changed := syncedDocument(doc, creds, live)
	require.True(t, changed)
	assert.Empty(t, out.Bindings)
}

// Round 3: a generated rule id never collides with a kept one.
func TestPolicyReview_PrependedRuleGetsAFreeID(t *testing.T) {
	g := newPolicyRig(t, nil)
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		p := doc.Profiles["ro"]
		rules := []policy.Rule{{ID: "deny-1", Effect: policy.EffectDeny, Description: "no exports", Tools: []string{"a:export"}}}
		p.Rules = &rules
		doc.Profiles["ro"] = p
	})
	var cur config.ProfileConfig
	for _, p := range g.rt.Config().Profiles {
		if p.Name == "ro" {
			cur = p
		}
	}
	require.NotNil(t, cur.Tools)
	tools := *cur.Tools // a copy: cur.Tools points into the live config
	cur.Tools = &tools
	cur.Tools.Deny = append([]string{"a:wipe"}, cur.Tools.Deny...)
	_, err := g.rt.ProfilesService().Update(context.Background(), funnelActor(), "ro", cur)
	require.NoError(t, err)
	p := g.rt.PolicySnapshot().Document.Profiles["ro"]
	require.NotNil(t, p.Rules)
	ids := map[string]string{}
	for _, r := range *p.Rules {
		require.NotContains(t, ids, r.ID, "rule ids stay unique")
		ids[r.ID] = r.Tools[0]
	}
	assert.Equal(t, "a:export", ids["deny-1"], "the unchanged rule keeps its id")
}

// Round 3: delete with reassign keeps the destination's own rule metadata.
func TestPolicyReview_ReassignKeepsDestinationMetadata(t *testing.T) {
	g := newPolicyRig(t, nil)
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		for name, id := range map[string]string{"ro": "ro-deny", "full": "full-deny"} {
			p := doc.Profiles[name]
			rules := []policy.Rule{{ID: id, Effect: policy.EffectDeny, Description: name, Tools: []string{"a:export"}}}
			p.Rules = &rules
			doc.Profiles[name] = p
		}
	})
	mintPinned(t, g.rt, "bot", "ro")
	_, err := g.rt.ProfilesService().Delete(context.Background(), funnelActor(), "ro", "full", false)
	require.NoError(t, err)
	p := g.rt.PolicySnapshot().Document.Profiles["full"]
	require.NotNil(t, p.Rules)
	require.Len(t, *p.Rules, 1)
	assert.Equal(t, "full-deny", (*p.Rules)[0].ID)
}

// Round 3: an unbound binding the unbound record agrees with is kept.
func TestPolicyReview_ExplicitUnboundBindingIsKept(t *testing.T) {
	creds := []policy.CredentialBinding{{Kind: policy.SubjectKindClient, Name: "cursor", Profile: "", Mode: auth.ProfileModeSwitchable}}
	live := map[policy.SubjectKey]bool{policy.SubjectKey("client:cursor"): true}
	doc := &policy.Document{Version: policy.Version, Profiles: map[string]policy.Profile{"ro": {Servers: []string{"a"}}},
		Bindings: []policy.Binding{{Subject: policy.Subject{Client: "cursor"}, Mode: auth.ProfileModeSwitchable}}}
	out, changed := syncedDocument(doc, creds, live)
	assert.False(t, changed)
	assert.Len(t, out.Bindings, 1)
}

// Round 4: the first sync after start lets the records decide: a pin cleared
// by an older binary during a downgrade is taken into the document.
func TestPolicyReview_FirstSyncImportsDowngradeChanges(t *testing.T) {
	g := newPolicyRig(t, nil)
	mintPinned(t, g.rt, "bot", "ro")
	// As the older binary would: the stored pin cleared, nothing synced.
	require.NoError(t, g.rt.StorageManager().WritePolicyPins([]storage.PolicyPinWrite{{Kind: policy.SubjectKindToken, Name: "bot", Pin: ""}}))
	g.rt.policy.lastLive = nil // as after a restart
	mintPinned(t, g.rt, "other", "")
	assert.Equal(t, "", storedPin(t, g.rt, "bot"))
	_, bound := g.rt.PolicySnapshot().Compiled.Bindings[policy.SubjectKey("token:bot")]
	assert.False(t, bound, "the cleared pin is imported")
}

// Round 4: an unbound token binding the unpinned token agrees with is kept.
func TestPolicyReview_ExplicitUnboundTokenBindingIsKept(t *testing.T) {
	live := map[policy.SubjectKey]bool{policy.SubjectKey("token:bot"): true}
	doc := &policy.Document{Version: policy.Version, Profiles: map[string]policy.Profile{"ro": {Servers: []string{"a"}}},
		Bindings: []policy.Binding{{Subject: policy.Subject{Token: "bot"}, Mode: auth.ProfileModeSwitchable}}}
	out, changed := syncedDocument(doc, nil, live)
	assert.False(t, changed)
	assert.Len(t, out.Bindings, 1)
}

// Round 5: clearing a profile's tool rules through a legacy door keeps the
// document's conditional rules, which the config form cannot show.
func TestPolicyReview_ClearedToolsKeepConditionalRules(t *testing.T) {
	head := policy.Profile{Servers: []string{"a"}, Rules: &[]policy.Rule{
		{ID: "deny-1", Effect: policy.EffectDeny, Tools: []string{"a:export"}},
		{ID: "no-prod", Effect: policy.EffectDeny, Tools: []string{"a:deploy"}, When: "true"},
	}}
	out := keepDocumentOnlyFields(head, policy.Profile{Servers: []string{"a"}}, "ro")
	require.NotNil(t, out.Rules)
	require.Len(t, *out.Rules, 1)
	assert.Equal(t, "no-prod", (*out.Rules)[0].ID)
}

// Round 7: a binding-only revision skips the mirror write only when the file
// on disk already carries the mirror too. A wider profile restored into
// mcp_config.json by hand (not reloaded yet) is rewritten, never left for an
// older binary to read.
func TestPolicyReview_BindingWriteRepairsAWiderDiskMirror(t *testing.T) {
	g := newPolicyRig(t, nil)
	raw, err := os.ReadFile(g.cfgPath)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	for _, p := range doc["profiles"].([]any) {
		if m := p.(map[string]any); m["name"] == "ro" {
			m["servers"] = []any{"a", "b"}
		}
	}
	wider, err := json.MarshalIndent(doc, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(g.cfgPath, wider, 0o600))

	mintPinned(t, g.rt, "bot", "ro") // a binding-only revision

	onDisk, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	for _, p := range onDisk.Profiles {
		if p.Name == "ro" {
			assert.Equal(t, []string{"a"}, p.Servers, "the wider hand-restored mirror is rewritten")
		}
	}
}
