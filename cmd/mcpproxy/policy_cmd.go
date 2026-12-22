package main

// Spec 149: `mcpproxy policy validate` and `mcpproxy policy migrate
// --dry-run` work without a running core and write nothing; the other
// commands (policy_rest_cmd.go) talk to the running core.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

var policyCmd = newPolicyCmd()

func newPolicyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "policy",
		Short: "Read, check and change the policy document (mcpproxy.policy/v1)",
		Long: `The policy document (mcpproxy.policy/v1) holds profiles, rules and bindings
in one YAML file (policy.yaml beside the configuration). validate and
migrate --dry-run work offline; every other command talks to the running
core. Writes carry the revision they were made against: policy show prints
"# revision: N" as its first line, and apply uses it as the base. A change
that widens access from an agent becomes a proposal an administrator
approves with "policy proposals approve".

Exit codes: 4 invalid document, 1 conflict (the message names the current
revision) or refusal.

Docs: https://docs.mcpproxy.app/features/policy`,
	}
	cmd.AddCommand(newPolicyValidateCmd(), newPolicyMigrateCmd(), newPolicyShowCmd(), newPolicyDiffCmd(),
		newPolicyApplyCmd(), newPolicyRuleCmd(), newPolicyExplainCmd(), newPolicyHistoryCmd(),
		newPolicyRollbackCmd(), newPolicyProposalsCmd(), newPolicySuggestCmd(), newPolicyNoticesCmd())
	silenceUsageOnRun(cmd)
	return cmd
}

// policyValidateResult is the -o json|yaml answer of `policy validate`.
type policyValidateResult struct {
	Valid    bool           `json:"valid" yaml:"valid"`
	Hash     string         `json:"hash,omitempty" yaml:"hash,omitempty"`
	Errors   []policy.Issue `json:"errors" yaml:"errors"`
	Warnings []policy.Issue `json:"warnings" yaml:"warnings"`
}

func newPolicyValidateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate <file|->",
		Short: "Check a policy document (offline; exit 4 when invalid)",
		Long: `Check a policy document with the same validator the core will use, without
a running core. "-" reads the document from stdin. YAML and JSON are both
accepted.

When a configuration file is found, warnings also name servers that are not
configured. Exit code 0 means valid (warnings allowed); 4 means invalid.`,
		Example: `  mcpproxy policy validate policy.yaml
  cat policy.yaml | mcpproxy policy validate - -o json`,
		Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			var data []byte
			var err error
			if args[0] == "-" {
				data, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), policy.MaxDocumentBytes+1))
			} else {
				data, err = readLimited(args[0], policy.MaxDocumentBytes+1)
			}
			if err != nil {
				return fmt.Errorf("read policy document: %w", err)
			}
			return runPolicyValidate(cmd, data, policyValidateEnv(cmd))
		},
	}
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

// policyValidateEnv returns the configured server names when a config file
// exists. It never creates one: offline validation has no side effects.
func policyValidateEnv(cmd *cobra.Command) *policy.Env {
	if resolveCLIConfigPath("") == "" && !legacyConfigExists() {
		return nil
	}
	cfg, err := loadCLIConfig(configFile)
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "note: configuration not read (%v); unknown-server warnings are off\n", err)
		return nil
	}
	return &policy.Env{Servers: configuredServers(cfg)}
}

func configuredServers(cfg *config.Config) map[string]struct{} {
	out := map[string]struct{}{}
	for _, s := range cfg.Servers {
		if s != nil {
			out[s.Name] = struct{}{}
		}
	}
	return out
}

