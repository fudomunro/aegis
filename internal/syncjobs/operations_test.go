package syncjobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func openTestOpJobStore(t *testing.T) *JobStore {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sync.db")
	store, err := OpenJobStore(nil, p)
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestSyncOperationStore_AppendFilterSummarizeAndPrune(t *testing.T) {
	store := openTestOpJobStore(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	// Disabled store fails open without error.
	disabled, err := OpenOperationStore(nil, "")
	if err != nil || disabled.Enabled() {
		t.Fatalf("disabled store: enabled=%v err=%v", disabled.Enabled(), err)
	}
	if _, err := disabled.RecordOperation(SyncOperation{JobType: "ingest"}); err != nil {
		t.Fatalf("disabled RecordOperation: %v", err)
	}
	if _, err := disabled.ListOperations(SyncOperationFilter{}); err != nil {
		t.Fatalf("disabled ListOperations: %v", err)
	}
	if _, err := disabled.SummarizeOperations(SyncOperationSummaryFilter{}); err != nil {
		t.Fatalf("disabled SummarizeOperations: %v", err)
	}

	// Standalone OperationStore sharing the same DB handle works identically.
	opStore, err := OpenOperationStore(store.DB(), store.Path())
	if err != nil {
		t.Fatalf("OpenOperationStore: %v", err)
	}

	// Empty job_type is rejected.
	if _, err := store.RecordOperation(SyncOperation{}); err == nil {
		t.Fatal("expected empty job_type to fail")
	}

	// Seed operations across different times, services, kinds, effects, and outcomes.
	seed := []SyncOperation{
		{
			JobID: "1", Trigger: shared.SyncTriggerSchedule, Service: "svc-read", Kind: "records",
			JobType: SyncJobTypeHygieneCheck, CheckID: "dup-items",
			Effect: shared.SyncEffectRead,
			Outcome: shared.SyncOutcomeSucceeded,
			Counts:  shared.SyncOperationCounts{Examined: 5, Extra: map[string]int{"opportunities_found": 2}},
			Summary: "Found 2 open for alice@corp.internal token=secret123",
			StartedAt: now.Add(-2 * time.Hour), FinishedAt: now.Add(-2 * time.Hour).Add(150 * time.Millisecond),
		},
		{
			JobID: "2", Trigger: shared.SyncTriggerApproval, Service: "svc-write", Kind: "records",
			JobType: SyncJobTypeHygieneApply, CheckID: "dup-items",
			Effect:  shared.SyncEffectWriteDelete,
			Outcome: shared.SyncOutcomeSucceeded,
			Counts:  shared.SyncOperationCounts{Examined: 2, Updated: 1, Deleted: 2, Merged: 2, Renamed: 1, Extra: map[string]int{"opportunities_cleared": 1}},
			Summary: "Merged 2 duplicates; renamed canonical",
			StartedAt: now.Add(-1 * time.Hour), FinishedAt: now.Add(-1 * time.Hour).Add(250 * time.Millisecond),
		},
		{
			JobID: "3", Trigger: shared.SyncTriggerApproval, Service: "svc-write", Kind: "records",
			JobType: SyncJobTypeHygieneApply, CheckID: "dup-items",
			Effect:  shared.SyncEffectDelete,
			DryRun:  true, // dry_run MUST force effect=read!
			Outcome: shared.SyncOutcomeSucceeded,
			Counts:  shared.SyncOperationCounts{Examined: 2, Deleted: 0, Updated: 0},
			Summary: "Dry run preview",
			StartedAt: now.Add(-30 * time.Minute), FinishedAt: now.Add(-30 * time.Minute),
		},
		{
			JobID: "4", Trigger: shared.SyncTriggerConflictResolve, Service: "svc-target", SourceService: "svc-hub", Kind: "records",
			JobType: SyncJobTypeConflictAccept,
			Effect:  shared.SyncEffectWrite,
			Outcome: shared.SyncOutcomePartial,
			Counts:  shared.SyncOperationCounts{Examined: 1, Created: 2, Skipped: 1},
			Summary: "Accepted items",
			StartedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-10 * time.Minute),
		},
		{
			JobID: "5", Trigger: shared.SyncTriggerSchedule, Service: "svc-target", Kind: "records",
			JobType: SyncJobTypeConverge,
			Effect:  shared.SyncEffectWrite,
			Outcome: shared.SyncOutcomeFailed,
			Counts:  shared.SyncOperationCounts{Failed: 1},
			Error:   "upstream 500 for alice@corp.internal Bearer abcdef12345",
			ErrorClass: SyncErrorClassTerminal,
			StartedAt: now.Add(-5 * time.Minute), FinishedAt: now.Add(-5 * time.Minute),
		},
		{
			JobID: "6", Trigger: shared.SyncTriggerManual, Service: "svc-read", Kind: "records",
			JobType: SyncJobTypeIngest,
			Effect:  shared.SyncEffectRead,
			Outcome: shared.SyncOutcomeCanceled,
			StartedAt: now.Add(-3 * time.Minute), FinishedAt: now.Add(-3 * time.Minute),
		},
		{
			JobID: "7", Trigger: shared.SyncTriggerSystem, Service: "svc-old", Kind: "legacy",
			JobType: SyncJobTypeIngest,
			Effect:  shared.SyncEffectRead,
			Outcome: shared.SyncOutcomeSucceeded,
			StartedAt: now.Add(-10 * 24 * time.Hour), FinishedAt: now.Add(-10 * 24 * time.Hour),
		},
	}

	for _, op := range seed {
		if _, err := opStore.RecordOperation(op); err != nil {
			t.Fatalf("RecordOperation(%s): %v", op.JobType, err)
		}
	}

	// Verify redaction and dry_run effect enforcement.
	page, err := store.ListOperations(SyncOperationFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListOperations: %v", err)
	}
	if page.Total != 7 || len(page.Operations) != 7 {
		t.Fatalf("total=%d len=%d, want 7", page.Total, len(page.Operations))
	}
	for _, op := range page.Operations {
		if op.DryRun && op.Effect != shared.SyncEffectRead {
			t.Fatalf("dry-run op %s has effect %q, want read", op.ID, op.Effect)
		}
		if op.ID == "5" {
			if op.Error == "" || op.ErrorClass != SyncErrorClassTerminal {
				t.Fatalf("failed op missing error/class: %+v", op)
			}
			if containsSubstring(op.Error, "alice@corp.internal") || containsSubstring(op.Error, "abcdef12345") {
				t.Fatalf("error not scrubbed: %q", op.Error)
			}
		}
		if op.ID == "1" {
			if containsSubstring(op.Summary, "alice@corp.internal") || containsSubstring(op.Summary, "secret123") {
				t.Fatalf("summary not scrubbed: %q", op.Summary)
			}
		}
	}

	// Window filter: 24h excludes the 10-day-old op.
	page24, err := store.ListOperations(SyncOperationFilter{Window: "24h", Limit: 20})
	if err != nil || page24.Total != 6 {
		t.Fatalf("24h list: total=%d err=%v, want 6", page24.Total, err)
	}

	// Effect filter: mutating, delete, write, read.
	mutPage, err := store.ListOperations(SyncOperationFilter{Effect: shared.SyncEffectFilterMutating})
	if err != nil || mutPage.Total != 3 { // op 2 (write_delete), op 4 (write), op 5 (write)
		t.Fatalf("mutating total=%d err=%v, want 3", mutPage.Total, err)
	}
	delPage, err := store.ListOperations(SyncOperationFilter{Effect: shared.SyncEffectDelete})
	if err != nil || delPage.Total != 1 || delPage.Operations[0].ID != "2" {
		t.Fatalf("delete filter: %+v err=%v", delPage, err)
	}
	wrPage, err := store.ListOperations(SyncOperationFilter{Effect: shared.SyncEffectWrite})
	if err != nil || wrPage.Total != 3 { // op 2 (write_delete), op 4 (write), op 5 (write)
		t.Fatalf("write filter: total=%d err=%v, want 3", wrPage.Total, err)
	}
	rdPage, err := store.ListOperations(SyncOperationFilter{Effect: shared.SyncEffectRead, Window: "24h"})
	if err != nil || rdPage.Total != 3 { // ops 1, 3 (dry_run!), 6
		t.Fatalf("read 24h filter: total=%d err=%v, want 3", rdPage.Total, err)
	}

	// Outcome, service, kind, job_type, pagination.
	failPage, err := store.ListOperations(SyncOperationFilter{Outcome: shared.SyncOutcomeFailed})
	if err != nil || failPage.Total != 1 || failPage.Operations[0].ID != "5" {
		t.Fatalf("failed filter: %+v err=%v", failPage, err)
	}
	p1, err := store.ListOperations(SyncOperationFilter{Limit: 2, Offset: 0})
	if err != nil || len(p1.Operations) != 2 || !p1.HasMore || p1.Total != 7 {
		t.Fatalf("page 1: %+v err=%v", p1, err)
	}
	p2, err := store.ListOperations(SyncOperationFilter{Limit: 2, Offset: 6})
	if err != nil || len(p2.Operations) != 1 || p2.HasMore {
		t.Fatalf("page last: %+v err=%v", p2, err)
	}
	if _, err := store.ListOperations(SyncOperationFilter{Effect: "nope"}); err == nil {
		t.Fatal("expected invalid effect error")
	}
	if _, err := store.ListOperations(SyncOperationFilter{Outcome: "nope"}); err == nil {
		t.Fatal("expected invalid outcome error")
	}
	if _, err := store.ListOperations(SyncOperationFilter{Window: "99h"}); err == nil {
		t.Fatal("expected invalid window error")
	}

	// Summary over 24h.
	sum, err := store.SummarizeOperations(SyncOperationSummaryFilter{Window: "24h"})
	if err != nil {
		t.Fatalf("SummarizeOperations: %v", err)
	}
	if sum.Window != "24h" || sum.Totals.Total != 6 {
		t.Fatalf("unexpected summary totals: %+v", sum)
	}
	if sum.Totals.Succeeded != 3 || sum.Totals.Partial != 1 || sum.Totals.Failed != 1 || sum.Totals.Canceled != 1 {
		t.Fatalf("unexpected outcome breakdown: %+v", sum.Totals)
	}
	if sum.Totals.ReadOnly != 3 || sum.Totals.Mutating != 3 || sum.Totals.Writes != 3 || sum.Totals.Deletes != 1 {
		t.Fatalf("unexpected effect breakdown: %+v", sum.Totals)
	}
	if sum.Totals.Created != 2 || sum.Totals.Updated != 1 || sum.Totals.Deleted != 2 || sum.Totals.Merged != 2 || sum.Totals.Renamed != 1 {
		t.Fatalf("unexpected item counts: %+v", sum.Totals)
	}
	if len(sum.ByService) == 0 || len(sum.ByKind) == 0 || len(sum.ByJobType) == 0 || len(sum.RecentMutations) != 3 {
		t.Fatalf("unexpected breakdown sizes: svc=%d kind=%d jt=%d mut=%d",
			len(sum.ByService), len(sum.ByKind), len(sum.ByJobType), len(sum.RecentMutations))
	}

	// Observed facets.
	facets := store.ObservedOperationFacets()
	if len(facets.Services) != 4 || len(facets.Kinds) != 2 || len(facets.JobTypes) != 5 {
		t.Fatalf("unexpected facets: %+v", facets)
	}

	// Operations survive 7-day job pruning (Prune only touches sync_jobs).
	n, err := store.Prune(7 * 24 * time.Hour)
	if err != nil || n != 0 {
		t.Fatalf("Prune jobs = (%d, %v)", n, err)
	}
	allAfterJobPrune, _ := store.ListOperations(SyncOperationFilter{Limit: 20})
	if allAfterJobPrune.Total != 7 {
		t.Fatalf("operations lost on job prune: %d", allAfterJobPrune.Total)
	}

	// Configurable retention prunes operations older than 30 days; nothing pruned at default 30d for 10d old row.
	if n, err := store.PruneOperations(store.OperationRetention()); err != nil || n != 0 {
		t.Fatalf("PruneOperations(30d) = (%d, %v), want (0, nil)", n, err)
	}
	// Set 7-day retention -> prunes the 10-day-old op.
	store.SetOperationRetention(7 * 24 * time.Hour)
	if n, err := store.PruneOperations(0); err != nil || n != 1 {
		t.Fatalf("PruneOperations(7d) = (%d, %v), want (1, nil)", n, err)
	}
}

func containsSubstring(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestSyncWorker_RecordsOperationsAcrossRunners(t *testing.T) {
	store := openTestOpJobStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := NewRunnerRegistry()

	// Register test runners covering read, write, delete, dry_run, failure, and missing runner.
	reg.Register(stubSyncRunner{
		jobTypes: []string{SyncJobTypeIngest}, kind: "records",
		effect: shared.SyncEffectRead,
		fn: func(ctx context.Context, job SyncJob) (SyncStep, error) {
			return SyncStep{
				Done: true, Effect: shared.SyncEffectRead, TargetService: job.Service,
				Counts:   &shared.SyncOperationCounts{Examined: 10, Skipped: 2, Extra: map[string]int{"stored": 8}},
				Progress: map[string]any{"service": job.Service, "listed": 10, "stored": 8, "skipped": 2, "effect": shared.SyncEffectRead},
			}, nil
		},
	})
	reg.Register(stubSyncRunner{
		jobTypes: []string{SyncJobTypeMirror}, kind: "records",
		effect: shared.SyncEffectWrite,
		fn: func(ctx context.Context, job SyncJob) (SyncStep, error) {
			return SyncStep{
				Done: true, Effect: shared.SyncEffectWrite, TargetService: job.Service, SourceService: "src-a",
				Counts:   &shared.SyncOperationCounts{Examined: 4, Created: 4},
				Progress: map[string]any{"kind": "records", "target_service": job.Service, "source_service": "src-a", "planned": 4, "copied": 4, "effect": shared.SyncEffectWrite},
			}, nil
		},
	})
	reg.Register(stubSyncRunner{
		jobTypes: []string{SyncJobTypeHygieneApply}, kind: "",
		effect: shared.SyncEffectDelete,
		fn: func(ctx context.Context, job SyncJob) (SyncStep, error) {
			if payloadBool(job.Payload, "dry_run") {
				return SyncStep{
					Done: true, Effect: shared.SyncEffectRead, DryRun: true, TargetService: job.Service, CheckID: "dup",
					Counts:   &shared.SyncOperationCounts{Examined: 2},
					Progress: map[string]any{"service": job.Service, "check_id": "dup", "kind": "records", "dry_run": true, "would_apply": true, "would_modify": 2, "effect": shared.SyncEffectRead},
				}, nil
			}
			return SyncStep{
				Done: true, Effect: shared.SyncEffectWriteDelete, TargetService: job.Service, CheckID: "dup",
				Counts:   &shared.SyncOperationCounts{Examined: 2, Updated: 1, Deleted: 2, Merged: 2},
				Progress: map[string]any{"service": job.Service, "check_id": "dup", "kind": "records", "effect": shared.SyncEffectWriteDelete, "updated": 1, "deleted": 2, "merged": 2, "message": "Merged 2 duplicates"},
			}, nil
		},
	})
	reg.Register(stubSyncRunner{
		jobTypes: []string{SyncJobTypeCanary}, kind: "records",
		effect: shared.SyncEffectRead,
		fn: func(ctx context.Context, job SyncJob) (SyncStep, error) {
			return SyncStep{}, ErrSyncTerminal
		},
	})

	worker := NewSyncWorker(store, reg, SyncWorkerOptions{Workers: 1, Logger: logger})
	ctx := context.Background()

	// 1. Read-only ingest.
	_, _ = store.Enqueue(SyncEnqueue{Kind: "records", JobType: SyncJobTypeIngest, Service: "svc-a", Trigger: shared.SyncTriggerSyncNow})
	// 2. Mirror write.
	_, _ = store.Enqueue(SyncEnqueue{Kind: "records", JobType: SyncJobTypeMirror, Service: "svc-b", Trigger: shared.SyncTriggerManual})
	// 3. Hygiene apply dry-run -> MUST be read, dry_run=true!
	oppDry := shared.CleanupOpportunity{ID: "opp1", Service: "svc-b", Kind: "records", CheckID: "dup", Fingerprint: "fp1", Summary: "dup pair"}
	oppDry.Revision = shared.HygieneOpportunityRevision(oppDry)
	if _, err := EnqueueHygieneApply(store, "records", oppDry, oppDry.Revision, true); err != nil {
		t.Fatalf("EnqueueHygieneApply dry: %v", err)
	}
	// 4. Hygiene apply live -> write_delete, trigger=approval.
	enqLive := SyncEnqueue{Kind: "hygiene", JobType: SyncJobTypeHygieneApply, Service: "svc-b", Trigger: shared.SyncTriggerApproval, EntityKey: "opp:opp2", Payload: map[string]any{"opportunity_id": "opp2", "revision": "rev2"}, approved: true}
	_, _ = store.Enqueue(enqLive)
	// 5. Failing canary (MaxAttempts: 1 -> fails terminally immediately).
	_, _ = store.Enqueue(SyncEnqueue{Kind: "records", JobType: SyncJobTypeCanary, Service: "svc-a", MaxAttempts: 1, Trigger: shared.SyncTriggerSchedule})
	// 6. Canceled queued job.
	cancelJob, _ := store.Enqueue(SyncEnqueue{Kind: "records", JobType: SyncJobTypeIngest, Service: "svc-c", Trigger: shared.SyncTriggerManual})
	_, _ = store.Cancel(cancelJob.ID)

	// Drain queue.
	for worker.RunOnce(ctx, "w1") {
	}

	page, err := store.ListOperations(SyncOperationFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListOperations: %v", err)
	}
	if page.Total != 6 {
		t.Fatalf("recorded %d operations, want 6: %+v", page.Total, page.Operations)
	}

	byType := map[string]SyncOperation{}
	dryCount := 0
	for _, op := range page.Operations {
		if op.JobType == SyncJobTypeHygieneApply && op.DryRun {
			dryCount++
			if op.Effect != shared.SyncEffectRead {
				t.Fatalf("dry-run hygiene_apply effect = %q, want read", op.Effect)
			}
			continue
		}
		byType[op.JobType] = op
	}
	if dryCount != 1 {
		t.Fatalf("expected 1 dry-run hygiene_apply op, got %d", dryCount)
	}
	if byType[SyncJobTypeIngest].Effect != shared.SyncEffectRead || byType[SyncJobTypeIngest].Outcome != shared.SyncOutcomeCanceled {
		// Note: cancelJob ran after ingest on svc-a, so ingest op is the canceled one on svc-c.
		if byType[SyncJobTypeIngest].Service != "svc-c" {
			t.Fatalf("expected canceled ingest on svc-c, got %+v", byType[SyncJobTypeIngest])
		}
	}
	if m := byType[SyncJobTypeMirror]; m.Effect != shared.SyncEffectWrite || m.Counts.Created != 4 || m.SourceService != "src-a" || m.Trigger != shared.SyncTriggerManual {
		t.Fatalf("unexpected mirror op: %+v", m)
	}
	if h := byType[SyncJobTypeHygieneApply]; h.Effect != shared.SyncEffectWriteDelete || h.Trigger != shared.SyncTriggerApproval || h.Counts.Deleted != 2 || h.Counts.Updated != 1 {
		t.Fatalf("unexpected live hygiene_apply op: %+v", h)
	}
	if c := byType[SyncJobTypeCanary]; c.Effect != shared.SyncEffectRead || c.Outcome != shared.SyncOutcomeFailed || c.Trigger != shared.SyncTriggerSchedule || c.ErrorClass != SyncErrorClassTerminal {
		t.Fatalf("unexpected failed canary op: %+v", c)
	}

	// Missing runner records terminal failure operation.
	_, _ = store.Enqueue(SyncEnqueue{Kind: "records", JobType: "unregistered_job", Service: "svc-x"})
	worker.RunOnce(ctx, "w1")
	missPage, _ := store.ListOperations(SyncOperationFilter{JobTypes: []string{"unregistered_job"}})
	if missPage.Total != 1 || missPage.Operations[0].Outcome != shared.SyncOutcomeFailed {
		t.Fatalf("expected failed op for missing runner, got %+v", missPage)
	}
}

type stubSyncRunner struct {
	jobTypes []string
	kind     string
	effect   string
	fn       func(ctx context.Context, job SyncJob) (SyncStep, error)
}

func (s stubSyncRunner) JobTypes() []string               { return s.jobTypes }
func (s stubSyncRunner) Kind() string                     { return s.kind }
func (s stubSyncRunner) DefaultEffect(job SyncJob) string { return s.effect }
func (s stubSyncRunner) Run(ctx context.Context, job SyncJob) (SyncStep, error) {
	return s.fn(ctx, job)
}

func TestConvergeRunner_EmitsPerTargetOperationsAndDryRunReadOnly(t *testing.T) {
	hub := &entityStubConn{contacts: []kinds.Contact{{Name: "Ada"}, {Name: "Bob"}}}
	memA := &entityStubConn{}
	memB := &entityStubConn{}
	conns := map[string]connectors.ServiceConnector{
		"hub-svc": hub,
		"mem-a":   memA,
		"mem-b":   memB,
	}
	_, store, worker := convergeTestRunners(t, "contacts", "hub-svc", []string{"hub-svc", "mem-a", "mem-b"}, conns)

	// Real converge fan-out across 2 targets -> 2 per-target write operations (never service="").
	enq := NewSyncEnqueue("contacts", SyncJobTypeConverge, "", "fanout", nil)
	enq.Trigger = shared.SyncTriggerSchedule
	job, err := store.Enqueue(enq)
	if err != nil {
		t.Fatalf("enqueue converge: %v", err)
	}
	for i := 0; i < 6 && worker.RunOnce(context.Background(), "w1"); i++ {
	}
	gotJob, _ := store.GetByID(job.ID)
	if gotJob.State != SyncJobSucceeded {
		t.Fatalf("converge state = %s, err = %s", gotJob.State, gotJob.LastError)
	}

	page, err := store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeConverge}})
	if err != nil {
		t.Fatalf("ListOperations: %v", err)
	}
	if page.Total != 2 {
		t.Fatalf("expected 2 per-target converge operations, got %d: %+v", page.Total, page.Operations)
	}
	seenServices := map[string]bool{}
	for _, op := range page.Operations {
		seenServices[op.Service] = true
		if op.SourceService != "hub-svc" || op.Effect != shared.SyncEffectWrite || op.DryRun || op.Counts.Created != 2 {
			t.Fatalf("unexpected per-target converge op: %+v", op)
		}
		if op.Trigger != shared.SyncTriggerSchedule {
			t.Fatalf("expected schedule trigger, got %q", op.Trigger)
		}
	}
	if !seenServices["mem-a"] || !seenServices["mem-b"] {
		t.Fatalf("missing per-target service records: %+v", seenServices)
	}

	// Dry-run converge -> 2 per-target READ operations with dry_run=true and created=0.
	dryEnq := NewSyncEnqueue("contacts", SyncJobTypeConverge, "", "fanout-dry", map[string]any{"dry_run": true})
	dryEnq.Trigger = shared.SyncTriggerManual
	if _, err := store.Enqueue(dryEnq); err != nil {
		t.Fatalf("enqueue dry converge: %v", err)
	}
	for i := 0; i < 6 && worker.RunOnce(context.Background(), "w1"); i++ {
	}

	dryPage, err := store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeConverge}, Effect: shared.SyncEffectRead})
	if err != nil || dryPage.Total != 2 {
		t.Fatalf("expected 2 read dry-run converge ops, got total=%d err=%v ops=%+v", dryPage.Total, err, dryPage.Operations)
	}
	for _, op := range dryPage.Operations {
		if !op.DryRun || op.Effect != shared.SyncEffectRead || op.Counts.Created != 0 {
			t.Fatalf("dry-run converge misclassified: %+v", op)
		}
	}
}

