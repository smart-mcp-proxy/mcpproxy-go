package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

func TestPolicyCheckOf(t *testing.T) {
	cases := map[string]string{
		runtime.PolicyStateOK:           "ok",
		runtime.PolicyStateNoPolicy:     "info",
		runtime.PolicyStateInvalidFile:  "warn",
		runtime.PolicyStateConflictFile: "warn",
		runtime.PolicyStateMirrorEdited: "warn",
	}
	for state, want := range cases {
		c := policyCheckOf(runtime.PolicyHealth{State: state, Revision: 3, Path: "/p/policy.yaml", Error: "boom", ConflictFile: "/p/c"})
		assert.Equal(t, want, c.Status, state)
		assert.Equal(t, checkPolicyFile, c.ID)
		assert.NotEmpty(t, c.Message)
	}
}

func TestPolicyNoticeChecks(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	h := runtime.PolicyHealth{State: runtime.PolicyStateOK, Path: "/p/policy.yaml", Notices: []runtime.PolicyNotice{
		{ID: "policy_migration", Revision: 1, Backup: "/c/mcp_config.json.pre-policy.x.bak", At: now.Add(-24 * time.Hour)},
	}}
	got := policyNoticeChecks(h, now)
	if assert.Len(t, got, 1) {
		assert.Equal(t, "info", got[0].Status)
		assert.Equal(t, checkPolicyNotice+".policy_migration", got[0].ID)
		assert.Equal(t, "Your profiles now live in /p/policy.yaml. Access is unchanged. A backup of the previous configuration is at /c/mcp_config.json.pre-policy.x.bak. Dismiss with: mcpproxy policy notices dismiss policy_migration", got[0].Message)
	}

	h.Notices[0].At = now.Add(-31 * 24 * time.Hour)
	assert.Empty(t, policyNoticeChecks(h, now), "older than 30 days")
	assert.Empty(t, policyNoticeChecks(runtime.PolicyHealth{}, now), "no notices")

	// A notice this build does not know is skipped, not printed.
	h.Notices = []runtime.PolicyNotice{{ID: "other", At: now}}
	assert.Empty(t, policyNoticeChecks(h, now))
}
