package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func emittedTitle(rt *Runtime) string {
	top, _ := rt.EmittedToolTitles(titleTestServer, titleTestTool)
	return top
}

// Spec 137 FR-010: a committed change of the trust mode or of
// quarantine_enabled re-decides withheld titles from the stored values, with
// no new listing.
func TestTitleReevaluate_AfterConfigCommit(t *testing.T) {
	off := false
	cases := map[string]struct {
		change func(*config.Config)
		title  string
		want   bool
	}{
		"manual to scan, clean title":    {title: "Create issue", want: true, change: func(c *config.Config) { c.Servers[0].TrustMode = string(config.TrustModeScan) }},
		"manual to scan, injected title": {title: injectionTitle, change: func(c *config.Config) { c.Servers[0].TrustMode = string(config.TrustModeScan) }},
		"manual to auto":                 {title: "Create issue", want: true, change: func(c *config.Config) { c.Servers[0].TrustMode = string(config.TrustModeAuto) }},
		"quarantine switched off":        {title: "Create issue", want: true, change: func(c *config.Config) { c.QuarantineEnabled = &off }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
			require.NoError(t, rt.CommitConfig(cloneRuntimeConfig(t, rt.Config()))) // stamps the server row
			titleCapture(t, rt, titleTool(tc.title, ""))
			require.Empty(t, emittedTitle(rt))

			next := cloneRuntimeConfig(t, rt.Config())
			tc.change(next)
			require.NoError(t, rt.CommitConfig(next))

			if tc.want {
				require.Eventually(t, func() bool { return emittedTitle(rt) == tc.title }, 10*time.Second, 10*time.Millisecond)
				return
			}
			require.Eventually(t, func() bool {
				ev := titleRecord(t, rt).TitleHeldEvidence
				return ev != nil && ev.Reason == storage.TitleHeldReasonScanFindings
			}, 10*time.Second, 10*time.Millisecond, "the scan evidence replaces the manual reason")
			assert.Empty(t, emittedTitle(rt))
		})
	}
}

func TestReevaluateServerTitles(t *testing.T) {
	withheld := func(t *testing.T) *Runtime {
		rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
		rt.testHooks.titleScan = func(string, string) (bool, *storage.TitleHoldEvidence) {
			return false, &storage.TitleHoldEvidence{Reason: storage.TitleHeldReasonScanCoverage, Verdict: "incomplete"}
		}
		titleCapture(t, rt, titleTool("Create issue", ""))
		require.Empty(t, emittedTitle(rt))
		rt.testHooks.titleScan = nil
		return rt
	}

	t.Run("a later complete scan adopts", func(t *testing.T) {
		rt := withheld(t)
		require.NoError(t, rt.ReevaluateServerTitlesAt(titleTestServer, 0))
		assert.Equal(t, "Create issue", emittedTitle(rt))
	})
	t.Run("another incarnation writes nothing", func(t *testing.T) {
		rt := withheld(t)
		require.NoError(t, rt.CommitConfig(rt.Config()))
		inc, ok := rt.ServerIncarnation(titleTestServer)
		require.True(t, ok)
		require.NotZero(t, inc)
		before := titleRecord(t, rt)
		require.ErrorIs(t, rt.ReevaluateServerTitlesAt(titleTestServer, inc+1), commitview.ErrServerReplaced)
		assert.Equal(t, before, titleRecord(t, rt))
	})
	t.Run("a failed write is reported", func(t *testing.T) {
		rt := withheld(t)
		boom := errors.New("disk full")
		rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
			if op == "title" {
				return boom
			}
			return nil
		}
		require.ErrorIs(t, rt.ReevaluateServerTitlesAt(titleTestServer, 0), boom)
	})
	t.Run("an approved title is never withdrawn", func(t *testing.T) {
		rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
		titleCapture(t, rt, titleTool("Create issue", ""))
		rt.testHooks.titleScan = func(string, string) (bool, *storage.TitleHoldEvidence) {
			return false, &storage.TitleHoldEvidence{Reason: storage.TitleHeldReasonScanFindings, Verdict: "dangerous"}
		}
		require.NoError(t, rt.ReevaluateServerTitlesAt(titleTestServer, 0))
		assert.Equal(t, "Create issue", emittedTitle(rt))
	})
}

// A title is adopted only while the signatures that called it clean are still
// the active ones when the record is written.
func TestTitleScan_AdoptionIsBoundToTheActiveSignatures(t *testing.T) {
	// Each call publishes another corpus: the file differs by one byte.
	path := filepath.Join(t.TempDir(), "bundle.json")
	require.NoError(t, os.WriteFile(path, append(scanner.EmbeddedBundle(), '\n'), 0o600))
	t.Cleanup(func() { scanner.ConfigureBundle("", nil) })
	fromFile := false
	republish := func(t *testing.T) {
		before := scanner.ServingGeneration()
		if fromFile = !fromFile; fromFile {
			scanner.ConfigureBundle(path, nil)
		} else {
			scanner.ConfigureBundle("", nil)
		}
		require.NotEqual(t, before, scanner.ServingGeneration())
	}

	t.Run("changed once: decided again", func(t *testing.T) {
		rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
		calls := 0
		rt.testHooks.titleScan = func(string, string) (bool, *storage.TitleHoldEvidence) {
			calls++
			if calls == 1 {
				republish(t)
				return true, nil
			}
			return false, &storage.TitleHoldEvidence{Reason: storage.TitleHeldReasonScanFindings, Verdict: "dangerous"}
		}
		titleCapture(t, rt, titleTool("Create issue", ""))
		assert.Equal(t, 2, calls)
		assert.Empty(t, emittedTitle(rt))
	})
	t.Run("changing every time: withheld as incomplete", func(t *testing.T) {
		rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
		rt.testHooks.titleScan = func(string, string) (bool, *storage.TitleHoldEvidence) { republish(t); return true, nil }
		titleCapture(t, rt, titleTool("Create issue", ""))
		assert.Empty(t, emittedTitle(rt))
		ev := titleRecord(t, rt).TitleHeldEvidence
		require.NotNil(t, ev)
		assert.Equal(t, storage.TitleHeldReasonScanCoverage, ev.Reason)
		require.ErrorIs(t, rt.ReevaluateServerTitlesAt(titleTestServer, 0), errTitleScanSuperseded)
	})
}
