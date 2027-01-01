package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
)

const routingTestKey = "routing-test-key"

// routingDaemon is a daemon on TCP that answers status and routing.
type routingDaemon struct {
	mode    string
	routing string // the raw answer of GET /api/v1/routing; "" fails with 500
	status  int    // of every answer, 0 = by the key
	foreign bool   // no request id: another program on the port
	noDiag  bool   // GET /api/v1/diagnostics fails with 500
}

func autoAnswer(t *testing.T, s *autoroute.Status) string {
	t.Helper()
	data := map[string]any{"routing_mode": "auto", "tool_response_mode": "full", "direct_tool_response_mode": "full"}
	if s != nil {
		data["auto_routing"] = s
	}
	raw, err := json.Marshal(map[string]any{"success": true, "data": data})
	require.NoError(t, err)
	return string(raw)
}

// start serves d and writes a config that points at it; extra goes in the file.
func (d routingDaemon) start(t *testing.T, key, extra string) (configPath string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !d.foreign {
			w.Header().Set(reqcontext.RequestIDHeader, "r1")
		}
		if d.status != 0 {
			w.WriteHeader(d.status)
			return
		}
		if r.Header.Get("X-API-Key") != routingTestKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/status":
			fmt.Fprintf(w, `{"success":true,"data":{"running":true,"routing_mode":%q}}`, d.mode)
		case "/api/v1/routing":
			if d.routing == "" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(d.routing))
		case "/api/v1/diagnostics":
			if d.noDiag {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("broken near " + routingTestKey))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"total_issues":0}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return writeRoutingConfig(t, strings.TrimPrefix(srv.URL, "http://"), key, extra)
}

func writeRoutingConfig(t *testing.T, listen, key, extra string) string {
	t.Helper()
	clearDaemonEnv(t)
	t.Setenv(config.EnvAPIKeyFile, "")
	resetLoaderGlobals(t)
	dir, err := os.MkdirTemp("", "ar") // short: a socket path has a length limit
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "mcp_config.json")
	body := fmt.Sprintf(`{"listen":%q,"data_dir":%q,"api_key":%q,"routing_mode":"auto","mcpServers":[]%s}`, listen, dir, key, extra)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	configFile, doctorConfigPath = path, path
	return path
}

func runStatusCLI(t *testing.T, format string, args ...string) (string, int) {
	t.Helper()
	out, _, err := runCLI(t, GetStatusCommand, format, args...)
	return out, classifyErrorOrZero(err)
}

func runDoctorCLI(t *testing.T, format string) (string, string, int) {
	t.Helper()
	prev := doctorOutput
	doctorOutput = format
	t.Cleanup(func() { doctorOutput = prev })
	var err error
	out, _ := captureStd(func() { err = runDoctor(GetDoctorCommand(), nil) })
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	return out, msg, classifyErrorOrZero(err)
}

func sampleRecord(edit func(*autoroute.Record)) autoroute.Record {
	n := func(v int) *int { return &v }
	r := autoroute.Record{
		Rung: autoroute.DirectDeferred, Reason: autoroute.Fitted, BudgetTokens: 12000, HysteresisPercent: 10,
		Candidates: [3]autoroute.Candidate{
			{Rung: autoroute.DirectFull, Tokens: n(28400), ListedTools: n(96), ListedServers: n(6), DiscoverableTools: n(96), DiscoverableServers: n(6)},
			{Rung: autoroute.DirectDeferred, Tokens: n(9100), Eligible: true, ListedTools: n(96), ListedServers: n(6), DiscoverableTools: n(96), DiscoverableServers: n(6)},
			{Rung: autoroute.RetrieveCompact, Tokens: n(3200), Eligible: true, ListedTools: n(0), ListedServers: n(0), DiscoverableTools: n(96), DiscoverableServers: n(6)},
		},
		Encoding: "cl100k_base", Revision: "4f1c2a90", DecidedAt: time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC),
		Scope: autoroute.Scope{Category: autoroute.ScopeUnscoped},
	}
	if edit != nil {
		edit(&r)
	}
	return r
}

