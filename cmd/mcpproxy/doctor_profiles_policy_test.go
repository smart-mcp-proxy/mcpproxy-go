package main

import (
	"testing"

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
