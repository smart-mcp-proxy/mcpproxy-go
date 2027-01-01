package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tailscale/hujson"
	"gopkg.in/yaml.v3"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 104 FR-022: what `status` and `doctor` say about routing_mode "auto".

const (
	msgDecided       = "latest decision"
	msgNoSession     = "no decision yet: no auto-routed session has connected"
	msgNoUnscoped    = "no unscoped session has connected; latest scoped decision:"
	msgNoRetained    = "last decision expired; historical:"
	msgNotAuthorized = "no decision for this credential"
	msgNotReported   = "decision not reported by this daemon version"
	msgUnreadable    = "daemon responded but the decision could not be read"
	msgNoLive        = "no live decision available"
)

// autoRoutingReport is the `auto_routing` object of both commands.
type autoRoutingReport struct {
	Message      string              `json:"message"`
	State        string              `json:"state,omitempty"`
	BudgetTokens int                 `json:"budget_tokens,omitempty"`
	Decision     *autoroute.Decision `json:"decision,omitempty"`
	OtherScopes  int                 `json:"other_scopes,omitempty"`
	Warnings     []string            `json:"warnings,omitempty"`
	Notes        []string            `json:"notes,omitempty"`
}

// MarshalYAML gives the YAML output the keys of the JSON one.
func (rep *autoRoutingReport) MarshalYAML() (interface{}, error) {
	raw, err := json.Marshal(rep)
	if err != nil {
		return nil, err
	}
	var generic map[string]interface{}
	err = yaml.Unmarshal(raw, &generic)
	return generic, err
}

// fetchAutoRouting reads the decision of a daemon that serves servedMode; nil
// in the fixed modes. An error comes with the report that says so.
func fetchAutoRouting(ctx context.Context, client *cliclient.Client, servedMode string) (*autoRoutingReport, error) {
	if servedMode != config.RoutingModeAuto {
		return nil, nil
	}
	info, err := client.GetRouting(ctx)
	if err != nil {
		if errors.Is(err, cliclient.ErrUnauthorized) {
			return nil, err
		}
		return &autoRoutingReport{Message: msgUnreadable}, errUnreadable(err)
	}
	return newAutoRoutingReport(info), nil
}

func errUnreadable(err error) error {
	return config.NewStartupError(ExitCodeGeneralError, fmt.Sprintf("%s: %v", msgUnreadable, err))
}

func newAutoRoutingReport(info *cliclient.RoutingInfo) *autoRoutingReport {
	s := info.AutoRouting
	if s == nil || s.State == "" {
		return &autoRoutingReport{Message: msgNotReported}
	}
	rep := &autoRoutingReport{Message: msgDecided, State: s.State, BudgetTokens: s.BudgetTokens, Decision: s.Decision}
	switch s.State {
	case autoroute.StateNoSession:
		rep.Message = msgNoSession
	case autoroute.StateNoUnscoped:
		rep.Message = msgNoUnscoped
	case autoroute.StateNoRetained:
		rep.Message = msgNoRetained
	case autoroute.StateNoCurrentAuthorized:
		rep.Message = msgNotAuthorized
	default:
		if s.Decision == nil {
			rep.Message = msgNotReported
		}
	}
	if s.AdminView != nil {
		rep.OtherScopes = s.OtherScopes
		if s.OverriddenByEnvironment {
			rep.Notes = append(rep.Notes, "the budget is set by MCPPROXY_CONTEXT_BUDGET_TOKENS; context_budget_tokens has no effect")
		}
	}
	if d := s.Decision; d != nil && d.Reason == autoroute.BudgetBelowAll {
		rep.Warnings = append(rep.Warnings, "no tool surface fits context_budget_tokens; retrieve_compact is served anyway. Raise the budget or enable fewer tools")
	}
	for _, m := range []struct{ field, value, full string }{
		{"tool_response_mode", info.ToolResponseMode, config.ToolResponseModeFull},
		{"direct_tool_response_mode", info.DirectToolResponseMode, config.DirectToolResponseModeFull},
	} {
		if m.value != "" && m.value != m.full {
			rep.Notes = append(rep.Notes, fmt.Sprintf("%s is %q; it does not apply to /mcp while routing_mode is \"auto\"", m.field, m.value))
		}
	}
	return rep
}

