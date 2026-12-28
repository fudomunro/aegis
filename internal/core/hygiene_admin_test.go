package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/admin"
	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/audit"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/core/metrics"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

type hubFakeHygieneConnector struct {
	specs    []shared.HygieneCheckSpec
	detected []shared.CleanupOpportunity
	applied  []shared.CleanupOpportunity
}

func (f *hubFakeHygieneConnector) Capabilities() shared.ServiceCapabilities        { return shared.ServiceCapabilities{} }
func (f *hubFakeHygieneConnector) SystemInstructions(string) string               { return "" }
func (f *hubFakeHygieneConnector) HandleProxy(http.ResponseWriter, *http.Request, string) {}
func (f *hubFakeHygieneConnector) HygieneChecks() []shared.HygieneCheckSpec      { return f.specs }
func (f *hubFakeHygieneConnector) DetectHygiene(context.Context, string, map[string]any) ([]shared.CleanupOpportunity, error) {
	out := make([]shared.CleanupOpportunity, len(f.detected))
	copy(out, f.detected)
	return out, nil
}
func (f *hubFakeHygieneConnector) ApplyHygiene(_ context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	f.applied = append(f.applied, opp)
	return shared.HygieneApplyResult{
		Applied:     true,
		Message:     "applied upstream",
		ModifiedIDs: []string{"r1"},
	}, nil
}

var _ connectors.HygieneProvider = (*hubFakeHygieneConnector)(nil)

