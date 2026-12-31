package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// usageWindowController serves records like the real store (newest first, the
// filter's limit honoured) and reports a retention state.
type usageWindowController struct {
	scopeParamsController
	completeSince time.Time
	untracked     bool
	stateErr      error
	// stall keeps the stream open until the scan gives up.
	stall bool
}

func (c *usageWindowController) StreamActivities(ctx context.Context, f storage.ActivityFilter) <-chan *storage.ActivityRecord {
	c.lastFilter = f
	ch := make(chan *storage.ActivityRecord)
	go func() {
		defer close(ch)
		sent := 0
		for _, r := range c.records {
			if !f.Matches(r) {
				continue
			}
			if f.Limit > 0 && sent == f.Limit {
				return
			}
			select {
			case ch <- r:
				sent++
			case <-ctx.Done():
				return
			}
		}
		if c.stall {
			<-ctx.Done()
		}
	}()
	return ch
}

func (c *usageWindowController) ActivityCompleteSince() (time.Time, bool, error) {
	return c.completeSince, !c.untracked, c.stateErr
}

func newUsageWindowController(records ...*storage.ActivityRecord) *usageWindowController {
	lifetime := internalRuntime.NewUsageAggregate()
	for _, r := range records {
		lifetime.Apply(r)
	}
	return &usageWindowController{
		scopeParamsController: scopeParamsController{records: records, lifetime: lifetime},
	}
}

func usageRec(server, tool string, age time.Duration, mut func(*storage.ActivityRecord)) *storage.ActivityRecord {
	return attribRecord(fmt.Sprintf("%s-%s-%s", server, tool, age), server, tool, func(r *storage.ActivityRecord) {
		r.Timestamp = time.Now().UTC().Add(-age)
		r.DurationMs = 3
		if mut != nil {
			mut(r)
		}
	})
}

func getUsage(t *testing.T, ctrl *usageWindowController, query string) contracts.UsageAggregateResponse {
	t.Helper()
	srv := scopeParamsAdminServer(t, &ctrl.scopeParamsController)
	srv.controller = ctrl
	var out struct {
		Data contracts.UsageAggregateResponse `json:"data"`
	}
	rec := scopeGetJSON(t, srv, "/api/v1/activity/usage?"+query, scopeAdminAPIKey, &out)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return out.Data
}

// The acceptance fixture of #2435: ten calls before the window, three in it.
func TestUsageWindowBasis_CountsOnlyTheWindow(t *testing.T) {
	var records []*storage.ActivityRecord
	for i := 0; i < 3; i++ {
		records = append(records, usageRec("alpha", "echo", time.Duration(i+1)*time.Hour, nil))
	}
	for i := 0; i < 10; i++ {
		records = append(records, usageRec("alpha", "echo", time.Duration(48+i)*time.Hour, nil))
	}
	ctrl := newUsageWindowController(records...)

	lifetime := getUsage(t, ctrl, "window=24h")
	require.Len(t, lifetime.Tools, 1)
	assert.EqualValues(t, 13, lifetime.Tools[0].Calls, "the default still counts the lifetime")
	assert.Empty(t, lifetime.Basis)
	assert.Nil(t, lifetime.WindowStats)
	assert.Nil(t, lifetime.Tools[0].Outcomes)
	assert.Equal(t, lifetime.Tools, getUsage(t, ctrl, "window=24h&basis=lifetime").Tools)

	day := getUsage(t, ctrl, "window=24h&basis=window")
	require.Len(t, day.Tools, 1)
	assert.EqualValues(t, 3, day.Tools[0].Calls)
	assert.EqualValues(t, 3, day.TotalCalls)
	assert.Equal(t, "window", day.Basis)
	require.NotNil(t, day.WindowStats)
	assert.EqualValues(t, 3, day.WindowStats.ToolCalls)
	assert.Equal(t, contracts.UsageCoverageComplete, day.WindowStats.Coverage)
	require.NotNil(t, day.WindowStats.WindowStart)
	assert.Equal(t, 24*time.Hour, day.WindowStats.WindowEnd.Sub(*day.WindowStats.WindowStart))

	assert.EqualValues(t, 13, getUsage(t, ctrl, "window=7d&basis=window").Tools[0].Calls)
	all := getUsage(t, ctrl, "window=all&basis=window")
	assert.EqualValues(t, 13, all.Tools[0].Calls)
	assert.Nil(t, all.WindowStats.WindowStart)
	assert.Equal(t, contracts.UsageCoverageComplete, all.WindowStats.Coverage, "nothing was ever removed")
}

