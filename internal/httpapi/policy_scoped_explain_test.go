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
		switch {
		case q.Token != "" && q.AsProfile != "":
			// The token under the selected profile (Spec 149: its identity
			// reaches the rules).
			key, name = q.AsProfile, q.AsProfile
		case q.Token != "":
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

	// The reverse: the base profile hides the tool, the selection allows it.
	verdicts["token"] = profile.ExplainVerdictHidden
	verdicts["narrow"] = profile.ExplainVerdictAllowed
	hiddenByRule := explain
	explain = func(ctx context.Context, q ExplainRequest) (*internalRuntime.AccessExplanation, error) {
		out, err := hiddenByRule(ctx, q)
		if out != nil && out.Verdict == profile.ExplainVerdictHidden {
			out.FirstFailure = profile.StepToolRule
		}
		return out, err
	}
	if got := ScopedExplain(context.Background(), explain, tok, "narrow", "s:t"); got == nil || got.Verdict != profile.ExplainVerdictAllowed {
		t.Fatalf("a selection that allows the tool must answer for it, got %+v", got)
	}
	// A credential-level refusal still holds under any profile.
	permDenied := func(ctx context.Context, q ExplainRequest) (*internalRuntime.AccessExplanation, error) {
		if q.Token != "" {
			return &internalRuntime.AccessExplanation{Verdict: profile.ExplainVerdictBlocked, FirstFailure: profile.StepTokenPermission, Profile: internalRuntime.ExplainProfileView{Name: "wide"}}, nil
		}
		return &internalRuntime.AccessExplanation{Verdict: profile.ExplainVerdictAllowed, Profile: internalRuntime.ExplainProfileView{Name: q.Profile}}, nil
	}
	if got := ScopedExplain(context.Background(), permDenied, tok, "narrow", "s:t"); got == nil || got.FirstFailure != profile.StepTokenPermission {
		t.Fatalf("token permission refusal lost: %+v", got)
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

	// A tool held for approval is not shown to agents, even when an earlier
	// step fails first.
	held := func(context.Context, ExplainRequest) (*internalRuntime.AccessExplanation, error) {
		return &internalRuntime.AccessExplanation{Verdict: profile.ExplainVerdictBlocked, FirstFailure: profile.StepTokenPermission,
			Steps: []internalRuntime.ExplainStepView{
				{Step: profile.StepTokenPermission, Status: profile.AccessStepFail},
				{Step: profile.StepToolApproval, Status: profile.AccessStepFail},
			}}, nil
	}
	if got := ScopedExplain(context.Background(), held, grant, "wide", "s:t"); got != nil {
		t.Fatalf("held tool: %+v", got)
	}
}
