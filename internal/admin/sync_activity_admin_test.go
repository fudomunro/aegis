package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

func openAdminSyncOpStore(t *testing.T) *syncjobs.JobStore {
	t.Helper()
	store, err := syncjobs.OpenJobStore(nil, filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestHandleAdminSyncOperations_FiltersPaginationAndFacets(t *testing.T) {
	store := openAdminSyncOpStore(t)
	now := time.Now().UTC()

	_, _ = store.RecordOperation(syncjobs.SyncOperation{
		JobID: "1", Trigger: shared.SyncTriggerSchedule, Service: "svc-a", Kind: "records",
		JobType: syncjobs.SyncJobTypeHygieneCheck, CheckID: "dup-check",
		Effect: shared.SyncEffectRead, Outcome: shared.SyncOutcomeSucceeded,
		Counts:  shared.SyncOperationCounts{Examined: 4},
		Summary: "Found 2 open", StartedAt: now.Add(-2 * time.Hour), FinishedAt: now.Add(-2 * time.Hour),
	})
	_, _ = store.RecordOperation(syncjobs.SyncOperation{
		JobID: "2", Trigger: shared.SyncTriggerApproval, Service: "svc-b", Kind: "entries",
		JobType: syncjobs.SyncJobTypeHygieneApply, CheckID: "dup-check",
		Effect: shared.SyncEffectDelete, Outcome: shared.SyncOutcomeSucceeded,
		Counts:  shared.SyncOperationCounts{Examined: 2, Deleted: 2, Merged: 2},
		Summary: "Merged 2 duplicates", StartedAt: now.Add(-1 * time.Hour), FinishedAt: now.Add(-1 * time.Hour),
	})
	_, _ = store.RecordOperation(syncjobs.SyncOperation{
		JobID: "3", Trigger: shared.SyncTriggerApproval, Service: "svc-b", Kind: "entries",
		JobType: syncjobs.SyncJobTypeHygieneApply, CheckID: "dup-check",
		Effect: shared.SyncEffectDelete, DryRun: true, Outcome: shared.SyncOutcomeSucceeded,
		Counts:  shared.SyncOperationCounts{Examined: 2},
		Summary: "Dry run preview", StartedAt: now.Add(-30 * time.Minute), FinishedAt: now.Add(-30 * time.Minute),
	})
	_, _ = store.RecordOperation(syncjobs.SyncOperation{
		JobID: "4", Trigger: shared.SyncTriggerConflictResolve, Service: "svc-a", SourceService: "svc-b", Kind: "records",
		JobType: syncjobs.SyncJobTypeConflictAccept,
		Effect: shared.SyncEffectWrite, Outcome: shared.SyncOutcomeFailed,
		Error: "upstream timeout", ErrorClass: syncjobs.SyncErrorClassTerminal,
		StartedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-10 * time.Minute),
	})

	h := &Handlers{SyncJobs: store}

	// 1. Default list returns all 4 newest-first + facets.
	w := httptest.NewRecorder()
	h.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/operations", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var resp SyncOperationsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Enabled || resp.Total != 4 || len(resp.Operations) != 4 || resp.HasMore {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if len(resp.Facets.JobTypes) < 5 || len(resp.Facets.Services) != 2 || len(resp.Facets.Kinds) != 2 {
		t.Fatalf("unexpected facets: %+v", resp.Facets)
	}

	// 2. Filter effect=mutating -> 2 ops (delete + write, dry_run excluded).
	w = httptest.NewRecorder()
	h.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/operations?effect=mutating", nil))
	var mutResp SyncOperationsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &mutResp)
	if mutResp.Total != 2 {
		t.Fatalf("effect=mutating total = %d, want 2", mutResp.Total)
	}

	// 3. Filter repeated and comma-separated job_type + window + outcome.
	w = httptest.NewRecorder()
	h.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodGet,
		"/v1/admin/sync/operations?job_type=hygiene_check,hygiene_apply&service=svc-b&window=24h&outcome=succeeded", nil))
	var hygResp SyncOperationsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &hygResp)
	if hygResp.Total != 2 {
		t.Fatalf("filtered hygiene ops total = %d, want 2", hygResp.Total)
	}

	// 4. Pagination via limit + offset + cursor.
	w = httptest.NewRecorder()
	h.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/operations?limit=2", nil))
	var p1 SyncOperationsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &p1)
	if len(p1.Operations) != 2 || !p1.HasMore || p1.NextCursor != "offset:2" {
		t.Fatalf("page 1 unexpected: %+v", p1)
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/operations?limit=2&cursor="+p1.NextCursor, nil))
	var p2 SyncOperationsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &p2)
	if len(p2.Operations) != 2 || p2.HasMore || p2.Offset != 2 {
		t.Fatalf("page 2 unexpected: %+v", p2)
	}

	// 5. Invalid inputs and method checks.
	badQueries := []string{
		"?effect=bogus",
		"?outcome=bogus",
		"?window=99h",
		"?since=not-a-date",
		"?until=not-a-date",
		"?since=2026-12-29T00:00:00Z&until=2026-12-28T00:00:00Z",
		"?limit=-1",
		"?offset=-1",
		"?cursor=bad",
	}
	for _, q := range badQueries {
		w = httptest.NewRecorder()
		h.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/operations"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", q, w.Code)
		}
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/operations", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", w.Code)
	}

	// 6. Disabled store fails open with 200 and enabled=false.
	off := &Handlers{}
	w = httptest.NewRecorder()
	off.HandleAdminSyncOperations(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/operations", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("disabled status = %d, want 200", w.Code)
	}
	var offResp SyncOperationsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &offResp)
	if offResp.Enabled || len(offResp.Operations) != 0 {
		t.Fatalf("disabled response unexpected: %+v", offResp)
	}
}