func adminStatus(state string, rec *autoroute.Record, historical bool, others int) *autoroute.Status {
	s := &autoroute.Status{Applied: true, BudgetTokens: 12000, AdminView: &autoroute.AdminView{OtherScopes: others}}
	s.State = state
	if rec != nil {
		s.Decision = &autoroute.Decision{Record: *rec, Historical: historical}
	}
	return s
}

// docSamples reads the documented output, by state.
func docSamples(t *testing.T) (samples map[string]string, page string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "features", "routing-modes.md"))
	require.NoError(t, err)
	page = strings.ReplaceAll(string(raw), "\r\n", "\n")
	samples = map[string]string{}
	for _, m := range regexp.MustCompile("(?s)```text title=\"([a-z_]+)\"\n(.*?)```").FindAllStringSubmatch(page, -1) {
		samples[m[1]] = m[2]
	}
	return samples, page
}

// SC-010: both commands print the documented text for every state.
func TestAutoRouting_CommandsPrintTheDocumentedSamples(t *testing.T) {
	samples, _ := docSamples(t)
	plain := sampleRecord(nil)
	scopedRec := sampleRecord(func(r *autoroute.Record) {
		r.Scope = autoroute.Scope{Category: autoroute.ScopeProfile, Profile: "work"}
	})
	small := sampleRecord(func(r *autoroute.Record) {
		r.Rung, r.Reason, r.BudgetTokens = autoroute.RetrieveCompact, autoroute.BudgetBelowAll, 3000
		for i := range r.Candidates {
			r.Candidates[i].Eligible = false
		}
	})
	pending := sampleRecord(func(r *autoroute.Record) {
		r.Rung, r.Reason, r.Revision, r.Encoding = autoroute.RetrieveCompact, autoroute.CatalogPending, "", ""
		for i := range r.Candidates {
			r.Candidates[i] = autoroute.Candidate{Rung: r.Candidates[i].Rung, UnavailableReason: "catalog_pending"}
		}
	})
	smallStatus := adminStatus(autoroute.StateDecided, &small, false, 0)
	smallStatus.BudgetTokens = 3000

	for name, status := range map[string]*autoroute.Status{
		"decided":              adminStatus(autoroute.StateDecided, &plain, false, 2),
		"budget_below_all":     smallStatus,
		"catalog_pending":      adminStatus("catalog_pending", &pending, false, 0),
		"no_unscoped_verdict":  adminStatus(autoroute.StateNoUnscoped, &scopedRec, false, 0),
		"no_retained_verdict":  adminStatus(autoroute.StateNoRetained, &plain, true, 0),
		"no_session_evaluated": adminStatus(autoroute.StateNoSession, nil, false, 0),
		"not_reported":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			sample := samples[name]
			require.NotEmpty(t, sample, "docs/features/routing-modes.md has no sample for this state")
			routingDaemon{mode: "auto", routing: autoAnswer(t, status)}.start(t, routingTestKey, "")

			out, code := runStatusCLI(t, "table")
			assert.Contains(t, out, sample)
			assert.Equal(t, 0, code)
			out, _, code = runDoctorCLI(t, "pretty")
			assert.Contains(t, out, sample)
			assert.Equal(t, 0, code)

			var parsed map[string]any
			out, code = runStatusCLI(t, "json")
			require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
			assert.Equal(t, 0, code)
			fromStatus := parsed["auto_routing"].(map[string]any)
			assert.Contains(t, sample, fromStatus["message"])
			out, _, _ = runDoctorCLI(t, "json")
			require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
			assert.Equal(t, fromStatus, parsed["auto_routing"])
			out, _ = runStatusCLI(t, "yaml")
			assert.Contains(t, out, "message:")
			if status != nil && status.Decision != nil {
				assert.Contains(t, out, "budget_tokens:", "YAML has the JSON keys")
				assert.Equal(t, status.Decision.Historical, fromStatus["decision"].(map[string]any)["historical"] == true)
			}
		})
	}
}

