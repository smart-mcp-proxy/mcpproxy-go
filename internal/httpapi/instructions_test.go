package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 146: the upstream instructions doors.

type instrTestController struct {
	scopeController
	mu        sync.Mutex
	calls     []string
	view      internalRuntime.InstructionsView
	viewErr   error
	approveFn func(ctx context.Context, server, hash, by string, inc int64) (bool, error)
	blockFn   func(ctx context.Context, server string, blocked bool, by string, inc int64) (bool, error)
	status    map[string]string
}

func (c *instrTestController) note(s string) {
	c.mu.Lock()
	c.calls = append(c.calls, s)
	c.mu.Unlock()
}

func (c *instrTestController) InstructionsView(server string) (internalRuntime.InstructionsView, error) {
	c.note("InstructionsView")
	v := c.view
	v.Server = server
	return v, c.viewErr
}

func (c *instrTestController) ApproveInstructionsReviewedAt(ctx context.Context, server, hash, by string, inc int64) (bool, error) {
	c.note("Approve")
	if c.approveFn == nil {
		return true, nil
	}
	return c.approveFn(ctx, server, hash, by, inc)
}

func (c *instrTestController) SetInstructionsBlockedAt(ctx context.Context, server string, blocked bool, by string, inc int64) (bool, error) {
	c.note(fmt.Sprintf("Block(%v)", blocked))
	if c.blockFn == nil {
		return true, nil
	}
	return c.blockFn(ctx, server, blocked, by, inc)
}

func (c *instrTestController) InstructionsStatusOf(server string) string { return c.status[server] }

func instrServer(t *testing.T, mutate func(*instrTestController)) (*instrTestController, *Server, string) {
	t.Helper()
	ctrl := &instrTestController{
		scopeController: scopeController{cfg: scopeFixtureConfig(false), servers: scopeFixtureServers(), withManagement: true},
	}
	if mutate != nil {
		mutate(ctrl)
	}
	srv, token := scopedAgentServer(t, ctrl, []string{"alpha"})
	return ctrl, srv, token
}

const instrBase = "/api/v1/servers/alpha/instructions"

func TestInstructions_AgentTokenRefusedOnEveryRoute(t *testing.T) {
	ctrl, srv, token := instrServer(t, nil)
	for _, rt := range []struct{ method, path, body string }{
		{http.MethodGet, instrBase, ""},
		{http.MethodPost, instrBase + "/approve", `{"expected_hash":"in1-x"}`},
		{http.MethodPost, instrBase + "/block", `{}`},
		{http.MethodPost, instrBase + "/unblock", `{}`},
	} {
		var code int
		var body string
		if rt.method == http.MethodGet {
			rec := skillsDo(t, srv, rt.method, rt.path, token)
			code, body = rec.Code, rec.Body.String()
		} else {
			rec := skillsPost(t, srv, rt.path, token, rt.body)
			code, body = rec.Code, rec.Body.String()
		}
		require.Equal(t, http.StatusForbidden, code, "%s %s: %s", rt.method, rt.path, body)
	}
	require.Empty(t, ctrl.calls, "no controller call before the admin gate")
}

func TestInstructions_GetShape(t *testing.T) {
	approved, prev := "Use the weather tools.", "Old text."
	_, srv, _ := instrServer(t, func(c *instrTestController) {
		c.view = internalRuntime.InstructionsView{Incarnation: 7, Served: true, Record: &storage.InstructionsRecord{
			Status: storage.InstructionsStatusChanged, Current: "New text.", CurrentHash: "in1-new", CurrentBytes: 9,
			Approved: &approved, ApprovedHash: "in1-app", ApprovedBy: "baseline",
			PreviousApproved: &prev, PreviousApprovedHash: "in1-old",
			ApprovedHistory: []storage.ApprovedInstructionsCopy{{Text: prev, Hash: "in1-old", ApprovedBy: "scan"}, {Text: approved, Hash: "in1-app", ApprovedBy: "baseline"}},
			Scan:            &storage.InstructionsScan{Hash: "in1-new", Verdict: "dangerous", Complete: true, Findings: []storage.InstructionsFinding{{Rule: "phrase.injection", Severity: "high"}}},
		}}
	})
	rec := skillsDo(t, srv, http.MethodGet, instrBase, scopeAdminAPIKey)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	d := scopeDecodeData(t, rec)
	require.Equal(t, "alpha", d["server"])
	require.EqualValues(t, 7, d["incarnation"])
	require.Equal(t, "changed", d["status"])
	require.Equal(t, true, d["served"])
	require.Equal(t, approved, d["approved"].(map[string]interface{})["text"])
	require.Equal(t, "scan", d["previous_approved"].(map[string]interface{})["approved_by"])
	require.Len(t, d["approved_history"], 2)
	require.Equal(t, "in1-new", d["current"].(map[string]interface{})["hash"])
	require.Len(t, d["scan"].(map[string]interface{})["findings"], 1)
	require.Nil(t, d["served_check"])
}

