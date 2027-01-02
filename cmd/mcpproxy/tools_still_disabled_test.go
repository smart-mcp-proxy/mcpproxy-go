package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// An approval does not enable a tool that was blocked or disabled: the
// commands say so and name the command that does.
func TestApproveSaysToolIsStillDisabled(t *testing.T) {
	const note = "Note: tool 'read_a' on server 'srv' is still disabled; approving does not enable it. Enable it with: mcpproxy tools enable srv:read_a\n"
	quarantined := false
	statuses := map[string]string{}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		tools := []map[string]any{
			{"name": "read_a", "tier": "read", "approval_status": statuses["read_a"], "disabled": true},
			{"name": "read_b", "tier": "read", "approval_status": statuses["read_b"], "disabled": false},
			{"name": "denied", "tier": "read", "approval_status": statuses["denied"], "disabled": true, "config_denied": true},
		}
		var data any
		switch r.URL.Path {
		case "/api/v1/status":
			data = map[string]any{"running": true}
		case "/api/v1/servers/srv/tools":
			data = map[string]any{"tools": tools}
		case "/api/v1/servers/srv/review":
			data = map[string]any{"server": map[string]any{"name": "srv", "quarantined": quarantined}, "tools": tools}
		case "/api/v1/servers/srv/tools/approve":
			var req struct {
				Tools []string `json:"tools"`
				All   bool     `json:"approve_all"`
			}
			_ = json.Unmarshal(body, &req)
			n := 0
			for name, status := range statuses {
				if slices.Contains(req.Tools, name) || (req.All && status != "approved") {
					statuses[name] = "approved"
					n++
				}
			}
			data = map[string]any{"approved": n, "message": "Approved"}
		case "/api/v1/servers/srv/security/approve":
			data = map[string]any{"status": "approved", "server_name": "srv"}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}))
	defer daemon.Close()
	withReviewDaemon(t, daemon.URL)
	t.Cleanup(func() { toolsApprovalServer, toolsApprovalAll = "", false })

	for _, tc := range []struct {
		name        string
		review      bool
		quarantined bool
		pending     bool // read_a and read_b wait for review
		args        []string
		noted       bool
	}{
		{name: "tools approve a blocked tool", args: []string{"srv:read_a"}, noted: true},
		{name: "tools approve an enabled tool", args: []string{"srv:read_b"}},
		{name: "tools approve a tool the config denies", args: []string{"srv:denied"}},
		{name: "tools approve --all, disabled tool was pending", pending: true, args: []string{"--server", "srv", "--all"}, noted: true},
		{name: "tools approve --all, blocked tool was not held", args: []string{"--server", "srv", "--all"}},
		{name: "review approve a blocked tool", review: true, args: []string{"srv", "--tools", "read_a", "--yes"}, noted: true},
		{name: "review approve an enabled tool", review: true, args: []string{"srv", "--tools", "read_b", "--yes"}},
		{name: "review approve everything held", review: true, pending: true, args: []string{"srv", "--yes"}, noted: true},
		{name: "review approve, tool excluded", review: true, quarantined: true, args: []string{"srv", "--tools", "read_a,read_b", "--except", "read_a", "--yes"}},
		{name: "review approve a quarantined server", review: true, quarantined: true, args: []string{"srv", "--tools", "read_a", "--yes"}, noted: true},
	} {
		for _, format := range []string{"table", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				quarantined = tc.quarantined
				toolsApprovalServer, toolsApprovalAll = "", false
				statuses = map[string]string{"read_a": "approved", "read_b": "approved", "denied": "approved"}
				if tc.pending {
					statuses["read_a"], statuses["read_b"] = "pending", "pending"
				}
				factory := newToolsApproveCmd
				args := tc.args
				if tc.review {
					factory, args = GetReviewCommand, append([]string{"approve"}, args...)
				}
				stdout, stderr, err := runCLI(t, factory, format, args...)
				require.NoError(t, err)
				if tc.noted {
					require.Contains(t, stderr, note)
				} else {
					require.NotContains(t, stderr, "still disabled")
				}
				require.NotContains(t, stdout, "still disabled")
				if format == "json" {
					require.True(t, json.Valid([]byte(stdout)), stdout)
				}
			})
		}
	}
}