func TestResolveConflict_RecordsConflictAcceptAndRejectOperations(t *testing.T) {
	hub := newPlaylistStubConn("google")
	hubP1 := hub.seed("Road trip", "A")
	member := newPlaylistStubConn("icloud")
	run, store, w := convergeTestRunners(t, "playlists", "google", []string{"google", "icloud"},
		map[string]connectors.ServiceConnector{"google": hub, "icloud": member})

	// Seed an open title conflict.
	runConverge(t, store, w, "playlists")
	memberID := member.ids()[0]
	member.renameTo(memberID, "Mine")
	hub.renameTo(hubP1, "Summer")
	runConverge(t, store, w, "playlists")

	open := run.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen})
	if len(open) != 1 {
		t.Fatalf("open conflicts = %d, want 1", len(open))
	}

	// Accept conflict -> writes to canonical hub ("google"), trigger=conflict_resolve, effect=write, job_type=conflict_accept.
	if _, err := run.ResolveConflict(context.Background(), open[0].ID, true); err != nil {
		t.Fatalf("ResolveConflict accept: %v", err)
	}
	accOps, err := store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeConflictAccept}})
	if err != nil || accOps.Total != 1 {
		t.Fatalf("conflict_accept ops = %+v err=%v", accOps, err)
	}
	acc := accOps.Operations[0]
	if acc.Trigger != shared.SyncTriggerConflictResolve || acc.Effect != shared.SyncEffectWrite || acc.Service != "google" || acc.SourceService != "icloud" || acc.Kind != "playlists" || acc.Counts.Updated != 1 {
		t.Fatalf("unexpected conflict_accept op: %+v", acc)
	}

	// Create another conflict and reject it -> writes to member ("icloud"), job_type=conflict_reject.
	hub.renameTo(hubP1, "Autumn")
	member.renameTo(memberID, "Winter")
	runConverge(t, store, w, "playlists")
	open2 := run.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen})
	if len(open2) != 1 {
		t.Fatalf("open conflicts 2 = %d, want 1", len(open2))
	}
	if _, err := run.ResolveConflict(context.Background(), open2[0].ID, false); err != nil {
		t.Fatalf("ResolveConflict reject: %v", err)
	}
	rejOps, err := store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeConflictReject}})
	if err != nil || rejOps.Total != 1 {
		t.Fatalf("conflict_reject ops = %+v err=%v", rejOps, err)
	}
	rej := rejOps.Operations[0]
	if rej.Trigger != shared.SyncTriggerConflictResolve || rej.Effect != shared.SyncEffectWrite || rej.Service != "icloud" || rej.SourceService != "google" || rej.Kind != "playlists" {
		t.Fatalf("unexpected conflict_reject op: %+v", rej)
	}
}