func hygieneHubServer(t *testing.T, withQueue bool) (*Server, *hygiene.Store, *audit.Log, *hubFakeHygieneConnector) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "copy_ledger.db")
	ledger, err := copies.Open(dbPath)
	if err != nil {
		t.Fatalf("copies.Open: %v", err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	hygStore, err := hygiene.OpenStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatalf("hygiene.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = hygStore.Close() })
	auditLog, err := audit.Open(filepath.Join(dir, "audit_log.db"), 30)
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	srv := adminSplitServer(t)
	srv.config.EnsureService(Service{ID: "demo-svc", Name: "Demo Service", Action: "inject"})
	srv.copyLedger = ledger
	srv.hygiene = hygStore
	srv.audit = auditLog
	srv.cache = shared.NewCache()
	srv.mbCache = shared.NewCache()
	srv.prom = metrics.NewPromMetrics("test", "abc123")
	srv.metrics = metrics.NewAccessMetrics(64)

	conn := &hubFakeHygieneConnector{
		specs: []shared.HygieneCheckSpec{
			{
				ID:                  "dup-items",
				Service:             "demo-svc",
				Kind:                "records",
				Label:               "Duplicate items",
				Description:         "Detect duplicate records.",
				CanApply:            true,
				DefaultEverySeconds: 3600,
				Rules: []shared.HygieneRuleField{
					{Key: "min_score", Label: "Minimum score", Type: shared.HygieneRuleTypeInt, Default: 80},
				},
			},
			{
				ID:          "dup-ro",
				Service:     "demo-svc",
				Kind:        "records",
				Label:       "Read-only check",
				CanApply:    false,
			},
		},
		detected: []shared.CleanupOpportunity{
			{
				Fingerprint:   "fp-dup-1",
				Summary:       "Merge duplicate records",
				Reason:        "name match",
				Items:         []shared.HygieneItemRef{{ID: "r1", Label: "Alpha"}, {ID: "r2", Label: "Alpha Inc"}},
				ActionLabel:   "Merge r2 into r1",
				ActionPayload: map[string]any{"secret_marker": "RAW_PAYLOAD_SECRET"},
			},
		},
	}
	srv.connectors["demo-svc"] = conn

	if withQueue {
		jobStore, err := syncjobs.OpenJobStore(ledger.DB(), dbPath)
		if err != nil {
			t.Fatalf("OpenJobStore: %v", err)
		}
		t.Cleanup(func() { _ = jobStore.Close() })
		schedStore, err := syncjobs.OpenScheduleStore(ledger.DB(), dbPath)
		if err != nil {
			t.Fatalf("OpenScheduleStore: %v", err)
		}
		t.Cleanup(func() { _ = schedStore.Close() })
		srv.syncJobs = jobStore
		srv.syncSchedules = schedStore
		srv.syncRunners = newSyncRunnerRegistry(srv)
		srv.syncWorker = syncjobs.NewSyncWorker(srv.syncJobs, srv.syncRunners, syncjobs.SyncWorkerOptions{
			Workers:   1,
			Prom:      srv.prom,
			Schedules: srv.syncSchedules,
			OnDone: func(job syncjobs.SyncJob, succeeded bool) {
				if !succeeded {
					return
				}
				switch job.JobType {
				case syncjobs.SyncJobTypeHygieneCheck, syncjobs.SyncJobTypeHygieneApply:
					return
				}
				srv.invalidateService(job.Service)
			},
		})
	}
	return srv, hygStore, auditLog, conn
}

func drainSyncWorker(srv *Server) int {
	ran := 0
	for srv.syncWorker.RunOnce(context.Background(), "test-worker") {
		ran++
	}
	return ran
}

func TestAdminHygiene_EndToEndQueuedPipelineScheduleCacheMetricsAndAudit(t *testing.T) {
	srv, _, auditLog, conn := hygieneHubServer(t, true)

	// 1. GET /v1/admin/hygiene/checks lists declared checks; no schedules seeded by default.
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/checks", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET checks = %d body=%s", w.Code, w.Body.String())
	}
	var listResp struct {
		Checks []admin.HygieneCheckView `json:"checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil || len(listResp.Checks) != 2 {
		t.Fatalf("checks = %+v err=%v", listResp.Checks, err)
	}
	if len(srv.syncSchedules.List()) != 0 {
		t.Fatalf("hygiene schedules must default disabled: %+v", srv.syncSchedules.List())
	}

	// 2. PUT /v1/admin/hygiene/checks/demo-svc/dup-items enables check, arms schedule, writes audit row.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/demo-svc/dup-items",
		"admin-key", `{"enabled":true,"rules":{"min_score":90},"every_seconds":1800}`))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT check = %d body=%s", w.Code, w.Body.String())
	}
	sc, ok := srv.syncSchedules.GetByKey("records", syncjobs.SyncJobTypeHygieneCheck, "demo-svc", "dup-items")
	if !ok || !sc.Enabled || sc.EverySeconds != 1800 {
		t.Fatalf("schedule not armed: (%+v,%v)", sc, ok)
	}

	// 3. POST /v1/admin/hygiene/checks/demo-svc/dup-items/run queues job; draining worker detects & persists opportunity.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/demo-svc/dup-items/run", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("POST run = %d body=%s", w.Code, w.Body.String())
	}
	var runResp admin.HygieneRunResult
	if err := json.Unmarshal(w.Body.Bytes(), &runResp); err != nil {
		t.Fatal(err)
	}
	if runResp.Status != "queued" || runResp.JobID == "" {
		t.Fatalf("runResp = %+v", runResp)
	}
	if len(conn.detected) == 0 {
		t.Fatal("fixture missing detected items")
	}
	if drainSyncWorker(srv) != 1 {
		t.Fatal("expected 1 hygiene_check job to run")
	}

	// 4. GET /v1/admin/hygiene/opportunities?status=pending returns the detected opportunity.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/opportunities?status=pending", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET opportunities = %d body=%s", w.Code, w.Body.String())
	}
	var oppList struct {
		Opportunities []shared.CleanupOpportunity `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &oppList); err != nil || len(oppList.Opportunities) != 1 {
		t.Fatalf("oppList = %+v err=%v", oppList, err)
	}
	opp1 := oppList.Opportunities[0]
	if opp1.Revision == "" {
		t.Fatal("expected non-empty opportunity revision")
	}

	// Check GET /v1/admin/sync shows hygiene job rollups, schedules, and registered "hygiene" kind.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/sync", "admin-key", ""))
	var syncStatus admin.SyncStatus
	if err := json.Unmarshal(w.Body.Bytes(), &syncStatus); err != nil {
		t.Fatal(err)
	}
	if syncStatus.ByJobType[syncjobs.SyncJobTypeHygieneCheck].Succeeded != 1 || len(syncStatus.Schedules) != 1 {
		t.Fatalf("sync status = %+v", syncStatus)
	}

	// 5. Seed library/service/MBID caches, approve opp1 -> queues hygiene_apply, worker applies + invalidates affected caches + audits.
	srv.cache.Set("library:records|agg", "cached-records", time.Minute)
	srv.cache.Set("demo-svc:/items", "cached-transport", time.Minute)
	srv.cache.Set("other-svc:/items", "keep-other", time.Minute)
	srv.mbCache.Set("mbid:rec:1", "keep-mbid", time.Minute)

	approveReq, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opp1.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp1.ID+"/approve", "admin-key", string(approveReq)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve = %d body=%s", w.Code, w.Body.String())
	}
	var approveResp admin.HygieneApproveResult
	if err := json.Unmarshal(w.Body.Bytes(), &approveResp); err != nil {
		t.Fatal(err)
	}
	if approveResp.Opportunity.Status != shared.HygieneStatusApplying || approveResp.Job == nil {
		t.Fatalf("approveResp = %+v", approveResp)
	}
	if drainSyncWorker(srv) != 1 || len(conn.applied) != 1 {
		t.Fatalf("apply drain: applied=%d", len(conn.applied))
	}
	// Affected kind & service caches must be cleared; unrelated service and MBID survive.
	if _, ok := srv.cache.Get("library:records|agg"); ok {
		t.Fatal("affected library kind cache must be invalidated after hygiene_apply")
	}
	if _, ok := srv.cache.Get("demo-svc:/items"); ok {
		t.Fatal("affected service cache must be invalidated after hygiene_apply")
	}
	if v, ok := srv.cache.Get("other-svc:/items"); !ok || v != "keep-other" {
		t.Fatal("unrelated service cache must survive")
	}
	if v, ok := srv.mbCache.Get("mbid:rec:1"); !ok || v != "keep-mbid" {
		t.Fatal("MBID cache must survive hygiene_apply")
	}

	// 6. Dry-run approve on a second opportunity leaves caches intact and status pending.
	opp2, err := srv.hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-dry-2", Summary: "Dry candidate",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.cache.Set("library:records|agg", "cached-records-2", time.Minute)
	dryReq, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opp2.Revision, DryRun: true})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp2.ID+"/approve", "admin-key", string(dryReq)))
	if w.Code != http.StatusOK {
		t.Fatalf("dry-run approve = %d body=%s", w.Code, w.Body.String())
	}
	drainSyncWorker(srv)
	if v, ok := srv.cache.Get("library:records|agg"); !ok || v != "cached-records-2" {
		t.Fatalf("dry-run must not invalidate cache: got (%q,%v)", v, ok)
	}
	if cur, _ := srv.hygiene.GetOpportunity(opp2.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("dry-run must not change status to applied: %+v", cur)
	}

	// 7. Batch approve requires explicit revisions per ID; cancel queued apply restores pending; dismiss records audit.
	opp3, _ := srv.hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-batch-3", Summary: "Batch candidate 3",
	})
	oppRO, _ := srv.hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-ro",
		Fingerprint: "fp-ro-1", Summary: "RO candidate",
	})
	batchReq, _ := json.Marshal(admin.HygieneBatchApproveRequest{
		IDs:       []string{opp3.ID, oppRO.ID},
		Revisions: map[string]string{opp3.ID: opp3.Revision, oppRO.ID: oppRO.Revision},
	})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", "admin-key", string(batchReq)))
	if w.Code != http.StatusOK {
		t.Fatalf("batch approve = %d body=%s", w.Code, w.Body.String())
	}
	var batchRes admin.HygieneBatchApproveResult
	_ = json.Unmarshal(w.Body.Bytes(), &batchRes)
	if len(batchRes.Approved) != 1 || batchRes.Approved[0].ID != opp3.ID || len(batchRes.Failed) != 1 || batchRes.Failed[0].ID != oppRO.ID {
		t.Fatalf("batchRes = %+v", batchRes)
	}
	// Cancel the queued hygiene_apply job via /v1/admin/sync/{id}/cancel -> restores opp3 back to pending.
	cancelJobID := batchRes.Approved[0].Job.ID
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/sync/"+cancelJobID+"/cancel", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("cancel apply = %d body=%s", w.Code, w.Body.String())
	}
	if cur3, _ := srv.hygiene.GetOpportunity(opp3.ID); cur3.Status != shared.HygieneStatusPending {
		t.Fatalf("canceled apply job must restore opp3 to pending, got %+v", cur3)
	}

	// Dismiss oppRO -> persists dismissed + durable audit row.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+oppRO.ID+"/dismiss", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss = %d body=%s", w.Code, w.Body.String())
	}

	// 8. Verify Prometheus metrics cover hygiene_check and hygiene_apply with bounded labels only.
	// One real apply and one dry-run apply both ran hygiene_apply to succeeded (2 total).
	srv.prom.SetSyncQueueDepth(srv.syncJobs.Counts("", ""))
	promText := srv.prom.PromText()
	for _, want := range []string{
		`aegis_sync_jobs_total{job_type="hygiene_check",state="succeeded"} 1`,
		`aegis_sync_jobs_total{job_type="hygiene_apply",state="succeeded"} 2`,
		`aegis_sync_job_duration_seconds_count{job_type="hygiene_apply",service="demo-svc"} 2`,
		`aegis_sync_job_duration_seconds_count{job_type="hygiene_check",service="demo-svc"} 1`,
		`aegis_sync_queue_depth{state="canceled"} 1`,
		`aegis_sync_last_success_timestamp_seconds{kind="records",service="demo-svc"}`,
	} {
		if !strings.Contains(promText, want) {
			t.Fatalf("metrics missing %q:\n%s", want, promText)
		}
	}
	if strings.Contains(promText, opp1.ID) || strings.Contains(promText, "dup-items") {
		t.Fatalf("metrics must not label by opportunity_id or check_id:\n%s", promText)
	}

	// 9. Verify durable audit log captured both admin and sync events with zero leaked payloads/secrets.
	rows, err := auditLog.List(audit.Filter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var sawUpdate, sawRun, sawApprove, sawDismiss, sawApplyCompleted bool
	for _, r := range rows {
		if r.Surface == metrics.MetricSurfaceAdmin && r.Target == "demo-svc/dup-items" && r.Reason == "hygiene.check.update" && r.Agent == "admin-api-key" {
			sawUpdate = true
		}
		if r.Surface == metrics.MetricSurfaceAdmin && r.Target == "demo-svc/dup-items" && r.Reason == "hygiene.check.run" && r.Agent == "admin-api-key" {
			sawRun = true
		}
		if r.Surface == metrics.MetricSurfaceAdmin && r.Target == "demo-svc/dup-items" && r.Reason == "hygiene.opportunity.approve" && r.Agent == "admin-api-key" {
			sawApprove = true
		}
		if r.Surface == metrics.MetricSurfaceAdmin && r.Target == "demo-svc/dup-ro" && r.Reason == "hygiene.opportunity.dismiss" && r.Agent == "admin-api-key" {
			sawDismiss = true
		}
		if r.Surface == metrics.MetricSurfaceSync && r.Target == "demo-svc/dup-items" && r.Reason == "hygiene.apply.completed" && r.Agent == "sync-pipeline" && r.Decision == audit.DecisionAllow {
			sawApplyCompleted = true
		}
		serialized := r.Target + " " + r.Reason + " " + r.Agent
		if strings.Contains(serialized, "RAW_PAYLOAD_SECRET") || strings.Contains(serialized, "min_score") {
			t.Fatalf("audit row leaked sensitive payload or rule value: %+v", r)
		}
	}
	if !sawUpdate || !sawRun || !sawApprove || !sawDismiss || !sawApplyCompleted {
		t.Fatalf("missing audit rows: update=%v run=%v approve=%v dismiss=%v applyCompleted=%v rows=%+v",
			sawUpdate, sawRun, sawApprove, sawDismiss, sawApplyCompleted, rows)
	}
	// Sync/admin hygiene events must never inflate agent access ring counts.
	if snap := srv.metrics.Snapshot(time.Hour); snap.TotalHits != 0 {
		t.Fatalf("hygiene audit/sync events must not inflate agent access metrics: totalHits=%d", snap.TotalHits)
	}
}

