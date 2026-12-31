package main

// Spec 149 slice 3: the policy commands that talk to the running core over
// REST (contracts/cli-and-mcp.md): show, diff, apply, rule add|set|rm|show,
// explain, history, rollback, proposals, migrate. Exit 4 for an invalid
// document, 1 for a conflict (the message names the current revision).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// policyREST is one call with optional If-Match and a raw body type.
func (s *restSession) policyCall(method, path string, body []byte, contentType, ifMatch string) (json.RawMessage, *policyRefusal, error) {
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	if ifMatch != "" {
		h.Set("If-Match", strconv.Quote(ifMatch))
	}
	ctx, cancel := context.WithTimeout(context.Background(), restTimeout)
	defer cancel()
	resp, err := s.client.DoRawWithHeaders(ctx, method, path, body, h)
	if err != nil {
		return nil, nil, flagValidationError{fmt.Errorf("request failed: %w", err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("read response: %w", err)
	}
	var env struct {
		Success         bool            `json:"success"`
		Data            json.RawMessage `json:"data"`
		Error           string          `json:"error"`
		Code            string          `json:"code"`
		CurrentRevision *uint64         `json:"current_revision"`
		Errors          []policy.Issue  `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, nil, flagValidationError{fmt.Errorf("unexpected response (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && env.Success {
		return env.Data, nil, nil
	}
	if env.Error == "" {
		env.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	env.Error = escapeControls(env.Error) // messages echo document keys
	return nil, &policyRefusal{Status: resp.StatusCode, Error: env.Error, Code: env.Code, CurrentRevision: env.CurrentRevision, Errors: env.Errors}, nil
}

// policyRefusal is a non-2xx answer of a /policy route.
type policyRefusal struct {
	Status          int
	Error           string
	Code            string
	CurrentRevision *uint64
	Errors          []policy.Issue
}

// asError maps a refusal to the exit-code table: 4 for an invalid document,
// 1 for everything else (a conflict names the current revision).
func (r *policyRefusal) asError() error {
	switch r.Code {
	case "policy_invalid":
		var b strings.Builder
		b.WriteString(r.Error)
		for _, e := range r.Errors {
			b.WriteString("\n  " + issueLine(e))
		}
		return config.NewStartupError(ExitCodeConfigError, b.String())
	case "revision_conflict":
		if r.CurrentRevision != nil {
			return flagValidationError{fmt.Errorf("%s; the current revision is %d (read it again with `mcpproxy policy show`)", r.Error, *r.CurrentRevision)}
		}
	}
	return flagValidationError{errors.New(r.Error)}
}

func policyErr(ref *policyRefusal, err error) error {
	if err != nil {
		return err
	}
	if ref != nil {
		return ref.asError()
	}
	return nil
}

func policySession() (*restSession, error) { return newRESTSession("policy") }

// readPolicyInput reads <file|-> and the "# revision: N" line policy show
// writes first.
func readPolicyInput(cmd *cobra.Command, arg string) ([]byte, string, error) {
	var data []byte
	var err error
	if arg == "-" {
		data, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), policy.MaxDocumentBytes+1))
	} else {
		data, err = readLimited(arg, policy.MaxDocumentBytes+1)
	}
	if err != nil {
		return nil, "", fmt.Errorf("read policy document: %w", err)
	}
	if int64(len(data)) > policy.MaxDocumentBytes {
		return nil, "", flagValidationError{errors.New("policy document too large")}
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	if sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if rest, ok := strings.CutPrefix(line, "# revision:"); ok {
			return data, strings.TrimSpace(rest), nil
		}
	}
	return data, "", nil
}

// resolveBase picks the base revision: --base N, --base head (the current
// head, read now), or the file's "# revision: N" line.
func resolveBase(sess *restSession, flag, fromFile string) (string, error) {
	switch {
	case flag == "head":
		data, ref, err := sess.policyCall(http.MethodGet, "/api/v1/policy", nil, "", "")
		if err := policyErr(ref, err); err != nil {
			return "", err
		}
		var d struct {
			Revision uint64 `json:"revision"`
		}
		if err := json.Unmarshal(data, &d); err != nil {
			return "", err
		}
		return strconv.FormatUint(d.Revision, 10), nil
	case flag != "":
		if _, err := strconv.ParseUint(flag, 10, 64); err != nil {
			return "", flagValidationError{errors.New("--base must be a revision number or head")}
		}
		return flag, nil
	case fromFile != "":
		return fromFile, nil
	}
	return "", flagValidationError{errors.New("no base revision: the file has no `# revision: N` first line (from `mcpproxy policy show`); pass --base N, or --base head for whatever is current")}
}

func printPolicyData(cmd *cobra.Command, data json.RawMessage, table func() error) error {
	if structuredOutput() {
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
		return printStructuredTo(cmd.OutOrStdout(), v)
	}
	return table()
}

// ---- show / diff / apply ----------------------------------------------------

func newPolicyShowCmd() *cobra.Command {
	var effective bool
	var revision uint64
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Print the policy document in force (YAML), with its revision on the first line",
		Example: `  mcpproxy policy show > draft.yaml
  mcpproxy policy show --revision 12
  mcpproxy policy show -o json`,
		Args: argsOrHelpJSON(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			sess, err := policySession()
			if err != nil {
				return err
			}
			q := url.Values{}
			if effective {
				q.Set("view", "effective")
			}
			if revision > 0 {
				q.Set("revision", strconv.FormatUint(revision, 10))
			}
			path := "/api/v1/policy"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			data, ref, err := sess.policyCall(http.MethodGet, path, nil, "", "")
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyData(cmd, data, func() error {
				var d struct {
					Revision uint64          `json:"revision"`
					YAML     string          `json:"yaml"`
					Profile  string          `json:"profile"`
					Rules    json.RawMessage `json:"rules"`
				}
				if err := json.Unmarshal(data, &d); err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "# revision: %d\n", d.Revision)
				if d.YAML != "" {
					fmt.Fprint(out, d.YAML)
					return nil
				}
				fmt.Fprintf(out, "# profile: %s\n%s\n", d.Profile, string(d.Rules))
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&effective, "effective", false, "Only the caller's own profile")
	cmd.Flags().Uint64Var(&revision, "revision", 0, "A kept revision")
	return cmd
}

func newPolicyDiffCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "diff <file|->",
		Short: "Diff a document against the policy in force, with the narrowing / widening label",
		Args:  argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, fileBase, err := readPolicyInput(cmd, args[0])
			if err != nil {
				return err
			}
			sess, err := policySession()
			if err != nil {
				return err
			}
			out, err := policyDiff(sess, data)
			if err != nil {
				return err
			}
			if fileBase != "" && strconv.FormatUint(out.BaseRevision, 10) != fileBase {
				fmt.Fprintf(cmd.ErrOrStderr(), "note: the file was read at revision %s; the policy in force is revision %d\n", fileBase, out.BaseRevision)
			}
			raw, _ := json.Marshal(out)
			return printPolicyData(cmd, raw, func() error { printDiff(cmd.OutOrStdout(), out); return nil })
		},
	}
	return cmd
}

type policyDiffView struct {
	BaseRevision uint64          `json:"base_revision"`
	Valid        bool            `json:"valid"`
	Errors       []policy.Issue  `json:"errors"`
	Warnings     []policy.Issue  `json:"warnings"`
	Label        string          `json:"label,omitempty"`
	GuardChanged bool            `json:"guard_changed,omitempty"`
	Changes      []policy.Change `json:"changes,omitempty"`
}

func policyDiff(sess *restSession, doc []byte) (*policyDiffView, error) {
	data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/diff", doc, "application/yaml", "")
	if err := policyErr(ref, err); err != nil {
		return nil, err
	}
	var v policyDiffView
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	if !v.Valid {
		var b strings.Builder
		fmt.Fprintf(&b, "policy document is invalid: %d error(s)", len(v.Errors))
		for _, e := range v.Errors {
			b.WriteString("\n  " + issueLine(e))
		}
		return nil, config.NewStartupError(ExitCodeConfigError, b.String())
	}
	return &v, nil
}

func printDiff(w io.Writer, v *policyDiffView) {
	label := v.Label
	if label == "" {
		label = "no change"
	}
	fmt.Fprintf(w, "base revision %d: %s", v.BaseRevision, label)
	if v.GuardChanged {
		fmt.Fprint(w, " (changes who the binding guard protects)")
	}
	fmt.Fprintln(w)
	for _, c := range v.Changes {
		raw, _ := json.Marshal(c)
		fmt.Fprintf(w, "  %s\n", escapeControls(string(raw)))
	}
}

func newPolicyApplyCmd() *cobra.Command {
	var base string
	var yes bool
	cmd := &cobra.Command{
		Use:   "apply <file|->",
		Short: "Replace the policy document (shows the diff, asks unless --yes)",
		Long: `Replace the policy document. The base revision is the "# revision: N" first
line that policy show writes, or --base N, or --base head for whatever is
current. A conflict (exit 1) names the current revision; an invalid
document exits 4.`,
		Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, fileBase, err := readPolicyInput(cmd, args[0])
			if err != nil {
				return err
			}
			sess, err := policySession()
			if err != nil {
				return err
			}
			b, err := resolveBase(sess, base, fileBase)
			if err != nil {
				return err
			}
			v, err := policyDiff(sess, data)
			if err != nil {
				return err
			}
			printDiff(cmd.ErrOrStderr(), v)
			ok, err := confirmYes("Apply this policy?", yes)
			if err != nil {
				return err
			}
			if !ok {
				return flagValidationError{errors.New("not applied")}
			}
			out, ref, err := sess.policyCall(http.MethodPut, "/api/v1/policy", data, "application/yaml", b)
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyOutcome(cmd, out)
		},
	}
	cmd.Flags().StringVar(&base, "base", "", "Base revision: a number, or head")
	cmd.Flags().BoolVar(&yes, "yes", false, "Do not ask")
	return cmd
}

