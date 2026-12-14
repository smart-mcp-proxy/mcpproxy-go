package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// equivalenceFixture is one file of testdata/equivalence: a Spec 108 /
// 057 / 105 profile configuration, the credential records and browser-login
// bindings that pin callers to its profiles, and a tool inventory with each
// tool's intrinsic tier.
type equivalenceFixture struct {
	File             string                 `json:"-"`
	Description      string                 `json:"description"`
	Profiles         []config.ProfileConfig `json:"profiles"`
	AnonymousProfile string                 `json:"anonymous_profile"`
	Tokens           []auth.AgentToken      `json:"tokens"`
	OAuthBindings    []OAuthBindingRecord   `json:"oauth_bindings"`
	Tools            map[string]string      `json:"tools"`
}

func loadEquivalenceFixtures(t *testing.T) []equivalenceFixture {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", "equivalence", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no equivalence fixtures found")
	}
	sort.Strings(files)
	out := make([]equivalenceFixture, 0, len(files))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var fx equivalenceFixture
		if err := json.Unmarshal(raw, &fx); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		fx.File = filepath.Base(f)
		out = append(out, fx)
	}
	return out
}

// tierOf maps a fixture tier word to the intrinsic profile.Tier.
func tierOf(t *testing.T, s string) profile.Tier {
	t.Helper()
	switch s {
	case "read":
		return profile.TierRead
	case "write":
		return profile.TierWrite
	case "destructive":
		return profile.TierDestructive
	case "unannotated":
		return profile.TierUnannotated
	}
	t.Fatalf("unknown tier %q", s)
	return 0
}

// splitTool splits "server:tool" at the first ':'.
func splitTool(id string) (string, string) {
	for i := 0; i < len(id); i++ {
		if id[i] == ':' {
			return id[:i], id[i+1:]
		}
	}
	return id, ""
}

// fixtureDocument converts a fixture through the migration path.
func fixtureDocument(t *testing.T, fx equivalenceFixture) (*Document, []CredentialBinding) {
	t.Helper()
	creds, _ := BindingsFromRecords(fx.Tokens, fx.OAuthBindings)
	doc, _ := FromConfig(fx.Profiles, fx.AnonymousProfile, creds)
	if doc == nil {
		t.Fatalf("%s: FromConfig returned no document", fx.File)
	}
	return doc, creds
}
