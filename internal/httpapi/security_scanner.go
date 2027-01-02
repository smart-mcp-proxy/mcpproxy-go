package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolreview"
)

// SecurityController defines the interface for security scanner operations (Spec 039).
type SecurityController interface {
	ListScanners(ctx context.Context) ([]*scanner.ScannerPlugin, error)
	InstallScanner(ctx context.Context, id string) error
	RemoveScanner(ctx context.Context, id string) error
	ConfigureScanner(ctx context.Context, id string, env map[string]string, dockerImage string) error
	GetScannerStatus(ctx context.Context, id string) (*scanner.ScannerPlugin, error)

	StartScan(ctx context.Context, serverName string, dryRun bool, scannerIDs []string, sourceDir string) (*scanner.ScanJob, error)
	GetScanStatus(ctx context.Context, serverName string) (*scanner.ScanJob, error)
	GetScanStatusByPass(ctx context.Context, serverName string, pass int) (*scanner.ScanJob, error)
	GetScanReport(ctx context.Context, serverName string) (*scanner.AggregatedReport, error)
	CancelScan(ctx context.Context, serverName string) error

	ApproveServer(ctx context.Context, serverName string, force bool, approvedBy string) error
	RejectServer(ctx context.Context, serverName string) error
	CheckIntegrity(ctx context.Context, serverName string) (*scanner.IntegrityCheckResult, error)

	GetSecurityOverview(ctx context.Context) (*scanner.SecurityOverview, error)
	GetScanSummary(ctx context.Context, serverName string) *scanner.ScanSummary

	// DeepScanEnabled reports whether the opt-in deep-scan layer
	// (security.deep_scan.enabled, Spec 077 US3) is currently on. Used to warn
	// when a Docker-based scanner is enabled while the layer that would run it
	// is off (audit FIX 3b).
	DeepScanEnabled() bool

	// Batch scan operations
	ScanAll(ctx context.Context, servers []scanner.ServerStatus, scannerIDs []string) (*scanner.QueueProgress, error)
	GetQueueProgress() *scanner.QueueProgress
	CancelAllScans() error
	IsQueueRunning() bool

	// Scan history
	ListScanHistory(ctx context.Context) ([]scanner.ScanJobSummary, error)
	GetScanReportByJobID(ctx context.Context, jobID string) (*scanner.AggregatedReport, error)

	// TPA signature bundle (Spec 101): status, activation history and the
	// operator mutations (explicit rollback, unpin, reload, refresh).
	BundleStatus() scanner.BundleInfo
	BundleHistory() ([]scanner.TPABundleActivation, error)
	RollbackBundle(req scanner.BundleRollbackRequest) (scanner.BundleInfo, error)
	UnpinBundle() (scanner.BundleInfo, error)
	ReloadBundle() scanner.BundleInfo
	// RefreshBundle runs one joined refresh cycle (file leg then optional
	// fetch leg) and returns the resulting status (Spec 087 FR-004, B20).
	RefreshBundle(ctx context.Context) scanner.BundleInfo
}

// SetSecurityController configures the security scanner controller on the server.
// This must be called after NewServer and before serving requests
// to enable the /api/v1/security endpoints.
func (s *Server) SetSecurityController(ctrl SecurityController) {
	s.securityController = ctrl
}

// requireSecurity returns true if the security controller is available, writing a 501 error if not.
func (s *Server) requireSecurity(w http.ResponseWriter, r *http.Request) bool {
	if s.securityController == nil {
		s.writeError(w, r, http.StatusNotImplemented, "security scanner feature is not configured")
		return false
	}
	return true
}

// --- Scanner management handlers ---

