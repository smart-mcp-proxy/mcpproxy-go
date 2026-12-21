package runtime

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func renameFixture(t *testing.T, mutate func(*config.Config)) *Runtime {
	t.Helper()
	q := disabledStdio("held")
	q.Quarantined = true
	rt, _ := newSpec116Runtime(t, func(cfg *config.Config) {
		cfg.Profiles = []config.ProfileConfig{{
			Name: "p1", Servers: []string{"alpha", "held"},
			Tools: &config.ProfileToolRules{
				Deny:     []string{"alpha:ping", "held:*"},
				Classify: map[string]string{"alpha:echo": config.ProfileTierRead},
			},
		}}
		if mutate != nil {
			mutate(cfg)
		}
	}, disabledStdio("alpha"), q)
	for _, tool := range []string{"echo", "ping"} {
		require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "alpha", ToolName: tool, Status: storage.ToolApprovalStatusApproved,
			ApprovedHash: "h-" + tool, CurrentHash: "h-" + tool, ApprovedAt: time.Now(), ApprovedBy: "test",
		}))
	}
	return rt
}

// A rename keeps the server's approvals and quarantine state, rewrites every
// configuration reference and leaves nothing under the old name.
func TestRenameServer_KeepsStateAndRewritesReferences(t *testing.T) {
	rt := renameFixture(t, nil)

	res, err := rt.RenameServer("alpha", "  beta ")
	require.NoError(t, err)
	assert.Equal(t, "beta", res.To, "the result names the trimmed name the server got")
	assert.Equal(t, []string{"p1"}, res.Profiles)
	assert.Equal(t, 2, res.Moved[storage.ToolApprovalBucket])

	cfg := rt.Config()
	require.Len(t, cfg.Servers, 2)
	var beta *config.ServerConfig
	for _, sc := range cfg.Servers {
		assert.NotEqual(t, "alpha", sc.Name)
		if sc.Name == "beta" {
			beta = sc
		}
	}
	require.NotNil(t, beta)
	assert.False(t, beta.Quarantined, "an admitted server is not sent back to quarantine by a rename")
	p := cfg.Profiles[0]
	assert.Equal(t, []string{"beta", "held"}, p.Servers)
	assert.Equal(t, []string{"beta:ping", "held:*"}, p.Tools.Deny, "a deny rule follows the server: a rename never escapes it")
	assert.Equal(t, map[string]string{"beta:echo": config.ProfileTierRead}, p.Tools.Classify)

	for _, tool := range []string{"echo", "ping"} {
		rec, err := rt.storageManager.GetToolApproval("beta", tool)
		require.NoError(t, err)
		assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
		_, err = rt.storageManager.GetToolApproval("alpha", tool)
		assert.Error(t, err, "nothing stays under the old name")
	}
	_, err = rt.storageManager.GetStoredServer("alpha")
	assert.Error(t, err)
	_, err = rt.storageManager.GetStoredServer("beta")
	assert.NoError(t, err)

	raw, err := os.ReadFile(rt.cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"beta"`)
	assert.NotContains(t, string(raw), `"alpha"`, "the config file names the server only by its new name")
}

func TestRenameServer_KeepsConfigComments(t *testing.T) {
	rt := renameFixture(t, nil)
	raw, err := os.ReadFile(rt.cfgPath)
	require.NoError(t, err)
	old := []byte(`"name": "alpha"`)
	require.Contains(t, string(raw), string(old))
	withComment := bytes.Replace(raw, old, []byte(`"name": /* Work account */ "alpha"`), 1)
	require.NoError(t, os.WriteFile(rt.cfgPath, withComment, 0o600))

	_, err = rt.RenameServer("alpha", "beta")
	require.NoError(t, err)
	renamed, err := os.ReadFile(rt.cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(renamed), `"name": /* Work account */ "beta"`)
}

// A comment line in front of a server entry stays in front of that entry
// when it is renamed, and its neighbour keeps its own.
func TestRenameServer_KeepsLeadingEntryComments(t *testing.T) {
	rt := renameFixture(t, nil)
	raw, err := os.ReadFile(rt.cfgPath)
	require.NoError(t, err)
	withComments := raw
	for name, comment := range map[string]string{"alpha": "// Work account", "held": "// Held for review"} {
		at := bytes.Index(withComments, []byte(`"name": "`+name+`"`))
		require.Positive(t, at, name)
		entry := bytes.LastIndexByte(withComments[:at], '{')
		withComments = slices.Concat(withComments[:entry], []byte(comment+"\n    "), withComments[entry:])
	}
	require.NoError(t, os.WriteFile(rt.cfgPath, withComments, 0o600))

	_, err = rt.RenameServer("alpha", "beta")
	require.NoError(t, err)
	renamed, err := os.ReadFile(rt.cfgPath)
	require.NoError(t, err)
	got := string(renamed)
	for name, comment := range map[string]string{"beta": "// Work account", "held": "// Held for review"} {
		at := strings.Index(got, comment)
		require.Positive(t, at, "%s is kept: %s", comment, got)
		next := strings.Index(got[at:], `"name": "`)
		require.Positive(t, next, got)
		assert.True(t, strings.HasPrefix(got[at+next:], `"name": "`+name+`"`), "%s still leads %s: %s", comment, name, got)
	}
	assert.NotContains(t, got, `"alpha"`)
}

