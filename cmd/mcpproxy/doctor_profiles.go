package main

// Doctor checks for profiles and clients (Spec 108-g, FR-025, US5-4).
//
// Both checks are derived ONLY from the warnings of GET /api/v1/clients. The
// server computes them with the one BindingBypassable evaluator and the
// persisted credential observation, so doctor, the REST warning and the API
// refusal cannot disagree, and doctor never reads a client config (no macOS
// App-Data prompt).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// profileCheck is one entry of the additive `profile_checks` JSON key.
type profileCheck struct {
	ID       string               `json:"id"`
	Status   string               `json:"status"` // ok | warn | info | skipped
	Message  string               `json:"message"`
	Bindings []runtime.BindingRef `json:"bindings,omitempty"`
	Fixes    []runtime.GuardFix   `json:"fixes,omitempty"`
}

const (
	checkBindingBypass = "profiles.binding_bypass"
	checkAdminKey      = "connect.admin_key_in_client_config"
	checkAdminKeyInfo  = "connect.admin_key_unchecked"
)

// Fix kinds of the admin-key remediation (additive to the guard fix kinds).
const (
	fixUpgradeAdminKeyHolders = "upgrade_admin_key_holders"
	fixRotateAdminAPIKey      = "rotate_admin_api_key"
)

// collectProfileChecks reads GET /clients once and derives the checks. An older
// daemon or the server edition (no /clients) yields skipped entries with the
// reason.
func collectProfileChecks(client *cliclient.Client) []profileCheck {
	sess := &restSession{client: client}
	checks := collectClientChecks(sess)
	// The policy findings come from /status, so they do not depend on /clients
	// (the server edition has none).
	if pcs, ok := collectPolicyCheck(sess); ok {
		checks = append(checks, pcs...)
	}
	return checks
}

func collectClientChecks(sess *restSession) []profileCheck {
	data, ref, err := sess.call(http.MethodGet, "/api/v1/clients", nil)
	if err != nil || ref != nil {
		reason := "GET /api/v1/clients failed"
		switch {
		case ref != nil && ref.Status == http.StatusNotFound:
			reason = "not available on this edition or daemon (GET /api/v1/clients answered 404)"
		case ref != nil:
			reason = ref.Error
		case err != nil:
			reason = err.Error()
		}
		return []profileCheck{
			{ID: checkBindingBypass, Status: "skipped", Message: reason},
			{ID: checkAdminKey, Status: "skipped", Message: reason},
		}
	}
	var list struct {
		Clients []struct {
			ID              string `json:"id"`
			Kind            string `json:"kind"`
			Connected       bool   `json:"connected"`
			CredentialState string `json:"credential_state"`
		} `json:"clients"`
		Warnings []runtime.Warning `json:"warnings"`
	}
	if json.Unmarshal(data, &list) != nil {
		return []profileCheck{
			{ID: checkBindingBypass, Status: "skipped", Message: "unexpected GET /api/v1/clients response"},
			{ID: checkAdminKey, Status: "skipped", Message: "unexpected GET /api/v1/clients response"},
		}
	}

	bypass := profileCheck{ID: checkBindingBypass, Status: "ok", Message: "no client binding can be bypassed without auth"}
	var holders []string
	for _, w := range list.Warnings {
		switch w.Code {
		case profile.WarningAnonymousDeniedByBindingGuard:
			bypass = profileCheck{ID: checkBindingBypass, Status: "warn", Message: w.Message, Bindings: w.Bindings, Fixes: w.Fixes}
		case profile.WarningClientHoldsAdminKey:
			holders = append(holders, w.ClientID)
		}
	}
	adminKey := profileCheck{ID: checkAdminKey, Status: "ok", Message: "no client is known to hold the admin API key"}
	if len(holders) > 0 {
		adminKey = profileCheck{
			ID: checkAdminKey, Status: "warn",
			Message: fmt.Sprintf("%s hold the admin API key in their config: %s", countNoun(len(holders), "client"), strings.Join(holders, ", ")),
			Fixes:   []runtime.GuardFix{{Kind: fixUpgradeAdminKeyHolders}, {Kind: fixRotateAdminAPIKey}},
		}
	}
	checks := []profileCheck{bypass, adminKey}

	unchecked := 0
	for _, c := range list.Clients {
		if c.Connected && c.Kind == "supported" && c.CredentialState == string(profile.CredentialStateUnknown) {
			unchecked++
		}
	}
	if unchecked > 0 {
		checks = append(checks, profileCheck{
			ID: checkAdminKeyInfo, Status: "info",
			Message: fmt.Sprintf("%d connected %s never checked for the admin key; run mcpproxy client upgrade-admin-key-holders (preview only) to check",
				unchecked, plural2(unchecked, "client was", "clients were")),
		})
	}
	return checks
}

func countNoun(n int, noun string) string {
	return fmt.Sprintf("%d %s%s", n, noun, plural(n))
}