// A call in the first, partly covered hour is in the tool row, so it must be in
// the timeline and the headline too.
func TestUsageWindowBasis_FirstHourIsInTheTotals(t *testing.T) {
	ctrl := newUsageWindowController(usageRec("alpha", "echo", 24*time.Hour-time.Second, nil))
	got := getUsage(t, ctrl, "window=24h&basis=window")
	require.Len(t, got.Tools, 1)
	assert.EqualValues(t, 1, got.TotalCalls)
	require.Len(t, got.Timeline, 1)
}

func TestUsageWindowBasis_OutcomesCountEachAttemptOnce(t *testing.T) {
	failed := func(class, domain string) func(*storage.ActivityRecord) {
		return func(r *storage.ActivityRecord) {
			r.Status, r.ErrorClass, r.FaultDomain = storage.ActivityStatusError, class, domain
		}
	}
	zero := int64(0)
	ctrl := newUsageWindowController(
		usageRec("alpha", "echo", 1*time.Minute, func(r *storage.ActivityRecord) { r.DurationMs, r.DurationUs = 0, &zero }),
		usageRec("alpha", "echo", 2*time.Minute, func(r *storage.ActivityRecord) { r.DurationMs = 60000 }),
		usageRec("alpha", "echo", 3*time.Minute, failed("tool_error", "upstream")),
		usageRec("alpha", "echo", 4*time.Minute, failed("proxy_policy", "client")),
		usageRec("alpha", "echo", 5*time.Minute, failed("cancelled", "client")),
		usageRec("alpha", "echo", 6*time.Minute, failed("proxy_internal", "proxy")),
		usageRec("alpha", "echo", 7*time.Minute, func(r *storage.ActivityRecord) {
			r.Status, r.DurationMs = storage.ActivityStatusError, 0 // stored before the error taxonomy, not measured
		}),
		usageRec("alpha", "echo", 8*time.Minute, func(r *storage.ActivityRecord) { r.Status = storage.ActivityStatusRejected }),
		usageRec("alpha", "echo", 9*time.Minute, func(r *storage.ActivityRecord) {
			r.Type, r.Status = storage.ActivityTypePolicyDecision, storage.ActivityStatusBlocked
		}),
		// Rows that repeat an attempt counted above.
		usageRec("alpha", "echo", 10*time.Minute, func(r *storage.ActivityRecord) {
			r.Type, r.Status, r.Companion = storage.ActivityTypePolicyDecision, storage.ActivityStatusBlocked, true
		}),
		usageRec("alpha", "call_tool_read", 11*time.Minute, func(r *storage.ActivityRecord) { r.Type = storage.ActivityTypeInternalToolCall }),
		usageRec("", "code_execution", 12*time.Minute, func(r *storage.ActivityRecord) { r.Type = storage.ActivityTypeInternalToolCall }),
	)
	got := getUsage(t, ctrl, "window=24h&basis=window")
	require.Len(t, got.Tools, 1)
	row := got.Tools[0]
	want := contracts.UsageOutcomes{
		Success: 2, UpstreamError: 1, ProxyError: 1, ClientError: 1, Cancelled: 1, Unclassified: 1, Blocked: 1, Rejected: 1,
	}
	require.NotNil(t, row.Outcomes)
	assert.Equal(t, want, *row.Outcomes)
	assert.Equal(t, want, got.WindowStats.Outcomes)
	assert.EqualValues(t, 9, row.Calls+row.Blocked+row.Rejected)
	require.NotNil(t, row.LatencySamples)
	assert.EqualValues(t, 6, *row.LatencySamples, "a measured 0 counts, an unmeasured call does not")
	assert.True(t, row.P95Exceeds, "the overflow stays visible")
}

func TestUsageWindowBasis_NothingMeasured(t *testing.T) {
	ctrl := newUsageWindowController(usageRec("alpha", "echo", time.Minute, func(r *storage.ActivityRecord) { r.DurationMs = 0 }))
	row := getUsage(t, ctrl, "basis=window").Tools[0]
	assert.EqualValues(t, 1, row.Calls)
	assert.EqualValues(t, 0, *row.LatencySamples)
	assert.Zero(t, row.P95Ms)
}