func runPolicyValidate(cmd *cobra.Command, data []byte, env *policy.Env) error {
	doc, errs, warns := policy.Load(data, env)
	res := policyValidateResult{Valid: len(errs) == 0, Errors: errs, Warnings: warns}
	if res.Errors == nil {
		res.Errors = []policy.Issue{}
	}
	if res.Warnings == nil {
		res.Warnings = []policy.Issue{}
	}
	if res.Valid && doc != nil {
		if h, err := policy.Hash(doc); err == nil {
			res.Hash = h
		}
	}
	out := cmd.OutOrStdout()
	if structuredOutput() {
		if err := printStructuredTo(out, res); err != nil {
			return err
		}
	} else {
		for _, e := range res.Errors {
			fmt.Fprintf(out, "error    %s\n", issueLine(e))
		}
		for _, w := range res.Warnings {
			fmt.Fprintf(out, "warning  %s\n", issueLine(w))
		}
		if res.Valid {
			fmt.Fprintf(out, "valid (%d warnings), content hash %s\n", len(res.Warnings), res.Hash)
		}
	}
	if !res.Valid {
		return config.NewStartupError(ExitCodeConfigError, fmt.Sprintf("policy document is invalid: %d error(s)", len(res.Errors)))
	}
	return nil
}

func issueLine(is policy.Issue) string {
	path := is.Path
	if path == "" {
		path = "(document)"
	}
	return fmt.Sprintf("%s  %s  %s", escapeControls(path), is.Code, escapeControls(is.Message))
}

