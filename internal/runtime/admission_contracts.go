package runtime

import (
	"fmt"
	"slices"
	"sort"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
)

// CheckAdmissionContracts verifies that every tool contract an automatic first
// admission of serverName would make callable is one the admitting scan
// analysed (Spec 137 FR-010). scanned maps the exact raw tool name to the
// hash.ToolAdmissionDigest of each contract scanned under it. A tool discovered
// or changed after the scan read the definitions fails with
// scanner.ErrAdmissionOutdated.
//
// The admission calls it once ahead of the commit and once inside it, where
// the caller holds the server's tool-approval lock.
func (r *Runtime) CheckAdmissionContracts(serverName string, scanned map[string][]string) error {
	if r.storageManager == nil {
		return fmt.Errorf("no tool approval storage to check the scan of %s against", serverName)
	}
	records, err := r.storageManager.ListToolApprovals(serverName)
	if err != nil {
		return fmt.Errorf("read tool approvals for %s: %w", serverName, err)
	}
	var unscanned []string
	for _, rec := range records {
		if !serverApprovalReachable(rec) {
			continue
		}
		digest := hash.ToolAdmissionDigest(rec.CurrentDescription, rec.CurrentSchema, rec.CurrentOutputSchema,
			safetyHintsFingerprint(rec.CurrentAnnotations))
		if !slices.Contains(scanned[rec.ToolName], digest) {
			unscanned = append(unscanned, rec.ToolName)
		}
	}
	if len(unscanned) > 0 {
		sort.Strings(unscanned)
		return fmt.Errorf("%w: server %q has %d tool definition(s) the scan did not analyse (first: %q)",
			scanner.ErrAdmissionOutdated, serverName, len(unscanned), unscanned[0])
	}
	return nil
}