func printPolicyOutcome(cmd *cobra.Command, data json.RawMessage) error {
	return printPolicyData(cmd, data, func() error {
		var d struct {
			Revision *struct {
				ID uint64 `json:"id"`
			} `json:"revision"`
			Label    string `json:"label"`
			NoChange bool   `json:"no_change"`
			Proposal *struct {
				ID string `json:"id"`
			} `json:"proposal"`
		}
		if err := json.Unmarshal(data, &d); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		switch {
		case d.NoChange:
			fmt.Fprintln(out, "no change")
		case d.Revision != nil:
			fmt.Fprintf(out, "revision %d (%s)\n", d.Revision.ID, d.Label)
		case d.Proposal != nil:
			fmt.Fprintf(out, "proposal %s: the change widens access and needs an administrator's approval\n", d.Proposal.ID)
		}
		return nil
	})
}

// ---- rules ----------------------------------------------------------------

func newPolicyRuleCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "rule", Short: "Add, replace, remove or show one rule"}
	cmd.AddCommand(newPolicyRuleWriteCmd("add"), newPolicyRuleWriteCmd("set"), newPolicyRuleRmCmd(), newPolicyRuleShowCmd())
	return cmd
}

type ruleFlags struct {
	id, effect, when string
	tools, args      []string
	perMinute        int
}