func (s *Server) handleListScanners(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	scanners, err := s.securityController.ListScanners(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	// #1166 round 10 (P3): ConfiguredEnv holds the vendor API keys an operator
	// typed into the scanner config dialog. They went out in the clear here.
	s.writeSuccess(w, scanner.RedactScannersForAPI(scanners))
}

func (s *Server) handleInstallScanner(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}

	// Accept scanner ID from URL path (new /enable endpoint) or request body (legacy /install)
	id := chi.URLParam(r, "id")
	if id == "" {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.writeError(w, r, http.StatusBadRequest, "invalid request body")
			return
		}
		id = req.ID
	}
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, "scanner id is required")
		return
	}

	if err := s.securityController.InstallScanner(r.Context(), id); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]string{"status": "enabled", "id": id}
	// Audit FIX 3b: enabling a Docker-based (deep) scanner while the opt-in
	// deep-scan layer is off would otherwise be a silent no-op at scan time —
	// the scanner is enabled but never runs. Surface an explicit hint so both
	// the API caller and the CLI can tell the user what is still required.
	if !s.securityController.DeepScanEnabled() {
		if sc, err := s.securityController.GetScannerStatus(r.Context(), id); err == nil && sc != nil && !sc.InProcess {
			resp["hint"] = "scanner enabled, but it will not run until security.deep_scan.enabled=true — " +
				"Docker-based scanners belong to the opt-in deep-scan layer (see docs/features/tool-scanner.md)"
		}
	}
	s.writeSuccess(w, resp)
}

func (s *Server) handleRemoveScanner(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, "scanner id is required")
		return
	}

	if err := s.securityController.RemoveScanner(r.Context(), id); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSuccess(w, map[string]string{"status": "disabled", "id": id})
}