func TestHygieneRunners_RecordReadCheckDryRunAndLiveApply(t *testing.T) {
	// Verify hygiene_check -> read, hygiene_apply dry_run -> read, live hygiene_apply -> delete/write_delete.
	store := openTestOpJobStore(t)
	hygStore, err := hygiene.OpenStore(store.DB(), store.Path())
	if err != nil {
		t.Fatalf("OpenStore hygiene: %v", err)
	}
	conn := &opTestHygieneConn{
		serviceID: "svc-h",
		spec: shared.HygieneCheckSpec{
			ID:       "dup-check",
			Service:  "svc-h",
			Kind:     "records",
			Label:    "Duplicate check",
			CanApply: true,
			Effect:   shared.SyncEffectWriteDelete,
		},
		opps: []shared.CleanupOpportunity{
			{
				Service:     "svc-h",
				Kind:        "records",
				CheckID:     "dup-check",
				Fingerprint: "fp1",
				Summary:     "2 duplicate items",
				ActionLabel: "Merge duplicates",
				Items: []shared.HygieneItemRef{
					{ID: "c1", Label: "Canon"},
					{ID: "d1", Label: "Dup 1"},
				},
			},
		},
	}
	conn.opps[0].Revision = shared.HygieneOpportunityRevision(conn.opps[0])

	run := &Runners{
		Jobs:       store,
		Hygiene:    hygStore,
		Connectors: map[string]connectors.ServiceConnector{"svc-h": conn},
	}
	reg := NewRunnerRegistry()
	run.Register(reg)
	worker := NewSyncWorker(store, reg, SyncWorkerOptions{Workers: 1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	_, _ = hygStore.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: "svc-h", CheckID: "dup-check", Enabled: true, EverySeconds: 0,
	})

	// 1. Run hygiene_check -> effect=read, check_id=dup-check, opportunities_found=1.
	_, _ = EnqueueHygieneCheck(store, "records", "svc-h", "dup-check")
	worker.RunOnce(context.Background(), "w1")

	stored := hygStore.ListOpportunities(hygiene.OpportunityFilter{Service: "svc-h", CheckID: "dup-check"})
	if len(stored) != 1 {
		t.Fatalf("expected 1 opportunity, got %d", len(stored))
	}
	opp := stored[0]

	// 2. Dry-run hygiene_apply -> MUST be effect=read, dry_run=true!
	_, err = EnqueueHygieneApply(store, "records", opp, opp.Revision, true)
	if err != nil {
		t.Fatalf("EnqueueHygieneApply dry: %v", err)
	}
	worker.RunOnce(context.Background(), "w1")

	// 3. Approved live hygiene_apply -> effect=write_delete, trigger=approval!
	_, _, err = ApproveAndEnqueueHygieneApply(hygStore, store, "records", opp, opp.Revision)
	if err != nil {
		t.Fatalf("ApproveAndEnqueueHygieneApply: %v", err)
	}
	worker.RunOnce(context.Background(), "w1")

	page, err := store.ListOperations(SyncOperationFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListOperations: %v", err)
	}
	if page.Total != 3 {
		t.Fatalf("expected 3 hygiene operations, got %d: %+v", page.Total, page.Operations)
	}

	var sawCheck, sawDry, sawLive bool
	for _, op := range page.Operations {
		switch op.JobType {
		case SyncJobTypeHygieneCheck:
			sawCheck = true
			if op.Effect != shared.SyncEffectRead || op.CheckID != "dup-check" || op.Counts.Extra["opportunities_found"] != 1 {
				t.Fatalf("bad hygiene_check op: %+v", op)
			}
		case SyncJobTypeHygieneApply:
			if op.DryRun {
				sawDry = true
				if op.Effect != shared.SyncEffectRead {
					t.Fatalf("dry-run hygiene_apply effect = %q, want read", op.Effect)
				}
			} else {
				sawLive = true
				if op.Effect != shared.SyncEffectWriteDelete || op.Trigger != shared.SyncTriggerApproval || op.Counts.Updated != 1 || op.Counts.Deleted != 1 || op.Counts.Merged != 1 {
					t.Fatalf("live hygiene_apply op unexpected: %+v", op)
				}
			}
		}
	}
	if !sawCheck || !sawDry || !sawLive {
		t.Fatalf("missing expected ops: check=%v dry=%v live=%v", sawCheck, sawDry, sawLive)
	}
}

