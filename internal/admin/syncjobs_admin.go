package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

// Admin sync surface (issue #227). Read model for the queue plus on-demand
// enqueue/cancel so the operator can see what is syncing and start work
// without a client-side batch loop. Admin-scoped like the rest of
// /v1/admin — agent credentials never reach these writes (issue #181).
//
// No issue numbers in user-facing copy: strings below stay clean; refs live
// in comments only.

// SyncStatus is the GET /v1/admin/sync response.
type SyncStatus struct {
	Enabled   bool                           `json:"enabled"`
	Workers   int                            `json:"workers"`
	StorePath string                         `json:"store_path,omitempty"`
	Kinds     []string                       `json:"kinds,omitempty"`
	Counts    syncjobs.SyncCounts            `json:"counts"`
	ByKind    map[string]syncjobs.SyncCounts `json:"by_kind,omitempty"`
	ByJobType map[string]syncjobs.SyncCounts `json:"by_job_type,omitempty"`
	// Freshness is the copy ledger's per-kind status rollup (phase 2): the
	// data an operator needs to see where their copies stand.
	Freshness []copies.Freshness `json:"freshness,omitempty"`
	// Schedules lists the recurring job templates feeding the queue.
	Schedules []syncjobs.SyncSchedule `json:"schedules,omitempty"`
	// Paused lists active pause scopes ("global" and/or service ids).
	Paused []string           `json:"paused,omitempty"`
	Jobs   []syncjobs.SyncJob `json:"jobs"`
	// TombstoneCount is the number of active sync tombstones (issue #369).
	TombstoneCount int `json:"tombstone_count,omitempty"`
}

// SyncPauseRequest is the body for POST /v1/admin/sync/pause|resume.
// An empty service pauses or resumes the whole queue.
type SyncPauseRequest struct {
	Service string `json:"service,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// SyncEnqueueRequest is the POST /v1/admin/sync body.
type SyncEnqueueRequest struct {
	Kind      string         `json:"kind"`
	JobType   string         `json:"job_type"`
	Service   string         `json:"service,omitempty"`
	Trigger   string         `json:"trigger,omitempty"`
	EntityKey string         `json:"entity_key,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// HandleAdminSync reports queue state (GET) or enqueues work (POST).
func (h *Handlers) HandleAdminSync(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.writeSyncStatus(w, r)
	case http.MethodPost:
		h.handleSyncEnqueue(w, r)
	default:
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handlers) writeSyncStatus(w http.ResponseWriter, r *http.Request) {
	store := h.SyncJobs
	status := SyncStatus{
		Enabled: store != nil && store.Enabled(),
		Jobs:    []syncjobs.SyncJob{},
	}
	if h.SyncWorker != nil {
		status.Workers = h.SyncWorker.Workers()
	}
	if store != nil {
		status.StorePath = store.Path()
		status.Counts = store.Counts("", "")
		status.Jobs = store.List(syncQueueFilterFromQuery(r))
		// Global breakdown from the whole table, matching Counts — not the
		// recent-job window, which would under-report quiet kinds.
		if b := store.Breakdown(); len(b.ByKind) > 0 {
			status.ByKind = b.ByKind
			status.ByJobType = b.ByJobType
		}
	}
	if h.Copies != nil {
		status.Freshness = h.Copies.FreshnessRollup()
	}
	if h.SyncSchedules != nil {
		status.Schedules = h.SyncSchedules.List()
	}
	if store != nil && store.Enabled() {
		status.Paused = store.Paused()
	}
	if h.SyncRunners != nil {
		status.Kinds = h.SyncRunners.Kinds()
	}
	if h.SyncTombstones != nil && h.SyncTombstones.Enabled() {
		status.TombstoneCount = h.SyncTombstones.ActiveCount()
	}
	shared.WriteJSON(w, status)
}

func syncQueueFilterFromQuery(r *http.Request) syncjobs.SyncFilter {
	f := syncjobs.SyncFilter{Limit: 50}
	if r == nil || r.URL == nil {
		return f
	}
	q := r.URL.Query()
	f.Kind = strings.TrimSpace(q.Get("kind"))
	f.JobType = strings.TrimSpace(q.Get("job_type"))
	f.Service = strings.TrimSpace(q.Get("service"))
	f.State = strings.TrimSpace(q.Get("state"))
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 200 {
				n = 200
			}
			f.Limit = n
		}
	}
	return f
}

