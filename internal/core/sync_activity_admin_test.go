package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/admin"
	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

// Verify /v1/admin/sync/operations and /v1/admin/sync/summary behind
// AdminMiddleware: unauthenticated -> 401, agent key -> 403, admin key -> 200,
// published API listener -> 404, external API -> 404.
func TestAdminSyncActivity_AuthAndListenerIsolation(t *testing.T) {
	srv := adminSplitServer(t)
	store, err := syncjobs.OpenJobStore(nil, filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv.syncJobs = store

	_, _ = store.RecordOperation(syncjobs.SyncOperation{
		Trigger: shared.SyncTriggerApproval, Service: "svc-w", Kind: "entries",
		JobType: syncjobs.SyncJobTypeHygieneApply, CheckID: "dup",
		Effect: shared.SyncEffectWriteDelete, Outcome: shared.SyncOutcomeSucceeded,
		Counts:  shared.SyncOperationCounts{Updated: 1, Deleted: 2, Merged: 2},
		Summary: "Merged 2 duplicates", StartedAt: time.Now().UTC().Add(-time.Minute), FinishedAt: time.Now().UTC(),
	})

	probes := []string{
		"/v1/admin/sync/operations",
		"/v1/admin/sync/summary",
	}

	mux := http.NewServeMux()
	registerAdminRoutes(mux, srv)
	published := apiAllowlistGate(srv.AdminMiddleware(mux.ServeHTTP))

	for _, path := range probes {
		// Unauthenticated -> 401.
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated GET %s = %d, want 401", path, w.Code)
		}

		// Agent key -> 403.
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, adminRequest(http.MethodGet, path, "agent-key", ""))
		if w.Code != http.StatusForbidden {
			t.Errorf("agent key GET %s = %d, want 403", path, w.Code)
		}

		// Admin key -> 200.
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, adminRequest(http.MethodGet, path, "admin-key", ""))
		if w.Code != http.StatusOK {
			t.Errorf("admin key GET %s = %d, want 200; body=%s", path, w.Code, w.Body.String())
		}

		// Published API listener -> 404.
		w = httptest.NewRecorder()
		reqExt := withExternalAPI(httptest.NewRequest(http.MethodGet, path, nil))
		reqExt.Header.Set("Authorization", "Bearer admin-key")
		published.ServeHTTP(w, reqExt)
		if w.Code != http.StatusNotFound {
			t.Errorf("published API GET %s = %d, want 404", path, w.Code)
		}
	}

	// Verify actual payloads returned through full mux.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/sync/operations?effect=mutating", "admin-key", ""))
	var opsResp admin.SyncOperationsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &opsResp); err != nil {
		t.Fatalf("decode operations: %v", err)
	}
	if !opsResp.Enabled || opsResp.Total != 1 || opsResp.Operations[0].Effect != shared.SyncEffectWriteDelete {
		t.Fatalf("unexpected operations response: %+v", opsResp)
	}

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/sync/summary?window=24h", "admin-key", ""))
	var sumResp admin.SyncSummaryResponse
	if err := json.Unmarshal(w.Body.Bytes(), &sumResp); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if !sumResp.Enabled || sumResp.Totals.Mutating != 1 || sumResp.Totals.Deletes != 1 || sumResp.Totals.Deleted != 2 || sumResp.Totals.Updated != 1 {
		t.Fatalf("unexpected summary response: %+v", sumResp)
	}

	// Verify /sync and /maintenance SPA routes are served with admin key and blocked on published API listener.
	for _, spaPath := range []string{"/sync", "/maintenance"} {
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, adminRequest(http.MethodGet, spaPath, "admin-key", ""))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `data-maint-view="sync"`) {
			t.Fatalf("GET %s with admin key = %d", spaPath, w.Code)
		}
		w = httptest.NewRecorder()
		reqExt := withExternalAPI(httptest.NewRequest(http.MethodGet, spaPath, nil))
		reqExt.Header.Set("Authorization", "Bearer admin-key")
		published.ServeHTTP(w, reqExt)
		if w.Code != http.StatusNotFound {
			t.Fatalf("published API GET %s = %d, want 404", spaPath, w.Code)
		}
	}
}

func TestLocalImportAdmin_RecordsSyncOperation(t *testing.T) {
	srv := adminSplitServer(t)
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	jobStore, err := syncjobs.OpenJobStore(nil, dbPath)
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })
	srv.syncJobs = jobStore
	srv.syncRunners = syncjobs.NewRunnerRegistry()

	qdb := filepath.Join(t.TempDir(), "quicken.db")
	qstore, err := connectors.OpenQuickenStore(qdb)
	if err != nil {
		t.Fatalf("OpenQuickenStore: %v", err)
	}
	t.Cleanup(func() { _ = qstore.Close() })
	srv.localStores = map[string]connectors.ImportStore{"quicken": qstore}

	qifPath := filepath.Join(t.TempDir(), "sample.qif")
	qifData := "!Type:Bank\nD01/15/2026\nT-12.34\nPCoffee Shop\n^\n"
	if err := os.WriteFile(qifPath, []byte(qifData), 0o600); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerAdminRoutes(mux, srv)

	body := `{"path":` + strconvQuote(qifPath) + `}`
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/quicken/import", "admin-key", body))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /v1/admin/quicken/import = %d body=%s", w.Code, w.Body.String())
	}

	ops, err := jobStore.ListOperations(syncjobs.SyncOperationFilter{JobTypes: []string{syncjobs.SyncJobTypeLocalImport}})
	if err != nil {
		t.Fatalf("ListOperations: %v", err)
	}
	if ops.Total != 1 {
		t.Fatalf("local_import ops total = %d, want 1 (%+v)", ops.Total, ops.Operations)
	}
	got := ops.Operations[0]
	if got.Service != "quicken" || got.Kind != "transactions" || got.Effect != shared.SyncEffectRead || got.Trigger != shared.SyncTriggerManual || got.Counts.Extra["stored"] != 1 {
		t.Fatalf("unexpected local_import op: %+v", got)
	}

	// Verify facets returned by /v1/admin/sync/operations include local_import.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/sync/operations?job_type=local_import", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/admin/sync/operations = %d", w.Code)
	}
	var resp admin.SyncOperationsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode operations: %v", err)
	}
	if resp.Total != 1 {
		t.Fatalf("operations response total = %d, want 1", resp.Total)
	}
	foundFacet := false
	for _, jt := range resp.Facets.JobTypes {
		if jt.ID == syncjobs.SyncJobTypeLocalImport && jt.Label == "Local import" {
			foundFacet = true
		}
	}
	if !foundFacet {
		t.Fatalf("expected local_import facet in %+v", resp.Facets.JobTypes)
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
