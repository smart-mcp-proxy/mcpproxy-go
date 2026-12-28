package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 slice 3: REST /api/v1/policy (contracts/rest-api.md). Every write
// runs the runtime's SubmitPolicy / rollback / proposal operations, which
// check the base revision, authorise the caller (FR-033), classify the change
// (FR-031) and write one policy_change row per attempt. Admin-only routes are
// behind requireServerOp(ServerOpConfigWrite); the proposer routes resolve
// the caller here and let the runtime refuse what the caller may not do.

// PolicyAPI is the runtime behind the /policy routes.
type PolicyAPI interface {
	PolicySnapshot() *internalRuntime.PolicySnapshot
	PolicyHealth() internalRuntime.PolicyHealth
	DismissPolicyNotice(id string) (bool, error)
	CanProposePolicy(c internalRuntime.PolicyCaller) bool
	SubmitPolicy(ctx context.Context, s internalRuntime.PolicySubmission) (*internalRuntime.PolicyOutcome, error)
	ValidatePolicyCandidate(ctx context.Context, c internalRuntime.PolicyCaller, doc *policy.Document, ops []policy.RuleOp) (*internalRuntime.PolicyCandidateView, error)
	RollbackPolicy(ctx context.Context, c internalRuntime.PolicyCaller, door string, baseRev, to uint64) (*internalRuntime.PolicyOutcome, error)
	PolicyRevisions(limit int) ([]storage.PolicyRevision, error)
	PolicyRevision(id uint64) (*storage.PolicyRevision, *policy.Document, error)
	PolicyRevisionDiffOf(id uint64) (*internalRuntime.PolicyRevisionDiff, error)
	ListPolicyProposals(c internalRuntime.PolicyCaller, state string) ([]internalRuntime.PolicyProposalView, error)
	GetPolicyProposal(c internalRuntime.PolicyCaller, id string) (*internalRuntime.PolicyProposalView, error)
	ApprovePolicyProposal(ctx context.Context, c internalRuntime.PolicyCaller, door, id string, baseRev uint64) (*internalRuntime.PolicyOutcome, error)
	RejectPolicyProposal(ctx context.Context, c internalRuntime.PolicyCaller, door, id, reason string) (*internalRuntime.PolicyProposalView, error)
	RebasePolicyProposal(ctx context.Context, c internalRuntime.PolicyCaller, door, id string) (*internalRuntime.PolicyProposalView, error)
	PolicyMigrationPreview() (*policy.Document, []policy.Issue, error)
	RunPolicyMigration() (*internalRuntime.PolicySnapshot, error)
	RecordPolicyWriteRefusal(a internalRuntime.Actor, door string, cause error)
	RecordPolicyNoChange(a internalRuntime.Actor, door string)
	ExplainCandidate(ctx context.Context, subject profile.AccessSubject, tool string, cand *policy.Document) (*internalRuntime.AccessExplanation, error)
	SuggestPolicy(ctx context.Context, decisionID string) (*policy.Suggestion, error)
}

var _ PolicyAPI = (*internalRuntime.Runtime)(nil)

// SetPolicyService installs the runtime behind the /policy routes.
func (s *Server) SetPolicyService(p PolicyAPI) { s.policyService = p }

// policyBodyLimit caps a policy request body.
const policyBodyLimit = 2 << 20

