package admin

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

// Admin-only sync activity API (issue #443).
//
//	GET /v1/admin/sync/operations  — paginated, filterable recent sync operations
//	GET /v1/admin/sync/summary     — rolled-up sync activity summary over 24h / 7d / 30d
//
// Every route lives behind AdminMiddleware and stays excluded from the published
// API listener allowlist. Provider-free and built-in-kind-free.
//
// No issue numbers in user-facing copy: strings below stay clean; refs live in
// comments only.

// SyncOperationView wraps a durable SyncOperation with human display labels for
// the admin UI.
type SyncOperationView struct {
	syncjobs.SyncOperation
	ServiceLabel string `json:"service_label,omitempty"`
	KindLabel    string `json:"kind_label,omitempty"`
	JobTypeLabel string `json:"job_type_label,omitempty"`
}

// SyncFacetOption is one selectable filter dimension option and its observed
// count in recorded history.
type SyncFacetOption struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	Count int    `json:"count,omitempty"`
}

// SyncOperationFacets lists available services, library kinds, and job types
// derived from configured services, registered runners, and recorded history.
type SyncOperationFacets struct {
	Services []SyncFacetOption `json:"services"`
	Kinds    []SyncFacetOption `json:"kinds"`
	JobTypes []SyncFacetOption `json:"job_types"`
}

// SyncOperationsResponse is the GET /v1/admin/sync/operations payload.
type SyncOperationsResponse struct {
	Enabled    bool                `json:"enabled"`
	Operations []SyncOperationView `json:"operations"`
	Total      int                 `json:"total"`
	Limit      int                 `json:"limit"`
	Offset     int                 `json:"offset"`
	HasMore    bool                `json:"has_more"`
	NextCursor string              `json:"next_cursor,omitempty"`
	Facets     SyncOperationFacets `json:"facets"`
}

// SyncQueueBrief summarizes active queue state alongside sync activity totals.
type SyncQueueBrief struct {
	Enabled bool                `json:"enabled"`
	Workers int                 `json:"workers"`
	Counts  syncjobs.SyncCounts `json:"counts"`
	Paused  []string            `json:"paused,omitempty"`
}

// SyncSummaryGroupView is one labeled breakdown row in GET /v1/admin/sync/summary.
type SyncSummaryGroupView struct {
	Key    string                    `json:"key"`
	Label  string                    `json:"label"`
	Counts syncjobs.SyncEffectCounts `json:"counts"`
}

// SyncSummaryResponse is the GET /v1/admin/sync/summary payload.
type SyncSummaryResponse struct {
	Enabled         bool                      `json:"enabled"`
	Window          string                    `json:"window"`
	Since           time.Time                 `json:"since,omitempty"`
	Until           time.Time                 `json:"until,omitempty"`
	Service         string                    `json:"service,omitempty"`
	Kind            string                    `json:"kind,omitempty"`
	Totals          syncjobs.SyncEffectCounts `json:"totals"`
	Queue           SyncQueueBrief            `json:"queue"`
	ByService       []SyncSummaryGroupView    `json:"by_service"`
	ByKind          []SyncSummaryGroupView    `json:"by_kind"`
	ByJobType       []SyncSummaryGroupView    `json:"by_job_type"`
	RecentMutations []SyncOperationView       `json:"recent_mutations"`
}

