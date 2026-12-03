package audit

import (
	"strings"
	"testing"
)

func TestLooksLikeCredential(t *testing.T) {
	for _, s := range []string{
		"mcp_agt_" + strings.Repeat("a1B2", 8),
		"ghp_" + strings.Repeat("x", 36),
		"github_pat_" + strings.Repeat("A", 30),
		"prefix-sk-ant-abcdefghijkl",
		"-----BEGIN PRIVATE KEY-----",
	} {
		if !LooksLikeCredential(s) {
			t.Errorf("LooksLikeCredential(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "a1b2c3d4-e5f6-7890-abcd-ef1234567890", "rest-rid-1", "my-run-42"} {
		if LooksLikeCredential(s) {
			t.Errorf("LooksLikeCredential(%q) = true, want false", s)
		}
	}
}