func (f *ruleFlags) rule() (*policy.Rule, error) {
	r := &policy.Rule{ID: f.id, Effect: f.effect, Tools: f.tools, When: f.when}
	if f.perMinute > 0 {
		r.Limit = &policy.Limit{PerMinute: f.perMinute}
	}
	if len(f.args) > 0 {
		r.Args = map[string]policy.Matcher{}
		for _, a := range f.args {
			path, spec, ok := strings.Cut(a, "=")
			kind, value, ok2 := strings.Cut(spec, ":")
			if !ok || !ok2 || path == "" || kind == "" {
				return nil, flagValidationError{fmt.Errorf("--arg %q: want path=kind:value", a)}
			}
			v, err := parseCLIArgValue(kind, value)
			if err != nil {
				return nil, flagValidationError{fmt.Errorf("--arg %q: %v", a, err)}
			}
			raw, _ := json.Marshal(map[string]any{kind: v})
			var m policy.Matcher
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, flagValidationError{fmt.Errorf("--arg %q: %v", a, err)}
			}
			keepCLINumberLiterals(&m, kind, v)
			r.Args[path] = m
		}
	}
	return r, nil
}

// parseCLIArgValue turns the text after `--arg path=kind:` into the type the
// matcher kind expects. equals / one_of operands follow JSON: true, false,
// null and numbers keep those types, and anything else stays a string.
// prefix and the other string kinds keep the raw text, so a prefix of `1`
// is the string "1".
func parseCLIArgValue(kind, value string) (any, error) {
	switch kind {
	case "equals", "not_equals":
		return parseCLIArgScalar(value)
	case "one_of", "not_one_of", "subset_of":
		parts, err := splitCLIArgList(value)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(parts))
		for i, part := range parts {
			item, err := parseCLIArgScalar(part)
			if err != nil {
				return nil, err
			}
			out[i] = item
		}
		return out, nil
	case "path_prefix":
		return strings.Split(value, ","), nil
	case "min", "max":
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("%s needs a finite number", kind)
		}
		return n, nil
	case "min_length", "max_length":
		n, err := strconv.Atoi(value)
		if err != nil {
			return nil, fmt.Errorf("%s needs an integer", kind)
		}
		return n, nil
	case "present", "forbid":
		switch value {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return nil, fmt.Errorf("%s needs a boolean", kind)
		}
	default:
		return value, nil
	}
}