func TestAdminHygiene_DisabledStoreDisabledQueueAndDemoLockdown(t *testing.T) {
	srv := adminSplitServer(t)

	// Nil hygiene store -> 503 through registered admin routes (including batch approve).
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/admin/hygiene/checks", ""},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/approve", `{"ids":["x"]}`},
	} {
		w := httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(tc.method, tc.path, "admin-key", tc.body))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("disabled store %s %s = %d, want 503", tc.method, tc.path, w.Code)
		}
	}

	// Hygiene store enabled, sync queue disabled -> /run and /approve return 503, /dismiss still succeeds.
	srvNoQueue, _, _, _ := hygieneHubServer(t, false)
	_, _ = srvNoQueue.hygiene.SaveCheckConfig(shared.HygieneCheckConfig{Service: "demo-svc", CheckID: "dup-items", Enabled: true})
	opp, _ := srvNoQueue.hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-items", Fingerprint: "fp-nq", Summary: "No queue",
	})
	w := httptest.NewRecorder()
	dispatchAdmin(srvNoQueue, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/demo-svc/dup-items/run", "admin-key", `{}`))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled queue /run = %d, want 503", w.Code)
	}
	appBody, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opp.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srvNoQueue, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", "admin-key", string(appBody)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled queue /approve = %d, want 503", w.Code)
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srvNoQueue, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", "admin-key", `{"ids":["`+opp.ID+`"]}`))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled queue batch /approve = %d, want 503", w.Code)
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srvNoQueue, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/dismiss", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("disabled queue /dismiss = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	// Demo mode blocks all mutating hygiene routes (403), allows read-only GET.
	srvDemo, _, _, _ := hygieneHubServer(t, true)
	srvDemo.demoMode = true
	mux := http.NewServeMux()
	registerAdminRoutes(mux, srvDemo)
	handler := srvDemo.demoLockdown(mux)

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/hygiene/checks", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("demo mode GET checks = %d, want 200", w.Code)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPut, "/v1/admin/hygiene/checks/demo-svc/dup-items", `{"enabled":true}`},
		{http.MethodPost, "/v1/admin/hygiene/checks/demo-svc/dup-items/run", `{}`},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/approve", `{}`},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/approve", `{"ids":["opp1"]}`},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/dismiss", `{}`},
	} {
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, adminRequest(tc.method, tc.path, "admin-key", tc.body))
		if w.Code != http.StatusForbidden {
			t.Fatalf("demo mode %s %s = %d, want 403; body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// Agent key is rejected (403) and published API listener returns 404 for batch approve.
	w = httptest.NewRecorder()
	dispatchAdmin(srvDemo, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", "agent-key", `{"ids":["x"]}`))
	if w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
		t.Fatalf("agent key batch approve = %d, want 401/403", w.Code)
	}
	reqExt := withExternalAPI(httptest.NewRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", strings.NewReader(`{"ids":["x"]}`)))
	reqExt.Header.Set("Authorization", "Bearer admin-key")
	w = httptest.NewRecorder()
	srvDemo.AdminMiddleware(func(http.ResponseWriter, *http.Request) { t.Fatal("must not run on published API listener") })(w, reqExt)
	if w.Code != http.StatusNotFound {
		t.Fatalf("published API listener batch approve = %d, want 404", w.Code)
	}
}

func TestAdminHygiene_ApproveSurvivorSwapReturns409ZeroProviderWrites(t *testing.T) {
	srv, _, _, conn := hygieneHubServer(t, true)
	conn.detected = []shared.CleanupOpportunity{
		{
			Fingerprint:   "fp-swap",
			Summary:       "Duplicate records",
			Items:         []shared.HygieneItemRef{{ID: "r1", Label: "Alpha"}, {ID: "r2", Label: "Beta"}},
			ActionLabel:   "Merge r2 into r1",
			ActionPayload: map[string]any{"keeper_id": "r1", "merge_ids": []string{"r2"}},
		},
	}

	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/demo-svc/dup-items", "admin-key", `{"enabled":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("enable = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/demo-svc/dup-items/run", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("run 1 = %d body=%s", w.Code, w.Body.String())
	}
	drainSyncWorker(srv)

	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/opportunities", "admin-key", ""))
	var list1 struct {
		Opportunities []shared.CleanupOpportunity `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list1); err != nil || len(list1.Opportunities) != 1 {
		t.Fatalf("list1 = %+v err=%v", list1, err)
	}
	reviewed := list1.Opportunities[0]

	// Rerun swaps survivor to r2 while keeping the same fingerprint and ID.
	conn.detected = []shared.CleanupOpportunity{
		{
			Fingerprint:   "fp-swap",
			Summary:       "Duplicate records",
			Items:         []shared.HygieneItemRef{{ID: "r1", Label: "Alpha"}, {ID: "r2", Label: "Beta"}},
			ActionLabel:   "Merge r1 into r2",
			ActionPayload: map[string]any{"keeper_id": "r2", "merge_ids": []string{"r1"}},
		},
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/demo-svc/dup-items/run", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("run 2 = %d body=%s", w.Code, w.Body.String())
	}
	drainSyncWorker(srv)

	// Approving with the stale revision returns 409 and performs ZERO enqueues or provider writes.
	staleReq, _ := json.Marshal(admin.HygieneApproveRequest{Revision: reviewed.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+reviewed.ID+"/approve", "admin-key", string(staleReq)))
	if w.Code != http.StatusConflict {
		t.Fatalf("stale approve = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if len(conn.applied) != 0 || len(srv.syncJobs.List(syncjobs.SyncFilter{JobType: syncjobs.SyncJobTypeHygieneApply})) != 0 {
		t.Fatalf("expected zero provider writes/enqueues on revision mismatch")
	}

	// Refreshing and approving with the updated revision succeeds via worker.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/opportunities", "admin-key", ""))
	var list2 struct {
		Opportunities []shared.CleanupOpportunity `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list2); err != nil || len(list2.Opportunities) != 1 {
		t.Fatalf("list2 = %+v err=%v", list2, err)
	}
	fresh := list2.Opportunities[0]
	freshReq, _ := json.Marshal(admin.HygieneApproveRequest{Revision: fresh.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+fresh.ID+"/approve", "admin-key", string(freshReq)))
	if w.Code != http.StatusOK {
		t.Fatalf("fresh approve = %d body=%s", w.Code, w.Body.String())
	}
	drainSyncWorker(srv)
	if len(conn.applied) != 1 || conn.applied[0].ActionPayload["keeper_id"] != "r2" {
		t.Fatalf("fresh approve applied=%+v", conn.applied)
	}
}

// Finding 1 regression (hub routes): POST /v1/admin/sync must reject
// hygiene_apply and create no job.
func TestAdminSync_RejectsGenericHygieneApplyEnqueue(t *testing.T) {
	srv, hygStore, _, conn := hygieneHubServer(t, true)
	opp, err := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-generic-bypass", Summary: "Unapproved candidate",
	})
	if err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(admin.SyncEnqueueRequest{
		Kind:      "records",
		JobType:   syncjobs.SyncJobTypeHygieneApply,
		Service:   "demo-svc",
		EntityKey: "opp:" + opp.ID,
		Payload:   map[string]any{"opportunity_id": opp.ID},
	})
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/sync", "admin-key", string(body)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("generic POST /v1/admin/sync hygiene_apply = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if got := len(srv.syncJobs.List(syncjobs.SyncFilter{})); got != 0 {
		t.Fatalf("generic POST /v1/admin/sync created %d jobs, want 0", got)
	}
	if conn.applied != nil {
		t.Fatalf("generic POST /v1/admin/sync applied upstream: %+v", conn.applied)
	}
	if cur, _ := hygStore.GetOpportunity(opp.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("opportunity status mutated: %+v", cur)
	}
}

