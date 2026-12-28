package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Admin-only data-hygiene surface (issue #433). Every route lives behind
// AdminMiddleware and is excluded from the published API listener allowlist:
// hygiene configuration, check runs, approvals, and dismissals stay strictly
// admin-gated.
//
//	GET  /v1/admin/hygiene/checks
//	PUT  /v1/admin/hygiene/checks/{service}/{check_id}
//	POST /v1/admin/hygiene/checks/{service}/{check_id}/run
//	GET  /v1/admin/hygiene/opportunities
//	POST /v1/admin/hygiene/opportunities/{id}/approve
//	POST /v1/admin/hygiene/opportunities/{id}/dismiss

// HygieneCheckView is one connector-declared hygiene check merged with its
// persisted configuration and pending cleanup opportunity count.
type HygieneCheckView struct {
	Service             string                    `json:"service"`
	CheckID             string                    `json:"check_id"`
	Kind                string                    `json:"kind"`
	Label               string                    `json:"label"`
	Description         string                    `json:"description,omitempty"`
	CanApply            bool                      `json:"can_apply"`
	Rules               []shared.HygieneRuleField `json:"rules,omitempty"`
	DefaultEverySeconds int                       `json:"default_every_seconds,omitempty"`
	Enabled             bool                      `json:"enabled"`
	RuleValues          map[string]any            `json:"rule_values,omitempty"`
	EverySeconds        int                       `json:"every_seconds,omitempty"`
	LastRunAt           time.Time                 `json:"last_run_at,omitempty"`
	LastError           string                    `json:"last_error,omitempty"`
	LastJobID           string                    `json:"last_job_id,omitempty"`
	PendingCount        int                       `json:"pending_count"`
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

// HygieneApproveRequest is the required JSON body for POST .../approve. The
// caller must echo the revision returned when the opportunity was reviewed so
// a concurrent re-run cannot swap the action between review and execution.
type HygieneApproveRequest struct {
	Revision string `json:"revision"`
}

// HygieneRunResult is the response returned by triggering a hygiene check run.
type HygieneRunResult struct {
	Status        string                      `json:"status"`
	Detected      int                         `json:"detected"`
	Opportunities []shared.CleanupOpportunity `json:"opportunities"`
	Config        shared.HygieneCheckConfig   `json:"config"`
	JobID         string                      `json:"job_id,omitempty"`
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

	h.logInfo(r, "admin_hygiene", "hygiene check updated",
		"service", service, "check_id", checkID, "kind", spec.Kind,
		"enabled", saved.Enabled, "every_seconds", saved.EverySeconds)
	h.auditAdminAction(r, service+"/"+checkID, spec.Kind, "hygiene.check.update")

	view := buildHygieneCheckView(spec, saved, h.Hygiene.PendingCount(service, checkID))
	shared.WriteJSON(w, map[string]any{"check": view, "status": "saved"})
}

func (h *Handlers) handleHygieneRunCheck(w http.ResponseWriter, r *http.Request, service, checkID string) {
	spec, provider, ok := connectors.FindHygieneCheck(h.Connectors, service, checkID)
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

	if h.HygieneRunner != nil {
		res, err := h.HygieneRunner.TriggerHygieneCheck(r.Context(), service, checkID)
		if err != nil {
			h.writeHygieneRunError(w, err)
			return
		}
		h.logInfo(r, "admin_hygiene", "hygiene check run triggered",
			"service", service, "check_id", checkID, "kind", spec.Kind, "job_id", res.JobID)
		h.auditAdminAction(r, service+"/"+checkID, spec.Kind, "hygiene.check.run")
		shared.WriteJSON(w, res)
		return
	}

	rules := cfg.Rules
	if rules == nil {
		rules = shared.DefaultHygieneRules(spec)
	}
	now := time.Now().UTC()
	detected, err := provider.DetectHygiene(r.Context(), checkID, rules)
	if err != nil {
		_, _ = h.Hygiene.RecordCheckRun(service, checkID, now, err.Error(), "")
		h.logWarn(r, "admin_hygiene", "hygiene check run failed",
			"service", service, "check_id", checkID, "error", err)
		h.writeHygieneRunError(w, err)
		return
	}

	for i := range detected {
		if strings.TrimSpace(detected[i].Service) == "" {
			detected[i].Service = service
		}
		if strings.TrimSpace(detected[i].CheckID) == "" {
			detected[i].CheckID = checkID
		}
		if strings.TrimSpace(detected[i].Kind) == "" {
			detected[i].Kind = spec.Kind
		}
		if strings.TrimSpace(detected[i].Status) == "" {
			detected[i].Status = shared.HygieneStatusPending
		}
		if strings.TrimSpace(detected[i].Fingerprint) == "" && len(detected[i].Items) > 0 {
			ids := make([]string, 0, len(detected[i].Items))
			for _, it := range detected[i].Items {
				ids = append(ids, it.ID)
			}
			detected[i].Fingerprint = kinds.HygieneOpportunityFingerprint(service, checkID, ids)
		}
	}

	opps, err := h.Hygiene.SyncCheckOpportunities(service, checkID, spec.Kind, detected)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to persist cleanup opportunities")
		return
	}
	updatedCfg, err := h.Hygiene.RecordCheckRun(service, checkID, now, "", "")
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to record hygiene check run")
		return
	}
	if opps == nil {
		opps = []shared.CleanupOpportunity{}
	}
	h.logInfo(r, "admin_hygiene", "hygiene check completed",
		"service", service, "check_id", checkID, "kind", spec.Kind, "detected", len(detected))
	h.auditAdminAction(r, service+"/"+checkID, spec.Kind, "hygiene.check.run")

	shared.WriteJSON(w, HygieneRunResult{
		Status:        "completed",
		Detected:      len(detected),
		Opportunities: opps,
		Config:        updatedCfg,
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
	if opp.Status != shared.HygieneStatusPending && opp.Status != shared.HygieneStatusFailed {
		shared.WriteJSONError(w, http.StatusConflict, "cleanup opportunity is no longer pending")
		return
	}
	if opp.Revision != revision {
		shared.WriteJSONError(w, http.StatusConflict, hygiene.ErrRevisionMismatch.Error())
		return
	}

	spec, provider, found := connectors.FindHygieneCheck(h.Connectors, opp.Service, opp.CheckID)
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

	claimed, err := h.Hygiene.ClaimOpportunityApplying(id, revision)
	if err != nil {
		h.writeHygieneApplyError(w, err)
		return
	}

	if h.HygieneRunner != nil {
		updated, applyRes, err := h.HygieneRunner.ApproveCleanupOpportunity(r.Context(), claimed, revision)
		if err != nil {
			_, _ = h.Hygiene.RestoreOpportunityPending(id)
			h.writeHygieneApplyError(w, err)
			return
		}
		h.logInfo(r, "admin_hygiene", "cleanup opportunity approved",
			"opportunity_id", updated.ID, "service", updated.Service, "check_id", updated.CheckID, "kind", updated.Kind)
		h.auditAdminAction(r, updated.Service+"/"+updated.CheckID, updated.Kind, "hygiene.opportunity.approve")
		shared.WriteJSON(w, map[string]any{"opportunity": updated, "result": applyRes})
		return
	}

	applyRes, applyErr := provider.ApplyHygiene(r.Context(), claimed)
	if errors.Is(applyErr, connectors.ErrHygieneReadOnly) {
		_, _ = h.Hygiene.RestoreOpportunityPending(id)
		shared.WriteJSONError(w, http.StatusBadRequest, connectors.ErrHygieneReadOnly.Error())
		return
	}
	if applyErr != nil {
		_, _ = h.Hygiene.MarkOpportunityFailed(id, applyErr.Error())
		h.logWarn(r, "admin_hygiene", "cleanup opportunity apply failed",
			"opportunity_id", id, "service", claimed.Service, "check_id", claimed.CheckID, "error", applyErr)
		shared.WriteJSONError(w, http.StatusBadGateway, applyErr.Error())
		return
	}
	if !applyRes.Applied {
		msg := strings.TrimSpace(applyRes.Message)
		if msg == "" {
			msg = "cleanup was not applied"
		}
		_, _ = h.Hygiene.MarkOpportunityFailed(id, msg)
		shared.WriteJSONError(w, http.StatusBadGateway, msg)
		return
	}

	updated, err := h.Hygiene.MarkOpportunityApplied(id)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to mark cleanup opportunity applied")
		return
	}
	h.logInfo(r, "admin_hygiene", "cleanup opportunity applied",
		"opportunity_id", updated.ID, "service", updated.Service, "check_id", updated.CheckID, "kind", updated.Kind)
	h.auditAdminAction(r, updated.Service+"/"+updated.CheckID, updated.Kind, "hygiene.opportunity.approve")
	shared.WriteJSON(w, map[string]any{"opportunity": updated, "result": applyRes})
}

func (h *Handlers) handleHygieneDismissOpportunity(w http.ResponseWriter, r *http.Request, id string) {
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

func (h *Handlers) writeHygieneRunError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, connectors.ErrHygieneCheckNotFound):
		shared.WriteJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, hygiene.ErrStoreDisabled):
		shared.WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		shared.WriteJSONError(w, http.StatusGatewayTimeout, err.Error())
	default:
		shared.WriteJSONError(w, http.StatusBadGateway, err.Error())
	}
}

func (h *Handlers) writeHygieneApplyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, connectors.ErrHygieneReadOnly):
		shared.WriteJSONError(w, http.StatusBadRequest, connectors.ErrHygieneReadOnly.Error())
	case errors.Is(err, hygiene.ErrRevisionRequired):
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, hygiene.ErrRevisionMismatch), errors.Is(err, hygiene.ErrInvalidTransition):
		shared.WriteJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, hygiene.ErrOpportunityNotFound), errors.Is(err, connectors.ErrHygieneCheckNotFound):
		shared.WriteJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, hygiene.ErrStoreDisabled):
		shared.WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
	default:
		shared.WriteJSONError(w, http.StatusBadGateway, err.Error())
	}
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