// parseCLIArgScalar reads one matcher operand. A JSON boolean, number, null
// or quoted string keeps that type; any other text is a plain string.
// Numbers stay json.Number so the literal is not rounded through float64.
// A value that starts with a quote must be valid JSON.
func parseCLIArgScalar(value string) (any, error) {
	// Leading spaces do not hide a quote: `a, "b"` has a quoted second item.
	quoted := strings.HasPrefix(strings.TrimSpace(value), `"`)
	plain := func() (any, error) {
		if quoted {
			return nil, fmt.Errorf("invalid quoted value")
		}
		return value, nil
	}
	dec := json.NewDecoder(strings.NewReader(value))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return plain()
	}
	// The value must be the whole operand. dec.More reports false in front
	// of `]` and `}`, so `123]` would pass as the number 123; a second
	// Decode sees every trailing byte.
	var rest any
	if err := dec.Decode(&rest); !errors.Is(err, io.EOF) {
		return plain()
	}
	switch v.(type) {
	case nil, bool, json.Number, string:
		return v, nil
	default:
		return plain()
	}
}

// splitCLIArgList splits a comma-separated matcher list, leaving commas
// inside quoted items alone. An item is quoted when it starts with a quote.
// An unclosed quote is an error.
func splitCLIArgList(value string) ([]string, error) {
	var parts []string
	var b strings.Builder
	inQuote := false
	escape := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		if inQuote {
			b.WriteByte(c)
			if escape {
				escape = false
				continue
			}
			if c == '\\' {
				escape = true
				continue
			}
			if c == '"' {
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			// Only a quote that starts an item opens a quoted item; `12"`
			// is a plain value with a quote in it.
			if strings.TrimSpace(b.String()) == "" {
				inQuote = true
			}
			b.WriteByte(c)
		case ',':
			parts = append(parts, b.String())
			b.Reset()
		default:
			b.WriteByte(c)
		}
	}
	if inQuote {
		return nil, fmt.Errorf("unterminated quote in list")
	}
	parts = append(parts, b.String())
	return parts, nil
}

// keepCLINumberLiterals puts json.Number values back on the matcher after
// Matcher.UnmarshalJSON has rounded them through float64.
func keepCLINumberLiterals(m *policy.Matcher, kind string, v any) {
	switch kind {
	case "equals":
		if n, ok := v.(json.Number); ok && m.Equals != nil {
			m.Equals.Value = n
		}
	case "not_equals":
		if n, ok := v.(json.Number); ok && m.NotEquals != nil {
			m.NotEquals.Value = n
		}
	case "one_of":
		keepCLINumberList(m.OneOf, v)
	case "not_one_of":
		keepCLINumberList(m.NotOneOf, v)
	case "subset_of":
		keepCLINumberList(m.SubsetOf, v)
	}
}

func keepCLINumberList(list []policy.Scalar, v any) {
	items, ok := v.([]any)
	if !ok || len(items) != len(list) {
		return
	}
	for i, item := range items {
		if n, ok := item.(json.Number); ok {
			list[i].Value = n
		}
	}
}

