package admin

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

// Admin-only data-hygiene surface (issues #433, #434). Every route lives behind
// AdminMiddleware and is excluded from the published API listener allowlist:
// hygiene configuration, check runs, approvals, and dismissals stay strictly
// admin-gated.
//
//	GET  /v1/admin/hygiene/checks
//	PUT  /v1/admin/hygiene/checks/{service}/{check_id}
//	POST /v1/admin/hygiene/checks/{service}/{check_id}/run
//	GET  /v1/admin/hygiene/opportunities
//	POST /v1/admin/hygiene/opportunities/approve
//	POST /v1/admin/hygiene/opportunities/{id}/approve
//	POST /v1/admin/hygiene/opportunities/{id}/dismiss

const maxHygieneBatchApprove = 200

// HygieneCheckView is one connector-declared hygiene check merged with its
// persisted configuration and pending cleanup opportunity count.
type HygieneCheckView struct {
	Service             string                     `json:"service"`
	CheckID             string                     `json:"check_id"`
	Kind                string                     `json:"kind"`
	Label               string                     `json:"label"`
	Description         string                     `json:"description,omitempty"`
	CanApply            bool                       `json:"can_apply"`
	Rules               []shared.HygieneRuleField `json:"rules,omitempty"`
	DefaultEverySeconds int                        `json:"default_every_seconds,omitempty"`
	Enabled             bool                       `json:"enabled"`
	RuleValues          map[string]any             `json:"rule_values,omitempty"`
	EverySeconds        int                        `json:"every_seconds,omitempty"`
	LastRunAt           time.Time                  `json:"last_run_at,omitempty"`
	LastError           string                     `json:"last_error,omitempty"`
	LastJobID           string                     `json:"last_job_id,omitempty"`
	PendingCount        int                        `json:"pending_count"`
}

// HygieneCheckUpdateRequest is the PUT /v1/admin/hygiene/checks/{service}/{check_id}
// body.
type HygieneCheckUpdateRequest struct {
	Enabled      *bool          `json:"enabled,omitempty"`
	Rules        map[string]any `json:"rules,omitempty"`
	EverySeconds *int           `json:"every_seconds,omitempty"`
}

// HygieneRunRequest is the optional JSON body for POST .../run.
type HygieneRunRequest struct{}

// HygieneApproveRequest is the JSON body for POST .../approve. The caller must
// echo the revision returned when the opportunity was reviewed so a concurrent
// re-run cannot swap the action between review and execution. DryRun queues a
// validation dry run without changing the opportunity's status.
type HygieneApproveRequest struct {
	Revision string `json:"revision"`
	DryRun   bool   `json:"dry_run,omitempty"`
}

// HygieneBatchApproveRequest is the JSON body for
// POST /v1/admin/hygiene/opportunities/approve. Every ID must have a
// client-supplied entry in Revisions so a stale review cannot approve a
// changed proposal.
type HygieneBatchApproveRequest struct {
	IDs       []string          `json:"ids"`
	Revisions map[string]string `json:"revisions"`
}

// HygieneBatchApproveItem reports one item's outcome in a batch approval.
type HygieneBatchApproveItem struct {
	ID          string                     `json:"id"`
	Opportunity shared.CleanupOpportunity `json:"opportunity,omitempty"`
	Job         *syncjobs.SyncJob         `json:"job,omitempty"`
	Error       string                     `json:"error,omitempty"`
	StatusCode  int                        `json:"status_code,omitempty"`
}

// HygieneBatchApproveResult is the response returned by batch approval.
type HygieneBatchApproveResult struct {
	Approved []HygieneBatchApproveItem `json:"approved"`
	Failed   []HygieneBatchApproveItem `json:"failed"`
}

// HygieneApproveResult is the response returned when a cleanup opportunity is
// approved and queued for execution.
type HygieneApproveResult struct {
	Status      string                     `json:"status"`
	Opportunity shared.CleanupOpportunity `json:"opportunity"`
	Job         *syncjobs.SyncJob         `json:"job"`
}

// HygieneRunResult is the response returned by triggering a hygiene check run.
// Embedding SyncJob lets callers decode the response either directly into a
// SyncJob or into HygieneRunResult.
type HygieneRunResult struct {
	syncjobs.SyncJob
	Status        string                      `json:"status"`
	Detected      int                         `json:"detected,omitempty"`
	Opportunities []shared.CleanupOpportunity `json:"opportunities,omitempty"`
	Config        shared.HygieneCheckConfig   `json:"config,omitempty"`
	JobID         string                      `json:"job_id,omitempty"`
	Job           *syncjobs.SyncJob           `json:"job,omitempty"`
}