// HandleAdminSyncOperations lists recent sync operations newest-first with
// filtering, pagination, and generic filter facets.
// GET /v1/admin/sync/operations
func (h *Handlers) HandleAdminSyncOperations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	now := time.Now().UTC()

	filter, limit, offset, err := parseSyncOperationQuery(q, now)
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	enabled := h.SyncJobs != nil && h.SyncJobs.Enabled()
	facets := h.buildSyncOperationFacets()
	if !enabled {
		shared.WriteJSON(w, SyncOperationsResponse{
			Enabled:    false,
			Operations: []SyncOperationView{},
			Total:      0,
			Limit:      limit,
			Offset:     offset,
			HasMore:    false,
			Facets:     facets,
		})
		return
	}

	page, err := h.SyncJobs.ListOperations(filter)
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	views := make([]SyncOperationView, 0, len(page.Operations))
	for _, op := range page.Operations {
		views = append(views, h.decorateSyncOperation(op))
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = fmt.Sprintf("offset:%d", page.Offset+len(page.Operations))
	}
	shared.WriteJSON(w, SyncOperationsResponse{
		Enabled:    true,
		Operations: views,
		Total:      page.Total,
		Limit:      page.Limit,
		Offset:     page.Offset,
		HasMore:    page.HasMore,
		NextCursor: nextCursor,
		Facets:     facets,
	})
}

// HandleAdminSyncSummary returns rolled-up sync activity totals, breakdowns by
// service / library kind / job type, recent external mutations, and queue brief.
// GET /v1/admin/sync/summary
func (h *Handlers) HandleAdminSyncSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	now := time.Now().UTC()

	window := strings.TrimSpace(q.Get("window"))
	if window == "" {
		window = "24h"
	}
	since, normWindow, err := syncjobs.ResolveSyncWindow(window, now)
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	service := strings.TrimSpace(q.Get("service"))
	kind := strings.TrimSpace(q.Get("kind"))
	queue := h.syncQueueBrief()

	enabled := h.SyncJobs != nil && h.SyncJobs.Enabled()
	if !enabled {
		shared.WriteJSON(w, SyncSummaryResponse{
			Enabled:         false,
			Window:          normWindow,
			Since:           since,
			Service:         service,
			Kind:            kind,
			Queue:           queue,
			ByService:       []SyncSummaryGroupView{},
			ByKind:          []SyncSummaryGroupView{},
			ByJobType:       []SyncSummaryGroupView{},
			RecentMutations: []SyncOperationView{},
		})
		return
	}

	sum, err := h.SyncJobs.SummarizeOperations(syncjobs.SyncOperationSummaryFilter{
		Window:  normWindow,
		Service: service,
		Kind:    kind,
		Since:   since,
	})
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	byService := make([]SyncSummaryGroupView, 0, len(sum.ByService))
	for _, g := range sum.ByService {
		lbl := "Across services"
		if g.Key != "" {
			if disp := h.serviceDisplayName(g.Key); disp != "" {
				lbl = disp
			} else {
				lbl = g.Key
			}
		}
		byService = append(byService, SyncSummaryGroupView{
			Key:    g.Key,
			Label:  lbl,
			Counts: g.Counts,
		})
	}

	byKind := make([]SyncSummaryGroupView, 0, len(sum.ByKind))
	for _, g := range sum.ByKind {
		lbl := "Unscoped"
		if g.Key != "" {
			if disp := h.kindDisplayLabel(g.Key); disp != "" {
				lbl = disp
			} else if g.Key == shared.HygieneKindScope {
				lbl = "Hygiene"
			} else {
				lbl = g.Key
			}
		}
		byKind = append(byKind, SyncSummaryGroupView{
			Key:    g.Key,
			Label:  lbl,
			Counts: g.Counts,
		})
	}

	byJobType := make([]SyncSummaryGroupView, 0, len(sum.ByJobType))
	for _, g := range sum.ByJobType {
		byJobType = append(byJobType, SyncSummaryGroupView{
			Key:    g.Key,
			Label:  syncJobTypeLabel(g.Key),
			Counts: g.Counts,
		})
	}

	recentMut := make([]SyncOperationView, 0, len(sum.RecentMutations))
	for _, op := range sum.RecentMutations {
		recentMut = append(recentMut, h.decorateSyncOperation(op))
	}

	shared.WriteJSON(w, SyncSummaryResponse{
		Enabled:         true,
		Window:          sum.Window,
		Since:           sum.Since,
		Until:           sum.Until,
		Service:         sum.Service,
		Kind:            sum.Kind,
		Totals:          sum.Totals,
		Queue:           queue,
		ByService:       byService,
		ByKind:          byKind,
		ByJobType:       byJobType,
		RecentMutations: recentMut,
	})
}