// HandleAdminSyncPause holds work for a scope: POST /v1/admin/sync/pause
// Body: {"service":"spotify","reason":"quota"}; an empty service pauses the
// whole queue. Queued work for the scope moves to `paused` and new enqueues
// land there too. In-flight steps keep running — cancel them individually if
// they must stop.
func (h *Handlers) HandleAdminSyncPause(w http.ResponseWriter, r *http.Request) {
	h.handleSyncPause(w, r, true)
}

// HandleAdminSyncResume re-arms a paused scope:
// POST /v1/admin/sync/resume. Its `paused` jobs go back to `queued`.
func (h *Handlers) HandleAdminSyncResume(w http.ResponseWriter, r *http.Request) {
	h.handleSyncPause(w, r, false)
}

func (h *Handlers) handleSyncPause(w http.ResponseWriter, r *http.Request, pause bool) {
	if r.Method != http.MethodPost {
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.SyncJobs == nil || !h.SyncJobs.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "sync queue disabled")
		return
	}
	var req SyncPauseRequest
	if r.Body != nil {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				shared.WriteBodyReadError(w, err)
				return
			}
			if r.ContentLength != 0 {
				shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
				return
			}
		}
	}
	scope := strings.TrimSpace(req.Service)
	if scope == "" {
		scope = syncjobs.SyncPauseScopeGlobal
	}
	var err error
	if pause {
		err = h.SyncJobs.Pause(scope, req.Reason)
	} else {
		err = h.SyncJobs.Resume(scope)
	}
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to update sync pause")
		return
	}
	shared.WriteJSON(w, map[string]any{
		"paused": h.SyncJobs.Paused(),
		"scope":  scope,
		"counts": h.SyncJobs.Counts("", ""),
	})
}

// HandleAdminSyncSchedule toggles a recurring template:
// POST /v1/admin/sync/schedules/{id}/enable | /disable
func (h *Handlers) HandleAdminSyncSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.SyncSchedules == nil || !h.SyncSchedules.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "sync schedules disabled")
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/admin/sync/schedules/"), "/")
	enable := true
	switch {
	case strings.HasSuffix(path, "/enable"):
		path = strings.TrimSuffix(path, "/enable")
	case strings.HasSuffix(path, "/disable"):
		path = strings.TrimSuffix(path, "/disable")
		enable = false
	default:
		shared.WriteJSONError(w, http.StatusNotFound, "unknown sync schedule action")
		return
	}
	id := strings.TrimSpace(path)
	if id == "" {
		shared.WriteJSONError(w, http.StatusBadRequest, "schedule id required")
		return
	}
	var sid int64
	for _, ch := range id {
		if ch < '0' || ch > '9' {
			shared.WriteJSONError(w, http.StatusBadRequest, "schedule id must be numeric")
			return
		}
		sid = sid*10 + int64(ch-'0')
	}
	sc, ok, err := h.SyncSchedules.SetEnabled(sid, enable)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to update sync schedule")
		return
	}
	if !ok {
		shared.WriteJSONError(w, http.StatusNotFound, "unknown sync schedule")
		return
	}
	shared.WriteJSON(w, sc)
}

