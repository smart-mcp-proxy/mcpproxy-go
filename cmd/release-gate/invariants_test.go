package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/gatereport"
)

// writeEnvelope writes the {"success":true,"data":...} REST envelope.
func writeEnvelope(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
}

func writeEnvelopeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": msg})
}

// ============================================================================
// FR-011 negatives (SC-005): activity invariant fails when a call is absent
// or its request id does not resolve.
// ============================================================================

// requireNotWrapperMiss fails a negative test whose fixture lost the
// call_tool_* wrapper the gate waits for, so it would fail for that reason
// instead of the one under test.
func requireNotWrapperMiss(t *testing.T, res *activityCheckResult) {
	t.Helper()
	if res == nil {
		return
	}
	for _, m := range res.Missing {
		if strings.Contains(m, "call_tool_* row") {
			t.Fatalf("failed on the missing wrapper (%v), not the case under test", res.Missing)
		}
	}
}

// activityFake serves /api/v1/activity with a fixed record set, honoring the
// request_id filter.
func activityFake(t *testing.T, records []activityRecord, headerCorrelated bool) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		rid := r.URL.Query().Get("request_id")
		var out []activityRecord
		for _, rec := range records {
			if rid == "" || rec.RequestID == rid || (rec.TransportRequestID != "" && rec.TransportRequestID == rid) {
				out = append(out, rec)
			}
		}
		if !headerCorrelated && rid != "" && strings.HasPrefix(rid, "hdr-") {
			out = nil // header ids never recorded
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newClient(srv.URL, "test-key")
}

func TestCheckActivityRequestIDs_MissingCall_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-A"}},
	}, false)
	calls := []issuedCall{
		{Cell: "stdio", Nonce: "nonce-A", HeaderRequestID: "hdr-1"},
		{Cell: "http", Nonce: "nonce-B-dropped", HeaderRequestID: "hdr-2"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when an issued call has no activity record")
	}
	if len(res.Missing) != 1 || res.Missing[0] != "nonce-B-dropped" {
		t.Errorf("missing=%v want [nonce-B-dropped]", res.Missing)
	}
}

func TestCheckActivityRequestIDs_UnresolvableRequestID_Fails(t *testing.T) {
	// Record exists (nonce matches) but carries an EMPTY request id, which can
	// never resolve via ?request_id=.
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "", Arguments: map[string]any{"text": "nonce-A"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Nonce: "nonce-A", HeaderRequestID: "hdr-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when the recorded request id cannot resolve")
	}
	if len(res.Unresolvable) != 1 {
		t.Errorf("unresolvable=%v want exactly 1", res.Unresolvable)
	}
}

func TestCheckActivityRequestIDs_RecordedIDFallback_PassesAndRecordsLimitation(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-A"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-2", Arguments: map[string]any{"args": map[string]any{"text": "nonce-B"}}},
	}, false)
	calls := []issuedCall{
		{Cell: "stdio", Nonce: "nonce-A", HeaderRequestID: "hdr-1"},
		{Cell: "http", Nonce: "nonce-B", HeaderRequestID: "hdr-2"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, time.Second)
	if err != nil {
		t.Fatalf("expected pass via recorded-id fallback: %v", err)
	}
	if res.CorrelationMode != "recorded-id" {
		t.Errorf("mode=%s want recorded-id", res.CorrelationMode)
	}
	if res.Limitation == "" {
		t.Error("limitation must be recorded when header correlation is unsupported")
	}
	if res.Resolved != 2 {
		t.Errorf("resolved=%d want 2", res.Resolved)
	}
}

func TestCheckActivityRequestIDs_HeaderCorrelation_Detected(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "hdr-1", Arguments: map[string]any{"text": "nonce-A"}},
	}, true)
	calls := []issuedCall{{Cell: "stdio", Nonce: "nonce-A", HeaderRequestID: "hdr-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.CorrelationMode != "header" || res.Limitation != "" {
		t.Errorf("mode=%s limitation=%q want header mode with no limitation", res.CorrelationMode, res.Limitation)
	}
}

// A REST call answers with X-Request-Id and the docs promise that id finds
// its rows, so a REST call whose header id finds nothing fails the invariant
// even though the nonce fallback would locate it.
func TestCheckActivityRequestIDs_RESTHeaderMiss_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-R"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when a REST call's X-Request-Id finds no activity record")
	}
	if len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "rest-rid-1") {
		t.Errorf("unresolvable=%v want the REST header id", res.Unresolvable)
	}
}

// MCP calls carry no X-Request-Id (the /mcp chain installs none), so a run
// with both kinds correlates REST by header and MCP by the recorded id, and
// the limitation names only the MCP calls.
func TestCheckActivityRequestIDs_RESTByHeader_MCPByRecordedID(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
		// The MCP call's call_tool_read wrapper, which the gate waits for.
		activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-2", TransportRequestID: "rest-rid-2", Arguments: map[string]any{"text": "nonce-R"}},
	}, false)
	calls := []issuedCall{
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"},
		{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-2"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, time.Second)
	if err != nil {
		t.Fatalf("expected pass: %v", err)
	}
	if res.CorrelationMode != "recorded-id" || res.Resolved != 2 {
		t.Errorf("mode=%s resolved=%d want recorded-id, 2", res.CorrelationMode, res.Resolved)
	}
	if !strings.Contains(res.Limitation, "1/1 REST") || !strings.Contains(res.Limitation, "MCP") {
		t.Errorf("limitation=%q want it to say REST correlates and MCP does not", res.Limitation)
	}
}

// A server that ignores ?request_id= and answers every query with the same
// recent page must not pass, even when the rows themselves are stamped right.
func TestCheckActivityRequestIDs_FilterIgnored_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		recs := []activityRecord{
			{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}},
			{ID: "2", Type: "tool_call", RequestID: "core-id-2", Arguments: map[string]any{"text": "other"}},
		}
		writeEnvelope(w, activityListResponse{Activities: recs, Total: len(recs)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when the activity door ignores ?request_id=")
	}
}

// A server that writes the response header into request_id and leaves
// transport_request_id empty passes the header probe, but a REST call must
// carry the header as its transport id, so the invariant fails.
func TestCheckActivityRequestIDs_RESTHeaderInRequestIDOnly_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}},
	}, true)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when the REST row lacks transport_request_id")
	}
}

// A REST row with the header in both request_id and transport_request_id
// lost its attempt id, so the invariant fails.
func TestCheckActivityRequestIDs_RESTHeaderInBothFields_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "rest-rid-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}},
	}, true)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when the REST row's request_id is the header id")
	}
}

// A door that answers an unmatched ?request_id= with the unfiltered page
// fails, even when every call still resolves by its own ids: the MCP probe
// (whose header is never recorded) gets rows that carry neither id.
func TestCheckActivityRequestIDs_UnmatchedFilterReturnsPage_Fails(t *testing.T) {
	recs := []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-2", Arguments: map[string]any{"text": "nonce-M"}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		rid := r.URL.Query().Get("request_id")
		var out []activityRecord
		for _, rec := range recs {
			if rid == "" || rec.RequestID == rid || rec.TransportRequestID == rid {
				out = append(out, rec)
			}
		}
		if len(out) == 0 {
			out = recs // the bug: no match answered with everything
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{
		{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"},
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp-1"},
	}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when an unmatched ?request_id= returns unrelated rows")
	}
}

// The row the REST header finds must keep the attempt id the unfiltered list
// shows for that call; a header lookup that drops or swaps it fails.
func TestCheckActivityRequestIDs_RESTHeaderRowLosesAttemptID_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		rec := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
		switch r.URL.Query().Get("request_id") {
		case "rest-rid-1":
			rec.RequestID = "" // the bug: the header lookup loses the attempt id
		case "", "core-id-1":
		default:
			writeEnvelope(w, activityListResponse{})
			return
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{rec}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when the header lookup's row lost its attempt id")
	}
}

// A failed run does not claim the REST calls correlated.
func TestCheckActivityRequestIDs_FailedRESTDoesNotClaimCorrelation(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-R"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure")
	}
	if strings.Contains(res.Limitation, "REST calls correlated") {
		t.Errorf("limitation=%q claims REST correlation on a failed run", res.Limitation)
	}
}

func TestCheckActivityRequestIDs_NoIssuedCalls_Fails(t *testing.T) {
	c := activityFake(t, nil, false)
	if _, err := checkActivityRequestIDs(context.Background(), c, nil, 0); err == nil {
		t.Fatal("zero issued calls must fail, not vacuously pass")
	}
}

// ============================================================================
// FR-012 negatives: flat counters under traffic fail the gate.
// ============================================================================

// countersFake serves the three counter endpoints from mutable state.
type countersFake struct {
	mu        sync.Mutex
	toolList  int
	saved     int
	calls     int64
	builtin   int64
	telemetry int // http status for /telemetry/payload; 0 => 200
}