func TestAutoRouting_DoctorAllClearYieldsToAWarning(t *testing.T) {
	small := sampleRecord(func(r *autoroute.Record) { r.Reason = autoroute.BudgetBelowAll })
	clear := func(rec autoroute.Record) bool {
		routingDaemon{mode: "auto", routing: autoAnswer(t, adminStatus(autoroute.StateDecided, &rec, false, 0))}.start(t, routingTestKey, "")
		out, _, _ := runDoctorCLI(t, "pretty")
		return strings.Contains(out, "All systems operational")
	}
	assert.True(t, clear(sampleRecord(nil)))
	assert.False(t, clear(small))
}

func TestAutoRouting_Notes(t *testing.T) {
	plain := sampleRecord(nil)
	status := adminStatus(autoroute.StateDecided, &plain, false, 0)
	status.OverriddenByEnvironment = true
	answer := strings.Replace(autoAnswer(t, status), `"tool_response_mode":"full"`, `"tool_response_mode":"compact"`, 1)
	answer = strings.Replace(answer, `"direct_tool_response_mode":"full"`, `"direct_tool_response_mode":"deferred"`, 1)
	routingDaemon{mode: "auto", routing: answer}.start(t, routingTestKey, "")
	out, _ := runStatusCLI(t, "table")
	assert.Contains(t, out, `Note: tool_response_mode is "compact"`)
	assert.Contains(t, out, `Note: direct_tool_response_mode is "deferred"`)
	assert.Contains(t, out, "Note: the budget is set by MCPPROXY_CONTEXT_BUDGET_TOKENS")
}

func TestAutoRouting_AFixedModeIsReportedAsBefore(t *testing.T) {
	routingDaemon{mode: "direct"}.start(t, routingTestKey, "") // /routing would fail
	out, code := runStatusCLI(t, "table")
	assert.NotContains(t, out, "Auto routing")
	assert.Equal(t, 0, code)
	out, _, code = runDoctorCLI(t, "pretty")
	assert.NotContains(t, out, "Auto routing")
	assert.Contains(t, out, "Routing mode (served): direct", "the file says auto")
	assert.Equal(t, 0, code)
	out, _, _ = runDoctorCLI(t, "json")
	assert.Equal(t, "direct", parseObject(t, out)["routing_mode"])
}

func parseObject(t *testing.T, out string) map[string]any {
	t.Helper()
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
	return parsed
}

// FR-022: a failed discovery is an answer in the machine-readable formats too.
func TestAutoRouting_DoctorAnswersInJSONWithoutADaemon(t *testing.T) {
	writeRoutingConfig(t, "127.0.0.1:1", routingTestKey, "")
	out, _, code := runDoctorCLI(t, "json")
	got := parseObject(t, out)
	assert.Equal(t, "Not running", got["state"])
	assert.Equal(t, "auto", got["routing_mode"])
	assert.Equal(t, msgNoLive, got["auto_routing"].(map[string]any)["message"])
	assert.Equal(t, ExitCodeGeneralError, code)

	routingDaemon{mode: "auto"}.start(t, "wrong-key", `,"context_budget_tokens":-5`)
	out, _, code = runDoctorCLI(t, "json")
	got = parseObject(t, out)
	assert.Equal(t, "Unauthorized", got["state"])
	assert.Equal(t, "api_key in the configuration file", got["credential_source"])
	assert.Contains(t, got["config_error"], "context_budget_tokens")
	assert.Equal(t, ExitCodePermissionError, code)

	routingDaemon{status: http.StatusInternalServerError}.start(t, routingTestKey, "")
	out, _, code = runDoctorCLI(t, "json")
	assert.Equal(t, msgUnreadable, parseObject(t, out)["auto_routing"].(map[string]any)["message"])
	assert.Equal(t, ExitCodeGeneralError, code)
}