// lines renders the report. The samples in docs/features/routing-modes.md are
// checked against it.
func (rep *autoRoutingReport) lines() []string {
	out := []string{"Auto routing: " + rep.Message}
	if d := rep.Decision; d != nil {
		out = append(out, decisionLines(d)...)
	}
	if rep.OtherScopes > 0 {
		out = append(out, fmt.Sprintf("  Other scopes:     %d (GET /api/v1/routing lists them)", rep.OtherScopes))
	}
	for _, w := range rep.Warnings {
		out = append(out, "  Warning: "+w)
	}
	for _, n := range rep.Notes {
		out = append(out, "  Note: "+n)
	}
	return out
}

func decisionLines(d *autoroute.Decision) []string {
	row := func(name, value string) string { return fmt.Sprintf("  %-17s %s", name+":", value) }
	scope := d.Scope.Category
	if d.Scope.Profile != "" {
		scope += " " + d.Scope.Profile
	}
	out := []string{
		row("Surface", fmt.Sprintf("%s (%s)", d.Rung, d.Reason)),
		row("Scope", scope),
		row("Budget", fmt.Sprintf("%d tokens, band %d%%", d.BudgetTokens, d.HysteresisPercent)),
	}
	for _, c := range d.Candidates {
		out = append(out, row(string(c.Rung), candidateText(c)))
	}
	previous := "no history"
	if p := d.PriorEligibility; p != nil {
		var fitted []string
		for rung, ok := range map[autoroute.Rung]bool{
			autoroute.DirectFull: p.DirectFull, autoroute.DirectDeferred: p.DirectDeferred, autoroute.RetrieveCompact: p.RetrieveCompact,
		} {
			if ok {
				fitted = append(fitted, string(rung))
			}
		}
		slices.Sort(fitted)
		if len(fitted) == 0 {
			fitted = []string{"none"}
		}
		previous = fmt.Sprintf("%s, eligible then: %s", d.PreviousRung, strings.Join(fitted, ", "))
		if d.Held {
			previous += "; kept by the band"
		}
	}
	decided := d.DecidedAt.UTC().Format(time.RFC3339)
	if d.Historical {
		decided += " (historical)"
	}
	out = append(out, row("Previous", previous), row("Decided", decided))
	if d.Revision != "" {
		out = append(out, row("Measured with", d.Encoding), row("Revision", d.Revision))
	}
	return out
}

func candidateText(c autoroute.Candidate) string {
	if c.Tokens == nil {
		return fmt.Sprintf("not measured (%s)", c.UnavailableReason)
	}
	fits := "not eligible"
	if c.Eligible {
		fits = "eligible"
	}
	n := func(v *int) int {
		if v == nil {
			return 0
		}
		return *v
	}
	return fmt.Sprintf("%d tokens, %s; lists %d tools (%d servers), reaches %d (%d servers)", *c.Tokens, fits,
		n(c.ListedTools), n(c.ListedServers), n(c.DiscoverableTools), n(c.DiscoverableServers))
}

// redactConfigError is a validation error as it may be shown: it can quote a
// value of the file.
func redactConfigError(err error, apiKey string) string {
	text := redactDoctorString(err.Error())
	if apiKey != "" {
		text = strings.ReplaceAll(text, apiKey, doctorRedactionMask)
	}
	return text
}

// unauthorizedError is exit 5: a daemon runs and refused the credential.
func unauthorizedError(d daemonDiscovery) error {
	return config.NewStartupError(ExitCodePermissionError,
		fmt.Sprintf("unauthorized: the daemon at %s refused the credential (tried: %s)", shownEndpoint(d.endpoint), d.keySource))
}

