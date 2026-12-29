package syncjobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Conflict resolution (issue #365 phase 3, kind-owned plans since issue
// #382): the admin's accept/reject decision on a detected non-hub edit.
// Accept applies the member's edit to the canonical home and fans out to
// the other members. Reject re-converges that member from the canonical
// home. Neither deletes on a member: member-only items survive a reject
// (they are simply not adopted), and adopting a member's deletions is
// delete propagation, a later phase.
//
// The writes behind each decision are the kind's converge plan ops
// (extras diff/adopt, title read/rename, record resolve); the engine
// keeps the decision flow, the copy-row lookups, and the conflict store.

// ResolveConflict applies one decision to an open conflict. accept=true
// makes the member's edit canonical; accept=false restores the canonical
// version on the member. The conflict row is kept as history — a later
// divergence at the same locus reopens it only when the member side
// changed again.
func (r *Runners) ResolveConflict(ctx context.Context, id string, accept bool) (SyncConflict, error) {
	if r == nil || r.Conflicts == nil || !r.Conflicts.Enabled() {
		return SyncConflict{}, fmt.Errorf("conflict store is disabled")
	}
	rec, ok := r.Conflicts.Get(strings.TrimSpace(id))
	if !ok {
		return SyncConflict{}, fmt.Errorf("conflict %q not found", id)
	}
	if rec.Status != ConflictStatusOpen {
		return SyncConflict{}, fmt.Errorf("conflict %q is already %s", id, rec.Status)
	}

	startedAt := time.Now().UTC()
	outcome, err := r.applyConflict(ctx, rec, accept)
	finishedAt := time.Now().UTC()
	r.recordConflictResolutionOp(rec, accept, outcome, err, startedAt, finishedAt)
	if err != nil {
		return SyncConflict{}, err
	}
	note := outcome.note
	status := ConflictStatusRejected
	if accept {
		status = ConflictStatusAccepted
	}
	return r.Conflicts.Resolve(rec.ID, status, note)
}

type conflictApplyOutcome struct {
	note          string
	changed       bool
	isDelete      bool
	targetService string
	sourceService string
	createdCount  int
	updatedCount  int
	deletedCount  int
}

func (r *Runners) recordConflictResolutionOp(rec SyncConflict, accept bool, out conflictApplyOutcome, applyErr error, startedAt, finishedAt time.Time) {
	if r == nil || r.Jobs == nil || !r.Jobs.Enabled() {
		return
	}
	jobType := SyncJobTypeConflictReject
	if accept {
		jobType = SyncJobTypeConflictAccept
	}
	hub := out.sourceService
	if hub == "" && accept {
		if h, _ := r.Host.SyncGroup(rec.Kind); h != "" {
			hub = h
		}
	}
	targetSvc := strings.TrimSpace(out.targetService)
	srcSvc := strings.TrimSpace(out.sourceService)
	if targetSvc == "" {
		if accept && hub != "" {
			targetSvc = hub
			srcSvc = rec.Service
		} else {
			targetSvc = rec.Service
			srcSvc = hub
		}
	}

	effect := shared.SyncEffectRead
	counts := shared.SyncOperationCounts{Examined: 1}
	outcome := shared.SyncOutcomeSucceeded
	summary := strings.TrimSpace(out.note)
	var errText, errClass string

	if applyErr != nil {
		outcome = shared.SyncOutcomeFailed
		errText = scrubSignalError(applyErr.Error())
		errClass, _ = ClassifyError(applyErr, 1, 0)
		if out.isDelete {
			effect = shared.SyncEffectDelete
		} else if out.changed || accept || rec.Field != ConflictFieldMissing {
			effect = shared.SyncEffectWrite
		}
		if summary == "" {
			summary = fmt.Sprintf("Failed to resolve %s conflict on %s", rec.Field, targetSvc)
		}
	} else if out.changed {
		if out.isDelete {
			effect = shared.SyncEffectDelete
			counts.Deleted = out.deletedCount
			if counts.Deleted == 0 {
				counts.Deleted = 1
			}
		} else {
			effect = shared.SyncEffectWrite
			counts.Created = out.createdCount
			counts.Updated = out.updatedCount
			if counts.Created == 0 && counts.Updated == 0 {
				counts.Updated = 1
			}
		}
		if summary == "" {
			if accept {
				summary = fmt.Sprintf("Accepted %s conflict on %s", rec.Field, targetSvc)
			} else {
				summary = fmt.Sprintf("Rejected %s conflict on %s", rec.Field, targetSvc)
			}
		}
	} else {
		effect = shared.SyncEffectRead
		counts.Skipped = 1
		if summary == "" {
			summary = fmt.Sprintf("Resolved %s conflict (no upstream write)", rec.Field)
		}
	}

	var durMS int64
	if finishedAt.After(startedAt) {
		durMS = finishedAt.Sub(startedAt).Milliseconds()
	}
	_, _ = r.Jobs.RecordOperation(SyncOperation{
		Trigger:       shared.SyncTriggerConflictResolve,
		Service:       targetSvc,
		SourceService: srcSvc,
		Kind:          rec.Kind,
		JobType:       jobType,
		Effect:        effect,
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

// applyConflict performs the writes behind one decision and returns the
// note and mutation summary to keep on the resolved row and operation log.
func (r *Runners) applyConflict(ctx context.Context, rec SyncConflict, accept bool) (conflictApplyOutcome, error) {
	row, ok := r.conflictCopyRow(rec)
	switch {
	case rec.Field == ConflictFieldMissing:
		return r.resolveMissing(ctx, rec, row, ok, accept)
	case rec.Field == ConflictFieldDelete:
		return r.resolveDeleteConflict(ctx, rec, row, ok, accept)
	case rec.Field == ConflictFieldTitle:
		return r.resolveTitle(ctx, rec, row, ok, accept)
	case rec.Field == ConflictFieldItems:
		return r.resolveItems(ctx, rec, row, ok, accept)
	case rec.Field == ConflictFieldRecord:
		return r.resolveRecord(ctx, rec, row, ok, accept)
	case rec.Field == ConflictFieldOrder:
		return r.resolveOrder(ctx, rec, row, ok, accept)
	default:
		return conflictApplyOutcome{}, fmt.Errorf("%w: unknown conflict field %q", ErrSyncTerminal, rec.Field)
	}
}

// planFor resolves a kind's converge plan from the registry (issue #382)
// — the engine never names a kind.
func (r *Runners) planFor(kind string) *kinds.ConvergePlan {
	if r == nil || r.Mirror == nil {
		return nil
	}
	k, ok := r.Mirror.RegistryKind(kind)
	if !ok {
		return nil
	}
	return k.Converge()
}

// conflictCopyRow finds the copy row the conflict is about — the pair of
// service-local ids resolve needs.
func (r *Runners) conflictCopyRow(rec SyncConflict) (copies.Record, bool) {
	if r.Copies == nil || !r.Copies.Enabled() {
		return copies.Record{}, false
	}
	for _, row := range r.Copies.GetByEntity(rec.Kind, rec.EntityKey) {
		if row.Service == rec.Service {
			return row, true
		}
	}
	return copies.Record{}, false
}

// resolveTitle renames: accept moves the canonical copy to the member's
// title, reject restores the canonical title on the member (issue #365
// phase 3). The read/rename pair is the kind's title ops (the playlist
// shape's plan).
func (r *Runners) resolveTitle(ctx context.Context, rec SyncConflict, row copies.Record, haveRow bool, accept bool) (conflictApplyOutcome, error) {
	if !haveRow || row.SourceID == "" || row.ExternalID == "" {
		return conflictApplyOutcome{}, fmt.Errorf("%w: the copy row for this playlist is gone", ErrSyncTerminal)
	}
	plan := r.planFor(rec.Kind)
	if plan == nil || plan.TitleOps == nil {
		return conflictApplyOutcome{}, fmt.Errorf("%w: kind %q has no title resolution", ErrSyncTerminal, rec.Kind)
	}
	memberTitle, err := plan.TitleOps.Read(ctx, rec.Service, row.ExternalID)
	if err != nil {
		return conflictApplyOutcome{}, planErr(err)
	}
	hubTitle, err := plan.TitleOps.Read(ctx, row.SourceService, row.SourceID)
	if err != nil {
		return conflictApplyOutcome{}, planErr(err)
	}
	if accept {
		if err := plan.TitleOps.Rename(ctx, row.SourceService, row.SourceID, memberTitle); err != nil {
			return conflictApplyOutcome{targetService: row.SourceService, sourceService: rec.Service}, planErr(err)
		}
		r.restampCopy(row, memberTitle, row.Watermark)
		if err := r.enqueueConverge(rec.Kind, rec.ID); err != nil {
			return conflictApplyOutcome{}, err
		}
		return conflictApplyOutcome{
			note:          fmt.Sprintf("canonical title set to %q; fanning out", memberTitle),
			changed:       true,
			targetService: row.SourceService,
			sourceService: rec.Service,
			updatedCount:  1,
		}, nil
	}
	if err := plan.TitleOps.Rename(ctx, rec.Service, row.ExternalID, hubTitle); err != nil {
		return conflictApplyOutcome{targetService: rec.Service, sourceService: row.SourceService}, planErr(err)
	}
	r.restampCopy(row, hubTitle, row.Watermark)
	return conflictApplyOutcome{
		note:          fmt.Sprintf("member title restored to %q", hubTitle),
		changed:       true,
		targetService: rec.Service,
		sourceService: row.SourceService,
		updatedCount:  1,
	}, nil
}

// resolveOrder settles a member-side item reorder (issue #378): accept
// makes the member's order canonical and fans out to the other copies,
// reject restores the canonical order on the member. A reorder never
// changes membership — items that exist only on the copy stay there.
// The probe/write pair is the kind's OrderOps plan op.
func (r *Runners) resolveOrder(ctx context.Context, rec SyncConflict, row copies.Record, haveRow bool, accept bool) (conflictApplyOutcome, error) {
	if !haveRow {
		return conflictApplyOutcome{}, fmt.Errorf("%w: the copy row for this conflict is gone", ErrSyncTerminal)
	}
	plan := r.planFor(rec.Kind)
	if plan == nil || plan.OrderOps == nil {
		return conflictApplyOutcome{}, fmt.Errorf("%w: kind %q has no order resolution", ErrSyncTerminal, rec.Kind)
	}
	hub := r.conflictHub(rec, row)
	watermark, found, err := plan.OrderOps.Resolve(ctx, hub, rec.Service, row.SourceID, row.ExternalID, accept)
	if err != nil {
		if accept {
			return conflictApplyOutcome{targetService: hub, sourceService: rec.Service}, planErr(err)
		}
		return conflictApplyOutcome{targetService: rec.Service, sourceService: hub}, planErr(err)
	}
	if !found {
		return conflictApplyOutcome{
			note:          "the member copy is gone; nothing to decide",
			targetService: rec.Service,
			sourceService: hub,
		}, nil
	}
	r.restampCopy(row, row.Version.Name, watermark)
	if !accept {
		return conflictApplyOutcome{
			note:          "canonical order restored on the member",
			changed:       true,
			targetService: rec.Service,
			sourceService: hub,
			updatedCount:  1,
		}, nil
	}
	// The member itself is unchanged: its watermark was refreshed to the
	// order it holds so the next converge updates instead of conflicting.
	if err := r.enqueueConverge(rec.Kind, rec.ID); err != nil {
		return conflictApplyOutcome{}, err
	}
	return conflictApplyOutcome{
		note:          "member order made canonical; fanning out",
		changed:       true,
		targetService: hub,
		sourceService: rec.Service,
		updatedCount:  1,
	}, nil
}

// resolveItems adopts (accept) or keeps local (reject) the items a member
// holds beyond the canonical home. Rejections never remove anything from
// the member — convergence is add-only by design. The diff and adoption
// are the kind's MemberExtras plan op.
func (r *Runners) resolveItems(ctx context.Context, rec SyncConflict, row copies.Record, haveRow bool, accept bool) (conflictApplyOutcome, error) {
	if !haveRow {
		return conflictApplyOutcome{}, fmt.Errorf("%w: the copy row for this conflict is gone", ErrSyncTerminal)
	}
	plan := r.planFor(rec.Kind)
	if plan == nil || plan.MemberExtras == nil {
		return conflictApplyOutcome{}, fmt.Errorf("%w: kind %q has no item adoption", ErrSyncTerminal, rec.Kind)
	}
	hub := r.conflictHub(rec, row)
	count, adopt, err := plan.MemberExtras(ctx, hub, rec.Service, row.SourceID, row.ExternalID)
	if err != nil {
		return conflictApplyOutcome{}, planErr(err)
	}
	if !accept {
		if err := r.enqueueConverge(rec.Kind, rec.ID); err != nil {
			return conflictApplyOutcome{}, err
		}
		note := "member re-converged from the canonical home"
		if count > 0 {
			note = fmt.Sprintf("%d member-only items kept local; the member was re-converged", count)
		}
		return conflictApplyOutcome{
			note:          note,
			changed:       false,
			targetService: rec.Service,
			sourceService: hub,
		}, nil
	}
	if count == 0 {
		return conflictApplyOutcome{
			note:          "nothing left to adopt",
			targetService: hub,
			sourceService: rec.Service,
		}, nil
	}
	if err := adopt(ctx); err != nil {
		return conflictApplyOutcome{targetService: hub, sourceService: rec.Service}, planErr(err)
	}
	if err := r.enqueueConverge(rec.Kind, rec.ID); err != nil {
		return conflictApplyOutcome{}, err
	}
	return conflictApplyOutcome{
		note:          fmt.Sprintf("%d member-only items adopted onto the canonical home; fanning out", count),
		changed:       true,
		targetService: hub,
		sourceService: rec.Service,
		createdCount:  count,
	}, nil
}

// resolveRecord settles a member-side entity edit: accept writes the
// member's version to the canonical home, reject writes the canonical
// version back onto the member (If-Match against the member's live etag,
// so the overwrite is the user's decision, not a silent one). The record
// reads, ref merges, and writes are the kind's RecordResolve plan op.
func (r *Runners) resolveRecord(ctx context.Context, rec SyncConflict, row copies.Record, haveRow bool, accept bool) (conflictApplyOutcome, error) {
	if !haveRow {
		return conflictApplyOutcome{}, fmt.Errorf("%w: the copy row for this conflict is gone", ErrSyncTerminal)
	}
	plan := r.planFor(rec.Kind)
	if plan == nil || plan.RecordResolve == nil {
		return conflictApplyOutcome{}, fmt.Errorf("%w: kind %q has no record resolution", ErrSyncTerminal, rec.Kind)
	}
	hub := r.conflictHub(rec, row)
	stamps, found, err := plan.RecordResolve(ctx, hub, rec.Service, rec.ExternalID, rec.Subject, accept)
	if err != nil {
		if accept {
			return conflictApplyOutcome{targetService: hub, sourceService: rec.Service}, planErr(err)
		}
		return conflictApplyOutcome{targetService: rec.Service, sourceService: hub}, planErr(err)
	}
	if !found {
		return conflictApplyOutcome{
			note:          "the member record is gone; nothing to decide",
			targetService: rec.Service,
			sourceService: hub,
		}, nil
	}
	r.stampPlaced(rec.Kind, stamps)
	if !accept {
		return conflictApplyOutcome{
			note:          "canonical version restored on the member",
			changed:       true,
			targetService: rec.Service,
			sourceService: hub,
			updatedCount:  1,
		}, nil
	}
	// The member itself is unchanged: its watermark was refreshed to the
	// live etag so the next converge updates instead of conflicting again.
	if err := r.enqueueConverge(rec.Kind, rec.ID); err != nil {
		return conflictApplyOutcome{}, err
	}
	return conflictApplyOutcome{
		note:          "member version written to the canonical home; fanning out",
		changed:       true,
		targetService: hub,
		sourceService: rec.Service,
		updatedCount:  1,
	}, nil
}

// resolveMissing settles a vanished member copy (issue #365 phase 3, delete
// propagation since issue #369). Reject re-creates it from the canonical home.
// Accept adopts the member's deletion via a durable sync tombstone: captures a
// recovery snapshot from the canonical home, deletes it on the canonical home,
// marks the vanished member copy deleted-on-purpose, and propagates to the
// remaining write-capable members (routing any diverged copies through the
// manual conflict path).
func (r *Runners) resolveMissing(ctx context.Context, rec SyncConflict, row copies.Record, haveRow bool, accept bool) (conflictApplyOutcome, error) {
	if !accept {
		if haveRow {
			r.Copies.Delete(rec.Kind, row.EntityKey, row.Service, row.ExternalID)
		}
		if err := r.enqueueConverge(rec.Kind, rec.ID); err != nil {
			return conflictApplyOutcome{}, err
		}
		return conflictApplyOutcome{
			note:          "copy re-created from the canonical home",
			changed:       false,
			targetService: rec.Service,
		}, nil
	}

	plan := r.planFor(rec.Kind)
	if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported || plan.DeleteOps.DeleteOnHub == nil {
		return conflictApplyOutcome{targetService: rec.Service}, fmt.Errorf("%w: canonical home connector does not support deleting %s", ErrSyncTerminal, rec.Kind)
	}
	if r.Tombstones == nil || !r.Tombstones.Enabled() {
		return conflictApplyOutcome{targetService: rec.Service}, fmt.Errorf("%w: sync tombstone store is disabled", ErrSyncTerminal)
	}
	hub := r.conflictHub(rec, row)
	if hub == "" || hub == rec.Service {
		return conflictApplyOutcome{targetService: rec.Service}, fmt.Errorf("%w: no distinct canonical home to adopt deletion onto", ErrSyncTerminal)
	}
	if connectors.LocalImportStoreIDs()[hub] {
		return conflictApplyOutcome{targetService: hub, sourceService: rec.Service}, fmt.Errorf("%w: read-only source cannot receive hub deletion", ErrSyncTerminal)
	}
	deleteMode := plan.DeleteOps.Semantics.Mode
	if r.Host != nil {
		if _, relMode := r.Host.SyncDeletePolicy(rec.Kind); relMode != "" && tombstoneModeAllowed(plan.DeleteOps.Semantics, relMode) {
			deleteMode = relMode
		}
	}
	if deleteMode == "" {
		deleteMode = shared.TombstoneDeleteModeEntity
	}

	sourceID := ""
	if haveRow {
		sourceID = row.SourceID
	}
	entityKey := rec.EntityKey
	subject := rec.Subject
	var snapshot json.RawMessage
	if plan.DeleteOps.CaptureSnapshot != nil {
		if snap, capSubject, err := plan.DeleteOps.CaptureSnapshot(ctx, hub, sourceID, entityKey, ""); err == nil {
			snapshot = snap
			if subject == "" {
				subject = capSubject
			}
		}
	}
	alreadyGone, err := plan.DeleteOps.DeleteOnHub(ctx, hub, sourceID, entityKey, "", "", deleteMode, snapshot)
	if err != nil {
		return conflictApplyOutcome{isDelete: true, targetService: hub, sourceService: rec.Service}, planErr(err)
	}
	if r.Copies != nil && r.Copies.Enabled() {
		if haveRow {
			_ = r.Copies.MarkDeleted(rec.Kind, row.EntityKey, rec.Service, row.ExternalID, "deletion adopted from member copy")
			if sourceID != "" {
				_, _ = r.Copies.MarkSourceDeleted(rec.Kind, hub, sourceID, "deleted on canonical home via adopted member deletion")
			}
		}
		_, _ = r.Copies.MarkEntityDeleted(rec.Kind, entityKey, hub, "deleted on canonical home via adopted member deletion")
	}

	_, members := r.syncGroup(rec.Kind)
	// Use eligibleDeleteTargets so blocked, non-write-capable, and local-import
	// members are never targeted for deletion propagation (issue #369).
	hasRemaining := false
	for _, m := range r.eligibleDeleteTargets(rec.Kind, plan, hub, members) {
		if m != rec.Service {
			hasRemaining = true
			break
		}
	}
	initialStatus := shared.TombstoneStatusPropagated
	if hasRemaining {
		initialStatus = shared.TombstoneStatusPending
	}
	ts, err := r.Tombstones.Upsert(shared.SyncTombstone{
		Kind:          rec.Kind,
		SourceService: hub,
		SourceID:      sourceID,
		EntityKey:     entityKey,
		ExternalID:    sourceID,
		Subject:       subject,
		DeleteMode:    deleteMode,
		Status:        initialStatus,
		Source:        shared.TombstoneSourceConflictAccept,
		Reason:        fmt.Sprintf("adopted member deletion from %s", rec.Service),
		Snapshot:      snapshot,
		MemberStates: map[string]shared.TombstoneMemberResult{
			rec.Service: {
				Service:      rec.Service,
				ExternalID:   rec.ExternalID,
				Status:       shared.TombstoneMemberDeleted,
				Mode:         deleteMode,
				PropagatedAt: time.Now().UTC(),
			},
		},
	})
	if err != nil {
		return conflictApplyOutcome{isDelete: true, targetService: hub, sourceService: rec.Service}, err
	}
	if hasRemaining && r.Jobs != nil && r.Jobs.Enabled() {
		payload := map[string]any{
			"kind":           rec.Kind,
			"tombstone_id":   ts.ID,
			"source_service": hub,
			"skip_service":   rec.Service,
			"delete_mode":    deleteMode,
		}
		enq := NewSyncEnqueue(rec.Kind, SyncJobTypeDeletePropagate, "", "tombstone:"+ts.ID+":conflict:"+rec.ID, payload)
		enq.Trigger = shared.SyncTriggerConflictResolve
		_, _ = r.Jobs.Enqueue(enq)
	}
	if r.Host != nil {
		r.Host.InvalidateService(hub)
		r.Host.InvalidateLibraryKind(rec.Kind)
		r.Host.AuditSyncAction(hub, rec.Kind, "sync.tombstone.adopted_delete", true)
	}
	note := fmt.Sprintf("adopted deletion onto %s via sync tombstone #%s", hub, ts.ID)
	if hasRemaining {
		note += "; propagating to remaining copies"
	}
	deletedCount := 1
	if alreadyGone {
		deletedCount = 0
	}
	return conflictApplyOutcome{
		note:          note,
		changed:       !alreadyGone,
		isDelete:      true,
		deletedCount:  deletedCount,
		targetService: hub,
		sourceService: rec.Service,
	}, nil
}

// resolveDeleteConflict settles a delete-propagation divergence on a member
// (issue #369). Accept forces the tombstone deletion on this member copy;
// Reject keeps this member copy untouched and records "kept" on the tombstone
// so propagation does not re-flag it every run.
func (r *Runners) resolveDeleteConflict(ctx context.Context, rec SyncConflict, row copies.Record, haveRow bool, accept bool) (conflictApplyOutcome, error) {
	plan := r.planFor(rec.Kind)
	if plan == nil || plan.DeleteOps == nil || !plan.DeleteOps.Semantics.Supported || plan.DeleteOps.DeleteOnMember == nil {
		return conflictApplyOutcome{}, fmt.Errorf("%w: kind %q does not support delete resolution", ErrSyncTerminal, rec.Kind)
	}
	if connectors.LocalImportStoreIDs()[rec.Service] {
		return conflictApplyOutcome{targetService: rec.Service}, fmt.Errorf("%w: read-only local import store cannot be deleted", ErrSyncTerminal)
	}
	var (
		ts    shared.SyncTombstone
		hasTS bool
	)
	if r.Tombstones != nil && r.Tombstones.Enabled() {
		if rec.TombstoneID != "" {
			ts, hasTS = r.Tombstones.Get(rec.TombstoneID)
		}
		if !hasTS {
			ts, hasTS = r.Tombstones.FindActiveForEntity(rec.Kind, rec.EntityKey)
		}
	}

	hub := r.conflictHub(rec, row)
	if hasTS && ts.SourceService != "" {
		hub = ts.SourceService
	}
	if !accept {
		if hasTS && r.Tombstones != nil && r.Tombstones.Enabled() {
			if updated, uerr := r.Tombstones.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
				Service:      rec.Service,
				ExternalID:   rec.ExternalID,
				Status:       shared.TombstoneMemberKept,
				ConflictID:   rec.ID,
				PropagatedAt: time.Now().UTC(),
			}, ""); uerr == nil {
				_, members := r.syncGroup(rec.Kind)
				expected := r.eligibleDeleteTargets(rec.Kind, plan, hub, members)
				newStatus := shared.DeriveTombstoneStatus(updated.MemberStates, expected)
				_, _ = r.Tombstones.UpdateStatus(ts.ID, newStatus, "")
			}
		}
		return conflictApplyOutcome{
			note:          "member copy kept untouched; deletion rejected",
			changed:       false,
			targetService: rec.Service,
			sourceService: ts.SourceService,
		}, nil
	}

	extID := rec.ExternalID
	etag := ""
	name := rec.Subject
	itemCount := 0
	orderMark := ""
	if haveRow {
		if extID == "" {
			extID = row.ExternalID
		}
		etag = row.Watermark
		if etag == "" {
			etag = row.Version.ETag
		}
		if name == "" {
			name = row.Version.Name
		}
		itemCount = row.Version.ItemCount
	}
	deleteMode := plan.DeleteOps.Semantics.Mode
	if hasTS && ts.DeleteMode != "" {
		deleteMode = ts.DeleteMode
	}
	res, err := plan.DeleteOps.DeleteOnMember(ctx, kinds.DeleteMemberInput{
		Hub:        hub,
		Member:     rec.Service,
		HubID:      ts.SourceID,
		MemberID:   extID,
		EntityKey:  rec.EntityKey,
		ItemKey:    ts.ItemKey,
		ExternalID: extID,
		ETag:       etag,
		Name:       name,
		ItemCount:  itemCount,
		OrderMark:  orderMark,
		Subject:    name,
		DeleteMode: deleteMode,
		Snapshot:   ts.Snapshot,
		Force:      true,
	})
	if err != nil {
		return conflictApplyOutcome{isDelete: true, targetService: rec.Service, sourceService: hub}, planErr(err)
	}
	if res.Status == shared.TombstoneMemberSkipped {
		reason := strings.TrimSpace(res.SkippedReason)
		if reason == "" {
			reason = "deletion is not supported on this member"
		}
		if hasTS && r.Tombstones != nil && r.Tombstones.Enabled() {
			_, _ = r.Tombstones.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
				Service:      rec.Service,
				ExternalID:   extID,
				Status:       shared.TombstoneMemberSkipped,
				Mode:         res.Mode,
				Error:        reason,
				PropagatedAt: time.Now().UTC(),
			}, shared.TombstoneStatusPartial)
		}
		return conflictApplyOutcome{
			note:          "delete skipped: " + reason,
			changed:       false,
			isDelete:      false,
			targetService: rec.Service,
			sourceService: hub,
		}, nil
	}
	if r.Copies != nil && r.Copies.Enabled() {
		if extID != "" {
			_ = r.Copies.MarkDeleted(rec.Kind, rec.EntityKey, rec.Service, extID, "deleted after admin accepted delete conflict")
		} else {
			_, _ = r.Copies.MarkEntityDeleted(rec.Kind, rec.EntityKey, rec.Service, "deleted after admin accepted delete conflict")
		}
	}
	if hasTS && r.Tombstones != nil && r.Tombstones.Enabled() {
		memberStatus := res.Status
		if memberStatus == "" {
			memberStatus = shared.TombstoneMemberDeleted
		}
		if updated, uerr := r.Tombstones.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
			Service:      rec.Service,
			ExternalID:   extID,
			Status:       memberStatus,
			Mode:         res.Mode,
			PropagatedAt: time.Now().UTC(),
		}, ""); uerr == nil {
			_, members := r.syncGroup(rec.Kind)
			expected := r.eligibleDeleteTargets(rec.Kind, plan, hub, members)
			newStatus := shared.DeriveTombstoneStatus(updated.MemberStates, expected)
			_, _ = r.Tombstones.UpdateStatus(ts.ID, newStatus, "")
		}
	}
	if r.Host != nil {
		r.Host.InvalidateService(rec.Service)
		r.Host.InvalidateLibraryKind(rec.Kind)
		r.Host.AuditSyncAction(rec.Service, rec.Kind, "sync.tombstone.conflict_accepted", true)
	}
	note := "deletion applied to member copy after review"
	deletedCount := 1
	if res.AlreadyGone {
		note = "member copy was already absent; marked deleted on purpose"
		deletedCount = 0
	} else if res.Status == shared.TombstoneMemberEmptied {
		note = "member list emptied after review"
	}
	return conflictApplyOutcome{
		note:          note,
		changed:       !res.AlreadyGone,
		isDelete:      true,
		deletedCount:  deletedCount,
		targetService: rec.Service,
		sourceService: hub,
	}, nil
}