// The key goes to the daemon, not to a host the answer redirects to.
// The same when the daemon runs but cannot give its diagnostics, and when the
// file cannot be used and no daemon runs.
func TestDoctor_AnswersInMachineFormatsWhenItFails(t *testing.T) {
	parse := map[string]func(*testing.T, string) map[string]any{
		"json": parseObject,
		"yaml": func(t *testing.T, out string) map[string]any {
			t.Helper()
			var parsed map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(out), &parsed), out)
			return parsed
		},
	}
	for format, read := range parse {
		t.Run(format, func(t *testing.T) {
			routingDaemon{mode: "direct", noDiag: true}.start(t, routingTestKey, "")
			out, msg, code := runDoctorCLI(t, format)
			got := read(t, out)
			assert.Equal(t, "Running", got["state"])
			assert.Contains(t, got["error"], "failed to get diagnostics from daemon")
			assert.NotContains(t, out, routingTestKey)
			assert.Contains(t, msg, "failed to get diagnostics from daemon")
			assert.Equal(t, ExitCodeGeneralError, code)

			writeRoutingConfig(t, "127.0.0.1:1", routingTestKey, `,"context_budget_tokens":-5`)
			out, _, code = runDoctorCLI(t, format)
			got = read(t, out)
			assert.Equal(t, "Not running", got["state"])
			assert.Contains(t, got["config_error"], "context_budget_tokens")
			assert.Equal(t, ExitCodeConfigError, code)

			path := writeRoutingConfig(t, "127.0.0.1:1", routingTestKey, "")
			require.NoError(t, os.WriteFile(path, []byte(`{"listen": oops`), 0o600))
			out, _, code = runDoctorCLI(t, format)
			got = read(t, out)
			assert.NotEmpty(t, got["config_error"])
			assert.NotContains(t, got, "state", "nothing says where the daemon would be")
			assert.Equal(t, ExitCodeConfigError, code)
		})
	}
}

func TestDoctor_FailureMasksTheKeyOfTheEnvironment(t *testing.T) {
	routingDaemon{mode: "direct", noDiag: true}.start(t, "key-in-the-file", "")
	t.Setenv(config.EnvAPIKey, routingTestKey)
	out, _, _ := runDoctorCLI(t, "json")
	assert.Equal(t, "Running", parseObject(t, out)["state"])
	assert.NotContains(t, out, routingTestKey)
}

// Diagnostics that outlast doctor's deadline come from a daemon that runs.
func TestDoctor_SlowDiagnosticsAreNoMissingDaemon(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(reqcontext.RequestIDHeader, "r1")
		if r.URL.Path == "/api/v1/diagnostics" {
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `{"success":true,"data":{"running":true}}`)
	}))
	t.Cleanup(srv.Close)
	prev := doctorOutput
	doctorOutput = "json"
	t.Cleanup(func() { doctorOutput = prev })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client := cliclient.NewClientWithAPIKey(srv.URL, routingTestKey, nil)
	out, _ := captureStd(func() {
		assert.Error(t, runDoctorClientMode(ctx, daemonDiscovery{}, config.DefaultConfig(), client, zap.NewNop(), nil))
	})
	assert.Equal(t, "Running", parseObject(t, out)["state"])
}

func TestDoctor_AStaleSocketIsNoRunningDaemon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a named pipe leaves no file behind")
	}
	path := writeRoutingConfig(t, "127.0.0.1:1", routingTestKey, "")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "mcpproxy.sock"), nil, 0o600))
	out, _, code := runDoctorCLI(t, "json")
	assert.Equal(t, "Not running", parseObject(t, out)["state"])
	assert.Equal(t, ExitCodeGeneralError, code)
}

func TestCLIClient_KeepsTheKeyFromAnotherHost(t *testing.T) {
	leaked := make(chan string, 8)
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked <- r.Header.Get("X-API-Key")
	}))
	t.Cleanup(other.Close)
	for _, target := range []string{other.URL, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)} {
		srv := httptest.NewServer(http.RedirectHandler(target, http.StatusFound))
		t.Cleanup(srv.Close)
		writeRoutingConfig(t, strings.TrimPrefix(srv.URL, "http://"), routingTestKey, "")
		_, code := runStatusCLI(t, "table")
		assert.Equal(t, 0, code)
		_, err := cliclient.NewClientWithAPIKey(srv.URL, routingTestKey, nil).GetRouting(context.Background())
		assert.Error(t, err)
	}
	assert.Empty(t, leaked)
}

