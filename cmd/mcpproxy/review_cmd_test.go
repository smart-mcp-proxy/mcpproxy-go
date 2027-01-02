package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestReviewCommandGoldens exercises the CLI's complete review workflow against
// the daemon HTTP seam.  The fixture deliberately records requests: table text
// alone cannot prove --except is translated to security/approve's block field
// or that trusted-tool review uses tools/approve instead.
func TestReviewCommandGoldens(t *testing.T) {
	var requests []reviewRequest
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/status" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"running":true}}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, reviewRequest{method: r.Method, path: r.URL.Path, body: string(body)})
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/review":
			_, _ = w.Write([]byte(`{"success":true,"data":{"count":1,"servers":[{"server":"filesystem","kind":"server_review","quarantined":true,"tier_counts":{"read":0,"write":0,"destructive":1,"unannotated":0,"unknown":0},"scan":{"verdict":"clean","risk_score":0,"coverage":"current","tools_scanned":1}}]}}`))
		case "/api/v1/servers/filesystem/review":
			_, _ = w.Write([]byte(`{"success":true,"data":{"server":{"name":"filesystem","quarantined":true},"tools":[{"name":"delete_0","tier":"destructive","approval_status":"pending","scan_verdict":"clean","description":"Delete a file\nThis cannot be undone","input_schema":{"type":"object"}}]}}`))
		case "/api/v1/servers/trusted/review":
			_, _ = w.Write([]byte(`{"success":true,"data":{"server":{"name":"trusted","quarantined":false},"tools":[]}}`))
		case "/api/v1/servers/filesystem/security/approve":
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"approved","server_name":"filesystem"}}`))
		case "/api/v1/servers/trusted/tools/approve":
			_, _ = w.Write([]byte(`{"success":true,"data":{"message":"Approved 1 tool for server trusted"}}`))
		case "/api/v1/servers/filesystem/security/reject":
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"rejected","server_name":"filesystem"}}`))
		case "/api/v1/servers/trusted/tools/block":
			_, _ = w.Write([]byte(`{"success":true,"data":{"message":"Blocked 1 tool for server trusted"}}`))
		default:
			t.Errorf("unexpected review request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer daemon.Close()

	withReviewDaemon(t, daemon.URL)
	setOutputGlobals(t, "table", false)

	for _, tc := range []struct {
		name   string
		args   []string
		golden string
	}{
		{"list", []string{"list"}, "review-list.golden"},
		{"show-full", []string{"show", "filesystem", "--full"}, "review-show-full.golden"},
		{"approve-except-force", []string{"approve", "filesystem", "--except", "delete_0", "--force", "--yes"}, "review-approve.golden"},
		{"approve-tools", []string{"approve", "trusted", "--tools", "write_0", "--yes"}, "review-approve-tools.golden"},
		{"reject-server", []string{"reject", "filesystem", "--yes"}, "review-reject.golden"},
		{"reject-tools", []string{"reject", "trusted", "--tools", "write_0", "--yes"}, "review-reject-tools.golden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := captureReviewOutput(t, func() error {
				cmd := GetReviewCommand()
				cmd.SetArgs(tc.args)
				return cmd.Execute()
			})
			assertReviewGolden(t, tc.golden, out+"\n")
		})
	}

	require.Len(t, requests, 8, "approve commands read review before writing")
	assertReviewRequest(t, requests, "POST", "/api/v1/servers/filesystem/security/approve", map[string]any{"force": true, "block": []any{"delete_0"}})
	// The trusted review is empty: the approval binds to the empty snapshot
	// (Spec 117 PR-2); the filesystem review predates fingerprints, so it
	// stays unbound.
	assertReviewRequest(t, requests, "POST", "/api/v1/servers/trusted/tools/approve", map[string]any{"tools": []any{"write_0"}, "expected_hashes": map[string]any{}})
	assertReviewRequest(t, requests, "POST", "/api/v1/servers/trusted/tools/block", map[string]any{"tools": []any{"write_0"}})
}

