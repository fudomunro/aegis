package syncjobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/library"
	"github.com/fudomunro/aegis/internal/shared"
)

// Delete propagation via tombstones (issue #369). Kind-agnostic engine:
// iterates kind-owned ConvergePlan.DeleteOps without naming any built-in kind
// or provider.
//
// Safety invariants:
//   - Read-only members (local import stores) and read-only kinds are never
//     deleted.
//   - Copy ledger rows are updated to status='deleted' (deleted on purpose),
//     never deleted from copy_records.
//   - Tombstones survive the upstream delete for their retention window so
//     operators can undo a propagated delete from snapshot or a surviving copy.
//   - Any member copy that diverged (etag mismatch, rename, reorder, added
//     items) raises a manual sync_conflicts row (field="delete") rather than
//     being destroyed silently.

// SyncTombstoneCreateRequest describes an admin-initiated hub delete and/or
// tombstone creation (issue #369).
type SyncTombstoneCreateRequest struct {
	Kind          string `json:"kind"`
	SourceService string `json:"source_service,omitempty"`
	SourceID      string `json:"source_id,omitempty"`
	EntityKey     string `json:"entity_key,omitempty"`
	ItemKey       string `json:"item_key,omitempty"`
	Subject       string `json:"subject,omitempty"`
	ETag          string `json:"etag,omitempty"`
	DeleteMode    string `json:"delete_mode,omitempty"`
	DeleteOnHub   bool   `json:"delete_on_hub,omitempty"`
	Propagate     bool   `json:"propagate,omitempty"`
	Force         bool   `json:"force,omitempty"`
	DryRun        bool   `json:"dry_run,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Source        string `json:"source,omitempty"`
}

// SyncTombstoneCreateResult is the response returned after creating a
// tombstone (and optionally deleting on the canonical home / enqueueing
// propagation).
type SyncTombstoneCreateResult struct {
	Tombstone      shared.SyncTombstone `json:"tombstone"`
	HubDeleted     bool                 `json:"hub_deleted,omitempty"`
	PropagationJob *SyncJob             `json:"propagation_job,omitempty"`
	Note           string               `json:"note,omitempty"`
}

// PropagateTombstoneResult is returned when enqueuing or evaluating delete
// propagation for a tombstone.
type PropagateTombstoneResult struct {
	Tombstone       shared.SyncTombstone `json:"tombstone"`
	Job             *SyncJob             `json:"job,omitempty"`
	EligibleTargets []string             `json:"eligible_targets,omitempty"`
	Note            string               `json:"note,omitempty"`
}

// RestoreTombstoneRequest configures tombstone recovery (issue #369).
type RestoreTombstoneRequest struct {
	FromService string `json:"from_service,omitempty"`
}

// RestoreTombstoneResult is returned after undoing a tombstone.
type RestoreTombstoneResult struct {
	Tombstone    shared.SyncTombstone `json:"tombstone"`
	RestoredFrom string               `json:"restored_from,omitempty"` // "snapshot" | "existing_hub" | "<service_id>"
	ConvergeJob  *SyncJob             `json:"converge_job,omitempty"`
	Note         string               `json:"note,omitempty"`
}

// CreateTombstone executes the safe hub-delete → tombstone → optional
// propagation flow (issue #369). Never targets read-only local import stores
// or non-sync kinds.
func (r *Runners) CreateTombstone(ctx context.Context, req SyncTombstoneCreateRequest) (SyncTombstoneCreateResult, error) {
	if r == nil || r.Tombstones == nil || !r.Tombstones.Enabled() {
		return SyncTombstoneCreateResult{}, ErrTombstoneStoreDisabled
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: kind is required", ErrSyncTerminal)
	}
	plan := r.planFor(kind)
	if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: kind %q does not support sync delete propagation", ErrSyncTerminal, kind)
	}
	hub, members := r.syncGroup(kind)
	sourceService := strings.TrimSpace(req.SourceService)
	if sourceService == "" {
		sourceService = hub
	}
	if sourceService == "" {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: no canonical home designated for %s", ErrSyncTerminal, kind)
	}
	if connectors.LocalImportStoreIDs()[sourceService] {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: read-only local import store %q cannot participate in delete propagation", ErrSyncTerminal, sourceService)
	}
	if strings.EqualFold(sourceService, "sample") || strings.HasPrefix(strings.ToLower(sourceService), "sample-") {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: sample source %q cannot participate in delete propagation", ErrSyncTerminal, sourceService)
	}
	if hub != "" && sourceService != hub {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: delete propagation originates on the canonical home (%q), not %q", ErrSyncTerminal, hub, sourceService)
	}
	if r.Host != nil && r.Host.ServiceBlocked(sourceService) {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: service %q is missing or blocked", ErrSyncTerminal, sourceService)
	}

	deleteMode := strings.ToLower(strings.TrimSpace(req.DeleteMode))
	if deleteMode == "" && r.Host != nil {
		_, relMode := r.Host.SyncDeletePolicy(kind)
		deleteMode = relMode
	}
	if deleteMode == "" {
		deleteMode = plan.DeleteOps.Semantics.Mode
	}
	if deleteMode == "" {
		deleteMode = shared.TombstoneDeleteModeEntity
	}
	if !tombstoneModeAllowed(plan.DeleteOps.Semantics, deleteMode) {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: delete mode %q is not supported for %s (allowed: %s)",
			ErrSyncTerminal, deleteMode, kind, strings.Join(plan.DeleteOps.Semantics.SupportedModes, ", "))
	}

	sourceID := strings.TrimSpace(req.SourceID)
	entityKey := strings.TrimSpace(req.EntityKey)
	itemKey := strings.TrimSpace(req.ItemKey)
	subject := strings.TrimSpace(req.Subject)

	// Derive a stable entity key when caller provided source_id without entity_key.
	if entityKey == "" && sourceID != "" {
		if plan.DeleteOps.Semantics.ItemLevelOnly {
			entityKey = kinds.ItemEntityKey(kind, sourceID)
			if itemKey == "" {
				itemKey = sourceID
			}
		} else {
			entityKey = library.MirrorEntityKey(kind, sourceService, sourceID)
		}
	}
	if entityKey == "" && subject != "" {
		if strings.HasPrefix(subject, kind+":") || strings.HasPrefix(subject, "liked:") {
			// Caller supplied a full entity key in subject: use it directly so it
			// is never double-prefixed (e.g. kind:kind:key).
			entityKey = subject
		} else {
			entityKey = kinds.ItemEntityKey(kind, subject)
			if itemKey == "" && plan.DeleteOps.Semantics.ItemLevelOnly {
				itemKey = subject
			}
		}
	}
	if entityKey == "" {
		return SyncTombstoneCreateResult{}, fmt.Errorf("%w: entity_key, source_id, or subject is required", ErrSyncTerminal)
	}

	startedAt := time.Now().UTC()
	var snapshot json.RawMessage
	if plan.DeleteOps.CaptureSnapshot != nil {
		if snap, capSubject, err := plan.DeleteOps.CaptureSnapshot(ctx, sourceService, sourceID, entityKey, itemKey); err == nil {
			snapshot = snap
			if subject == "" {
				subject = capSubject
			}
		}
	}
	// Enrich metadata from existing copy-ledger rows when caller omitted fields.
	if r.Copies != nil && r.Copies.Enabled() {
		for _, row := range r.Copies.GetByEntity(kind, entityKey) {
			if row.SourceService == sourceService || row.Service == sourceService {
				if sourceID == "" && row.SourceID != "" {
					sourceID = row.SourceID
				}
				if subject == "" && row.Version.Name != "" {
					subject = row.Version.Name
				}
				if len(snapshot) == 0 && row.ExternalID == sourceService {
					// Keep metadata if no live snapshot was captured.
				}
			}
		}
	}

	if req.DryRun {
		eligible := r.eligibleDeleteTargets(kind, plan, sourceService, members)
		reason := fmt.Sprintf("Dry run: would record tombstone for %q (%s)", subjectOrKey(subject, entityKey), deleteMode)
		if req.DeleteOnHub {
			reason += " and delete on " + sourceService
		}
		if req.Propagate && len(eligible) > 0 {
			reason += fmt.Sprintf(", then propagate to %d member(s)", len(eligible))
		}
		r.recordTombstoneOperation(kind, sourceService, "", SyncJobTypeTombstoneCreate,
			shared.SyncTriggerManual, shared.SyncEffectRead, true, shared.SyncOutcomeSucceeded,
			shared.SyncOperationCounts{Examined: 1}, reason, "", "", startedAt, time.Now().UTC())
		return SyncTombstoneCreateResult{
			Tombstone: shared.SyncTombstone{
				Kind:          kind,
				SourceService: sourceService,
				SourceID:      sourceID,
				EntityKey:     entityKey,
				ItemKey:       itemKey,
				ExternalID:    sourceID,
				Subject:       subject,
				DeleteMode:    deleteMode,
				Status:        shared.TombstoneStatusPending,
				Source:        shared.NormalizeTombstoneSource(req.Source),
				Reason:        reason,
			},
			Note: reason,
		}, nil
	}

	hubDeleted := false
	if req.DeleteOnHub {
		if plan.DeleteOps.DeleteOnHub == nil {
			return SyncTombstoneCreateResult{}, fmt.Errorf("%w: canonical home %q does not support deleting %s", ErrSyncTerminal, sourceService, kind)
		}
		alreadyGone, err := plan.DeleteOps.DeleteOnHub(ctx, sourceService, sourceID, entityKey, itemKey, strings.TrimSpace(req.ETag), deleteMode, snapshot)
		if err != nil {
			r.recordTombstoneOperation(kind, sourceService, "", SyncJobTypeTombstoneCreate,
				shared.SyncTriggerManual, shared.SyncEffectDelete, false, shared.SyncOutcomeFailed,
				shared.SyncOperationCounts{Examined: 1, Failed: 1},
				fmt.Sprintf("Failed to delete %q on %s", subjectOrKey(subject, entityKey), sourceService),
				scrubSignalError(err.Error()), "", startedAt, time.Now().UTC())
			return SyncTombstoneCreateResult{}, planErr(err)
		}
		hubDeleted = true
		_ = alreadyGone
		if r.Copies != nil && r.Copies.Enabled() {
			_, _ = r.Copies.MarkEntityDeleted(kind, entityKey, sourceService, "deleted on canonical home via sync tombstone")
			if sourceID != "" {
				_, _ = r.Copies.MarkSourceDeleted(kind, sourceService, sourceID, "deleted on canonical home via sync tombstone")
			}
		}
		if r.Host != nil {
			r.Host.InvalidateService(sourceService)
			r.Host.InvalidateLibraryKind(kind)
			r.Host.AuditSyncAction(sourceService, kind, "sync.tombstone.hub_deleted", true)
		}
	}

	src := shared.NormalizeTombstoneSource(req.Source)
	if strings.TrimSpace(req.Source) == "" {
		if req.DeleteOnHub {
			src = shared.TombstoneSourceAdminDelete
		} else {
			src = shared.TombstoneSourceManual
		}
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		if req.DeleteOnHub {
			reason = fmt.Sprintf("deleted on canonical home (%s)", sourceService)
		} else {
			reason = fmt.Sprintf("tombstone recorded for canonical home (%s)", sourceService)
		}
	}

	eligible := r.eligibleDeleteTargets(kind, plan, sourceService, members)
	initialStatus := shared.TombstoneStatusPending
	if req.Propagate && len(eligible) == 0 {
		initialStatus = shared.TombstoneStatusPropagated
	}

	ts, err := r.Tombstones.Upsert(shared.SyncTombstone{
		Kind:          kind,
		SourceService: sourceService,
		SourceID:      sourceID,
		EntityKey:     entityKey,
		ItemKey:       itemKey,
		ExternalID:    sourceID,
		Subject:       subject,
		DeleteMode:    deleteMode,
		Status:        initialStatus,
		Source:        src,
		Reason:        reason,
		Snapshot:      snapshot,
		MemberStates:  map[string]shared.TombstoneMemberResult{},
	})
	if err != nil {
		return SyncTombstoneCreateResult{}, err
	}

	opEffect := shared.SyncEffectRead
	opCounts := shared.SyncOperationCounts{Examined: 1}
	opSummary := fmt.Sprintf("Recorded sync tombstone for %q on %s", subjectOrKey(ts.Subject, ts.EntityKey), sourceService)
	if hubDeleted {
		opEffect = shared.SyncEffectDelete
		opCounts.Deleted = 1
		opSummary = fmt.Sprintf("Deleted %q on %s and recorded sync tombstone", subjectOrKey(ts.Subject, ts.EntityKey), sourceService)
	}
	r.recordTombstoneOperation(kind, sourceService, "", SyncJobTypeTombstoneCreate,
		shared.SyncTriggerManual, opEffect, false, shared.SyncOutcomeSucceeded,
		opCounts, opSummary, "", "", startedAt, time.Now().UTC())

	var jobPtr *SyncJob
	note := "Tombstone recorded (pending propagation)."
	if ts.Status == shared.TombstoneStatusPropagated && req.Propagate {
		note = "Tombstone recorded; no write-capable members eligible for delete propagation."
	} else if req.Propagate && len(eligible) > 0 {
		propRes, perr := r.PropagateTombstone(ctx, ts.ID, false, "")
		if perr != nil {
			note = "Tombstone recorded, but failed to enqueue propagation: " + perr.Error()
		} else {
			ts = propRes.Tombstone
			jobPtr = propRes.Job
			note = propRes.Note
		}
	}

	return SyncTombstoneCreateResult{
		Tombstone:      ts,
		HubDeleted:     hubDeleted,
		PropagationJob: jobPtr,
		Note:           note,
	}, nil
}

// PropagateTombstone enqueues a durable delete_propagate sync job for an active
// tombstone (issue #369). Optional forceService limits execution to one member
// (used when accepting a delete conflict).
func (r *Runners) PropagateTombstone(ctx context.Context, id string, dryRun bool, forceService string) (PropagateTombstoneResult, error) {
	_ = ctx
	if r == nil || r.Tombstones == nil || !r.Tombstones.Enabled() {
		return PropagateTombstoneResult{}, ErrTombstoneStoreDisabled
	}
	ts, ok := r.Tombstones.Get(strings.TrimSpace(id))
	if !ok {
		return PropagateTombstoneResult{}, ErrTombstoneNotFound
	}
	now := time.Now().UTC()
	if !shared.IsActiveTombstoneStatus(ts.Status) {
		return PropagateTombstoneResult{}, fmt.Errorf("%w: tombstone status is %s", ErrTombstoneAlreadyRestored, ts.Status)
	}
	if ts.IsExpired(now) {
		return PropagateTombstoneResult{}, ErrTombstoneExpired
	}
	plan := r.planFor(ts.Kind)
	if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported {
		return PropagateTombstoneResult{}, fmt.Errorf("%w: kind %q does not support delete propagation", ErrSyncTerminal, ts.Kind)
	}
	hub, members := r.syncGroup(ts.Kind)
	if hub == "" {
		hub = ts.SourceService
	}
	eligible := r.eligibleDeleteTargets(ts.Kind, plan, hub, members)
	if fs := strings.TrimSpace(forceService); fs != "" {
		if connectors.LocalImportStoreIDs()[fs] {
			return PropagateTombstoneResult{}, fmt.Errorf("%w: read-only local import store %q is out of scope for deletes", ErrSyncTerminal, fs)
		}
		filtered := make([]string, 0, 1)
		for _, m := range eligible {
			if m == fs {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) == 0 {
			return PropagateTombstoneResult{}, fmt.Errorf("%w: member %q is not eligible for delete propagation of %s", ErrSyncTerminal, fs, ts.Kind)
		}
		eligible = filtered
	}
	if len(eligible) == 0 {
		if !dryRun {
			if updated, err := r.Tombstones.UpdateStatus(ts.ID, shared.TombstoneStatusPropagated, "no write-capable members eligible"); err == nil {
				ts = updated
			}
		}
		return PropagateTombstoneResult{
			Tombstone:       ts,
			EligibleTargets: []string{},
			Note:            "No write-capable members are eligible for delete propagation.",
		}, nil
	}
	if r.Jobs == nil || !r.Jobs.Enabled() {
		return PropagateTombstoneResult{}, ErrSyncQueueDisabled
	}

	entityKey := "tombstone:" + ts.ID
	if fs := strings.TrimSpace(forceService); fs != "" {
		entityKey = "tombstone:" + ts.ID + ":" + fs
	}
	if dryRun {
		entityKey += ":dry_run"
	}
	payload := map[string]any{
		"kind":           ts.Kind,
		"tombstone_id":   ts.ID,
		"source_service": hub,
		"delete_mode":    ts.DeleteMode,
		"dry_run":        dryRun,
	}
	if fs := strings.TrimSpace(forceService); fs != "" {
		payload["force_service"] = fs
	}
	trig := shared.SyncTriggerManual
	if ts.Source == shared.TombstoneSourceHubDetect {
		trig = shared.SyncTriggerSystem
	}
	enq := NewSyncEnqueue(ts.Kind, SyncJobTypeDeletePropagate, "", entityKey, payload)
	enq.Trigger = trig
	if dryRun {
		enq.Trigger = shared.SyncTriggerManual
	}
	job, err := r.Jobs.Enqueue(enq)
	if err != nil {
		return PropagateTombstoneResult{}, err
	}
	if ts.Status == shared.TombstoneStatusPending && !dryRun {
		if updated, uerr := r.Tombstones.UpdateStatus(ts.ID, shared.TombstoneStatusPropagating, "delete propagation queued"); uerr == nil {
			ts = updated
		}
	}
	note := fmt.Sprintf("Queued delete propagation for %d member(s).", len(eligible))
	if dryRun {
		note = fmt.Sprintf("Queued dry-run delete propagation for %d member(s).", len(eligible))
	}
	return PropagateTombstoneResult{
		Tombstone:       ts,
		Job:             &job,
		EligibleTargets: eligible,
		Note:            note,
	}, nil
}

// RestoreTombstone undoes a tombstone within its retention window (issue #369).
// Recovery paths:
//  1. If fromService is supplied, re-place the item from that surviving member
//     onto the canonical home, mark the tombstone restored, and converge.
//  2. Otherwise, if the item is already back on the canonical home, mark the
//     tombstone restored and converge.
//  3. Otherwise, if the tombstone carries a saved recovery snapshot, restore
//     from the snapshot onto the canonical home, mark the tombstone restored,
//     and converge.
//  4. Otherwise (no snapshot, e.g. hub-side external delete), discover a
//     surviving member that still holds the item and re-place from it onto the
//     canonical home.
func (r *Runners) RestoreTombstone(ctx context.Context, id string, req RestoreTombstoneRequest) (RestoreTombstoneResult, error) {
	if r == nil || r.Tombstones == nil || !r.Tombstones.Enabled() {
		return RestoreTombstoneResult{}, ErrTombstoneStoreDisabled
	}
	ts, ok := r.Tombstones.Get(strings.TrimSpace(id))
	if !ok {
		return RestoreTombstoneResult{}, ErrTombstoneNotFound
	}
	now := time.Now().UTC()
	if !shared.IsActiveTombstoneStatus(ts.Status) {
		return RestoreTombstoneResult{}, fmt.Errorf("%w: tombstone status is %s", ErrTombstoneAlreadyRestored, ts.Status)
	}
	if ts.IsExpired(now) {
		return RestoreTombstoneResult{}, ErrTombstoneExpired
	}
	plan := r.planFor(ts.Kind)
	if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported || plan.DeleteOps.RestoreOnHub == nil {
		return RestoreTombstoneResult{}, fmt.Errorf("%w: kind %q cannot restore deleted items", ErrSyncTerminal, ts.Kind)
	}
	hub, members := r.syncGroup(ts.Kind)
	if hub == "" {
		hub = ts.SourceService
	}
	if hub == "" {
		return RestoreTombstoneResult{}, fmt.Errorf("%w: no canonical home designated for %s", ErrSyncTerminal, ts.Kind)
	}
	if r.Host != nil && r.Host.ServiceBlocked(hub) {
		return RestoreTombstoneResult{}, fmt.Errorf("%w: canonical home %q is missing or blocked", ErrSyncTerminal, hub)
	}

	fromService := strings.TrimSpace(req.FromService)
	if fromService != "" {
		if fromService == hub {
			fromService = ""
		} else if r.Host != nil && r.Host.ServiceBlocked(fromService) {
			return RestoreTombstoneResult{}, fmt.Errorf("%w: source service %q is missing or blocked", ErrSyncTerminal, fromService)
		}
	}

	startedAt := time.Now().UTC()
	restoredFrom := ""
	var stamps []kinds.ItemStamp
	var err error

	switch {
	case fromService != "":
		stamps, err = plan.DeleteOps.RestoreOnHub(ctx, hub, ts.SourceID, ts.EntityKey, ts.ItemKey, ts.Subject, fromService, ts.Snapshot)
		if err != nil {
			r.recordTombstoneOperation(ts.Kind, hub, fromService, SyncJobTypeTombstoneRestore,
				shared.SyncTriggerManual, shared.SyncEffectWrite, false, shared.SyncOutcomeFailed,
				shared.SyncOperationCounts{Examined: 1, Failed: 1},
				fmt.Sprintf("Failed to restore %q onto %s from %s", subjectOrKey(ts.Subject, ts.EntityKey), hub, fromService),
				scrubSignalError(err.Error()), "", startedAt, time.Now().UTC())
			return RestoreTombstoneResult{}, planErr(err)
		}
		restoredFrom = fromService

	case ts.HasSnapshot():
		stamps, err = plan.DeleteOps.RestoreOnHub(ctx, hub, ts.SourceID, ts.EntityKey, ts.ItemKey, ts.Subject, "", ts.Snapshot)
		if err != nil {
			r.recordTombstoneOperation(ts.Kind, hub, "", SyncJobTypeTombstoneRestore,
				shared.SyncTriggerManual, shared.SyncEffectWrite, false, shared.SyncOutcomeFailed,
				shared.SyncOperationCounts{Examined: 1, Failed: 1},
				fmt.Sprintf("Failed to restore %q onto %s from snapshot", subjectOrKey(ts.Subject, ts.EntityKey), hub),
				scrubSignalError(err.Error()), "", startedAt, time.Now().UTC())
			return RestoreTombstoneResult{}, planErr(err)
		}
		restoredFrom = "snapshot"

	default:
		// Try checking if already back on hub first (empty fromService + nil snapshot),
		// else look for a surviving member copy to re-place from.
		var surviving string
		if plan.DeleteOps.FindSurvivingSource != nil {
			for _, m := range members {
				if m == hub || (r.Host != nil && r.Host.ServiceBlocked(m)) {
					continue
				}
				if connectors.LocalImportStoreIDs()[m] && r.Connectors[m] == nil {
					continue
				}
				if found, ferr := plan.DeleteOps.FindSurvivingSource(ctx, m, "", ts.EntityKey, ts.ItemKey, ts.Subject); ferr == nil && found {
					surviving = m
					break
				}
			}
		}
		stamps, err = plan.DeleteOps.RestoreOnHub(ctx, hub, ts.SourceID, ts.EntityKey, ts.ItemKey, ts.Subject, surviving, nil)
		if err != nil {
			r.recordTombstoneOperation(ts.Kind, hub, surviving, SyncJobTypeTombstoneRestore,
				shared.SyncTriggerManual, shared.SyncEffectWrite, false, shared.SyncOutcomeFailed,
				shared.SyncOperationCounts{Examined: 1, Failed: 1},
				fmt.Sprintf("Failed to restore %q onto %s", subjectOrKey(ts.Subject, ts.EntityKey), hub),
				scrubSignalError(err.Error()), "", startedAt, time.Now().UTC())
			return RestoreTombstoneResult{}, planErr(err)
		}
		if surviving != "" {
			restoredFrom = surviving
		} else {
			restoredFrom = "existing_hub"
		}
	}

	if len(stamps) > 0 {
		r.stampPlaced(ts.Kind, stamps)
		// If restoring created a fresh service-local ID on the hub (e.g. a
		// re-created playlist), mark copy rows for the retired old entity key
		// deleted-on-purpose so future converge passes never re-detect the old
		// ID as a brand-new hub deletion and reopen this restored tombstone.
		if len(stamps) == 1 && stamps[0].EntityName != "" && stamps[0].EntityName != ts.EntityKey {
			if r.Copies != nil && r.Copies.Enabled() {
				_, _ = r.Copies.MarkEntityDeleted(ts.Kind, ts.EntityKey, "", "superseded by restored item")
			}
		}
	}
	note := fmt.Sprintf("restored from %s", restoredFrom)
	if restoredFrom == "existing_hub" {
		note = "already present on canonical home; tombstone cleared"
	} else if restoredFrom != "snapshot" {
		note = fmt.Sprintf("re-placed onto canonical home from %s", restoredFrom)
	}
	updatedTS, err := r.Tombstones.MarkRestored(ts.ID, note, time.Now().UTC())
	if err != nil {
		return RestoreTombstoneResult{}, err
	}

	// Clear any open delete conflicts tied to this tombstone.
	if r.Conflicts != nil && r.Conflicts.Enabled() {
		for _, cf := range r.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen, Kind: ts.Kind}) {
			if cf.TombstoneID == ts.ID || cf.EntityKey == ts.EntityKey {
				if cf.Field == ConflictFieldDelete {
					_, _ = r.Conflicts.Resolve(cf.ID, ConflictStatusRejected, "tombstone restored")
				}
			}
		}
	}

	if r.Host != nil {
		r.Host.InvalidateService(hub)
		r.Host.InvalidateLibraryKind(ts.Kind)
		r.Host.AuditSyncAction(hub, ts.Kind, "sync.tombstone.restored", true)
	}

	var convergeJob *SyncJob
	if r.Jobs != nil && r.Jobs.Enabled() {
		enq := NewSyncEnqueue(ts.Kind, SyncJobTypeConverge, "", "tombstone-restore:"+ts.ID, nil)
		enq.Trigger = shared.SyncTriggerTombstoneRestore
		if job, jerr := r.Jobs.Enqueue(enq); jerr == nil {
			convergeJob = &job
		}
	}

	opEffect := shared.SyncEffectWrite
	opCounts := shared.SyncOperationCounts{Examined: 1, Created: 1}
	opSummary := fmt.Sprintf("Restored %q on %s (%s)", subjectOrKey(ts.Subject, ts.EntityKey), hub, note)
	if restoredFrom == "existing_hub" {
		opEffect = shared.SyncEffectRead
		opCounts = shared.SyncOperationCounts{Examined: 1, Skipped: 1}
	}
	r.recordTombstoneOperation(ts.Kind, hub, restoredFrom, SyncJobTypeTombstoneRestore,
		shared.SyncTriggerTombstoneRestore, opEffect, false, shared.SyncOutcomeSucceeded,
		opCounts, opSummary, "", "", startedAt, time.Now().UTC())

	return RestoreTombstoneResult{
		Tombstone:    updatedTS,
		RestoredFrom: restoredFrom,
		ConvergeJob:  convergeJob,
		Note:         note,
	}, nil
}

// DismissTombstone cancels a pending tombstone without deleting anything
// upstream (used when a detected hub deletion was not wanted or was restored
// directly on the canonical home).
func (r *Runners) DismissTombstone(id, note string) (shared.SyncTombstone, error) {
	if r == nil || r.Tombstones == nil || !r.Tombstones.Enabled() {
		return shared.SyncTombstone{}, ErrTombstoneStoreDisabled
	}
	ts, ok := r.Tombstones.Get(strings.TrimSpace(id))
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	startedAt := time.Now().UTC()
	updated, err := r.Tombstones.MarkDismissed(ts.ID, note)
	if err != nil {
		return shared.SyncTombstone{}, err
	}
	// Restore any 'deleted' copy status for this entity back to 'unknown' so
	// freshness resumes tracking it normally if the item exists upstream.
	if r.Copies != nil && r.Copies.Enabled() {
		_, _ = r.Copies.RestoreEntityStatus(ts.Kind, ts.EntityKey, copies.CopyStatusUnknown)
	}
	if r.Host != nil {
		r.Host.AuditSyncAction(ts.SourceService, ts.Kind, "sync.tombstone.dismissed", true)
	}
	r.recordTombstoneOperation(ts.Kind, ts.SourceService, "", SyncJobTypeTombstoneDismiss,
		shared.SyncTriggerManual, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded,
		shared.SyncOperationCounts{Examined: 1, Skipped: 1},
		fmt.Sprintf("Dismissed sync tombstone for %q", subjectOrKey(ts.Subject, ts.EntityKey)),
		"", "", startedAt, time.Now().UTC())
	return updated, nil
}

// deletePropagateJobPayload is the durable payload for one chained
// delete_propagate sync job.
type deletePropagateJobPayload struct {
	Kind              string   `json:"kind"`
	TombstoneID       string   `json:"tombstone_id"`
	SourceService     string   `json:"source_service,omitempty"`
	Targets           []string `json:"targets,omitempty"`
	SkipService       string   `json:"skip_service,omitempty"`
	Index             int      `json:"index,omitempty"`
	DeleteMode        string   `json:"delete_mode,omitempty"`
	ForceService      string   `json:"force_service,omitempty"`
	DryRun            bool     `json:"dry_run,omitempty"`
	Deleted           int      `json:"deleted,omitempty"`
	Emptied           int      `json:"emptied,omitempty"`
	Unsaved           int      `json:"unsaved,omitempty"`
	AlreadyGone       int      `json:"already_gone,omitempty"`
	Skipped           int      `json:"skipped,omitempty"`
	Conflicts         int      `json:"conflicts,omitempty"`
	Failed            int      `json:"failed,omitempty"`
	TargetDeleted     int      `json:"target_deleted,omitempty"`
	TargetEmptied     int      `json:"target_emptied,omitempty"`
	TargetUnsaved     int      `json:"target_unsaved,omitempty"`
	TargetAlreadyGone int      `json:"target_already_gone,omitempty"`
	TargetSkipped     int      `json:"target_skipped,omitempty"`
	TargetConflicts   int      `json:"target_conflicts,omitempty"`
	TargetFailed      int      `json:"target_failed,omitempty"`
	TargetOpsEmitted  int      `json:"target_ops_emitted,omitempty"`
}

func (p *deletePropagateJobPayload) resetTargetCounters() {
	p.TargetDeleted = 0
	p.TargetEmptied = 0
	p.TargetUnsaved = 0
	p.TargetAlreadyGone = 0
	p.TargetSkipped = 0
	p.TargetConflicts = 0
	p.TargetFailed = 0
}

// deletePropagateRunner executes chained delete_propagate jobs across all
// eligible write-capable sync-group members.
type deletePropagateRunner struct {
	run *Runners
}

// JobTypes implements SyncRunner.
func (r *deletePropagateRunner) JobTypes() []string {
	return []string{SyncJobTypeDeletePropagate}
}

// Kind implements SyncRunner (kind-agnostic: serves every kind via ConvergePlan.DeleteOps).
func (r *deletePropagateRunner) Kind() string { return "" }

// DefaultEffect implements SyncEffectDeclarer.
func (r *deletePropagateRunner) DefaultEffect(job SyncJob) string {
	if payloadBool(job.Payload, "dry_run") {
		return shared.SyncEffectRead
	}
	return shared.SyncEffectDelete
}

// Run executes one bounded delete-propagation step for one member target.
func (r *deletePropagateRunner) Run(ctx context.Context, job SyncJob) (SyncStep, error) {
	if r == nil || r.run == nil || r.run.Tombstones == nil || !r.run.Tombstones.Enabled() {
		return SyncStep{}, fmt.Errorf("%w: delete propagation runner not wired", ErrSyncTerminal)
	}
	s := r.run
	var p deletePropagateJobPayload
	if len(job.Payload) > 0 {
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return SyncStep{}, fmt.Errorf("%w: bad delete_propagate payload: %v", ErrSyncTerminal, err)
		}
	}
	if strings.TrimSpace(p.TombstoneID) == "" {
		return SyncStep{}, fmt.Errorf("%w: tombstone_id is required", ErrSyncTerminal)
	}
	ts, ok := s.Tombstones.Get(p.TombstoneID)
	if !ok {
		return SyncStep{}, fmt.Errorf("%w: tombstone %q not found", ErrSyncTerminal, p.TombstoneID)
	}
	if p.Kind == "" {
		p.Kind = ts.Kind
	}
	// Safety invariant: abort immediately if the tombstone was restored,
	// dismissed, or expired while the job was queued.
	if !shared.IsActiveTombstoneStatus(ts.Status) {
		return r.step(p, ts, "", true, fmt.Sprintf("tombstone is %s; skipped delete propagation", ts.Status)), nil
	}
	if ts.IsExpired(time.Now().UTC()) {
		_, _ = s.Tombstones.UpdateStatus(ts.ID, shared.TombstoneStatusExpired, "recovery window expired before propagation")
		return r.step(p, ts, "", true, "tombstone expired; skipped delete propagation"), nil
	}

	plan := s.planFor(ts.Kind)
	if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported || plan.DeleteOps.DeleteOnMember == nil {
		return SyncStep{}, fmt.Errorf("%w: kind %q does not support delete propagation", ErrSyncTerminal, ts.Kind)
	}

	if p.Targets == nil {
		hub, members := s.Host.SyncGroup(ts.Kind)
		if hub == "" {
			hub = ts.SourceService
		}
		targets := s.eligibleDeleteTargets(ts.Kind, plan, hub, members)
		if skip := strings.TrimSpace(p.SkipService); skip != "" {
			filtered := make([]string, 0, len(targets))
			for _, m := range targets {
				if m != skip {
					filtered = append(filtered, m)
				}
			}
			targets = filtered
		}
		if fs := strings.TrimSpace(p.ForceService); fs != "" {
			filtered := make([]string, 0, 1)
			for _, m := range targets {
				if m == fs {
					filtered = append(filtered, m)
				}
			}
			targets = filtered
		}
		p.SourceService = hub
		p.Targets = targets
		p.Index = 0
		if len(p.Targets) == 0 {
			if !p.DryRun && ts.Status != shared.TombstoneStatusPropagated {
				if updated, err := s.Tombstones.UpdateStatus(ts.ID, shared.TombstoneStatusPropagated, "no eligible write-capable members"); err == nil {
					ts = updated
				}
			}
			return r.step(p, ts, "", true, "no eligible write-capable members for delete propagation"), nil
		}
		if !p.DryRun && ts.Status == shared.TombstoneStatusPending {
			if updated, err := s.Tombstones.UpdateStatus(ts.ID, shared.TombstoneStatusPropagating, "delete propagation in progress"); err == nil {
				ts = updated
			}
		}
	}

	if p.Index >= len(p.Targets) {
		if !p.DryRun && shared.IsActiveTombstoneStatus(ts.Status) && !ts.IsExpired(time.Now().UTC()) {
			finalStatus := shared.DeriveTombstoneStatus(ts.MemberStates, p.Targets)
			note := fmt.Sprintf("propagated to %d target(s)", len(p.Targets))
			if finalStatus == shared.TombstoneStatusPartial {
				note = "delete propagation completed with conflicts or remaining items"
			}
			if updated, err := s.Tombstones.UpdateStatus(ts.ID, finalStatus, note); err == nil {
				ts = updated
			}
		}
		st := r.step(p, ts, "", true, "")
		if p.TargetOpsEmitted > 0 {
			st.SuppressJobOp = true
		}
		return st, nil
	}

	target := p.Targets[p.Index]
	// Re-check tombstone before touching each member in case it was restored between chained steps.
	if !shared.IsActiveTombstoneStatus(ts.Status) || ts.IsExpired(time.Now().UTC()) {
		return r.step(p, ts, "", true, "tombstone no longer active; stopping propagation"), nil
	}
	startedAt := time.Now().UTC()
	if !job.StartedAt.IsZero() {
		startedAt = job.StartedAt
	}

	// Defense in depth: never delete on read-only local import stores or blocked services.
	if connectors.LocalImportStoreIDs()[target] {
		p.Skipped++
		p.TargetSkipped++
		if !p.DryRun {
			ts, _ = s.Tombstones.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
				Service: target,
				Status:  shared.TombstoneMemberSkipped,
				Error:   "read-only local import store is out of scope for delete propagation",
			}, "")
		}
		return r.advance(job, p, ts, target, startedAt, shared.SyncEffectRead, "skipped local import store"), nil
	}
	if err := s.Mirror.RequireMirrorWritable(s.Host.OwnerGrants(), target, ts.Kind); err != nil {
		return r.step(p, ts, target, false, ""), fmt.Errorf("%w: %v", ErrSyncTerminal, err)
	}

	// Locate copy-ledger watermark for this member, if recorded.
	var (
		extID     string
		etag      string
		rowName   string
		itemCount int
		orderMark string
	)
	if s.Copies != nil && s.Copies.Enabled() {
		for _, row := range s.Copies.GetByEntity(ts.Kind, ts.EntityKey) {
			if row.Service == target && row.Status != copies.CopyStatusDeleted {
				extID = row.ExternalID
				etag = row.Watermark
				if etag == "" {
					etag = row.Version.ETag
				}
				rowName = row.Version.Name
				itemCount = row.Version.ItemCount
				if etag != "" && strings.Contains(etag, ".") {
					orderMark = etag
				}
				break
			}
		}
		// Fallback: when the tombstone was created from a hub-local source_id,
		// the converged member's per-item watermark row may be keyed on the
		// kind's item identity rather than source_id — match by source_id,
		// item_key, or subject name on non-deleted rows for this member.
		if extID == "" {
			tsItem := strings.TrimSpace(ts.ItemKey)
			if tsItem == "" {
				tsItem = itemKeyFromTombstoneEntityKey(ts.EntityKey, ts.Kind)
			}
			tsSubj := strings.TrimSpace(ts.Subject)
			for _, row := range s.Copies.List(copies.Filter{Kind: ts.Kind, Service: target}) {
				if row.Status == copies.CopyStatusDeleted || row.ExternalID == "" {
					continue
				}
				matched := (ts.SourceID != "" && row.SourceID == ts.SourceID) ||
					(tsItem != "" && (strings.HasSuffix(row.EntityKey, ":"+tsItem) || strings.HasSuffix(row.EntityKey, ":"+ts.Kind+":"+tsItem))) ||
					(tsSubj != "" && row.Version.Name != "" && strings.EqualFold(row.Version.Name, tsSubj))
				if matched {
					extID = row.ExternalID
					etag = row.Watermark
					if etag == "" {
						etag = row.Version.ETag
					}
					if rowName == "" {
						rowName = row.Version.Name
					}
					break
				}
			}
		}
	}
	if extID == "" && ts.MemberStates != nil {
		if ms, ok := ts.MemberStates[target]; ok && ms.ExternalID != "" {
			extID = ms.ExternalID
			if etag == "" {
				etag = ms.ETag
			}
		}
	}
	if extID == "" && ts.MemberStates != nil {
		if ms, ok := ts.MemberStates[target]; ok && ms.ExternalID != "" {
			extID = ms.ExternalID
			if etag == "" {
				etag = ms.ETag
			}
		}
	}
	if rowName == "" {
		rowName = ts.Subject
	}

	mode := strings.TrimSpace(p.DeleteMode)
	if mode == "" {
		mode = ts.DeleteMode
	}
	force := p.ForceService != "" && p.ForceService == target

	// Honor an operator's prior Reject (kept) on this member unless explicitly
	// forced via ForceService (issue #369).
	if !force && ts.MemberStates != nil && ts.MemberStates[target].Status == shared.TombstoneMemberKept {
		p.Skipped++
		p.TargetSkipped++
		summary := fmt.Sprintf("Skipped delete on %s (copy kept by operator)", target)
		if p.DryRun {
			summary = fmt.Sprintf("Dry run for %s: copy kept by operator (would skip)", target)
		}
		return r.advance(job, p, ts, target, startedAt, shared.SyncEffectRead, summary), nil
	}

	// Note: never fall back to ts.ExternalID here — ts.ExternalID belongs to
	// the canonical home, not this member service (issue #369). When no member
	// copy row exists, extID stays empty so DeleteOnMember resolves by logical
	// identity or treats the copy as already absent.
	res, err := plan.DeleteOps.DeleteOnMember(ctx, kinds.DeleteMemberInput{
		Hub:        p.SourceService,
		Member:     target,
		HubID:      ts.SourceID,
		MemberID:   extID,
		EntityKey:  ts.EntityKey,
		ItemKey:    ts.ItemKey,
		ExternalID: extID,
		ETag:       etag,
		Name:       rowName,
		ItemCount:  itemCount,
		OrderMark:  orderMark,
		Subject:    ts.Subject,
		DeleteMode: mode,
		Snapshot:   ts.Snapshot,
		Force:      force,
		DryRun:     p.DryRun,
	})
	if err != nil {
		st := r.step(p, ts, target, false, "")
		st.TargetService = target
		st.SourceService = p.SourceService
		st.DryRun = p.DryRun
		st.Effect = shared.SyncEffectRead
		return st, planErr(err)
	}

	eff := shared.SyncEffectRead
	summary := ""
	if p.DryRun {
		switch res.Status {
		case shared.TombstoneMemberConflicted:
			p.Conflicts++
			p.TargetConflicts++
			summary = fmt.Sprintf("Dry run for %s: would raise delete conflict (%s)", target, res.ConflictReason)
		case shared.TombstoneMemberSkipped:
			p.Skipped++
			p.TargetSkipped++
			summary = fmt.Sprintf("Dry run for %s: skipped (%s)", target, res.SkippedReason)
		default:
			if res.WouldDelete || !res.AlreadyGone {
				p.Deleted++
				p.TargetDeleted++
				summary = fmt.Sprintf("Dry run for %s: would %s %q", target, res.Mode, subjectOrKey(ts.Subject, ts.EntityKey))
			} else {
				p.AlreadyGone++
				p.TargetAlreadyGone++
				summary = fmt.Sprintf("Dry run for %s: already absent", target)
			}
		}
		return r.advance(job, p, ts, target, startedAt, eff, summary), nil
	}

	switch res.Status {
	case shared.TombstoneMemberConflicted:
		p.Conflicts++
		p.TargetConflicts++
		cf := s.raiseDeleteConflict(ts, target, extID, res)
		summary = fmt.Sprintf("Delete conflict raised on %s: %s", target, res.ConflictReason)
		if s.Host != nil {
			s.Host.AuditSyncAction(target, ts.Kind, "sync.tombstone.conflict", false)
		}
		ts, _ = s.Tombstones.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
			Service:        target,
			ExternalID:     extID,
			Status:         shared.TombstoneMemberConflicted,
			Mode:           res.Mode,
			ETag:           etag,
			ConflictID:     cf.ID,
			ConflictReason: res.ConflictReason,
		}, shared.TombstoneStatusPartial)

	case shared.TombstoneMemberSkipped:
		p.Skipped++
		p.TargetSkipped++
		summary = fmt.Sprintf("Skipped delete on %s: %s", target, res.SkippedReason)
		if s.Host != nil {
			s.Host.AuditSyncAction(target, ts.Kind, "sync.tombstone.skipped", true)
		}
		ts, _ = s.Tombstones.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
			Service:    target,
			ExternalID: extID,
			Status:     shared.TombstoneMemberSkipped,
			Mode:       res.Mode,
			Error:      res.SkippedReason,
		}, shared.TombstoneStatusPartial)

	default:
		// Deleted / emptied / unsaved (or already absent upstream).
		if res.Status == "" {
			res.Status = shared.TombstoneMemberDeleted
		}
		if res.AlreadyGone && res.Status == shared.TombstoneMemberDeleted {
			p.AlreadyGone++
			p.TargetAlreadyGone++
			summary = fmt.Sprintf("Already absent on %s", target)
		} else {
			eff = shared.SyncEffectDelete
			switch res.Status {
			case shared.TombstoneMemberEmptied:
				p.Emptied++
				p.TargetEmptied++
				summary = fmt.Sprintf("Emptied synced list on %s", target)
			case shared.TombstoneMemberUnsaved:
				p.Unsaved++
				p.TargetUnsaved++
				summary = fmt.Sprintf("Removed synced item on %s", target)
			default:
				p.Deleted++
				p.TargetDeleted++
				summary = fmt.Sprintf("Deleted %q on %s", subjectOrKey(ts.Subject, ts.EntityKey), target)
			}
		}
		// Mark copy ledger row deleted-on-purpose (never deleting the ledger row).
		if s.Copies != nil && s.Copies.Enabled() {
			if extID != "" {
				_ = s.Copies.MarkDeleted(ts.Kind, ts.EntityKey, target, extID, "deleted via sync tombstone #"+ts.ID)
			} else {
				_, _ = s.Copies.MarkEntityDeleted(ts.Kind, ts.EntityKey, target, "deleted via sync tombstone #"+ts.ID)
			}
		}
		if s.Host != nil {
			s.Host.InvalidateService(target)
			s.Host.InvalidateLibraryKind(ts.Kind)
			s.Host.AuditSyncAction(target, ts.Kind, "sync.tombstone.propagate."+res.Status, true)
		}
		ts, _ = s.Tombstones.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
			Service:      target,
			ExternalID:   extID,
			Status:       res.Status,
			Mode:         res.Mode,
			ETag:         etag,
			PropagatedAt: time.Now().UTC(),
		}, "")
	}

	return r.advance(job, p, ts, target, startedAt, eff, summary), nil
}

func (r *deletePropagateRunner) advance(job SyncJob, p deletePropagateJobPayload, ts shared.SyncTombstone, target string, startedAt time.Time, eff, summary string) SyncStep {
	var targetOp *SyncOperation
	if target != "" {
		op := buildDeleteTargetOperation(job, p, target, eff, summary, startedAt, time.Now().UTC())
		targetOp = &op
		p.TargetOpsEmitted++
		p.resetTargetCounters()
	}
	p.Index++
	done := p.Index >= len(p.Targets)
	if done && !p.DryRun && shared.IsActiveTombstoneStatus(ts.Status) && !ts.IsExpired(time.Now().UTC()) {
		finalStatus := shared.DeriveTombstoneStatus(ts.MemberStates, p.Targets)
		note := fmt.Sprintf("propagated to %d target(s)", len(p.Targets))
		if finalStatus == shared.TombstoneStatusPartial {
			note = "delete propagation completed with conflicts or remaining items"
		}
		if updated, err := r.run.Tombstones.UpdateStatus(ts.ID, finalStatus, note); err == nil {
			ts = updated
		}
	}
	st := r.step(p, ts, target, done, "")
	if p.TargetOpsEmitted > 0 {
		st.SuppressJobOp = true
	}
	if targetOp != nil {
		st.ExtraOperations = []SyncOperation{*targetOp}
	}
	return st
}

func buildDeleteTargetOperation(job SyncJob, p deletePropagateJobPayload, target, effect, summary string, startedAt, finishedAt time.Time) SyncOperation {
	outcome := shared.SyncOutcomeSucceeded
	if p.TargetConflicts > 0 || p.TargetSkipped > 0 || p.TargetFailed > 0 {
		outcome = shared.SyncOutcomePartial
	}
	counts := shared.SyncOperationCounts{
		Examined: max(1, p.TargetDeleted+p.TargetEmptied+p.TargetUnsaved+p.TargetAlreadyGone+p.TargetSkipped+p.TargetConflicts+p.TargetFailed),
		Skipped:  p.TargetSkipped + p.TargetAlreadyGone,
		Failed:   p.TargetFailed,
	}
	if !p.DryRun {
		counts.Deleted = p.TargetDeleted + p.TargetEmptied + p.TargetUnsaved
	} else if p.TargetDeleted > 0 {
		counts.Extra = map[string]int{"would_delete": p.TargetDeleted}
	}
	if p.TargetConflicts > 0 {
		if counts.Extra == nil {
			counts.Extra = map[string]int{}
		}
		counts.Extra["conflicts"] = p.TargetConflicts
	}
	if startedAt.IsZero() {
		startedAt = job.StartedAt
	}
	if startedAt.IsZero() {
		startedAt = finishedAt
	}
	var durMS int64
	if finishedAt.After(startedAt) {
		durMS = finishedAt.Sub(startedAt).Milliseconds()
	}
	return SyncOperation{
		JobID:         job.ID,
		Trigger:       normalizeJobTrigger(job.Trigger, job.JobType, false),
		Service:       target,
		SourceService: p.SourceService,
		Kind:          p.Kind,
		JobType:       SyncJobTypeDeletePropagate,
		Effect:        effect,
		Outcome:       outcome,
		DryRun:        p.DryRun,
		Counts:        counts,
		Summary:       summary,
		StartedAt:     startedAt,
		FinishedAt:    finishedAt,
		DurationMS:    durMS,
	}
}

func (r *deletePropagateRunner) step(p deletePropagateJobPayload, ts shared.SyncTombstone, target string, done bool, note string) SyncStep {
	eff := shared.SyncEffectDelete
	if p.DryRun || note != "" || (p.TargetDeleted+p.TargetEmptied+p.TargetUnsaved == 0 && done) {
		eff = shared.SyncEffectRead
	}
	outcome := shared.SyncOutcomeSucceeded
	if p.Conflicts > 0 || p.Skipped > 0 || p.Failed > 0 {
		outcome = shared.SyncOutcomePartial
	}
	deletedTotal := 0
	if !p.DryRun {
		deletedTotal = p.Deleted + p.Emptied + p.Unsaved
	}
	counts := shared.SyncOperationCounts{
		Examined: len(p.Targets),
		Deleted:  deletedTotal,
		Skipped:  p.Skipped + p.AlreadyGone,
		Failed:   p.Failed,
	}
	summary := fmt.Sprintf("Delete propagation for %q: %d deleted, %d skipped, %d conflicts",
		subjectOrKey(ts.Subject, ts.EntityKey), deletedTotal, p.Skipped+p.AlreadyGone, p.Conflicts)
	if p.DryRun {
		summary = fmt.Sprintf("Dry run delete propagation for %q: %d would delete, %d conflicts",
			subjectOrKey(ts.Subject, ts.EntityKey), p.Deleted, p.Conflicts)
	}
	if note != "" {
		summary = note
	}
	s := SyncStep{
		Done:          done,
		Effect:        eff,
		DryRun:        p.DryRun,
		Summary:       summary,
		Outcome:       outcome,
		SourceService: p.SourceService,
		TargetService: target,
		Counts:        &counts,
		Progress: map[string]any{
			"kind":           p.Kind,
			"tombstone_id":   p.TombstoneID,
			"source_service": p.SourceService,
			"target":         target,
			"targets":        len(p.Targets),
			"deleted":        deletedTotal,
			"skipped":        p.Skipped + p.AlreadyGone,
			"conflicts":      p.Conflicts,
			"failed":         p.Failed,
			"effect":         eff,
			"dry_run":        p.DryRun,
			"summary":        summary,
		},
	}
	if note != "" {
		s.Progress["note"] = note
	}
	if b, err := json.Marshal(p); err == nil {
		s.Payload = b
	}
	return s
}

func registerDeleteRunners(reg *RunnerRegistry, run *Runners) {
	if reg == nil || run == nil {
		return
	}
	reg.Register(&deletePropagateRunner{run: run})
}

// --- helpers ---

func (r *Runners) syncGroup(kind string) (string, []string) {
	if r == nil || r.Host == nil {
		return "", nil
	}
	return r.Host.SyncGroup(kind)
}

func (r *Runners) eligibleDeleteTargets(kind string, plan *kinds.ConvergePlan, hub string, members []string) []string {
	if r == nil || plan == nil {
		return nil
	}
	out := make([]string, 0, len(members))
	for _, id := range members {
		if id == hub || connectors.LocalImportStoreIDs()[id] {
			continue
		}
		if r.Host != nil && r.Host.ServiceBlocked(id) {
			continue
		}
		if !convergeTargetOK(r, kind, plan, id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

func tombstoneModeAllowed(sem kinds.DeleteSemantics, mode string) bool {
	if len(sem.SupportedModes) == 0 {
		return mode == sem.Mode
	}
	for _, m := range sem.SupportedModes {
		if strings.EqualFold(strings.TrimSpace(m), mode) {
			return true
		}
	}
	return false
}

func (r *Runners) raiseDeleteConflict(ts shared.SyncTombstone, target, extID string, res kinds.DeleteMemberResult) SyncConflict {
	conflictField := strings.TrimSpace(res.ConflictField)
	if conflictField == "" {
		conflictField = ConflictFieldDelete
	}
	// For divergence during delete propagation, always index under ConflictFieldDelete
	// so it carries the tombstone link cleanly without colliding with unrelated fields.
	entityKey := ts.EntityKey
	if entityKey == "" {
		entityKey = library.MirrorEntityKey(ts.Kind, ts.SourceService, ts.SourceID)
	}
	rec := SyncConflict{
		Kind:        ts.Kind,
		Service:     target,
		EntityKey:   entityKey,
		ExternalID:  extID,
		Subject:     subjectOrKey(ts.Subject, ts.EntityKey),
		Field:       ConflictFieldDelete,
		MemberValue: strings.TrimSpace(res.MemberValue),
		LastValue:   strings.TrimSpace(res.LastValue),
		Source:      ConflictSourceDelete,
		TombstoneID: ts.ID,
		Note:        fmt.Sprintf("Canonical home deleted this item (%s); member copy diverged (%s)", conflictField, res.ConflictReason),
	}
	if rec.MemberValue == "" {
		rec.MemberValue = "modified on this copy"
	}
	if rec.LastValue == "" {
		rec.LastValue = "deleted on canonical home"
	}
	if r != nil && r.Conflicts != nil && r.Conflicts.Enabled() {
		if saved, err := r.Conflicts.Upsert(rec); err == nil {
			return saved
		} else {
			slog.Warn("delete conflict record failed",
				"kind", ts.Kind, "service", target, "entity", entityKey, "error", err)
		}
	}
	return rec
}

func (r *Runners) recordTombstoneOperation(kind, service, sourceService, jobType, trigger, effect string, dryRun bool, outcome string, counts shared.SyncOperationCounts, summary, errText, errClass string, startedAt, finishedAt time.Time) {
	if r == nil || r.Jobs == nil || !r.Jobs.Enabled() {
		return
	}
	var durMS int64
	if finishedAt.After(startedAt) {
		durMS = finishedAt.Sub(startedAt).Milliseconds()
	}
	_, _ = r.Jobs.RecordOperation(SyncOperation{
		Trigger:       trigger,
		Service:       service,
		SourceService: sourceService,
		Kind:          kind,
		JobType:       jobType,
		Effect:        effect,
		DryRun:        dryRun,
		Outcome:       outcome,
		Counts:        counts,
		Summary:       summary,
		Error:         errText,
		ErrorClass:    errClass,
		StartedAt:     startedAt,
		FinishedAt:    finishedAt,
		DurationMS:    durMS,
	})
}

// detectHubDeletions compares known copy-ledger rows for (kind, sourceService,
// target) against the complete, non-truncated live key set on the canonical
// home. Absent items create pending hub_detect tombstones by default (safe
// default: SyncDeletePolicyManual), or enqueue delete propagation when the
// sync relationship explicitly opts into SyncDeletePolicyPropagate. Items that
// reappear on the canonical home automatically dismiss any pending hub_detect
// tombstone so stale detections never fire later.
func (r *Runners) detectHubDeletions(ctx context.Context, kind, sourceService, target string, plan *kinds.ConvergePlan, deltaPass bool) {
	if r == nil || r.Tombstones == nil || !r.Tombstones.Enabled() || r.Copies == nil || !r.Copies.Enabled() {
		return
	}
	if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported || plan.DeleteOps.ListHubKeys == nil {
		return
	}
	// Only skip when *this pass* actually consumed a partial incremental delta
	// feed — not merely because the kind supports delta feeds (issue #369).
	if deltaPass || connectors.LocalImportStoreIDs()[sourceService] || connectors.LocalImportStoreIDs()[target] {
		return
	}
	if r.Host == nil {
		return
	}
	hub, members := r.Host.SyncGroup(kind)
	if hub == "" || hub != sourceService {
		return
	}
	rows := r.Copies.List(copies.Filter{Kind: kind, Service: target})
	if len(rows) == 0 {
		return
	}
	keys, truncated, err := plan.DeleteOps.ListHubKeys(ctx, sourceService)
	if err != nil || truncated {
		// Never infer absence from a failed or truncated hub read.
		return
	}
	policy, relMode := r.Host.SyncDeletePolicy(kind)
	deleteMode := plan.DeleteOps.Semantics.Mode
	if relMode != "" && tombstoneModeAllowed(plan.DeleteOps.Semantics, relMode) {
		deleteMode = relMode
	}
	if deleteMode == "" {
		deleteMode = shared.TombstoneDeleteModeEntity
	}

	eligible := r.eligibleDeleteTargets(kind, plan, hub, members)
	autoPropagate := shared.NormalizeSyncDeletePolicy(policy) == shared.SyncDeletePolicyPropagate && len(eligible) > 0

	// Collect recently restored entity keys so a retired hub ID is never
	// immediately reopened as a new hub deletion after recovery.
	restoredKeys := map[string]bool{}
	for _, rts := range r.Tombstones.List(TombstoneFilter{
		Status:  shared.TombstoneStatusRestored,
		Kind:    kind,
		Service: sourceService,
		Limit:   200,
	}) {
		restoredKeys[rts.EntityKey] = true
	}

	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return
		}
		if row.SourceService != "" && row.SourceService != sourceService {
			// Entity/save per-item copy rows stamped by RecordMirrorItemCopy carry
			// SourceService==Service==target; accept those when they belong to
			// this sync group's canonical home (issue #369).
			isMirrorItemRow := row.SourceService == target && row.Service == target &&
				row.Role == copies.CopyRoleMirror && strings.HasPrefix(row.EntityKey, kind+":")
			if !isMirrorItemRow {
				continue
			}
		}
		// Skip the collection-level watermark row (ExternalID == "" for entity kinds, or collection key).
		if row.SourceID == "" && row.ExternalID == "" {
			continue
		}
		if row.Status == copies.CopyStatusDeleted {
			continue
		}
		// Check whether the hub still holds this item.
		present := keys[row.EntityKey]
		if !present && row.Version.Name != "" {
			present = keys[kinds.ItemEntityKey(kind, row.Version.Name)]
		}
		if !present && row.SourceID != "" {
			present = keys[kinds.ItemEntityKey(kind, row.SourceID)] ||
				keys[kinds.CollectionEntityKey(kind, sourceService, row.SourceID)]
		}
		if !present && row.ExternalID != "" {
			present = keys[kinds.ItemEntityKey(kind, row.ExternalID)]
		}
		if present {
			// Item still exists (or reappeared) on hub: cancel any pending hub_detect tombstone.
			if existing, ok := r.Tombstones.FindActive(kind, sourceService, row.EntityKey, ""); ok &&
				existing.Source == shared.TombstoneSourceHubDetect && existing.Status == shared.TombstoneStatusPending {
				_, _ = r.Tombstones.MarkDismissed(existing.ID, "item is present again on canonical home")
			}
			continue
		}

		// Item is absent from the complete, non-truncated hub listing!
		if restoredKeys[row.EntityKey] {
			continue
		}
		if _, exists := r.Tombstones.FindActive(kind, sourceService, row.EntityKey, ""); exists {
			continue
		}
		subject := row.Version.Name
		if subject == "" {
			subject = row.SourceID
		}
		initialStatus := shared.TombstoneStatusPending
		ts, uerr := r.Tombstones.Upsert(shared.SyncTombstone{
			Kind:          kind,
			SourceService: sourceService,
			SourceID:      row.SourceID,
			EntityKey:     row.EntityKey,
			ExternalID:    row.SourceID,
			Subject:       subject,
			DeleteMode:    deleteMode,
			Status:        initialStatus,
			Source:        shared.TombstoneSourceHubDetect,
			Reason:        "no longer present on canonical home",
			MemberStates:  map[string]shared.TombstoneMemberResult{},
		})
		if uerr != nil {
			continue
		}
		if autoPropagate {
			_, _ = r.PropagateTombstone(ctx, ts.ID, false, "")
		}
	}
}

func subjectOrKey(subject, entityKey string) string {
	if s := strings.TrimSpace(subject); s != "" {
		return s
	}
	return strings.TrimSpace(entityKey)
}

func itemKeyFromTombstoneEntityKey(entityKey, kind string) string {
	s := strings.TrimSpace(entityKey)
	prefix := strings.TrimSpace(kind) + ":"
	if kind != "" && strings.HasPrefix(s, prefix) {
		return strings.TrimSpace(strings.TrimPrefix(s, prefix))
	}
	return s
}