// HandleAdminHygiene dispatches /v1/admin/hygiene/* routes.
func (h *Handlers) HandleAdminHygiene(w http.ResponseWriter, r *http.Request) {
	if h.Hygiene == nil || !h.Hygiene.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "hygiene store disabled")
		return
	}

	rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/admin/hygiene"), "/")
	parts := strings.Split(rel, "/")
	switch {
	case len(parts) == 1 && parts[0] == "checks":
		if r.Method != http.MethodGet {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleHygieneListChecks(w)

	case len(parts) == 3 && parts[0] == "checks":
		if r.Method != http.MethodPut {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		service := strings.TrimSpace(parts[1])
		checkID := strings.TrimSpace(parts[2])
		if service == "" || checkID == "" {
			shared.WriteJSONError(w, http.StatusBadRequest, "service and check_id are required")
			return
		}
		h.handleHygieneUpdateCheck(w, r, service, checkID)

	case len(parts) == 4 && parts[0] == "checks" && parts[3] == "run":
		if r.Method != http.MethodPost {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		service := strings.TrimSpace(parts[1])
		checkID := strings.TrimSpace(parts[2])
		if service == "" || checkID == "" {
			shared.WriteJSONError(w, http.StatusBadRequest, "service and check_id are required")
			return
		}
		h.handleHygieneRunCheck(w, r, service, checkID)

	case len(parts) == 1 && parts[0] == "opportunities":
		if r.Method != http.MethodGet {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleHygieneListOpportunities(w, r)

	case len(parts) == 2 && parts[0] == "opportunities" && parts[1] == "approve":
		if r.Method != http.MethodPost {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleHygieneBatchApproveOpportunities(w, r)

	case len(parts) == 3 && parts[0] == "opportunities" && parts[2] == "approve":
		if r.Method != http.MethodPost {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSpace(parts[1])
		if id == "" {
			shared.WriteJSONError(w, http.StatusBadRequest, "opportunity id is required")
			return
		}
		h.handleHygieneApproveOpportunity(w, r, id)

	case len(parts) == 3 && parts[0] == "opportunities" && parts[2] == "dismiss":
		if r.Method != http.MethodPost {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSpace(parts[1])
		if id == "" {
			shared.WriteJSONError(w, http.StatusBadRequest, "opportunity id is required")
			return
		}
		h.handleHygieneDismissOpportunity(w, r, id)

	default:
		shared.WriteJSONError(w, http.StatusNotFound, "unknown admin endpoint")
	}
}

func (h *Handlers) handleHygieneListChecks(w http.ResponseWriter) {
	declared := connectors.CollectHygieneChecks(h.Connectors)
	configs := h.Hygiene.ListCheckConfigs()
	cfgByKey := make(map[hygiene.CheckKey]shared.HygieneCheckConfig, len(configs))
	for _, cfg := range configs {
		cfgByKey[hygiene.CheckKey{Service: cfg.Service, CheckID: cfg.CheckID}] = cfg
	}
	pendingCounts := h.Hygiene.PendingCountsByCheck()

	views := make([]HygieneCheckView, 0, len(declared))
	for _, spec := range declared {
		if h.isServiceBlocked(spec.Service) {
			continue
		}
		key := hygiene.CheckKey{Service: spec.Service, CheckID: spec.ID}
		cfg, hasCfg := cfgByKey[key]
		if !hasCfg {
			cfg = shared.HygieneCheckConfig{
				Service:      spec.Service,
				CheckID:      spec.ID,
				Enabled:      false,
				Rules:        shared.DefaultHygieneRules(spec),
				EverySeconds: spec.DefaultEverySeconds,
			}
		}
		views = append(views, buildHygieneCheckView(spec, cfg, pendingCounts[key]))
	}
	shared.WriteJSON(w, map[string]any{"checks": views})
}

func (h *Handlers) handleHygieneUpdateCheck(w http.ResponseWriter, r *http.Request, service, checkID string) {
	spec, _, ok := connectors.FindHygieneCheck(h.Connectors, service, checkID)
	if !ok || h.isServiceBlocked(service) {
		if ok && h.isServiceBlocked(service) {
			shared.WriteJSONError(w, http.StatusForbidden, "service blocked")
			return
		}
		shared.WriteJSONError(w, http.StatusNotFound, "hygiene check not found")
		return
	}

	var req HygieneCheckUpdateRequest
	if !decodeHygieneJSON(w, r, &req, false) {
		return
	}

	prev, hasPrev := h.Hygiene.GetCheckConfig(service, checkID)

	enabled := false
	if req.Enabled != nil {
		enabled = *req.Enabled
	} else if hasPrev {
		enabled = prev.Enabled
	}

	everySeconds := 0
	switch {
	case req.EverySeconds != nil:
		everySeconds = *req.EverySeconds
	case hasPrev:
		everySeconds = prev.EverySeconds
	case enabled:
		everySeconds = spec.DefaultEverySeconds
	}
	if err := shared.ValidateHygieneCadence(everySeconds); err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var rules map[string]any
	var err error
	switch {
	case req.Rules != nil:
		rules, err = shared.ValidateHygieneRules(spec, req.Rules)
	case hasPrev && prev.Rules != nil:
		rules, err = shared.ValidateHygieneRules(spec, prev.Rules)
	default:
		rules = shared.DefaultHygieneRules(spec)
	}
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	saved, err := h.Hygiene.SaveCheckConfig(shared.HygieneCheckConfig{
		Service:      service,
		CheckID:      checkID,
		Enabled:      enabled,
		Rules:        rules,
		EverySeconds: everySeconds,
	})
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to save hygiene check config")
		return
	}

	if h.SyncSchedules != nil && h.SyncSchedules.Enabled() {
		if _, _, schedErr := h.SyncSchedules.SyncHygieneCheckSchedule(
			spec.Kind, spec.Label, service, checkID, saved.Enabled, saved.EverySeconds,
		); schedErr != nil {
			h.logWarn(r, "admin_hygiene", "failed to sync hygiene check schedule",
				"service", service, "check_id", checkID, "error", schedErr)
		}
	}

	h.logInfo(r, "admin_hygiene", "hygiene check updated",
		"service", service, "check_id", checkID, "kind", spec.Kind,
		"enabled", saved.Enabled, "every_seconds", saved.EverySeconds)
	h.auditAdminAction(r, service+"/"+checkID, spec.Kind, "hygiene.check.update")

	view := buildHygieneCheckView(spec, saved, h.Hygiene.PendingCount(service, checkID))
	shared.WriteJSON(w, map[string]any{"check": view, "status": "saved"})
}

func (h *Handlers) handleHygieneRunCheck(w http.ResponseWriter, r *http.Request, service, checkID string) {
	spec, _, ok := connectors.FindHygieneCheck(h.Connectors, service, checkID)
	if !ok {
		shared.WriteJSONError(w, http.StatusNotFound, "hygiene check not found")
		return
	}
	if h.isServiceBlocked(service) {
		shared.WriteJSONError(w, http.StatusForbidden, "service blocked")
		return
	}

	var req HygieneRunRequest
	if !decodeHygieneJSON(w, r, &req, true) {
		return
	}

	cfg, hasCfg := h.Hygiene.GetCheckConfig(service, checkID)
	if !hasCfg || !cfg.Enabled {
		shared.WriteJSONError(w, http.StatusBadRequest, "hygiene check is disabled")
		return
	}

	if h.SyncJobs == nil || !h.SyncJobs.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, syncjobs.ErrSyncQueueDisabled.Error())
		return
	}

	job, err := syncjobs.EnqueueHygieneCheck(h.SyncJobs, spec.Kind, service, checkID)
	if err != nil {
		if errors.Is(err, syncjobs.ErrSyncQueueDisabled) {
			shared.WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to enqueue hygiene check")
		return
	}
	_ = h.Hygiene.UpdateCheckLastJob(service, checkID, job.ID)
	if h.SyncWorker != nil {
		h.SyncWorker.Kick()
	}

	h.logInfo(r, "admin_hygiene", "hygiene check run queued",
		"service", service, "check_id", checkID, "kind", spec.Kind, "job_id", job.ID)
	h.auditAdminAction(r, service+"/"+checkID, spec.Kind, "hygiene.check.run")

	updatedCfg, ok := h.Hygiene.GetCheckConfig(service, checkID)
	if !ok {
		updatedCfg = cfg
		updatedCfg.LastJobID = job.ID
	}
	jobCopy := job
	shared.WriteJSON(w, HygieneRunResult{
		SyncJob: job,
		Status:  "queued",
		Config:  updatedCfg,
		JobID:   job.ID,
		Job:     &jobCopy,
	})
}

func (h *Handlers) handleHygieneListOpportunities(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	service := strings.TrimSpace(q.Get("service"))
	kind := strings.TrimSpace(q.Get("kind"))
	checkID := strings.TrimSpace(q.Get("check_id"))
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !shared.IsValidHygieneStatus(status) {
		shared.WriteJSONError(w, http.StatusBadRequest, "invalid opportunity status")
		return
	}
	opps := h.Hygiene.ListOpportunities(hygiene.OpportunityFilter{
		Service: service,
		Kind:    kind,
		CheckID: checkID,
		Status:  status,
	})
	if opps == nil {
		opps = []shared.CleanupOpportunity{}
	}
	shared.WriteJSON(w, map[string]any{"opportunities": opps})
}

func (h *Handlers) handleHygieneApproveOpportunity(w http.ResponseWriter, r *http.Request, id string) {
	var req HygieneApproveRequest
	if !decodeHygieneJSON(w, r, &req, false) {
		return
	}
	revision := strings.TrimSpace(req.Revision)
	if revision == "" {
		shared.WriteJSONError(w, http.StatusBadRequest, hygiene.ErrRevisionRequired.Error())
		return
	}

	opp, ok := h.Hygiene.GetOpportunity(id)
	if !ok {
		shared.WriteJSONError(w, http.StatusNotFound, "cleanup opportunity not found")
		return
	}
	if opp.Status == shared.HygieneStatusApplying {
		h.reconcileOrphanedApplyingOpportunity(&opp)
	}
	if opp.Status != shared.HygieneStatusPending && opp.Status != shared.HygieneStatusFailed {
		shared.WriteJSONError(w, http.StatusConflict, "cleanup opportunity is no longer pending")
		return
	}
	if opp.Revision != revision {
		shared.WriteJSONError(w, http.StatusConflict, hygiene.ErrRevisionMismatch.Error())
		return
	}

	spec, _, found := connectors.FindHygieneCheck(h.Connectors, opp.Service, opp.CheckID)
	if !found {
		shared.WriteJSONError(w, http.StatusNotFound, "hygiene check not found")
		return
	}
	if h.isServiceBlocked(opp.Service) {
		shared.WriteJSONError(w, http.StatusForbidden, "service blocked")
		return
	}
	if !spec.CanApply {
		shared.WriteJSONError(w, http.StatusBadRequest, connectors.ErrHygieneReadOnly.Error())
		return
	}

	if h.SyncJobs == nil || !h.SyncJobs.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, syncjobs.ErrSyncQueueDisabled.Error())
		return
	}

	var target shared.CleanupOpportunity
	var job syncjobs.SyncJob
	var err error
	if req.DryRun {
		target = opp
		job, err = syncjobs.EnqueueHygieneApply(h.SyncJobs, spec.Kind, target, revision, true)
	} else {
		target, job, err = syncjobs.ApproveAndEnqueueHygieneApply(h.Hygiene, h.SyncJobs, spec.Kind, opp, revision)
	}
	if err != nil {
		h.writeHygieneApplyError(w, err)
		return
	}
	if h.SyncWorker != nil {
		h.SyncWorker.Kick()
	}

	h.logInfo(r, "admin_hygiene", "cleanup opportunity approved",
		"opportunity_id", target.ID, "service", target.Service, "check_id", target.CheckID,
		"kind", target.Kind, "job_id", job.ID, "dry_run", req.DryRun)
	h.auditAdminAction(r, target.Service+"/"+target.CheckID, target.Kind, "hygiene.opportunity.approve")

	jobCopy := job
	shared.WriteJSON(w, HygieneApproveResult{
		Status:      "queued",
		Opportunity: target,
		Job:         &jobCopy,
	})
}

func (h *Handlers) handleHygieneBatchApproveOpportunities(w http.ResponseWriter, r *http.Request) {
	var req HygieneBatchApproveRequest
	if !decodeHygieneJSON(w, r, &req, false) {
		return
	}
	ids := dedupeHygieneIDs(req.IDs)
	if len(ids) == 0 {
		shared.WriteJSONError(w, http.StatusBadRequest, "ids must be non-empty")
		return
	}
	if len(ids) > maxHygieneBatchApprove {
		shared.WriteJSONError(w, http.StatusBadRequest, "too many opportunity ids in one batch")
		return
	}
	if h.SyncJobs == nil || !h.SyncJobs.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, syncjobs.ErrSyncQueueDisabled.Error())
		return
	}

	result := HygieneBatchApproveResult{
		Approved: make([]HygieneBatchApproveItem, 0, len(ids)),
		Failed:   make([]HygieneBatchApproveItem, 0),
	}
	for _, id := range ids {
		item, statusCode, ok := h.approveSingleOpportunityForBatch(r, id, req.Revisions)
		if ok {
			result.Approved = append(result.Approved, item)
		} else {
			item.StatusCode = statusCode
			result.Failed = append(result.Failed, item)
		}
	}
	if len(result.Approved) > 0 && h.SyncWorker != nil {
		h.SyncWorker.Kick()
	}
	shared.WriteJSON(w, result)
}