// Finding 2 & 4 regression (hub routes): batch approve requires per-ID
// revisions, and reopening after an interrupted approval recovers on BOTH
// shared-DB and separate-DB layouts.
func TestAdminHygiene_BatchRevisionRequiredAndReopenRecoveryBothPaths(t *testing.T) {
	srv, hygStore, _, _ := hygieneHubServer(t, true)
	opp, _ := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-hub-batch", Summary: "Hub batch opp",
	})

	// IDs-only 1-item batch must NOT queue.
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", "admin-key", `{"ids":["`+opp.ID+`"]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("IDs-only batch = %d body=%s", w.Code, w.Body.String())
	}
	if len(srv.syncJobs.List(syncjobs.SyncFilter{})) != 0 {
		t.Fatal("IDs-only batch must not enqueue jobs")
	}

	// Finding 4 Path 1: shared DB interrupted approval -> reopen -> ReconcileOrphanedApplying -> admin can approve.
	if _, err := hygStore.ClaimOpportunityApplying(opp.ID, opp.Revision); err != nil {
		t.Fatal(err)
	}
	if recovered, err := syncjobs.ReconcileOrphanedApplying(srv.hygiene, srv.syncJobs); err != nil || recovered != 1 {
		t.Fatalf("shared-db recovery = (%d,%v), want (1,nil)", recovered, err)
	}
	appReq, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opp.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", "admin-key", string(appReq)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve after shared-db reopen recovery = %d body=%s", w.Code, w.Body.String())
	}

	// Finding 4 Path 2: separate DBs interrupted approval -> reopen -> ReconcileOrphanedApplying -> admin can dismiss.
	dir := t.TempDir()
	hygPath := filepath.Join(dir, "hygiene.db")
	jobPath := filepath.Join(dir, "sync_jobs.db")
	hSep, err := hygiene.OpenStore(nil, hygPath)
	if err != nil {
		t.Fatal(err)
	}
	jSep, err := syncjobs.OpenJobStore(nil, jobPath)
	if err != nil {
		t.Fatal(err)
	}
	sepOpp, _ := hSep.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-sep-hub", Summary: "Separate DB opp",
	})
	// Simulate interrupted approval commit in hygiene.db before job insert in sync_jobs.db.
	if _, err := hSep.ClaimOpportunityApplying(sepOpp.ID, sepOpp.Revision); err != nil {
		t.Fatal(err)
	}
	_ = jSep.Close()
	_ = hSep.Close()

	hSep2, err := hygiene.OpenStore(nil, hygPath)
	if err != nil {
		t.Fatal(err)
	}
	defer hSep2.Close()
	jSep2, err := syncjobs.OpenJobStore(nil, jobPath)
	if err != nil {
		t.Fatal(err)
	}
	defer jSep2.Close()

	srvSep := adminSplitServer(t)
	srvSep.config.EnsureService(Service{ID: "demo-svc", Name: "Demo Service", Action: "inject"})
	srvSep.hygiene = hSep2
	srvSep.syncJobs = jSep2
	srvSep.syncRunners = newSyncRunnerRegistry(srvSep)
	// Before explicit startup recovery, admin /dismiss also recovers orphaned applying row cleanly!
	w = httptest.NewRecorder()
	dispatchAdmin(srvSep, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+sepOpp.ID+"/dismiss", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss after separate-db reopen = %d body=%s", w.Code, w.Body.String())
	}
	if cur, _ := hSep2.GetOpportunity(sepOpp.ID); cur.Status != shared.HygieneStatusDismissed {
		t.Fatalf("separate-db opp after dismiss = %+v", cur)
	}
}
