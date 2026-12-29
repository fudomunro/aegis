package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

// Admin sync tombstone surface (issue #369). Strictly admin-only behind
// AdminMiddleware and excluded from the published API listener allowlist.
// Provider-free and built-in-kind-free: per-kind delete semantics are read from
// the kind registry's converge declarations.
//
//	GET  /v1/admin/sync/tombstones[?status=active|all|restorable|...][&kind=][&service=][&entity_key=][&limit=]
//	POST /v1/admin/sync/tombstones                        — create tombstone (optional delete_on_hub, propagate, dry_run)
//	POST /v1/admin/sync/tombstones/{id}/propagate         — enqueue delete propagation (optional dry_run, force_service)
//	POST /v1/admin/sync/tombstones/{id}/restore           — restore from snapshot or surviving member (optional from_service)
//	POST /v1/admin/sync/tombstones/{id}/dismiss           — dismiss a pending tombstone without deleting
//
// No issue numbers in user-facing copy: strings below stay clean; refs live
// in comments only.

// TombstoneView decorates one durable SyncTombstone with server-evaluated
// recovery eligibility for the admin UI.
type TombstoneView struct {
	shared.SyncTombstone
	CanRestore bool `json:"can_restore"`
}

func tombstoneViewOf(t shared.SyncTombstone, now time.Time) TombstoneView {
	return TombstoneView{
		SyncTombstone: t,
		CanRestore:    t.CanRestore(now),
	}
}

// HandleAdminSyncTombstones serves sync tombstone listing and lifecycle actions.
func (h *Handlers) HandleAdminSyncTombstones(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/admin/sync/tombstones"), "/")

	switch r.Method {
	case http.MethodGet:
		if path != "" {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleListTombstones(w, r)
	case http.MethodPost:
		if path == "" {
			h.handleCreateTombstone(w, r)
			return
		}
		h.handleTombstoneAction(w, r, path)
	default:
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handlers) handleListTombstones(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 200 {
				n = 200
			}
			limit = n
		}
	}
	includeExpired := strings.EqualFold(strings.TrimSpace(q.Get("include_expired")), "true") ||
		strings.TrimSpace(q.Get("include_expired")) == "1"

	enabled := h.SyncTombstones != nil && h.SyncTombstones.Enabled()
	views := []TombstoneView{}
	retentionDays := shared.DefaultTombstoneRetentionDays
	if enabled {
		retentionDays = int(h.SyncTombstones.Retention() / (24 * time.Hour))
		if retentionDays <= 0 {
			retentionDays = shared.DefaultTombstoneRetentionDays
		}
		now := time.Now().UTC()
		for _, ts := range h.SyncTombstones.List(syncjobs.TombstoneFilter{
			Status:         strings.TrimSpace(q.Get("status")),
			Kind:           strings.ToLower(strings.TrimSpace(q.Get("kind"))),
			Service:        strings.TrimSpace(q.Get("service")),
			EntityKey:      strings.TrimSpace(q.Get("entity_key")),
			IncludeExpired: includeExpired,
			Limit:          limit,
		}) {
			views = append(views, tombstoneViewOf(ts, now))
		}
	}
	shared.WriteJSON(w, map[string]any{
		"enabled":          enabled,
		"tombstones":       views,
		"delete_semantics": h.declaredDeleteSemantics(),
		"retention_days":   retentionDays,
	})
}

func (h *Handlers) handleCreateTombstone(w http.ResponseWriter, r *http.Request) {
	if h.SyncTombstones == nil || !h.SyncTombstones.Enabled() || h.Tombstones == nil {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "sync tombstones disabled")
		return
	}
	var req syncjobs.SyncTombstoneCreateRequest
	if r.Body != nil {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				shared.WriteBodyReadError(w, err)
				return
			}
			shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	res, err := h.Tombstones.CreateTombstone(r.Context(), req)
	if err != nil {
		h.writeTombstoneError(w, err)
		return
	}
	if !req.DryRun && h.Host != nil {
		target := strings.TrimSpace(req.SourceService)
		if target == "" {
			target = res.Tombstone.SourceService
		}
		h.Host.AuditAdminAction(r, target, res.Tombstone.Kind, "sync.tombstone.create")
		if res.HubDeleted {
			h.Host.InvalidateLibraryKind(res.Tombstone.Kind)
			if target != "" {
				h.Host.InvalidateService(target)
			}
		}
	}
	if res.PropagationJob != nil && h.SyncWorker != nil {
		h.SyncWorker.Kick()
	}
	if req.DryRun {
		shared.WriteJSON(w, res)
		return
	}
	shared.WriteJSONStatus(w, http.StatusCreated, res)
}

