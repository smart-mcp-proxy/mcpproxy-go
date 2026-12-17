package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qapilot"
)

// Spec 149 T151: every qapilot ask scenario on a real proxy with fixture
// clients. The model (qapilot.AskBlockReason) says whether the call
// dispatches and which block reason its refusal row carries.
func TestQAPilot_AskScenarios(t *testing.T) {
	for _, sc := range qapilot.AskScenarios {
		t.Run(sc.ID, func(t *testing.T) {
			qapilot.Track(t, "policy/ask/"+sc.ID, sc.Requirements...)
			f := newAskFixture(t)
			var ctx context.Context
			if sc.Client == "" {
				ctx = f.botCtx(t)
			} else {
				ctx = f.clientCtx(t, sc.Client)
			}
			var answer *mcp.ElicitationResult
			switch sc.Answer {
			case qapilot.AskApprove:
				answer = approveTrue
			case qapilot.AskAcceptFalse:
				answer = elicitAnswer(mcp.ElicitationResponseActionAccept, map[string]any{"approve": false})
			case qapilot.AskDecline:
				answer = elicitAnswer(mcp.ElicitationResponseActionDecline, nil)
			case qapilot.AskCancel:
				answer = elicitAnswer(mcp.ElicitationResponseActionCancel, nil)
			}
			args := map[string]any{"amount": 7}
			var res *mcp.CallToolResult
			if sc.Modern {
				caps := &mcp.ClientCapabilities{}
				if sc.Elicitation {
					caps = &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{Form: &struct{}{}}}
				}
				ctx = modern(ctx, caps)
				res = f.askCall(t, ctx, "act", args, mcp.MultiRoundTripParams{})
				if res.ResultType == mcp.ResultTypeInputRequired {
					require.NotNil(t, answer, "%s: a session that cannot be asked was prompted", sc.ID)
					res = f.askCall(t, ctx, "act", args, answerWith(modernPrompt(t, res), answer))
				}
			} else {
				sess := &fakeElicitSession{id: "qp-" + sc.ID, name: "claude-code", answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
					if answer == nil {
						return nil, fmt.Errorf("%s: a session that cannot be asked was prompted", sc.ID)
					}
					return answer, nil
				}}
				if sc.Elicitation {
					sess.caps = formCaps()
				}
				res = f.askCall(t, legacy(ctx, sess), "act", args, mcp.MultiRoundTripParams{})
				if sc.Answer == qapilot.AskNoPromptShown {
					require.Zero(t, sess.promptCount(), "%s: nothing is sent to the client", sc.ID)
				}
			}

			want := qapilot.AskBlockReason(sc)
			if want == "" {
				require.False(t, res.IsError, "%s: %s", sc.ID, askText(res))
				require.Equal(t, 1, f.upCalls("act"), "%s dispatches once", sc.ID)
				return
			}
			require.True(t, res.IsError, "%s must refuse: %s", sc.ID, askText(res))
			require.Zero(t, f.upCalls("act"), "%s: a refused call reaches the upstream zero times", sc.ID)
			id := decisionIDFromText(askText(res))
			require.NotEmpty(t, id, askText(res))
			rec, err := f.rt.StorageManager().GetActivity(id)
			require.NoError(t, err)
			require.Equal(t, want, rec.BlockReason, "%s block reason", sc.ID)
			require.NotNil(t, rec.PolicyRule)
			require.Equal(t, askRule, rec.PolicyRule.RuleID)
		})
	}
}
