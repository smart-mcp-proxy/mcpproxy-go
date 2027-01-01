package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
)

// ErrAdmissionOutdated is returned when a clean scan no longer describes what
// its admission would release: a tool was discovered or changed since, or
// another signature bundle or scanner policy is active. The server stays quarantined; a new scan
// can admit it.
var ErrAdmissionOutdated = errors.New("the scan is out of date")

// AdmissionEvidence is what the in-process baseline scanner of one job
// established (Spec 137 FR-010). A job without it (external scanners only, a
// supply-chain pass, a job loaded from storage) never admits a server.
type AdmissionEvidence struct {
	// Verdict is the baseline verdict over the in-process findings alone,
	// before they are merged with other scanners' for display.
	Verdict string
	// Complete is false when a definition could not be read, a check failed,
	// the signature bundle was missing or degraded, or the input held a title.
	Complete bool
	// BundleDigest names the signature bundle the scan used.
	BundleDigest string
	// Generation is the ServingGeneration the scan started under. It moves
	// with the published bundle and with the scanner policy.
	Generation uint64
	// Contracts maps each analysed tool's exact raw name to the
	// hash.ToolAdmissionDigest of every contract analysed under it.
	Contracts map[string][]string
}

type admissionRescansKey struct{}

// WithAdmissionRescans marks a scan started with ctx as the nth in a row that
// replaces an out-of-date admission scan (ScanJob.AdmissionRescans).
func WithAdmissionRescans(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, admissionRescansKey{}, n)
}

// AdmissionRescansFrom returns the count WithAdmissionRescans stored, or 0.
func AdmissionRescansFrom(ctx context.Context) int {
	n, _ := ctx.Value(admissionRescansKey{}).(int)
	return n
}

// AdmissionContractChecker is implemented by the server unquarantiner: it
// fails with ErrAdmissionOutdated when the server has a reachable tool
// contract missing from scanned. See Runtime.CheckAdmissionContracts.
type AdmissionContractChecker interface {
	CheckAdmissionContracts(serverName string, scanned map[string][]string) error
}

// ApprovalCommitHolder is implemented by the server unquarantiner. Called from
// the save step of a server approval, it takes over release and calls it once
// that approval's durable writes are done or abandoned. false: no approval
// commit is running, the caller keeps release.
type ApprovalCommitHolder interface {
	HoldUntilApprovalCommitted(release func()) bool
}

// admissionContracts digests a scanned tools.json document. ok is false when
// any definition in it cannot be identified.
func admissionContracts(toolsJSON []byte) (contracts map[string][]string, ok bool) {
	var doc struct {
		Tools []struct {
			toolDef
			Annotations *config.ToolAnnotations `json:"annotations"`
		} `json:"tools"`
	}
	if json.Unmarshal(toolsJSON, &doc) != nil || len(doc.Tools) == 0 {
		return nil, false
	}
	contracts = make(map[string][]string, len(doc.Tools))
	for _, t := range doc.Tools {
		if t.Name == "" {
			return nil, false
		}
		hints := ""
		if a := t.Annotations; a != nil {
			hints = hash.SafetyHints(a.ReadOnlyHint, a.DestructiveHint, a.IdempotentHint, a.OpenWorldHint)
		}
		digest := hash.ToolAdmissionDigest(t.Description, schemaText(t.InputSchema), schemaText(t.OutputSchema), hints)
		if !slices.Contains(contracts[t.Name], digest) {
			contracts[t.Name] = append(contracts[t.Name], digest)
		}
	}
	return contracts, true
}

// schemaText returns an exported schema as the stored record holds it: a
// schema that was not JSON is exported as a JSON string of its text.
func schemaText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil && text != "" {
		return text
	}
	return string(raw)
}

// AdmitScannedServer is the automatic first admission of a quarantined server
// (spec 086 FR-011), decided by this completed job and nothing else: its
// in-process baseline must be clean and complete, and the approval commit,
// bound to the job's incarnation, re-checks under the approval lock that every
// tool it makes callable was analysed by the job. The signatures and the
// scanner policy the job ran under must still be the active, committed ones,
// and stay so until the commit's durable writes are done. The gates of an unforced
// ApproveServer apply on top.
func (s *Service) AdmitScannedServer(ctx context.Context, job *ScanJob) error {
	switch {
	case job == nil || job.DryRun || job.ScanPass != ScanPassSecurityScan || job.Status != ScanJobStatusCompleted:
		return fmt.Errorf("only a completed security scan can admit a server")
	case job.Admission == nil:
		return fmt.Errorf("scan %s has no result of the built-in tool scanner; it cannot admit server %q", job.ID, job.ServerName)
	case job.Admission.Verdict != "clean" || !job.Admission.Complete:
		return fmt.Errorf("the built-in tool scan of %q is not clean and complete (verdict %q, complete %t)", job.ServerName, job.Admission.Verdict, job.Admission.Complete)
	}
	checker, ok := s.unquarantiner.(AdmissionContractChecker)
	if !ok {
		return fmt.Errorf("admission by scan is not supported for server %q by this core", job.ServerName)
	}
	check := func() error {
		if degraded, reason := BundleCoverageDegraded(); degraded {
			return fmt.Errorf("signature coverage is degraded: %s", reason)
		}
		if CurrentBundleDigest() != job.Admission.BundleDigest {
			return fmt.Errorf("%w: another signature bundle is active", ErrAdmissionOutdated)
		}
		return checker.CheckAdmissionContracts(job.ServerName, job.Admission.Contracts)
	}
	checkHeld := func() (func(), error) {
		release, ok := HoldBundlePublication(job.Admission.Generation)
		if !ok {
			return nil, fmt.Errorf("%w: the signatures or the scanner policy changed since", ErrAdmissionOutdated)
		}
		if err := check(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
	release, err := checkHeld()
	if err != nil {
		return err
	}
	release()
	return s.approveServer(ctx, job.ServerName, false, config.ScanAutoApprovedBy, nil, nil, job.Incarnation, &admissionBinding{job: job, checkHeld: checkHeld})
}

// admissionBinding makes approveServer commit on the evidence of one job.
type admissionBinding struct {
	job *ScanJob
	// checkHeld runs inside the approval commit, before anything is saved. On
	// success the bundle publication is held until release is called.
	checkHeld func() (release func(), err error)
}