func TestAutoRouting_AnUnreadableDecisionIsNoMissingDaemon(t *testing.T) {
	for name, routing := range map[string]string{"failed": "", "malformed": `{"success":true,"data":`, "no mode": `{"success":true,"data":{}}`} {
		t.Run(name, func(t *testing.T) {
			routingDaemon{mode: "auto", routing: routing}.start(t, routingTestKey, "")
			out, code := runStatusCLI(t, "table")
			assert.Contains(t, out, msgUnreadable)
			assert.Contains(t, out, "Running")
			assert.Equal(t, ExitCodeGeneralError, code)
			out, _, code = runDoctorCLI(t, "pretty")
			assert.Contains(t, out, msgUnreadable)
			assert.NotContains(t, out, "All systems operational")
			assert.Equal(t, ExitCodeGeneralError, code)
		})
	}
	t.Run("status fails", func(t *testing.T) {
		routingDaemon{status: http.StatusInternalServerError}.start(t, routingTestKey, "")
		out, code := runStatusCLI(t, "table")
		assert.Contains(t, out, msgUnreadable)
		assert.Equal(t, ExitCodeGeneralError, code)
		_, msg, code := runDoctorCLI(t, "pretty")
		assert.Contains(t, msg, msgUnreadable)
		assert.Equal(t, ExitCodeGeneralError, code)
	})
}

// SC-013: a refused credential is not "no daemon".
func TestAutoRouting_UnauthorizedNamesTheCredential(t *testing.T) {
	check := func(t *testing.T, source string) {
		t.Helper()
		out, code := runStatusCLI(t, "table")
		assert.Contains(t, out, "Unauthorized")
		assert.Contains(t, out, source)
		assert.NotContains(t, out, "Not running")
		assert.NotContains(t, out, "wrong-key")
		assert.Equal(t, ExitCodePermissionError, code)
		_, msg, code := runDoctorCLI(t, "pretty")
		assert.Contains(t, msg, "unauthorized")
		assert.Contains(t, msg, source)
		assert.Equal(t, ExitCodePermissionError, code)
	}
	t.Run("config", func(t *testing.T) {
		routingDaemon{mode: "auto"}.start(t, "wrong-key", "")
		check(t, "api_key in the configuration file")
	})
	t.Run("environment", func(t *testing.T) {
		routingDaemon{mode: "auto"}.start(t, routingTestKey, "")
		t.Setenv(config.EnvAPIKey, "wrong-key")
		check(t, config.EnvAPIKey)
	})
	t.Run("no key", func(t *testing.T) {
		routingDaemon{mode: "auto"}.start(t, "", "")
		check(t, noAPIKey)
	})
	t.Run("json", func(t *testing.T) {
		routingDaemon{mode: "auto"}.start(t, "wrong-key", "")
		out, code := runStatusCLI(t, "json")
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
		assert.Equal(t, "Unauthorized", parsed["state"])
		assert.Equal(t, "api_key in the configuration file", parsed["credential_source"])
		assert.Equal(t, ExitCodePermissionError, code)
	})
	t.Run("reset and web url still work", func(t *testing.T) {
		path := routingDaemon{mode: "auto"}.start(t, "wrong-key", "")
		out, code := runStatusCLI(t, "table", "--web-url")
		assert.Contains(t, out, "/ui/")
		assert.Equal(t, ExitCodePermissionError, code)
		_, code = runStatusCLI(t, "table", "--reset-key")
		assert.Equal(t, 0, code)
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "wrong-key")
	})
}

func TestAutoRouting_NoDaemon(t *testing.T) {
	check := func(t *testing.T) {
		t.Helper()
		out, code := runStatusCLI(t, "table")
		assert.Contains(t, out, "Not running")
		assert.Contains(t, out, msgNoLive)
		assert.Equal(t, 0, code)
		_, msg, code := runDoctorCLI(t, "pretty")
		assert.Contains(t, msg, msgNoLive)
		assert.Contains(t, msg, `"auto"`)
		assert.Equal(t, ExitCodeGeneralError, code)
	}
	t.Run("nothing listens", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := l.Addr().String()
		l.Close()
		writeRoutingConfig(t, addr, routingTestKey, "")
		check(t)
	})
	t.Run("another program", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusOK} {
			routingDaemon{status: status, foreign: true}.start(t, routingTestKey, "")
			check(t)
		}
	})
}