// stripRedactedScannerEnv removes every entry whose value is the API redaction
// sentinel, returning a fresh map plus whether anything was dropped. A nil or
// empty input yields a nil map, so the caller's "nothing to do" check is
// unchanged.
//
// It never mutates the caller's map: the decoded request body is not shared
// today, but the whole point of this guard is that a future caller must not be
// able to reintroduce the write by handing us a map it also uses.
func stripRedactedScannerEnv(env map[string]string) (map[string]string, bool) {
	if len(env) == 0 {
		return nil, false
	}
	out := make(map[string]string, len(env))
	dropped := false
	for k, v := range env {
		if v == scanner.RedactedEnvValue {
			dropped = true
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil, dropped
	}
	return out, dropped
}

func (s *Server) handleConfigureScanner(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, "scanner id is required")
		return
	}

	var req struct {
		Env         map[string]string `json:"env"`
		DockerImage string            `json:"docker_image,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid request body")
		return
	}
	// #1166 round 11: the read doors redact every literal env value to
	// scanner.RedactedEnvValue, so a client that GETs /security/scanners and
	// posts the document back would store the sentinel OVER the operator's real
	// API key — a silent credential destruction that leaves the scanner
	// authenticating as "***". The Web UI was taught to skip the sentinel, but
	// the server must not depend on a cooperating client; any API caller, CLI
	// or script can round-trip the redacted document. Drop those entries here.
	// ConfigureScanner MERGES into ConfiguredEnv, so an omitted key keeps its
	// stored value — which is exactly the semantics the sentinel means.
	env, droppedRedacted := stripRedactedScannerEnv(req.Env)
	if len(env) == 0 && req.DockerImage == "" {
		if droppedRedacted {
			s.writeError(w, r, http.StatusBadRequest,
				"env values must not be the redaction placeholder "+scanner.RedactedEnvValue+
					" — omit a key to keep its stored value")
			return
		}
		s.writeError(w, r, http.StatusBadRequest, "env map or docker_image is required")
		return
	}

	if err := s.securityController.ConfigureScanner(r.Context(), id, env, req.DockerImage); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSuccess(w, map[string]string{"status": "configured", "id": id})
}

func (s *Server) handleGetScannerStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, "scanner id is required")
		return
	}

	sc, err := s.securityController.GetScannerStatus(r.Context(), id)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, err.Error())
		return
	}
	// Same redaction as the list door — one scanner is not a lesser disclosure
	// than all of them (P3).
	s.writeSuccess(w, sc.RedactedForAPI())
}

// --- Scan operation handlers ---

func (s *Server) handleStartScan(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	var req struct {
		DryRun     bool     `json:"dry_run"`
		ScannerIDs []string `json:"scanner_ids"`
		SourceDir  string   `json:"source_dir"`
	}
	// Body is optional for simple scans
	_ = json.NewDecoder(r.Body).Decode(&req)

	job, err := s.securityController.StartScan(r.Context(), name, req.DryRun, req.ScannerIDs, req.SourceDir)
	if err != nil {
		if strings.Contains(err.Error(), "already in progress") || errors.Is(err, scanner.ErrServerDisabled) {
			s.writeError(w, r, http.StatusConflict, err.Error())
		} else if strings.Contains(err.Error(), "server is not configured") {
			// Spec 116 FR-014a: the committed view does not know the server.
			s.writeError(w, r, http.StatusNotFound, err.Error())
		} else {
			s.writeError(w, r, http.StatusInternalServerError, err.Error())
		}
		return
	}
	s.writeJSON(w, http.StatusAccepted, contracts.NewSuccessResponse(scanJobForCaller(r.Context(), job)))
}

func (s *Server) handleGetScanStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	job, err := s.securityController.GetScanStatus(r.Context(), name)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, err.Error())
		return
	}
	s.writeSuccess(w, scanJobForCaller(r.Context(), job))
}

// scanJobForCaller withholds text of the scanners and of the scanned source
// from a caller that is not an administrator (Spec 137 FR-020a). The report
// doors get it from the scanner service, which projects before it merges.
func scanJobForCaller(ctx context.Context, job *scanner.ScanJob) *scanner.ScanJob {
	if auth.IsScopedCaller(ctx) {
		return job.ForScopedReader()
	}
	return job
}

func (s *Server) handleGetScanReport(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	report, err := s.securityController.GetScanReport(r.Context(), name)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, err.Error())
		return
	}

	// Strip sarif_raw from response unless ?include_sarif=true (it can be 2MB+)
	if r.URL.Query().Get("include_sarif") != "true" {
		for i := range report.Reports {
			report.Reports[i].SarifRaw = nil
		}
	}

	s.writeSuccess(w, report)
}

func (s *Server) handleCancelScan(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	if err := s.securityController.CancelScan(r.Context(), name); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSuccess(w, map[string]string{"status": "cancelled", "server_name": name})
}

// --- Approval handlers ---

type securityApproveRequest struct {
	Force bool     `json:"force"`
	Block []string `json:"block,omitempty"`
	// ExpectedHashes binds the approval to the reviewed definitions (Spec
	// 117 PR-2, #1566): tool name -> the review's current_hash. Absent or
	// null is an unbound (legacy) request; {} binds to the empty snapshot.
	// Independent of ExpectedIncarnation: a request may carry both, and the
	// two refusals stay distinct (review_out_of_date vs server_replaced).
	ExpectedHashes map[string]string `json:"expected_hashes,omitempty" extensions:"x-nullable"`
	// ExpectedIncarnation binds the approval to the server the client
	// reviewed (Spec 116 FR-017): a remove and re-add since then is refused
	// with 409 server_replaced and the replacement stays quarantined.
	ExpectedIncarnation int64 `json:"expected_incarnation,omitempty"`
	// ExpectedInstructionsHash binds the approval to the reviewed upstream
	// instructions (Spec 146 FR-009): the current text is approved with the
	// server, and a text that changed since the review refuses the whole
	// approval with 409 review_out_of_date (stale.instructions "changed").
	// Ignored while the server's upstream_instructions is "off". Present but
	// empty is a mismatch, never "no binding".
	ExpectedInstructionsHash *string `json:"expected_instructions_hash,omitempty" extensions:"x-nullable"`
	// ApproveTitles is the Spec 137 FR-012 title intent: the tools whose
	// pending titles the client displayed in this confirmation. Only a bound
	// request (expected_hashes) may carry it. The titles are approved
	// together with the server; one target that cannot be approved refuses
	// the whole request. Absent or empty approves no title.
	ApproveTitles titleIntent `json:"approve_titles,omitempty"`
}

// titledSecurityApprover is the review-bound server approval with the title
// intent (scanner.Service implements it).
type titledSecurityApprover interface {
	ApproveServerReviewedWithTitlesAt(ctx context.Context, serverName string, force bool, approvedBy string, blocks []string, expected map[string]string, titles []string, expectedIncarnation int64) (int, error)
}

// reviewedSecurityApprover is the review-bound server approval of the
// security controller (scanner.Service implements it). It carries the
// expected incarnation too (0 = the incarnation current at the call).
type reviewedSecurityApprover interface {
	ApproveServerReviewedAt(ctx context.Context, serverName string, force bool, approvedBy string, blocks []string, expected map[string]string, expectedIncarnation int64) error
}

// handleSecurityApprove godoc
// @Summary Approve a server after security review
// @Description Saves the integrity baseline and optionally blocks selected tools atomically before unquarantining the server. With expected_hashes (tool name -> the review's current_hash; {} for an empty review) the approval is bound to the reviewed definitions: when a tool the approval would make reachable (pending, or approved and enabled, minus block) changed or appeared since the review, or a block target no longer exists, the response is 409 review_out_of_date, nothing is written and the server stays quarantined. Tools listed after the approval wait for review. With expected_instructions_hash (Spec 146) the current upstream instructions text is approved together with the server; when it changed since the review the response is 409 review_out_of_date with stale.instructions "changed" and nothing is written. The response adds instructions_pending and instructions_off. approve_titles (bound requests only, Spec 137) names the tools whose pending titles the client showed: they are approved in the same commit as the server and counted in titles_approved; a named tool that is missing, changed, blocked or has no pending title refuses the whole approval with 409 review_out_of_date.
// @Tags security
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Param body body securityApproveRequest false "Force approval and tool names to keep disabled"
// @Success 200 {object} contracts.SuccessResponse "Server approved"
// @Failure 400 {object} contracts.ErrorResponse "Invalid request or unknown tool block target"
// @Failure 422 {object} contracts.SkillsErrorResponse "instructions_unusable: expected_instructions_hash names a text that cannot be approved"
// @Failure 409 {object} SecurityApproveConflictResponse "Dangerous scan verdict requires force, approval failed, the review is out of date (error_code review_out_of_date, with stale_tools or, for expected_instructions_hash, stale.instructions and current_hash), or server_replaced (the server was removed or re-added since expected_incarnation)"
// @Failure 404 {object} contracts.ErrorResponse "Server not configured"
// @Router /api/v1/servers/{id}/security/approve [post]
func (s *Server) handleSecurityApprove(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	var req securityApproveRequest
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, approveToolsBodyMaxBytes)); err != nil {
			s.writeError(w, r, http.StatusBadRequest, "Invalid request body")
			return
		}
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			msg := "Invalid request body"
			if errors.Is(err, errTitleIntentEntry) {
				msg = err.Error()
			}
			s.writeError(w, r, http.StatusBadRequest, msg)
			return
		}
	}
	if bytes.Contains(bytes.ToLower(body), []byte(`"approve_titles"`)) {
		// The same strictness as tools/approve: a repeated field is
		// ambiguous, and a title is approved only on a bound request.
		if key, dup, err := jsonDuplicateKey(body); err != nil || dup {
			s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: duplicate or malformed field %q", key))
			return
		}
	}
	if len(req.ApproveTitles) > 0 {
		if req.ExpectedHashes == nil {
			s.writeError(w, r, http.StatusBadRequest, "approve_titles requires expected_hashes: only a review-bound approval can approve titles")
			return
		}
		if req.ExpectedIncarnation < 0 {
			s.writeError(w, r, http.StatusBadRequest, "expected_incarnation must not be negative")
			return
		}
		req.ApproveTitles = uniqueStrings(req.ApproveTitles)
	}

	if req.ExpectedInstructionsHash != nil {
		r = r.WithContext(scanner.WithExpectedInstructionsHash(r.Context(), *req.ExpectedInstructionsHash))
	}

	// Use "api" as the approver since we don't have user context in personal edition
	var approveErr error
	titlesApproved := -1
	if len(req.ApproveTitles) > 0 {
		titled, ok := s.securityController.(titledSecurityApprover)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, errTitleIntentUnsupported.Error())
			return
		}
		titlesApproved, approveErr = titled.ApproveServerReviewedWithTitlesAt(r.Context(), name, req.Force, "api", req.Block, req.ExpectedHashes, req.ApproveTitles, req.ExpectedIncarnation)
	} else if req.ExpectedHashes != nil {
		reviewed, ok := s.securityController.(reviewedSecurityApprover)
		if !ok {
			s.writeError(w, r, http.StatusServiceUnavailable, "Review-bound security approval is unavailable")
			return
		}
		approveErr = reviewed.ApproveServerReviewedAt(r.Context(), name, req.Force, "api", req.Block, req.ExpectedHashes, req.ExpectedIncarnation)
	} else if boundApprover, ok := s.securityController.(interface {
		ApproveServerAt(context.Context, string, bool, string, []string, int64) error
	}); ok {
		approveErr = boundApprover.ApproveServerAt(r.Context(), name, req.Force, "api", req.Block, req.ExpectedIncarnation)
	} else if len(req.Block) > 0 {
		blockApprover, ok := s.securityController.(interface {
			ApproveServerWithBlocks(context.Context, string, bool, string, []string) error
		})
		if !ok {
			s.writeError(w, r, http.StatusServiceUnavailable, "Security approval with tool blocks is unavailable")
			return
		}
		approveErr = blockApprover.ApproveServerWithBlocks(r.Context(), name, req.Force, "api", req.Block)
	} else {
		approveErr = s.securityController.ApproveServer(r.Context(), name, req.Force, "api")
	}
	if approveErr != nil {
		if s.writeStaleReview(w, r, approveErr) || s.writeStaleInstructions(w, r, approveErr) {
			return
		}
		if errors.Is(approveErr, internalRuntime.ErrInstructionsUnusable) {
			s.writeSkillsError(w, r, http.StatusUnprocessableEntity, "instructions_unusable", approveErr.Error())
			return
		}
		if errors.Is(approveErr, scanner.ErrToolApprovalBlockNotFound) || errors.Is(approveErr, internalRuntime.ErrTitleIntentInvalid) {
			s.writeError(w, r, http.StatusBadRequest, approveErr.Error())
			return
		}
		if errors.Is(approveErr, commitview.ErrServerReplaced) || errors.Is(approveErr, internalRuntime.ErrServerNotFound) ||
			errors.Is(approveErr, toolreview.ErrReviewNotRecorded) {
			// 409 server_replaced; 404 for a server that is not configured
			// (documented, review round 4).
			s.writeApprovalWriteError(w, r, approveErr, "Failed to approve server")
			return
		}
		s.writeError(w, r, http.StatusConflict, approveErr.Error())
		return
	}
	// UX-02: the server approval is done (status stays "approved" for
	// compatibility); the post-approval tool-approval state is reported
	// additively so a partial outcome — tools still pending or changed —
	// cannot masquerade as a complete approval.
	response := map[string]interface{}{"status": "approved", "server_name": name}
	if _, outcome, ok := s.toolApprovalOutcomeFor(name); ok {
		outcome.addTo(response)
	} else {
		response["outcome_unavailable"] = true
	}
	if titlesApproved >= 0 {
		response["titles_approved"] = titlesApproved
	}
	s.addInstructionsOutcome(response, name)
	s.writeSuccess(w, response)
}

// addInstructionsOutcome reports, after a server approval, whether the
// server's upstream instructions still wait for review and whether the
// review is switched off (Spec 146 contracts/rest-api.md).
func (s *Server) addInstructionsOutcome(response map[string]interface{}, name string) {
	ic, ok := s.controller.(InstructionsController)
	if !ok {
		return
	}
	v, err := ic.InstructionsView(name)
	if err != nil {
		return
	}
	pending := false
	if !v.Off && v.Record != nil {
		switch v.Record.Status {
		case storage.InstructionsStatusPending, storage.InstructionsStatusChanged, storage.InstructionsStatusChecking:
			pending = true
		}
	}
	response["instructions_pending"] = pending
	response["instructions_off"] = v.Off
}

func (s *Server) handleSecurityReject(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	if err := s.securityController.RejectServer(r.Context(), name); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSuccess(w, map[string]string{"status": "rejected", "server_name": name})
}

func (s *Server) handleCheckIntegrity(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	result, err := s.securityController.CheckIntegrity(r.Context(), name)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, err.Error())
		return
	}
	s.writeSuccess(w, result)
}

// --- Overview handler ---

func (s *Server) handleSecurityOverview(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	// #1166 round 10 (P4): DENIED to a non-admin caller, not filtered. The
	// overview is nothing but deployment-wide scan and finding counts —
	// scanned/unscanned server totals and severity tallies computed across the
	// whole inventory. There is no per-server breakdown to project through
	// canSeeServer, and the scalars themselves are the count oracle for exactly
	// what /servers now withholds. Same call as /stats/tokens and
	// /telemetry/payload; a scoped caller reads its own server's verdict from
	// /servers/{id}/scan/status, which the subtree gate already scopes.
	if !s.requireAdminRead(w, r, securityFleetDenialMessage) {
		return
	}
	overview, err := s.securityController.GetSecurityOverview(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSuccess(w, overview)
}

func (s *Server) handleGetScanFiles(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "server name is required")
		return
	}

	// Pagination: ?limit=100&offset=0&suspicious_only=true&pass=1
	limit := 100
	offset := 0
	suspiciousOnly := false
	pass := 0 // 0 = latest, 1 = security scan, 2 = supply chain
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	if r.URL.Query().Get("suspicious_only") == "true" {
		suspiciousOnly = true
	}
	if p := r.URL.Query().Get("pass"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && (parsed == 1 || parsed == 2) {
			pass = parsed
		}
	}

	// ?job_id= names one scan (a dry run is never the server's latest scan).
	// The job has one pass, so ?pass= does not apply.
	if jobID := r.URL.Query().Get("job_id"); jobID != "" {
		report, err := s.securityController.GetScanReportByJobID(r.Context(), jobID)
		if err != nil || report == nil || report.ServerName != name {
			s.writeError(w, r, http.StatusNotFound, "scan not found: "+jobID)
			return
		}
		job := &scanner.ScanJob{ScanContext: report.ScanContext}
		if auth.IsScopedCaller(r.Context()) {
			s.writeSuccess(w, scanTotalsOf(job))
			return
		}
		s.writeSuccess(w, buildFileTreePaginated(job, report, limit, offset, suspiciousOnly))
		return
	}

	// Get scan status for the requested pass (default: pass 1 for consistency with scan context header)
	if pass == 0 {
		pass = 1 // Default to Pass 1 (security scan) to match the scan context shown in the UI
	}
	job, err := s.securityController.GetScanStatusByPass(r.Context(), name, pass)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, err.Error())
		return
	}

	if auth.IsScopedCaller(r.Context()) {
		s.writeSuccess(w, scanTotalsOf(job))
		return
	}

	// Get report for finding locations
	report, _ := s.securityController.GetScanReport(r.Context(), name)

	// Build file tree with suspicious markers and pagination
	result := buildFileTreePaginated(job, report, limit, offset, suspiciousOnly)
	s.writeSuccess(w, result)
}

// fileTreeEntry represents a file in the scanned directory tree
type fileTreeEntry struct {
	Path       string   `json:"path"`
	Suspicious bool     `json:"suspicious"`
	Findings   []string `json:"findings,omitempty"` // Finding titles for this file
}

type fileTreeResponse struct {
	SourceMethod    string          `json:"source_method"`
	SourcePath      string          `json:"source_path"`
	DockerIsolation bool            `json:"docker_isolation"`
	TotalFiles      int             `json:"total_files"`
	TotalSizeBytes  int64           `json:"total_size_bytes"`
	SuspiciousCount int             `json:"suspicious_count"`
	Files           []fileTreeEntry `json:"files"`
	Offset          int             `json:"offset"`
	Limit           int             `json:"limit"`
	HasMore         bool            `json:"has_more"`
}

// scanTotals is the /scan/files answer for a caller that is not an
// administrator: file names are text the upstream controls (Spec 137 FR-020a).
type scanTotals struct {
	SourceMethod    string          `json:"source_method"`
	DockerIsolation bool            `json:"docker_isolation"`
	TotalFiles      int             `json:"total_files"`
	TotalSizeBytes  int64           `json:"total_size_bytes"`
	Files           []fileTreeEntry `json:"files"`
	FilesWithheld   bool            `json:"files_withheld"`
}

func scanTotalsOf(job *scanner.ScanJob) *scanTotals {
	out := &scanTotals{Files: []fileTreeEntry{}, FilesWithheld: true}
	if job != nil && job.ScanContext != nil {
		c := job.ScanContext
		out.SourceMethod, out.DockerIsolation = c.SourceMethod, c.DockerIsolation
		out.TotalFiles, out.TotalSizeBytes = c.TotalFiles, c.TotalSizeBytes
	}
	return out
}

func buildFileTreePaginated(job *scanner.ScanJob, report *scanner.AggregatedReport, limit, offset int, suspiciousOnly bool) *fileTreeResponse {
	resp := &fileTreeResponse{Limit: limit, Offset: offset}

	if job == nil || job.ScanContext == nil {
		return resp
	}

	ctx := job.ScanContext
	resp.SourceMethod = ctx.SourceMethod
	resp.SourcePath = ctx.SourcePath
	resp.DockerIsolation = ctx.DockerIsolation
	resp.TotalFiles = ctx.TotalFiles
	resp.TotalSizeBytes = ctx.TotalSizeBytes

	// Build location-to-findings lookup from report
	locationFindings := make(map[string][]string)
	if report != nil {
		for _, f := range report.Findings {
			// A result the scanner says is not a problem (#2217) does not
			// make a file suspicious.
			if f.Location != "" && !f.Informational {
				filePath := f.Location
				if idx := lastIndexByte(filePath, ':'); idx > 0 {
					filePath = filePath[:idx]
				}
				filePath = trimScanPrefix(filePath)
				locationFindings[filePath] = append(locationFindings[filePath], f.Title)
			}
		}
	}

	// Build all entries first (for counting), then paginate
	// Suspicious files always sorted first
	var suspiciousFiles []fileTreeEntry
	var normalFiles []fileTreeEntry

	for _, path := range ctx.ScannedFiles {
		normalized := trimScanPrefix(path)
		entry := fileTreeEntry{Path: path}
		if findings, ok := locationFindings[normalized]; ok {
			entry.Suspicious = true
			entry.Findings = findings
			suspiciousFiles = append(suspiciousFiles, entry)
		} else {
			normalFiles = append(normalFiles, entry)
		}
	}

	resp.SuspiciousCount = len(suspiciousFiles)

	// Combine: suspicious first, then normal
	var allFiles []fileTreeEntry
	if suspiciousOnly {
		allFiles = suspiciousFiles
	} else {
		allFiles = append(suspiciousFiles, normalFiles...)
	}

	// Apply pagination
	totalFiltered := len(allFiles)
	if offset >= totalFiltered {
		resp.HasMore = false
		return resp
	}

	end := offset + limit
	if end > totalFiltered {
		end = totalFiltered
	}
	resp.Files = allFiles[offset:end]
	resp.HasMore = end < totalFiltered

	return resp
}

func lastIndexByte(s string, c byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func trimScanPrefix(path string) string {
	prefixes := []string{"/scan/source/", "scan/source/", "/src/"}
	for _, p := range prefixes {
		if len(path) > len(p) && path[:len(p)] == p {
			return path[len(p):]
		}
	}
	return path
}

// --- Batch scan handlers ---

func (s *Server) handleScanAll(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}

	// Parse optional request body
	var req struct {
		ScannerIDs []string `json:"scanner_ids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	// Get server list from controller
	genericServers, err := s.controller.GetAllServers()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "failed to get server list: "+err.Error())
		return
	}

	// Build scanner.ServerStatus list
	var servers []scanner.ServerStatus
	for _, gs := range genericServers {
		name, _ := gs["name"].(string)
		if name == "" {
			continue
		}
		enabled := true
		if e, ok := gs["enabled"].(bool); ok {
			enabled = e
		}
		connected := false
		if c, ok := gs["connected"].(bool); ok {
			connected = c
		}
		protocol, _ := gs["protocol"].(string)
		servers = append(servers, scanner.ServerStatus{
			Name:      name,
			Enabled:   enabled,
			Connected: connected,
			Protocol:  protocol,
		})
	}

	progress, err := s.securityController.ScanAll(r.Context(), servers, req.ScannerIDs)
	if err != nil {
		s.writeError(w, r, http.StatusConflict, err.Error())
		return
	}
	s.writeJSON(w, http.StatusAccepted, contracts.NewSuccessResponse(progress))
}

