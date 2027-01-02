package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"go.uber.org/zap"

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

// ErrIntegrityBaselineNotFound is the only storage error that permits first admission.
var ErrIntegrityBaselineNotFound = errors.New("integrity baseline not found")

// ScanAdmissionCommitter validates under the server approval lock before
// writing the tool marker. The returned release runs after the quarantine
// flip or on any error, before the approval lock is dropped.
type ScanAdmissionCommitter interface {
	CommitScanAdmissionAt(name string, inc int64, hold func() (func(), error), save func() error) error
}

type admissionRetryKey struct{}

// WithAdmissionRetry binds the retry to the scanned incarnation, including
// zero for a scan that ran before the first committed configuration.
func WithAdmissionRetry(ctx context.Context, job *ScanJob) context.Context {
	ctx = context.WithValue(ctx, admissionRetryKey{}, job.Incarnation)
	return WithAdmissionRescans(ctx, job.AdmissionRescans+1)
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
// tool it makes callable was analysed by the job. The gates of an unforced
// ApproveServer apply on top.
func (s *Service) AdmitScannedServer(ctx context.Context, job *ScanJob) error {
	switch {
	case job == nil || job.DryRun || job.ScanPass != ScanPassSecurityScan || job.Status != ScanJobStatusCompleted:
		return fmt.Errorf("only a completed security scan can admit a server")
	case job.ScanContext != nil && job.ScanContext.BundleDigest != "":
		return fmt.Errorf("a signature re-check cannot admit a server")
	case job.Admission == nil:
		return fmt.Errorf("scan %s has no result of the built-in tool scanner; it cannot admit server %q", job.ID, job.ServerName)
	case job.Admission.Verdict != "clean" || !job.Admission.Complete:
		return fmt.Errorf("the built-in tool scan of %q is not clean and complete (verdict %q, complete %t)", job.ServerName, job.Admission.Verdict, job.Admission.Complete)
	}
	checker, ok := s.unquarantiner.(AdmissionContractChecker)
	if !ok {
		return fmt.Errorf("admission by scan is not supported for server %q by this core", job.ServerName)
	}
	if err := checkAdmissionBundle(job.Admission.BundleDigest); err != nil {
		return err
	}
	if err := checker.CheckAdmissionContracts(job.ServerName, job.Admission.Contracts); err != nil {
		return err
	}
	// Checked again in the commit; here it saves the work in between.
	release, ok := HoldBundlePublication(job.Admission.Generation)
	if !ok {
		return fmt.Errorf("%w: the signatures or the scanner policy changed since", ErrAdmissionOutdated)
	}
	release()
	// Another scan can start or end between the verdict and the release (issue
	// #2604). The commit notices, and the verdict is read again.
	var err error
	for range maxAdmissionVerdictReads {
		binding := &admissionBinding{job: job, checker: checker, scanGen: s.scanStateGen(job.ServerName)}
		status := "not_scanned"
		if summary := s.scanSummary(job.ServerName); summary != nil {
			status = summary.Status
		}
		if status != "clean" {
			// A scan still running decides for itself when it completes.
			return fmt.Errorf("the latest scan of %q is not clean (%s)", job.ServerName, status)
		}
		err = s.approveServer(ctx, job.ServerName, false, config.ScanAutoApprovedBy, nil, nil, job.Incarnation, binding)
		if !errors.Is(err, errScanStateMoved) {
			return err
		}
	}
	return err
}

// maxAdmissionVerdictReads bounds the repeats: a clean scan is followed by at
// most one supply-chain pass, which starts and ends once.
const maxAdmissionVerdictReads = 4

// errScanStateMoved stops a release whose verdict was read before another scan
// of the server started or ended.
var errScanStateMoved = errors.New("another scan of the server started or ended")

type admissionBinding struct {
	job     *ScanJob
	checker AdmissionContractChecker
	// scanGen is the scanStateGen the verdict was read under.
	scanGen uint64
}

func checkAdmissionBundle(digest string) error {
	check, info := activeBundleSnapshot()
	if check == nil || info.CoverageDegraded || info.FullDigest == "" {
		return fmt.Errorf("signature coverage is unavailable or degraded: %s", info.DegradedReason)
	}
	if info.FullDigest != digest {
		return fmt.Errorf("%w: another signature bundle is active", ErrAdmissionOutdated)
	}
	return nil
}

// holdAdmission runs inside the config commit, after incarnation and trust
// checks. No Docker, network calls or scans under the publication hold.
func (s *Service) holdAdmission(a *admissionBinding) (func(), error) {
	job := a.job
	if err := s.requireFirstAdmission(job.ServerName); err != nil {
		return nil, err
	}
	if err := a.checker.CheckAdmissionContracts(job.ServerName, job.Admission.Contracts); err != nil {
		return nil, err
	}
	// A reload can itself publish a bundle. Always acquire policy first.
	// Avoid waiting on a reload while holding runtime locks.
	if !s.admissionPolicyMu.TryRLock() {
		return nil, fmt.Errorf("%w: scanner policy is changing", ErrAdmissionOutdated)
	}
	if err := checkAdmissionBundle(job.Admission.BundleDigest); err != nil {
		s.admissionPolicyMu.RUnlock()
		return nil, err
	}
	// The generation of the scan, not the current one: a policy committed or
	// applied since the scan started puts its verdict out of date.
	release, ok := HoldBundlePublication(job.Admission.Generation)
	if !ok {
		s.admissionPolicyMu.RUnlock()
		return nil, fmt.Errorf("%w: the signatures or the scanner policy changed since", ErrAdmissionOutdated)
	}
	// Asked last: an out-of-date scan is to be repeated, this one is not.
	if s.scanStateGen(job.ServerName) != a.scanGen {
		release()
		s.admissionPolicyMu.RUnlock()
		return nil, errScanStateMoved
	}
	return func() {
		release()
		s.admissionPolicyMu.RUnlock()
	}, nil
}

// scanStateGen counts the scans of a server that started or ended. It takes
// only the summary cache lock, so the config commit may ask: the summary itself
// needs the engine lock, which is held across Docker calls.
func (s *Service) scanStateGen(serverName string) uint64 {
	s.summaryCacheMu.RLock()
	defer s.summaryCacheMu.RUnlock()
	return s.summaryCacheGen[serverName]
}

// loggedBaselineErrs holds, per server name, the last baseline read error
// logged. Process-wide, like the one Service of a core.
var loggedBaselineErrs sync.Map

// requireFirstAdmission fails when name was approved before, or when that
// cannot be told. The second switches the automatic first scan and release off
// with no other trace, so it is logged: once per cause, since it is asked on
// every servers.changed.
func (s *Service) requireFirstAdmission(name string) error {
	if s.storage == nil {
		return errors.New("approval storage unavailable")
	}
	baseline, err := s.storage.GetIntegrityBaseline(name)
	if baseline == nil && errors.Is(err, ErrIntegrityBaselineNotFound) {
		loggedBaselineErrs.Delete(name)
		return nil
	}
	if err != nil {
		if last, seen := loggedBaselineErrs.Swap(name, err.Error()); !seen || last != err.Error() {
			s.logger.Warn("Cannot read whether this server was approved before; it gets no automatic first scan or release",
				zap.String("server", name), zap.Error(err))
		}
		return fmt.Errorf("read integrity baseline for %s: %w", name, err)
	}
	loggedBaselineErrs.Delete(name)
	return fmt.Errorf("cannot establish first admission for %s", name)
}