func TestSyncWorker_InFlightCancelScheduleTriggerAndMailSyncOp(t *testing.T) {
	store := openTestOpJobStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := NewRunnerRegistry()

	started := make(chan struct{})
	reg.Register(stubSyncRunner{
		jobTypes: []string{"slow_op"}, kind: "records", effect: shared.SyncEffectWrite,
		fn: func(ctx context.Context, job SyncJob) (SyncStep, error) {
			close(started)
			<-ctx.Done()
			return SyncStep{}, ctx.Err()
		},
	})
	reg.Register(stubSyncRunner{
		jobTypes: []string{SyncJobTypeFreshness}, kind: "records", effect: shared.SyncEffectRead,
		fn: func(ctx context.Context, job SyncJob) (SyncStep, error) {
			return SyncStep{
				Done: true, Effect: shared.SyncEffectRead,
				Counts: &shared.SyncOperationCounts{Examined: 3, Skipped: 1},
			}, nil
		},
	})

	if jts := reg.JobTypes(); len(jts) != 2 || jts[0] != SyncJobTypeFreshness || jts[1] != "slow_op" {
		t.Fatalf("RunnerRegistry.JobTypes() = %v", jts)
	}

	schedStore, err := OpenScheduleStore(store.DB(), store.Path())
	if err != nil {
		t.Fatalf("OpenScheduleStore: %v", err)
	}
	worker := NewSyncWorker(store, reg, SyncWorkerOptions{Workers: 1, Schedules: schedStore, Logger: logger})

	// 1. In-flight cancel records canceled op once.
	j, _ := store.Enqueue(SyncEnqueue{Kind: "records", JobType: "slow_op", Service: "svc-slow"})
	done := make(chan struct{})
	go func() {
		worker.RunOnce(context.Background(), "w1")
		close(done)
	}()
	<-started
	_, recordedByCancel, err := store.CancelJobWithOpInfo(j.ID)
	if err != nil {
		t.Fatalf("CancelJobWithOpInfo: %v", err)
	}
	if !recordedByCancel {
		// Cancel ran while running -> worker records it when CancelJob interrupts ctx.
		if !worker.CancelJob(j.ID) {
			t.Fatal("expected active job cancel")
		}
	}
	<-done
	canceledOps, _ := store.ListOperations(SyncOperationFilter{Outcome: shared.SyncOutcomeCanceled})
	if canceledOps.Total != 1 || canceledOps.Operations[0].JobType != "slow_op" || canceledOps.Operations[0].Service != "svc-slow" {
		t.Fatalf("expected 1 canceled op for slow_op, got %+v", canceledOps)
	}

	// 2. Due schedule enqueues with trigger=schedule and records trigger=schedule.
	_, _ = schedStore.Upsert(SyncSchedule{
		Name: "Freshness", Kind: "records", JobType: SyncJobTypeFreshness, EverySeconds: 3600, Enabled: true,
	})
	worker.enqueueDueSchedules(time.Now().UTC())
	worker.RunOnce(context.Background(), "w1")
	freshOps, _ := store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeFreshness}})
	if freshOps.Total != 1 || freshOps.Operations[0].Trigger != shared.SyncTriggerSchedule || freshOps.Operations[0].Effect != shared.SyncEffectRead {
		t.Fatalf("expected schedule-triggered read freshness op, got %+v", freshOps)
	}

	// 3. Synchronous admin mail ingest op records trigger=sync_now, effect=read.
	run := &Runners{Jobs: store}
	now := time.Now().UTC()
	run.RecordMailIngestOperation("mail-src", SyncJobTypeIngest, shared.MailIngestResult{Service: "mail-src", Listed: 12, Stored: 10, Skipped: 2}, nil, now, now.Add(80*time.Millisecond))
	mailOps, _ := store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeIngest}})
	if mailOps.Total != 1 || mailOps.Operations[0].Trigger != shared.SyncTriggerSyncNow || mailOps.Operations[0].Effect != shared.SyncEffectRead || mailOps.Operations[0].Counts.Extra["stored"] != 10 {
		t.Fatalf("unexpected mail sync op: %+v", mailOps)
	}
}