func (s *Server) registerPolicyRoutes(r chi.Router) {
	r.Get("/policy", s.handleGetPolicy)
	r.Get("/policy/schema", s.handleGetPolicySchema)
	r.Post("/policy/validate", s.handlePolicyValidate) // read-only: applies nothing
	r.Post("/policy/diff", s.handlePolicyDiff)         // read-only: applies nothing
	// guarded: SubmitPolicy runs the binding guard before any commit.
	r.Put("/policy", s.policyWriteOp(auth.ServerOpConfigWrite, s.handlePutPolicy))
	r.Patch("/policy/rules", s.handlePatchPolicyRules) // guarded: SubmitPolicy
	r.Get("/policy/rules/{profile}/{id}", s.handleGetPolicyRule)
	r.Get("/policy/revisions", s.requireServerOp(auth.ServerOpConfigWrite, s.handleListPolicyRevisions))
	r.Get("/policy/revisions/{id}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleGetPolicyRevision))
	r.Get("/policy/revisions/{id}/diff", s.requireServerOp(auth.ServerOpConfigWrite, s.handleGetPolicyRevisionDiff))
	r.Post("/policy/rollback", s.policyWriteOp(auth.ServerOpConfigWrite, s.handlePolicyRollback)) // guarded: commit
	r.Post("/policy/explain", s.handlePolicyExplain)                                              // read-only
	r.Post("/policy/suggest", s.handlePolicySuggest)                                              // read-only: verifies candidates, writes nothing
	r.Get("/policy/proposals", s.handleListPolicyProposals)
	r.Get("/policy/proposals/{id}", s.handleGetPolicyProposal)
	r.Post("/policy/proposals/{id}/approve", s.policyWriteOp(auth.ServerOpConfigWrite, s.handleApprovePolicyProposal)) // guarded: commit
	r.Post("/policy/proposals/{id}/reject", s.policyWriteOp(auth.ServerOpConfigWrite, s.handleRejectPolicyProposal))
	r.Post("/policy/proposals/{id}/rebase", s.policyWriteOp(auth.ServerOpConfigWrite, s.handleRebasePolicyProposal))
	r.Post("/policy/notices/{id}/dismiss", s.requireServerOp(auth.ServerOpConfigWrite, s.handleDismissPolicyNotice))
	r.Post("/policy/migrate", s.policyWriteOp(auth.ServerOpConfigWrite, s.handlePolicyMigrate)) // guarded: commit
}

// ---- plumbing -----------------------------------------------------------

func (s *Server) policyAPI(w http.ResponseWriter, r *http.Request) PolicyAPI {
	if s.policyService == nil {
		s.writePolicyError(w, r, internalRuntime.ErrPolicyUnavailable)
		return nil
	}
	return s.policyService
}

// ScopedExplain is a scoped caller's explain: about its own credential (its
// token permissions and servers apply) AND about the profile in force for
// this request (a session selection or /mcp/p/<profile> narrows the base
// binding). A browser-login grant has no stored credential to evaluate, so
// only the profile counts. nil means the caller cannot see the tool, and the
// door answers as for one that does not exist; so do tools held for approval
// or on a server that is not usable, which agents are not shown.
func ScopedExplain(ctx context.Context, explain func(context.Context, ExplainRequest) (*internalRuntime.AccessExplanation, error), ac *auth.AuthContext, effectiveProfile, tool string) *internalRuntime.AccessExplanation {
	if ac == nil {
		return nil
	}
	run := func(q ExplainRequest) *internalRuntime.AccessExplanation {
		out, err := explain(ctx, q)
		if err != nil || out == nil {
			return nil
		}
		for _, st := range out.Steps {
			if st.Status == profile.AccessStepFail &&
				(st.Step == profile.StepToolApproval || st.Step == profile.StepServerState) {
				return nil // held or unusable: agents are not shown it
			}
		}
		return out
	}
	var cred *internalRuntime.AccessExplanation
	hasCred := false
	switch {
	case ac.GrantID != "":
	case ac.ClientID != "" && clientRoutesSupported:
		hasCred, cred = true, run(ExplainRequest{Client: ac.ClientID, Tool: tool})
	case ac.AgentName != "" && ac.ClientID == "":
		hasCred, cred = true, run(ExplainRequest{Token: ac.AgentName, Tool: tool})
	}
	if hasCred && cred == nil {
		return nil
	}
	if effectiveProfile == "" || (cred != nil && cred.Profile.Name == effectiveProfile) {
		if cred == nil || cred.Verdict == profile.ExplainVerdictHidden {
			return nil
		}
		return cred
	}
	// The request runs under another profile than the credential's base
	// (a session selection, /mcp/p/<profile>): that profile decides, and the
	// credential's own refusals (its state, its permissions) still apply.
	// The credential itself is evaluated under that profile when it has one,
	// so a rule reading the caller's identity decides as at dispatch.
	q := ExplainRequest{Profile: effectiveProfile, Tool: tool}
	switch {
	case ac.GrantID != "":
	case ac.ClientID != "" && clientRoutesSupported:
		q = ExplainRequest{Client: ac.ClientID, AsProfile: effectiveProfile, Tool: tool}
	case ac.AgentName != "" && ac.ClientID == "":
		q = ExplainRequest{Token: ac.AgentName, AsProfile: effectiveProfile, Tool: tool}
	}
	prof := run(q)
	if prof == nil || prof.Verdict == profile.ExplainVerdictHidden {
		return nil
	}
	if cred != nil && cred.Verdict != profile.ExplainVerdictAllowed && !profileDriven(cred.FirstFailure) {
		if cred.Verdict == profile.ExplainVerdictHidden {
			return nil
		}
		return cred
	}
	return prof
}

// profileDriven is a failing step the request's profile decides, not the
// credential.
func profileDriven(step profile.ExplainStep) bool {
	switch step {
	case profile.StepProfile, profile.StepServerInScope, profile.StepToolRule, profile.StepTierCap:
		return true
	}
	return false
}

// callerSeesServer is the request credential's server visibility (Spec 118:
// grant ∩ pin reach); no credential sees nothing.
func callerSeesServer(r *http.Request) func(string) bool {
	ac := auth.AuthContextFromContext(r.Context())
	return func(server string) bool { return ac != nil && ac.CanAccessServer(server) }
}

// policyCaller resolves who calls: an administrator (config write), else a
// scoped caller whose effective profile is its bound pin.
func policyCaller(r *http.Request) internalRuntime.PolicyCaller {
	ac := auth.AuthContextFromContext(r.Context())
	c := internalRuntime.PolicyCaller{Actor: actorFromRequest(r)}
	if auth.AuthorizeServerOp(ac, auth.ServerOpConfigWrite) {
		c.Admin = true
		return c
	}
	if ac != nil && !ac.Anonymous {
		c.Profile = ac.ProfilePin
	}
	return c
}

func (s *Server) writePolicyError(w http.ResponseWriter, r *http.Request, err error) {
	status, body := PolicyErrorBody(err)
	if status == http.StatusInternalServerError {
		s.getRequestLogger(r).Errorw("policy operation failed", "error", err)
	}
	body["success"] = false
	if id := reqcontext.GetRequestID(r.Context()); id != "" {
		body["request_id"] = id
	}
	s.writeJSON(w, status, body)
}

func policyBadRequest(msg string) error {
	return &requestError{status: http.StatusBadRequest, msg: msg}
}

// policyGateClosed answers 403 when read_only_mode or disable_management is
// set, with the messages the other management doors use.
func (s *Server) policyGateClosed(w http.ResponseWriter, r *http.Request) bool {
	cfg, err := s.controller.GetConfig()
	if err != nil || cfg == nil {
		return false
	}
	switch {
	case cfg.ReadOnlyMode:
		s.recordPolicyRefusal(r, errors.New("operation not allowed in read-only mode"))
		s.writeError(w, r, http.StatusForbidden, "Operation not allowed in read-only mode")
		return true
	case cfg.DisableManagement:
		s.recordPolicyRefusal(r, errors.New("server management is disabled for security"))
		s.writeError(w, r, http.StatusForbidden, "Server management is disabled for security")
		return true
	}
	return false
}

// policyWriteOp is requireServerOp for a policy write: a caller refused
// for lack of the operation still leaves its policy_change row (FR-024).
func (s *Server) policyWriteOp(op string, next http.HandlerFunc) http.HandlerFunc {
	guarded := s.requireServerOp(op, next)
	return func(w http.ResponseWriter, r *http.Request) {
		if !auth.AuthorizeServerOp(auth.AuthContextFromContext(r.Context()), op) {
			s.recordPolicyRefusal(r, errors.New("operation requires admin access"))
		}
		guarded(w, r)
	}
}

// refusePolicyWrite answers a write attempt the door refused before the
// runtime saw it, and records its policy_change row (FR-024).
func (s *Server) refusePolicyWrite(w http.ResponseWriter, r *http.Request, err error) {
	s.recordPolicyRefusal(r, err)
	s.writePolicyError(w, r, err)
}

func (s *Server) recordPolicyRefusal(r *http.Request, err error) {
	if s.policyService == nil {
		return
	}
	c := policyCaller(r)
	s.policyService.RecordPolicyWriteRefusal(c.Actor, internalRuntime.PolicyDoorFor(c.Actor), err)
}

// policyIfMatch reads the mandatory base revision (FR-030).
func policyIfMatch(r *http.Request) (uint64, error) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		return 0, &requestError{status: http.StatusPreconditionRequired, msg: "If-Match with the base revision is required"}
	}
	raw = strings.TrimPrefix(raw, "W/")
	raw = strings.Trim(raw, `"`)
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, policyBadRequest("If-Match must be a revision number")
	}
	return n, nil
}