func newPolicyRuleWriteCmd(verb string) *cobra.Command {
	var f ruleFlags
	use, short, nargs := "add <profile> [<file|->]", "Add a rule to a profile", 2
	if verb == "set" {
		use, short, nargs = "set <profile> <id> [<file|->]", "Replace a rule of a profile", 3
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short + " (from a YAML/JSON rule, or the flags)",
		Example: `  mcpproxy policy rule add work --id no-delete --effect deny --tools 'github:delete_*'
  mcpproxy policy rule set work fs-path rule.yaml`,
		Args: argsOrHelpJSON(cobra.RangeArgs(nargs-1, nargs)),
		RunE: func(cmd *cobra.Command, args []string) error {
			profileName := args[0]
			var rule *policy.Rule
			fileArg := ""
			if len(args) == nargs {
				fileArg = args[nargs-1]
			}
			if fileArg != "" {
				data, _, err := readPolicyInput(cmd, fileArg)
				if err != nil {
					return err
				}
				var r policy.Rule
				if err := yamlOrJSON(data, &r); err != nil {
					return flagValidationError{fmt.Errorf("read rule: %w", err)}
				}
				rule = &r
			} else {
				var err error
				if rule, err = f.rule(); err != nil {
					return err
				}
			}
			op := policy.RuleOp{Op: policy.RuleOpAdd, Profile: profileName, Rule: rule}
			if verb == "set" {
				op.Op, op.ID = policy.RuleOpReplace, args[1]
				if rule.ID == "" {
					rule.ID = args[1]
				}
			} else {
				op.ID = rule.ID
			}
			return sendRuleOps(cmd, op)
		},
	}
	cmd.Flags().StringVar(&f.id, "id", "", "Rule id (add)")
	cmd.Flags().StringVar(&f.effect, "effect", "", "allow, deny, require, ask or limit")
	cmd.Flags().StringSliceVar(&f.tools, "tools", nil, "server:tool globs")
	cmd.Flags().StringArrayVar(&f.args, "arg", nil, "Argument matcher path=kind:value (repeatable)")
	cmd.Flags().StringVar(&f.when, "when", "", "CEL condition")
	cmd.Flags().IntVar(&f.perMinute, "limit-per-minute", 0, "Limit rule budget per minute")
	return cmd
}

func newPolicyRuleRmCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rm <profile> <id>",
		Short: "Remove a rule",
		Args:  argsOrHelpJSON(cobra.ExactArgs(2)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return sendRuleOps(cmd, policy.RuleOp{Op: policy.RuleOpRemove, Profile: args[0], ID: args[1]})
		},
	}
}

// sendRuleOps patches the head: the change is one rule, made now.
func sendRuleOps(cmd *cobra.Command, ops ...policy.RuleOp) error {
	sess, err := policySession()
	if err != nil {
		return err
	}
	base, err := resolveBase(sess, "head", "")
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"ops": ops})
	data, ref, err := sess.policyCall(http.MethodPatch, "/api/v1/policy/rules", body, "", base)
	if err := policyErr(ref, err); err != nil {
		return err
	}
	return printPolicyOutcome(cmd, data)
}

func newPolicyRuleShowCmd() *cobra.Command {
	var revision uint64
	cmd := &cobra.Command{
		Use:   "show <profile> <id>",
		Short: "Print a rule's source with line numbers",
		Args:  argsOrHelpJSON(cobra.ExactArgs(2)),
		RunE: func(cmd *cobra.Command, args []string) error {
			sess, err := policySession()
			if err != nil {
				return err
			}
			path := "/api/v1/policy/rules/" + url.PathEscape(args[0]) + "/" + url.PathEscape(args[1])
			if revision > 0 {
				path += "?revision=" + strconv.FormatUint(revision, 10)
			}
			data, ref, err := sess.policyCall(http.MethodGet, path, nil, "", "")
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyData(cmd, data, func() error {
				var d struct {
					YAML  string `json:"yaml"`
					Lines struct {
						Start int `json:"start"`
					} `json:"lines"`
					Revision uint64 `json:"revision"`
				}
				if err := json.Unmarshal(data, &d); err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "# revision: %d\n", d.Revision)
				for i, l := range strings.Split(strings.TrimRight(d.YAML, "\n"), "\n") {
					fmt.Fprintf(out, "%5d  %s\n", d.Lines.Start+i, escapeControls(l))
				}
				return nil
			})
		},
	}
	cmd.Flags().Uint64Var(&revision, "revision", 0, "A kept revision")
	return cmd
}

// ---- explain / history / rollback / proposals / migrate --------------------

// maxExplainArgsBytes bounds an --args file: the core reads no larger policy
// request.
const maxExplainArgsBytes = 2 << 20