// enqueueConverge schedules a converge run so an accept fans out and a
// reject re-converges the member (issue #365 phase 3).
func (r *Runners) enqueueConverge(kind, conflictID string) error {
	if r.Jobs == nil || !r.Jobs.Enabled() {
		return nil // fail-open: the scheduled run still fans out
	}
	enq := NewSyncEnqueue(kind, SyncJobTypeConverge, "", "conflict:"+conflictID, nil)
	enq.Trigger = shared.SyncTriggerConflictResolve
	_, err := r.Jobs.Enqueue(enq)
	return err
}

// restampCopy refreshes the copy row after a resolution so the watermark
// records what is now on the member (and the next check stays quiet).
// name and watermark carry the fields the resolution changed; callers pass
// the row's own values to preserve the rest.
func (r *Runners) restampCopy(row copies.Record, name, watermark string) {
	r.Mirror.RecordMirrorCopy(row.Kind, row.SourceService, row.SourceID,
		row.Service, row.ExternalID, name, row.Version.ItemCount, row.Version.SnapshotID, watermark)
}

// stampPlaced records per-item watermarks for a resolution write.
func (r *Runners) stampPlaced(kind string, stamps []kinds.ItemStamp) {
	for _, st := range stamps {
		r.Mirror.RecordMirrorItemCopy(kind, st.EntityName, st.Service, st.ExternalID, st.Name, st.ETag)
	}
}

// conflictHub resolves the kind's canonical home for a resolution write.
func (r *Runners) conflictHub(rec SyncConflict, row copies.Record) string {
	if hub, _ := r.Host.SyncGroup(rec.Kind); hub != "" {
		return hub
	}
	return row.SourceService
}