func (h *Handlers) approveSingleOpportunityForBatch(r *http.Request, id string, revisions map[string]string) (HygieneBatchApproveItem, int, bool) {
	var rev string
	if revisions != nil {
		rev = strings.TrimSpace(revisions[id])
	}
	if rev == "" {
		return HygieneBatchApproveItem{ID: id, Error: hygiene.ErrRevisionRequired.Error()}, http.StatusBadRequest, false
	}

	opp, ok := h.Hygiene.GetOpportunity(id)
	if !ok {
		return HygieneBatchApproveItem{ID: id, Error: "cleanup opportunity not found"}, http.StatusNotFound, false
	}
	if opp.Status == shared.HygieneStatusApplying {
		h.reconcileOrphanedApplyingOpportunity(&opp)
	}
	if opp.Status != shared.HygieneStatusPending && opp.Status != shared.HygieneStatusFailed {
		return HygieneBatchApproveItem{ID: id, Error: "cleanup opportunity is no longer pending"}, http.StatusConflict, false
	}
	if opp.Revision != rev {
		return HygieneBatchApproveItem{ID: id, Error: hygiene.ErrRevisionMismatch.Error()}, http.StatusConflict, false
	}

	spec, _, found := connectors.FindHygieneCheck(h.Connectors, opp.Service, opp.CheckID)
	if !found {
		return HygieneBatchApproveItem{ID: id, Error: "hygiene check not found"}, http.StatusNotFound, false
	}
	if h.isServiceBlocked(opp.Service) {
		return HygieneBatchApproveItem{ID: id, Error: "service blocked"}, http.StatusForbidden, false
	}
	if !spec.CanApply {
		return HygieneBatchApproveItem{ID: id, Error: connectors.ErrHygieneReadOnly.Error()}, http.StatusBadRequest, false
	}

	claimed, job, err := syncjobs.ApproveAndEnqueueHygieneApply(h.Hygiene, h.SyncJobs, spec.Kind, opp, rev)
	if err != nil {
		code := hygieneApplyErrorStatus(err)
		return HygieneBatchApproveItem{ID: id, Error: err.Error()}, code, false
	}

	h.logInfo(r, "admin_hygiene", "cleanup opportunity approved",
		"opportunity_id", claimed.ID, "service", claimed.Service, "check_id", claimed.CheckID,
		"kind", claimed.Kind, "job_id", job.ID, "dry_run", false)
	h.auditAdminAction(r, claimed.Service+"/"+claimed.CheckID, claimed.Kind, "hygiene.opportunity.approve")

	jobCopy := job
	return HygieneBatchApproveItem{
		ID:          claimed.ID,
		Opportunity: claimed,
		Job:         &jobCopy,
	}, http.StatusOK, true
}