func newPolicyExplainCmd() *cobra.Command {
	var subject, tool, candidate, sampleArgs string
	cmd := &cobra.Command{
		Use:   "explain --tool <server:tool> [--subject <kind:name>] [--args <json|@file>]",
		Short: "Explain the decision for one tool",
		Args:  argsOrHelpJSON(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if tool == "" {
				return flagValidationError{errors.New("--tool is required")}
			}
			req := map[string]any{"subject": subject, "tool": tool}
			if sampleArgs != "" {
				raw := []byte(sampleArgs)
				if strings.HasPrefix(sampleArgs, "@") {
					b, err := readLimited(strings.TrimPrefix(sampleArgs, "@"), maxExplainArgsBytes+1)
					if err != nil {
						return flagValidationError{fmt.Errorf("--args: %w", err)}
					}
					if len(b) > maxExplainArgsBytes {
						return flagValidationError{fmt.Errorf("--args: the file is larger than %d bytes", maxExplainArgsBytes)}
					}
					raw = b
				}
				var probe map[string]json.RawMessage
				if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
					return flagValidationError{errors.New("--args must be a JSON object")}
				}
				req["arguments"] = json.RawMessage(raw)
			}
			if candidate != "" {
				data, _, err := readPolicyInput(cmd, candidate)
				if err != nil {
					return err
				}
				doc, issues := policy.Parse(data)
				if doc == nil || len(issues) > 0 {
					var b strings.Builder
					b.WriteString("candidate document is invalid")
					for _, e := range issues {
						b.WriteString("\n  " + issueLine(e))
					}
					return config.NewStartupError(ExitCodeConfigError, b.String())
				}
				req["document"] = doc
			}
			sess, err := policySession()
			if err != nil {
				return err
			}
			body, _ := json.Marshal(req)
			data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/explain", body, "", "")
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyData(cmd, data, func() error {
				var v any
				_ = json.Unmarshal(data, &v)
				return printStructuredTo(cmd.OutOrStdout(), v)
			})
		},
	}
	cmd.Flags().StringVar(&subject, "subject", "", "token:<name>, client:<id>, profile:<name> or anonymous")
	cmd.Flags().StringVar(&tool, "tool", "", "server:tool")
	cmd.Flags().StringVar(&candidate, "candidate", "", "Explain against this document (<file|->) as if it were in force; writes nothing")
	cmd.Flags().StringVar(&sampleArgs, "args", "", "Sample call arguments, a JSON object or @file: decide the call and name the deciding rule")
	return cmd
}

func newPolicyHistoryCmd() *cobra.Command {
	var n int
	cmd := &cobra.Command{
		Use:   "history",
		Short: "List policy revisions, newest first",
		Args:  argsOrHelpJSON(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			sess, err := policySession()
			if err != nil {
				return err
			}
			data, ref, err := sess.policyCall(http.MethodGet, "/api/v1/policy/revisions?limit="+strconv.Itoa(n), nil, "", "")
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyData(cmd, data, func() error {
				var d struct {
					Revisions []struct {
						ID      uint64 `json:"id"`
						Base    uint64 `json:"base"`
						Source  string `json:"source"`
						Label   string `json:"label"`
						Created string `json:"time"`
						Actor   struct {
							Kind string `json:"kind"`
							Name string `json:"name"`
						} `json:"actor"`
					} `json:"revisions"`
				}
				if err := json.Unmarshal(data, &d); err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "%-8s %-8s %-10s %-11s %-20s %s\n", "REV", "BASE", "SOURCE", "LABEL", "ACTOR", "CREATED")
				for _, r := range d.Revisions {
					actor := r.Actor.Kind
					if r.Actor.Name != "" {
						actor += ":" + r.Actor.Name
					}
					fmt.Fprintf(out, "%-8d %-8d %-10s %-11s %-20s %s\n", r.ID, r.Base, r.Source, dash(r.Label), dash(escapeControls(actor)), r.Created)
				}
				return nil
			})
		},
	}
	cmd.Flags().IntVarP(&n, "limit", "n", 20, "At most this many")
	return cmd
}

func newPolicyRollbackCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "rollback <revision>",
		Short: "Make a new revision with a kept revision's document",
		Args:  argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			to, err := strconv.ParseUint(args[0], 10, 64)
			if err != nil {
				return flagValidationError{errors.New("revision must be a number")}
			}
			sess, err := policySession()
			if err != nil {
				return err
			}
			base, err := resolveBase(sess, "head", "")
			if err != nil {
				return err
			}
			ok, err := confirmYes(fmt.Sprintf("Roll the policy back to revision %d?", to), yes)
			if err != nil {
				return err
			}
			if !ok {
				return flagValidationError{errors.New("not rolled back")}
			}
			body, _ := json.Marshal(map[string]uint64{"to": to})
			data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/rollback", body, "", base)
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyOutcome(cmd, data)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Do not ask")
	return cmd
}

