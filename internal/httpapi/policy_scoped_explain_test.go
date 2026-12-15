package httpapi

import (
	"context"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Round-2 review: a scoped explain answers for the profile in force for the
// request, never only for the credential's base binding.
func TestScopedExplain_FollowsTheEffectiveProfile(t *testing.T) {
	// The token's base profile "wide" allows the tool; the session selected
	// "narrow", which denies it (hidden).
	verdicts := map[string]profile.ExplainVerdict{"token": profile.ExplainVerdictAllowed, "wide": profile.ExplainVerdictAllowed, "narrow": profile.ExplainVerdictHidden}
	var asked []string
	explain := func(_ context.Context, q ExplainRequest) (*internalRuntime.AccessExplanation, error) {
		key := q.Profile
		name := q.Profile
		if q.Token != "" {
			key, name = "token", "wide"
		}
		asked = append(asked, key)
		return &internalRuntime.AccessExplanation{Verdict: verdicts[key], Profile: internalRuntime.ExplainProfileView{Name: name}}, nil
	}
	tok := &auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "a1"}

	if got := ScopedExplain(context.Background(), explain, tok, "wide", "s:t"); got == nil || got.Verdict != profile.ExplainVerdictAllowed {
		t.Fatalf("base profile: %+v", got)
	}
	if got := ScopedExplain(context.Background(), explain, tok, "narrow", "s:t"); got != nil {
		t.Fatalf("a selection that hides the tool must answer not found, got %+v", got)
	}

	// A browser-login grant has no stored credential: only the profile counts.
	asked = nil
	grant := &auth.AuthContext{Type: auth.AuthTypeAgent, ClientID: "cursor", GrantID: "g1"}
	if got := ScopedExplain(context.Background(), explain, grant, "wide", "s:t"); got == nil {
		t.Fatal("grant: tool visible in its profile")
	}
	if len(asked) != 1 || asked[0] != "wide" {
		t.Fatalf("grant evaluated %v", asked)
	}

	// A tool held for approval is not shown to agents.
	held := func(context.Context, ExplainRequest) (*internalRuntime.AccessExplanation, error) {
		return &internalRuntime.AccessExplanation{Verdict: profile.ExplainVerdictBlocked, FirstFailure: profile.StepToolApproval}, nil
	}
	if got := ScopedExplain(context.Background(), held, grant, "wide", "s:t"); got != nil {
		t.Fatalf("held tool: %+v", got)
	}
}