type opTestHygieneConn struct {
	serviceID string
	spec      shared.HygieneCheckSpec
	opps      []shared.CleanupOpportunity
}

func (c *opTestHygieneConn) Capabilities() shared.ServiceCapabilities {
	return shared.ServiceCapabilities{}
}
func (c *opTestHygieneConn) SystemInstructions(string) string                      { return "" }
func (c *opTestHygieneConn) HandleProxy(http.ResponseWriter, *http.Request, string) {}
func (c *opTestHygieneConn) HygieneChecks() []shared.HygieneCheckSpec             { return []shared.HygieneCheckSpec{c.spec} }
func (c *opTestHygieneConn) DetectHygiene(context.Context, string, map[string]any) ([]shared.CleanupOpportunity, error) {
	return c.opps, nil
}
func (c *opTestHygieneConn) ApplyHygiene(context.Context, shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	return shared.HygieneApplyResult{
		Applied:     true,
		Done:        true,
		Effect:      shared.SyncEffectWriteDelete,
		Updated:     1,
		Deleted:     1,
		Merged:      1,
		ModifiedIDs: []string{"c1", "d1"},
		Message:     "Updated canonical and merged 1 duplicate",
	}, nil
}
func (c *opTestHygieneConn) DryRunHygiene(context.Context, shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	return shared.HygieneApplyResult{
		Applied: false,
		Done:    true,
		Message: "Would update canonical and delete 1 duplicate",
	}, nil
}