func newPolicyProposalsCmd() *cobra.Command {
	var state string
	list := func(cmd *cobra.Command, _ []string) error {
		sess, err := policySession()
		if err != nil {
			return err
		}
		path := "/api/v1/policy/proposals"
		if state != "" {
			path += "?state=" + url.QueryEscape(state)
		}
		data, ref, err := sess.policyCall(http.MethodGet, path, nil, "", "")
		if err := policyErr(ref, err); err != nil {
			return err
		}
		return printPolicyData(cmd, data, func() error {
			var d struct {
				Proposals []struct {
					ID           string `json:"id"`
					State        string `json:"state"`
					Base         uint64 `json:"base"`
					Label        string `json:"label"`
					Door         string `json:"door"`
					ProposerName string `json:"proposer_name"`
					Reason       string `json:"reason"`
				} `json:"proposals"`
			}
			if err := json.Unmarshal(data, &d); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "%-16s %-9s %-6s %-10s %-5s %-16s %s\n", "ID", "STATE", "BASE", "LABEL", "DOOR", "PROPOSER", "REASON")
			for _, p := range d.Proposals {
				fmt.Fprintf(out, "%-16s %-9s %-6d %-10s %-5s %-16s %s\n", p.ID, p.State, p.Base, dash(p.Label), p.Door, dash(escapeControls(p.ProposerName)), escapeControls(p.Reason))
			}
			return nil
		})
	}
	cmd := &cobra.Command{
		Use:   "proposals",
		Short: "List, show, approve, reject or rebase policy proposals",
		Args:  argsOrHelpJSON(cobra.NoArgs),
		RunE:  list,
	}
	cmd.PersistentFlags().StringVar(&state, "state", "", "pending, approved, rejected or stale")
	listCmd := &cobra.Command{Use: "list", Short: "List proposals", Args: argsOrHelpJSON(cobra.NoArgs), RunE: list}
	show := &cobra.Command{
		Use: "show <id>", Short: "Show one proposal with its diff", Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			sess, err := policySession()
			if err != nil {
				return err
			}
			data, ref, err := sess.policyCall(http.MethodGet, "/api/v1/policy/proposals/"+url.PathEscape(args[0]), nil, "", "")
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyData(cmd, data, func() error {
				var v any
				_ = json.Unmarshal(data, &v)
				return printStructuredTo(cmd.OutOrStdout(), v)
			})
		},
	}
	var yes bool
	approve := &cobra.Command{
		Use: "approve <id>", Short: "Approve a proposal (applies it on the revision it was made against)", Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			sess, err := policySession()
			if err != nil {
				return err
			}
			base, err := resolveBase(sess, "head", "")
			if err != nil {
				return err
			}
			ok, err := confirmYes("Approve proposal "+args[0]+"?", yes)
			if err != nil {
				return err
			}
			if !ok {
				return flagValidationError{errors.New("not approved")}
			}
			data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/proposals/"+url.PathEscape(args[0])+"/approve", nil, "", base)
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyOutcome(cmd, data)
		},
	}
	approve.Flags().BoolVar(&yes, "yes", false, "Do not ask")
	var reason string
	reject := &cobra.Command{
		Use: "reject <id>", Short: "Reject a proposal", Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return proposalPost(cmd, args[0], "reject", map[string]string{"reason": reason})
		},
	}
	reject.Flags().StringVar(&reason, "reason", "", "Why")
	rebase := &cobra.Command{
		Use: "rebase <id>", Short: "Re-apply a per-rule proposal to the policy in force", Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error { return proposalPost(cmd, args[0], "rebase", nil) },
	}
	cmd.AddCommand(listCmd, show, approve, reject, rebase)
	return cmd
}

// newPolicyNoticesCmd is `mcpproxy policy notices dismiss <id>`.
func newPolicyNoticesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "notices", Short: "One-time policy notices (for example after the first-start migration)", Args: argsOrHelpJSON(cobra.NoArgs), RunE: func(c *cobra.Command, _ []string) error { return c.Help() }}
	cmd.AddCommand(&cobra.Command{
		Use: "dismiss <id>", Short: "Dismiss a one-time notice, such as policy_migration", Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			sess, err := policySession()
			if err != nil {
				return err
			}
			data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/notices/"+url.PathEscape(args[0])+"/dismiss", nil, "", "")
			if err := policyErr(ref, err); err != nil {
				return err
			}
			return printPolicyData(cmd, data, func() error {
				fmt.Fprintf(cmd.OutOrStdout(), "Dismissed %s.\n", args[0])
				return nil
			})
		},
	})
	return cmd
}