func (s *Server) handleGetQueueProgress(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}

	// #1166 round 10 (P4): DENIED to a non-admin caller. QueueProgress.Items
	// carries a ServerName per queued server — the full inventory, live, on a
	// route that sits right beside the subtree gate — and the counters around
	// it (total/pending/running/completed/failed) are fleet-wide scalars that
	// cannot be re-derived from a filtered item list. Filtering the items alone
	// would leave those scalars as an exact count of what was hidden, so the
	// whole document is denied, as /stats/tokens and /security/overview are.
	if !s.requireAdminRead(w, r, securityFleetDenialMessage) {
		return
	}

	progress := s.securityController.GetQueueProgress()
	if progress == nil {
		s.writeSuccess(w, map[string]interface{}{
			"status":  "idle",
			"message": "no batch scan in progress or completed",
		})
		return
	}
	s.writeSuccess(w, progress)
}

func (s *Server) handleCancelAllScans(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}

	if err := s.securityController.CancelAllScans(); err != nil {
		s.writeError(w, r, http.StatusConflict, err.Error())
		return
	}
	s.writeSuccess(w, map[string]string{"status": "cancelled"})
}

// --- Scan history handlers ---

func (s *Server) handleListScanHistory(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}

	summaries, err := s.securityController.ListScanHistory(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	// Sort
	sortField := r.URL.Query().Get("sort")
	order := r.URL.Query().Get("order")
	if order == "" {
		order = "desc"
	}

	sort.Slice(summaries, func(i, j int) bool {
		var less bool
		switch sortField {
		case "server_name":
			less = summaries[i].ServerName < summaries[j].ServerName
		case "status":
			less = summaries[i].Status < summaries[j].Status
		case "findings_count":
			less = summaries[i].FindingsCount < summaries[j].FindingsCount
		case "risk_score":
			less = summaries[i].RiskScore < summaries[j].RiskScore
		default: // started_at
			less = summaries[i].StartedAt.Before(summaries[j].StartedAt)
		}
		if order == "desc" {
			return !less
		}
		return less
	})

	// #1166: each summary carries ServerName, so an unfiltered history is a
	// complete inventory enumeration on a route that is otherwise about scan
	// results. Rebuild rather than compact — `summaries` comes straight from
	// the controller.
	if auth.IsScopedCaller(r.Context()) {
		scoped := make([]scanner.ScanJobSummary, 0, len(summaries))
		for _, sum := range summaries {
			if canSeeServer(r.Context(), sum.ServerName) {
				scoped = append(scoped, sum)
			}
		}
		summaries = scoped
	}

	// Status filter
	if statusFilter := r.URL.Query().Get("status"); statusFilter != "" {
		filtered := summaries[:0]
		for _, s := range summaries {
			if s.Status == statusFilter {
				filtered = append(filtered, s)
			}
		}
		summaries = filtered
	}

	// Pagination
	limit := 50
	offset := 0
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l <= 200 {
		limit = l
	}
	if o, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && o >= 0 {
		offset = o
	}

	total := len(summaries)
	if offset >= len(summaries) {
		summaries = nil
	} else {
		end := offset + limit
		if end > len(summaries) {
			end = len(summaries)
		}
		summaries = summaries[offset:end]
	}

	s.writeSuccess(w, map[string]interface{}{
		"scans": summaries,
		"total": total,
	})
}

