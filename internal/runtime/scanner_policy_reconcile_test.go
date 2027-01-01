package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func resetScannerPolicy(t *testing.T) {
	t.Helper()
	reset := func() {
		scanner.SetBundleRuntime(nil, "")
		scanner.ConfigureBundleFromConfig(nil, zap.NewNop())
	}
	reset()
	t.Cleanup(reset)
}

func commitSignedPolicy(t *testing.T, rt *Runtime) error {
	t.Helper()
	next := cloneRuntimeConfig(t, rt.Config())
	next.Security = &config.SecurityConfig{RequireSignedBundle: true}
	return rt.CommitConfig(next)
}

// Spec 137 FR-010: a committed scanner policy counts from before its durable
// write; a failed commit leaves the old one in force.
func TestScannerPolicy_CommittedBeforeTheDurableWrite(t *testing.T) {
	for name, fail := range map[string]bool{"committed": false, "storage fails": true} {
		t.Run(name, func(t *testing.T) {
			resetScannerPolicy(t)
			rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
			require.NoError(t, rt.CommitConfig(cloneRuntimeConfig(t, rt.Config())))
			require.True(t, scanner.ScannerPolicyApplied(), "a commit that leaves the policy alone changes nothing")

			seen := false
			rt.testHooks.storageFault = func(string) error {
				seen = true
				assert.False(t, scanner.ScannerPolicyApplied())
				if fail {
					return errors.New("disk full")
				}
				return nil
			}
			err := commitSignedPolicy(t, rt)
			require.True(t, seen)
			require.Equal(t, fail, err != nil)
			assert.Equal(t, fail, scanner.ScannerPolicyApplied())
		})
	}
}

// A title scanned before the committed policy is applied is withheld, and the
// worker applies the policy and adopts it with no config.reloaded listener.
func TestScannerPolicy_WorkerAppliesAndRedecidesTitles(t *testing.T) {
	resetScannerPolicy(t)
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	require.NoError(t, rt.CommitConfig(cloneRuntimeConfig(t, rt.Config())))
	require.NoError(t, commitSignedPolicy(t, rt))

	titleCapture(t, rt, titleTool("Create issue", ""))
	require.Empty(t, emittedTitle(rt))
	require.Equal(t, storage.TitleHeldReasonScanCoverage, titleRecord(t, rt).TitleHeldEvidence.Reason)

	rt.startScannerPolicyWorker(context.Background(), time.Hour)
	require.Eventually(t, func() bool { return emittedTitle(rt) == "Create issue" }, 10*time.Second, 10*time.Millisecond)
	assert.True(t, scanner.ScannerPolicyApplied())
}

// The periodic comparison repairs a policy an overtaken reload put back.
func TestScannerPolicy_WorkerRepairsDrift(t *testing.T) {
	resetScannerPolicy(t)
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	require.NoError(t, rt.CommitConfig(cloneRuntimeConfig(t, rt.Config())))
	require.NoError(t, commitSignedPolicy(t, rt))
	rt.startScannerPolicyWorker(context.Background(), 10*time.Millisecond)
	require.Eventually(t, scanner.ScannerPolicyApplied, 10*time.Second, 5*time.Millisecond)

	scanner.ConfigureBundleFromConfig(nil, zap.NewNop())
	require.Eventually(t, scanner.ScannerPolicyApplied, 10*time.Second, 5*time.Millisecond)
}

func TestHoldUntilApprovalCommitted(t *testing.T) {
	for name, fail := range map[string]bool{"committed": false, "storage fails": true} {
		t.Run(name, func(t *testing.T) {
			rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
			require.NoError(t, rt.CommitConfig(cloneRuntimeConfig(t, rt.Config())))
			released, atStorage := 0, -1
			rt.testHooks.storageFault = func(string) error {
				atStorage = released
				if fail {
					return errors.New("disk full")
				}
				return nil
			}
			require.False(t, rt.HoldUntilApprovalCommitted(func() {}), "no commit is running")
			_, err := rt.Commit("test", func(tx *CommitTx) error {
				require.NoError(t, tx.SetQuarantined(titleTestServer, true))
				return tx.UnderApprovalLock(titleTestServer, func() error {
					require.True(t, rt.HoldUntilApprovalCommitted(func() { released++ }))
					return nil
				})
			})
			require.Equal(t, fail, err != nil)
			assert.Equal(t, 0, atStorage, "held while the configuration is written")
			assert.Equal(t, 1, released)
		})
	}
}

// Spec 137 FR-010: a review capture never turns to a server that took the
// name: not for the exemption, not in a retry.
func TestReviewCapture_BoundToTheIncarnation(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	upstream := httptest.NewServer(captureTestServer("first", "definition"))
	t.Cleanup(upstream.Close)
	newRuntime := func(t *testing.T, url string) (*Runtime, int64) {
		rt, err := New(&config.Config{DataDir: t.TempDir(), Listen: "127.0.0.1:0", Servers: []*config.ServerConfig{{
			Name: "quarantined", URL: url, Protocol: "streamable-http", Enabled: true, Quarantined: true, TrustMode: string(config.TrustModeManual),
		}}}, "", zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() { _ = rt.Close() })
		rt.skipQuarantinedContractVerify = true
		require.NoError(t, rt.CommitConfig(rt.Config()))
		inc, ok := rt.ServerIncarnation("quarantined")
		require.True(t, ok)
		require.NotZero(t, inc)
		return rt, inc
	}
	replace := func(t *testing.T, rt *Runtime) {
		sc := *rt.Config().Servers[0]
		_, err := rt.Commit("test_replace", func(tx *CommitTx) error {
			if err := tx.RemoveServer("quarantined"); err != nil {
				return err
			}
			return tx.CreateServer(&sc)
		})
		require.NoError(t, err)
	}

	t.Run("replaced before the exemption", func(t *testing.T) {
		rt, inc := newRuntime(t, upstream.URL)
		replace(t, rt)
		require.ErrorIs(t, rt.requestInspectionExemptionAt("quarantined", inc, time.Minute), ErrServerReplaced)
		require.ErrorIs(t, rt.RefreshServerToolsAt(context.Background(), "quarantined", inc), ErrServerReplaced)
		assert.False(t, rt.Supervisor().IsInspectionExempted("quarantined"))
	})
	t.Run("replaced between retries", func(t *testing.T) {
		refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(refusing.Close)
		rt, _ := newRuntime(t, refusing.URL)
		done := make(chan error, 1)
		go func() { done <- rt.RefreshServerTools(context.Background(), "quarantined") }()
		require.Eventually(t, func() bool { return rt.Supervisor().IsInspectionExempted("quarantined") }, 5*time.Second, 5*time.Millisecond)
		replace(t, rt)
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrServerReplaced)
		case <-time.After(15 * time.Second):
			t.Fatal("the capture went on")
		}
		assert.False(t, rt.Supervisor().IsInspectionExempted("quarantined"))
	})
}
