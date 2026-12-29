package syncjobs

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/shared"
	_ "modernc.org/sqlite"
)

type funcSyncRunner struct {
	jobType string
	kind    string
	fn      func(ctx context.Context, job SyncJob) (SyncStep, error)
}

func (r funcSyncRunner) JobTypes() []string { return []string{r.jobType} }
func (r funcSyncRunner) Kind() string       { return r.kind }
func (r funcSyncRunner) DefaultEffect(SyncJob) string {
	return shared.SyncEffectWrite
}
func (r funcSyncRunner) Run(ctx context.Context, job SyncJob) (SyncStep, error) {
	return r.fn(ctx, job)
}

func TestSyncWorker_ShutdownReleaseLostLeaseOnDonePanicAndLeaseRenewal(t *testing.T) {
	ctx := context.Background()

	t.Run("Stop mid-step releases job back to queued without burning retry", func(t *testing.T) {
		store := testJobStore(t)
		started := make(chan struct{})
		reg := NewRunnerRegistry()
		reg.Register(funcSyncRunner{
			jobType: "converge",
			kind:    "records",
			fn: func(rctx context.Context, job SyncJob) (SyncStep, error) {
				close(started)
				<-rctx.Done()
				return SyncStep{}, rctx.Err()
			},
		})
		w := NewSyncWorker(store, reg, SyncWorkerOptions{Workers: 1, Poll: 10 * time.Millisecond})
		if _, err := store.Enqueue(NewSyncEnqueue("records", "converge", "svc1", "k-shutdown", nil)); err != nil {
			t.Fatal(err)
		}
		w.Start()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("runner did not start")
		}
		w.Stop() // cancels worker ctx -> runJob calls ReleaseOnShutdown!

		jobs := store.List(SyncFilter{Kind: "records"})
		if len(jobs) != 1 || jobs[0].State != SyncJobQueued || jobs[0].Attempts != 0 {
			t.Fatalf("after Stop mid-step jobs = %+v, want State=Queued Attempts=0", jobs)
		}
	})

	t.Run("ErrSyncJobLost mid-flight on Complete and Fail discards cleanly", func(t *testing.T) {
		store := testJobStore(t)
		reg := NewRunnerRegistry()
		var jobID string
		// Runner cancels the job in the store just before returning nil (Complete -> ErrSyncJobLost).
		reg.Register(funcSyncRunner{
			jobType: "converge",
			kind:    "records",
			fn: func(rctx context.Context, job SyncJob) (SyncStep, error) {
				jobID = job.ID
				_, _ = store.Cancel(job.ID)
				return SyncStep{Done: true}, nil
			},
		})
		var doneCalls atomic.Int32
		w := NewSyncWorker(store, reg, SyncWorkerOptions{
			Workers: 1,
			OnDone:  func(SyncJob, bool) { doneCalls.Add(1) },
		})
		if _, err := store.Enqueue(NewSyncEnqueue("records", "converge", "svc1", "k-lost-ok", nil)); err != nil {
			t.Fatal(err)
		}
		if !w.RunOnce(ctx, "w1") {
			t.Fatal("expected RunOnce to claim job")
		}
		if doneCalls.Load() != 0 {
			t.Fatalf("OnDone called %d times for lost job, want 0", doneCalls.Load())
		}
		if cur, err := store.GetByID(jobID); err != nil || cur.State != SyncJobCanceled {
			t.Fatalf("job state = (%+v, %v), want canceled", cur, err)
		}

		// Runner cancels job then returns error (Fail -> ErrSyncJobLost).
		reg2 := NewRunnerRegistry()
		reg2.Register(funcSyncRunner{
			jobType: "converge",
			kind:    "events",
			fn: func(rctx context.Context, job SyncJob) (SyncStep, error) {
				_, _ = store.Cancel(job.ID)
				return SyncStep{}, errors.New("aborted after cancel")
			},
		})
		w2 := NewSyncWorker(store, reg2, SyncWorkerOptions{Workers: 1})
		if _, err := store.Enqueue(NewSyncEnqueue("events", "converge", "svc1", "k-lost-err", nil)); err != nil {
			t.Fatal(err)
		}
		if !w2.RunOnce(ctx, "w2") {
			t.Fatal("expected RunOnce to claim events job")
		}
	})

	t.Run("missing runner fails terminally and panicking OnDone is isolated", func(t *testing.T) {
		store := testJobStore(t)
		reg := NewRunnerRegistry()
		_, err := store.Enqueue(NewSyncEnqueue("records", "unknown_type", "svc1", "k-norunner", nil))
		if err != nil {
			t.Fatal(err)
		}
		var sawFailed bool
		w := NewSyncWorker(store, reg, SyncWorkerOptions{
			Workers: 1,
			OnDone: func(j SyncJob, ok bool) {
				sawFailed = !ok && j.State == SyncJobFailed
				panic("boom in OnDone") // must be recovered by callOnDone!
			},
		})
		if !w.RunOnce(ctx, "w1") {
			t.Fatal("expected RunOnce to claim job")
		}
		if !sawFailed {
			t.Fatal("expected OnDone to observe terminal failed state for missing runner")
		}

		// Also trigger OnDone panic on successful job completion.
		reg.Register(funcSyncRunner{
			jobType: "converge",
			kind:    "records",
			fn: func(context.Context, SyncJob) (SyncStep, error) {
				return SyncStep{Done: true}, nil
			},
		})
		_, _ = store.Enqueue(NewSyncEnqueue("records", "converge", "svc1", "k-ok-panic", nil))
		if !w.RunOnce(ctx, "w1") {
			t.Fatal("expected RunOnce to claim ok job")
		}
	})

	t.Run("keepLeaseAlive renews active lease and cancels stepCtx on lost lease", func(t *testing.T) {
		store := testJobStore(t)
		reg := NewRunnerRegistry()
		var gotCanceled atomic.Bool
		reg.Register(funcSyncRunner{
			jobType: "converge",
			kind:    "records",
			fn: func(stepCtx context.Context, job SyncJob) (SyncStep, error) {
				// Reclaim the job under a different owner while this step is running!
				_, _ = store.DB().Exec(`UPDATE sync_jobs SET lease_owner='other-worker' WHERE id=?`, job.ID)
				select {
				case <-stepCtx.Done():
					gotCanceled.Store(true)
					return SyncStep{}, stepCtx.Err()
				case <-time.After(2 * time.Second):
					return SyncStep{Done: true}, nil
				}
			},
		})
		w := NewSyncWorker(store, reg, SyncWorkerOptions{Workers: 1})
		w.leaseRenewInterval = 15 * time.Millisecond
		_, _ = store.Enqueue(NewSyncEnqueue("records", "converge", "svc1", "k-lease-lost", nil))
		if !w.RunOnce(ctx, "worker-a") {
			t.Fatal("expected RunOnce to claim job")
		}
		if !gotCanceled.Load() {
			t.Fatal("keepLeaseAlive must cancel stepCtx when lease is lost mid-step")
		}
	})
}