func TestReviewCommandPromptsAndHonorsDecline(t *testing.T) {
	for _, action := range []string{"approve", "reject"} {
		t.Run(action, func(t *testing.T) {
			// approve reads the review before it prompts (the prompt names the
			// exact tool count), so it needs a daemon; reject does not.
			recorder := &reviewRecorder{}
			newMemoryReviewDaemon(t, recorder)
			setOutputGlobals(t, "table", false)
			var prompt string
			cmd := newReviewCommand(func(message string) (bool, error) {
				prompt = message
				return false, nil
			})
			cmd.SetArgs([]string{action, "memory"})
			require.NoError(t, cmd.Execute())
			require.Contains(t, prompt, "memory")
			require.Contains(t, strings.ToLower(prompt), action)
			require.Empty(t, recorder.writes(), "declining sends no write")
		})
	}
}

type reviewRequest struct{ method, path, body string }

func withReviewDaemon(t *testing.T, endpoint string) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "mcp_config.json")
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.APIKey = "review-test-key"
	require.NoError(t, config.SaveConfig(cfg, configPath))
	previous := configFile
	configFile = configPath
	t.Cleanup(func() { configFile = previous })
	t.Setenv("MCPPROXY_TRAY_ENDPOINT", endpoint)
	t.Setenv("MCPPROXY_API_KEY", "review-test-key")
}

func assertReviewGolden(t *testing.T, name, got string) {
	t.Helper()
	want, err := os.ReadFile(filepath.Join("testdata", "cli109", name))
	if err != nil {
		t.Fatalf("read golden %s: %v\nactual:\n%s", name, err, got)
	}
	// The Go CLI emits LF on every platform, while Git may check out the
	// golden files with CRLF on Windows. Compare the rendered text independent
	// of checkout line-ending settings.
	normalizeNewlines := func(value string) string {
		return strings.ReplaceAll(value, "\r\n", "\n")
	}
	require.Equal(t, normalizeNewlines(string(want)), normalizeNewlines(got))
}

func assertReviewRequest(t *testing.T, requests []reviewRequest, method, path string, want map[string]any) {
	t.Helper()
	for _, request := range requests {
		if request.method != method || request.path != path {
			continue
		}
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(request.body), &got))
		require.Equal(t, want, got)
		return
	}
	t.Fatalf("missing request %s %s in %#v", method, path, requests)
}

func TestFormatReviewResponseTableHonorsFull(t *testing.T) {
	raw := []byte(`{"data":{"server":{"name":"github"},"tools":[{"name":"create_issue","tier":"write","approval_status":"pending","scan_verdict":"warnings","description":"Create an issue\nwith labels","input_schema":{"type":"object"},"output_schema":{"type":"string"},"diff":"@@ -1 +1 @@\n-old\n+new"}]}}`)

	compact := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, false) })
	require.Contains(t, compact, "TOOL")
	require.Contains(t, compact, "create_issue")
	require.Contains(t, compact, "Create an issue")
	require.NotContains(t, compact, "with labels")
	require.NotContains(t, compact, "from the server, not verified")

	full := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, true) })
	require.Contains(t, full, "with labels")
	require.Contains(t, full, "from the server, not verified")
	require.Contains(t, full, "Input schema")
	require.Contains(t, full, "Output schema")
	require.Contains(t, full, "@@ -1 +1 @@")
}

func TestFormatReviewResponseTableWritesActionResult(t *testing.T) {
	for _, test := range []struct {
		raw  []byte
		want string
	}{
		{[]byte(`{"data":{"status":"approved","server_name":"github"}}`), "Approved server github"},
		{[]byte(`{"data":{"message":"Blocked 2 tools for server github"}}`), "Blocked 2 tools for server github"},
	} {
		output := captureReviewOutput(t, func() error { return formatReviewResponse("table", test.raw, false) })
		require.NotContains(t, output, "Server: <nil>")
		require.NotContains(t, output, "No results found")
		require.Contains(t, output, test.want)
	}
}