// An invalid file on disk does not hide the daemon that runs on the last valid one.
func TestAutoRouting_InvalidLocalConfig(t *testing.T) {
	const invalid = `,"context_budget_tokens":-5`
	plain := sampleRecord(nil)
	daemon := routingDaemon{mode: "auto", routing: autoAnswer(t, adminStatus(autoroute.StateDecided, &plain, false, 0))}

	t.Run("live state and the finding", func(t *testing.T) {
		path := daemon.start(t, routingTestKey, invalid)
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		out, code := runStatusCLI(t, "table")
		assert.Contains(t, out, msgDecided)
		assert.Contains(t, out, "context_budget_tokens")
		assert.Equal(t, 0, code)
		out, _, code = runDoctorCLI(t, "json")
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
		assert.Contains(t, parsed["config_error"], "context_budget_tokens")
		assert.NotNil(t, parsed["auto_routing"])
		assert.Equal(t, 0, code)

		_, code = runStatusCLI(t, "table", "--reset-key")
		assert.Equal(t, ExitCodeConfigError, code)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after), "the file must not be replaced")
	})
	t.Run("a file in the working directory, with comments", func(t *testing.T) {
		path := daemon.start(t, routingTestKey, invalid)
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append([]byte("// local\n"), raw...), 0o600))
		t.Setenv("HOME", t.TempDir())
		t.Chdir(filepath.Dir(path))
		configFile, doctorConfigPath = "", ""
		check := func() {
			out, code := runStatusCLI(t, "table")
			assert.Contains(t, out, msgDecided)
			assert.Equal(t, 0, code)
		}
		check()
		t.Setenv("MCPP_CONFIG", path)
		t.Chdir(t.TempDir())
		check()
	})
	t.Run("the finding shows no key", func(t *testing.T) {
		got := redactConfigError(fmt.Errorf("bad http://h/ui/?apikey=abc123secret and %s", routingTestKey), routingTestKey)
		assert.NotContains(t, got, "abc123secret")
		assert.NotContains(t, got, routingTestKey)
	})
	t.Run("a refused key file is not sent", func(t *testing.T) {
		path := daemon.start(t, routingTestKey, invalid)
		t.Setenv(config.EnvAPIKeyFile, path)
		assert.Nil(t, daemonAddressOf(path))
		_, code := runStatusCLI(t, "table")
		assert.Equal(t, ExitCodeConfigError, code)
		other := filepath.Join(filepath.Dir(path), "other.txt")
		require.NoError(t, os.WriteFile(other, []byte("secret"), 0o600))
		t.Setenv(config.EnvAPIKeyFile, other)
		dataDir = t.TempDir()
		assert.Nil(t, daemonAddressOf(path), "--data-dir does not lift the rule")

		require.NoError(t, os.WriteFile(path, []byte(`{"data_dir":"${env:SOMEWHERE}"}`), 0o600))
		assert.Nil(t, daemonAddressOf(path), "the refused directory is not known")
		t.Setenv(config.EnvAPIKeyFile, "")
		assert.NotNil(t, daemonAddressOf(path))
	})
	t.Run("a key reference", func(t *testing.T) {
		t.Setenv("AR_TEST_KEY", routingTestKey)
		daemon.start(t, "${env:AR_TEST_KEY}", invalid)
		out, code := runStatusCLI(t, "table")
		assert.Contains(t, out, msgDecided)
		assert.Equal(t, 0, code)

		path := daemon.start(t, "", invalid)
		dir := t.TempDir()
		keyFile := filepath.Join(dir, "key")
		require.NoError(t, os.WriteFile(keyFile, []byte(routingTestKey), 0o600))
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		ref := func(extra string) {
			body := strings.Replace(string(raw), `"api_key":""`, fmt.Sprintf(`"api_key":%q%s`, "${file:"+keyFile+"}", extra), 1)
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		}
		ref(fmt.Sprintf(`,"secret_file_dirs":[%q]`, dir))
		_, code = runStatusCLI(t, "table")
		assert.Equal(t, 0, code)
		for name, extra := range map[string]string{
			"not allowed":           "",
			"undecodable allowlist": fmt.Sprintf(`,"secret_file_dirs":[%q,5]`, dir),
			"rejected allowlist":    fmt.Sprintf(`,"secret_file_dirs":[%q,"relative"]`, dir),
		} {
			ref(extra)
			assert.Emptyf(t, daemonAddressOf(path).APIKey, "%s: a file the loader would not read is not sent", name)
			_, code = runStatusCLI(t, "table")
			assert.Equal(t, ExitCodePermissionError, code, name)
		}
		body := fmt.Sprintf(`{"data_dir":"${env:SOMEWHERE}","api_key":%q,"secret_file_dirs":[%q]}`, "${file:"+keyFile+"}", dir)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		assert.Empty(t, daemonAddressOf(path).APIKey, "unknown data_dir")
	})
	t.Run("a malformed file, the daemon named elsewhere", func(t *testing.T) {
		path := daemon.start(t, routingTestKey, "")
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		listen := regexp.MustCompile(`"listen":"([^"]+)"`).FindSubmatch(raw)[1]
		require.NoError(t, os.WriteFile(path, []byte(`{"listen": `), 0o600))
		_, code := runStatusCLI(t, "table")
		assert.NotEqual(t, 0, code, "nothing names a daemon")

		t.Setenv(config.EnvAPIKey, routingTestKey)
		live := func(args ...string) {
			t.Helper()
			out, code := runStatusCLI(t, "table", args...)
			assert.Contains(t, out, msgDecided)
			assert.Contains(t, out, "Config error")
			assert.Equal(t, 0, code)
			out, _, code = runDoctorCLI(t, "json")
			assert.NotNil(t, parseObject(t, out)["config_error"])
			assert.Equal(t, 0, code)
		}
		t.Setenv("MCPPROXY_TRAY_ENDPOINT", "http://"+string(listen))
		live()
		t.Setenv("MCPPROXY_TRAY_ENDPOINT", "")
		dataDir = filepath.Dir(path)
		t.Setenv("MCPPROXY_LISTEN", string(listen))
		live()
	})
	t.Run("wrong key", func(t *testing.T) {
		daemon.start(t, "wrong-key", invalid)
		_, code := runStatusCLI(t, "table")
		assert.Equal(t, ExitCodePermissionError, code)
	})
	t.Run("no daemon", func(t *testing.T) {
		path := writeRoutingConfig(t, "127.0.0.1:1", routingTestKey, invalid)
		_, code := runStatusCLI(t, "table")
		assert.Equal(t, ExitCodeConfigError, code)
		// A stale socket file is no daemon either.
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "mcpproxy.sock"), nil, 0o600))
		_, code = runStatusCLI(t, "table")
		assert.Equal(t, ExitCodeConfigError, code)
	})
}