func TestUsageWindowBasis_TopNReconciles(t *testing.T) {
	ctrl := newUsageWindowController(
		usageRec("alpha", "a", 1*time.Minute, nil), usageRec("alpha", "a", 2*time.Minute, nil),
		usageRec("alpha", "b", 3*time.Minute, nil), usageRec("beta", "c", 4*time.Minute, nil),
		usageRec("", "retrieve_tools", 5*time.Minute, func(r *storage.ActivityRecord) { r.Type = storage.ActivityTypeInternalToolCall }),
	)
	got := getUsage(t, ctrl, "basis=window&top=1&sort=calls")
	require.Len(t, got.Tools, 1)
	require.NotNil(t, got.Other)
	assert.EqualValues(t, 4, got.WindowStats.ToolCalls)
	assert.Equal(t, got.WindowStats.ToolCalls, got.Tools[0].Calls+got.Other.Calls)
	assert.EqualValues(t, 5, got.TotalCalls, "the headline also counts MCPProxy's own tools")

	one := getUsage(t, ctrl, "basis=window&server=beta")
	assert.EqualValues(t, 1, one.TotalCalls, "server selects records, so the headline follows it")
	assert.EqualValues(t, 1, one.WindowStats.ToolCalls)
}

func TestUsageWindowBasis_Coverage(t *testing.T) {
	recent := func() *usageWindowController {
		return newUsageWindowController(
			usageRec("alpha", "echo", 1*time.Minute, nil), usageRec("alpha", "echo", 2*time.Minute, nil), usageRec("alpha", "echo", 3*time.Minute, nil))
	}

	t.Run("scan limit", func(t *testing.T) {
		old := usageWindowMaxRecords
		t.Cleanup(func() { usageWindowMaxRecords = old })
		ctrl := recent()

		usageWindowMaxRecords = 3
		assert.Equal(t, contracts.UsageCoverageComplete, getUsage(t, ctrl, "basis=window").WindowStats.Coverage, "exactly the limit is still whole")

		usageWindowMaxRecords = 2
		got := getUsage(t, ctrl, "basis=window")
		assert.EqualValues(t, 2, got.Tools[0].Calls)
		assert.Equal(t, contracts.UsageCoveragePartial, got.WindowStats.Coverage)
		assert.Equal(t, []string{contracts.UsageCoverageScanLimit}, got.WindowStats.CoverageReasons)
		require.NotNil(t, got.WindowStats.CoveredFrom)
		assert.True(t, got.WindowStats.CoveredFrom.Equal(ctrl.records[1].Timestamp))
	})

	t.Run("time limit", func(t *testing.T) {
		old := usageWindowTimeLimit
		t.Cleanup(func() { usageWindowTimeLimit = old })
		usageWindowTimeLimit = 200 * time.Millisecond
		ctrl := recent()
		ctrl.stall = true
		assert.Equal(t, []string{contracts.UsageCoverageTimeLimit}, getUsage(t, ctrl, "basis=window").WindowStats.CoverageReasons)
	})

	t.Run("retention", func(t *testing.T) {
		ctrl := recent()
		ctrl.completeSince = time.Now().Add(-48 * time.Hour)
		assert.Equal(t, contracts.UsageCoverageComplete, getUsage(t, ctrl, "window=24h&basis=window").WindowStats.Coverage,
			"a removal before the window took none of its records")
		assert.Equal(t, []string{contracts.UsageCoverageRetention}, getUsage(t, ctrl, "window=7d&basis=window").WindowStats.CoverageReasons)
		assert.Equal(t, contracts.UsageCoveragePartial, getUsage(t, ctrl, "window=all&basis=window").WindowStats.Coverage)

		ctrl = recent()
		ctrl.untracked = true
		assert.Equal(t, contracts.UsageCoverageUnknown, getUsage(t, ctrl, "basis=window").WindowStats.Coverage)

		ctrl = recent()
		ctrl.stateErr = fmt.Errorf("closed")
		assert.Equal(t, contracts.UsageCoverageUnknown, getUsage(t, ctrl, "basis=window").WindowStats.Coverage)
	})
}

