package audit_test

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
)

// Spec 145 FR-033: a remote browser-login token is caller kind oauth, keyed
// by grant id, with no owner identity.
func TestNewAuthz_OAuthCallerCarriesGrantID(t *testing.T) {
	sum, n := argsHash(`{}`)
	att := baseAttempt()
	att.ArgsSHA256, att.ArgsBytes = sum, n
	line, err := audit.NewAuthz(audit.AuthzInput{
		Ts: fixedTS, Attempt: att, Decision: "allow", Reason: "none",
		Caller: audit.Caller{Kind: "oauth", TokenName: "remote:abc", TokenPrefix: "mcp_rat_ab12", ProfilePin: "phone", GrantID: "G1234567890abcdefghijk"},
	})
	if err != nil {
		t.Fatalf("NewAuthz: %v", err)
	}
	validateAgainstPublishedSchema(t, line)
	caller := decodeLine(t, line)["caller"].(map[string]interface{})
	if caller["kind"] != "oauth" || caller["grant_id"] != "G1234567890abcdefghijk" {
		t.Fatalf("caller = %v", caller)
	}
}

func TestNegativeFixtures_OAuthCaller(t *testing.T) {
	sch := publishedSchema(t)
	cases := map[string]map[string]interface{}{
		"oauth without grant_id":     {"kind": "oauth", "token_name": "t", "token_prefix": "mcp_rat_ab12"},
		"oauth without token_prefix": {"kind": "oauth", "token_name": "t", "grant_id": "g"},
		"oauth without token_name":   {"kind": "oauth", "token_prefix": "mcp_rat_ab12", "grant_id": "g"},
		"oauth with user_id":         {"kind": "oauth", "token_name": "t", "token_prefix": "mcp_rat_ab12", "grant_id": "g", "user_id": "u1"},
		"agent_token with grant_id":  {"kind": "agent_token", "token_name": "t", "token_prefix": "mcp_agt_ab12", "grant_id": "g"},
	}
	for name, caller := range cases {
		t.Run(name, func(t *testing.T) {
			mustFail(t, sch, baseAuthzFixture(map[string]interface{}{"caller": caller}), name)
		})
	}
}