// policyCandidateBody is the JSON body of the candidate routes.
type policyCandidateBody struct {
	Document   json.RawMessage `json:"document,omitempty"`
	Ops        []policy.RuleOp `json:"ops,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	DecisionID string          `json:"decision_id,omitempty"`
}

// readPolicyCandidate decodes a JSON {document|ops} body or a YAML document.
func readPolicyCandidate(r *http.Request) (*policy.Document, *policyCandidateBody, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, policyBodyLimit+1))
	if err != nil {
		return nil, nil, policyBadRequest("cannot read the request body")
	}
	if len(data) > policyBodyLimit {
		return nil, nil, &requestError{status: http.StatusRequestEntityTooLarge, msg: "request body too large"}
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/yaml" || ct == "application/x-yaml" || ct == "text/yaml" {
		doc, issues := policy.Parse(data)
		if len(issues) > 0 || doc == nil {
			return nil, nil, &internalRuntime.PolicyInvalidError{Errors: issues}
		}
		return doc, &policyCandidateBody{}, nil
	}
	body := &policyCandidateBody{}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(body); err != nil {
		return nil, nil, policyBadRequest("invalid JSON body: " + err.Error())
	}
	var doc *policy.Document
	if len(body.Document) > 0 && string(body.Document) != "null" {
		d, issues := policy.Parse(body.Document)
		if len(issues) > 0 || d == nil {
			return nil, nil, &internalRuntime.PolicyInvalidError{Errors: issues}
		}
		doc = d
	}
	return doc, body, nil
}

func pathUint(r *http.Request, key string) (uint64, error) {
	n, err := strconv.ParseUint(chi.URLParam(r, key), 10, 64)
	if err != nil {
		return 0, policyBadRequest(key + " must be a revision number")
	}
	return n, nil
}

// writePolicyOutcome answers an applied write (200) or a proposal (202).
func (s *Server) writePolicyOutcome(w http.ResponseWriter, out *internalRuntime.PolicyOutcome) {
	if out.Proposal != nil && out.Revision == nil {
		s.writeJSON(w, http.StatusAccepted, contracts.NewSuccessResponse(map[string]any{"proposal": out.Proposal}))
		return
	}
	data := map[string]any{"label": out.Label, "warnings": issuesOrEmpty(out.Warnings)}
	if out.Proposal != nil {
		data["proposal"] = out.Proposal // an approval: the proposal it applied
	}
	if out.Revision != nil {
		data["revision"] = out.Revision
	}
	if out.NoChange {
		data["no_change"] = true
		data["revision"] = nil
	}
	s.writeSuccess(w, data)
}

// ---- reads ----------------------------------------------------------------

// PolicyDocumentData is GET /policy for an administrator.
type PolicyDocumentData struct {
	Revision uint64                       `json:"revision"`
	Hash     string                       `json:"hash,omitempty"`
	Document *policy.Document             `json:"document,omitempty"`
	YAML     string                       `json:"yaml,omitempty"`
	Health   internalRuntime.PolicyHealth `json:"health" swaggertype:"object"`
}

// PolicyEffectiveData is GET /policy?view=effective: the caller's own profile.
type PolicyEffectiveData struct {
	Revision uint64          `json:"revision"`
	Profile  string          `json:"profile"`
	Rules    *policy.Profile `json:"rules,omitempty"`
}

// handleGetPolicy godoc
// @Summary Read the policy document
// @Description Administrators get {revision, document, yaml, health}; ?revision=N returns a kept revision. Scoped callers get view=effective only: their own profile.
// @Tags policy
// @Produce json
// @Param view query string false "effective or full (full: administrators)"
// @Param revision query integer false "A kept revision (administrators)"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=PolicyDocumentData} "The document"
// @Failure 403 {object} contracts.ErrorResponse "Agent tokens cannot read the full policy"
// @Failure 404 {object} contracts.ErrorResponse "revision_not_kept"
// @Router /api/v1/policy [get]
func (s *Server) handleGetPolicy(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	c := policyCaller(r)
	view := r.URL.Query().Get("view")
	if view == "" {
		view = "full"
		if !c.Admin {
			view = "effective"
		}
	}
	snap := api.PolicySnapshot()
	switch {
	case view != "full" && view != "effective":
		s.writePolicyError(w, r, policyBadRequest("view must be effective or full"))
		return
	case view == "full" && !c.Admin:
		s.writeError(w, r, http.StatusForbidden, "Agent tokens cannot read the full policy; use view=effective")
		return
	case view == "effective":
		rev := uint64(0)
		if snap != nil {
			rev = snap.Revision
		}
		data := PolicyEffectiveData{Revision: rev, Profile: c.Profile}
		if snap != nil && snap.Document != nil && c.Profile != "" {
			if p, ok := snap.Document.Profiles[c.Profile]; ok {
				if !c.Admin {
					p = policy.ProfileVisibleTo(p, callerSeesServer(r))
				}
				data.Rules = &p
			}
		}
		s.writeSuccess(w, data)
		return
	}
	data := PolicyDocumentData{Health: api.PolicyHealth()}
	doc := (*policy.Document)(nil)
	if raw := r.URL.Query().Get("revision"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			s.writePolicyError(w, r, policyBadRequest("revision must be a number"))
			return
		}
		rev, d, err := api.PolicyRevision(n)
		if err != nil {
			s.writePolicyError(w, r, err)
			return
		}
		data.Revision, data.Hash, doc = rev.ID, rev.Hash, d
	} else if snap != nil {
		data.Revision, data.Hash, doc = snap.Revision, snap.Hash, snap.Document
	}
	if doc != nil {
		data.Document = doc
		if y, err := policy.CanonicalYAML(doc); err == nil {
			data.YAML = string(y)
		}
	}
	s.writeSuccess(w, data)
}

// handleDismissPolicyNotice godoc
// @Summary Dismiss a one-time policy notice
// @Description Administrators only. Idempotent: dismissing a dismissed notice succeeds. An id that was never recorded is 404. Notice ids: policy_migration.
// @Tags policy
// @Produce json
// @Param id path string true "Notice id"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{id, dismissed}"
// @Failure 403 {object} contracts.ErrorResponse "Agent tokens cannot dismiss notices"
// @Failure 404 {object} contracts.ErrorResponse "Unknown notice"
// @Router /api/v1/policy/notices/{id}/dismiss [post]
func (s *Server) handleDismissPolicyNotice(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	id := chi.URLParam(r, "id")
	found, err := api.DismissPolicyNotice(id)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	if !found {
		s.writeError(w, r, http.StatusNotFound, "unknown notice")
		return
	}
	s.writeSuccess(w, map[string]any{"id": id, "dismissed": true})
}

// handleGetPolicySchema godoc
// @Summary JSON Schema of mcpproxy.policy/v1
// @Tags policy
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} object "The JSON Schema"
// @Router /api/v1/policy/schema [get]
func (s *Server) handleGetPolicySchema(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/schema+json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(policy.Schema())
}

// handlePolicyValidate godoc
// @Summary Validate a candidate policy
// @Description Administrators send a document or rule ops; a proposer (capabilities.policy: propose) sends ops on its own profile only. Applies nothing.
// @Tags policy
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{valid, errors, warnings, requires}"
// @Failure 403 {object} contracts.ErrorResponse "policy_forbidden"
// @Router /api/v1/policy/validate [post]
func (s *Server) handlePolicyValidate(w http.ResponseWriter, r *http.Request) {
	v, ok := s.policyCandidateView(w, r)
	if !ok {
		return
	}
	s.writeSuccess(w, map[string]any{"valid": v.Valid, "errors": issuesOrEmpty(v.Errors), "warnings": issuesOrEmpty(v.Warnings), "requires": v.Requires})
}

// handlePolicyDiff godoc
// @Summary Diff a candidate policy against the head
// @Description {base_revision, summary, changes, label, guard_changed}. For a proposer, changes lists only the rules its ops name.
// @Tags policy
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "The diff"
// @Failure 403 {object} contracts.ErrorResponse "policy_forbidden"
// @Router /api/v1/policy/diff [post]
func (s *Server) handlePolicyDiff(w http.ResponseWriter, r *http.Request) {
	v, ok := s.policyCandidateView(w, r)
	if !ok {
		return
	}
	s.writeSuccess(w, v)
}

func (s *Server) policyCandidateView(w http.ResponseWriter, r *http.Request) (*internalRuntime.PolicyCandidateView, bool) {
	api := s.policyAPI(w, r)
	if api == nil {
		return nil, false
	}
	c := policyCaller(r)
	if !c.Admin && !api.CanProposePolicy(c) {
		s.writePolicyError(w, r, &internalRuntime.PolicyForbiddenError{Reason: "Agent tokens cannot change the policy unless their profile sets capabilities.policy: propose"})
		return nil, false
	}
	doc, body, err := readPolicyCandidate(r)
	if err != nil {
		s.writePolicyError(w, r, err)
		return nil, false
	}
	if doc != nil && !c.Admin {
		s.writePolicyError(w, r, &internalRuntime.PolicyForbiddenError{Reason: "a scoped caller may send only rule operations on its own profile"})
		return nil, false
	}
	v, err := api.ValidatePolicyCandidate(r.Context(), c, doc, body.Ops)
	if err != nil {
		s.writePolicyError(w, r, err)
		return nil, false
	}
	return v, true
}

// ---- writes ---------------------------------------------------------------

// handlePutPolicy godoc
// @Summary Replace the policy document
// @Description If-Match carries the base revision (428 without, 409 when not the head). Body: {"document": {...}} or application/yaml. Applied → 200 {revision, label}; a narrowing or widening admin write applies.
// @Tags policy
// @Accept json
// @Produce json
// @Param If-Match header string true "Base revision"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{revision, label}"
// @Failure 409 {object} contracts.ErrorResponse "revision_conflict"
// @Failure 422 {object} contracts.ErrorResponse "policy_invalid"
// @Failure 428 {object} contracts.ErrorResponse "precondition_required"
// @Router /api/v1/policy [put]
func (s *Server) handlePutPolicy(w http.ResponseWriter, r *http.Request) {
	s.submitPolicy(w, r, true)
}

// handlePatchPolicyRules godoc
// @Summary Add, replace or remove rules
// @Description {ops:[{op,profile,id,rule}], reason?, decision_id?} with If-Match. Administrators: applies. A proposer (own profile only): narrowing applies, widening → 202 with the proposal.
// @Tags policy
// @Accept json
// @Produce json
// @Param If-Match header string true "Base revision"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{revision, label}"
// @Success 202 {object} contracts.APIResponse "{proposal}"
// @Failure 403 {object} contracts.ErrorResponse "policy_forbidden"
// @Failure 409 {object} contracts.ErrorResponse "revision_conflict"
// @Failure 422 {object} contracts.ErrorResponse "policy_invalid"
// @Failure 428 {object} contracts.ErrorResponse "precondition_required"
// @Router /api/v1/policy/rules [patch]
func (s *Server) handlePatchPolicyRules(w http.ResponseWriter, r *http.Request) {
	s.submitPolicy(w, r, false)
}

func (s *Server) submitPolicy(w http.ResponseWriter, r *http.Request, wholeDocument bool) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	c := policyCaller(r)
	if !c.Admin && !api.CanProposePolicy(c) {
		s.refusePolicyWrite(w, r, &internalRuntime.PolicyForbiddenError{Reason: "Agent tokens cannot change the policy unless their profile sets capabilities.policy: propose"})
		return
	}
	if s.policyGateClosed(w, r) {
		return
	}
	base, err := policyIfMatch(r)
	if err != nil {
		s.refusePolicyWrite(w, r, err)
		return
	}
	doc, body, err := readPolicyCandidate(r)
	if err != nil {
		s.refusePolicyWrite(w, r, err)
		return
	}
	switch {
	case wholeDocument && doc == nil:
		s.refusePolicyWrite(w, r, policyBadRequest("PUT /policy needs a document"))
		return
	case !wholeDocument && (doc != nil || len(body.Ops) == 0):
		s.refusePolicyWrite(w, r, policyBadRequest("PATCH /policy/rules needs ops and no document"))
		return
	}
	out, err := api.SubmitPolicy(r.Context(), internalRuntime.PolicySubmission{
		Caller: c, Door: internalRuntime.PolicyDoorFor(c.Actor), Base: base,
		Document: doc, Ops: body.Ops, Reason: body.Reason, DecisionID: body.DecisionID,
	})
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writePolicyOutcome(w, out)
}

// PolicyRuleData is GET /policy/rules/{profile}/{id}.
type PolicyRuleData struct {
	Rule  policy.Rule `json:"rule"`
	YAML  string      `json:"yaml"`
	Lines struct {
		Start int `json:"start"`
		End   int `json:"end"`
	} `json:"lines"`
	Revision uint64 `json:"revision"`
	Current  bool   `json:"current"`
}

// handleGetPolicyRule godoc
// @Summary One rule with its source lines
// @Description Administrators: any profile. A scoped caller: its own profile only (uniform 404 otherwise). ?revision=N reads a kept revision.
// @Tags policy
// @Produce json
// @Param profile path string true "Profile"
// @Param id path string true "Rule id"
// @Param revision query integer false "A kept revision"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=PolicyRuleData} "The rule"
// @Failure 404 {object} contracts.ErrorResponse "rule not found, or revision_not_kept"
// @Router /api/v1/policy/rules/{profile}/{id} [get]
func (s *Server) handleGetPolicyRule(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	c := policyCaller(r)
	profileName, id := chi.URLParam(r, "profile"), chi.URLParam(r, "id")
	notFound := func() { s.writeError(w, r, http.StatusNotFound, "rule not found") }
	if !c.Admin && (c.Profile == "" || c.Profile != profileName) {
		notFound()
		return
	}
	snap := api.PolicySnapshot()
	var doc *policy.Document
	var rev uint64
	if raw := r.URL.Query().Get("revision"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			s.writePolicyError(w, r, policyBadRequest("revision must be a number"))
			return
		}
		rr, d, err := api.PolicyRevision(n)
		if err != nil {
			s.writePolicyError(w, r, err)
			return
		}
		doc, rev = d, rr.ID
	} else if snap != nil {
		doc, rev = snap.Document, snap.Revision
	}
	if doc == nil {
		notFound()
		return
	}
	p, ok := doc.Profiles[profileName]
	if !ok {
		notFound()
		return
	}
	var found *policy.Rule
	if p.Rules != nil {
		for i := range *p.Rules {
			if (*p.Rules)[i].ID == id {
				found = &(*p.Rules)[i]
				break
			}
		}
	}
	if found == nil || (!c.Admin && !policy.RuleVisibleTo(*found, callerSeesServer(r))) {
		notFound()
		return
	}
	src, err := policy.CanonicalYAML(doc)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	// current: the rule reads the same at the head (a refusal's rule
	// reference from an older revision is still the rule in force).
	data := PolicyRuleData{Rule: *found, Revision: rev, Current: snap != nil && (rev == snap.Revision || ruleUnchangedAtHead(snap.Document, profileName, *found))}
	if start, end, ok := policy.RuleLines(src, profileName, id); ok {
		data.Lines.Start, data.Lines.End = start, end
		lines := strings.Split(string(src), "\n")
		if start >= 1 && end <= len(lines) && start <= end {
			data.YAML = strings.Join(lines[start-1:end], "\n") + "\n"
		}
	}
	s.writeSuccess(w, data)
}

// handleListPolicyRevisions godoc
// @Summary Policy revisions, newest first
// @Tags policy
// @Produce json
// @Param limit query integer false "At most this many (default 50)"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{revisions}"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Router /api/v1/policy/revisions [get]
func (s *Server) handleListPolicyRevisions(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			s.writePolicyError(w, r, policyBadRequest("limit must be a positive number"))
			return
		}
		limit = n
	}
	revs, err := api.PolicyRevisions(limit)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	if revs == nil {
		revs = []storage.PolicyRevision{}
	}
	s.writeSuccess(w, map[string]any{"revisions": revs})
}

// handleGetPolicyRevision godoc
// @Summary One policy revision with its document
// @Tags policy
// @Produce json
// @Param id path integer true "Revision"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{revision, document}"
// @Failure 404 {object} contracts.ErrorResponse "revision_not_kept"
// @Router /api/v1/policy/revisions/{id} [get]
func (s *Server) handleGetPolicyRevision(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	id, err := pathUint(r, "id")
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	rev, doc, err := api.PolicyRevision(id)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writeSuccess(w, map[string]any{"revision": rev, "document": doc})
}

// handleGetPolicyRevisionDiff godoc
// @Summary Diff of a revision against its base
// @Description When the base is no longer kept: base_kept false and the summary stored with the revision.
// @Tags policy
// @Produce json
// @Param id path integer true "Revision"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "The diff"
// @Failure 404 {object} contracts.ErrorResponse "revision_not_kept"
// @Router /api/v1/policy/revisions/{id}/diff [get]
func (s *Server) handleGetPolicyRevisionDiff(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	id, err := pathUint(r, "id")
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	d, err := api.PolicyRevisionDiffOf(id)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writeSuccess(w, d)
}

// PolicyRollbackRequest is the body of POST /policy/rollback.
type PolicyRollbackRequest struct {
	To uint64 `json:"to"`
}

// handlePolicyRollback godoc
// @Summary Roll the policy back to a kept revision
// @Description Makes a new revision (source rollback) with that revision's document. If-Match = the head.
// @Tags policy
// @Accept json
// @Produce json
// @Param If-Match header string true "Base revision"
// @Param body body PolicyRollbackRequest true "to"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{revision, label}"
// @Failure 404 {object} contracts.ErrorResponse "revision_not_kept"
// @Failure 409 {object} contracts.ErrorResponse "revision_conflict"
// @Router /api/v1/policy/rollback [post]
func (s *Server) handlePolicyRollback(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil || s.policyGateClosed(w, r) {
		return
	}
	base, err := policyIfMatch(r)
	if err != nil {
		s.refusePolicyWrite(w, r, err)
		return
	}
	var req PolicyRollbackRequest
	r.Body = http.MaxBytesReader(w, r.Body, policyBodyLimit)
	if err := decodeProfileBody(r, &req); err != nil || req.To == 0 {
		s.refusePolicyWrite(w, r, policyBadRequest("body must be {\"to\": <revision>}"))
		return
	}
	c := policyCaller(r)
	out, err := api.RollbackPolicy(r.Context(), c, internalRuntime.PolicyDoorFor(c.Actor), base, req.To)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writePolicyOutcome(w, out)
}

// PolicyExplainRequest is the body of POST /policy/explain.
type PolicyExplainRequest struct {
	Subject string `json:"subject,omitempty"`
	Tool    string `json:"tool"`
	// Document, administrators only: explain as if this candidate were in
	// force. Nothing is written.
	Document *policy.Document `json:"document,omitempty" swaggertype:"object"`
	// Arguments, optional: decide a call with these sample arguments and
	// name the deciding rule (Spec 149 FR-023). Omitted is not `{}`: without
	// arguments the answer says whether it depends on them.
	Arguments json.RawMessage `json:"arguments,omitempty" swaggertype:"object"`
}

// explainArguments decodes the sample arguments exactly (numbers kept as
// written); nil when omitted or JSON null.
func explainArguments(raw json.RawMessage) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var args map[string]any
	if err := dec.Decode(&args); err != nil || args == nil {
		return nil, policyBadRequest("arguments must be a JSON object")
	}
	if err := contracts.CheckJSONNumbersInRange(args); err != nil {
		return nil, policyBadRequest("arguments: " + err.Error())
	}
	return args, nil
}

// handlePolicyExplain godoc
// @Summary Explain one tool decision
// @Description Administrators: any subject (token:<name>, client:<id>, profile:<name>, anonymous), optionally against a candidate document. Scoped callers: their own profile and a server they can see. No side effects.
// @Tags policy
// @Accept json
// @Produce json
// @Param body body PolicyExplainRequest true "subject, tool"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "The explanation"
// @Failure 404 {object} contracts.ErrorResponse "tool not found"
// @Router /api/v1/policy/explain [post]
func (s *Server) handlePolicyExplain(w http.ResponseWriter, r *http.Request) {
	var req PolicyExplainRequest
	r.Body = http.MaxBytesReader(w, r.Body, policyBodyLimit)
	if err := decodeProfileBody(r, &req); err != nil {
		s.writePolicyError(w, r, policyBadRequest("invalid body: "+err.Error()))
		return
	}
	if req.Tool == "" {
		s.writePolicyError(w, r, policyBadRequest("tool is required"))
		return
	}
	args, err := explainArguments(req.Arguments)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	r = r.WithContext(internalRuntime.WithExplainArguments(r.Context(), args))
	c := policyCaller(r)
	q := ExplainRequest{Tool: req.Tool, Candidate: req.Document}
	if !c.Admin {
		if req.Document != nil {
			s.writePolicyError(w, r, &internalRuntime.PolicyForbiddenError{Reason: "a candidate document is for administrators"})
			return
		}
		ac := auth.AuthContextFromContext(r.Context())
		server, _, _ := strings.Cut(req.Tool, ":")
		if req.Subject != "" || c.Profile == "" || ac == nil || !ac.CanAccessServer(server) {
			s.writeError(w, r, http.StatusNotFound, "tool not found")
			return
		}
		res := ScopedExplain(r.Context(), s.ExplainAccess, ac, c.Profile, req.Tool)
		if res == nil {
			// A tool the caller cannot see answers like one that does not exist.
			s.writeError(w, r, http.StatusNotFound, "tool not found")
			return
		}
		s.writeSuccess(w, policyExplainResponse(res))
		return
	} else {
		kind, name, _ := strings.Cut(req.Subject, ":")
		switch kind {
		case "":
		case "token":
			q.Token = name
		case "client":
			q.Client = name
		case "profile":
			q.Profile = name
		case "anonymous":
			q.Anonymous = true
		default:
			s.writePolicyError(w, r, policyBadRequest("subject must be token:<name>, client:<id>, profile:<name> or anonymous"))
			return
		}
	}
	res, err := s.ExplainAccess(r.Context(), q)
	if err != nil {
		s.writeProfileServiceError(w, r, err)
		return
	}
	s.writeSuccess(w, policyExplainResponse(res))
}

// PolicyExplainResponse is the answer of POST /policy/explain: the Spec 108
// explanation (steps, verdict, first_failure, fixes, which the Web UI reads)
// with the contract's fields (contracts/rest-api.md) beside them, copied from
// its call view. Without a policy document in force they are absent.
type PolicyExplainResponse struct {
	*internalRuntime.AccessExplanation
	Decision           string                           `json:"decision,omitempty"`
	Step               string                           `json:"step,omitempty"`
	Reason             string                           `json:"reason,omitempty"`
	Rule               *internalRuntime.ExplainRuleView `json:"rule,omitempty"`
	OtherMatchingRules *[]string                        `json:"other_matching_rules,omitempty"`
	Revision           uint64                           `json:"revision,omitempty"`
}

func policyExplainResponse(res *internalRuntime.AccessExplanation) PolicyExplainResponse {
	out := PolicyExplainResponse{AccessExplanation: res}
	if res == nil || res.Call == nil {
		return out
	}
	c := res.Call
	out.Decision, out.Step, out.Reason, out.Rule, out.Revision = c.Decision, c.Step, c.Reason, c.Rule, c.Revision
	others := c.OtherMatchingRules
	if others == nil {
		others = []string{}
	}
	out.OtherMatchingRules = &others
	if c.Gate != "" && c.Gate != "policy" {
		// Refused by another gate (before or after the policy admitted the
		// call): the step is that gate, and no rule decided.
		out.Step, out.Reason, out.Rule = c.Gate, "", nil
	}
	return out
}

// PolicySuggestRequest is the body of POST /policy/suggest.
type PolicySuggestRequest struct {
	DecisionID string `json:"decision_id"`
}

// handlePolicySuggest godoc
// @Summary Suggest policy changes from a refusal
// @Description Candidate per-rule patches that would let the refused call of decision_id pass, each verified against the whole access evaluation. Administrators: any refusal. A proposer: its own refusals. Uniform 404 for a decision that is not the caller's, not visible, or not refused by a rule. Writes nothing; apply a candidate with PATCH /policy/rules and If-Match set to the suggestion's base.
// @Tags policy
// @Accept json
// @Produce json
// @Param body body PolicySuggestRequest true "The decision id from a refusal"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "The suggestion"
// @Failure 404 {object} contracts.ErrorResponse "decision not found"
// @Router /api/v1/policy/suggest [post]
func (s *Server) handlePolicySuggest(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	var req PolicySuggestRequest
	r.Body = http.MaxBytesReader(w, r.Body, policyBodyLimit)
	if err := decodeProfileBody(r, &req); err != nil {
		s.writePolicyError(w, r, policyBadRequest("invalid body: "+err.Error()))
		return
	}
	if strings.TrimSpace(req.DecisionID) == "" {
		s.writePolicyError(w, r, policyBadRequest("decision_id is required"))
		return
	}
	notFound := func() { s.writeError(w, r, http.StatusNotFound, "decision not found") }
	c := policyCaller(r)
	if !c.Admin && !api.CanProposePolicy(c) {
		notFound()
		return
	}
	out, err := api.SuggestPolicy(r.Context(), req.DecisionID)
	if errors.Is(err, internalRuntime.ErrSuggestionNotFound) {
		notFound()
		return
	}
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writeSuccess(w, out)
}

// ---- proposals ------------------------------------------------------------

// handleListPolicyProposals godoc
// @Summary Policy proposals
// @Description Administrators see all; a proposer sees its own.
// @Tags policy
// @Produce json
// @Param state query string false "pending, approved, rejected or stale"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{proposals}"
// @Router /api/v1/policy/proposals [get]
func (s *Server) handleListPolicyProposals(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	c := policyCaller(r)
	if !c.Admin && !api.CanProposePolicy(c) {
		s.writeError(w, r, http.StatusForbidden, "Agent tokens cannot list policy proposals unless their profile sets capabilities.policy: propose")
		return
	}
	list, err := api.ListPolicyProposals(c, r.URL.Query().Get("state"))
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	if list == nil {
		list = []internalRuntime.PolicyProposalView{}
	}
	s.writeSuccess(w, map[string]any{"proposals": list})
}

// handleGetPolicyProposal godoc
// @Summary One policy proposal with its diff
// @Tags policy
// @Produce json
// @Param id path string true "Proposal id"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "The proposal"
// @Failure 404 {object} contracts.ErrorResponse "proposal_not_found"
// @Router /api/v1/policy/proposals/{id} [get]
func (s *Server) handleGetPolicyProposal(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	c := policyCaller(r)
	if !c.Admin && !api.CanProposePolicy(c) {
		s.writePolicyError(w, r, internalRuntime.ErrProposalNotFound)
		return
	}
	pv, err := api.GetPolicyProposal(c, chi.URLParam(r, "id"))
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writeSuccess(w, pv)
}

// handleApprovePolicyProposal godoc
// @Summary Approve a policy proposal
// @Description If-Match = the head, which must equal the proposal's base (409 proposal_stale otherwise).
// @Tags policy
// @Produce json
// @Param id path string true "Proposal id"
// @Param If-Match header string true "The head revision"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{revision, label}"
// @Failure 409 {object} contracts.ErrorResponse "proposal_stale, proposal_closed or revision_conflict"
// @Router /api/v1/policy/proposals/{id}/approve [post]
func (s *Server) handleApprovePolicyProposal(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil || s.policyGateClosed(w, r) {
		return
	}
	base, err := policyIfMatch(r)
	if err != nil {
		s.refusePolicyWrite(w, r, err)
		return
	}
	c := policyCaller(r)
	out, err := api.ApprovePolicyProposal(r.Context(), c, internalRuntime.PolicyDoorFor(c.Actor), chi.URLParam(r, "id"), base)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writePolicyOutcome(w, out)
}

// PolicyRejectRequest is the body of POST /policy/proposals/{id}/reject.
type PolicyRejectRequest struct {
	Reason string `json:"reason,omitempty"`
}

// handleRejectPolicyProposal godoc
// @Summary Reject a policy proposal
// @Tags policy
// @Accept json
// @Produce json
// @Param id path string true "Proposal id"
// @Param body body PolicyRejectRequest false "reason"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "The proposal"
// @Failure 404 {object} contracts.ErrorResponse "proposal_not_found"
// @Router /api/v1/policy/proposals/{id}/reject [post]
func (s *Server) handleRejectPolicyProposal(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil || s.policyGateClosed(w, r) {
		return
	}
	var req PolicyRejectRequest
	if r.ContentLength != 0 {
		r.Body = http.MaxBytesReader(w, r.Body, policyBodyLimit)
		if err := decodeProfileBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
			s.refusePolicyWrite(w, r, policyBadRequest("invalid body: "+err.Error()))
			return
		}
	}
	c := policyCaller(r)
	pv, err := api.RejectPolicyProposal(r.Context(), c, internalRuntime.PolicyDoorFor(c.Actor), chi.URLParam(r, "id"), req.Reason)
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writeSuccess(w, pv)
}

// handleRebasePolicyProposal godoc
// @Summary Rebase a per-rule policy proposal onto the head
// @Tags policy
// @Produce json
// @Param id path string true "Proposal id"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "The proposal"
// @Failure 409 {object} contracts.ErrorResponse "proposal_not_rebasable or proposal_closed"
// @Failure 422 {object} contracts.ErrorResponse "policy_invalid"
// @Router /api/v1/policy/proposals/{id}/rebase [post]
func (s *Server) handleRebasePolicyProposal(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil || s.policyGateClosed(w, r) {
		return
	}
	c := policyCaller(r)
	pv, err := api.RebasePolicyProposal(r.Context(), c, internalRuntime.PolicyDoorFor(c.Actor), chi.URLParam(r, "id"))
	if err != nil {
		s.writePolicyError(w, r, err)
		return
	}
	s.writeSuccess(w, pv)
}

// PolicyMigrateRequest is the body of POST /policy/migrate.
type PolicyMigrateRequest struct {
	DryRun bool `json:"dry_run"`
}

// handlePolicyMigrate godoc
// @Summary Run or preview the policy migration
// @Description dry_run returns the document the migration would write from the current profiles and bindings. Without it the migration runs when no revision exists yet (409 already_migrated otherwise).
// @Tags policy
// @Accept json
// @Produce json
// @Param body body PolicyMigrateRequest false "dry_run"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse "{document, warnings} or {revision}"
// @Failure 409 {object} contracts.ErrorResponse "already_migrated"
// @Router /api/v1/policy/migrate [post]
func (s *Server) handlePolicyMigrate(w http.ResponseWriter, r *http.Request) {
	api := s.policyAPI(w, r)
	if api == nil {
		return
	}
	var req PolicyMigrateRequest
	if r.ContentLength != 0 {
		r.Body = http.MaxBytesReader(w, r.Body, policyBodyLimit)
		if err := decodeProfileBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
			s.refusePolicyWrite(w, r, policyBadRequest("invalid body: "+err.Error()))
			return
		}
	}
	if req.DryRun {
		doc, warns, err := api.PolicyMigrationPreview()
		if err != nil {
			s.writePolicyError(w, r, err) // a preview writes nothing
			return
		}
		data := map[string]any{"document": doc, "warnings": issuesOrEmpty(warns)}
		if y, err := policy.CanonicalYAML(doc); err == nil {
			data["yaml"] = string(y)
		}
		s.writeSuccess(w, data)
		return
	}
	if s.policyGateClosed(w, r) {
		return
	}
	snap, err := api.RunPolicyMigration()
	if err != nil {
		if errors.Is(err, internalRuntime.ErrPolicyAlreadyMigrated) {
			s.recordPolicyRefusal(r, err)
			b := errorBody(err.Error(), "already_migrated", "")
			b["success"] = false
			if snap != nil {
				b["revision"] = snap.Revision
			}
			s.writeJSON(w, http.StatusConflict, b)
			return
		}
		s.refusePolicyWrite(w, r, err)
		return
	}
	if snap.Revision == 0 {
		// Nothing to migrate: no revision, but the attempt is recorded.
		c := policyCaller(r)
		api.RecordPolicyNoChange(c.Actor, internalRuntime.PolicyDoorFor(c.Actor))
	}
	s.writeSuccess(w, map[string]any{"revision": snap.Revision, "hash": snap.Hash})
}

// ruleUnchangedAtHead reports whether the head document holds rule in
// profileName with the same canonical content.
func ruleUnchangedAtHead(head *policy.Document, profileName string, rule policy.Rule) bool {
	if head == nil {
		return false
	}
	p, ok := head.Profiles[profileName]
	if !ok || p.Rules == nil {
		return false
	}
	for _, r := range *p.Rules {
		if r.ID != rule.ID {
			continue
		}
		a, errA := json.Marshal(r)
		b, errB := json.Marshal(rule)
		return errA == nil && errB == nil && bytes.Equal(a, b)
	}
	return false
}