func TestRecordLocalImportOperation(t *testing.T) {
	store, err := OpenJobStore(nil, filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if eff := defaultJobTypeEffect(SyncJobTypeLocalImport); eff != shared.SyncEffectRead {
		t.Fatalf("defaultJobTypeEffect(local_import) = %q, want read", eff)
	}

	run := &Runners{Jobs: store}
	t0 := time.Now().UTC().Add(-time.Second)
	t1 := t0.Add(120 * time.Millisecond)

	run.RecordLocalImportOperation(shared.LocalImportOperationResult{
		Service:  "local-a",
		Kind:     "transactions",
		Examined: 10,
		Stored:   8,
		Skipped:  2,
		Summary:  "8 stored, 2 skipped, 0 errors",
	}, nil, t0, t1)

	store.RecordLocalImportOperation(shared.LocalImportOperationResult{
		Service:  "local-a",
		Kind:     "contacts",
		Examined: 5,
		Stored:   3,
		Skipped:  1,
		Failed:   1,
		Partial:  true,
	}, nil, t0, t1)

	store.RecordLocalImportOperation(shared.LocalImportOperationResult{
		Service:  "local-b",
		Kind:     "places",
		Examined: 0,
	}, errors.New("file unreadable"), t0, t1)

	store.RecordLocalImportOperation(shared.LocalImportOperationResult{
		Service: "local-b",
		Kind:    "places",
		Failed:  2,
		Error:   "bad export format",
	}, nil, t0, t1)

	ops, err := store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeLocalImport}})
	if err != nil {
		t.Fatalf("ListOperations: %v", err)
	}
	if ops.Total != 4 {
		t.Fatalf("local_import ops total = %d, want 4 (%+v)", ops.Total, ops.Operations)
	}
	bySvcKind := map[string]SyncOperation{}
	for _, op := range ops.Operations {
		bySvcKind[op.Service+"/"+op.Kind] = op
		if op.Effect != shared.SyncEffectRead || op.Trigger != shared.SyncTriggerManual {
			t.Errorf("unexpected op effect/trigger: %+v", op)
		}
	}
	if op := bySvcKind["local-a/transactions"]; op.Outcome != shared.SyncOutcomeSucceeded || op.Counts.Extra["stored"] != 8 || op.Summary != "8 stored, 2 skipped, 0 errors" {
		t.Errorf("succeeded op = %+v", op)
	}
	if op := bySvcKind["local-a/contacts"]; op.Outcome != shared.SyncOutcomePartial || op.Counts.Extra["stored"] != 3 || op.Summary == "" {
		t.Errorf("partial op = %+v", op)
	}
	if op := bySvcKind["local-b/places"]; op.Outcome != shared.SyncOutcomeFailed || op.Error == "" {
		t.Errorf("failed op = %+v", op)
	}

	// Disabled store fails open without panicking.
	var disabled *JobStore
	disabled.RecordLocalImportOperation(shared.LocalImportOperationResult{Service: "x"}, nil, t0, t1)
}