func (h *Handlers) handleTombstoneAction(w http.ResponseWriter, r *http.Request, path string) {
	if h.SyncTombstones == nil || !h.SyncTombstones.Enabled() || h.Tombstones == nil {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "sync tombstones disabled")
		return
	}
	var id, action string
	switch {
	case strings.HasSuffix(path, "/propagate"):
		id = strings.TrimSpace(strings.TrimSuffix(path, "/propagate"))
		action = "propagate"
	case strings.HasSuffix(path, "/restore"):
		id = strings.TrimSpace(strings.TrimSuffix(path, "/restore"))
		action = "restore"
	case strings.HasSuffix(path, "/dismiss"):
		id = strings.TrimSpace(strings.TrimSuffix(path, "/dismiss"))
		action = "dismiss"
	default:
		shared.WriteJSONError(w, http.StatusNotFound, "unknown sync tombstone action")
		return
	}
	if id == "" {
		shared.WriteJSONError(w, http.StatusBadRequest, "tombstone id required")
		return
	}

	switch action {
	case "propagate":
		var req struct {
			DryRun       bool   `json:"dry_run"`
			ForceService string `json:"force_service"`
		}
		if !decodeOptionalTombstoneBody(w, r, &req) {
			return
		}
		res, err := h.Tombstones.PropagateTombstone(r.Context(), id, req.DryRun, req.ForceService)
		if err != nil {
			h.writeTombstoneError(w, err)
			return
		}
		if !req.DryRun && h.Host != nil {
			h.Host.AuditAdminAction(r, res.Tombstone.SourceService, res.Tombstone.Kind, "sync.tombstone.propagate")
		}
		if res.Job != nil && h.SyncWorker != nil {
			h.SyncWorker.Kick()
		}
		shared.WriteJSON(w, res)

	case "restore":
		var req syncjobs.RestoreTombstoneRequest
		if !decodeOptionalTombstoneBody(w, r, &req) {
			return
		}
		res, err := h.Tombstones.RestoreTombstone(r.Context(), id, req)
		if err != nil {
			h.writeTombstoneError(w, err)
			return
		}
		if h.Host != nil {
			h.Host.AuditAdminAction(r, res.Tombstone.SourceService, res.Tombstone.Kind, "sync.tombstone.restore")
			h.Host.InvalidateLibraryKind(res.Tombstone.Kind)
			if res.Tombstone.SourceService != "" {
				h.Host.InvalidateService(res.Tombstone.SourceService)
			}
		}
		if res.ConvergeJob != nil && h.SyncWorker != nil {
			h.SyncWorker.Kick()
		}
		shared.WriteJSON(w, res)

	case "dismiss":
		var req struct {
			Note string `json:"note"`
		}
		if !decodeOptionalTombstoneBody(w, r, &req) {
			return
		}
		ts, err := h.Tombstones.DismissTombstone(id, req.Note)
		if err != nil {
			h.writeTombstoneError(w, err)
			return
		}
		if h.Host != nil {
			h.Host.AuditAdminAction(r, ts.SourceService, ts.Kind, "sync.tombstone.dismiss")
		}
		shared.WriteJSON(w, ts)
	}
}

func decodeOptionalTombstoneBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			shared.WriteBodyReadError(w, err)
			return false
		}
		if r.ContentLength != 0 {
			shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return false
		}
	}
	return true
}

func (h *Handlers) writeTombstoneError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, syncjobs.ErrTombstoneStoreDisabled):
		shared.WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, syncjobs.ErrTombstoneNotFound):
		shared.WriteJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, syncjobs.ErrTombstoneExpired),
		errors.Is(err, syncjobs.ErrTombstoneAlreadyRestored):
		shared.WriteJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, syncjobs.ErrSyncTerminal):
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, syncjobs.ErrSyncQueueDisabled):
		shared.WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
	default:
		shared.WriteJSONError(w, http.StatusBadGateway, err.Error())
	}
}

// declaredDeleteSemantics derives per-kind delete semantics from the registered
// kind catalog (falling back to built-in registry static declarations when no
// catalog is wired) without hardcoding any built-in kind name.
func (h *Handlers) declaredDeleteSemantics() map[string]kinds.DeleteSemantics {
	out := make(map[string]kinds.DeleteSemantics)
	if h != nil && h.KindCatalog != nil {
		for _, def := range h.KindCatalog.AllLibraryKinds() {
			k, ok := h.KindCatalog.RegistryKind(def.ID)
			if !ok || k == nil {
				continue
			}
			plan := k.Converge()
			if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported {
				continue
			}
			out[def.ID] = plan.DeleteOps.Semantics
		}
		if len(out) > 0 {
			return out
		}
	}
	return kinds.ConvergeDeleteSemantics()
}