func TestAutoRouting_DocumentedStates(t *testing.T) {
	_, page := docSamples(t)
	for _, text := range []string{msgNoSession, msgNoUnscoped, msgNoRetained, msgNotReported, msgUnreadable, msgNoLive, msgNotAuthorized, autoroute.StateNoCurrentAuthorized} {
		assert.Contains(t, page, text)
	}
}

func TestAutoRoutingReport_YAMLKeysMatchJSON(t *testing.T) {
	plain := sampleRecord(nil)
	rep := &autoRoutingReport{Message: "m", Decision: &autoroute.Decision{Record: plain}}
	asYAML, err := yaml.Marshal(rep)
	require.NoError(t, err)
	assert.Contains(t, string(asYAML), "hysteresis_percent: 10")
}

func TestAutoRouting_TheEndpointIsShownWithoutCredentials(t *testing.T) {
	path := routingDaemon{mode: "auto"}.start(t, "wrong-key", "")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	listen := string(regexp.MustCompile(`"listen":"([^"]+)"`).FindSubmatch(raw)[1])
	t.Setenv("MCPPROXY_TRAY_ENDPOINT", "http://someone:hunter2@"+listen)
	_, msg, code := runDoctorCLI(t, "pretty")
	assert.Contains(t, msg, "http://"+listen)
	assert.NotContains(t, msg, "hunter2")
	assert.NotContains(t, msg, "someone")
	assert.Equal(t, ExitCodePermissionError, code)
	assert.Equal(t, "/run/mcpproxy.sock", shownEndpoint("/run/mcpproxy.sock"))
}

