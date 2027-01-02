package scanner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func holds(gen uint64) bool {
	release, ok := HoldBundlePublication(gen)
	if ok {
		release()
	}
	return ok
}

// Spec 137 FR-010: from the commit of a scanner policy until the scanner runs
// it, and for anything that started before, no verdict can be bound to a write.
func TestPolicyRevision_CommittedAndApplied(t *testing.T) {
	signed := &config.SecurityConfig{RequireSignedBundle: true}
	other := &config.SecurityConfig{TPAActiveRoot: "operator"}
	resetBundleRuntimeForTest(t)
	ConfigureBundleFromConfig(nil, zap.NewNop())
	before := ServingGeneration()
	require.True(t, holds(before))

	settle := BeginPolicyCommit(signed)
	settle(true)
	during := ServingGeneration()
	assert.False(t, ScannerPolicyApplied())
	assert.False(t, holds(before))
	assert.False(t, holds(during))

	configureWithPolicy(policyFromConfig(other), zap.NewNop())
	assert.False(t, holds(ServingGeneration()), "another policy than the committed one is applied")

	ConfigureBundleFromConfig(signed, zap.NewNop())
	assert.True(t, ScannerPolicyApplied())
	assert.False(t, holds(before), "the same bundle serves, under another policy")
	assert.False(t, holds(during))
	assert.True(t, holds(ServingGeneration()))

	// Applying it again changes nothing, and a configuration read before the
	// commit is not applied after it.
	gen := ServingGeneration()
	ConfigureBundleFromConfig(signed, zap.NewNop())
	ConfigureBundleFromConfig(nil, zap.NewNop())
	assert.True(t, holds(gen))
}

// Until a commit is durable nothing counts, also when it returns to the policy
// the scanner still runs; when it fails the one before stays committed.
func TestPolicyRevision_PendingCommit(t *testing.T) {
	signed := &config.SecurityConfig{RequireSignedBundle: true}
	resetBundleRuntimeForTest(t)
	ConfigureBundleFromConfig(nil, zap.NewNop())

	BeginPolicyCommit(signed)(false)
	require.True(t, holds(ServingGeneration()), "a failed commit leaves the applied policy in force")

	BeginPolicyCommit(signed)(true)
	ConfigureBundleFromConfig(signed, zap.NewNop())
	back := BeginPolicyCommit(nil)
	ConfigureBundleFromConfig(nil, zap.NewNop())
	assert.False(t, holds(ServingGeneration()), "the change back is not durable")
	back(false)
	assert.True(t, holds(ServingGeneration()), "the signed policy is still committed and applied")
	BeginPolicyCommit(nil)(true)
	assert.False(t, holds(ServingGeneration()))
	ConfigureBundleFromConfig(nil, zap.NewNop())
	assert.True(t, holds(ServingGeneration()))
}

// A policy is applied together with the bundle it produced.
func TestPolicyRevision_AppliedWithTheBundle(t *testing.T) {
	resetBundleRuntimeForTest(t)
	ConfigureBundleFromConfig(nil, zap.NewNop())
	BeginPolicyCommit(nil)(true)
	gen := ServingGeneration()
	check, info := activeBundleSnapshot()
	storeBundleUnder("other", check, info)
	assert.NotEqual(t, gen, ServingGeneration())
	assert.False(t, holds(ServingGeneration()))
}

func TestScannerPolicyDiffers(t *testing.T) {
	days := 7
	assert.False(t, ScannerPolicyDiffers(nil, &config.SecurityConfig{}))
	assert.False(t, ScannerPolicyDiffers(nil, &config.SecurityConfig{TPAStaleAfterDays: &days}), "a display setting")
	assert.True(t, ScannerPolicyDiffers(nil, &config.SecurityConfig{RequireSignedBundle: true}))
}

// The evidence names the generation its scan started under.
func TestAdmitScannedServer_PolicyChangedSinceTheScan(t *testing.T) {
	resetBundleRuntimeForTest(t)
	ConfigureBundleFromConfig(nil, zap.NewNop())
	svc, _, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	un := &admitAll{}
	svc.SetServerUnquarantiner(un)
	job := &ScanJob{ID: "j1", ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSecurityScan,
		Admission: &AdmissionEvidence{Verdict: "clean", Complete: true, BundleDigest: CurrentBundleDigest(), Generation: ServingGeneration()}}

	ConfigureBundleFromConfig(&config.SecurityConfig{RequireSignedBundle: true}, zap.NewNop())
	require.Equal(t, job.Admission.BundleDigest, CurrentBundleDigest(), "the same bundle still serves")
	require.ErrorIs(t, svc.AdmitScannedServer(context.Background(), job), ErrAdmissionOutdated)
	assert.Empty(t, un.approved)
}
