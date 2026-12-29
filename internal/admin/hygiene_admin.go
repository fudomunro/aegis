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
// persisted configuration, schedule/job status, and pending cleanup
// opportunity count.
type HygieneCheckView struct {
	Service             string                     `json:"service"`
	ServiceName         string                     `json:"service_name,omitempty"`
	CheckID             string                     `json:"check_id"`
	Kind                string                     `json:"kind"`
	KindLabel           string                     `json:"kind_label,omitempty"`
	Label                   string                     `json:"label"`
	Description             string                     `json:"description,omitempty"`
	CanApply                bool                       `json:"can_apply"`
	SupportsCanonicalRename bool                       `json:"supports_canonical_rename,omitempty"`
	Rules                   []shared.HygieneRuleField `json:"rules,omitempty"`
	DefaultEverySeconds int                        `json:"default_every_seconds,omitempty"`
	Enabled             bool                       `json:"enabled"`
	RuleValues          map[string]any             `json:"rule_values,omitempty"`
	EverySeconds        int                        `json:"every_seconds,omitempty"`
	LastRunAt           time.Time                  `json:"last_run_at,omitempty"`
	LastError           string                     `json:"last_error,omitempty"`
	LastJobID           string                     `json:"last_job_id,omitempty"`
	LastJobState        string                     `json:"last_job_state,omitempty"`
	NextRunAt           time.Time                  `json:"next_run_at,omitempty"`
	PendingCount        int                        `json:"pending_count"`
}