func (h *Handlers) handleSyncEnqueue(w http.ResponseWriter, r *http.Request) {
	if h.SyncJobs == nil || !h.SyncJobs.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "sync queue disabled")
		return
	}
	var req SyncEnqueueRequest
	if r.Body != nil {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				shared.WriteBodyReadError(w, err)
				return
			}
			if r.ContentLength != 0 {
				shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
				return
			}
		}
	}
	req.Kind = strings.TrimSpace(req.Kind)
	req.JobType = strings.TrimSpace(req.JobType)
	if req.Kind == "" || req.JobType == "" {
		shared.WriteJSONError(w, http.StatusBadRequest, "kind and job_type are required")
		return
	}
	if req.JobType == syncjobs.SyncJobTypeHygieneApply {
		shared.WriteJSONError(w, http.StatusBadRequest,
			"hygiene_apply requires explicit approval via /v1/admin/hygiene/opportunities/{id}/approve")
		return
	}
	if h.SyncRunners != nil {
		if _, ok := h.SyncRunners.For(req.Kind, req.JobType); !ok {
			shared.WriteJSONError(w, http.StatusBadRequest,
				"no sync runner for kind="+req.Kind+" job_type="+req.JobType)
			return
		}
	}

	entityKey := strings.TrimSpace(req.EntityKey)
	if entityKey == "" {
		// Whole-collection work dedupes on the service so repeat clicks do
		// not stack duplicate ingest runs.
		entityKey = strings.TrimSpace(req.Service)
	}
	enq := syncjobs.NewSyncEnqueue(req.Kind, req.JobType, req.Service, entityKey, req.Payload)
	if trig := strings.TrimSpace(req.Trigger); trig != "" && shared.IsValidSyncTrigger(trig) {
		enq.Trigger = shared.NormalizeSyncTrigger(trig)
	} else if req.JobType == syncjobs.SyncJobTypeIngest {
		enq.Trigger = shared.SyncTriggerSyncNow
	} else {
		enq.Trigger = shared.SyncTriggerManual
	}
	job, err := h.SyncJobs.Enqueue(enq)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to enqueue sync job")
		return
	}
	if h.SyncWorker != nil {
		h.SyncWorker.Kick()
	}
	shared.WriteJSON(w, job)
}

// HandleAdminSyncCancel parks a queued or running job: POST /v1/admin/sync/{id}/cancel
func (h *Handlers) HandleAdminSyncCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.SyncJobs == nil || !h.SyncJobs.Enabled() {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "sync queue disabled")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/admin/sync/")
	id = strings.TrimSuffix(strings.Trim(id, "/"), "/cancel")
	id = strings.TrimSpace(id)
	if id == "" {
		shared.WriteJSONError(w, http.StatusBadRequest, "job id required")
		return
	}
	job, opRecorded, err := h.SyncJobs.CancelJobWithOpInfo(id)
	if errors.Is(err, syncjobs.ErrSyncJobNotFound) {
		shared.WriteJSONError(w, http.StatusNotFound, "unknown sync job")
		return
	}
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to cancel sync job")
		return
	}
	// Stop the in-flight step too — parking the row alone would let a runner
	// keep working on work the operator just cancelled.
	inFlight := h.SyncWorker != nil && h.SyncWorker.CancelJob(id)
	if !opRecorded && !inFlight && job.State == syncjobs.SyncJobCanceled {
		h.SyncJobs.RecordCanceledOperation(job)
	}
	// Restore an in-progress opportunity back to pending only for an explicit
	// durable cancellation of its active hygiene_apply job. Worker shutdown and
	// lease loss keep status=applying so a retry can never execute a changed
	// proposal.
	if h.Hygiene != nil && h.Hygiene.Enabled() && job.JobType == syncjobs.SyncJobTypeHygieneApply && job.State == syncjobs.SyncJobCanceled {
		p := syncjobs.ParseHygieneApplyPayload(job.Payload)
		if !p.DryRun && p.OpportunityID != "" {
			approvedRev, approvedJobID, ok := h.Hygiene.GetOpportunityApproval(p.OpportunityID)
			if ok && ((approvedJobID != "" && approvedJobID == job.ID) || (approvedJobID == "" && approvedRev != "" && p.Revision == approvedRev)) {
				_, _ = h.Hygiene.RestoreOpportunityPending(p.OpportunityID)
			}
		}
	}
	shared.WriteJSON(w, job)
}