// A quarantined server stays quarantined: a rename is never a way out of
// review.
func TestRenameServer_QuarantinedStaysQuarantined(t *testing.T) {
	rt := renameFixture(t, nil)
	res, err := rt.Commit("rename_server", func(tx *CommitTx) error {
		_, err := tx.RenameServer("held", "held2")
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, configsvc.ChangeRemoved, res.Changes["held"].Kind)
	sc := rt.Config()
	for _, s := range sc.Servers {
		if s.Name == "held2" {
			assert.True(t, s.Quarantined)
			return
		}
	}
	t.Fatal("held2 not configured")
}

func TestRenameServer_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.Config)
		from   string
		to     string
		check  func(t *testing.T, err error)
	}{
		{name: "unknown server", from: "nope", to: "x", check: func(t *testing.T, err error) {
			assert.ErrorIs(t, err, ErrServerNotFound)
		}},
		{name: "existing name", from: "alpha", to: "held", check: func(t *testing.T, err error) {
			var e *ServerExistsError
			assert.True(t, errors.As(err, &e), "%v", err)
		}},
		{name: "same name", from: "alpha", to: "alpha", check: func(t *testing.T, err error) {
			var e *ValidationError
			assert.True(t, errors.As(err, &e), "%v", err)
		}},
		{name: "colon in name", from: "alpha", to: "a:b", check: func(t *testing.T, err error) {
			var e *ValidationError
			assert.True(t, errors.As(err, &e), "%v", err)
		}},
		{name: "wildcard in the new name", from: "alpha", to: "al*", check: func(t *testing.T, err error) {
			var e *ValidationError
			require.True(t, errors.As(err, &e), "%v", err)
			assert.Equal(t, "new_name", e.Field)
		}},
		{name: "new name breaks a rewritten rule", from: "alpha", to: "Al pha", check: func(t *testing.T, err error) {
			var e *ValidationError
			require.True(t, errors.As(err, &e), "%v", err)
			assert.Equal(t, "new_name", e.Field)
		}},
		{name: "profile already lists the new name", from: "alpha", to: "gamma",
			mutate: func(cfg *config.Config) { cfg.Profiles[0].Servers = append(cfg.Profiles[0].Servers, "gamma") },
			check: func(t *testing.T, err error) {
				var e *ServerRenameConflictError
				assert.True(t, errors.As(err, &e), "%v", err)
			}},
		{name: "wildcard rule would stop matching", from: "alpha", to: "gamma",
			mutate: func(cfg *config.Config) { cfg.Profiles[0].Tools.Deny = append(cfg.Profiles[0].Tools.Deny, "al*:*") },
			check: func(t *testing.T, err error) {
				var e *ServerRenameConflictError
				require.True(t, errors.As(err, &e), "%v", err)
				assert.Contains(t, err.Error(), "al*:*")
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := renameFixture(t, tc.mutate)
			before := rt.ConfigSnapshot().Version
			_, err := rt.RenameServer(tc.from, tc.to)
			require.Error(t, err)
			tc.check(t, err)
			assert.Equal(t, before, rt.ConfigSnapshot().Version, "a refused rename publishes nothing")
			rec, err := rt.storageManager.GetToolApproval("alpha", "echo")
			require.NoError(t, err, "a refused rename moves nothing")
			assert.Equal(t, "alpha", rec.ServerName)
		})
	}
}

func TestRenameServerReferences_WildcardThatMatchesBothIsKept(t *testing.T) {
	cfg := &config.Config{Profiles: []config.ProfileConfig{{
		Name: "p", Servers: []string{"alpha"},
		Tools: &config.ProfileToolRules{Allow: []string{"*:echo", "*"}},
	}}}
	changed, err := renameServerReferences(cfg, "alpha", "beta", []string{"echo"})
	require.NoError(t, err)
	assert.Equal(t, []string{"p"}, changed)
	assert.Equal(t, []string{"*:echo", "*"}, cfg.Profiles[0].Tools.Allow)
}

// A server-wildcard rule is probed with its own tool segment too, so a rule
// about a tool the server does not expose yet cannot silently stop matching.
func TestRenameServerReferences_WildcardRuleForUnknownTool(t *testing.T) {
	cfg := &config.Config{Profiles: []config.ProfileConfig{{
		Name: "p", Servers: []string{"prod"},
		Tools: &config.ProfileToolRules{Deny: []string{"prod*:write_record"}},
	}}}
	_, err := renameServerReferences(cfg, "prod", "core", []string{"status"})
	var e *ServerRenameConflictError
	require.True(t, errors.As(err, &e), "%v", err)
	assert.Contains(t, err.Error(), "prod*:write_record")
}