func (s *Server) handleGetScanReportByJobID(w http.ResponseWriter, r *http.Request) {
	if !s.requireSecurity(w, r) {
		return
	}
	// chi routes on RawPath, so the param arrives percent-encoded. Scan job IDs
	// embed the server name (scan-<serverName>-<ts>), and official-registry names
	// contain '/', so the slash reaches us as %2F and must be decoded before the
	// exact-match job lookup — otherwise the report page 404s for slash-named
	// servers even after the SPA route resolves (MCP-2123).
	jobID := decodePathParam(chi.URLParam(r, "jobId"))
	if jobID == "" {
		s.writeError(w, r, http.StatusBadRequest, "job ID is required")
		return
	}

	report, err := s.securityController.GetScanReportByJobID(r.Context(), jobID)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, err.Error())
		return
	}

	// #1166 round 10 (P4): this is the per-server scan report reached by JOB id
	// instead of by server name, so it walked around the /servers/{id} subtree
	// gate — a scoped token read another tenant's findings, scanned file paths
	// and risk score by guessing or reading a job id. Unlike the queue and the
	// overview this document IS per-server, so it is scoped rather than denied:
	// a caller entitled to the server still gets its report.
	//
	// The 404 is the same status and shape the unknown-job branch above returns,
	// so "not yours" and "no such job" are indistinguishable to the caller.
	if report != nil && !canSeeServer(r.Context(), report.ServerName) {
		s.writeError(w, r, http.StatusNotFound, "scan report not found: "+jobID)
		return
	}

	// Strip sarif_raw unless requested
	if r.URL.Query().Get("include_sarif") != "true" {
		for i := range report.Reports {
			report.Reports[i].SarifRaw = nil
		}
	}

	s.writeSuccess(w, report)
}