func parseSyncOperationQuery(q map[string][]string, now time.Time) (syncjobs.SyncOperationFilter, int, int, error) {
	get := func(k string) string {
		vals := q[k]
		if len(vals) == 0 {
			return ""
		}
		return strings.TrimSpace(vals[0])
	}

	effect := strings.ToLower(get("effect"))
	if !shared.IsValidSyncEffectFilter(effect) {
		return syncjobs.SyncOperationFilter{}, 0, 0, fmt.Errorf("invalid effect %q (allowed: all, read, write, delete, write_delete, mutating)", effect)
	}
	outcome := strings.ToLower(get("outcome"))
	if outcome != "" && outcome != shared.SyncEffectFilterAll && !shared.IsValidSyncOutcome(outcome) {
		return syncjobs.SyncOperationFilter{}, 0, 0, fmt.Errorf("invalid outcome %q (allowed: succeeded, partial, failed, canceled)", outcome)
	}
	if outcome == shared.SyncEffectFilterAll {
		outcome = ""
	}

	window := get("window")
	since, _, err := syncjobs.ResolveSyncWindow(window, now)
	if err != nil {
		return syncjobs.SyncOperationFilter{}, 0, 0, err
	}
	if rawSince := get("since"); rawSince != "" {
		t, perr := parseAdminTimestamp(rawSince)
		if perr != nil {
			return syncjobs.SyncOperationFilter{}, 0, 0, fmt.Errorf("invalid since timestamp")
		}
		since = t
	}
	var until time.Time
	if rawUntil := get("until"); rawUntil != "" {
		t, perr := parseAdminTimestamp(rawUntil)
		if perr != nil {
			return syncjobs.SyncOperationFilter{}, 0, 0, fmt.Errorf("invalid until timestamp")
		}
		until = t
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		return syncjobs.SyncOperationFilter{}, 0, 0, fmt.Errorf("since must not be after until")
	}

	limit := syncjobs.DefaultSyncOpListLimit
	if rawLimit := get("limit"); rawLimit != "" {
		n, perr := strconv.Atoi(rawLimit)
		if perr != nil || n < 0 {
			return syncjobs.SyncOperationFilter{}, 0, 0, fmt.Errorf("invalid limit")
		}
		if n > syncjobs.MaxSyncOpListLimit {
			n = syncjobs.MaxSyncOpListLimit
		}
		if n > 0 {
			limit = n
		}
	}

	offset := 0
	if rawOffset := get("offset"); rawOffset != "" {
		n, perr := strconv.Atoi(rawOffset)
		if perr != nil || n < 0 {
			return syncjobs.SyncOperationFilter{}, 0, 0, fmt.Errorf("invalid offset")
		}
		offset = n
	} else if rawCursor := get("cursor"); rawCursor != "" {
		n, perr := decodeSyncOpCursor(rawCursor)
		if perr != nil {
			return syncjobs.SyncOperationFilter{}, 0, 0, perr
		}
		offset = n
	}

	var jobTypes []string
	for _, raw := range q["job_type"] {
		for _, part := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(part); s != "" {
				jobTypes = append(jobTypes, s)
			}
		}
	}

	filter := syncjobs.SyncOperationFilter{
		Service:  get("service"),
		Kind:     get("kind"),
		JobTypes: jobTypes,
		Effect:   effect,
		Outcome:  outcome,
		Since:    since,
		Until:    until,
		Limit:    limit,
		Offset:   offset,
	}
	return filter, limit, offset, nil
}

func parseAdminTimestamp(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", raw)
}

func decodeSyncOpCursor(cursor string) (int, error) {
	c := strings.TrimSpace(cursor)
	c = strings.TrimPrefix(c, "offset:")
	n, err := strconv.Atoi(c)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid cursor")
	}
	return n, nil
}

