package scanner

import (
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// The scanner-policy revision (Spec 137 FR-010). A config commit that changes
// which signature bundle may serve (path, signing, fetch) names the policy it
// commits before its first durable write; the bundle runtime names the policy
// it applied after publishing the result. While the two differ, no clean
// verdict can be bound to a write: HoldBundlePublication fails. Each step
// advances the serving generation, so a verdict started before it is out of
// date as well.
//
// Both are guarded by bundlePublicationMu and live as long as the process: a
// new process applies its configuration before it scans anything.
var (
	// committedPolicy is "" until a commit changes the policy.
	committedPolicy string
	appliedPolicy   string
)

// ScannerPolicyDiffers reports whether b selects, verifies or fetches
// signature bundles differently from a.
func ScannerPolicyDiffers(a, b *config.SecurityConfig) bool {
	return policyFromConfig(a).Fingerprint != policyFromConfig(b).Fingerprint
}

// BeginPolicyCommit records that the policy of sec is being committed. Call it
// before the first durable write of the commit, and never while holding a
// publication. revert undoes it for a commit that failed.
func BeginPolicyCommit(sec *config.SecurityConfig) (revert func()) {
	next := policyFromConfig(sec).Fingerprint
	bundlePublicationMu.Lock()
	defer bundlePublicationMu.Unlock()
	prev := committedPolicy
	if prev == next {
		return func() {}
	}
	committedPolicy = next
	servingGeneration++
	return func() {
		bundlePublicationMu.Lock()
		defer bundlePublicationMu.Unlock()
		if committedPolicy == next {
			committedPolicy = prev
		}
	}
}

// ScannerPolicyApplied reports whether the scanner runs the last committed
// policy.
func ScannerPolicyApplied() bool {
	bundlePublicationMu.RLock()
	defer bundlePublicationMu.RUnlock()
	return policyAppliedLocked()
}

func policyAppliedLocked() bool {
	return committedPolicy == "" || committedPolicy == appliedPolicy
}

// notePolicyApplied records the policy whose outcome was just published.
func notePolicyApplied(fingerprint string) {
	bundlePublicationMu.Lock()
	defer bundlePublicationMu.Unlock()
	if appliedPolicy != fingerprint {
		appliedPolicy = fingerprint
		servingGeneration++
	}
}

func resetPolicyRevision() {
	bundlePublicationMu.Lock()
	defer bundlePublicationMu.Unlock()
	committedPolicy, appliedPolicy = "", ""
}