// HygieneOpportunityView wraps shared.CleanupOpportunity with declared check
// metadata and live apply/dry-run job state so the admin UI renders each
// opportunity generically from declarations without restating provider copy.
type HygieneOpportunityView struct {
	shared.CleanupOpportunity
	ServiceName        string          `json:"service_name,omitempty"`
	KindLabel          string          `json:"kind_label,omitempty"`
	CheckLabel         string          `json:"check_label,omitempty"`
	CanApply                bool            `json:"can_apply"`
	ReadOnly                bool            `json:"read_only"`
	SupportsDryRun          bool            `json:"supports_dry_run,omitempty"`
	HasConnectorDryRun      bool            `json:"has_connector_dry_run,omitempty"`
	SupportsCanonicalRename bool            `json:"supports_canonical_rename,omitempty"`
	DefaultCanonicalName    string          `json:"default_canonical_name,omitempty"`
	CustomCanonicalName     string          `json:"custom_canonical_name,omitempty"`
	ApplyJobState           string          `json:"apply_job_state,omitempty"`
	ApplyJobID         string          `json:"apply_job_id,omitempty"`
	ApplyProgress      json.RawMessage `json:"apply_progress,omitempty"`
	DryRunState        string          `json:"dry_run_state,omitempty"`
	DryRunJobID        string          `json:"dry_run_job_id,omitempty"`
	DryRunProgress     json.RawMessage `json:"dry_run_progress,omitempty"`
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
// validation dry run without changing the opportunity's status. CanonicalName
// optionally supplies a custom clean display name for the surviving item,
// folded into action_payload and the approved revision before execution.
type HygieneApproveRequest struct {
	Revision      string `json:"revision"`
	DryRun        bool   `json:"dry_run,omitempty"`
	CanonicalName string `json:"canonical_name,omitempty"`
}

// HygieneBatchApproveRequest is the JSON body for
// POST /v1/admin/hygiene/opportunities/approve. Every ID must have a
// client-supplied entry in Revisions so a stale review cannot approve a
// changed proposal. CanonicalNames optionally maps opportunity IDs to custom
// clean display names for the surviving item.
type HygieneBatchApproveRequest struct {
	IDs            []string          `json:"ids"`
	Revisions      map[string]string `json:"revisions"`
	CanonicalNames map[string]string `json:"canonical_names,omitempty"`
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

	queueEnabled := h.SyncJobs != nil && h.SyncJobs.Enabled()
	schedEnabled := h.SyncSchedules != nil && h.SyncSchedules.Enabled()
	views := make([]HygieneCheckView, 0, len(declared))
	totalPending := 0
	pendingByKind := map[string]int{}
	pendingByService := map[string]int{}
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
		pending := pendingCounts[key]
		view := h.buildHygieneCheckView(spec, cfg, pending)
		views = append(views, view)
		totalPending += pending
		if pending > 0 {
			if spec.Kind != "" {
				pendingByKind[spec.Kind] += pending
			}
			if spec.Service != "" {
				pendingByService[spec.Service] += pending
			}
		}
	}
	var paused []string
	if queueEnabled {
		paused = h.SyncJobs.Paused()
	}
	shared.WriteJSON(w, map[string]any{
		"checks":                 views,
		"sync_queue_enabled":     queueEnabled,
		"sync_schedules_enabled": schedEnabled,
		"paused":                 paused,
		"pending_total":          totalPending,
		"pending_by_kind":        pendingByKind,
		"pending_by_service":     pendingByService,
	})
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

	view := h.buildHygieneCheckView(spec, saved, h.Hygiene.PendingCount(service, checkID))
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
	queueEnabled := h.SyncJobs != nil && h.SyncJobs.Enabled()
	views := make([]HygieneOpportunityView, 0, len(opps))
	for _, opp := range opps {
		if opp.Status == shared.HygieneStatusApplying {
			h.reconcileOrphanedApplyingOpportunity(&opp)
		}
		views = append(views, h.buildHygieneOpportunityView(opp, queueEnabled))
	}
	shared.WriteJSON(w, map[string]any{
		"opportunities":      views,
		"sync_queue_enabled": queueEnabled,
	})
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
	canonicalName := strings.TrimSpace(req.CanonicalName)
	if len(canonicalName) > shared.MaxHygieneCanonicalNameLen {
		shared.WriteJSONError(w, http.StatusBadRequest, "canonical_name is too long")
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

	var updatedPayload map[string]any
	if canonicalName != "" {
		updatedPayload = shared.CloneHygieneMap(opp.ActionPayload)
		if updatedPayload == nil {
			updatedPayload = map[string]any{}
		}
		updatedPayload[shared.HygieneCanonicalDisplayNameKey] = canonicalName
	}

	var target shared.CleanupOpportunity
	var job syncjobs.SyncJob
	var err error
	if req.DryRun {
		target = opp
		job, err = syncjobs.EnqueueHygieneApplyWithCanonicalName(h.SyncJobs, spec.Kind, target, revision, true, canonicalName)
	} else {
		target, job, err = syncjobs.ApproveAndEnqueueHygieneApplyWithPayload(h.Hygiene, h.SyncJobs, spec.Kind, opp, revision, updatedPayload)
	}
	if err != nil {
		h.writeHygieneApplyError(w, err)
		return
	}
	if h.SyncWorker != nil {
		h.SyncWorker.Kick()
	}

	action := "hygiene.opportunity.approve"
	logMsg := "cleanup opportunity approved"
	if req.DryRun {
		action = "hygiene.opportunity.dry_run"
		logMsg = "cleanup opportunity dry run queued"
	}
	h.logInfo(r, "admin_hygiene", logMsg,
		"opportunity_id", target.ID, "service", target.Service, "check_id", target.CheckID,
		"kind", target.Kind, "job_id", job.ID, "dry_run", req.DryRun)
	h.auditAdminAction(r, target.Service+"/"+target.CheckID, target.Kind, action)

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
		item, statusCode, ok := h.approveSingleOpportunityForBatch(r, id, req.Revisions, req.CanonicalNames)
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

func (h *Handlers) approveSingleOpportunityForBatch(r *http.Request, id string, revisions map[string]string, canonicalNames map[string]string) (HygieneBatchApproveItem, int, bool) {
	var rev string
	if revisions != nil {
		rev = strings.TrimSpace(revisions[id])
	}
	if rev == "" {
		return HygieneBatchApproveItem{ID: id, Error: hygiene.ErrRevisionRequired.Error()}, http.StatusBadRequest, false
	}
	var canonicalName string
	if canonicalNames != nil {
		canonicalName = strings.TrimSpace(canonicalNames[id])
		if len(canonicalName) > shared.MaxHygieneCanonicalNameLen {
			return HygieneBatchApproveItem{ID: id, Error: "canonical_name is too long"}, http.StatusBadRequest, false
		}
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

	var claimed shared.CleanupOpportunity
	var job syncjobs.SyncJob
	var err error
	if canonicalName != "" {
		updatedPayload := shared.CloneHygieneMap(opp.ActionPayload)
		if updatedPayload == nil {
			updatedPayload = map[string]any{}
		}
		updatedPayload[shared.HygieneCanonicalDisplayNameKey] = canonicalName
		claimed, job, err = syncjobs.ApproveAndEnqueueHygieneApplyWithPayload(h.Hygiene, h.SyncJobs, spec.Kind, opp, rev, updatedPayload)
	} else {
		claimed, job, err = syncjobs.ApproveAndEnqueueHygieneApply(h.Hygiene, h.SyncJobs, spec.Kind, opp, rev)
	}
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

func (h *Handlers) buildHygieneCheckView(spec shared.HygieneCheckSpec, cfg shared.HygieneCheckConfig, pending int) HygieneCheckView {
	view := HygieneCheckView{
		Service:             spec.Service,
		ServiceName:         h.serviceDisplayName(spec.Service),
		CheckID:             spec.ID,
		Kind:                spec.Kind,
		KindLabel:           h.kindDisplayLabel(spec.Kind),
		Label:                   spec.Label,
		Description:             spec.Description,
		CanApply:                spec.CanApply,
		SupportsCanonicalRename: spec.SupportsCanonicalRename,
		Rules:                   spec.Rules,
		DefaultEverySeconds: spec.DefaultEverySeconds,
		Enabled:             cfg.Enabled,
		RuleValues:          shared.CloneHygieneMap(cfg.Rules),
		EverySeconds:        cfg.EverySeconds,
		LastRunAt:           cfg.LastRunAt,
		LastError:           cfg.LastError,
		LastJobID:           cfg.LastJobID,
		PendingCount:        pending,
	}
	if h.SyncJobs != nil && h.SyncJobs.Enabled() && strings.TrimSpace(cfg.LastJobID) != "" {
		if job, err := h.SyncJobs.GetByID(cfg.LastJobID); err == nil {
			view.LastJobState = job.State
		}
	}
	if cfg.Enabled && cfg.EverySeconds > 0 && h.SyncSchedules != nil && h.SyncSchedules.Enabled() {
		if sc, ok := h.SyncSchedules.GetByKey(spec.Kind, syncjobs.SyncJobTypeHygieneCheck, spec.Service, spec.ID); ok && sc.Enabled {
			view.NextRunAt = sc.NextRunAt
		}
	}
	return view
}

func (h *Handlers) buildHygieneOpportunityView(opp shared.CleanupOpportunity, queueEnabled bool) HygieneOpportunityView {
	view := HygieneOpportunityView{
		CleanupOpportunity: opp,
		ServiceName:        h.serviceDisplayName(opp.Service),
		KindLabel:          h.kindDisplayLabel(opp.Kind),
		CanApply:           false,
		ReadOnly:           true,
	}

	jobKind := hygieneJobLookupKind(opp.Kind)
	if spec, provider, ok := connectors.FindHygieneCheck(h.Connectors, opp.Service, opp.CheckID); ok {
		view.CheckLabel = spec.Label
		view.CanApply = spec.CanApply && !h.isServiceBlocked(opp.Service)
		view.ReadOnly = !view.CanApply
		view.SupportsDryRun = view.CanApply && queueEnabled
		view.SupportsCanonicalRename = view.CanApply && spec.SupportsCanonicalRename
		if view.SupportsCanonicalRename {
			view.DefaultCanonicalName, view.CustomCanonicalName = shared.HygieneOpportunityCanonicalNames(opp)
		}
		if _, ok := provider.(connectors.HygieneDryRunner); ok {
			view.HasConnectorDryRun = true
		}
	}

	if queueEnabled {
		oppID := strings.TrimSpace(opp.ID)
		if oppID != "" {
			approvedJobID := ""
			if h.Hygiene != nil && h.Hygiene.Enabled() {
				if _, jid, ok := h.Hygiene.GetOpportunityApproval(oppID); ok {
					approvedJobID = strings.TrimSpace(jid)
				}
			}
			var applyJob syncjobs.SyncJob
			var hasApplyJob bool
			if approvedJobID != "" {
				if job, err := h.SyncJobs.GetByID(approvedJobID); err == nil && !syncjobs.ParseHygieneApplyPayload(job.Payload).DryRun {
					applyJob = job
					hasApplyJob = true
				}
			}
			if !hasApplyJob {
				if job, ok := h.SyncJobs.GetByKey(jobKind, syncjobs.SyncJobTypeHygieneApply, opp.Service, "opp:"+oppID); ok && !syncjobs.ParseHygieneApplyPayload(job.Payload).DryRun {
					applyJob = job
					hasApplyJob = true
				}
			}
			if hasApplyJob {
				view.ApplyJobID = applyJob.ID
				view.ApplyJobState = applyJob.State
				if hasNonEmptyJSON(applyJob.Progress) {
					view.ApplyProgress = append(json.RawMessage(nil), applyJob.Progress...)
				}
			}

			if dryJob, ok := h.SyncJobs.GetByKey(jobKind, syncjobs.SyncJobTypeHygieneApply, opp.Service, "opp:"+oppID+":dry_run"); ok {
				view.DryRunJobID = dryJob.ID
				view.DryRunState = dryJob.State
				if hasNonEmptyJSON(dryJob.Progress) {
					view.DryRunProgress = append(json.RawMessage(nil), dryJob.Progress...)
				}
			}
		}
	}
	return view
}

func (h *Handlers) serviceDisplayName(serviceID string) string {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		return ""
	}
	if h.Host != nil {
		if svc, ok := h.Host.ServiceRow(serviceID); ok && strings.TrimSpace(svc.Name) != "" {
			return svc.Name
		}
	}
	if name, ok := connectors.ServiceName(serviceID); ok && strings.TrimSpace(name) != "" {
		return name
	}
	return ""
}

func (h *Handlers) kindDisplayLabel(kindID string) string {
	kindID = strings.TrimSpace(kindID)
	if kindID == "" {
		return ""
	}
	if h.KindCatalog != nil {
		if regKind, ok := h.KindCatalog.RegistryKind(kindID); ok && regKind != nil {
			if label := strings.TrimSpace(regKind.Def().Label); label != "" {
				return label
			}
		}
	}
	return ""
}

func hygieneJobLookupKind(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return shared.HygieneKindScope
	}
	return kind
}

func hasNonEmptyJSON(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "{}" && s != "null"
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