func (h *Handlers) handleHygieneDismissOpportunity(w http.ResponseWriter, r *http.Request, id string) {
	if opp, ok := h.Hygiene.GetOpportunity(id); ok && opp.Status == shared.HygieneStatusApplying {
		h.reconcileOrphanedApplyingOpportunity(&opp)
	}
	updated, err := h.Hygiene.DismissOpportunity(id)
	if err != nil {
		switch {
		case errors.Is(err, hygiene.ErrOpportunityNotFound):
			shared.WriteJSONError(w, http.StatusNotFound, "cleanup opportunity not found")
		case errors.Is(err, hygiene.ErrInvalidTransition):
			shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, hygiene.ErrStoreDisabled):
			shared.WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
		default:
			shared.WriteJSONError(w, http.StatusInternalServerError, "failed to dismiss cleanup opportunity")
		}
		return
	}
	h.logInfo(r, "admin_hygiene", "cleanup opportunity dismissed",
		"opportunity_id", updated.ID, "service", updated.Service, "check_id", updated.CheckID, "kind", updated.Kind)
	h.auditAdminAction(r, updated.Service+"/"+updated.CheckID, updated.Kind, "hygiene.opportunity.dismiss")
	shared.WriteJSON(w, map[string]any{"opportunity": updated})
}