func TestJobStore_LegacyTriggerMigrationAndReleaseOnShutdownEdgeGuards(t *testing.T) {
	// 1. Legacy SQLite DB created WITHOUT the `trigger` column gets migrated by OpenJobStore.
	dbPath := filepath.Join(t.TempDir(), "legacy-jobs.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Create a legacy sync_jobs table without `trigger` (matching syncJobsSchema minus trigger).
	legacyDDL := `
CREATE TABLE sync_jobs (
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  job_type TEXT NOT NULL,
  service TEXT NOT NULL DEFAULT '',
  idempotency_key TEXT NOT NULL,
  payload TEXT NOT NULL DEFAULT '{}',
  state TEXT NOT NULL DEFAULT 'queued',
  attempts INTEGER NOT NULL DEFAULT 0,
  max_attempts INTEGER NOT NULL DEFAULT 5,
  priority INTEGER NOT NULL DEFAULT 0,
  next_run_at TEXT NOT NULL,
  lease_owner TEXT NOT NULL DEFAULT '',
  lease_until TEXT NOT NULL DEFAULT '',
  progress TEXT NOT NULL DEFAULT '{}',
  last_error TEXT NOT NULL DEFAULT '',
  last_error_class TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  started_at TEXT NOT NULL DEFAULT '',
  finished_at TEXT NOT NULL DEFAULT '',
  UNIQUE(idempotency_key)
);
`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	store, err := OpenJobStore(nil, dbPath)
	if err != nil {
		t.Fatalf("OpenJobStore on legacy DB: %v", err)
	}
	defer store.Close()
	job, err := store.Enqueue(SyncEnqueue{Kind: "contacts", JobType: "converge", Trigger: shared.SyncTriggerManual})
	if err != nil || job.Trigger != shared.SyncTriggerManual {
		t.Fatalf("Enqueue after trigger migration = (%+v, %v)", job, err)
	}

	// 2. ReleaseOnShutdown edge guards: nil/disabled are fail-open (nil err); unclaimed returns ErrSyncJobLost.
	var nilStore *JobStore
	if _, err := nilStore.ReleaseOnShutdown(job); err != nil {
		t.Fatalf("nil ReleaseOnShutdown = %v, want nil", err)
	}
	if _, err := (&JobStore{}).ReleaseOnShutdown(job); err != nil {
		t.Fatalf("disabled ReleaseOnShutdown = %v, want nil", err)
	}
	if _, err := store.ReleaseOnShutdown(job); !errors.Is(err, ErrSyncJobLost) {
		t.Fatalf("unclaimed ReleaseOnShutdown = %v, want ErrSyncJobLost", err)
	}
}

func TestApproveAndEnqueueHygieneApplyWithPayload_SeparateDBRollbackAndGuards(t *testing.T) {
	// 1. Validation guards.
	if _, _, err := ApproveAndEnqueueHygieneApplyWithPayload(nil, nil, "contacts", shared.CleanupOpportunity{}, "", nil); !errors.Is(err, hygiene.ErrStoreDisabled) {
		t.Fatalf("nil stores err = %v, want ErrStoreDisabled", err)
	}
	jobs := testJobStore(t)
	hygStore, err := hygiene.OpenStore(nil, filepath.Join(t.TempDir(), "hyg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer hygStore.Close()

	if _, _, err := ApproveAndEnqueueHygieneApplyWithPayload(hygStore, nil, "contacts", shared.CleanupOpportunity{}, "", nil); !errors.Is(err, ErrSyncQueueDisabled) {
		t.Fatalf("nil jobs err = %v, want ErrSyncQueueDisabled", err)
	}
	if _, _, err := ApproveAndEnqueueHygieneApplyWithPayload(hygStore, jobs, "contacts", shared.CleanupOpportunity{}, "rev", nil); !errors.Is(err, hygiene.ErrOpportunityNotFound) {
		t.Fatalf("empty opp ID err = %v, want ErrOpportunityNotFound", err)
	}
	if _, _, err := ApproveAndEnqueueHygieneApplyWithPayload(hygStore, jobs, "contacts", shared.CleanupOpportunity{ID: "x"}, "  ", nil); !errors.Is(err, hygiene.ErrRevisionRequired) {
		t.Fatalf("empty revision err = %v, want ErrRevisionRequired", err)
	}

	// 2. Separate-DB happy path with updatedPayload.
	opp1, err := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "google-contacts", Kind: "contacts", CheckID: "duplicate-contacts",
		Fingerprint: "fp-sep-1", Summary: "Merge Ada",
		ActionPayload: map[string]any{"canonical_id": "c1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, job, err := ApproveAndEnqueueHygieneApplyWithPayload(hygStore, jobs, "contacts", opp1, opp1.Revision, map[string]any{
		"canonical_id": "c1", shared.HygieneCanonicalDisplayNameKey: "Ada Lovelace",
	})
	if err != nil || job.ID == "" || claimed.Status != shared.HygieneStatusApplying {
		t.Fatalf("separate-DB approve = (%+v, %+v, %v)", claimed, job, err)
	}

	// 3. Separate-DB rollback when jobs.Enqueue fails -> opp2 returns cleanly to pending (not stranded in applying)!
	opp2, err := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "google-contacts", Kind: "contacts", CheckID: "duplicate-contacts",
		Fingerprint: "fp-sep-2", Summary: "Merge Bob",
		ActionPayload: map[string]any{"canonical_id": "c2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Close a dedicated JobStore so Enqueue fails on the separate DB, triggering RestoreOpportunityPending!
	closedJobs, err := OpenJobStore(nil, filepath.Join(t.TempDir(), "closed-jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = closedJobs.Close()
	_, _, err = ApproveAndEnqueueHygieneApplyWithPayload(hygStore, closedJobs, "contacts", opp2, opp2.Revision, nil)
	if err == nil {
		t.Fatal("expected Enqueue error on closed JobStore")
	}
	afterRollback, ok := hygStore.GetOpportunity(opp2.ID)
	if !ok || afterRollback.Status != shared.HygieneStatusPending {
		t.Fatalf("after separate-DB enqueue failure opp = (%+v, %v), want pending (rolled back)", afterRollback, ok)
	}
}

func TestOperationStore_StandaloneLifecycleAndSummaryFormatting(t *testing.T) {
	// 1. Disabled store methods fail open cleanly.
	dis, err := OpenOperationStore(nil, "")
	if err != nil || dis.Enabled() || dis.Path() != "" {
		t.Fatalf("disabled op store = (%v, %q, %v)", dis.Enabled(), dis.Path(), err)
	}
	if page, err := dis.ListOperations(SyncOperationFilter{}); err != nil || len(page.Operations) != 0 {
		t.Fatalf("disabled ListOperations = (%+v, %v)", page, err)
	}
	if sum, err := dis.SummarizeOperations(SyncOperationSummaryFilter{}); err != nil || sum.Window == "" {
		t.Fatalf("disabled SummarizeOperations = (%+v, %v)", sum, err)
	}
	if fac := dis.ObservedFacets(); len(fac.Services) != 0 {
		t.Fatalf("disabled ObservedFacets = %+v", fac)
	}
	if n, err := dis.PruneOperations(0); err != nil || n != 0 {
		t.Fatalf("disabled PruneOperations = (%d, %v)", n, err)
	}

	// 2. Standalone SQLite OperationStore open, record, list, summarize, facets, prune, close.
	opsPath := filepath.Join(t.TempDir(), "nested", "ops.db")
	st, err := OpenOperationStore(nil, opsPath)
	if err != nil {
		t.Fatalf("standalone OpenOperationStore: %v", err)
	}
	defer st.Close()
	if !st.Enabled() || st.Path() != opsPath || st.Retention() != DefaultSyncOpRetention {
		t.Fatalf("standalone props = (%v, %q, %v)", st.Enabled(), st.Path(), st.Retention())
	}
	st.SetRetention(-1) // ignored
	st.SetRetention(7 * 24 * time.Hour)
	if st.Retention() != 7*24*time.Hour {
		t.Fatalf("Retention = %v, want 168h", st.Retention())
	}
	if _, err := st.RecordOperation(SyncOperation{
		Kind: "contacts", JobType: "converge", Service: "google-contacts",
		Trigger: shared.SyncTriggerManual, Effect: shared.SyncEffectWrite,
		Outcome: shared.SyncOutcomeSucceeded, Summary: "Converged: 1 created",
	}); err != nil {
		t.Fatalf("RecordOperation: %v", err)
	}
	if page, err := st.ListOperations(SyncOperationFilter{Limit: 10}); err != nil || len(page.Operations) != 1 {
		t.Fatalf("ListOperations = (%+v, %v)", page, err)
	}
	if _, err := st.SummarizeOperations(SyncOperationSummaryFilter{Window: "24h"}); err != nil {
		t.Fatalf("SummarizeOperations: %v", err)
	}
	if fac := st.ObservedFacets(); len(fac.Services) != 1 {
		t.Fatalf("ObservedFacets = %+v, want 1 service", fac)
	}
	if _, err := st.PruneOperations(0); err != nil {
		t.Fatalf("PruneOperations: %v", err)
	}

	// 3. Direct unit tests of formatOperationSummary & formatCountsPhrase covering every branch.
	cases := []struct {
		name    string
		jobType string
		effect  string
		dryRun  bool
		outcome string
		counts  shared.SyncOperationCounts
		prog    map[string]any
		want    string
	}{
		{"failed empty", SyncJobTypeImport, shared.SyncEffectWrite, false, shared.SyncOutcomeFailed, shared.SyncOperationCounts{}, nil, ""},
		{"canceled empty", SyncJobTypeConverge, shared.SyncEffectWrite, false, shared.SyncOutcomeCanceled, shared.SyncOperationCounts{}, nil, ""},
		{"import stored+listed", SyncJobTypeImport, shared.SyncEffectWrite, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"stored": 5, "listed": 5}, "Imported 5 (5 listed)"},
		{"import listed+skipped", SyncJobTypeImport, shared.SyncEffectWrite, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Skipped: 2}, map[string]any{"stored": 5, "listed": 7}, "Imported 5 (7 listed, 2 skipped)"},
		{"import listed only", SyncJobTypeImport, shared.SyncEffectWrite, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Skipped: 1}, map[string]any{"listed": 3}, "Listed 3 (1 skipped)"},
		{"import bare completed", SyncJobTypeImport, shared.SyncEffectWrite, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, nil, "Imported completed"},
		{"freshness counts+skipped", SyncJobTypeFreshness, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Skipped: 1}, map[string]any{"checked": 4, "in_sync": 2, "stale": 1, "missing": 1}, "Checked 4 (2 in sync, 1 stale, 1 missing), 1 skipped"},
		{"freshness bare", SyncJobTypeFreshness, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, nil, "Freshness check completed"},
		{"canary counts", SyncJobTypeCanary, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"listed": 3, "total": 3}, "Checked upstream response (3/3 items)"},
		{"canary bare", SyncJobTypeCanary, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, nil, "Canary check passed"},
		{"hygiene check skipped", SyncJobTypeHygieneCheck, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"skipped": true}, "Hygiene check disabled — skipped"},
		{"hygiene check counts", SyncJobTypeHygieneCheck, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"opportunities_found": 2, "opportunities_new": 1, "opportunities_cleared": 1}, "Found 2 open (1 new, 1 cleared)"},
		{"hygiene apply already_applied", SyncJobTypeHygieneApply, shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"already_applied": true}, "Already applied upstream (no changes made)"},
		{"hygiene apply dry message", SyncJobTypeHygieneApply, shared.SyncEffectRead, true, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"message": "ok"}, "Dry run: ok"},
		{"hygiene apply dry would_modify", SyncJobTypeHygieneApply, shared.SyncEffectRead, true, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"would_modify": 3}, "Dry run: validated plan (3 would change)"},
		{"hygiene apply dry action_label", SyncJobTypeHygieneApply, shared.SyncEffectRead, true, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"action_label": "Merge"}, "Dry run: Merge"},
		{"hygiene apply dry default", SyncJobTypeHygieneApply, shared.SyncEffectRead, true, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, nil, "Dry run: validated cleanup plan"},
		{"hygiene apply live counts", SyncJobTypeHygieneApply, shared.SyncEffectWriteDelete, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Deleted: 2, Merged: 2}, nil, "Applied cleanup: 2 deleted, 2 merged"},
		{"mirror dry", SyncJobTypeMirror, shared.SyncEffectRead, true, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Examined: 4, Skipped: 1}, nil, "Dry run: 4 planned, 1 skipped"},
		{"repair live", SyncJobTypeRepair, shared.SyncEffectWrite, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Updated: 2}, nil, "Repaired: 2 updated"},
		{"converge note", SyncJobTypeConverge, shared.SyncEffectWrite, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"note": "no members"}, "no members"},
		{"converge dry conflict", SyncJobTypeConverge, shared.SyncEffectRead, true, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, map[string]any{"would_create": 1, "matched": 2, "would_conflict": 1}, "Dry run: 1 to create, 2 matched, 1 would conflict"},
		{"default mutating", "custom_job", shared.SyncEffectWrite, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Renamed: 1, Failed: 1}, nil, "Updated upstream: 1 renamed, 1 failed"},
		{"default read with counts", "custom_job", shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{Examined: 5}, nil, "Completed (5 examined)"},
		{"default empty", "custom_job", shared.SyncEffectRead, false, shared.SyncOutcomeSucceeded, shared.SyncOperationCounts{}, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatOperationSummary(tc.jobType, tc.effect, tc.dryRun, tc.outcome, tc.counts, tc.prog)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	// 4. sanitizeOpCounts clamping and scrubOperationText CRLF/truncation.
	sc := sanitizeOpCounts(shared.SyncOperationCounts{Created: -5, Deleted: 2, Extra: map[string]int{"k": -1}})
	if sc.Created != 0 || sc.Deleted != 2 || sc.Extra["k"] != 0 {
		t.Fatalf("sanitizeOpCounts = %+v", sc)
	}
	if got := scrubOperationText("line1\r\nline2\n"+strings.Repeat("a", 30), 15); strings.Contains(got, "\n") || len([]rune(got)) > 16 {
		t.Fatalf("scrubOperationText = %q", got)
	}
}
