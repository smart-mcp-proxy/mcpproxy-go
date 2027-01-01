package scanner

import (
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// The scanner-policy revision (Spec 137 FR-010). A config commit that changes
// which signature bundle may serve (path, signing, fetch) names the policy it
// commits before its first durable write; the bundle runtime names the policy
// it applied together with the bundle that resulted. While the two differ, no clean
// verdict can be bound to a write: HoldBundlePublication fails. Each
// step advances the serving generation, so a verdict started before it is out of
// date as well.
//
// Both are guarded by bundlePublicationMu and live as long as the process: a
// new process applies its configuration before it scans anything.
var (
	// committedPolicy is "" until a commit changes the policy.
	committedPolicy string
	appliedPolicy   string
	// policyCommitPending: a commit named its policy but is not durable yet.
	policyCommitPending bool
)

// ScannerPolicyDiffers reports whether b selects, verifies or fetches
// signature bundles differently from a.
func ScannerPolicyDiffers(a, b *config.SecurityConfig) bool {
	return policyFromConfig(a).Fingerprint != policyFromConfig(b).Fingerprint
}

// BeginPolicyCommit records that the policy of sec is being committed. Call it
// before the first durable write of the commit, and never while holding a
// publication. No verdict counts until settle is called, even when sec returns
// to the policy the scanner still runs: durable says whether the commit's
// writes are done; false puts the previous policy back in force.
func BeginPolicyCommit(sec *config.SecurityConfig) (settle func(durable bool)) {
	next := policyFromConfig(sec).Fingerprint
	bundlePublicationMu.Lock()
	defer bundlePublicationMu.Unlock()
	prev := committedPolicy
	committedPolicy, policyCommitPending = next, true
	servingGeneration++
	return func(durable bool) {
		bundlePublicationMu.Lock()
		defer bundlePublicationMu.Unlock()
		policyCommitPending = false
		if !durable {
			committedPolicy = prev
		}
	}
}

// ScannerPolicyApplied reports whether the scanner runs the last committed
// policy and no commit is changing it.
func ScannerPolicyApplied() bool {
	bundlePublicationMu.RLock()
	defer bundlePublicationMu.RUnlock()
	return policyAppliedLocked()
}

func policyAppliedLocked() bool {
	return !policyCommitPending && (committedPolicy == "" || committedPolicy == appliedPolicy)
}

// policySuperseded reports whether a commit replaced the policy, or may yet
// fail to put it in force: it is applied after the commit. Applying it
// late would not only serve the wrong bundle for a moment: an old trust epoch
// resets the stored anti-downgrade state.
func policySuperseded(fingerprint string) bool {
	bundlePublicationMu.RLock()
	defer bundlePublicationMu.RUnlock()
	return policyCommitPending || (committedPolicy != "" && committedPolicy != fingerprint)
}

func resetPolicyRevision() {
	bundlePublicationMu.Lock()
	defer bundlePublicationMu.Unlock()
	committedPolicy, appliedPolicy, policyCommitPending = "", "", false
}