// The file validated is the file written, not the one in its data_dir.
func TestStatusResetKey_WritesTheFileItLoaded(t *testing.T) {
	path := writeRoutingConfig(t, "127.0.0.1:1", "old-key", "")
	other := t.TempDir()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	body := strings.Replace(string(raw), fmt.Sprintf(`"data_dir":%q`, filepath.Dir(path)), fmt.Sprintf(`"data_dir":%q`, other), 1)
	require.NotEqual(t, string(raw), body)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	invalid := filepath.Join(other, "mcp_config.json")
	require.NoError(t, os.WriteFile(invalid, []byte("{ not json"), 0o600))
	t.Setenv("HOME", t.TempDir())
	t.Chdir(filepath.Dir(path))
	configFile, doctorConfigPath = "", ""

	_, code := runStatusCLI(t, "table", "--reset-key")
	require.Equal(t, 0, code)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(after), "old-key")
	kept, err := os.ReadFile(invalid)
	require.NoError(t, err)
	assert.Equal(t, "{ not json", string(kept))
}

// An API key rotated between the daemon probe and the next request must still
// exit 5 (ExitCodePermissionError) rather than falling back to exit 1.
func TestAutoRouting_KeyRotatedAfterProbeExits5(t *testing.T) {
	startRotating := func(t *testing.T, failPath string, allowFirstStatus bool) {
		t.Helper()
		var statusHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(reqcontext.RequestIDHeader, "r1")
			if r.URL.Path == "/api/v1/status" {
				n := statusHits.Add(1)
				if n == 1 || (allowFirstStatus && n == 2) {
					_, _ = w.Write([]byte(`{"success":true,"data":{"running":true,"routing_mode":"auto"}}`))
					return
				}
				if failPath == "/api/v1/status" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"success":true,"data":{"running":true,"routing_mode":"auto"}}`))
				return
			}
			if r.URL.Path == failPath {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/api/v1/diagnostics":
				_, _ = w.Write([]byte(`{"success":true,"data":{"total_issues":0}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		writeRoutingConfig(t, strings.TrimPrefix(srv.URL, "http://"), routingTestKey, "")
	}

	t.Run("status rotated before status fetch", func(t *testing.T) {
		startRotating(t, "/api/v1/status", false)
		out, code := runStatusCLI(t, "json")
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
		assert.Equal(t, "Unauthorized", parsed["state"])
		assert.Equal(t, "api_key in the configuration file", parsed["credential_source"])
		assert.NotContains(t, out, routingTestKey)
		assert.Equal(t, ExitCodePermissionError, code)
	})

	t.Run("status rotated before routing fetch", func(t *testing.T) {
		startRotating(t, "/api/v1/routing", true)
		out, code := runStatusCLI(t, "table")
		assert.Contains(t, out, "Unauthorized")
		assert.NotContains(t, out, routingTestKey)
		assert.Equal(t, ExitCodePermissionError, code)
	})

	t.Run("doctor rotated before diagnostics fetch", func(t *testing.T) {
		startRotating(t, "/api/v1/diagnostics", false)
		out, msg, code := runDoctorCLI(t, "json")
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
		assert.Equal(t, "Unauthorized", parsed["state"])
		assert.Equal(t, "api_key in the configuration file", parsed["credential_source"])
		assert.NotContains(t, out, routingTestKey)
		assert.NotContains(t, msg, routingTestKey)
		assert.Equal(t, ExitCodePermissionError, code)
	})

	t.Run("doctor rotated before routing fetch", func(t *testing.T) {
		startRotating(t, "/api/v1/routing", true)
		out, msg, code := runDoctorCLI(t, "json")
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
		assert.Equal(t, "Unauthorized", parsed["state"])
		assert.NotContains(t, out, routingTestKey)
		assert.NotContains(t, msg, routingTestKey)
		assert.Equal(t, ExitCodePermissionError, code)
	})
}