func (f *countersFake) client(t *testing.T) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/stats/tokens", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeEnvelope(w, tokenStats{TotalServerToolListSize: f.toolList, SavedTokens: f.saved})
	})
	mux.HandleFunc("/api/v1/activity/usage", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeEnvelope(w, usageResponse{Tools: []usageToolStat{{Server: "gate-stdio", Tool: "echo", Calls: f.calls}}})
	})
	mux.HandleFunc("/api/v1/telemetry/payload", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.telemetry != 0 {
			writeEnvelopeError(w, f.telemetry, "telemetry service unavailable")
			return
		}
		writeEnvelope(w, telemetryPayload{BuiltinToolCalls: map[string]int64{"call_tool_read": f.builtin}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newClient(srv.URL, "test-key")
}

func TestCheckCountersMoved_FlatCounters_Fail(t *testing.T) {
	fake := &countersFake{toolList: 100, saved: 50, calls: 7, builtin: 3}
	c := fake.client(t)
	before, err := takeCounterSnapshot(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	// No movement at all.
	steps, _, err := checkCountersMoved(context.Background(), c, before, 0)
	if err == nil || !strings.Contains(err.Error(), "flat counters") {
		t.Fatalf("expected flat-counter failure, got %v", err)
	}
	failed := 0
	for _, s := range steps {
		if s.Status == gatereport.StatusFail {
			failed++
		}
	}
	if failed < 2 {
		t.Errorf("expected tokens+usage steps to fail, steps=%+v", steps)
	}
}

func TestCheckCountersMoved_AllMoved_Pass(t *testing.T) {
	fake := &countersFake{toolList: 0, saved: 0, calls: 0, builtin: 0}
	c := fake.client(t)
	before, err := takeCounterSnapshot(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.toolList, fake.saved, fake.calls, fake.builtin = 500, 400, 12, 30
	fake.mu.Unlock()
	steps, after, err := checkCountersMoved(context.Background(), c, before, time.Second)
	if err != nil {
		t.Fatalf("expected pass: %v (steps=%+v)", err, steps)
	}
	if after.UsageCalls != 12 {
		t.Errorf("after.UsageCalls=%d want 12", after.UsageCalls)
	}
}

func TestCheckCountersMoved_TelemetryUnavailable_SkippedNotFailed(t *testing.T) {
	fake := &countersFake{toolList: 0, calls: 0, telemetry: http.StatusServiceUnavailable}
	c := fake.client(t)
	before, err := takeCounterSnapshot(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if before.TelemetryAvailable {
		t.Fatal("fake telemetry should be unavailable")
	}
	fake.mu.Lock()
	fake.toolList, fake.calls = 100, 5
	fake.mu.Unlock()
	steps, _, err := checkCountersMoved(context.Background(), c, before, time.Second)
	if err != nil {
		t.Fatalf("telemetry unavailability must not fail the check when other counters move: %v", err)
	}
	var sawSkip bool
	for _, s := range steps {
		if s.Name == "telemetry-builtin-tool-calls-increase" && s.Status == gatereport.StatusSkipped && s.Reason != "" {
			sawSkip = true
		}
	}
	if !sawSkip {
		t.Errorf("telemetry sub-check must be recorded as skipped with a reason, steps=%+v", steps)
	}
}

func TestCheckCountersMoved_TelemetryRegressesAfterHealthyBaseline_Fails(t *testing.T) {
	// Telemetry is healthy at the boot baseline but goes 503 under matrix
	// traffic. That is a regression, not an environment skip — the sub-check
	// must FAIL rather than be masked as skipped.
	fake := &countersFake{toolList: 0, calls: 0, builtin: 3, telemetry: 0}
	c := fake.client(t)
	before, err := takeCounterSnapshot(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if !before.TelemetryAvailable {
		t.Fatal("fake telemetry should be available at baseline")
	}
	fake.mu.Lock()
	fake.toolList, fake.calls = 100, 5
	fake.telemetry = http.StatusServiceUnavailable
	fake.mu.Unlock()

	steps, _, err := checkCountersMoved(context.Background(), c, before, 0)
	if err == nil || !strings.Contains(err.Error(), "flat counters") {
		t.Fatalf("expected failure when telemetry disappears after a healthy baseline, got %v", err)
	}
	var telemetryFailed bool
	for _, s := range steps {
		if s.Name == "telemetry-builtin-tool-calls-increase" {
			if s.Status == gatereport.StatusSkipped {
				t.Errorf("telemetry regression must not be skipped: %+v", s)
			}
			if s.Status == gatereport.StatusFail {
				telemetryFailed = true
			}
		}
	}
	if !telemetryFailed {
		t.Errorf("telemetry sub-check must be recorded as failed, steps=%+v", steps)
	}
}

// ============================================================================
// FR-013 negative: a pre-approved (never-quarantined) server fails the
// quarantine invariant.
// ============================================================================

// quarantineFake is a stateful fake of the server-management surface.
type quarantineFake struct {
	mu          sync.Mutex
	added       bool
	name        string
	quarantined bool
	connected   bool
	approved    bool
	// preApproved simulates the negative case: servers come up unquarantined.
	preApproved bool
}

func (f *quarantineFake) client(t *testing.T) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/servers", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodPost {
			var req addServerRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.added = true
			f.name = req.Name
			f.quarantined = !f.preApproved
			f.connected = f.preApproved // quarantined servers do not connect
			writeEnvelope(w, map[string]any{"added": true})
			return
		}
		var servers []serverInfo
		if f.added {
			servers = append(servers, serverInfo{
				Name: f.name, Enabled: true, Quarantined: f.quarantined,
				Connected: f.connected, ToolCount: 2,
			})
		}
		writeEnvelope(w, serversResponse{Servers: servers})
	})
	mux.HandleFunc("/api/v1/servers/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/unquarantine"):
			f.quarantined = false
			f.connected = true
			writeEnvelope(w, map[string]any{"quarantined": false})
		case strings.HasSuffix(r.URL.Path, "/tools/approve"):
			f.approved = true
			writeEnvelope(w, map[string]any{"approved": 2})
		case r.Method == http.MethodDelete:
			f.added = false
			writeEnvelope(w, map[string]any{"removed": true})
		default:
			writeEnvelopeError(w, http.StatusNotFound, "not found")
		}
	})
	mux.HandleFunc("/api/v1/tools/call", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var req struct {
			Arguments struct {
				Name string         `json:"name"`
				Args map[string]any `json:"args"`
			} `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.quarantined {
			writeEnvelope(w, []contentBlock{{Type: "text", Text: `{"status":"QUARANTINED_SERVER_BLOCKED"}`}})
			return
		}
		echo, _ := json.Marshal(map[string]any{"echo": req.Arguments.Args})
		writeEnvelope(w, []contentBlock{{Type: "text", Text: string(echo)}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newClient(srv.URL, "test-key")
}

func fakeFixtureBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "mcpfixture")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func quarantineDeps(t *testing.T) quarantineFlowDeps {
	t.Helper()
	return quarantineFlowDeps{
		FixtureBinary:  fakeFixtureBinary(t),
		WorkDir:        t.TempDir(),
		ServerName:     "gate-fresh-test",
		AppearTimeout:  2 * time.Second,
		ConnectTimeout: 2 * time.Second,
	}
}

func TestCheckQuarantineFlow_PreApprovedServer_Fails(t *testing.T) {
	fake := &quarantineFake{preApproved: true}
	c := fake.client(t)
	steps, cleanup, err := checkQuarantineFlow(context.Background(), c, quarantineDeps(t))
	defer cleanup()
	if err == nil {
		t.Fatal("a server that never entered quarantine must fail the invariant")
	}
	if !strings.Contains(err.Error(), "NOT quarantined") {
		t.Errorf("error should name the missing quarantine transition: %v", err)
	}
	var sawFail bool
	for _, s := range steps {
		if s.Name == "enters-quarantine" && s.Status == gatereport.StatusFail {
			sawFail = true
		}
	}
	if !sawFail {
		t.Errorf("enters-quarantine step must fail, steps=%+v", steps)
	}
}

func TestCheckQuarantineFlow_FullLifecycle_Passes(t *testing.T) {
	fake := &quarantineFake{}
	c := fake.client(t)
	steps, cleanup, err := checkQuarantineFlow(context.Background(), c, quarantineDeps(t))
	defer cleanup()
	if err != nil {
		t.Fatalf("expected the full Spec 032 flow to pass against the fake: %v (steps=%+v)", err, steps)
	}
	wantSteps := []string{"add-server", "enters-quarantine", "call-blocked-while-quarantined", "approve", "post-approval-call"}
	if len(steps) != len(wantSteps) {
		t.Fatalf("got %d steps want %d: %+v", len(steps), len(wantSteps), steps)
	}
	for i, want := range wantSteps {
		if steps[i].Name != want || steps[i].Status != gatereport.StatusPass {
			t.Errorf("step %d = %s/%s, want %s/pass", i, steps[i].Name, steps[i].Status, want)
		}
	}
	if !fake.approved {
		t.Error("tools/approve was never called")
	}
}

// ============================================================================
// FR-014 negative: the upgrade check fails on a corrupted/absent index
// (search returns nothing).
// ============================================================================

func searchFake(t *testing.T, results []searchResult) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/index/search", func(w http.ResponseWriter, _ *http.Request) {
		writeEnvelope(w, searchResponse{Results: results, Total: len(results)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newClient(srv.URL, "test-key")
}

func TestAssertSearchHasResults_EmptyIndex_Fails(t *testing.T) {
	c := searchFake(t, nil)
	err := assertSearchHasResults(context.Background(), c, "echo", "gate-up-a", 0)
	if err == nil || !strings.Contains(err.Error(), "no usable results") {
		t.Fatalf("empty index must fail the preservation check, got %v", err)
	}
}

func TestAssertSearchHasResults_WrongServer_Fails(t *testing.T) {
	c := searchFake(t, []searchResult{{Tool: searchResultTool{Name: "other:echo", ServerName: "other"}}})
	if err := assertSearchHasResults(context.Background(), c, "echo", "gate-up-a", 0); err == nil {
		t.Fatal("results not matching the expected server must fail")
	}
}

func TestAssertSearchHasResults_Match_Passes(t *testing.T) {
	c := searchFake(t, []searchResult{{Tool: searchResultTool{Name: "gate-up-a:echo", ServerName: "gate-up-a"}}})
	if err := assertSearchHasResults(context.Background(), c, "echo", "gate-up-a", time.Second); err != nil {
		t.Fatal(err)
	}
}

// ============================================================================
// client plumbing
// ============================================================================

func TestClient_SendsAPIKeyAndRequestID(t *testing.T) {
	var gotKey, gotRID string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/tools/call", func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-API-Key")
		gotRID = r.Header.Get("X-Request-Id")
		writeEnvelope(w, []contentBlock{{Type: "text", Text: `{"echo":{"text":"n"}}`}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newClient(srv.URL, "secret-key")
	text, err := c.callToolREST(context.Background(), "gate-stdio:echo", map[string]any{"text": "n"}, "rid-42")
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "secret-key" || gotRID != "rid-42" {
		t.Errorf("key=%q rid=%q", gotKey, gotRID)
	}
	if !strings.Contains(text, `"echo"`) {
		t.Errorf("text=%q", text)
	}
}

// The gate correlates by the X-Request-Id the server answered with, not the
// one it sent.
func TestClient_CallToolRESTCorrelated_ReturnsResponseRequestID(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/tools/call", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "server-chosen-id")
		writeEnvelope(w, []contentBlock{{Type: "text", Text: "ok"}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newClient(srv.URL, "k")
	_, returned, err := c.callToolRESTCorrelated(context.Background(), "gate-stdio:echo", map[string]any{}, "sent-id")
	if err != nil {
		t.Fatal(err)
	}
	if returned != "server-chosen-id" {
		t.Errorf("returned=%q want the response header", returned)
	}
}

// A REST call with no recorded X-Request-Id cannot be correlated the way the
// docs promise, so it fails instead of being skipped.
func TestCheckActivityRequestIDs_RESTWithoutHeader_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-R"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure for a REST call with no X-Request-Id")
	}
}

func TestClient_ErrorEnvelope(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		writeEnvelopeError(w, http.StatusUnauthorized, "invalid API key")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newClient(srv.URL, "wrong")
	err := c.statusOK(context.Background())
	var ae *apiError
	if err == nil || !asAPIError(err, &ae) || ae.Status != http.StatusUnauthorized {
		t.Fatalf("want 401 apiError, got %v", err)
	}
	if !strings.Contains(err.Error(), "invalid API key") {
		t.Errorf("error should carry the server message: %v", err)
	}
}

// Guard: fragment names used by the driver must exist in the manifest so the
// merger recognizes them (drift protection).
func TestDriverFragmentNames_MatchManifest(t *testing.T) {
	manifest := map[string]bool{}
	for _, m := range gatereport.Manifest() {
		manifest[m.Name] = true
	}
	for _, cell := range allCells {
		if !manifest["matrix/"+cell] {
			t.Errorf("matrix cell %q has no manifest entry", cell)
		}
	}
	for _, name := range []string{
		gatereport.EntryInvariantActivity,
		gatereport.EntryInvariantCounters,
		gatereport.EntryInvariantQuarantine,
		gatereport.EntryInvariantUpgrade,
	} {
		if !manifest[name] {
			t.Errorf("invariant %q has no manifest entry", name)
		}
	}
}

// sanity: gateServerConfig JSON encodes isolation override the way
// internal/config expects (enabled bool + image string).
func TestBuildGateConfig_DockerIsolationShape(t *testing.T) {
	cfg := buildGateConfig("127.0.0.1:1", t.TempDir(), "k", []gateServerConfig{
		{"name": "gate-docker", "command": "/mcpfixture", "args": []string{"--transport", "stdio"},
			"protocol": "stdio", "enabled": true, "quarantined": false,
			"isolation": map[string]any{"image": dockerFixtureImage}},
	}, map[string]any{"enabled": true})
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The docker cell rides GLOBAL docker_isolation.enabled=true with a
	// per-server image override; per-server opt-ins alone (enabled bool or
	// mode enum) verifiably do not engage isolation when the global flag is
	// off.
	for _, want := range []string{`"isolation":{"image":"mcpfixture:gate"}`, `"docker_isolation":{"enabled":true}`, `"mcpServers"`, `"enable_socket":false`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("config JSON missing %s:\n%s", want, raw)
		}
	}
}

func TestFreePortAndCopyFile(t *testing.T) {
	// The exec-bit assertion below (0o100) is Unix-only; Windows has no Unix
	// permission bits, so copyFile cannot set an owner-execute bit there. The
	// gate driver runs exclusively on the ubuntu-latest runner, so this staging
	// helper is only ever exercised on Linux.
	if runtime.GOOS == "windows" {
		t.Skip("copyFile exec-bit staging is Linux-only gate infra (gate runs on ubuntu-latest)")
	}
	p, err := freePort()
	if err != nil || p == 0 {
		t.Fatalf("freePort: %d %v", p, err)
	}
	src := fakeFixtureBinary(t)
	dst := filepath.Join(t.TempDir(), "sub", "copy")
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o100 == 0 {
		t.Errorf("copied file not executable: %v", info.Mode())
	}
}

func TestCompleteOAuthFlow_SubmitsCredentialsAndFollowsRedirect(t *testing.T) {
	var callbackHit bool
	cb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callbackHit = true
		fmt.Fprint(w, "ok")
	}))
	defer cb.Close()

	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/authorize" || r.Method != http.MethodPost {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		_ = r.ParseForm()
		if r.FormValue("username") != "testuser" || r.FormValue("consent") != "on" {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, cb.URL+"/callback?code=abc&state="+r.FormValue("state"), http.StatusFound)
	}))
	defer idp.Close()

	authURL := idp.URL + "/authorize?client_id=c1&redirect_uri=" + cb.URL + "/callback&state=s1&code_challenge=x&code_challenge_method=S256"
	if err := completeOAuthFlow(context.Background(), authURL); err != nil {
		t.Fatal(err)
	}
	if !callbackHit {
		t.Error("redirect chain never reached the callback")
	}
}

func TestCompleteOAuthFlow_ErrorRedirect_Fails(t *testing.T) {
	cb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "error page")
	}))
	defer cb.Close()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cb.URL+"/cb?error=access_denied&error_description=denied", http.StatusFound)
	}))
	defer idp.Close()
	err := completeOAuthFlow(context.Background(), idp.URL+"/authorize?client_id=c1")
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("error redirect must fail the flow with the IdP error, got %v", err)
	}
}

// An MCP row that carries the probe header as transport_request_id is a
// failure: the /mcp chain records none, so the header must not find the row.
func TestCheckActivityRequestIDs_MCPRowWithTransportID_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "hdr-mcp", Arguments: map[string]any{"text": "nonce-M"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-2", TransportRequestID: "rest-rid-2", Arguments: map[string]any{"text": "nonce-R"}},
	}, true)
	calls := []issuedCall{
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"},
		{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-2"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatalf("expected failure for an MCP row with transport_request_id; mode=%s", res.CorrelationMode)
	}
}

// The attempt-id lookup must return the nonce-bearing row itself, not only a
// companion row (e.g. a policy_decision) sharing the request_id.
func TestCheckActivityRequestIDs_AttemptLookupReturnsOnlyCompanion_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
		companion := activityRecord{ID: "2", Type: "policy_decision", RequestID: "core-id-1"}
		wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
		switch r.URL.Query().Get("request_id") {
		case "":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		case "core-id-1":
			if r.URL.Query().Get("include_call_tool") == "true" {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{companion, wrapper}, Total: 2})
				return
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{companion}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when the attempt-id lookup omits the nonce-bearing row")
	}
	requireNotWrapperMiss(t, res)
}

// An MCP row read clean in the recent list but carrying a transport id in the
// attempt-id answer fails: the record must read the same through both doors.
func TestCheckActivityRequestIDs_MCPAttemptLookupCarriesTransportID_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
		switch r.URL.Query().Get("request_id") {
		case "":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		case "core-id-1":
			if r.URL.Query().Get("include_call_tool") == "true" {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}}, Total: 2})
				return
			}
			call.TransportRequestID = "hdr-mcp"
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when the attempt-id lookup shows a transport id on an MCP row")
	}
	requireNotWrapperMiss(t, res)
}

// The REST header lookup must return the record found by nonce, not another
// record repeating its nonce and correlation fields.
func TestCheckActivityRequestIDs_RESTHeaderLookupReturnsOtherRecord_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
		twin := call
		twin.ID = "2"
		switch r.URL.Query().Get("request_id") {
		case "", "core-id-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		case "rest-rid-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{twin}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when the header lookup returns a different record")
	}
}

// /mcp must not record the probe header: an MCP row holding it as its
// request_id fails, whether the probe or only the later check sees it.
func TestCheckActivityRequestIDs_MCPHeaderAsRequestID_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "hdr-mcp", Arguments: map[string]any{"text": "nonce-M"}},
	}, true)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when the MCP probe header is the row's request_id")
	}

	// Probe ran before the row existed: the per-call check still refuses it.
	mux := http.NewServeMux()
	var mu sync.Mutex
	probed := false
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		row := activityRecord{ID: "1", Type: "tool_call", RequestID: "hdr-mcp", Arguments: map[string]any{"text": "nonce-M"}}
		mu.Lock()
		first := r.URL.Query().Get("request_id") == "hdr-mcp" && !probed
		if first {
			probed = true
		}
		mu.Unlock()
		if first {
			writeEnvelope(w, activityListResponse{})
			return
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{row}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	if _, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0); err == nil {
		t.Fatal("expected failure when a late MCP row's request_id is the probe header")
	}
}

// Without record ids the same-record checks cannot tell the nonce row from a
// companion: a nonce row with no id fails.
func TestCheckActivityRequestIDs_RecordWithoutID_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		call := activityRecord{Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
		companion := activityRecord{Type: "policy_decision", RequestID: "core-id-1"}
		switch r.URL.Query().Get("request_id") {
		case "":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		case "core-id-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{companion}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	if _, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0); err == nil {
		t.Fatal("expected failure when the nonce row has no id")
	}
}

// The MCP probe is repeated once the row exists: a filter that ignores an
// unmatched id passes an empty first probe but not the second.
func TestCheckActivityRequestIDs_MCPProbeRepeatedAfterRowAppears(t *testing.T) {
	mux := http.NewServeMux()
	var mu sync.Mutex
	probed := false
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		row := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
		mu.Lock()
		first := r.URL.Query().Get("request_id") == "hdr-mcp" && !probed
		if first {
			probed = true
		}
		mu.Unlock()
		if first {
			writeEnvelope(w, activityListResponse{})
			return
		}
		// Every later query, matched or not, gets the unfiltered page.
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{row, activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}}, Total: 2})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil {
		t.Fatal("expected failure when ?request_id= answers an unmatched id with the unfiltered page")
	}
	requireNotWrapperMiss(t, res)
}

// A REST row must carry the response header as transport_request_id in the
// ordinary list too, not only in the filtered answers.
func TestCheckActivityRequestIDs_RESTListedRowWithoutTransportID_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		row := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
		switch r.URL.Query().Get("request_id") {
		case "":
			row.TransportRequestID = ""
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{row}, Total: 1})
		case "core-id-1", "rest-rid-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{row}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	if _, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0); err == nil {
		t.Fatal("expected failure when the listed REST row omits transport_request_id")
	}
}

// The repeated MCP probe must not return the call's own record even when the
// copy it returns carries no arguments (so the nonce cannot match it).
func TestCheckActivityRequestIDs_MCPProbeReturnsArgumentFreeCopy_Fails(t *testing.T) {
	mux := http.NewServeMux()
	var mu sync.Mutex
	probed := false
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		row := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
		switch r.URL.Query().Get("request_id") {
		case "hdr-mcp":
			mu.Lock()
			first := !probed
			probed = true
			mu.Unlock()
			if first {
				writeEnvelope(w, activityListResponse{})
				return
			}
			bare := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "hdr-mcp"}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{bare}, Total: 1})
		case "", "core-id-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{row, activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}}, Total: 2})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil {
		t.Fatal("expected failure when the repeated MCP probe returns the call's own record")
	}
	requireNotWrapperMiss(t, res)
}

// The gate correlates the upstream tool_call row, not a wrapper row that
// carries the same arguments: a REST tool_call that lost its transport id
// fails even when an internal_tool_call wrapper listed first still has it.
func TestCheckActivityRequestIDs_WrapperListedFirstDoesNotStandIn_Fails(t *testing.T) {
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-R"}}
	c := activityFake(t, []activityRecord{wrapper, call}, true)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	if _, err := checkActivityRequestIDs(context.Background(), c, calls, 0); err == nil {
		t.Fatal("expected failure when only the wrapper row carries the transport id")
	}
}

// The header probe counts only the tool_call row: a first ?request_id=
// answer holding just the nonce-bearing wrapper is no header hit, even though
// later answers (and the main loop) find the canonical row and pass.
func TestCheckActivityRequestIDs_ProbeWrapperOnlyIsNoHeaderHit(t *testing.T) {
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	var mu sync.Mutex
	headerQueries := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		out := []activityRecord{wrapper, call}
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			mu.Lock()
			headerQueries++
			first := headerQueries == 1
			mu.Unlock()
			if first {
				out = []activityRecord{wrapper}
			}
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err != nil {
		t.Fatalf("unexpected failure: %v", err)
	}
	if res.CorrelationMode != "recorded-id" {
		t.Errorf("mode=%q want recorded-id: the wrapper-only probe answer is not a header hit", res.CorrelationMode)
	}
}

// The MCP header probes ask for call_tool_* wrappers too (the default list
// hides them), and the gate waits for the wrapper, which is written by its own
// event: one that recorded the probe header and lands only after the first
// pass's repeated probe still fails the invariant.
func TestCheckActivityRequestIDs_MCPWrapperCarriesProbeHeader_Fails(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", TransportRequestID: "hdr-mcp", Arguments: map[string]any{"text": "nonce-M"}}
	var mu sync.Mutex
	wrapperQueries := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		rid := q.Get("request_id")
		withWrappers := q.Get("include_call_tool") == "true"
		mu.Lock()
		if withWrappers {
			wrapperQueries++
		}
		// Queries 1-3 are the first probe, the first pass's wrapper lookup and
		// its repeated probe: the wrapper lands after all of them.
		wrapperLanded := wrapperQueries > 3
		mu.Unlock()
		var out []activityRecord
		for _, rec := range []activityRecord{call, wrapper} {
			if rec.ID == "w" && (!withWrappers || !wrapperLanded) {
				continue
			}
			if rid == "" || rec.RequestID == rid || rec.TransportRequestID == rid {
				out = append(out, rec)
			}
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	_, err := checkActivityRequestIDs(context.Background(), c, calls, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "call_tool_* row carries transport_request_id") {
		t.Fatalf("err=%v want the late wrapper's recorded probe header to fail the invariant", err)
	}
}

// The repeated MCP probe must not return the call's wrapper either, even as an
// argument-free copy the nonce cannot match: it is checked by record id.
func TestCheckActivityRequestIDs_MCPProbeReturnsArgumentFreeWrapper_Fails(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	var mu sync.Mutex
	probed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("request_id") {
		case "hdr-mcp":
			mu.Lock()
			first := !probed
			probed = true
			mu.Unlock()
			if first {
				writeEnvelope(w, activityListResponse{})
				return
			}
			bare := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", TransportRequestID: "hdr-mcp"}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{bare}, Total: 1})
		case "", "core-id-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, wrapper}, Total: 2})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil {
		t.Fatal("expected failure when the repeated MCP probe returns the call's wrapper")
	}
	requireNotWrapperMiss(t, res)
}

// The wrapper the gate waits for must be the call's own: it has a record id
// and carries the call's attempt id.
func TestCheckActivityRequestIDs_MCPWrapperIdentity_Fails(t *testing.T) {
	for name, wrapper := range map[string]activityRecord{
		"other attempt id": {ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-other", Arguments: map[string]any{"text": "nonce-M"}},
		"empty attempt id": {ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", Arguments: map[string]any{"text": "nonce-M"}},
		"no record id":     {Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
		"call's record id": {ID: "1", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
	} {
		t.Run(name, func(t *testing.T) {
			call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("request_id") {
				case "":
					writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
				case "core-id-1":
					out := []activityRecord{call}
					if r.URL.Query().Get("include_call_tool") == "true" {
						out = append(out, wrapper)
					}
					writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
				default:
					writeEnvelope(w, activityListResponse{})
				}
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
			res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
			if err == nil {
				t.Fatal("expected failure when the call_tool_* row is not the call's own")
			}
			requireNotWrapperMiss(t, res)
		})
	}
}

// A caller cancellation between passes is reported as such, not as the
// polling deadline.
func TestCheckActivityRequestIDs_CancelBetweenPasses_ReturnsCanceled(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var out []activityRecord
		if rid := q.Get("request_id"); rid == "" || rid == "core-id-1" {
			out = []activityRecord{call}
		}
		// The wrapper lookup is the pass's last request (the wrapper never
		// lands): cancel once the pass is over and the pause has begun.
		if q.Get("request_id") == "core-id-1" && q.Get("include_call_tool") == "true" {
			once.Do(func() { time.AfterFunc(300*time.Millisecond, cancel) })
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(ctx, newClient(srv.URL, "test-key"), calls, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v want context.Canceled", err)
	}
	if res == nil || len(res.Missing) != 1 || !strings.Contains(res.Missing[0], "call_tool_* row") {
		t.Errorf("res=%+v want the completed pass's missing wrapper: canceled in the pause, not mid-request", res)
	}
}

// The MCP probe id is unique to the gate's MCP session, which also sends it on
// retrieve_tools: a discovery row that recorded it fails the invariant, in
// the first probe or the repeated one, though it carries neither the echo
// call's nonce nor its record ids.
func TestCheckActivityRequestIDs_MCPDiscoveryRowCarriesProbeHeader_Fails(t *testing.T) {
	for name, onFirst := range map[string]bool{"first probe": true, "repeated probe": false} {
		t.Run(name, func(t *testing.T) {
			call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
			wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
			discovery := activityRecord{ID: "d", Type: "internal_tool_call", ToolName: "retrieve_tools", RequestID: "core-id-d", TransportRequestID: "hdr-mcp"}
			var mu sync.Mutex
			probes := 0
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("request_id") {
				case "hdr-mcp":
					mu.Lock()
					probes++
					first := probes == 1
					mu.Unlock()
					if first == onFirst {
						writeEnvelope(w, activityListResponse{Activities: []activityRecord{discovery}, Total: 1})
						return
					}
					writeEnvelope(w, activityListResponse{})
				case "", "core-id-1":
					writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, wrapper}, Total: 2})
				default:
					writeEnvelope(w, activityListResponse{})
				}
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
			res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
			if err == nil {
				t.Fatal("expected failure when a discovery row recorded the MCP probe header")
			}
			requireNotWrapperMiss(t, res)
		})
	}
}

// One repeated probe that returned a row fails the invariant for good: a later
// pass whose probe comes back empty does not undo it.
func TestCheckActivityRequestIDs_MCPRepeatedProbeHitIsFinal_Fails(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	discovery := activityRecord{ID: "d", Type: "internal_tool_call", ToolName: "retrieve_tools", RequestID: "core-id-d", TransportRequestID: "hdr-mcp"}
	var mu sync.Mutex
	probes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("request_id") {
		case "hdr-mcp":
			mu.Lock()
			probes++
			n := probes
			mu.Unlock()
			// Only the first pass's repeated probe (the second probe) sees it;
			// the next pass's probe comes back empty.
			if n == 2 {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{discovery}, Total: 1})
				return
			}
			writeEnvelope(w, activityListResponse{})
		case "":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		case "core-id-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, wrapper}, Total: 2})
		default:
			writeEnvelope(w, activityListResponse{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "MCP probe header hdr-mcp") {
		t.Fatalf("err=%v want the repeated probe's hit to fail the invariant", err)
	}
}

// A pass that completes, every lookup in time, but is accepted only after the
// deadline is not reported as a success.
func TestCheckActivityRequestIDs_PassFinishedAfterDeadline_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-A"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}
	start := time.Now()
	var mu sync.Mutex
	reads := 0
	invariantNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		reads++
		if reads == 1 {
			return start // the deadline is set from this
		}
		return start.Add(time.Hour) // the pass is accepted after it
	}
	t.Cleanup(func() { invariantNow = time.Now })
	_, err := checkActivityRequestIDs(context.Background(), c, calls, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "finishing a polling pass") {
		t.Fatalf("err=%v want the late pass to fail on the deadline", err)
	}
}

// The wait between passes ends at the deadline too, instead of sleeping past it.
func TestCheckActivityRequestIDs_DeadlineBetweenPasses_Fails(t *testing.T) {
	// The MCP call's wrapper never lands, so every pass reports it missing.
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	start := time.Now()
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "polling deadline reached while waiting between polling passes") {
		t.Fatalf("err=%v want the deadline to end the wait between passes", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Errorf("took %v; the 2 s pause should end at the 300 ms deadline", elapsed)
	}
	if res == nil || len(res.Missing) != 1 {
		t.Errorf("res=%+v want the last pass's missing wrapper", res)
	}
}

// A deadline inside the first pass reports nothing resolved, not the calls the
// partial pass got through.
func TestCheckActivityRequestIDs_DeadlineInFirstPass_ReportsNoPartialResults(t *testing.T) {
	// nonce-R resolves, nonce-A has no row (missing), nonce-U has no request
	// id (unresolvable), and nonce-B's attempt lookup outlasts the deadline:
	// every count and list the partial pass filled must be cleared.
	recs := []activityRecord{
		{ID: "r", Type: "tool_call", RequestID: "core-id-r", Arguments: map[string]any{"text": "nonce-R"}},
		{ID: "u", Type: "tool_call", RequestID: "", Arguments: map[string]any{"text": "nonce-U"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-2", Arguments: map[string]any{"text": "nonce-B"}},
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	reached := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		rid := r.URL.Query().Get("request_id")
		if rid == "core-id-2" {
			select {
			case reached <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		var out []activityRecord
		for _, rec := range recs {
			if rid == "" || rec.RequestID == rid {
				out = append(out, rec)
			}
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-R"}, {Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}, {Cell: "stdio", Via: "mcp", Nonce: "nonce-U"}, {Cell: "http", Via: "mcp", Nonce: "nonce-B"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "before a full pass completed") {
		t.Fatalf("err=%v want a first-pass deadline failure", err)
	}
	select {
	case <-reached:
	default:
		t.Fatal("the pass never reached the blocked lookup, so it filled nothing to clear")
	}
	if res == nil || res.Resolved != 0 || len(res.Missing) != 0 || len(res.Unresolvable) != 0 {
		t.Errorf("res=%+v want no partial-pass results", res)
	}
}

// The polling requests share the deadline: a listing slower than the whole
// budget ends the check as a timeout instead of passing late.
func TestCheckActivityRequestIDs_SlowListingHitsDeadline_Fails(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-P"}}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-P"}}
	start := time.Now()
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "polling deadline") {
		t.Fatalf("err=%v want a polling-deadline failure", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %v; the deadline should end the listing", elapsed)
	}
}

// A persisted call pushed past the first 100-row page by newer traffic is
// still found: the canonical-row search pages the tool_call rows.
func TestCheckActivityRequestIDs_CallOnSecondPage_Passes(t *testing.T) {
	var rows []activityRecord
	for i := 0; i < 120; i++ {
		rows = append(rows, activityRecord{ID: fmt.Sprintf("n%d", i), Type: "tool_call", RequestID: fmt.Sprintf("newer-%d", i), Arguments: map[string]any{"text": "other"}})
	}
	target := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-P"}}
	rows = append(rows, target)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		rid := q.Get("request_id")
		var out []activityRecord
		for _, rec := range rows {
			if rid == "" || rec.RequestID == rid {
				out = append(out, rec)
			}
		}
		total := len(out)
		// The API caps a page at 100 rows.
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > 100 {
			limit = 100
		}
		offset, _ := strconv.Atoi(q.Get("offset"))
		if offset > len(out) {
			offset = len(out)
		}
		end := offset + limit
		if end > len(out) {
			end = len(out)
		}
		writeEnvelope(w, activityListResponse{Activities: out[offset:end], Total: total})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, "test-key")
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-P"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err != nil {
		t.Fatalf("unexpected failure: %v (missing=%v)", err, res)
	}
}

// A nonce-bearing companion of another type never stands in for the missing
// tool_call row.
func TestCheckActivityRequestIDs_CompanionOnly_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "w", Type: "internal_tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when only a companion row carries the nonce")
	}
	if len(res.Missing) != 1 {
		t.Errorf("missing=%v want the nonce", res.Missing)
	}
}

// Two calls that differ in every correlation field but share one attempt id
// would each still find their own row by it; the gate refuses the pair.
func TestCheckActivityRequestIDs_SharedAttemptID_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R1"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-1", TransportRequestID: "rest-rid-2", Arguments: map[string]any{"text": "nonce-R2"}},
	}, false)
	calls := []issuedCall{
		{Cell: "stdio", Via: "rest", Nonce: "nonce-R1", HeaderRequestID: "rest-rid-1"},
		{Cell: "stdio", Via: "rest", Nonce: "nonce-R2", HeaderRequestID: "rest-rid-2"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when two calls share one attempt id")
	}
	// Both calls are refused as one conflicting group.
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 2 || !strings.Contains(res.Unresolvable[0], "every one of nonces [nonce-R1 nonce-R2]") {
		t.Fatalf("res=%+v want both calls refused for the shared attempt id", res)
	}
}

// A cancellation that lands while the end-of-pass deadline is read is the
// caller's, not a deadline failure, and the pass is not accepted.
func TestCheckActivityRequestIDs_CancelDuringFinalCheck_ReturnsCanceled(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-A"}},
	}, false)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	var mu sync.Mutex
	reads := 0
	invariantNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		reads++
		if reads > 1 {
			cancel() // the caller cancels while the pass is being accepted
		}
		return start
	}
	t.Cleanup(func() { invariantNow = time.Now })
	_, err := checkActivityRequestIDs(ctx, c, calls, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v want context.Canceled", err)
	}
}

// Call B's newest row has its own attempt id, but an older tool_call row of B
// carries A's: the lookup by A's id returns two tool_call rows, and the gate
// refuses it.
func TestCheckActivityRequestIDs_OlderRowSharesAttemptID_Fails(t *testing.T) {
	c := activityFake(t, []activityRecord{
		{ID: "3", Type: "tool_call", RequestID: "core-id-B", TransportRequestID: "rest-rid-B", Arguments: map[string]any{"text": "nonce-B"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-A", TransportRequestID: "rest-rid-A", Arguments: map[string]any{"text": "nonce-A"}},
		{ID: "1", Type: "tool_call", RequestID: "core-id-A", TransportRequestID: "rest-rid-B", Arguments: map[string]any{"text": "nonce-B"}},
	}, false)
	calls := []issuedCall{
		{Cell: "stdio", Via: "rest", Nonce: "nonce-A", HeaderRequestID: "rest-rid-A"},
		{Cell: "stdio", Via: "rest", Nonce: "nonce-B", HeaderRequestID: "rest-rid-B"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when another call's older row carries the attempt id")
	}
	// Both calls are refused: A's id is carried by B's older row, and that
	// older row of B shares an attempt id with another listed row.
	if res == nil || len(res.Unresolvable) != 2 || !strings.Contains(res.Unresolvable[0], "tool_call row 1") || !strings.Contains(res.Unresolvable[1], "nonce nonce-B: listed tool_call rows 1 and 2 share request_id core-id-A") {
		t.Fatalf("unresolvable=%v want the duplicate row named for both calls", res)
	}
}

// pagedActivityFake serves rows newest first and honors limit (capped at 100)
// and offset. filtered decides which rows a request_id query returns.
func pagedActivityFake(t *testing.T, rows []activityRecord, filtered func(rec activityRecord, rid string) bool) *Client {
	t.Helper()
	return pagedActivityFakeOpts(t, rows, pagedFakeOpts{filter: func(rec activityRecord, q url.Values) bool {
		return filtered(rec, q.Get("request_id"))
	}})
}

// pagedFakeOpts tunes pagedActivityFakeOpts: filter decides which rows a
// request_id query returns (it sees the whole query); page, when set, cuts
// the page served instead of the honest offset/limit slice.
type pagedFakeOpts struct {
	filter func(rec activityRecord, q url.Values) bool
	page   func(out []activityRecord, offset, limit int) []activityRecord
}

func pagedActivityFakeOpts(t *testing.T, rows []activityRecord, o pagedFakeOpts) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		rid := q.Get("request_id")
		var out []activityRecord
		for _, rec := range rows {
			if rid == "" || o.filter(rec, q) {
				out = append(out, rec)
			}
		}
		total := len(out)
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > 100 {
			limit = 100
		}
		offset, _ := strconv.Atoi(q.Get("offset"))
		offset = min(offset, len(out))
		end := min(offset+limit, len(out))
		served := out[offset:end]
		if o.page != nil && rid != "" {
			served = o.page(out, offset, limit)
		}
		writeEnvelope(w, activityListResponse{Activities: served, Total: total})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newClient(srv.URL, "test-key")
}

func matchesEitherID(rec activityRecord, rid string) bool {
	return rec.RequestID == rid || (rec.TransportRequestID != "" && rec.TransportRequestID == rid)
}

// The older tool_call row sharing the attempt id sits past the first page of
// the attempt-id lookup (behind rows that reused the id as their X-Request-Id):
// the lookup pages to it.
func TestCheckActivityRequestIDs_SharedAttemptIDOnSecondPage_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
	}
	for i := 0; i < 120; i++ {
		rows = append(rows, activityRecord{ID: "pd-" + strconv.Itoa(i), Type: "policy_decision", RequestID: "other-" + strconv.Itoa(i), TransportRequestID: "core-id-A"})
	}
	rows = append(rows, activityRecord{ID: "old", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-old"}})
	c := pagedActivityFake(t, rows, matchesEitherID)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when an older tool_call row on page two shares the attempt id")
	}
	if res == nil || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "also carried by tool_call row old") {
		t.Fatalf("res=%+v want the page-two row named", res)
	}
}

// The ordinary list shows two calls with one attempt id, but the filtered
// lookups return only the first call's row: neither call is resolved.
func TestCheckActivityRequestIDs_SharedAttemptIDFilteredOmitsOne_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-1"}},
		{ID: "2", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-2"}},
	}
	c := pagedActivityFake(t, rows, func(rec activityRecord, rid string) bool {
		return rec.ID == "1" && matchesEitherID(rec, rid)
	})
	calls := []issuedCall{
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-1"},
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-2"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when two listed calls share an attempt id")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 2 {
		t.Fatalf("res=%+v want both calls refused", res)
	}
}

// The ordinary list shows an older row of call B carrying call A's attempt id,
// but the filtered lookups omit it: the listed row alone refuses call A.
func TestCheckActivityRequestIDs_ListedOlderRowSharesAttemptID_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "a", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
		{ID: "b", Type: "tool_call", RequestID: "core-id-B", Arguments: map[string]any{"text": "nonce-B"}},
		{ID: "b-old", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-B"}},
	}
	c := pagedActivityFake(t, rows, func(rec activityRecord, rid string) bool {
		return rec.ID != "b-old" && matchesEitherID(rec, rid)
	})
	calls := []issuedCall{
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"},
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-B"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when a listed older row shares call A's attempt id")
	}
	if res == nil || len(res.Unresolvable) != 2 || !strings.Contains(res.Unresolvable[0], "listed tool_call row b-old") || !strings.Contains(res.Unresolvable[1], "nonce nonce-B: listed tool_call rows b-old and a share request_id core-id-A") {
		t.Fatalf("res=%+v want the listed row named for both calls", res)
	}
}

// The expected row is on page one of the attempt-id lookup, and more matches
// remain past the page bound: the lookup is incomplete and the call is not
// counted as resolved.
func TestCheckActivityRequestIDs_AttemptLookupPastPageBound_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
	}
	for i := 0; i < requestIDLookupPages*100; i++ {
		rows = append(rows, activityRecord{ID: "pd-" + strconv.Itoa(i), Type: "policy_decision", RequestID: "other-" + strconv.Itoa(i), TransportRequestID: "core-id-A"})
	}
	rows = append(rows, activityRecord{ID: "far", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-far"}})
	c := pagedActivityFake(t, rows, matchesEitherID)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when the attempt-id lookup is cut at its page bound")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "lookup incomplete") {
		t.Fatalf("res=%+v want an incomplete lookup reported", res)
	}
}

// The initial header probe shares the polling deadline: a probe page that
// stalls past it ends the check on the deadline.
func TestCheckActivityRequestIDs_StalledHeaderProbeHitsDeadline_Fails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		writeEnvelope(w, activityListResponse{})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	start := time.Now()
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "probing X-Request-Id rest-rid-1") {
		t.Fatalf("err=%v want the probe to end on the deadline", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("took %v: the probe overran the deadline", elapsed)
	}
}

// fillerRows are n policy_decision rows that a request_id query for id
// matches by their transport id only.
func fillerRows(n int, id string) []activityRecord {
	var out []activityRecord
	for i := 0; i < n; i++ {
		out = append(out, activityRecord{ID: "pd-" + strconv.Itoa(i), Type: "policy_decision", RequestID: "other-" + strconv.Itoa(i), TransportRequestID: id})
	}
	return out
}

// A request-id lookup whose page two repeats page one (101 matches) is not
// taken as complete: the duplicate on the real page two is not missed.
func TestCheckActivityRequestIDs_RepeatedLookupPage_Fails(t *testing.T) {
	rows := append([]activityRecord{
		{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
	}, fillerRows(99, "core-id-A")...)
	rows = append(rows, activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-old"}})
	c := pagedActivityFakeOpts(t, rows, pagedFakeOpts{
		filter: func(rec activityRecord, q url.Values) bool { return matchesEitherID(rec, q.Get("request_id")) },
		page: func(out []activityRecord, _, limit int) []activityRecord {
			return out[:min(limit, len(out))] // every offset serves page one
		},
	})
	res, err := checkActivityRequestIDs(context.Background(), c, []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}, 0)
	if err == nil {
		t.Fatal("expected failure when a lookup repeats its first page")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "reported 101 matches, 100 distinct rows read") {
		t.Fatalf("res=%+v want an incomplete lookup", res)
	}
}

// A short page while the reported total says more rows match is not the end
// of the answer.
func TestCheckActivityRequestIDs_ShortLookupPage_Fails(t *testing.T) {
	rows := append([]activityRecord{
		{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
	}, fillerRows(49, "core-id-A")...)
	// Unrelated rows push the duplicate past the ordinary list's first page.
	for i := 0; i < 60; i++ {
		rows = append(rows, activityRecord{ID: "u-" + strconv.Itoa(i), Type: "policy_decision", RequestID: "unrelated-" + strconv.Itoa(i)})
	}
	rows = append(rows, activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-old"}})
	c := pagedActivityFakeOpts(t, rows, pagedFakeOpts{
		filter: func(rec activityRecord, q url.Values) bool { return matchesEitherID(rec, q.Get("request_id")) },
		page: func(out []activityRecord, offset, _ int) []activityRecord {
			return out[offset:min(offset+50, len(out))] // 50 rows for limit=100
		},
	})
	res, err := checkActivityRequestIDs(context.Background(), c, []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}, 0)
	if err == nil {
		t.Fatal("expected failure when a short page leaves matches unread")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "reported 51 matches, 50 distinct rows read") {
		t.Fatalf("res=%+v want an incomplete lookup", res)
	}
}

// The REST X-Request-Id lookup alone is cut at the page bound (its matches
// carry the header as transport id, the attempt-id lookup is small): the call
// stays unresolved.
func TestCheckActivityRequestIDs_RESTHeaderLookupPastPageBound_Fails(t *testing.T) {
	rows := append([]activityRecord{
		{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}},
	}, fillerRows(requestIDLookupPages*100, "rest-rid-1")...)
	c := pagedActivityFake(t, rows, matchesEitherID)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when the REST header lookup is cut")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "REST nonce nonce-R: lookup incomplete") {
		t.Fatalf("res=%+v want the REST header lookup reported incomplete", res)
	}
}

// The MCP wrapper lookup alone (include_call_tool=true) is cut at the page
// bound: the call stays unresolved.
func TestCheckActivityRequestIDs_MCPWrapperLookupPastPageBound_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "call-M", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}},
		{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}},
	}
	for i := 0; i < requestIDLookupPages*100; i++ {
		rows = append(rows, activityRecord{ID: "rt-" + strconv.Itoa(i), Type: "internal_tool_call", ToolName: "retrieve_tools", RequestID: "core-id-M"})
	}
	c := pagedActivityFakeOpts(t, rows, pagedFakeOpts{filter: func(rec activityRecord, q url.Values) bool {
		if rec.Type == "internal_tool_call" && q.Get("include_call_tool") != "true" {
			return false
		}
		return matchesEitherID(rec, q.Get("request_id"))
	}})
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when the wrapper lookup is cut")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "MCP nonce nonce-M: lookup incomplete") {
		t.Fatalf("res=%+v want the wrapper lookup reported incomplete", res)
	}
}

// Both tool_call rows come back under their shared REST header, but the older
// one lies beyond the ordinary scan and the attempt-id lookup omits it: the
// header lookup's own rows refuse the call.
func TestCheckActivityRequestIDs_RESTHeaderLookupShowsSharedAttemptID_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-old"}}
	var mu sync.Mutex
	probes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		// The duplicate shows up only under the header, after the first
		// probe, so the polling pass's header lookup is what sees it.
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			mu.Lock()
			probes++
			n := probes
			mu.Unlock()
			if n > 1 {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, dup}, Total: 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil {
		t.Fatal("expected failure when the header lookup shows another row with the attempt id")
	}
	if res == nil || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "REST nonce nonce-R: request_id core-id-R is also carried by tool_call row dup") {
		t.Fatalf("res=%+v want the header lookup's duplicate named", res)
	}
}

// probeTotalFake answers the MCP header id with no rows but a reported total
// of 1 on the probes listed in incompleteOn (1 = the first probe, 2 = the
// repeated one); every other query is answered honestly from rows.
func probeTotalFake(t *testing.T, rows []activityRecord, header string, incompleteOn int) *Client {
	t.Helper()
	var mu sync.Mutex
	probes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		rid := r.URL.Query().Get("request_id")
		if rid == header {
			mu.Lock()
			probes++
			n := probes
			mu.Unlock()
			total := 0
			if n == incompleteOn {
				total = 1
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{}, Total: total})
			return
		}
		var out []activityRecord
		for _, rec := range rows {
			if rid == "" || matchesEitherID(rec, rid) {
				out = append(out, rec)
			}
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newClient(srv.URL, "test-key")
}

// An MCP header probe answered with no rows but more matches reported did not
// confirm the header is absent: both probes fail the invariant on it.
func TestCheckActivityRequestIDs_IncompleteMCPProbe_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
		{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
	}
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	for _, stage := range []int{1, 2} {
		_, err := checkActivityRequestIDs(context.Background(), probeTotalFake(t, rows, "hdr-mcp", stage), calls, 0)
		if err == nil || !strings.Contains(err.Error(), "MCP probe header hdr-mcp: lookup incomplete") {
			t.Fatalf("probe %d: err=%v want the incomplete probe to fail", stage, err)
		}
	}
}

// A repeated page whose rows include one without a record id cannot be
// counted to completion: the lookup reports the row.
func TestCheckActivityRequestIDs_RepeatedPageWithIDlessRow_Fails(t *testing.T) {
	rows := append([]activityRecord{
		{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
		{Type: "policy_decision", RequestID: "core-id-A"},
	}, fillerRows(98, "core-id-A")...)
	rows = append(rows, activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-old"}})
	c := pagedActivityFakeOpts(t, rows, pagedFakeOpts{
		filter: func(rec activityRecord, q url.Values) bool { return matchesEitherID(rec, q.Get("request_id")) },
		page: func(out []activityRecord, _, limit int) []activityRecord {
			return out[:min(limit, len(out))]
		},
	})
	res, err := checkActivityRequestIDs(context.Background(), c, []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}, 0)
	if err == nil {
		t.Fatal("expected failure when a repeated page carries a row without a record id")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "row without a record id") {
		t.Fatalf("res=%+v want the id-less row reported", res)
	}
}

// The REST header lookup returns the call's row and then a copy with the same
// record id that carries neither id: the copy is not deduplicated away, so
// the every-row-carries-the-id check refuses the call.
func TestCheckActivityRequestIDs_RESTHeaderConflictingCopy_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	copyRow := call
	copyRow.RequestID, copyRow.TransportRequestID = "elsewhere", "elsewhere-too"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("request_id") {
		case "rest-rid-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, copyRow}, Total: 1})
		case "core-id-R", "":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{}})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil || !strings.Contains(err.Error(), "carry neither the id") {
		t.Fatalf("err=%v want the conflicting copy to fail the header lookup", err)
	}
}

// Only the wrapper lookup (include_call_tool=true) returns a second tool_call
// row carrying the MCP call's attempt id: the call stays unresolved and the
// duplicate is named.
func TestCheckActivityRequestIDs_MCPWrapperLookupShowsSharedAttemptID_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "call-M", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}},
		{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}},
	}
	for i := 0; i < 120; i++ {
		rows = append(rows, activityRecord{ID: "x-" + strconv.Itoa(i), Type: "tool_call", RequestID: "other-" + strconv.Itoa(i), Arguments: map[string]any{"text": "x"}})
	}
	rows = append(rows, activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-old"}})
	c := pagedActivityFakeOpts(t, rows, pagedFakeOpts{filter: func(rec activityRecord, q url.Values) bool {
		if rec.ID == "dup" && q.Get("include_call_tool") != "true" {
			return false
		}
		if rec.Type == "internal_tool_call" && q.Get("include_call_tool") != "true" {
			return false
		}
		return matchesEitherID(rec, q.Get("request_id"))
	}})
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err == nil {
		t.Fatal("expected failure when the wrapper lookup shows another row with the attempt id")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "MCP nonce nonce-M: request_id core-id-M is also carried by tool_call row dup") {
		t.Fatalf("res=%+v want the wrapper lookup's duplicate named", res)
	}
}

// An MCP header probe answered with a success envelope that holds no activity
// list (data null or {}) is not an empty answer: both probes fail on it.
func TestCheckActivityRequestIDs_MalformedMCPProbeAnswer_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
		{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}},
	}
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	for i, bad := range malformedListPayloads {
		for _, stage := range []int{1, 2} {
			var mu sync.Mutex
			probes := 0
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
				rid := r.URL.Query().Get("request_id")
				if rid == "hdr-mcp" {
					mu.Lock()
					probes++
					n := probes
					mu.Unlock()
					if n == stage {
						bad(w)
					} else {
						writeEnvelope(w, activityListResponse{Activities: []activityRecord{}})
					}
					return
				}
				var out []activityRecord
				for _, rec := range rows {
					if rid == "" || matchesEitherID(rec, rid) {
						out = append(out, rec)
					}
				}
				writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
			})
			srv := httptest.NewServer(mux)
			_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
			srv.Close()
			if err == nil || !strings.Contains(err.Error(), "MCP probe header hdr-mcp: lookup incomplete") {
				t.Fatalf("payload %d, probe %d: err=%v want the malformed answer to fail the probe", i, stage, err)
			}
		}
	}
}

// Page one reports 101 matches; page two repeats it and reports 100. The
// lookup is incomplete, not finished by the lower total.
func TestCheckActivityRequestIDs_ShrinkingTotalRepeatedPage_Fails(t *testing.T) {
	page := append([]activityRecord{
		{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
	}, fillerRows(99, "core-id-A")...)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("request_id") == "" {
			writeEnvelope(w, activityListResponse{Activities: page[:1], Total: 1})
			return
		}
		total := 101
		if q.Get("offset") != "0" {
			total = 100
		}
		writeEnvelope(w, activityListResponse{Activities: page, Total: total})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}, 0)
	if err == nil {
		t.Fatal("expected failure when page two repeats page one under a lower total")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "reported 101 matches, then 100") {
		t.Fatalf("res=%+v want the shrinking total reported", res)
	}
}

// The REST header lookup returns the call's row and then a copy of the same
// record with the header moved into request_id: both carry the queried id,
// but they conflict, and the call is refused.
func TestCheckActivityRequestIDs_RESTHeaderConflictingCarryingCopy_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	copyRow := call
	copyRow.RequestID = "rest-rid-1"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("request_id") {
		case "rest-rid-1":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, copyRow}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil {
		t.Fatal("expected failure on conflicting copies of the call's record")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "conflicting copies of record call-R") {
		t.Fatalf("res=%+v want the conflicting copies reported", res)
	}
}

// Only the wrapper lookup (include_call_tool=true) returns an extra row that
// carries neither id, with the total counting just the two matching rows: the
// every-row check on that lookup refuses the call.
func TestCheckActivityRequestIDs_MCPWrapperLookupForeignRow_Fails(t *testing.T) {
	call := activityRecord{ID: "call-M", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	foreign := activityRecord{ID: "f", Type: "policy_decision", RequestID: "unrelated"}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("request_id") == "":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		case q.Get("request_id") == "core-id-M" && q.Get("include_call_tool") == "true":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, wrapper, foreign}, Total: 2})
		case q.Get("request_id") == "core-id-M":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{}})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil {
		t.Fatal("expected failure when the wrapper lookup returns a row without the attempt id")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "returned rows that carry neither the id") {
		t.Fatalf("res=%+v want the foreign row reported", res)
	}
}

// malformedListPayloads are success envelopes whose data is not an activity
// list with a total.
var malformedListPayloads = []func(w http.ResponseWriter){
	func(w http.ResponseWriter) { writeEnvelope(w, nil) },
	func(w http.ResponseWriter) { writeEnvelope(w, map[string]any{}) },
	func(w http.ResponseWriter) { writeEnvelope(w, []any{}) },
	func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	},
	func(w http.ResponseWriter) { writeEnvelope(w, map[string]any{"activities": []any{}, "total": "0"}) },
	func(w http.ResponseWriter) { writeEnvelope(w, map[string]any{"activities": []any{}, "total": -1}) },
	func(w http.ResponseWriter) { writeEnvelope(w, map[string]any{"activities": []any{nil}, "total": 1}) },
	func(w http.ResponseWriter) { writeEnvelope(w, map[string]any{"activities": []any{}, "total": nil}) },
}

// A REST call's first header probe answered with a malformed payload does not
// abort the invariant: it is no header hit, and the polling verifies the call.
func TestCheckActivityRequestIDs_MalformedRESTProbeAnswer_Recovers(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	for i, bad := range malformedListPayloads {
		var mu sync.Mutex
		probes := 0
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			rid := r.URL.Query().Get("request_id")
			if rid == "rest-rid-1" {
				mu.Lock()
				probes++
				n := probes
				mu.Unlock()
				if n == 1 {
					bad(w)
					return
				}
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
		res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
		srv.Close()
		if err != nil || res.Resolved != 1 || res.CorrelationMode != "recorded-id" {
			t.Fatalf("payload %d: res=%+v err=%v want the call verified by polling, the probe counted as no hit", i, res, err)
		}
	}
}

// A page that holds the call's row but reports a total of 0 contradicts
// itself: the lookup is incomplete and the call is not resolved.
func TestCheckActivityRequestIDs_UnderreportedTotal_Fails(t *testing.T) {
	call := activityRecord{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		total := 1
		if r.URL.Query().Get("request_id") == "core-id-A" {
			total = 0
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: total})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}, 0)
	if err == nil {
		t.Fatal("expected failure when a lookup returns more rows than its total")
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "reported 0 matches but returned 1 distinct rows") {
		t.Fatalf("res=%+v want the contradiction reported", res)
	}
}

// A later REST call that reused an earlier call's attempt id as its
// X-Request-Id: the two tool_call rows overlap only through
// transport_request_id, their attempt ids differ, and the gate passes.
func TestCheckActivityRequestIDs_TransportOnlyOverlap_Passes(t *testing.T) {
	rows := []activityRecord{
		{ID: "call-B", Type: "tool_call", RequestID: "core-id-B", TransportRequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-B"}},
		{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}},
	}
	c := pagedActivityFake(t, rows, matchesEitherID)
	calls := []issuedCall{
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"},
		{Cell: "stdio", Via: "rest", Nonce: "nonce-B", HeaderRequestID: "core-id-A"},
	}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err != nil || res.Resolved != 2 {
		t.Fatalf("res=%+v err=%v want both calls resolved", res, err)
	}
}

// The first REST header probe returns two distinct tool_call rows with one
// attempt id; the duplicate is gone by the time the gate polls. The probe's
// sighting fails the invariant.
func TestCheckActivityRequestIDs_ProbeSeesSharedAttemptID_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-old"}}
	var mu sync.Mutex
	probes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			mu.Lock()
			probes++
			n := probes
			mu.Unlock()
			if n == 1 {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, dup}, Total: 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil || !strings.Contains(err.Error(), "returned tool_call rows call-R and dup with one request_id core-id-R") {
		t.Fatalf("err=%v want the probe's duplicate to fail the invariant", err)
	}
}

// The first REST header probe's second page holds a duplicate tool_call row
// under a shrinking total: the page's rows still count, and the duplicate
// fails the invariant although every later answer is clean.
func TestCheckActivityRequestIDs_ProbeDuplicateOnShrinkingPage_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-old"}}
	page1 := append([]activityRecord{call}, fillerRows(99, "rest-rid-1")...)
	var mu sync.Mutex
	probed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("request_id") == "rest-rid-1" {
			mu.Lock()
			first := !probed
			if q.Get("offset") != "0" {
				probed = true
			}
			mu.Unlock()
			if first && q.Get("offset") == "0" {
				writeEnvelope(w, activityListResponse{Activities: page1, Total: 102})
				return
			}
			if first {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{dup}, Total: 101})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "returned tool_call rows call-R and dup") {
		t.Fatalf("err=%v want the probe's duplicate on the shrinking page to fail the invariant", err)
	}
}

// A duplicate seen by one polling pass is final: the next pass, whose answers
// no longer show it, does not pass the gate.
func TestCheckActivityRequestIDs_PollingDuplicateIsFinal_Fails(t *testing.T) {
	call := activityRecord{ID: "call-A", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-A"}}
	dup := activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-A", Arguments: map[string]any{"text": "nonce-old"}}
	var mu sync.Mutex
	lookups := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "core-id-A" {
			mu.Lock()
			lookups++
			n := lookups
			mu.Unlock()
			if n == 1 {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, dup}, Total: 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-A"}}, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "two attempts share one request_id") {
		t.Fatalf("res=%+v err=%v want the first pass's duplicate to be final", res, err)
	}
}

// The filtered lookups return the call's record id, nonce and ids, but as an
// internal_tool_call: not the tool_call the list showed, so not resolved.
func TestCheckActivityRequestIDs_FilteredLookupChangesType_Fails(t *testing.T) {
	for _, via := range []string{"rest", "mcp"} {
		call := activityRecord{ID: "call-1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-1"}}
		hdr := ""
		if via == "rest" {
			hdr = "rest-rid-1"
			call.TransportRequestID = hdr
		}
		changed := call
		changed.Type = "internal_tool_call"
		mux := http.NewServeMux()
		// One lookup at a time is retyped: the REST call's header lookup, the
		// MCP call's attempt-id lookup.
		retyped := "core-id-1"
		if via == "rest" {
			retyped = hdr
		}
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("request_id") == retyped {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{changed}, Total: 1})
				return
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{{Cell: "stdio", Via: via, Nonce: "nonce-1", HeaderRequestID: hdr}}
		res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
		srv.Close()
		if err == nil || res == nil || res.Resolved != 0 {
			t.Fatalf("%s: res=%+v err=%v want the retyped record unresolved", via, res, err)
		}
	}
}

// The first REST probe's page holds the call, a null element and a duplicate:
// the decodable rows are still checked, so the duplicate fails the invariant
// although polling later sees only the call.
func TestCheckActivityRequestIDs_ProbeDuplicateOnMalformedPage_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-old"}}
	for name, middle := range map[string]any{"null element": nil, "row without id": activityRecord{Type: "policy_decision", RequestID: "x", TransportRequestID: "rest-rid-1"}} {
		var mu sync.Mutex
		probed := false
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("request_id") == "rest-rid-1" {
				mu.Lock()
				first := !probed
				probed = true
				mu.Unlock()
				if first {
					writeEnvelope(w, map[string]any{"activities": []any{call, middle, dup}, "total": 3})
					return
				}
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
		_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "returned tool_call rows call-R and dup") {
			t.Fatalf("%s: err=%v want the duplicate on the malformed page to fail the invariant", name, err)
		}
	}
}

// The first REST probe's page shows a duplicate attempt id but carries no
// usable total; polling later sees only the call's row. The rows that came
// with the bad total are still checked, so the duplicate fails the invariant.
func TestCheckActivityRequestIDs_ProbeDuplicateWithoutTotal_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := activityRecord{ID: "dup", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-old"}}
	for name, payload := range map[string]map[string]any{
		"missing total":  {"activities": []any{call, dup}},
		"string total":   {"activities": []any{call, dup}, "total": "2"},
		"negative total": {"activities": []any{call, dup}, "total": -1},
		"null total":     {"activities": []any{call, dup}, "total": nil},
	} {
		var mu sync.Mutex
		probed := false
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("request_id") == "rest-rid-1" {
				mu.Lock()
				first := !probed
				probed = true
				mu.Unlock()
				if first {
					writeEnvelope(w, payload)
					return
				}
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
		_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "returned tool_call rows call-R and dup") {
			t.Fatalf("%s: err=%v want the duplicate on the page without a total to fail the invariant", name, err)
		}
	}
}

// Only the ordinary list shows the duplicate: the call's newest row plus two
// older rows of the same nonce sharing another attempt id. Every filtered
// lookup returns the newest row alone; the listed retries still fail it.
func TestCheckActivityRequestIDs_ListedOlderRetriesShareAttemptID_Fails(t *testing.T) {
	newest := activityRecord{ID: "r3", Type: "tool_call", RequestID: "core-id-3", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	older1 := activityRecord{ID: "r2", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-0", Arguments: map[string]any{"text": "nonce-R"}}
	older2 := activityRecord{ID: "r1", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-9", Arguments: map[string]any{"text": "nonce-R"}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "" {
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{newest, older1, older2}, Total: 3})
			return
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{newest}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil || res == nil || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "listed tool_call rows r2 and r1 share request_id core-id-old") {
		t.Fatalf("res=%+v err=%v want the listed retries' shared id to fail the check", res, err)
	}
}

// Two REST calls with distinct newest attempt ids each have one older retry,
// and the two retries share an attempt id. Only the ordinary list shows both
// retries; each header lookup sees only its own. Both calls are refused.
func TestCheckActivityRequestIDs_ListedRetriesShareAttemptIDAcrossCalls_Fails(t *testing.T) {
	rows := []activityRecord{
		{ID: "a2", Type: "tool_call", RequestID: "core-id-A", TransportRequestID: "rest-rid-A", Arguments: map[string]any{"text": "nonce-A"}},
		{ID: "b2", Type: "tool_call", RequestID: "core-id-B", TransportRequestID: "rest-rid-B", Arguments: map[string]any{"text": "nonce-B"}},
		{ID: "a1", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-A", Arguments: map[string]any{"text": "nonce-A"}},
		{ID: "b1", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-B", Arguments: map[string]any{"text": "nonce-B"}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		rid := r.URL.Query().Get("request_id")
		var out []activityRecord
		for _, rec := range rows {
			// A lookup never shows another call's retry.
			if rid == "" || (rec.TransportRequestID == rid) || (rec.RequestID == rid && rid != "core-id-old") {
				out = append(out, rec)
			}
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{
		{Cell: "stdio", Via: "rest", Nonce: "nonce-A", HeaderRequestID: "rest-rid-A"},
		{Cell: "stdio", Via: "rest", Nonce: "nonce-B", HeaderRequestID: "rest-rid-B"},
	}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil || res == nil || res.Resolved != 0 || len(res.Unresolvable) != 2 ||
		!strings.Contains(res.Unresolvable[0], "listed tool_call rows a1 and b1 share request_id core-id-old") ||
		!strings.Contains(res.Unresolvable[1], "listed tool_call rows b1 and a1 share request_id core-id-old") {
		t.Fatalf("res=%+v err=%v want both calls refused for the shared retry id", res, err)
	}
}

// The first REST probe's malformed page shows record B twice: once as a
// wrapper and once as a tool_call sharing A's attempt id, agreeing on both
// ids. The copies differ in type, so both are kept and the duplicate fails
// the invariant although polling is clean.
func TestCheckActivityRequestIDs_ProbeCopyDiffersInType_Fails(t *testing.T) {
	call := activityRecord{ID: "A", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	wrapperB := activityRecord{ID: "B", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-old"}}
	toolB := wrapperB // differs only in type
	toolB.Type = "tool_call"
	var mu sync.Mutex
	probed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			mu.Lock()
			first := !probed
			probed = true
			mu.Unlock()
			if first {
				writeEnvelope(w, map[string]any{"activities": []any{call, wrapperB, nil, toolB}, "total": 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "returned tool_call rows A and B") {
		t.Fatalf("err=%v want the type-differing copy kept and the duplicate failing the invariant", err)
	}
}

// The ordinary list shows only each call's newest row. Each header lookup
// shows its own call's older retry, and the two retries share an attempt id:
// no single answer holds both, so the pass compares across answers and
// refuses both calls.
func TestCheckActivityRequestIDs_RetriesShareAttemptIDAcrossLookups_Fails(t *testing.T) {
	a2 := activityRecord{ID: "a2", Type: "tool_call", RequestID: "core-id-A", TransportRequestID: "rest-rid-A", Arguments: map[string]any{"text": "nonce-A"}}
	b2 := activityRecord{ID: "b2", Type: "tool_call", RequestID: "core-id-B", TransportRequestID: "rest-rid-B", Arguments: map[string]any{"text": "nonce-B"}}
	a1 := activityRecord{ID: "a1", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-A", Arguments: map[string]any{"text": "nonce-A"}}
	b1 := activityRecord{ID: "b1", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-B", Arguments: map[string]any{"text": "nonce-B"}}
	answers := map[string][]activityRecord{
		"":           {a2, b2},
		"rest-rid-A": {a2, a1},
		"rest-rid-B": {b2, b1},
		"core-id-A":  {a2},
		"core-id-B":  {b2},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		out := answers[r.URL.Query().Get("request_id")]
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{
		{Cell: "stdio", Via: "rest", Nonce: "nonce-A", HeaderRequestID: "rest-rid-A"},
		{Cell: "stdio", Via: "rest", Nonce: "nonce-B", HeaderRequestID: "rest-rid-B"},
	}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil || res == nil || res.Resolved != 0 || len(res.Unresolvable) != 2 ||
		!strings.Contains(res.Unresolvable[0], "nonce nonce-A: tool_call rows a1 and b1 (seen across this pass's answers) share request_id core-id-old") ||
		!strings.Contains(res.Unresolvable[1], "nonce nonce-B: tool_call rows b1 and a1 (seen across this pass's answers) share request_id core-id-old") {
		t.Fatalf("res=%+v err=%v want both calls refused for retries sharing an id across lookups", res, err)
	}
}

// Two copies of one record that differ only in a field the gate does not
// model (duration_us) still conflict: the lookup is incomplete, not one
// distinct row matching a total of 1.
func TestActivityByRequestID_CopiesDifferInUnmodeledField_Incomplete(t *testing.T) {
	row := func(field string, v any) map[string]any {
		return map[string]any{"id": "r1", "type": "tool_call", "request_id": "core-id-1", field: v}
	}
	// Integers past float64's exact range differ only in their last digit.
	big1, big2 := json.Number("9007199254740992"), json.Number("9007199254740993")
	for name, pair := range map[string][2]any{
		"duration_us":  {row("duration_us", 1), row("duration_us", 2)},
		"large number": {row("metadata", map[string]any{"counter": big1}), row("metadata", map[string]any{"counter": big2})},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			writeEnvelope(w, map[string]any{"activities": []any{pair[0], pair[1]}, "total": 1})
		})
		srv := httptest.NewServer(mux)
		recs, err := activityByRequestID(context.Background(), newClient(srv.URL, "test-key"), "core-id-1", false)
		srv.Close()
		if !errors.Is(err, errLookupIncomplete) || !strings.Contains(err.Error(), "conflicting copies of record r1") || len(recs) != 2 {
			t.Fatalf("%s: recs=%d err=%v want conflicting copies kept and the lookup incomplete", name, len(recs), err)
		}
	}
}

// Only the wrapper-inclusive attempt lookup returns the MCP call's row with a
// transport id (still matching by attempt id). The default lookups are clean,
// but the call is not resolved.
func TestCheckActivityRequestIDs_MCPWrapperLookupRowCarriesTransportID_Fails(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	leaked := call
	leaked.TransportRequestID = "rid-other"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("request_id") == "hdr-mcp":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{}})
		case q.Get("request_id") == "core-id-1" && q.Get("include_call_tool") == "true":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{leaked, wrapper}, Total: 2})
		default:
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil || res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "does not return the call's tool_call row 1 as listed") {
		t.Fatalf("res=%+v err=%v want the wrapper-inclusive answer's row refused", res, err)
	}
}

// A REST call resolves earlier in the pass; the MCP call's repeated header
// probe then returns another tool_call carrying the REST call's attempt id.
// The probe failure is returned, and the report no longer counts the REST
// call as resolved.
func TestCheckActivityRequestIDs_MCPProbeRowSharesResolvedCallsAttemptID_Reported(t *testing.T) {
	rest := activityRecord{ID: "r", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-R", Arguments: map[string]any{"text": "nonce-R"}}
	mcp := activityRecord{ID: "m", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	stray := activityRecord{ID: "x", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "hdr-mcp", Arguments: map[string]any{"text": "nonce-R"}}
	var mu sync.Mutex
	probes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var out []activityRecord
		switch q.Get("request_id") {
		case "":
			out = []activityRecord{mcp, rest}
		case "hdr-mcp":
			mu.Lock()
			probes++
			n := probes
			mu.Unlock()
			if n > 1 {
				out = []activityRecord{stray}
			}
		case "rest-rid-R", "core-id-R":
			out = []activityRecord{rest}
		case "core-id-M":
			out = []activityRecord{mcp}
			if q.Get("include_call_tool") == "true" {
				out = append(out, wrapper)
			}
		}
		writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{
		{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-R"},
		{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"},
	}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
	if err == nil || !strings.Contains(err.Error(), "MCP probe header hdr-mcp") {
		t.Fatalf("err=%v want the MCP probe failure", err)
	}
	if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "nonce nonce-R: tool_call rows r and x (seen across this pass's answers) share request_id core-id-R") {
		t.Fatalf("res=%+v want the REST call reported as sharing its attempt id, not resolved", res)
	}
}

// The repeated MCP header probe fails in two more ways after a REST call
// resolved earlier in the pass: its answer carries the conflicting row but no
// total (incomplete), or it arrives after the deadline. The first still runs
// the shared-attempt accounting; the second reports the last completed pass
// (none here), not the partial one.
func TestCheckActivityRequestIDs_MCPProbeFailureAccounting(t *testing.T) {
	rest := activityRecord{ID: "r", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-R", Arguments: map[string]any{"text": "nonce-R"}}
	mcp := activityRecord{ID: "m", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	stray := activityRecord{ID: "x", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "hdr-mcp", Arguments: map[string]any{"text": "nonce-R"}}
	for _, mode := range []string{"no total", "late"} {
		var mu sync.Mutex
		probes := 0
		late := false
		start := time.Now()
		invariantNow = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			if late {
				return start.Add(time.Hour)
			}
			return start
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			var out []activityRecord
			switch q.Get("request_id") {
			case "":
				out = []activityRecord{mcp, rest}
			case "hdr-mcp":
				mu.Lock()
				probes++
				n := probes
				if n > 1 && mode == "late" {
					late = true
				}
				mu.Unlock()
				if n > 1 {
					if mode == "no total" {
						writeEnvelope(w, map[string]any{"activities": []any{stray}})
						return
					}
					out = []activityRecord{stray}
				}
			case "rest-rid-R", "core-id-R":
				out = []activityRecord{rest}
			case "core-id-M":
				out = []activityRecord{mcp}
				if q.Get("include_call_tool") == "true" {
					out = append(out, wrapper)
				}
			}
			writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{
			{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-R"},
			{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"},
		}
		res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, time.Minute)
		srv.Close()
		invariantNow = time.Now
		if err == nil || !strings.Contains(err.Error(), "MCP probe header hdr-mcp") {
			t.Fatalf("%s: err=%v want the MCP probe failure", mode, err)
		}
		switch mode {
		case "no total":
			if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "nonce nonce-R: tool_call rows r and x (seen across this pass's answers) share request_id core-id-R") {
				t.Fatalf("%s: res=%+v want the REST call reported as sharing its attempt id", mode, res)
			}
		case "late":
			if res == nil || res.Resolved != 0 || len(res.Unresolvable) != 0 || len(res.Missing) != 0 {
				t.Fatalf("%s: res=%+v want no partial pass reported", mode, res)
			}
		}
	}
}

// The first REST probe's duplicate row has a malformed arguments field: its
// correlation fields are still read, so the duplicate fails the invariant
// although polling is clean.
func TestCheckActivityRequestIDs_ProbeDuplicateWithMalformedArguments_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := map[string]any{"id": "dup", "type": "tool_call", "request_id": "core-id-R", "transport_request_id": "rest-rid-1", "arguments": "not an object"}
	var mu sync.Mutex
	probed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			mu.Lock()
			first := !probed
			probed = true
			mu.Unlock()
			if first {
				writeEnvelope(w, map[string]any{"activities": []any{call, dup}, "total": 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "returned tool_call rows call-R and dup") {
		t.Fatalf("err=%v want the duplicate with malformed arguments to fail the invariant", err)
	}
}

// A filtered lookup returns the call's record with its echo argument changed
// and the nonce moved to another argument: that is not the call's row as
// listed, whichever lookup does it.
func TestCheckActivityRequestIDs_NonceOnlyInAnotherArgument_Fails(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-M"}}
	moved := call
	moved.Arguments = map[string]any{"text": "other", "debug": "nonce-M"}
	for _, wrapperLookup := range []bool{true, false} {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			incl := q.Get("include_call_tool") == "true"
			switch {
			case q.Get("request_id") == "hdr-mcp":
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{}})
			case q.Get("request_id") == "core-id-1" && incl:
				row := call
				if wrapperLookup {
					row = moved
				}
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{row, wrapper}, Total: 2})
			case q.Get("request_id") == "core-id-1":
				row := moved
				if wrapperLookup {
					row = call
				}
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{row}, Total: 1})
			default:
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
			}
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"}}
		res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
		srv.Close()
		if err == nil || res == nil || res.Resolved != 0 {
			t.Fatalf("wrapper lookup=%v: res=%+v err=%v want the moved nonce refused", wrapperLookup, res, err)
		}
	}
}

// The first REST probe shows a duplicate attempt id, and the duplicate row
// holds a valid JSON number past float64's range. The row is kept (numbers
// stay exact), so the duplicate fails the invariant although polling is
// clean.
func TestCheckActivityRequestIDs_ProbeDuplicateWithHugeNumber_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := map[string]any{"id": "dup", "type": "tool_call", "request_id": "core-id-R", "transport_request_id": "rest-rid-1",
		"arguments": map[string]any{"text": "nonce-old", "n": json.Number("1e309")}}
	var mu sync.Mutex
	probed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			mu.Lock()
			first := !probed
			probed = true
			mu.Unlock()
			if first {
				writeEnvelope(w, map[string]any{"activities": []any{call, dup}, "total": 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "returned tool_call rows call-R and dup") {
		t.Fatalf("err=%v want the duplicate holding a huge number to fail the invariant", err)
	}
}

// The first REST probe's duplicate row has a numeric transport_request_id:
// its other ids are still read, so the duplicate fails the invariant.
func TestCheckActivityRequestIDs_ProbeDuplicateWithMalformedTransportID_Fails(t *testing.T) {
	call := activityRecord{ID: "call-R", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	dup := map[string]any{"id": "dup", "type": "tool_call", "request_id": "core-id-R", "transport_request_id": 7, "arguments": map[string]any{"text": "nonce-old"}}
	var mu sync.Mutex
	probed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "rest-rid-1" {
			mu.Lock()
			first := !probed
			probed = true
			mu.Unlock()
			if first {
				writeEnvelope(w, map[string]any{"activities": []any{call, dup}, "total": 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	_, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "returned tool_call rows call-R and dup") {
		t.Fatalf("err=%v want the duplicate with a malformed transport id to fail the invariant", err)
	}
}

// A newer tool_call row mentions the nonce only in a diagnostic argument and
// fills page one with other calls; the call's own row is on page two. The scan
// does not stop at the incidental row, and the call resolves.
func TestCheckActivityRequestIDs_IncidentalNonceDoesNotEndTheScan(t *testing.T) {
	rows := []activityRecord{{ID: "inc", Type: "tool_call", RequestID: "core-id-inc", Arguments: map[string]any{"text": "x", "debug": "nonce-M"}}}
	for i := 0; i < 99; i++ {
		rows = append(rows, activityRecord{ID: "f" + strconv.Itoa(i), Type: "tool_call", RequestID: "f-" + strconv.Itoa(i), Arguments: map[string]any{"text": "filler-" + strconv.Itoa(i)}})
	}
	rows = append(rows, activityRecord{ID: "real", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}})
	c := pagedActivityFake(t, rows, func(rec activityRecord, rid string) bool { return matchesEitherID(rec, rid) })
	calls := []issuedCall{{Cell: "stdio", Nonce: "nonce-M", HeaderRequestID: "hdr-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err != nil || res == nil || res.Resolved != 1 {
		t.Fatalf("res=%+v err=%v want the call's own row on page two resolved", res, err)
	}
}

// Only the REST polling lookup by X-Request-Id moves the nonce from the echo
// argument to another one (same record id and both ids): the call stays
// unresolved.
func TestCheckActivityRequestIDs_RESTHeaderLookupMovesNonce_Fails(t *testing.T) {
	call := activityRecord{ID: "1", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	// The stdio cell's echo takes text: the nonce under another argument,
	// message (the oauth cell's echo argument) included, is not the call.
	for name, args := range map[string]map[string]any{
		"debug":   {"text": "other", "debug": "nonce-R"},
		"message": {"message": "nonce-R"},
	} {
		moved := call
		moved.Arguments = args
		var mu sync.Mutex
		probes := 0
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			row := call
			if r.URL.Query().Get("request_id") == "rest-rid-1" {
				mu.Lock()
				probes++
				if probes > 1 {
					row = moved
				}
				mu.Unlock()
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{row}, Total: 1})
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
		res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 0)
		srv.Close()
		if err == nil || res == nil || res.Resolved != 0 || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "REST X-Request-Id rest-rid-1: no activity record") {
			t.Fatalf("%s: res=%+v err=%v want the moved nonce refused by the header lookup", name, res, err)
		}
	}
}

// One pass completes (the REST call resolves, the MCP wrapper is missing);
// the next pass's repeated MCP probe fails after the deadline. The report
// keeps the completed pass's counts, with or without a total on the probe.
func TestCheckActivityRequestIDs_LateProbeKeepsCompletedPass(t *testing.T) {
	rest := activityRecord{ID: "r", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-R", Arguments: map[string]any{"text": "nonce-R"}}
	mcp := activityRecord{ID: "m", Type: "tool_call", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	wrapper := activityRecord{ID: "w", Type: "internal_tool_call", ToolName: "call_tool_read", RequestID: "core-id-M", Arguments: map[string]any{"text": "nonce-M"}}
	stray := activityRecord{ID: "x", Type: "tool_call", RequestID: "core-id-X", TransportRequestID: "hdr-mcp", Arguments: map[string]any{"text": "nonce-X"}}
	for _, mode := range []string{"rows", "no total", "http 503"} {
		var mu sync.Mutex
		probes, wrapperReads := 0, 0
		late := false
		start := time.Now()
		invariantNow = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			if late {
				return start.Add(time.Hour)
			}
			return start
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			var out []activityRecord
			switch q.Get("request_id") {
			case "":
				out = []activityRecord{mcp, rest}
			case "hdr-mcp":
				mu.Lock()
				probes++
				n := probes
				if n > 1 {
					late = true
				}
				mu.Unlock()
				if n > 1 {
					switch mode {
					case "no total":
						writeEnvelope(w, map[string]any{"activities": []any{stray}})
						return
					case "http 503":
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					out = []activityRecord{stray}
				}
			case "rest-rid-R", "core-id-R":
				out = []activityRecord{rest}
			case "core-id-M":
				out = []activityRecord{mcp}
				if q.Get("include_call_tool") == "true" {
					mu.Lock()
					wrapperReads++
					n := wrapperReads
					mu.Unlock()
					if n > 1 {
						out = append(out, wrapper)
					}
				}
			}
			writeEnvelope(w, activityListResponse{Activities: out, Total: len(out)})
		})
		srv := httptest.NewServer(mux)
		calls := []issuedCall{
			{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-R"},
			{Cell: "stdio", Via: "mcp", Nonce: "nonce-M", HeaderRequestID: "hdr-mcp"},
		}
		res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, time.Minute)
		srv.Close()
		invariantNow = time.Now
		if err == nil || (mode != "http 503" && !strings.Contains(err.Error(), "MCP probe header hdr-mcp")) {
			t.Fatalf("%s: err=%v want the MCP probe failure", mode, err)
		}
		if res == nil || res.Resolved != 1 || len(res.Missing) != 1 || res.Missing[0] != "nonce-M (call_tool_* row)" || len(res.Unresolvable) != 0 {
			t.Fatalf("%s: res=%+v err=%v want the completed pass's counts", mode, res, err)
		}
	}
}

// A malformed older retry of the REST call (numeric source, valid echo
// nonce) comes back only from the first polling header lookup; the ordinary
// list holds an unrelated row with the retry's attempt id. The retry's
// arguments are still read, so the two answers' shared attempt id fails the
// check although later passes are clean.
func TestCheckActivityRequestIDs_MalformedRetrySharesAttemptIDAcrossAnswers_Fails(t *testing.T) {
	call := activityRecord{ID: "r1", Type: "tool_call", RequestID: "core-id-R", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	unrelated := activityRecord{ID: "u", Type: "tool_call", RequestID: "core-id-old", Arguments: map[string]any{"text": "zzz"}}
	retry := map[string]any{"id": "r0", "type": "tool_call", "source": 5, "request_id": "core-id-old", "transport_request_id": "rest-rid-1", "arguments": map[string]any{"text": "nonce-R"}}
	var mu sync.Mutex
	headerReads := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("request_id") {
		case "":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{call, unrelated}, Total: 2})
			return
		case "rest-rid-1":
			mu.Lock()
			headerReads++
			n := headerReads
			mu.Unlock()
			if n == 2 {
				writeEnvelope(w, map[string]any{"activities": []any{call, retry}, "total": 2})
				return
			}
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 10*time.Second)
	if err == nil || res == nil || !strings.Contains(strings.Join(res.Unresolvable, "\n"), "tool_call rows r0 and u (seen across this pass's answers) share request_id core-id-old") {
		t.Fatalf("res=%+v err=%v want the malformed retry's shared attempt id to fail the check", res, err)
	}
}

// Two unrelated listed rows share an attempt id, and one mentions the call's
// nonce only in a diagnostic argument. They are not the call's rows: the call,
// whose own row and lookups are correct, resolves.
func TestCheckActivityRequestIDs_UnrelatedDuplicateMentioningNonce_Passes(t *testing.T) {
	rows := []activityRecord{
		{ID: "1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-A"}},
		{ID: "x1", Type: "tool_call", RequestID: "core-id-x", Arguments: map[string]any{"text": "y", "debug": "nonce-A"}},
		{ID: "x2", Type: "tool_call", RequestID: "core-id-x", Arguments: map[string]any{"text": "z"}},
	}
	c := pagedActivityFake(t, rows, func(rec activityRecord, rid string) bool { return matchesEitherID(rec, rid) })
	calls := []issuedCall{{Cell: "stdio", Nonce: "nonce-A", HeaderRequestID: "hdr-1"}}
	res, err := checkActivityRequestIDs(context.Background(), c, calls, 0)
	if err != nil || res == nil || res.Resolved != 1 {
		t.Fatalf("res=%+v err=%v want the call resolved despite an unrelated duplicate mentioning its nonce", res, err)
	}
}

// A lone null element is rejected by the payload check itself, not only by
// the pager finding no progress.
func TestCheckActivityRequestIDs_NullElementDiagnostic(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, map[string]any{"activities": []any{nil}, "total": 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	q := url.Values{}
	q.Set("request_id", "hdr-mcp")
	recs, total, err := newClient(srv.URL, "test-key").activitiesStrict(context.Background(), q)
	if err == nil || !strings.Contains(err.Error(), "activities holds a null element") || len(recs) != 0 || total != 1 {
		t.Fatalf("recs=%+v total=%d err=%v want the null-element diagnostic and no rows", recs, total, err)
	}
}

// Polling's header lookup returns three rows of one REST call: the newest
// (listed) one and two older retries sharing an attempt id of their own. The
// shared id fails the check although the newest row resolves.
func TestCheckActivityRequestIDs_RESTHeaderOlderRetriesShareAttemptID_Fails(t *testing.T) {
	newest := activityRecord{ID: "r3", Type: "tool_call", RequestID: "core-id-3", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	older1 := activityRecord{ID: "r2", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	older2 := activityRecord{ID: "r1", Type: "tool_call", RequestID: "core-id-old", TransportRequestID: "rest-rid-1", Arguments: map[string]any{"text": "nonce-R"}}
	var mu sync.Mutex
	probed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("request_id") {
		case "rest-rid-1":
			mu.Lock()
			first := !probed
			probed = true
			mu.Unlock()
			if first {
				writeEnvelope(w, activityListResponse{Activities: []activityRecord{}}) // the probe ran before the rows were stored
				return
			}
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{newest, older1, older2}, Total: 3})
		case "core-id-3":
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{newest}, Total: 1})
		default:
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{newest}, Total: 1})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	calls := []issuedCall{{Cell: "stdio", Via: "rest", Nonce: "nonce-R", HeaderRequestID: "rest-rid-1"}}
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), calls, 5*time.Second)
	if err == nil || res == nil || len(res.Unresolvable) != 1 || !strings.Contains(res.Unresolvable[0], "tool_call rows r2 and r1 share request_id core-id-old") {
		t.Fatalf("res=%+v err=%v want the older retries' shared id to fail the check", res, err)
	}
}

// Only the attempt-id lookup drops the nonce, keeping the record id, type and
// both ids: the call is not resolved.
func TestCheckActivityRequestIDs_AttemptLookupDropsNonce_Fails(t *testing.T) {
	call := activityRecord{ID: "call-1", Type: "tool_call", RequestID: "core-id-1", Arguments: map[string]any{"text": "nonce-1"}}
	stripped := call
	stripped.Arguments = map[string]any{"text": "something else"}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("request_id") == "core-id-1" {
			writeEnvelope(w, activityListResponse{Activities: []activityRecord{stripped}, Total: 1})
			return
		}
		writeEnvelope(w, activityListResponse{Activities: []activityRecord{call}, Total: 1})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	res, err := checkActivityRequestIDs(context.Background(), newClient(srv.URL, "test-key"), []issuedCall{{Cell: "stdio", Via: "mcp", Nonce: "nonce-1"}}, 0)
	if err == nil || res == nil || res.Resolved != 0 {
		t.Fatalf("res=%+v err=%v want the nonce-less answer unresolved", res, err)
	}
}