func TestHandleAdminSyncSummary(t *testing.T) {
	store := openAdminSyncOpStore(t)
	now := time.Now().UTC()
	_, _ = store.RecordOperation(syncjobs.SyncOperation{
		Trigger: shared.SyncTriggerSchedule, Service: "svc-a", Kind: "records",
		JobType: syncjobs.SyncJobTypeIngest, Effect: shared.SyncEffectRead, Outcome: shared.SyncOutcomeSucceeded,
		Counts:  shared.SyncOperationCounts{Examined: 10},
		StartedAt: now.Add(-1 * time.Hour), FinishedAt: now.Add(-1 * time.Hour),
	})
	_, _ = store.RecordOperation(syncjobs.SyncOperation{
		Trigger: shared.SyncTriggerApproval, Service: "svc-b", Kind: "entries",
		JobType: syncjobs.SyncJobTypeHygieneApply, Effect: shared.SyncEffectWriteDelete, Outcome: shared.SyncOutcomeSucceeded,
		Counts:  shared.SyncOperationCounts{Updated: 1, Deleted: 2, Merged: 2},
		Summary: "Merged 2", StartedAt: now.Add(-15 * time.Minute), FinishedAt: now.Add(-15 * time.Minute),
	})

	h := &Handlers{SyncJobs: store, SyncWorker: syncjobs.NewSyncWorker(store, syncjobs.NewRunnerRegistry(), syncjobs.SyncWorkerOptions{Workers: 2})}

	w := httptest.NewRecorder()
	h.HandleAdminSyncSummary(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/summary", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var sum SyncSummaryResponse
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !sum.Enabled || sum.Window != "24h" || sum.Totals.Total != 2 || sum.Totals.ReadOnly != 1 || sum.Totals.Mutating != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if len(sum.RecentMutations) != 1 || len(sum.ByService) != 2 || len(sum.ByKind) != 2 || len(sum.ByJobType) != 2 {
		t.Fatalf("unexpected breakdown counts: %+v", sum)
	}
	if !sum.Queue.Enabled || sum.Queue.Workers != 2 {
		t.Fatalf("unexpected queue brief: %+v", sum.Queue)
	}

	// Filter by service + 7d window.
	w = httptest.NewRecorder()
	h.HandleAdminSyncSummary(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/summary?window=7d&service=svc-b", nil))
	var filtered SyncSummaryResponse
	_ = json.Unmarshal(w.Body.Bytes(), &filtered)
	if filtered.Window != "7d" || filtered.Service != "svc-b" || filtered.Totals.Total != 1 || filtered.Totals.Deleted != 2 {
		t.Fatalf("filtered summary unexpected: %+v", filtered)
	}

	// Invalid window and POST method.
	w = httptest.NewRecorder()
	h.HandleAdminSyncSummary(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/summary?window=bogus", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid window = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncSummary(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/summary", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST summary = %d, want 405", w.Code)
	}

	// Disabled store fails open.
	off := &Handlers{}
	w = httptest.NewRecorder()
	off.HandleAdminSyncSummary(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/summary", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("disabled summary = %d, want 200", w.Code)
	}
}

func TestSyncJobTypeLabel(t *testing.T) {
	cases := map[string]string{
		syncjobs.SyncJobTypeIngest:         "Ingest",
		syncjobs.SyncJobTypeImport:         "Import snapshot",
		syncjobs.SyncJobTypeMirror:         "Mirror",
		syncjobs.SyncJobTypeConverge:       "Converge",
		syncjobs.SyncJobTypeRepair:         "Repair",
		syncjobs.SyncJobTypeFreshness:      "Freshness check",
		syncjobs.SyncJobTypeCanary:         "Canary",
		syncjobs.SyncJobTypeHygieneCheck:   "Hygiene check",
		syncjobs.SyncJobTypeHygieneApply:   "Hygiene apply",
		syncjobs.SyncJobTypeConflictAccept: "Conflict accept",
		syncjobs.SyncJobTypeConflictReject: "Conflict reject",
		"future_delete_propagate":          "Future Delete Propagate",
		"":                                 "",
	}
	for in, want := range cases {
		if got := syncJobTypeLabel(in); got != want {
			t.Errorf("syncJobTypeLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