// A scoped caller gets figures for the servers in its reach only, and never
// another caller's cached answer.
func TestUsageWindowBasis_ScopedCaller(t *testing.T) {
	ctrl := newUsageWindowController(
		usageRec("alpha", "echo", 1*time.Minute, nil),
		usageRec("beta", "secret_tool", 2*time.Minute, nil),
		usageRec("", "retrieve_tools", 3*time.Minute, func(r *storage.ActivityRecord) { r.Type = storage.ActivityTypeInternalToolCall }),
	)
	ctrl.completeSince = time.Now().Add(-time.Minute)
	srv := scopeParamsAdminServer(t, &ctrl.scopeParamsController)
	srv.controller = ctrl
	get := func(ctx context.Context) (string, contracts.UsageAggregateResponse) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/usage?basis=window", nil).WithContext(ctx)
		w := httptest.NewRecorder()
		srv.handleActivityUsage(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out struct {
			Data contracts.UsageAggregateResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return w.Body.String(), out.Data
	}

	_, admin := get(auth.WithAuthContext(context.Background(), auth.AdminContext()))
	require.Len(t, admin.Tools, 2)

	body, scoped := get(auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{"alpha"}, Permissions: []string{auth.PermRead},
	}))
	assert.NotContains(t, body, "secret_tool")
	assert.NotContains(t, body, "beta")
	require.Len(t, scoped.Tools, 1)
	assert.EqualValues(t, 1, scoped.TotalCalls)
	assert.EqualValues(t, 1, scoped.WindowStats.ToolCalls)
	assert.EqualValues(t, 1, scoped.WindowStats.Outcomes.Success)
	assert.EqualValues(t, 1, scoped.WindowStats.RecordsMatched, "the count must not reveal other servers' traffic")
	assert.Equal(t, contracts.UsageCoverageUnknown, scoped.WindowStats.Coverage)
	assert.Empty(t, scoped.WindowStats.CoverageReasons, "a removal elsewhere in the log must not show")
	assert.Empty(t, scoped.Timeline)

	none, _ := get(auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{}, Permissions: []string{auth.PermRead},
	}))
	assert.NotContains(t, none, "echo")
}

func TestUsageWindowBasis_ClientGoneIsNotCached(t *testing.T) {
	ctrl := newUsageWindowController(usageRec("alpha", "echo", time.Minute, nil))
	srv := scopeParamsAdminServer(t, &ctrl.scopeParamsController)
	srv.controller = ctrl
	ctx, cancel := context.WithCancel(auth.WithAuthContext(context.Background(), auth.AdminContext()))
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/usage?basis=window", nil).WithContext(ctx)
	srv.handleActivityUsage(httptest.NewRecorder(), req)
	assert.Nil(t, srv.getUsageCache(usageParams{basis: "window", window: "24h", top: usageDefaultTop, sort: usageDefaultSort}.cacheKey(), time.Hour))
}

func TestUsageWindowBasis_Params(t *testing.T) {
	ctrl := newUsageWindowController()
	srv := scopeParamsAdminServer(t, &ctrl.scopeParamsController)
	rec := scopeGet(t, srv, "/api/v1/activity/usage?basis=weekly", scopeAdminAPIKey)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "invalid basis")
	assert.NotEqual(t, usageParams{basis: "lifetime"}.cacheKey(), usageParams{basis: "window"}.cacheKey())
}

// Another user's credential event names a server the caller can reach, and the
// activity list hides it: no figure may move when it is written.
func TestUsageWindowBasis_HiddenEventsAreNotCounted(t *testing.T) {
	ctrl := newUsageWindowController(
		usageRec("alpha", "echo", time.Minute, nil),
		usageRec("alpha", "", 2*time.Minute, func(r *storage.ActivityRecord) {
			r.Type, r.UserID = storage.ActivityTypeUpstreamEvent, "someone-else"
		}),
	)
	assert.EqualValues(t, 1, getUsage(t, ctrl, "basis=window&server=alpha").WindowStats.RecordsMatched)
}

func TestUsageWindowBasis_PercentileIsAnUpperBound(t *testing.T) {
	us := int64(1900)
	ctrl := newUsageWindowController(usageRec("alpha", "echo", time.Minute, func(r *storage.ActivityRecord) { r.DurationMs, r.DurationUs = 1, &us }))
	assert.EqualValues(t, 2, getUsage(t, ctrl, "basis=window").Tools[0].P95Ms)
}