// UX-02: the approval outcome counts are printed, and anything still held is
// warned about on stderr (JSON stdout stays clean).
func TestReviewApproveReportsAppliedCountsAndWarnsOnHolds(t *testing.T) {
	raw := []byte(`{"data":{"status":"approved","server_name":"lr","approved_count":165,"blocked_count":15,"still_pending":0,"still_changed":0}}`)
	output := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, false) })
	require.Contains(t, output, "Approved server lr: 165 tools approved, 15 blocked, 0 still pending, 0 changed")

	var clean strings.Builder
	warnApprovalHolds(&clean, "lr", raw)
	require.Empty(t, clean.String(), "a complete approval prints no warning")

	held := []byte(`{"data":{"status":"approved","server_name":"lr","approved_count":163,"blocked_count":15,"still_pending":2,"still_changed":1,"held_tools":["read_086","read_087","rug"]}}`)
	var warn strings.Builder
	warnApprovalHolds(&warn, "lr", held)
	require.Contains(t, warn.String(), "Warning: 3 tool(s) on server 'lr' still need review (2 pending, 1 changed): read_086, read_087, rug")

	var legacy strings.Builder
	warnApprovalHolds(&legacy, "lr", []byte(`{"data":{"status":"approved","server_name":"lr"}}`))
	require.Empty(t, legacy.String(), "an older core without counts prints nothing")

	// security approve's table line reuses the same suffix (nil data = older core).
	require.Equal(t, ": 165 tools approved, 15 blocked, 0 still pending, 0 changed",
		approvalCountsSuffix(map[string]interface{}{"approved_count": float64(165), "blocked_count": float64(15), "still_pending": float64(0), "still_changed": float64(0)}))
	require.Empty(t, approvalCountsSuffix(nil))

	// tools/approve responses carry a message; the counts are appended to it.
	msg := []byte(`{"data":{"approved":2,"message":"Approved 2 of 2 requested tools for server lr","approved_count":165,"blocked_count":15,"still_pending":0,"still_changed":0}}`)
	output = captureReviewOutput(t, func() error { return formatReviewResponse("table", msg, false) })
	require.Contains(t, output, "Approved 2 of 2 requested tools for server lr (server now: 165 tools approved, 15 blocked, 0 still pending, 0 changed)")

	// An unreadable outcome is warned about, never shown as a clean approval.
	var unknown strings.Builder
	warnApprovalHolds(&unknown, "lr", []byte(`{"data":{"status":"approved","server_name":"lr","outcome_unavailable":true}}`))
	require.Contains(t, unknown.String(), "could not be read back")
}

func TestReviewShowTable_SeparatesReadinessFromApproval(t *testing.T) {
	for _, tc := range []struct{ readiness string }{{"connecting"}, {"connected"}, {"disabled"}} {
		output := captureReviewOutput(t, func() error {
			return formatReviewResponse("table", []byte(`{"data":{"server":{"name":"fixture","readiness":"`+tc.readiness+`"},"tools":[]}}`), false)
		})
		require.Contains(t, output, "Readiness: "+tc.readiness+" (approval is separate from connection and discovery)")
	}
}

func TestFormatReviewResponseTableQueueColumns(t *testing.T) {
	raw := []byte(`{"data":{"servers":[{"server":"github","kind":"server_review","quarantined":true,"pending":2,"changed":1,"tier_counts":{"write":2},"scan":{"verdict":"warnings"}}]}}`)

	output := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, false) })
	for _, want := range []string{"SERVER", "QUARANTINED", "PENDING", "CHANGED", "TIERS", "SCAN", "github"} {
		require.Contains(t, output, want)
	}
}

// Spec 125 T031: held skills show in their own column; a skill-only row
// (kind skill_review) says how many are pending and changed.
func TestFormatReviewResponseTableQueueShowsHeldSkills(t *testing.T) {
	raw := []byte(`{"data":{"servers":[` +
		`{"server":"both","kind":"tool_review","enabled":true,"pending":1,"skills_changed":1},` +
		`{"server":"hf","kind":"skill_review","enabled":true,"skills_pending":3,"skills_changed":2},` +
		`{"server":"plain","kind":"tool_review","enabled":true,"changed":1}]}}`)
	output := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, false) })
	require.Contains(t, output, "SKILLS")
	for _, line := range strings.Split(output, "\n") {
		switch {
		case strings.HasPrefix(line, "hf"):
			require.Contains(t, line, "skill_review")
			require.Contains(t, line, "3 pending, 2 changed")
		case strings.HasPrefix(line, "both"):
			require.Contains(t, line, "0 pending, 1 changed")
		case strings.HasPrefix(line, "plain"):
			require.NotContains(t, line, "pending,")
		}
	}
}

func TestFormatReviewResponseTableQueueShowsEnabledState(t *testing.T) {
	raw := []byte(`{"data":{"servers":[{"server":"live","kind":"server_review","quarantined":true,"enabled":true},{"server":"parked","kind":"server_review","quarantined":true,"enabled":false},{"server":"legacy","kind":"server_review","quarantined":true}]}}`)
	output := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, false) })
	require.Contains(t, output, "ENABLED")
	for _, line := range strings.Split(output, "\n") {
		switch {
		case strings.HasPrefix(line, "parked"):
			require.Contains(t, line, "false")
		case strings.HasPrefix(line, "live"), strings.HasPrefix(line, "legacy"):
			require.Contains(t, line, "true", line)
		}
	}
}

