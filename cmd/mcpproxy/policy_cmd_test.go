package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// runPolicyCLI runs `mcpproxy policy <args>` against a fresh command tree with
// the given global --config and -o, and returns stdout, stderr and the error.
func runPolicyCLI(t *testing.T, cfgPath, format, stdin string, args ...string) (string, string, error) {
	t.Helper()
	prevCfg, prevData, prevFormat, prevJSON := configFile, dataDir, globalOutputFormat, globalJSONOutput
	t.Cleanup(func() {
		configFile, dataDir, globalOutputFormat, globalJSONOutput = prevCfg, prevData, prevFormat, prevJSON
	})
	configFile, dataDir, globalOutputFormat, globalJSONOutput = cfgPath, "", format, false

	cmd := newPolicyCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

const validPolicyDoc = `version: mcpproxy.policy/v1
profiles:
  ro:
    servers: [github]
    max_tier: read
    rules:
      - {id: no-secrets, effect: deny, tools: ["github:*secret*"]}
bindings:
  - {subject: {anonymous: true}, profile: ro}
`

func writePolicyTestConfig(t *testing.T) (cfgPath, dataDirPath string) {
	t.Helper()
	tmp := t.TempDir()
	dataDirPath = filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(tmp, "mcp_config.json")
	cfg := fmt.Sprintf(`{"listen":"127.0.0.1:18998","data_dir":%q,
 "mcpServers":[{"name":"github","url":"https://example.invalid/mcp","protocol":"http","enabled":false}],
 "profiles":[
   {"name":"ro","servers":["github"],"max_tier":"read","tools":{"allow":["github:create_issue"],"deny":["github:*secret*"]},"switchable_to":[]},
   {"name":"ops","servers":["github"],"tool_response_limit":0}
 ],
 "anonymous_profile":"ro"}`, dataDirPath)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dataDirPath
}

func TestPolicyValidate_ValidFileAndStdin(t *testing.T) {
	cfgPath, _ := writePolicyTestConfig(t)
	f := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(f, []byte(validPolicyDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err := runPolicyCLI(t, cfgPath, "", "", "validate", f)
	if err != nil {
		t.Fatalf("valid file: %v\n%s", err, out)
	}
	if !strings.Contains(out, "valid (") || !strings.Contains(out, "pr1-") {
		t.Fatalf("output: %s", out)
	}
	out, _, err = runPolicyCLI(t, cfgPath, "json", validPolicyDoc, "validate", "-")
	if err != nil {
		t.Fatal(err)
	}
	var res policyValidateResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	if !res.Valid || res.Hash == "" || res.Errors == nil || res.Warnings == nil {
		t.Fatalf("result: %+v", res)
	}
}

func TestPolicyValidate_InvalidExits4(t *testing.T) {
	cfgPath, _ := writePolicyTestConfig(t)
	bad := "version: mcpproxy.policy/v1\nprofiles:\n  ro: {servers: [github], max_tier: admin, bogus: 1}\n"
	for _, format := range []string{"", "json", "yaml"} {
		out, _, err := runPolicyCLI(t, cfgPath, format, bad, "validate", "-")
		if err == nil {
			t.Fatalf("%q: invalid document accepted", format)
		}
		if code := classifyError(err); code != ExitCodeConfigError {
			t.Fatalf("%q: exit code %d, want %d", format, code, ExitCodeConfigError)
		}
		if !strings.Contains(out, "/profiles/ro/bogus") || !strings.Contains(out, "unknown_field") {
			t.Fatalf("%q: output lacks the issue:\n%s", format, out)
		}
	}
}

func TestPolicyValidate_WarnsOnUnknownServerFromConfig(t *testing.T) {
	cfgPath, _ := writePolicyTestConfig(t)
	doc := "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github, ghost]}\n"
	out, _, err := runPolicyCLI(t, cfgPath, "", doc, "validate", "-")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "unknown_server") || strings.Contains(out, `"github"`) {
		t.Fatalf("output: %s", out)
	}
}

// Without --dry-run the migration runs on the core, so it needs one.
func TestPolicyMigrate_WithoutDryRunNeedsTheCore(t *testing.T) {
	cfgPath, _ := writePolicyTestConfig(t)
	if _, _, err := runPolicyCLI(t, cfgPath, "", "", "migrate"); err == nil || !strings.Contains(err.Error(), "requires running daemon") {
		t.Fatalf("migrate without --dry-run: %v", err)
	}
}

// seedBindingStores writes one pinned agent token, one client credential and
// one browser-login binding into data/config.db.
func seedBindingStores(t *testing.T, dir string) {
	t.Helper()
	db, err := bbolt.Open(filepath.Join(dir, "config.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(func(tx *bbolt.Tx) error {
		tb, err := tx.CreateBucketIfNotExists([]byte("agent_tokens"))
		if err != nil {
			return err
		}
		if err := tb.Put([]byte("h1"), []byte(`{"name":"ci-bot","profile_pin":"ro"}`)); err != nil {
			return err
		}
		if err := tb.Put([]byte("h2"), []byte(`{"name":"client-cursor","kind":"client","client_id":"cursor","profile_pin":"ops","profile_mode":"switchable"}`)); err != nil {
			return err
		}
		ob, err := tx.CreateBucketIfNotExists([]byte("oauth_client_bindings"))
		if err != nil {
			return err
		}
		return ob.Put([]byte("browser"), []byte(`{"profile_pin":"ro","profile_mode":"locked"}`))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyMigrate_DryRunPrintsDocumentAndWritesNothing(t *testing.T) {
	cfgPath, data := writePolicyTestConfig(t)
	seedBindingStores(t, data)
	cfgBefore, _ := os.ReadFile(cfgPath)
	dbBefore, _ := os.Stat(filepath.Join(data, "config.db"))

	out, stderr, err := runPolicyCLI(t, cfgPath, "", "", "migrate", "--dry-run")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, stderr)
	}
	doc, issues := policy.Parse([]byte(out))
	if len(issues) != 0 {
		t.Fatalf("printed document does not parse: %+v\n%s", issues, out)
	}
	if !strings.Contains(out, "bindings read from: database") {
		t.Fatalf("source line missing:\n%s", out)
	}
	got := map[string]string{}
	for _, b := range doc.Bindings {
		got[string(b.Subject.Key())] = b.Profile + "/" + b.Mode
	}
	want := map[string]string{"token:ci-bot": "ro/", "client:cursor": "ops/switchable", "client:browser": "ro/locked", "anonymous": "ro/"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("bindings %v, want %v", got, want)
	}
	ro := doc.Profiles["ro"]
	if ro.SwitchableTo == nil || len(*ro.SwitchableTo) != 0 || len(ro.RuleList()) != 2 || ro.RuleList()[0].ID != "allow-1" {
		t.Fatalf("profile ro: %+v", ro)
	}
	if ops := doc.Profiles["ops"]; ops.ToolResponseLimit == nil || *ops.ToolResponseLimit != 0 || ops.Rules != nil {
		t.Fatalf("profile ops: %+v", ops)
	}

	// Structured output carries the same document.
	jout, _, err := runPolicyCLI(t, cfgPath, "json", "", "migrate", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		DryRun         bool            `json:"dry_run"`
		BindingsSource string          `json:"bindings_source"`
		Hash           string          `json:"hash"`
		Document       policy.Document `json:"document"`
	}
	if err := json.Unmarshal([]byte(jout), &res); err != nil {
		t.Fatalf("%v\n%s", err, jout)
	}
	h, _ := policy.Hash(doc)
	if !res.DryRun || res.BindingsSource != "database" || res.Hash != h {
		t.Fatalf("json result: %+v (yaml hash %s)", res, h)
	}

	cfgAfter, _ := os.ReadFile(cfgPath)
	dbAfter, _ := os.Stat(filepath.Join(data, "config.db"))
	if !bytes.Equal(cfgBefore, cfgAfter) {
		t.Fatal("migrate --dry-run changed the config file")
	}
	if !dbAfter.ModTime().Equal(dbBefore.ModTime()) || dbAfter.Size() != dbBefore.Size() {
		t.Fatal("migrate --dry-run changed config.db")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfgPath), "policy.yaml")); !os.IsNotExist(err) {
		t.Fatal("migrate --dry-run wrote a policy file")
	}
}

func TestPolicyMigrate_NoDatabase(t *testing.T) {
	cfgPath, data := writePolicyTestConfig(t)
	out, _, err := runPolicyCLI(t, cfgPath, "", "", "migrate", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "bindings read from: none") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(data, "config.db")); !os.IsNotExist(err) {
		t.Fatal("migrate --dry-run created config.db")
	}
}

// A document's keys and values reach the issue messages; control characters
// in them must not reach the terminal.
func TestPolicyValidate_EscapesControlCharacters(t *testing.T) {
	doc := "version: mcpproxy.policy/v1\nprofiles: {}\n\"evil\\e]52;c;aGk=\\a\": 1\n"
	out, _, err := runPolicyCLI(t, "", "table", doc, "validate", "-")
	if err == nil {
		t.Fatal("want an invalid document")
	}
	if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, 0x07) {
		t.Fatalf("control characters reached the output: %q", out)
	}
	if !strings.Contains(out, `\u001b`) {
		t.Errorf("escape not shown: %q", out)
	}
}