// shownEndpoint is endpoint without what MCPPROXY_TRAY_ENDPOINT may carry
// besides the address: a user, a password, a query.
func shownEndpoint(endpoint string) string {
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		return endpoint // a socket path
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "MCPPROXY_TRAY_ENDPOINT"
	}
	return u.Scheme + "://" + u.Host
}

// loadConfigOrDaemonAddress loads the configuration for a command that asks
// the daemon. A file that parses but fails validation does not stop it: with a
// daemon running, cfg then holds only the address and the key to ask with, and
// invalid is the finding to report beside the live state.
func loadConfigOrDaemonAddress(explicitPath string) (cfg *config.Config, invalid, err error) {
	cfg, err = loadCLIConfig(explicitPath)
	if err == nil {
		return cfg, nil, nil
	}
	address := daemonAddressOf(explicitPath)
	if address == nil {
		return nil, nil, err
	}
	// Probed also behind a socket: a stale socket file is no daemon.
	d := discoverDaemon(address, probeDaemonState)
	if d.state == daemonAbsent || probeDaemonState(d.endpoint, d.apiKey) == daemonAbsent {
		return nil, nil, err
	}
	return address, err, nil
}

// daemonAddressOf reads only what finding the daemon takes. nil when the file
// cannot be read, or is no JSON object and nothing else names the daemon: which
// one it is about is then a guess.
func daemonAddressOf(explicitPath string) *config.Config {
	path := resolveCLIConfigPath(explicitPath)
	if path == "" {
		// The search order of config.Load.
		path = config.GetConfigPath("")
		if _, err := os.Stat(config.ConfigFileName); err == nil {
			path = config.ConfigFileName
		}
		if named := os.Getenv("MCPP_CONFIG"); named != "" {
			path = named
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if std, err := hujson.Standardize(raw); err == nil { // comments, as the loader
		raw = std
	}
	var file map[string]json.RawMessage
	cfg := config.DefaultConfig()
	if err := json.Unmarshal(raw, &file); err != nil || file == nil {
		if dataDir == "" && !strings.HasPrefix(os.Getenv("MCPPROXY_TRAY_ENDPOINT"), "http") {
			return nil
		}
		if os.Getenv(config.EnvAPIKeyFile) != "" {
			return nil // which key files the loader refuses is in the file
		}
		file, cfg.Listen = nil, "" // the default port could be another daemon's
	}
	// A key reference is read only under the rules the loader would apply: with
	// a readable allow-list, and a known data_dir, whose secrets it adds.
	rulesKnown := true
	if dirs, ok := file["secret_file_dirs"]; ok {
		rulesKnown = json.Unmarshal(dirs, &cfg.SecretFileDirs) == nil
	}
	for key, field := range map[string]*string{"listen": &cfg.Listen, "data_dir": &cfg.DataDir, "api_key": &cfg.APIKey} {
		var value string
		if json.Unmarshal(file[key], &value) != nil || value == "" {
			continue
		}
		if !strings.Contains(value, "${") {
			*field = value
			continue
		}
		if key == "api_key" {
			*field = value // read below
			continue
		}
		// A reference is resolved by the loader only; the default stands in,
		// but it cannot tell which key files the loader refuses.
		if key == "data_dir" {
			rulesKnown = false
		}
		if key == "data_dir" && os.Getenv(config.EnvAPIKeyFile) != "" {
			return nil
		}
	}
	config.ApplyEnvOverrides(cfg)
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Dir(config.GetConfigPath(""))
	}
	if config.CheckAdminAPIKeyFile(cfg, path) != nil {
		return nil // the loader refuses that key file; do not send what it holds
	}
	if strings.Contains(cfg.APIKey, "${") {
		key := ""
		if rulesKnown {
			key, _ = config.ReadAPIKeyRef(cfg, path) // "" when it cannot be read
		}
		cfg.APIKey = key
	}
	if dataDir != "" { // after the check, as in loadCLIConfig
		cfg.DataDir = dataDir
	}
	return cfg
}