func TestReviewAliasHelpPointsToReviewWorkflow(t *testing.T) {
	for _, command := range []*cobra.Command{
		newToolsApproveCmd(),
		newToolsRejectCmd(),
		newSecurityApproveCmd(),
		newSecurityRejectCmd(),
		upstreamApproveCmd,
	} {
		require.Contains(t, command.Long, "mcpproxy review", command.Use)
	}
}

// The CLI's JSON mode is a deliberately thin wrapper over the review route.
// Keep that boundary in the regression: a future formatter must not re-read a
// configured server or otherwise turn a redacted response back into a secret.
func TestReviewShowJSONNeverRevealsComposerRedaction(t *testing.T) {
	const apiKey = "review-cli-key"
	const secret = "secret123"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, apiKey, r.Header.Get("X-API-Key"))
		switch r.URL.Path {
		case "/api/v1/status":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/servers/alpha/review":
			_, _ = w.Write([]byte(`{"success":true,"data":{"server":{"name":"alpha","command":"server --token ••••23 (9 chars)","url":"https://example.test/mcp?api_key=%E2%80%A2%E2%80%A2%E2%80%A2%E2%80%A223%20%289%20chars%29"},"tools":[]}}`))
		default:
			t.Fatalf("unexpected CLI request: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	configPath := filepath.Join(t.TempDir(), "mcp_config.json")
	require.NoError(t, os.WriteFile(configPath, []byte(`{"listen":"127.0.0.1:0","api_key":"`+apiKey+`"}`), 0o600))
	previousConfigFile := configFile
	configFile = configPath
	t.Cleanup(func() { configFile = previousConfigFile })
	t.Setenv("MCPPROXY_TRAY_ENDPOINT", server.URL)
	t.Setenv("MCPPROXY_OUTPUT", "json")

	output := captureReviewOutput(t, func() error { return runReviewRead("/api/v1/servers/alpha/review") })
	require.NotContains(t, output, secret)
	require.Contains(t, output, "••••23")
}

func TestFormatReviewShowPrintsScanCoverage(t *testing.T) {
	show := func(scan string) string {
		payload := `{"data":{"server":{"name":"notes"` + scan + `},"tools":[]}}`
		return captureReviewOutput(t, func() error { return formatReviewResponse("table", []byte(payload), false) })
	}

	stale := show(`,"scan":{"verdict":"clean","risk_score":0,"coverage":"stale","tools_scanned":5,"unscanned_tools":["notes"]}`)
	require.Contains(t, stale, "Scan: out of date (1 tool changed or added after the last scan: notes); run: mcpproxy security rescan notes")
	require.NotContains(t, stale, "risk 0/100")

	staleMany := show(`,"scan":{"verdict":"warnings","coverage":"stale","tools_scanned":5,"unscanned_tools":["a","b"]}`)
	require.Contains(t, staleMany, "Scan: out of date (2 tools changed or added after the last scan: a, b); run: mcpproxy security rescan notes")

	current := show(`,"scan":{"verdict":"clean","risk_score":0,"coverage":"current","tools_scanned":5}`)
	require.Contains(t, current, "Scan: clean · risk 0/100 · covers all 5 tools")
	require.Less(t, strings.Index(current, "Server: notes"), strings.Index(current, "Scan: clean"))

	notCaptured := show(`,"scan":{"verdict":"not_scanned","coverage":"not_captured"}`)
	require.Contains(t, notCaptured, "Scan: not checked against tool definitions: they have not been captured yet")
	require.Contains(t, notCaptured, "mcpproxy review fetch notes")
	require.Contains(t, notCaptured, "Fetch tool definitions")
	require.NotContains(t, notCaptured, "clean")

	require.Contains(t, show(`,"scan":{"verdict":"clean","coverage":"tools_not_scanned"}`),
		"Scan: the last scan did not analyse tool definitions (0 exported); run: mcpproxy security rescan notes")
	require.Contains(t, show(`,"scan":{"verdict":"not_scanned","coverage":"none"}`),
		"Scan: not scanned yet; run: mcpproxy security rescan notes")
	require.Contains(t, show(`,"scan":{"verdict":"not_scanned","coverage":"scanning"}`), "Scan: in progress")

	// No scan object: no line. A scan without coverage (older core): "none", as on Web and macOS.
	require.NotContains(t, show(``), "Scan:")
	require.Contains(t, show(`,"scan":{"verdict":"clean"}`), "Scan: none")
}

func captureReviewOutput(t *testing.T, fn func() error) string {
	t.Helper()
	previous := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	t.Cleanup(func() { os.Stdout = previous })
	require.NoError(t, fn())
	require.NoError(t, writer.Close())
	output, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	return strings.TrimSpace(string(output))
}

// fetchDaemon fakes the daemon routes `review fetch` touches. captureAfter is
// what the review reports once discover-tools ran.
type fetchDaemon struct {
	enabled           bool
	known             bool
	discoverCode      int
	toolsAfter        int
	capturedFlag      bool
	quarantined       bool
	called            bool
	disableOnDiscover bool
	// retained is the count of stored approval records that exist regardless of
	// the capture (operator decisions for tools the upstream no longer lists).
	retained int
	requests []reviewRequest
	// statusDelay delays GET /api/v1/status; delayRequest delays the Nth
	// (1-based) non-status request. Both end early if the client goes away.
	statusDelay  time.Duration
	delayRequest int
	requestDelay time.Duration
	// delayElapsed is set once a delayed request ran its full delay, which is
	// when the daemon answers it.
	delayElapsed atomic.Bool
}

// sleepOrGone waits d and reports whether the whole delay elapsed; false
// means the client went away first.
func sleepOrGone(r *http.Request, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-r.Context().Done():
		return false
	}
}