func TestInstructions_GetOffAndNone(t *testing.T) {
	_, srv, _ := instrServer(t, func(c *instrTestController) { c.view = internalRuntime.InstructionsView{Off: true} })
	d := scopeDecodeData(t, skillsDo(t, srv, http.MethodGet, instrBase, scopeAdminAPIKey))
	require.Equal(t, "off", d["status"])

	_, srv, _ = instrServer(t, nil)
	d = scopeDecodeData(t, skillsDo(t, srv, http.MethodGet, instrBase, scopeAdminAPIKey))
	require.Equal(t, "none", d["status"])
	require.Nil(t, d["approved"])
}

func TestInstructions_GetUnknownServerIs404(t *testing.T) {
	_, srv, _ := instrServer(t, func(c *instrTestController) {
		c.viewErr = fmt.Errorf("%w: ghost", internalRuntime.ErrServerNotFound)
	})
	rec := skillsDo(t, srv, http.MethodGet, instrBase, scopeAdminAPIKey)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestInstructions_ApprovePassesBinding(t *testing.T) {
	var gotHash, gotBy string
	var gotInc int64
	_, srv, _ := instrServer(t, func(c *instrTestController) {
		c.approveFn = func(_ context.Context, _ string, hash, by string, inc int64) (bool, error) {
			gotHash, gotBy, gotInc = hash, by, inc
			return true, nil
		}
	})
	rec := skillsPost(t, srv, instrBase+"/approve", scopeAdminAPIKey, `{"expected_hash":"in1-abc","expected_incarnation":7}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	d := scopeDecodeData(t, rec)
	require.Equal(t, "approved", d["status"])
	require.Equal(t, true, d["changed"])
	require.Equal(t, "in1-abc", gotHash)
	require.Equal(t, "api", gotBy)
	require.EqualValues(t, 7, gotInc)
}

func TestInstructions_ApproveErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		err  error
		code int
		ec   string
	}{
		{"missing hash", `{}`, nil, http.StatusBadRequest, ""},
		{"negative incarnation", `{"expected_hash":"in1-a","expected_incarnation":-1}`, nil, http.StatusBadRequest, ""},
		{"unknown field", `{"expected_hash":"in1-a","x":1}`, nil, http.StatusBadRequest, ""},
		{"replaced", `{"expected_hash":"in1-a"}`, commitview.ErrServerReplaced, http.StatusConflict, ""},
		{"unusable", `{"expected_hash":"in1-a"}`, fmt.Errorf("%w: x", internalRuntime.ErrInstructionsUnusable), http.StatusUnprocessableEntity, "instructions_unusable"},
		{"stale", `{"expected_hash":"in1-a"}`, &internalRuntime.StaleInstructionsReviewError{Server: "alpha", Expected: "in1-a", CurrentHash: "in1-b"}, http.StatusConflict, "review_out_of_date"},
		{"not found", `{"expected_hash":"in1-a"}`, fmt.Errorf("%w: alpha", internalRuntime.ErrServerNotFound), http.StatusNotFound, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, srv, _ := instrServer(t, func(c *instrTestController) {
				c.approveFn = func(context.Context, string, string, string, int64) (bool, error) { return false, tc.err }
			})
			rec := skillsPost(t, srv, instrBase+"/approve", scopeAdminAPIKey, tc.body)
			require.Equal(t, tc.code, rec.Code, rec.Body.String())
			if tc.ec != "" {
				b := errBody(t, rec)
				require.Equal(t, tc.ec, b["error_code"])
				if tc.ec == "review_out_of_date" {
					require.Equal(t, "changed", b["stale"].(map[string]interface{})["instructions"])
					require.Equal(t, "in1-b", b["current_hash"])
				}
			}
			if tc.name == "replaced" {
				require.Contains(t, rec.Body.String(), "server_replaced")
			}
		})
	}
}

func TestInstructions_BlockAndUnblock(t *testing.T) {
	var got []bool
	var gotInc int64
	ctrl, srv, _ := instrServer(t, func(c *instrTestController) {
		c.blockFn = func(_ context.Context, _ string, blocked bool, _ string, inc int64) (bool, error) {
			got = append(got, blocked)
			gotInc = inc
			return true, nil
		}
	})
	rec := skillsPost(t, srv, instrBase+"/block", scopeAdminAPIKey, `{"expected_incarnation":3}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "blocked", scopeDecodeData(t, rec)["status"])
	require.EqualValues(t, 3, gotInc)
	rec = skillsPost(t, srv, instrBase+"/unblock", scopeAdminAPIKey, ``)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []bool{true, false}, got)
	require.Contains(t, ctrl.calls, "Block(true)")
}