// reconcileOrphanedApplyingOpportunity restores an opportunity stuck in
// applying state back to pending when no active hygiene_apply job exists for
// it, so an interrupted approval never blocks subsequent approve or dismiss
// actions.
func (h *Handlers) reconcileOrphanedApplyingOpportunity(opp *shared.CleanupOpportunity) bool {
	if h == nil || opp == nil || h.Hygiene == nil || !h.Hygiene.Enabled() || opp.Status != shared.HygieneStatusApplying {
		return false
	}
	if h.SyncJobs != nil && h.SyncJobs.Enabled() {
		approvedRev, approvedJobID, ok := h.Hygiene.GetOpportunityApproval(opp.ID)
		if ok && syncjobs.HasActiveHygieneApplyJob(h.SyncJobs, *opp, approvedRev, approvedJobID) {
			return false
		}
	}
	restored, err := h.Hygiene.RestoreOpportunityPending(opp.ID)
	if err != nil {
		return false
	}
	*opp = restored
	return true
}

func (h *Handlers) writeHygieneApplyError(w http.ResponseWriter, err error) {
	code := hygieneApplyErrorStatus(err)
	shared.WriteJSONError(w, code, err.Error())
}

func hygieneApplyErrorStatus(err error) int {
	switch {
	case errors.Is(err, connectors.ErrHygieneReadOnly):
		return http.StatusBadRequest
	case errors.Is(err, hygiene.ErrRevisionRequired):
		return http.StatusBadRequest
	case errors.Is(err, hygiene.ErrRevisionMismatch), errors.Is(err, hygiene.ErrInvalidTransition):
		return http.StatusConflict
	case errors.Is(err, hygiene.ErrOpportunityNotFound), errors.Is(err, connectors.ErrHygieneCheckNotFound):
		return http.StatusNotFound
	case errors.Is(err, hygiene.ErrStoreDisabled), errors.Is(err, syncjobs.ErrSyncQueueDisabled):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func dedupeHygieneIDs(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		id := strings.TrimSpace(item)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func buildHygieneCheckView(spec shared.HygieneCheckSpec, cfg shared.HygieneCheckConfig, pending int) HygieneCheckView {
	return HygieneCheckView{
		Service:             spec.Service,
		CheckID:             spec.ID,
		Kind:                spec.Kind,
		Label:               spec.Label,
		Description:         spec.Description,
		CanApply:            spec.CanApply,
		Rules:               spec.Rules,
		DefaultEverySeconds: spec.DefaultEverySeconds,
		Enabled:             cfg.Enabled,
		RuleValues:          shared.CloneHygieneMap(cfg.Rules),
		EverySeconds:        cfg.EverySeconds,
		LastRunAt:           cfg.LastRunAt,
		LastError:           cfg.LastError,
		LastJobID:           cfg.LastJobID,
		PendingCount:        pending,
	}
}

func (h *Handlers) isServiceBlocked(service string) bool {
	if h.Host == nil {
		return false
	}
	svc, ok := h.Host.ServiceRow(service)
	return ok && strings.EqualFold(svc.Action, "block")
}

func (h *Handlers) logInfo(r *http.Request, handler, msg string, args ...any) {
	if h.Host != nil {
		if l := h.Host.Logger(r, handler); l != nil {
			l.Info(msg, args...)
			return
		}
	}
	slog.Info(msg, args...)
}

func (h *Handlers) logWarn(r *http.Request, handler, msg string, args ...any) {
	if h.Host != nil {
		if l := h.Host.Logger(r, handler); l != nil {
			l.Warn(msg, args...)
			return
		}
	}
	slog.Warn(msg, args...)
}

func (h *Handlers) auditAdminAction(r *http.Request, target, kind, action string) {
	if h.Host != nil {
		h.Host.AuditAdminAction(r, target, kind, action)
	}
}

func decodeHygieneJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) bool {
	body, ok := shared.ReadBodyLimited(w, r, shared.MaxAdminBodyBytes)
	if !ok {
		return false
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		if allowEmpty {
			return true
		}
		shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}
