package runtime

import (
	"context"
	"errors"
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

// The periodic comparison repairs a policy something else put back.
func TestScannerPolicy_WorkerRepairsDrift(t *testing.T) {
	resetScannerPolicy(t)
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	require.NoError(t, rt.CommitConfig(cloneRuntimeConfig(t, rt.Config())))
	require.NoError(t, commitSignedPolicy(t, rt))
	rt.startScannerPolicyWorker(context.Background(), 10*time.Millisecond)
	require.Eventually(t, scanner.ScannerPolicyApplied, 10*time.Second, 5*time.Millisecond)

	scanner.ConfigureBundle("", zap.NewNop())
	require.Eventually(t, scanner.ScannerPolicyApplied, 10*time.Second, 5*time.Millisecond)
}