func (h *Handlers) syncQueueBrief() SyncQueueBrief {
	brief := SyncQueueBrief{
		Enabled: h.SyncJobs != nil && h.SyncJobs.Enabled(),
	}
	if h.SyncWorker != nil {
		brief.Workers = h.SyncWorker.Workers()
	}
	if h.SyncJobs != nil && h.SyncJobs.Enabled() {
		brief.Counts = h.SyncJobs.Counts("", "")
		brief.Paused = h.SyncJobs.Paused()
	}
	return brief
}

func (h *Handlers) decorateSyncOperation(op syncjobs.SyncOperation) SyncOperationView {
	view := SyncOperationView{
		SyncOperation: op,
		JobTypeLabel:  syncJobTypeLabel(op.JobType),
	}
	if svc := strings.TrimSpace(op.Service); svc != "" {
		if disp := h.serviceDisplayName(svc); disp != "" {
			view.ServiceLabel = disp
		} else {
			view.ServiceLabel = svc
		}
	}
	if k := strings.TrimSpace(op.Kind); k != "" {
		if disp := h.kindDisplayLabel(k); disp != "" {
			view.KindLabel = disp
		} else if k == shared.HygieneKindScope {
			view.KindLabel = "Hygiene"
		} else {
			view.KindLabel = k
		}
	}
	return view
}

func (h *Handlers) buildSyncOperationFacets() SyncOperationFacets {
	facets := SyncOperationFacets{
		Services: []SyncFacetOption{},
		Kinds:    []SyncFacetOption{},
		JobTypes: []SyncFacetOption{},
	}

	observed := syncjobs.SyncObservedFacets{}
	if h.SyncJobs != nil && h.SyncJobs.Enabled() {
		observed = h.SyncJobs.ObservedOperationFacets()
	}

	svcMap := make(map[string]SyncFacetOption)
	if h.Host != nil {
		for _, svc := range h.Host.ServiceRows() {
			id := strings.TrimSpace(svc.ID)
			if id == "" {
				continue
			}
			lbl := strings.TrimSpace(svc.Name)
			if lbl == "" {
				lbl = id
			}
			svcMap[id] = SyncFacetOption{ID: id, Label: lbl}
		}
	}
	for _, f := range observed.Services {
		opt, ok := svcMap[f.ID]
		if !ok {
			lbl := h.serviceDisplayName(f.ID)
			if lbl == "" {
				lbl = f.ID
			}
			opt = SyncFacetOption{ID: f.ID, Label: lbl}
		}
		opt.Count = f.Count
		svcMap[f.ID] = opt
	}
	for _, opt := range svcMap {
		facets.Services = append(facets.Services, opt)
	}
	sortFacetOptions(facets.Services)

	kindMap := make(map[string]SyncFacetOption)
	if h.KindCatalog != nil {
		for _, k := range h.KindCatalog.AllLibraryKinds() {
			id := strings.TrimSpace(k.ID)
			if id == "" {
				continue
			}
			lbl := strings.TrimSpace(k.Label)
			if lbl == "" {
				lbl = id
			}
			kindMap[id] = SyncFacetOption{ID: id, Label: lbl}
		}
	}
	for _, f := range observed.Kinds {
		opt, ok := kindMap[f.ID]
		if !ok {
			lbl := h.kindDisplayLabel(f.ID)
			if lbl == "" && f.ID == shared.HygieneKindScope {
				lbl = "Hygiene"
			}
			if lbl == "" {
				lbl = f.ID
			}
			opt = SyncFacetOption{ID: f.ID, Label: lbl}
		}
		opt.Count = f.Count
		kindMap[f.ID] = opt
	}
	for _, opt := range kindMap {
		facets.Kinds = append(facets.Kinds, opt)
	}
	sortFacetOptions(facets.Kinds)

	jtMap := make(map[string]SyncFacetOption)
	addJobType := func(jt string, count int) {
		jt = strings.TrimSpace(jt)
		if jt == "" {
			return
		}
		opt, ok := jtMap[jt]
		if !ok {
			opt = SyncFacetOption{ID: jt, Label: syncJobTypeLabel(jt)}
		}
		if count > 0 {
			opt.Count = count
		}
		jtMap[jt] = opt
	}
	// Seed standard generic operation types plus every registered runner and
	// observed job type so filters stay comprehensive and future-proof.
	for _, jt := range []string{
		syncjobs.SyncJobTypeIngest,
		syncjobs.SyncJobTypeImport,
		syncjobs.SyncJobTypeLocalImport,
		syncjobs.SyncJobTypeMirror,
		syncjobs.SyncJobTypeConverge,
		syncjobs.SyncJobTypeRepair,
		syncjobs.SyncJobTypeFreshness,
		syncjobs.SyncJobTypeCanary,
		syncjobs.SyncJobTypeHygieneCheck,
		syncjobs.SyncJobTypeHygieneApply,
		syncjobs.SyncJobTypeConflictAccept,
	} {
		addJobType(jt, 0)
	}
	if h.SyncConflicts != nil && h.SyncConflicts.Enabled() {
		addJobType(syncjobs.SyncJobTypeConflictReject, 0)
	}
	if h.SyncRunners != nil {
		for _, jt := range h.SyncRunners.JobTypes() {
			addJobType(jt, 0)
		}
	}
	for _, f := range observed.JobTypes {
		addJobType(f.ID, f.Count)
	}
	for _, opt := range jtMap {
		facets.JobTypes = append(facets.JobTypes, opt)
	}
	sortFacetOptions(facets.JobTypes)

	return facets
}