// escapeControls makes control characters from a document (keys and values
// are echoed in messages) visible instead of sending them to the terminal.
func escapeControls(s string) string {
	if !strings.ContainsFunc(s, unicode.IsControl) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// printStructuredTo writes v as JSON or YAML, per -o.
func printStructuredTo(w io.Writer, v any) error {
	if ResolveOutputFormat() == "yaml" {
		enc := yaml.NewEncoder(w)
		enc.SetIndent(2)
		if err := enc.Encode(v); err != nil {
			return err
		}
		return enc.Close()
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// Where `policy migrate` read the bindings from.
const (
	bindingSourceNone     = "none"
	bindingSourceDatabase = "database"
	bindingSourceCore     = "core"
)

// policyMigrateResult is the -o json|yaml answer of `policy migrate --dry-run`.
type policyMigrateResult struct {
	DryRun         bool             `json:"dry_run" yaml:"dry_run"`
	BindingsSource string           `json:"bindings_source" yaml:"bindings_source"`
	Hash           string           `json:"hash" yaml:"hash"`
	Document       *policy.Document `json:"document" yaml:"document"`
	Errors         []policy.Issue   `json:"errors" yaml:"errors"`
	Warnings       []policy.Issue   `json:"warnings" yaml:"warnings"`
}

// bindingLockTimeout bounds the wait for config.db before asking the core.
const bindingLockTimeout = 2 * time.Second

func newPolicyMigrateCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "migrate [--dry-run]",
		Short: "Print (--dry-run) or run the conversion of the profile configuration to a policy document",
		Long: `With --dry-run: convert the profiles and anonymous_profile of the
configuration file, the profile pins of agent tokens and client credentials,
and the browser-login client bindings into a policy document, and print it.
No policy, configuration or credential is written.

Without --dry-run: ask the running core to run that conversion now, when it
has not run yet; it writes policy.yaml and the first revision.

The credential records are read from config.db opened read-only. When a
running core holds the database (or it belongs to the service account), they
are read from that core over its REST API instead; as with mcpproxy doctor,
listing clients there lets the core finalize a key rotation whose overlap has
ended.

Every tools.allow / tools.deny entry becomes one rule with the id allow-<n>
or deny-<n> (n counts from 1 in file order), so the output is stable.`,
		Example: `  mcpproxy policy migrate --dry-run
  mcpproxy policy migrate --dry-run -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !dryRun {
				// The core runs the first-start migration when it has not
				// run yet (a 409 names the revision in force otherwise).
				return runPolicyMigrateOnCore(cmd)
			}
			if resolveCLIConfigPath("") == "" && !legacyConfigExists() {
				return flagValidationError{errors.New("no configuration file found: pass --config or --data-dir")}
			}
			cfg, err := loadCLIConfig(configFile)
			if err != nil {
				return err
			}
			tokens, oauth, source, notes, err := policyBindingSources(cfg)
			if err != nil {
				return err
			}
			for _, n := range notes {
				fmt.Fprintln(cmd.ErrOrStderr(), "note: "+n)
			}
			return runPolicyMigrate(cmd, cfg, tokens, oauth, source)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the converted document; write nothing")
	return cmd
}

// policyBindingSources reads the credential records read-only, or from the
// running core when it holds config.db.
func policyBindingSources(cfg *config.Config) ([]auth.AgentToken, []policy.OAuthBindingRecord, string, []string, error) {
	tokens, stored, err := storage.ReadCredentialBindingSources(cfg.DataDir, bindingLockTimeout)
	var locked *storage.DatabaseLockedError
	switch {
	case err == nil:
		source := bindingSourceDatabase
		if tokens == nil && stored == nil {
			source = bindingSourceNone
		}
		return tokens, oauthRecords(stored), source, nil, nil
	case errors.As(err, &locked) || errors.Is(err, fs.ErrPermission):
		// Held by the running core, or owned by the service account on a
		// packaged install: ask the core.
		tokens, oauth, notes, cerr := policyBindingSourcesFromCore(cfg)
		if cerr != nil {
			return nil, nil, "", nil, fmt.Errorf("config.db could not be read (%v) and the running core could not be asked: %w", err, cerr)
		}
		return tokens, oauth, bindingSourceCore, append([]string{
			"bindings were read from the running core's REST API; a browser-login binding is visible there only for a client with no API-key record",
		}, notes...), nil
	default:
		return nil, nil, "", nil, err
	}
}

func oauthRecords(in map[string]storage.OAuthClientBinding) []policy.OAuthBindingRecord {
	out := make([]policy.OAuthBindingRecord, 0, len(in))
	for id, b := range in {
		out = append(out, policy.OAuthBindingRecord{ClientID: id, ProfilePin: b.ProfilePin, ProfileMode: b.ProfileMode})
	}
	return out
}

// policyBindingSourcesFromCore lists token records and client bindings from
// the running core (GET /api/v1/tokens and /api/v1/clients). Listing clients
// is not free of effects: like `mcpproxy doctor`, it lets the core finalize a
// staged key rotation whose overlap has ended (reconcile on read). A core
// without the clients list (server edition) gives the token pins alone.
func policyBindingSourcesFromCore(cfg *config.Config) ([]auth.AgentToken, []policy.OAuthBindingRecord, []string, error) {
	client, ok := newDaemonClient(cfg, nil)
	if !ok {
		return nil, nil, nil, errors.New("no running core found")
	}
	sess := &restSession{client: client}
	data, ref, err := sess.call("GET", "/api/v1/tokens", nil)
	if err := refusalError(ref, err); err != nil {
		return nil, nil, nil, err
	}
	var tr struct {
		Tokens []struct {
			Name        string `json:"name"`
			Kind        string `json:"kind"`
			ClientID    string `json:"client_id"`
			ProfilePin  string `json:"profile_pin"`
			ProfileMode string `json:"profile_mode"`
			Revoked     bool   `json:"revoked"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(data, &tr); err != nil {
		return nil, nil, nil, fmt.Errorf("decode token list: %w", err)
	}
	tokens := make([]auth.AgentToken, 0, len(tr.Tokens))
	for _, t := range tr.Tokens {
		kind := t.Kind
		if kind == auth.KindAgent {
			kind = ""
		}
		tokens = append(tokens, auth.AgentToken{Name: t.Name, Kind: kind, ClientID: t.ClientID, ProfilePin: t.ProfilePin, ProfileMode: t.ProfileMode, Revoked: t.Revoked})
	}

	ctx, cancel := context.WithTimeout(context.Background(), restTimeout)
	defer cancel()
	resp, err := client.DoRaw(ctx, http.MethodGet, "/api/v1/clients", nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("request failed: %w", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		// The server edition registers no client list (its 404 is plain text).
		return tokens, nil, []string{"this core has no client list (server edition): browser-login bindings are not included"}, nil
	}
	data, ref, err = decodeRESTResponse(resp.StatusCode, raw)
	if err := refusalError(ref, err); err != nil {
		return nil, nil, nil, err
	}
	var cr struct {
		Clients []struct {
			ID          string             `json:"id"`
			TokenName   string             `json:"token_name"`
			Profile     string             `json:"profile"`
			ProfileMode string             `json:"profile_mode"`
			Credentials *[]json.RawMessage `json:"credentials"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(data, &cr); err != nil {
		return nil, nil, nil, fmt.Errorf("decode client list: %w", err)
	}
	var oauth []policy.OAuthBindingRecord
	for _, c := range cr.Clients {
		// A row with no API-key record but a browser-login entry shows the
		// browser login's binding (internal/httpapi/clients_logins.go).
		if c.TokenName == "" && c.Credentials != nil && (c.Profile != "" || c.ProfileMode != "") {
			oauth = append(oauth, policy.OAuthBindingRecord{ClientID: c.ID, ProfilePin: c.Profile, ProfileMode: c.ProfileMode})
		}
	}
	return tokens, oauth, nil, nil
}

func runPolicyMigrate(cmd *cobra.Command, cfg *config.Config, tokens []auth.AgentToken, oauth []policy.OAuthBindingRecord, source string) error {
	creds, warns := policy.BindingsFromRecords(tokens, oauth)
	// A config file may predate the all-servers scope (#2315): its "*"
	// entries matched no server and are dropped, as the core's migration does.
	profiles, legacyWarns := policy.LegacyProfilesBeforeAllServers(cfg.Profiles)
	doc, convWarns := policy.FromConfig(profiles, cfg.AnonymousProfile, creds)
	warns = append(append(warns, legacyWarns...), convWarns...)

	env := &policy.Env{Servers: configuredServers(cfg), Tokens: map[string]struct{}{}, Clients: map[string]struct{}{}}
	for _, t := range tokens {
		if t.Kind == auth.KindClient {
			env.Clients[t.ClientID] = struct{}{}
		} else {
			env.Tokens[t.Name] = struct{}{}
		}
	}
	for _, o := range oauth {
		env.Clients[o.ClientID] = struct{}{}
	}
	errs, vwarns := policy.Validate(doc, env)
	warns = append(warns, vwarns...)
	hash, err := policy.Hash(doc)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if structuredOutput() {
		res := policyMigrateResult{DryRun: true, BindingsSource: source, Hash: hash, Document: doc, Errors: errs, Warnings: warns}
		if res.Errors == nil {
			res.Errors = []policy.Issue{}
		}
		if res.Warnings == nil {
			res.Warnings = []policy.Issue{}
		}
		if err := printStructuredTo(out, res); err != nil {
			return err
		}
	} else {
		y, err := policy.CanonicalYAML(doc)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "# mcpproxy policy migrate --dry-run: nothing was written.\n# bindings read from: %s\n# content hash: %s\n", source, hash); err != nil {
			return err
		}
		if _, err := out.Write(y); err != nil {
			return err
		}
		stderr := cmd.ErrOrStderr()
		for _, e := range errs {
			fmt.Fprintf(stderr, "error    %s\n", issueLine(e))
		}
		for _, w := range warns {
			fmt.Fprintf(stderr, "warning  %s\n", issueLine(w))
		}
	}
	if len(errs) > 0 {
		return config.NewStartupError(ExitCodeConfigError, fmt.Sprintf("the converted policy document is invalid: %d error(s)", len(errs)))
	}
	return nil
}

// yamlUnmarshalStrict decodes YAML refusing unknown keys.
func yamlUnmarshalStrict(data []byte, v any) error {
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("more than one YAML document")
	}
	return nil
}