func proposalPost(cmd *cobra.Command, id, action string, body any) error {
	sess, err := policySession()
	if err != nil {
		return err
	}
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/proposals/"+url.PathEscape(id)+"/"+action, raw, "", "")
	if err := policyErr(ref, err); err != nil {
		return err
	}
	return printPolicyData(cmd, data, func() error {
		var d struct {
			ID    string `json:"id"`
			State string `json:"state"`
		}
		_ = json.Unmarshal(data, &d)
		fmt.Fprintf(cmd.OutOrStdout(), "proposal %s: %s\n", d.ID, d.State)
		return nil
	})
}

// runPolicyMigrateOnCore is `policy migrate` without --dry-run.
func runPolicyMigrateOnCore(cmd *cobra.Command) error {
	sess, err := policySession()
	if err != nil {
		return err
	}
	data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/migrate", []byte(`{}`), "", "")
	if err := policyErr(ref, err); err != nil {
		return err
	}
	return printPolicyData(cmd, data, func() error {
		var d struct {
			Revision uint64 `json:"revision"`
		}
		_ = json.Unmarshal(data, &d)
		if d.Revision == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "nothing to migrate: no profiles or bindings are configured")
			return nil
		}
		fmt.Fprintf(cmd.OutOrStdout(), "migrated: revision %d\n", d.Revision)
		return nil
	})
}

// yamlOrJSON decodes a rule from YAML or JSON.
func yamlOrJSON(data []byte, v any) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields() // a mistyped key must not drop a condition
		if err := dec.Decode(v); err != nil {
			return err
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return errors.New("unexpected data after the JSON value")
		}
		return nil
	}
	return yamlUnmarshalStrict(data, v)
}

// ---- suggest ---------------------------------------------------------------

func newPolicySuggestCmd() *cobra.Command {
	var from string
	var apply int
	cmd := &cobra.Command{
		Use:   "suggest --from <decision-id> [--apply N]",
		Short: "Suggest rule changes that would let a refused call pass",
		Long: "Lists verified candidate changes for the refusal whose decision id is given (from the refusal text or `activity show`).\n" +
			"--apply N submits candidate N on the revision it was verified against: a rule edited since makes it conflict.",
		Args: argsOrHelpJSON(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if from == "" {
				return flagValidationError{errors.New("--from is required")}
			}
			if cmd.Flags().Changed("apply") && apply < 1 {
				return flagValidationError{fmt.Errorf("--apply %d: candidates are numbered from 1", apply)}
			}
			sess, err := policySession()
			if err != nil {
				return err
			}
			body, _ := json.Marshal(map[string]any{"decision_id": from})
			data, ref, err := sess.policyCall(http.MethodPost, "/api/v1/policy/suggest", body, "", "")
			if err := policyErr(ref, err); err != nil {
				return err
			}
			var sug policy.Suggestion
			if err := json.Unmarshal(data, &sug); err != nil {
				return err
			}
			if apply > 0 {
				if apply > len(sug.Candidates) {
					return flagValidationError{fmt.Errorf("--apply %d: the suggestion has %d candidate(s)", apply, len(sug.Candidates))}
				}
				c := sug.Candidates[apply-1]
				payload, _ := json.Marshal(map[string]any{"ops": c.Ops, "decision_id": from})
				out, ref, err := sess.policyCall(http.MethodPatch, "/api/v1/policy/rules", payload, "", strconv.FormatUint(sug.Base, 10))
				if err := policyErr(ref, err); err != nil {
					return err
				}
				return printPolicyOutcome(cmd, out)
			}
			return printPolicyData(cmd, data, func() error {
				w := cmd.OutOrStdout()
				fmt.Fprintf(w, "Decision %s (policy revision %d)\n", sug.DecisionID, sug.Base)
				if len(sug.Candidates) == 0 {
					fmt.Fprintln(w, "No candidate change.")
				}
				for i, c := range sug.Candidates {
					fmt.Fprintf(w, "\n%d. [%s] %s\n", i+1, c.Label, c.Description)
					for _, op := range c.Ops {
						fmt.Fprintf(w, "   %s %s/%s\n", op.Op, op.Profile, op.ID)
					}
				}
				if sug.Note != "" {
					fmt.Fprintf(w, "\nNote: %s\n", sug.Note)
				}
				if len(sug.Candidates) > 0 {
					fmt.Fprintf(w, "\nApply one with: mcpproxy policy suggest --from %s --apply N\n", sug.DecisionID)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "Decision id of the refusal")
	cmd.Flags().IntVar(&apply, "apply", 0, "Submit candidate N (1-based)")
	return cmd
}