func (f *fetchDaemon) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/status" {
			if f.statusDelay > 0 && sleepOrGone(r, f.statusDelay) {
				f.delayElapsed.Store(true)
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"running":true}}`))
			return
		}
		f.requests = append(f.requests, reviewRequest{method: r.Method, path: r.URL.Path})
		if f.delayRequest > 0 && len(f.requests) == f.delayRequest && sleepOrGone(r, f.requestDelay) {
			f.delayElapsed.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/servers/srv/review":
			if !f.known {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"success":false,"error":"not found"}`))
				return
			}
			tools := []string{}
			for i := 0; i < f.retained || (f.called && i < f.toolsAfter); i++ {
				tools = append(tools, `{"name":"t`+string(rune('a'+i))+`"}`)
			}
			live, stamp := "", ""
			if f.called && f.capturedFlag {
				live, stamp = strconv.Itoa(f.toolsAfter), `"last_capture_at":"2026-10-10T10:00:00.000000001Z",`
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"server":{"name":"srv","quarantined":` + boolStr(f.quarantined) + `,` + stamp + `"live_tool_count":` + zeroIfEmpty(live) + `,"definitions_captured":` + boolStr(len(tools) > 0) + `},"tools":[` + strings.Join(tools, ",") + `]}}`))
		case r.URL.Path == "/api/v1/servers":
			_, _ = w.Write([]byte(`{"success":true,"data":{"servers":[{"name":"srv","enabled":` + boolStr(f.enabled) + `}]}}`))
		case r.URL.Path == "/api/v1/servers/srv/discover-tools" && r.Method == http.MethodPost:
			f.called = true
			if f.disableOnDiscover {
				f.enabled = false
			}
			if f.discoverCode != http.StatusOK {
				w.WriteHeader(f.discoverCode)
				_, _ = w.Write([]byte(`{"success":false,"error":"Failed to discover tools: client not connected"}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"success":true}}`))
		default:
			t.Errorf("unexpected fetch request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func zeroIfEmpty(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func runFetch(t *testing.T, d *fetchDaemon, format string, args ...string) (string, error) {
	t.Helper()
	daemon := httptest.NewServer(d.handler(t))
	t.Cleanup(daemon.Close)
	withReviewDaemon(t, daemon.URL)
	setOutputGlobals(t, format, false)
	var runErr error
	previous := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	cmd := GetReviewCommand()
	cmd.SetArgs(append([]string{"fetch", "srv"}, args...))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	runErr = cmd.Execute()
	os.Stdout = previous
	require.NoError(t, writer.Close())
	out, _ := io.ReadAll(reader)
	return strings.TrimSpace(string(out)), runErr
}

func assertNoStateChange(t *testing.T, d *fetchDaemon) {
	t.Helper()
	for _, r := range d.requests {
		require.NotContains(t, r.path, "approve")
		require.NotContains(t, r.path, "unquarantine")
		require.NotContains(t, r.path, "enable")
		require.NotContains(t, r.path, "security")
	}
}

func TestReviewFetchCapturesAndKeepsQuarantine(t *testing.T) {
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 200, toolsAfter: 3, capturedFlag: true, quarantined: true}
	out, err := runFetch(t, d, "table")
	require.NoError(t, err)
	require.Contains(t, out, "Captured 3 tool definitions for srv")
	require.Contains(t, out, "remains quarantined")
	require.Contains(t, out, "mcpproxy review show srv")
	assertNoStateChange(t, d)
}

func TestReviewFetchJSON(t *testing.T) {
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 200, toolsAfter: 2, capturedFlag: true, quarantined: true}
	out, err := runFetch(t, d, "json")
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, map[string]any{"server": "srv", "captured": true, "tool_count": float64(2), "quarantined": true}, got)
}

func TestReviewFetchUnknownServer(t *testing.T) {
	d := &fetchDaemon{known: false}
	_, err := runFetch(t, d, "table")
	require.ErrorContains(t, err, "not found")
	require.False(t, d.called)
}

func TestReviewFetchDisabledServerNeverEnables(t *testing.T) {
	d := &fetchDaemon{enabled: false, known: true, quarantined: true}
	_, err := runFetch(t, d, "table")
	require.ErrorContains(t, err, "disabled")
	require.ErrorContains(t, err, "enable it first")
	require.False(t, d.called, "no discover-tools request for a disabled server")
	assertNoStateChange(t, d)
}

func TestReviewFetchUnreachableIsActionable(t *testing.T) {
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 500, quarantined: true}
	_, err := runFetch(t, d, "table")
	require.ErrorContains(t, err, "client not connected")
	require.ErrorContains(t, err, "mcpproxy upstream logs srv")
}

func TestReviewFetchEmptyCaptureFails(t *testing.T) {
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 200, toolsAfter: 0, capturedFlag: false, quarantined: true}
	_, err := runFetch(t, d, "table")
	require.ErrorContains(t, err, "no tool definitions captured")
}

func TestReviewFetchSuccessWithoutCaptureIsNotTrusted(t *testing.T) {
	// discover-tools answers 200 even when it skipped the server.
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 200, toolsAfter: 0, capturedFlag: false, quarantined: true}
	out, err := runFetch(t, d, "json")
	require.Error(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, false, got["captured"])
	require.NotEmpty(t, got["error"])
}

func TestReviewFetchRetainedDecisionsAreNotACapture(t *testing.T) {
	// Operator-decided records survive an empty upstream; they are history, not
	// a fresh capture.
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 200, toolsAfter: 0, capturedFlag: true, retained: 1, quarantined: true}
	out, err := runFetch(t, d, "json")
	require.ErrorContains(t, err, "no tool definitions captured")
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, false, got["captured"])
	require.Equal(t, float64(0), got["tool_count"])
}

func TestReviewFetchToolCountIgnoresRetainedHistory(t *testing.T) {
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 200, toolsAfter: 1, capturedFlag: true, retained: 4, quarantined: true}
	out, err := runFetch(t, d, "json")
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, float64(1), got["tool_count"])
}

func TestReviewFetchWaitIsBounded(t *testing.T) {
	d := &fetchDaemon{enabled: true, known: true}
	_, err := runFetch(t, d, "table", "--wait", "10m")
	require.ErrorContains(t, err, "--wait")
	require.False(t, d.called)
}

func TestReviewFetchDisabledDuringFetchFails(t *testing.T) {
	// Stale records remain (3) but the server was disabled after the precheck.
	d := &fetchDaemon{enabled: true, known: true, discoverCode: 200, toolsAfter: 3, capturedFlag: true, quarantined: true, disableOnDiscover: true}
	out, err := runFetch(t, d, "json")
	require.ErrorContains(t, err, "disabled")
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, false, got["captured"])
}

func TestReviewFetchYAMLRoundTripsServerName(t *testing.T) {
	for _, name := range []string{"true", "null", "line1\nextra: injected", "a: b", "123"} {
		out := captureReviewOutput(t, func() error {
			return formatReviewResult("yaml", reviewFetchResult{Server: name, Captured: true, ToolCount: 2, Quarantined: true})
		})
		var got map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(out), &got), name)
		require.Equal(t, name, got["server"], name)
		require.Len(t, got, 4, "no extra fields for %q", name)
	}
}

// --wait bounds the whole command: the daemon probe and each read share one
// deadline, and every timeout is a nonzero, actionable, structured failure.
func TestReviewFetchWaitBoundsWholeCommand(t *testing.T) {
	base := func() *fetchDaemon {
		return &fetchDaemon{enabled: true, known: true, toolsAfter: 2, capturedFlag: true, discoverCode: 200}
	}
	slow := func(n int) *fetchDaemon {
		d := base()
		d.delayRequest, d.requestDelay = n, 5*time.Second
		return d
	}
	probe := base()
	probe.statusDelay = 1500 * time.Millisecond // inside the probe's own 2s limit, past --wait
	cases := []struct {
		name string
		d    *fetchDaemon
	}{
		{"probe", probe},
		{"first review", slow(1)},
		{"server list", slow(2)},
		{"post", slow(3)},
		{"recheck list", slow(4)},
		{"final review", slow(5)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runFetch(t, tc.d, "json", "--wait", "1s")
			// Back before the daemon answers the delayed request. This is asked
			// of the daemon, not of a stopwatch around runFetch: that also times
			// the harness (temp dirs, config write, server start), which overran
			// a 450ms allowance on a loaded CI runner.
			require.False(t, tc.d.delayElapsed.Load(), "the command returned only after the delayed answer")
			require.Error(t, err)
			require.ErrorContains(t, err, "timed out")
			require.ErrorContains(t, err, "--wait")
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &got), out)
			require.Contains(t, got["error"], "timed out")
			require.Equal(t, false, got["captured"])
		})
	}
}

// Spec 117 PR-1 (FR-026, T108): a blind or empty-review approval records the
// server's tool baseline, so the prompt says that tools the server lists
// later wait for review.
func TestReviewApproveBlindPromptSaysLaterToolsWaitForReview(t *testing.T) {
	recorder := &reviewRecorder{}
	newMemoryReviewDaemon(t, recorder)
	var prompt string
	_, err := runReviewApprove(t, "table", func(message string) (bool, error) {
		prompt = message
		return false, nil
	}, "bare")
	require.NoError(t, err)
	require.Contains(t, prompt, "without seeing tools")
	require.Contains(t, prompt, "wait for review")
	require.Empty(t, recorder.writes(), "declining sends no write")
}

func TestFormatReviewResponseTablePrintsChangedToolDiff(t *testing.T) {
	raw := []byte(`{"data":{"server":{"name":"github","quarantined":false},"tools":[` +
		`{"name":"create_issue","tier":"write","approval_status":"changed","scan_verdict":"clean","description":"new text",` +
		`"diff":{"description":"@@ -1 +1 @@\n-old text\n+new text","input_schema":"@@ -1 +1,2 @@\n-{}\n+{\"a\":1}","output_schema":"","annotations":"@@ -1 +1 @@\n-{\"readOnlyHint\":true}\n+{\"readOnlyHint\":false}"}},` +
		`{"name":"list_issues","tier":"read","approval_status":"approved","scan_verdict":"clean","description":"same"}]}}`)

	out := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, false) })
	require.Contains(t, out, "Changed since approval: create_issue")
	require.Contains(t, out, "-old text")
	require.Contains(t, out, "+new text")
	require.Contains(t, out, "Description")
	require.Contains(t, out, "Input schema")
	require.Contains(t, out, "Safety hints")
	require.NotContains(t, out, "Output schema", "an unchanged section is not printed")
	require.NotContains(t, out, "map[", "the diff object is formatted, never dumped")
	require.Contains(t, out, "auto_approve_tool_changes")
	require.Contains(t, out, "https://docs.mcpproxy.app/features/security-quarantine")
	require.Contains(t, out, "mcpproxy review approve github --tools create_issue")

	noChange := []byte(`{"data":{"server":{"name":"github"},"tools":[{"name":"a","tier":"read","approval_status":"approved","scan_verdict":"clean","description":"x"}]}}`)
	out = captureReviewOutput(t, func() error { return formatReviewResponse("table", noChange, false) })
	require.NotContains(t, out, "Changed since approval")
	require.NotContains(t, out, "auto_approve_tool_changes")
}