func plural2(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func profileChecksWarn(checks []profileCheck) bool {
	for _, c := range checks {
		if c.Status == "warn" {
			return true
		}
	}
	return false
}

// printProfileChecksSection prints the `Profiles & clients` section after the
// attention list. Nothing is printed when the checks were not collected.
func printProfileChecksSection(checks []profileCheck) {
	if len(checks) == 0 {
		return
	}
	fmt.Println("👥 Profiles & clients")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	for _, c := range checks {
		mark := map[string]string{"ok": "✓", "warn": "⚠", "info": "ℹ", "skipped": "–"}[c.Status]
		fmt.Printf("%s %s: %s\n", mark, c.ID, c.Message)
		if len(c.Bindings) > 0 {
			fmt.Println("  Bindings:")
			for _, b := range c.Bindings {
				fmt.Printf("    - %s → %s (%s)\n", b.ClientID, profileOrAll(b.Profile), b.Mode)
			}
		}
		name := ""
		if len(c.Bindings) > 0 {
			name = c.Bindings[0].Profile
		}
		for i, f := range c.Fixes {
			fmt.Printf("  Fix: %s\n", doctorFixLine(f, name, i+1))
		}
	}
	fmt.Println()
}

// doctorFixLine renders one fix; the admin-key remediation is two ordered steps.
func doctorFixLine(f runtime.GuardFix, bindingProfile string, step int) string {
	switch f.Kind {
	case fixUpgradeAdminKeyHolders:
		return fmt.Sprintf("%d. mcpproxy client upgrade-admin-key-holders", step)
	case fixRotateAdminAPIKey:
		return fmt.Sprintf("%d. rotate the admin API key (set a new api_key and restart): %s", step, adminKeyDocsURL)
	}
	return guardFixLine(f, bindingProfile)
}

// checkPolicyFile is the Spec 149 policy file health (T046), read from the
// policy block of GET /api/v1/status. An older daemon has no block: no check.
const checkPolicyFile = "policy.file"

func collectPolicyCheck(sess *restSession) ([]profileCheck, bool) {
	data, ref, err := sess.call(http.MethodGet, "/api/v1/status", nil)
	if err != nil || ref != nil {
		return nil, false
	}
	var st struct {
		Policy *runtime.PolicyHealth `json:"policy"`
	}
	if json.Unmarshal(data, &st) != nil || st.Policy == nil {
		return nil, false
	}
	return append([]profileCheck{policyCheckOf(*st.Policy)}, policyNoticeChecks(*st.Policy, time.Now())...), true
}

// checkPolicyNotice prefixes the id of a one-time notice finding.
const checkPolicyNotice = "policy.notice"

// policyNoticeMaxAge is how long a notice is shown when never dismissed.
const policyNoticeMaxAge = 30 * 24 * time.Hour

// policyMigrationNoticeText is the one sentence every surface shows after the
// first-start migration (the Web UI and the tray carry the same words).
func policyMigrationNoticeText(path, backup string) string {
	t := "Your profiles now live in " + path + ". Access is unchanged."
	if backup != "" {
		t += " A backup of the previous configuration is at " + backup + "."
	}
	return t
}

// policyNoticeChecks turns undismissed notices younger than 30 days into
// informational findings.
func policyNoticeChecks(h runtime.PolicyHealth, now time.Time) []profileCheck {
	var out []profileCheck
	for _, n := range h.Notices {
		if n.ID != "policy_migration" || now.Sub(n.At) > policyNoticeMaxAge {
			continue
		}
		out = append(out, profileCheck{
			ID:      checkPolicyNotice + "." + n.ID,
			Status:  "info",
			Message: policyMigrationNoticeText(h.Path, n.Backup) + " Dismiss with: mcpproxy policy notices dismiss " + n.ID,
		})
	}
	return out
}

// policyCheckOf turns the policy health block into a doctor check.
func policyCheckOf(h runtime.PolicyHealth) profileCheck {
	c := profileCheck{ID: checkPolicyFile, Status: "ok"}
	switch h.State {
	case runtime.PolicyStateOK:
		c.Message = fmt.Sprintf("policy file %s is in force (revision %d)", h.Path, h.Revision)
	case runtime.PolicyStateNoPolicy:
		c.Status, c.Message = "info", "no policy file: no profiles or bindings are configured"
	case runtime.PolicyStateInvalidFile:
		c.Status = "warn"
		c.Message = fmt.Sprintf("policy file %s is not in force: %s (revision %d stays in force)", h.Path, h.Error, h.Revision)
	case runtime.PolicyStateConflictFile:
		c.Status = "warn"
		c.Message = fmt.Sprintf("an edit of the policy file was saved as %s; compare it with %s and apply what is still wanted", h.ConflictFile, h.Path)
	case runtime.PolicyStateMirrorEdited:
		c.Status = "warn"
		c.Message = "profiles or anonymous_profile were edited in the config file and were rewritten; edit " + h.Path + " instead"
	default:
		c.Status, c.Message = "info", "policy state "+h.State
	}
	return c
}
