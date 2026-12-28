package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/fudomunro/aegis/internal/admin"
	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/audit"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/shared"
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
	return f.detected, nil
}
func (f *hubFakeHygieneConnector) ApplyHygiene(_ context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	f.applied = append(f.applied, opp)
	return shared.HygieneApplyResult{Applied: true, Message: "applied upstream"}, nil
}

var _ connectors.HygieneProvider = (*hubFakeHygieneConnector)(nil)

func hygieneHubServer(t *testing.T) (*Server, *hygiene.Store, *audit.Log, *hubFakeHygieneConnector) {
	t.Helper()
	dir := t.TempDir()
	ledger, err := copies.Open(filepath.Join(dir, "copy_ledger.db"))
	if err != nil {
		t.Fatalf("copies.Open: %v", err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	hygStore, err := hygiene.OpenStore(ledger.DB(), filepath.Join(dir, "copy_ledger.db"))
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
	srv.copyLedger = ledger
	srv.hygiene = hygStore
	srv.audit = auditLog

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
				Fingerprint: "fp-dup-1",
				Summary:     "Merge duplicate records",
				Reason:      "name match",
				Items:       []shared.HygieneItemRef{{ID: "r1", Label: "Alpha"}, {ID: "r2", Label: "Alpha Inc"}},
				ActionLabel: "Merge r2 into r1",
			},
		},
	}
	srv.connectors["demo-svc"] = conn
	return srv, hygStore, auditLog, conn
}

func TestAdminHygiene_EndToEndThroughRoutesAndAudit(t *testing.T) {
	srv, _, auditLog, conn := hygieneHubServer(t)

	// 1. GET /v1/admin/hygiene/checks lists declared checks.
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/checks", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET checks = %d body=%s", w.Code, w.Body.String())
	}
	var listResp struct {
		Checks []admin.HygieneCheckView `json:"checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Checks) != 2 {
		t.Fatalf("checks = %d, want 2", len(listResp.Checks))
	}

	// 2. PUT /v1/admin/hygiene/checks/demo-svc/dup-items enables check and writes durable audit row.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/demo-svc/dup-items",
		"admin-key", `{"enabled":true,"rules":{"min_score":90},"every_seconds":1800}`))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT check = %d body=%s", w.Code, w.Body.String())
	}

	// 3. POST /v1/admin/hygiene/checks/demo-svc/dup-items/run detects and persists opportunities.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/demo-svc/dup-items/run", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("POST run = %d body=%s", w.Code, w.Body.String())
	}
	var runResp admin.HygieneRunResult
	if err := json.Unmarshal(w.Body.Bytes(), &runResp); err != nil {
		t.Fatal(err)
	}
	if len(runResp.Opportunities) != 1 || runResp.Opportunities[0].ID == "" {
		t.Fatalf("runResp = %+v", runResp)
	}
	oppID := runResp.Opportunities[0].ID

	// 4. GET /v1/admin/hygiene/opportunities?status=pending returns the detected opportunity.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/opportunities?status=pending", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET opportunities = %d body=%s", w.Code, w.Body.String())
	}

	// 5. POST /v1/admin/hygiene/opportunities/{id}/approve applies it upstream.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+oppID+"/approve", "admin-key", `{}`))
	if w.Code != http.StatusOK || len(conn.applied) != 1 {
		t.Fatalf("approve = %d applied=%d body=%s", w.Code, len(conn.applied), w.Body.String())
	}

	// 6. Seed a second opportunity and dismiss it -> persists dismissed + durable audit row.
	roOpp, err := srv.hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "demo-svc", Kind: "records", CheckID: "dup-ro", Fingerprint: "fp-ro-1", Summary: "RO candidate",
	})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/dismiss", "admin-key", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss = %d body=%s", w.Code, w.Body.String())
	}

	// Verify durable audit log captured both admin actions with redacted identifiers.
	rows, err := auditLog.List(audit.Filter{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var sawUpdate, sawDismiss bool
	for _, r := range rows {
		if r.Surface == "admin" && r.Target == "demo-svc/dup-items" && r.Reason == "hygiene.check.update" && r.Agent == "admin-api-key" {
			sawUpdate = true
		}
		if r.Surface == "admin" && r.Target == "demo-svc/dup-ro" && r.Reason == "hygiene.opportunity.dismiss" && r.Agent == "admin-api-key" {
			sawDismiss = true
		}
	}
	if !sawUpdate || !sawDismiss {
		t.Fatalf("missing durable audit rows: sawUpdate=%v sawDismiss=%v rows=%+v", sawUpdate, sawDismiss, rows)
	}
}

func TestAdminHygiene_DisabledStoreAndDemoLockdown(t *testing.T) {
	srv := adminSplitServer(t)

	// Nil hygiene store -> 503 through registered admin routes.
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/checks", "admin-key", ""))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled GET checks = %d, want 503", w.Code)
	}

	// Demo mode blocks mutating hygiene routes (403), allows read-only GET.
	srv2, _, _, _ := hygieneHubServer(t)
	srv2.demoMode = true
	mux := http.NewServeMux()
	registerAdminRoutes(mux, srv2)
	handler := srv2.demoLockdown(mux)

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/hygiene/checks", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("demo mode GET checks = %d, want 200", w.Code)
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/demo-svc/dup-items", "admin-key", `{"enabled":true}`))
	if w.Code != http.StatusForbidden {
		t.Fatalf("demo mode PUT check = %d, want 403; body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/dismiss", "admin-key", `{}`))
	if w.Code != http.StatusForbidden {
		t.Fatalf("demo mode POST dismiss = %d, want 403; body=%s", w.Code, w.Body.String())
	}
}