// The confirmation must not promise that a disabled tool becomes callable.
func TestReviewReachableLeavesOutDisabledTools(t *testing.T) {
	got := reviewEnabledTools([]reviewToolState{{Name: "a", Disabled: true}, {Name: "b"}, {Name: "c", ConfigDenied: true}})
	require.Equal(t, []string{"b"}, reviewToolNames(got))
}

func TestToolsStillDisabledNoteIsSafeToPrintAndCopy(t *testing.T) {
	_, stderr := captureStd(func() { noteToolsStillDisabled("my srv", []string{"a\x1b[2Jb"}) })
	require.NotContains(t, stderr, "\x1b")
	require.Contains(t, stderr, "mcpproxy tools enable 'my srv:a")

	_, stderr = captureStd(func() { noteToolsStillDisabled("-srv", []string{"a"}) })
	require.Contains(t, stderr, "mcpproxy tools enable -- -srv:a\n")
}

// The note's reads must not cost the approval, and a saved review may be older
// than the tool's switch.
func TestApproveDoesNotDependOnStillDisabledLookup(t *testing.T) {
	old := stillDisabledLookupTimeout
	stillDisabledLookupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { stillDisabledLookupTimeout = old; toolsApprovalServer, toolsApprovalAll = "", false })
	stall, approvals := true, 0
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/servers/srv/tools":
			if stall {
				<-r.Context().Done()
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"tools":[{"name":"read_a","approval_status":"approved","disabled":false}]}}`))
		case "/api/v1/servers/srv/tools/approve":
			approvals++
			_, _ = w.Write([]byte(`{"success":true,"data":{"approved":1,"message":"Approved"}}`))
		default:
			_, _ = w.Write([]byte(`{"success":true,"data":{"running":true}}`))
		}
	}))
	defer daemon.Close()
	withReviewDaemon(t, daemon.URL)

	_, _, err := runCLI(t, newToolsApproveCmd, "table", "--server", "srv", "--all")
	require.NoError(t, err)
	require.Equal(t, 1, approvals)

	stall = false
	saved := filepath.Join(t.TempDir(), "review.json")
	require.NoError(t, os.WriteFile(saved, []byte(`{"server":{"name":"srv","quarantined":false},"tools":[{"name":"read_a","tier":"read","approval_status":"pending","disabled":true,"current_hash":"h"}]}`), 0o600))
	var prompted bool
	stdout, stderr, err := runCLI(t, func() *cobra.Command {
		return newReviewCommand(func(string) (bool, error) { prompted = true; return true, nil })
	}, "table", "approve", "srv", "--from-review", saved)
	require.NoError(t, err)
	require.True(t, prompted)
	require.Contains(t, stdout, "makes up to 1 tool(s)")
	require.Contains(t, stdout, "read_a (read, pending) [disabled when the review was saved: callable only if enabled since]")
	require.NotContains(t, stderr, "still disabled")
}

func TestServerToolRowsShowState(t *testing.T) {
	headers, rows := serverToolRows([]map[string]interface{}{
		{"name": "a", "approval_status": "approved", "disabled": true},
		{"name": "b", "approval_status": "approved"},
		{"name": "c", "approval_status": "approved", "disabled": true, "config_denied": true},
	})
	require.Equal(t, []string{"NAME", "STATE", "APPROVAL", "HELD", "DESCRIPTION"}, headers)
	require.Equal(t, []string{"disabled", "enabled", "config-denied"}, []string{rows[0][1], rows[1][1], rows[2][1]})
}
