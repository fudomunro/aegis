package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/admin"
	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/core/metrics"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

func TestYNABHygiene_EndToEndAdminSyncRunnerCacheInvalidationAndReadOnlyToken(t *testing.T) {
	var (
		mu           sync.Mutex
		payees       = []map[string]any{
			{"id": "p-canon", "name": "Blue Bottle Cofee", "deleted": false, "transfer_account_id": nil},
			{"id": "p-dup", "name": "SQ *Blue Bottle Coffee", "deleted": false, "transfer_account_id": nil},
			{"id": "p-xfer", "name": "Transfer : Savings", "deleted": false, "transfer_account_id": "acct-sav"},
			{"id": "p-sys", "name": "Starting Balance", "deleted": false, "transfer_account_id": nil},
		}
		readOnlyToken bool
		deletedPaths  []string
		patchedBodies []string
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/plans", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"plans": []map[string]any{{"id": "plan-1", "name": "Checking"}},
			},
		})
	})
	mux.HandleFunc("/v1/budgets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"budgets": []map[string]any{{"id": "plan-1", "name": "Checking", "currency_format": map[string]any{"iso_code": "USD"}}},
			},
		})
	})
	mux.HandleFunc("/v1/budgets/plan-1/accounts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"accounts": []any{}}})
	})
	mux.HandleFunc("/v1/plans/plan-1/payees", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cp := append([]map[string]any(nil), payees...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"payees": cp}})
	})
	mux.HandleFunc("/v1/plans/plan-1/transactions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"transactions": []map[string]any{
					{"id": "tx1", "date": "2026-02-01", "amount": -5500, "payee_id": "p-canon", "payee_name": "Blue Bottle Cofee", "cleared": "cleared", "deleted": false},
					{"id": "tx2", "date": "2026-02-05", "amount": -6000, "payee_id": "p-canon", "payee_name": "Blue Bottle Cofee", "cleared": "cleared", "deleted": false},
					{"id": "tx3", "date": "2026-02-10", "amount": -5250, "payee_id": "p-dup", "payee_name": "SQ *Blue Bottle Coffee", "cleared": "cleared", "deleted": false},
					{"id": "tx4", "date": "2026-01-01", "amount": 100000, "payee_id": "p-sys", "payee_name": "Starting Balance", "cleared": "cleared", "deleted": false},
				},
			},
		})
	})
	mux.HandleFunc("/v1/budgets/plan-1/transactions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"transactions": []map[string]any{
					{"id": "tx1", "date": "2026-02-01", "amount": -5500, "payee_id": "p-canon", "payee_name": "Blue Bottle Coffee", "category_id": "cat-coffee", "category_name": "Dining", "cleared": "cleared", "deleted": false},
				},
			},
		})
	})
	mux.HandleFunc("/v1/plans/plan-1/payees/", func(w http.ResponseWriter, r *http.Request) {
		rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/plans/plan-1/payees/"), "/")
		mu.Lock()
		defer mu.Unlock()
		if readOnlyToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"id":"403.2","name":"not_authorized","detail":"Read-only token cannot perform write operations."}}`))
			return
		}
		switch r.Method {
		case http.MethodDelete:
			deletedPaths = append(deletedPaths, r.Method+" "+r.URL.RequestURI())
			for i := range payees {
				if payees[i]["id"] == rel {
					payees[i]["deleted"] = true
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"payee": map[string]any{"id": rel, "deleted": true}}})
		case http.MethodPatch:
			var body struct {
				Payee struct {
					Name string `json:"name"`
				} `json:"payee"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			patchedBodies = append(patchedBodies, rel+":"+body.Payee.Name)
			for i := range payees {
				if payees[i]["id"] == rel {
					payees[i]["name"] = body.Payee.Name
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"payee": map[string]any{"id": rel, "name": body.Payee.Name}}})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	// Wire real Server with SQLite hygiene store, sync queue, audit log, cache, and real YNABConnector.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "copy_ledger.db")
	ledger, err := copies.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	hygStore, err := hygiene.OpenStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hygStore.Close() })
	jobStore, err := syncjobs.OpenJobStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })
	schedStore, err := syncjobs.OpenScheduleStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = schedStore.Close() })

	srv := adminSplitServer(t)
	srv.config.EnsureService(Service{
		ID:       connectors.YNABServiceID,
		Name:     connectors.YNABServiceName,
		Action:   "inject",
		Endpoint: upstream.URL + "/v1",
		Headers:  map[string]string{"Authorization": "Bearer test-ynab-pat"},
	})
	srv.copyLedger = ledger
	srv.hygiene = hygStore
	srv.syncJobs = jobStore
	srv.syncSchedules = schedStore
	srv.cache = shared.NewCache()
	srv.mbCache = shared.NewCache()
	srv.prom = metrics.NewPromMetrics("test", "abc123")
	srv.metrics = metrics.NewAccessMetrics(64)
	ynabConn := connectors.NewYNABConnector(srv)
	srv.connectors[connectors.YNABServiceID] = ynabConn
	srv.syncRunners = newSyncRunnerRegistry(srv)
	srv.syncWorker = syncjobs.NewSyncWorker(srv.syncJobs, srv.syncRunners, syncjobs.SyncWorkerOptions{
		Workers:   1,
		Prom:      srv.prom,
		Schedules: srv.syncSchedules,
	})

	// 1. GET /v1/admin/hygiene/checks declares ynab/duplicate-payees generically.
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/checks", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET checks = %d body=%s", w.Code, w.Body.String())
	}
	var checksResp struct {
		Checks []admin.HygieneCheckView `json:"checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &checksResp); err != nil || len(checksResp.Checks) != 1 {
		t.Fatalf("checksResp = %+v err=%v", checksResp, err)
	}
	chk := checksResp.Checks[0]
	if chk.Service != "ynab" || chk.CheckID != "duplicate-payees" || chk.Kind != "transactions" || !chk.CanApply || !chk.SupportsCanonicalRename || len(chk.Rules) != 4 {
		t.Fatalf("declared ynab check = %+v", chk)
	}

	// 2. Enable check, trigger run, drain sync worker -> detects 1 opportunity (excluding transfer & Starting Balance).
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/ynab/duplicate-payees", "admin-key", `{"enabled":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT check = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/ynab/duplicate-payees/run", "admin-key", `{}`))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("POST run = %d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/opportunities?service=ynab", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET opportunities = %d body=%s", w.Code, w.Body.String())
	}
	var oppResp struct {
		Opportunities []admin.HygieneOpportunityView `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &oppResp); err != nil || len(oppResp.Opportunities) != 1 {
		t.Fatalf("oppResp = %+v err=%v", oppResp, err)
	}
	opp := oppResp.Opportunities[0]
	if !opp.SupportsCanonicalRename || opp.DefaultCanonicalName != "Blue Bottle Cofee" {
		t.Fatalf("expected supports_canonical_rename=true and default_canonical_name='Blue Bottle Cofee', got %+v", opp)
	}
	if opp.ActionPayload["canonical_payee_id"] != "p-canon" {
		t.Fatalf("expected p-canon canonical (2 tx vs 1 tx), got %+v", opp.ActionPayload)
	}

	// 2b. Dry run with custom canonical_name validates rename upstream without mutating YNAB.
	dryBody, _ := json.Marshal(admin.HygieneApproveRequest{
		Revision:      opp.Revision,
		DryRun:        true,
		CanonicalName: "Blue Bottle Coffee",
	})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", "admin-key", string(dryBody)))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("dry run with canonical_name = %d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	if len(deletedPaths) != 0 || len(patchedBodies) != 0 {
		t.Fatalf("dry run must not mutate upstream: deleted=%v patched=%v", deletedPaths, patchedBodies)
	}
	mu.Unlock()

	// 3. Seed caches, approve with custom canonical_name -> worker deletes dup + renames canonical + invalidates caches.
	srv.cache.Set("library:transactions|agg", "cached-tx", time.Minute)
	srv.cache.Set("ynab:/budgets", "cached-ynab", time.Minute)
	srv.cache.Set("other:/items", "keep-other", time.Minute)

	appBody, _ := json.Marshal(admin.HygieneApproveRequest{
		Revision:      opp.Revision,
		CanonicalName: "Blue Bottle Coffee",
	})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", "admin-key", string(appBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve with canonical_name = %d body=%s", w.Code, w.Body.String())
	}
	if drainSyncWorker(srv) != 1 {
		t.Fatal("expected 1 hygiene_apply job to run")
	}

	mu.Lock()
	if len(deletedPaths) != 1 || deletedPaths[0] != "DELETE /v1/plans/plan-1/payees/p-dup?replacement_payee_id=p-canon" {
		t.Fatalf("deletedPaths = %v", deletedPaths)
	}
	if len(patchedBodies) != 1 || patchedBodies[0] != "p-canon:Blue Bottle Coffee" {
		t.Fatalf("patchedBodies = %v", patchedBodies)
	}
	mu.Unlock()

	if cur, ok := hygStore.GetOpportunity(opp.ID); !ok || cur.Status != shared.HygieneStatusApplied {
		t.Fatalf("opportunity after apply = (%+v, %v), want applied", cur, ok)
	}
	if _, ok := srv.cache.Get("library:transactions|agg"); ok {
		t.Fatal("transactions library cache must be invalidated after YNAB hygiene apply")
	}
	if _, ok := srv.cache.Get("ynab:/budgets"); ok {
		t.Fatal("ynab service cache must be invalidated after YNAB hygiene apply")
	}
	if v, ok := srv.cache.Get("other:/items"); !ok || v != "keep-other" {
		t.Fatalf("unrelated cache must survive: (%q, %v)", v, ok)
	}

	// 4. Read-only YNAB token: apply fails terminally with actionable message while GET /me/transactions stays unaffected.
	mu.Lock()
	payees = []map[string]any{
		{"id": "p-ro-c", "name": "Target", "deleted": false, "transfer_account_id": nil},
		{"id": "p-ro-d", "name": "Target #42", "deleted": false, "transfer_account_id": nil},
	}
	readOnlyToken = true
	mu.Unlock()

	roOpp, err := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     connectors.YNABServiceID,
		Kind:        "transactions",
		CheckID:     connectors.YNABDuplicatePayeesCheckID,
		Fingerprint: "fp-read-only-test",
		Summary:     "Merge Target duplicate",
		ActionPayload: map[string]any{
			"plan_id":              "plan-1",
			"canonical_payee_id":   "p-ro-c",
			"canonical_payee_name": "Target",
			"duplicate_payee_ids":  []string{"p-ro-d"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	roReq, _ := json.Marshal(admin.HygieneApproveRequest{Revision: roOpp.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/approve", "admin-key", string(roReq)))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("read-only approve = %d body=%s", w.Code, w.Body.String())
	}
	failedOpp, ok := hygStore.GetOpportunity(roOpp.ID)
	if !ok || failedOpp.Status != shared.HygieneStatusFailed {
		t.Fatalf("read-only apply must transition opportunity to failed, got %+v", failedOpp)
	}
	if !strings.Contains(failedOpp.Error, "write permission") {
		t.Fatalf("expected actionable write-permission error, got %q", failedOpp.Error)
	}

	// Agent library GET /me/transactions stays healthy and returns payee_id + category_id in Extra.
	libReq := httptest.NewRequest(http.MethodGet, "/me/transactions", nil)
	libW := httptest.NewRecorder()
	srv.library().LibraryHandler("transactions")(libW, libReq)
	if libW.Code != http.StatusOK {
		t.Fatalf("GET /me/transactions under read-only token = %d body=%s", libW.Code, libW.Body.String())
	}
	var txList kinds.TransactionList
	if err := json.Unmarshal(libW.Body.Bytes(), &txList); err != nil || len(txList.Transactions) != 1 {
		t.Fatalf("txList = %+v err=%v", txList, err)
	}
	if txList.Transactions[0].Extra["payee_id"] != "p-canon" || txList.Transactions[0].Extra["category_id"] != "cat-coffee" {
		t.Fatalf("enriched Extra = %+v", txList.Transactions[0].Extra)
	}

	// 5. Agent library surface for YNAB still exposes zero write operations (read-only invariant).
	caps := ynabConn.Capabilities()
	for _, kc := range caps.Kinds {
		for _, op := range kc.Operations {
			if op.Method != http.MethodGet {
				t.Fatalf("YNAB agent capability must remain read-only, found %s %s", op.Method, op.Path)
			}
		}
	}
	_ = context.Background()
}

func TestYNABHygiene_EndToEnd429BackoffAndCursorResume(t *testing.T) {
	var (
		mu             sync.Mutex
		now            = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		deleteCalls    int
		failOnDeleteNo = 2
		deletedIDs     []string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/plans/p1/payees", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"payees": []map[string]any{
					{"id": "c1", "name": "Coffee", "deleted": false, "transfer_account_id": nil},
					{"id": "d1", "name": "SQ *Coffee", "deleted": false, "transfer_account_id": nil},
					{"id": "d2", "name": "TST* Coffee", "deleted": false, "transfer_account_id": nil},
				},
			},
		})
	})
	mux.HandleFunc("/v1/plans/p1/payees/", func(w http.ResponseWriter, r *http.Request) {
		rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/plans/p1/payees/"), "/")
		mu.Lock()
		deleteCalls++
		if deleteCalls == failOnDeleteNo {
			mu.Unlock()
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		deletedIDs = append(deletedIDs, rel)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"payee": map[string]any{"id": rel, "deleted": true}}})
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "copy_ledger.db")
	ledger, err := copies.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	hygStore, err := hygiene.OpenStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hygStore.Close() })
	jobStore, err := syncjobs.OpenJobStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })

	srv := adminSplitServer(t)
	srv.config.EnsureService(Service{
		ID: connectors.YNABServiceID, Name: connectors.YNABServiceName, Action: "inject",
		Endpoint: upstream.URL + "/v1",
		Headers:  map[string]string{"Authorization": "Bearer pat"},
	})
	srv.copyLedger = ledger
	srv.hygiene = hygStore
	srv.syncJobs = jobStore
	srv.cache = shared.NewCache()
	srv.connectors[connectors.YNABServiceID] = connectors.NewYNABConnector(srv)
	srv.syncRunners = newSyncRunnerRegistry(srv)
	srv.syncWorker = syncjobs.NewSyncWorker(srv.syncJobs, srv.syncRunners, syncjobs.SyncWorkerOptions{
		Workers: 1,
	})

	// Deterministic clock on stores and worker via direct worker + Runners wiring.
	opp, err := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     connectors.YNABServiceID,
		Kind:        "transactions",
		CheckID:     connectors.YNABDuplicatePayeesCheckID,
		Fingerprint: "fp-429-resume",
		Summary:     "Merge duplicate Coffee payees",
		ActionPayload: map[string]any{
			"plan_id":              "p1",
			"canonical_payee_id":   "c1",
			"canonical_payee_name": "Coffee",
			"duplicate_payee_ids":  []string{"d1", "d2"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, job, err := syncjobs.ApproveAndEnqueueHygieneApply(hygStore, jobStore, "transactions", opp, opp.Revision)
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: merges d1, hits 429 Retry-After: 12 on d2 -> chains job with NextRunAt >= now+12s!
	if !srv.syncWorker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected step 1 to run")
	}
	after1, err := jobStore.GetByID(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after1.State != syncjobs.SyncJobQueued {
		t.Fatalf("job after 429 partial step = %+v, want queued for continuation", after1)
	}
	if delay := after1.NextRunAt.Sub(now); delay < 10*time.Second {
		// Note: worker uses real clock so NextRunAt is ~now+12s; verify it's in the future by >= 10s.
		if until := time.Until(after1.NextRunAt); until < 10*time.Second {
			t.Fatalf("expected Retry-After backoff ~12s, got until=%v (next_run_at=%v)", until, after1.NextRunAt)
		}
	}
	mu.Lock()
	if len(deletedIDs) != 1 || deletedIDs[0] != "d1" {
		t.Fatalf("after step 1 deletedIDs = %v, want [d1]", deletedIDs)
	}
	// Allow step 2 to run immediately for test speed by clearing the 429 trigger.
	failOnDeleteNo = 0
	mu.Unlock()

	// Reclaim ready after NextRunAt by making job due now in SQLite so we don't sleep 12s in tests.
	if _, err := jobStore.DB().Exec(`UPDATE sync_jobs SET next_run_at=? WHERE id=?`, now.Add(-time.Minute).Format(time.RFC3339Nano), job.ID); err != nil {
		t.Fatal(err)
	}

	if !srv.syncWorker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected step 2 to run")
	}
	after2, err := jobStore.GetByID(job.ID)
	if err != nil || after2.State != syncjobs.SyncJobSucceeded {
		t.Fatalf("job after resume = (%+v, %v), want succeeded", after2, err)
	}
	mu.Lock()
	if len(deletedIDs) != 2 || deletedIDs[0] != "d1" || deletedIDs[1] != "d2" {
		t.Fatalf("after resume deletedIDs = %v, want [d1 d2] (no re-deleting d1)", deletedIDs)
	}
	mu.Unlock()
	if cur, ok := hygStore.GetOpportunity(opp.ID); !ok || cur.Status != shared.HygieneStatusApplied {
		t.Fatalf("opportunity after resume = (%+v, %v), want applied", cur, ok)
	}
}