func TestInstructions_StatusOnServerPayloadIsAdminOnly(t *testing.T) {
	_, srv, token := instrServer(t, func(c *instrTestController) {
		c.status = map[string]string{"alpha": "changed"}
	})
	find := func(key string) map[string]interface{} {
		rec := skillsDo(t, srv, http.MethodGet, "/api/v1/servers", key)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		for _, s := range scopeDecodeData(t, rec)["servers"].([]interface{}) {
			m := s.(map[string]interface{})
			if m["name"] == "alpha" {
				return m
			}
		}
		t.Fatalf("alpha missing")
		return nil
	}
	require.Equal(t, "changed", find(scopeAdminAPIKey)["instructions_status"])
	_, has := find(token)["instructions_status"]
	require.False(t, has, "a scoped caller never sees instructions_status")
}

// The terminology family mirrors the record and display statuses.
func TestInstructions_TerminologyMirrorsStorage(t *testing.T) {
	require.Equal(t, storage.InstructionsStatusChecking, contracts.InstructionsStatusChecking)
	require.Equal(t, storage.InstructionsStatusPending, contracts.InstructionsStatusPending)
	require.Equal(t, storage.InstructionsStatusApproved, contracts.InstructionsStatusApproved)
	require.Equal(t, storage.InstructionsStatusChanged, contracts.InstructionsStatusChanged)
	require.Equal(t, storage.InstructionsStatusUnusable, contracts.InstructionsStatusUnusable)
	require.Equal(t, storage.InstructionsStatusAbsent, contracts.InstructionsStatusAbsent)
	require.Equal(t, internalRuntime.InstructionsDisplayNone, contracts.InstructionsStatusNone)
	require.Equal(t, internalRuntime.InstructionsDisplayBlocked, contracts.InstructionsStatusBlocked)
	require.Equal(t, internalRuntime.InstructionsDisplayOff, contracts.InstructionsStatusOff)
}

// An explicitly empty expected_instructions_hash is a binding (a mismatch),
// never "no binding".
func TestInstructions_SecurityApproveEmptyHashIsABinding(t *testing.T) {
	var req securityApproveRequest
	require.NoError(t, json.Unmarshal([]byte(`{"expected_instructions_hash":""}`), &req))
	require.NotNil(t, req.ExpectedInstructionsHash)
	require.NoError(t, json.Unmarshal([]byte(`{}`), &req))
}

// A blocked record still waiting for review reports instructions_pending.
func TestInstructions_ApproveOutcomePendingWhenBlocked(t *testing.T) {
	_, srv, _ := instrServer(t, func(c *instrTestController) {
		c.view = internalRuntime.InstructionsView{Record: &storage.InstructionsRecord{Status: storage.InstructionsStatusPending, Blocked: true}}
	})
	resp := map[string]interface{}{}
	srv.addInstructionsOutcome(resp, "alpha")
	require.Equal(t, true, resp["instructions_pending"])
}