func sortFacetOptions(opts []SyncFacetOption) {
	sort.Slice(opts, func(i, j int) bool {
		li := strings.ToLower(opts[i].Label)
		lj := strings.ToLower(opts[j].Label)
		if li != lj {
			return li < lj
		}
		return opts[i].ID < opts[j].ID
	})
}

func syncJobTypeLabel(jobType string) string {
	switch strings.TrimSpace(jobType) {
	case syncjobs.SyncJobTypeIngest:
		return "Ingest"
	case syncjobs.SyncJobTypeImport:
		return "Import snapshot"
	case syncjobs.SyncJobTypeLocalImport:
		return "Local import"
	case syncjobs.SyncJobTypeMirror:
		return "Mirror"
	case syncjobs.SyncJobTypeConverge:
		return "Converge"
	case syncjobs.SyncJobTypeRepair:
		return "Repair"
	case syncjobs.SyncJobTypeFreshness:
		return "Freshness check"
	case syncjobs.SyncJobTypeCanary:
		return "Canary"
	case syncjobs.SyncJobTypeHygieneCheck:
		return "Hygiene check"
	case syncjobs.SyncJobTypeHygieneApply:
		return "Hygiene apply"
	case syncjobs.SyncJobTypeConflictAccept:
		return "Conflict accept"
	case syncjobs.SyncJobTypeConflictReject:
		return "Conflict reject"
	case syncjobs.SyncJobTypeDeletePropagate:
		return "Delete propagation"
	case syncjobs.SyncJobTypeTombstoneCreate:
		return "Tombstone recorded"
	case syncjobs.SyncJobTypeTombstoneRestore:
		return "Tombstone restored"
	case syncjobs.SyncJobTypeTombstoneDismiss:
		return "Tombstone dismissed"
	case shared.HygieneKindScope:
		return "Hygiene"
	default:
		s := strings.TrimSpace(jobType)
		if s == "" {
			return ""
		}
		words := strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(s))
		for i, w := range words {
			if len(w) > 0 {
				words[i] = strings.ToUpper(w[:1]) + strings.ToLower(w[1:])
			}
		}
		return strings.Join(words, " ")
	}
}
