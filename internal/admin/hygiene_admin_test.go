package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/core/policy"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

type fakeAdminHost struct {
	blocked map[string]bool
	audits  []auditCall
}

type auditCall struct {
	target string
	kind   string
	action string
}

func (f *fakeAdminHost) Logger(_ *http.Request, handler string) *slog.Logger {
	return slog.Default().With("handler", handler)
}
func (f *fakeAdminHost) OwnerGrants() shared.GrantMap                         { return nil }
func (f *fakeAdminHost) WithSkipAccessMetrics(r *http.Request) *http.Request { return r }
func (f *fakeAdminHost) ServiceRows() []ServiceFacts                         { return nil }
func (f *fakeAdminHost) ServiceRow(id string) (ServiceFacts, bool) {
	if f.blocked[id] {
		return ServiceFacts{ID: id, Action: "block"}, true
	}
	return ServiceFacts{}, false
}
func (f *fakeAdminHost) DataGrants() policy.DataGrants                         { return nil }
func (f *fakeAdminHost) SetDataGrants(policy.DataGrants) error                 { return nil }
func (f *fakeAdminHost) DataGrantsFormatVersion() int                         { return 3 }
func (f *fakeAdminHost) ConnectionIDForService(string) string                  { return "" }
func (f *fakeAdminHost) ConnectionSecretState(string) (string, bool, bool)     { return "", false, false }
func (f *fakeAdminHost) RequiredScopes(string) []string                        { return nil }
func (f *fakeAdminHost) MissingOAuthScopes(string) []string                   { return nil }
func (f *fakeAdminHost) ConnectionName(string) string                          { return "" }
func (f *fakeAdminHost) SetConnection(string, shared.ConnectionMetadata, shared.ConnectionUpdate) error {
	return nil
}
func (f *fakeAdminHost) SetSyncRelationship(string, shared.SyncRelationship) error { return nil }
func (f *fakeAdminHost) SetTailscaleAdminSettings(shared.TailscaleAdminUpdate) error {
	return nil
}
func (f *fakeAdminHost) RuntimeFacts() RuntimeFacts { return RuntimeFacts{} }
func (f *fakeAdminHost) RequireFormCSRF(http.ResponseWriter, *http.Request, url.Values) bool {
	return true
}
func (f *fakeAdminHost) IssueCSRFToken() (string, error) { return "tok", nil }
func (f *fakeAdminHost) RunMailIngest(context.Context, string, shared.MailIngestOptions) (shared.MailIngestResult, error) {
	return shared.MailIngestResult{}, nil
}
func (f *fakeAdminHost) InvalidateCaches()            {}
func (f *fakeAdminHost) InvalidateAllCaches()         {}
func (f *fakeAdminHost) InvalidateService(string)     {}
func (f *fakeAdminHost) InvalidateLibraryKind(string) {}
func (f *fakeAdminHost) AuditAdminAction(_ *http.Request, target, kind, action string) {
	f.audits = append(f.audits, auditCall{target: target, kind: kind, action: action})
}

var _ Host = (*fakeAdminHost)(nil)

type fakeHygieneConnector struct {
	specs        []shared.HygieneCheckSpec
	detected     []shared.CleanupOpportunity
	detectErr    error
	applyRes     shared.HygieneApplyResult
	applyErr     error
	lastRules    map[string]any
	lastApplied  shared.CleanupOpportunity
	detectCalled int
	applyCalled  int
}

func (f *fakeHygieneConnector) Capabilities() shared.ServiceCapabilities        { return shared.ServiceCapabilities{} }
func (f *fakeHygieneConnector) SystemInstructions(string) string               { return "" }
func (f *fakeHygieneConnector) HandleProxy(http.ResponseWriter, *http.Request, string) {}
func (f *fakeHygieneConnector) HygieneChecks() []shared.HygieneCheckSpec      { return f.specs }
func (f *fakeHygieneConnector) DetectHygiene(_ context.Context, _ string, rules map[string]any) ([]shared.CleanupOpportunity, error) {
	f.detectCalled++
	f.lastRules = rules
	if f.detectErr != nil {
		return nil, f.detectErr
	}
	out := make([]shared.CleanupOpportunity, len(f.detected))
	copy(out, f.detected)
	return out, nil
}
func (f *fakeHygieneConnector) ApplyHygiene(_ context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	f.applyCalled++
	f.lastApplied = opp
	if f.applyErr != nil {
		return shared.HygieneApplyResult{}, f.applyErr
	}
	return f.applyRes, nil
}

var _ connectors.HygieneProvider = (*fakeHygieneConnector)(nil)

type fakeBasicConnector struct{}

func (fakeBasicConnector) Capabilities() shared.ServiceCapabilities        { return shared.ServiceCapabilities{} }
func (fakeBasicConnector) SystemInstructions(string) string               { return "" }
func (fakeBasicConnector) HandleProxy(http.ResponseWriter, *http.Request, string) {}

func newHygieneTestHandlers(t *testing.T) (*Handlers, *fakeAdminHost, *fakeHygieneConnector, *fakeHygieneConnector) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "hygiene.db")
	store, err := hygiene.OpenStore(nil, dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	jobStore, err := syncjobs.OpenJobStore(store.DB(), dbPath)
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })
	schedStore, err := syncjobs.OpenScheduleStore(store.DB(), dbPath)
	if err != nil {
		t.Fatalf("OpenScheduleStore: %v", err)
	}
	t.Cleanup(func() { _ = schedStore.Close() })

	applyConn := &fakeHygieneConnector{
		specs: []shared.HygieneCheckSpec{
			{
				ID:                  "dup-payees",
				Service:             "svc-write",
				Kind:                "records",
				Label:               "Duplicate payees",
				Description:         "Find similar payees.",
				CanApply:            true,
				DefaultEverySeconds: 3600,
				Rules: []shared.HygieneRuleField{
					{Key: "threshold", Label: "Threshold", Type: shared.HygieneRuleTypeInt, Default: 85},
					{Key: "ignore", Label: "Ignore list", Type: shared.HygieneRuleTypeStringSlice},
				},
			},
			{
				ID:          "manual-only",
				Service:     "svc-write",
				Kind:        "records",
				Label:       "Manual only check",
				CanApply:    true,
			},
		},
		applyRes: shared.HygieneApplyResult{Applied: true, Message: "Merged payees", ModifiedIDs: []string{"p1"}},
	}
	roConn := &fakeHygieneConnector{
		specs: []shared.HygieneCheckSpec{
			{
				ID:          "dup-contacts",
				Service:     "svc-ro",
				Kind:        "people",
				Label:       "Duplicate contacts",
				Description: "Detection only.",
				CanApply:    false,
			},
		},
		applyErr: connectors.ErrHygieneReadOnly,
	}
	host := &fakeAdminHost{blocked: map[string]bool{"svc-blocked": true}}
	h := &Handlers{
		Host:          host,
		Hygiene:       store,
		SyncJobs:      jobStore,
		SyncSchedules: schedStore,
		Connectors: map[string]connectors.ServiceConnector{
			"svc-write":   applyConn,
			"svc-ro":      roConn,
			"svc-plain":   fakeBasicConnector{},
			"svc-blocked": &fakeHygieneConnector{specs: []shared.HygieneCheckSpec{{ID: "blocked-chk", Service: "svc-blocked", Kind: "records", Label: "Blocked", CanApply: true}}},
		},
	}
	return h, host, applyConn, roConn
}

func hygieneReq(method, path, body string) *http.Request {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	return r
}

func TestHandleAdminHygiene_DisabledStoreReturns503(t *testing.T) {
	disabled, err := hygiene.OpenStore(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []*hygiene.Store{nil, disabled} {
		h := &Handlers{Hygiene: store, Connectors: map[string]connectors.ServiceConnector{}}
		paths := []struct{ method, path string }{
			{http.MethodGet, "/v1/admin/hygiene/checks"},
			{http.MethodPut, "/v1/admin/hygiene/checks/s/c"},
			{http.MethodPost, "/v1/admin/hygiene/checks/s/c/run"},
			{http.MethodGet, "/v1/admin/hygiene/opportunities"},
			{http.MethodPost, "/v1/admin/hygiene/opportunities/approve"},
			{http.MethodPost, "/v1/admin/hygiene/opportunities/id1/approve"},
			{http.MethodPost, "/v1/admin/hygiene/opportunities/id1/dismiss"},
		}
		for _, p := range paths {
			w := httptest.NewRecorder()
			h.HandleAdminHygiene(w, hygieneReq(p.method, p.path, `{}`))
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s %s = %d, want 503", p.method, p.path, w.Code)
			}
		}
	}
}

func TestHandleAdminHygiene_ListChecks(t *testing.T) {
	h, _, applyConn, _ := newHygieneTestHandlers(t)

	_, err := h.Hygiene.SyncCheckOpportunities("svc-write", "dup-payees", "records", []shared.CleanupOpportunity{
		{Fingerprint: "fp1", Summary: "Dup 1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/checks", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Checks []HygieneCheckView `json:"checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// Blocked service is excluded, plain connector is skipped; 3 declared checks remain.
	if len(resp.Checks) != 3 {
		t.Fatalf("checks = %d, want 3: %+v", len(resp.Checks), resp.Checks)
	}
	if resp.Checks[0].Service != "svc-ro" || resp.Checks[0].CanApply != false || resp.Checks[0].Enabled != false {
		t.Fatalf("checks[0] = %+v", resp.Checks[0])
	}
	if resp.Checks[1].Service != "svc-write" || resp.Checks[1].CheckID != "dup-payees" {
		t.Fatalf("checks[1] = %+v", resp.Checks[1])
	}
	if resp.Checks[1].PendingCount != 1 || resp.Checks[1].Enabled != false || resp.Checks[1].DefaultEverySeconds != 3600 {
		t.Fatalf("checks[1] = %+v", resp.Checks[1])
	}
	if resp.Checks[1].RuleValues["threshold"] != float64(85) && resp.Checks[1].RuleValues["threshold"] != 85 {
		t.Fatalf("expected default rule value populated: %+v", resp.Checks[1].RuleValues)
	}
	// Defaults must stay disabled with zero schedules seeded.
	if len(h.SyncSchedules.List()) != 0 {
		t.Fatalf("defaults must not arm schedules: %+v", h.SyncSchedules.List())
	}

	emptyH := &Handlers{Host: &fakeAdminHost{}, Hygiene: h.Hygiene, Connectors: map[string]connectors.ServiceConnector{}}
	w = httptest.NewRecorder()
	emptyH.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/checks", ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"checks":[]`) {
		t.Fatalf("empty checks = %d %s", w.Code, w.Body.String())
	}
	_ = applyConn
}

func TestHandleAdminHygiene_UpdateCheckAndScheduleArming(t *testing.T) {
	h, host, _, _ := newHygieneTestHandlers(t)

	ranAt := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	if _, err := h.Hygiene.RecordCheckRun("svc-write", "dup-payees", ranAt, "", "job-7"); err != nil {
		t.Fatal(err)
	}

	// 1. Enable with every_seconds=7200 -> saves config AND arms hygiene_check schedule row.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees",
		`{"enabled":true,"rules":{"threshold":90,"ignore":["Cash"]},"every_seconds":7200}`))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Check  HygieneCheckView `json:"check"`
		Status string           `json:"status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "saved" || !resp.Check.Enabled || resp.Check.EverySeconds != 7200 || resp.Check.LastJobID != "job-7" {
		t.Fatalf("unexpected update response: %+v", resp)
	}
	if len(host.audits) != 1 || host.audits[0].action != "hygiene.check.update" || host.audits[0].target != "svc-write/dup-payees" || host.audits[0].kind != "records" {
		t.Fatalf("audit calls = %+v", host.audits)
	}
	sc, ok := h.SyncSchedules.GetByKey("records", syncjobs.SyncJobTypeHygieneCheck, "svc-write", "dup-payees")
	if !ok || !sc.Enabled || sc.EverySeconds != 7200 || sc.JobType != syncjobs.SyncJobTypeHygieneCheck {
		t.Fatalf("armed schedule = (%+v,%v)", sc, ok)
	}

	// 2. Update cadence -> updates schedule interval in place.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees",
		`{"enabled":true,"every_seconds":1800}`))
	if w.Code != http.StatusOK {
		t.Fatalf("cadence update = %d %s", w.Code, w.Body.String())
	}
	sc, ok = h.SyncSchedules.GetByKey("records", syncjobs.SyncJobTypeHygieneCheck, "svc-write", "dup-payees")
	if !ok || !sc.Enabled || sc.EverySeconds != 1800 {
		t.Fatalf("updated schedule = (%+v,%v)", sc, ok)
	}

	// 3. Setting every_seconds=0 disarms/removes schedule row.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees",
		`{"enabled":true,"every_seconds":0}`))
	if w.Code != http.StatusOK {
		t.Fatalf("manual-only update = %d %s", w.Code, w.Body.String())
	}
	if _, ok := h.SyncSchedules.GetByKey("records", syncjobs.SyncJobTypeHygieneCheck, "svc-write", "dup-payees"); ok {
		t.Fatal("every_seconds=0 must disarm schedule")
	}

	// 4. Explicit every_seconds=0 stays manual-only when omitted; passing every_seconds=3600 re-arms, then disable removes it.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("re-enable omitting cadence = %d %s", w.Code, w.Body.String())
	}
	if _, ok := h.SyncSchedules.GetByKey("records", syncjobs.SyncJobTypeHygieneCheck, "svc-write", "dup-payees"); ok {
		t.Fatal("saved every_seconds=0 must remain manual-only when omitted")
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"every_seconds":3600}`))
	if w.Code != http.StatusOK {
		t.Fatalf("re-enable with 3600 = %d %s", w.Code, w.Body.String())
	}
	if _, ok := h.SyncSchedules.GetByKey("records", syncjobs.SyncJobTypeHygieneCheck, "svc-write", "dup-payees"); !ok {
		t.Fatal("expected schedule armed with 3600 cadence")
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":false}`))
	if w.Code != http.StatusOK {
		t.Fatalf("disable = %d %s", w.Code, w.Body.String())
	}
	if _, ok := h.SyncSchedules.GetByKey("records", syncjobs.SyncJobTypeHygieneCheck, "svc-write", "dup-payees"); ok {
		t.Fatal("disabling check must remove schedule")
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Check.Enabled || resp.Check.RuleValues["threshold"] != float64(90) && resp.Check.RuleValues["threshold"] != 90 {
		t.Fatalf("disable should preserve rules: %+v", resp.Check)
	}
	if resp.Check.EverySeconds != 3600 {
		t.Fatalf("disable should preserve cadence in config, got %d", resp.Check.EverySeconds)
	}

	// 5. Manual-only check enabled with default 0 does NOT create a schedule row.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/manual-only", `{"enabled":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("manual-only enable = %d %s", w.Code, w.Body.String())
	}
	if len(h.SyncSchedules.List()) != 0 {
		t.Fatalf("manual-only check must not arm a schedule: %+v", h.SyncSchedules.List())
	}

	// Error cases: unknown check -> 404, blocked -> 403, bad input -> 400, oversized -> 413.
	bad := []struct {
		name   string
		path   string
		body   string
		status int
	}{
		{"unknown check", "/v1/admin/hygiene/checks/svc-write/nope", `{"enabled":true}`, http.StatusNotFound},
		{"blocked service", "/v1/admin/hygiene/checks/svc-blocked/blocked-chk", `{"enabled":true}`, http.StatusForbidden},
		{"invalid json", "/v1/admin/hygiene/checks/svc-write/dup-payees", `{bad`, http.StatusBadRequest},
		{"empty body", "/v1/admin/hygiene/checks/svc-write/dup-payees", ``, http.StatusBadRequest},
		{"unknown json field", "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"secret":"x"}`, http.StatusBadRequest},
		{"unknown rule key", "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"rules":{"bogus":1}}`, http.StatusBadRequest},
		{"bad rule type", "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"rules":{"threshold":"high"}}`, http.StatusBadRequest},
		{"negative cadence", "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"every_seconds":-1}`, http.StatusBadRequest},
		{"whitespace service", "/v1/admin/hygiene/checks/%20/dup-payees", `{"enabled":true}`, http.StatusBadRequest},
		{"wrong method", "/v1/admin/hygiene/checks/svc-write/dup-payees", ``, http.StatusMethodNotAllowed},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			method := http.MethodPut
			if tc.name == "wrong method" {
				method = http.MethodGet
			}
			w := httptest.NewRecorder()
			h.HandleAdminHygiene(w, hygieneReq(method, tc.path, tc.body))
			if w.Code != tc.status {
				t.Fatalf("%s = %d, want %d; body=%s", tc.name, w.Code, tc.status, w.Body.String())
			}
		})
	}

	big := bytes.Repeat([]byte("a"), int(shared.MaxAdminBodyBytes)+1024)
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, httptest.NewRequest(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", bytes.NewReader(big)))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", w.Code)
	}
}

func TestHandleAdminHygiene_RunCheckQueuesIdempotentJobAnd503WhenDisabled(t *testing.T) {
	h, host, applyConn, _ := newHygieneTestHandlers(t)

	// Disabled check cannot run -> 400.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("disabled run = %d, want 400", w.Code)
	}

	// Enable check.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"rules":{"threshold":80}}`))
	if w.Code != http.StatusOK {
		t.Fatalf("enable = %d %s", w.Code, w.Body.String())
	}

	// Disabled sync queue -> 503.
	disabledJobs, _ := syncjobs.OpenJobStore(nil, "")
	savedJobs := h.SyncJobs
	h.SyncJobs = disabledJobs
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled queue run = %d, want 503; body=%s", w.Code, w.Body.String())
	}
	h.SyncJobs = savedJobs

	// Queued run returns job record, does NOT call DetectHygiene inline, and is idempotent.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("run status = %d body=%s", w.Code, w.Body.String())
	}
	var runRes HygieneRunResult
	if err := json.Unmarshal(w.Body.Bytes(), &runRes); err != nil {
		t.Fatal(err)
	}
	if applyConn.detectCalled != 0 {
		t.Fatalf("HTTP /run must enqueue rather than call DetectHygiene synchronously, called=%d", applyConn.detectCalled)
	}
	if runRes.Status != "queued" || runRes.JobID == "" || runRes.ID != runRes.JobID || runRes.Job == nil ||
		runRes.JobType != syncjobs.SyncJobTypeHygieneCheck || runRes.State != syncjobs.SyncJobQueued ||
		runRes.Config.LastJobID != runRes.JobID {
		t.Fatalf("runRes = %+v", runRes)
	}
	firstID := runRes.JobID
	foundAudit := false
	for _, a := range host.audits {
		if a.action == "hygiene.check.run" && a.target == "svc-write/dup-payees" && a.kind == "records" {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("missing hygiene.check.run audit row: %+v", host.audits)
	}

	// Repeat /run while queued is idempotent (same job ID, no duplicate row).
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("repeat run = %d %s", w.Code, w.Body.String())
	}
	var runRes2 HygieneRunResult
	_ = json.Unmarshal(w.Body.Bytes(), &runRes2)
	if runRes2.JobID != firstID || len(h.SyncJobs.List(syncjobs.SyncFilter{})) != 1 {
		t.Fatalf("repeat /run duplicated job: %s vs %s (total=%d)", runRes2.JobID, firstID, len(h.SyncJobs.List(syncjobs.SyncFilter{})))
	}

	// Error cases: unknown check -> 404, blocked -> 403, bad JSON -> 400, wrong method -> 405.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/missing/run", `{}`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing run = %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-blocked/blocked-chk/run", `{}`))
	if w.Code != http.StatusForbidden {
		t.Fatalf("blocked run = %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{bad`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad json run = %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", ""))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET run = %d", w.Code)
	}
}

func TestHandleAdminHygiene_ListOpportunities(t *testing.T) {
	h, _, _, _ := newHygieneTestHandlers(t)
	_, err := h.Hygiene.SyncCheckOpportunities("svc-write", "dup-payees", "records", []shared.CleanupOpportunity{
		{Fingerprint: "fp1", Summary: "One"},
		{Fingerprint: "fp2", Summary: "Two"},
	})
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities?service=svc-write&kind=records&check_id=dup-payees&status=pending", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Opportunities []shared.CleanupOpportunity `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Opportunities) != 2 {
		t.Fatalf("opportunities = %d, want 2", len(resp.Opportunities))
	}

	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities?status=bogus", ""))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid status = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities", ""))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST opportunities = %d, want 405", w.Code)
	}
}

func approveBody(rev string) string {
	raw, _ := json.Marshal(HygieneApproveRequest{Revision: rev})
	return string(raw)
}

func TestHandleAdminHygiene_ApproveAndDismissOpportunities(t *testing.T) {
	h, host, applyConn, roConn := newHygieneTestHandlers(t)

	writeOpp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-w", Summary: "Merge payees",
	})
	if err != nil {
		t.Fatal(err)
	}
	roOpp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-ro", Kind: "people", CheckID: "dup-contacts", Fingerprint: "fp-ro", Summary: "Dup contacts",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 0. Missing revision -> 400 with zero jobs enqueued.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/approve", `{}`))
	if w.Code != http.StatusBadRequest || len(h.SyncJobs.List(syncjobs.SyncFilter{})) != 0 {
		t.Fatalf("missing revision approve = %d jobs=%d", w.Code, len(h.SyncJobs.List(syncjobs.SyncFilter{})))
	}

	// 1. Read-only check approval -> 400 with clear message, zero jobs enqueued, stays pending.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/approve", approveBody(roOpp.Revision)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), connectors.ErrHygieneReadOnly.Error()) {
		t.Fatalf("read-only approve = %d %s", w.Code, w.Body.String())
	}
	if roConn.applyCalled != 0 || len(h.SyncJobs.List(syncjobs.SyncFilter{})) != 0 {
		t.Fatalf("read-only approve must not enqueue or apply")
	}
	if cur, ok := h.Hygiene.GetOpportunity(roOpp.ID); !ok || cur.Status != shared.HygieneStatusPending {
		t.Fatalf("read-only opp status changed: %+v", cur)
	}

	// 2. Disabled sync queue -> 503 without transitioning opportunity to applying.
	disabledJobs, _ := syncjobs.OpenJobStore(nil, "")
	savedJobs := h.SyncJobs
	h.SyncJobs = disabledJobs
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/approve", approveBody(writeOpp.Revision)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled queue approve = %d, want 503; body=%s", w.Code, w.Body.String())
	}
	if cur, _ := h.Hygiene.GetOpportunity(writeOpp.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("disabled queue approve mutated status: %+v", cur)
	}
	h.SyncJobs = savedJobs

	// 3. Writable check approval -> transitions status to applying, enqueues hygiene_apply job (opp:<id>), audits.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/approve", approveBody(writeOpp.Revision)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body.String())
	}
	if applyConn.applyCalled != 0 {
		t.Fatalf("HTTP /approve must enqueue rather than call ApplyHygiene inline, called=%d", applyConn.applyCalled)
	}
	var appResp HygieneApproveResult
	if err := json.Unmarshal(w.Body.Bytes(), &appResp); err != nil {
		t.Fatal(err)
	}
	if appResp.Status != "queued" || appResp.Opportunity.Status != shared.HygieneStatusApplying ||
		appResp.Job == nil || appResp.Job.JobType != syncjobs.SyncJobTypeHygieneApply ||
		!strings.HasSuffix(appResp.Job.IdempotencyKey, "opp:"+writeOpp.ID) {
		t.Fatalf("approve resp = %+v", appResp)
	}

	// Re-approaching already-applying opportunity -> 409 Conflict.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/approve", approveBody(writeOpp.Revision)))
	if w.Code != http.StatusConflict {
		t.Fatalf("re-approve applying = %d, want 409", w.Code)
	}
	// Dismissing an applying opportunity -> 400.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/dismiss", `{}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("dismiss applying = %d, want 400", w.Code)
	}

	// 4. Dry-run approve queues dry_run job without transitioning status to applying.
	dryOpp, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-dry", Summary: "Dry",
	})
	dryBody, _ := json.Marshal(HygieneApproveRequest{Revision: dryOpp.Revision, DryRun: true})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+dryOpp.ID+"/approve", string(dryBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("dry-run approve = %d %s", w.Code, w.Body.String())
	}
	var dryResp HygieneApproveResult
	_ = json.Unmarshal(w.Body.Bytes(), &dryResp)
	if dryResp.Opportunity.Status != shared.HygieneStatusPending || dryResp.Job == nil ||
		!strings.HasSuffix(dryResp.Job.IdempotencyKey, "opp:"+dryOpp.ID+":dry_run") {
		t.Fatalf("dry-run approve resp = %+v", dryResp)
	}

	// 5. Dismissing the read-only opportunity succeeds (even when queue disabled!), persists dismissed, and audits.
	h.SyncJobs = disabledJobs
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/dismiss", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss (disabled queue) = %d %s", w.Code, w.Body.String())
	}
	h.SyncJobs = savedJobs
	var disResp struct {
		Opportunity shared.CleanupOpportunity `json:"opportunity"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &disResp); err != nil {
		t.Fatal(err)
	}
	if disResp.Opportunity.Status != shared.HygieneStatusDismissed {
		t.Fatalf("dismissed status = %+v", disResp.Opportunity)
	}
	// Approving a dismissed opportunity returns 409 Conflict.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/approve", approveBody(roOpp.Revision)))
	if w.Code != http.StatusConflict {
		t.Fatalf("approve dismissed = %d, want 409", w.Code)
	}
	// Idempotent dismiss returns 200.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/dismiss", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("idempotent dismiss = %d, want 200", w.Code)
	}
	if len(host.audits) != 4 {
		t.Fatalf("expected 4 audit records (approve + dry-run approve + dismiss + idempotent dismiss), got %+v", host.audits)
	}

	// 6. Unknown opp (404), missing check (404), blocked (403).
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/missing/approve", approveBody("rev")))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing opp approve = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/missing/dismiss", `{}`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing opp dismiss = %d, want 404", w.Code)
	}

	orphan, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "gone-svc", Kind: "records", CheckID: "gone-chk", Fingerprint: "fp-gone", Summary: "Orphan",
	})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+orphan.ID+"/approve", approveBody(orphan.Revision)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing check approve = %d, want 404", w.Code)
	}

	blockedOpp, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-blocked", Kind: "records", CheckID: "blocked-chk", Fingerprint: "fp-blk", Summary: "Blocked",
	})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+blockedOpp.ID+"/approve", approveBody(blockedOpp.Revision)))
	if w.Code != http.StatusForbidden {
		t.Fatalf("blocked opp approve = %d, want 403", w.Code)
	}

	// 7. Failed opportunity can be re-approved cleanly.
	failOpp, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-failed", Summary: "Retry failed",
	})
	_, _ = h.Hygiene.MarkOpportunityFailed(failOpp.ID, "upstream 500")
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+failOpp.ID+"/approve", approveBody(failOpp.Revision)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve failed opp = %d %s", w.Code, w.Body.String())
	}
	if cur, _ := h.Hygiene.GetOpportunity(failOpp.ID); cur.Status != shared.HygieneStatusApplying {
		t.Fatalf("failed opp after re-approve = %+v", cur)
	}
}

func TestHandleAdminHygiene_BatchApprove(t *testing.T) {
	h, host, _, _ := newHygieneTestHandlers(t)

	opp1, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-b1", Summary: "Batch 1",
	})
	opp2, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-b2", Summary: "Batch 2",
	})
	oppRO, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-ro", Kind: "people", CheckID: "dup-contacts", Fingerprint: "fp-bro", Summary: "RO batch",
	})

	// Empty ids -> 400; wrong method -> 405; disabled queue -> 503.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", `{"ids":[]}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty batch = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities/approve", ""))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET batch = %d, want 405", w.Code)
	}
	disabledJobs, _ := syncjobs.OpenJobStore(nil, "")
	savedJobs := h.SyncJobs
	h.SyncJobs = disabledJobs
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/approve",
		`{"ids":["`+opp1.ID+`"],"revisions":{"`+opp1.ID+`":"`+opp1.Revision+`"}}`))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled queue batch = %d, want 503", w.Code)
	}
	h.SyncJobs = savedJobs

	// Finding 2: IDs-only one-item batch without revisions must NOT approve or enqueue.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/approve",
		`{"ids":["`+opp1.ID+`"]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("IDs-only 1-item batch = %d %s", w.Code, w.Body.String())
	}
	var idsOnlyRes HygieneBatchApproveResult
	if err := json.Unmarshal(w.Body.Bytes(), &idsOnlyRes); err != nil {
		t.Fatal(err)
	}
	if len(idsOnlyRes.Approved) != 0 || len(idsOnlyRes.Failed) != 1 ||
		idsOnlyRes.Failed[0].StatusCode != http.StatusBadRequest ||
		!strings.Contains(idsOnlyRes.Failed[0].Error, hygiene.ErrRevisionRequired.Error()) {
		t.Fatalf("IDs-only 1-item batch result = %+v, want 0 approved and 1 missing-revision 400", idsOnlyRes)
	}
	if len(h.SyncJobs.List(syncjobs.SyncFilter{})) != 0 {
		t.Fatalf("IDs-only batch created jobs: %+v", h.SyncJobs.List(syncjobs.SyncFilter{}))
	}
	if cur1, _ := h.Hygiene.GetOpportunity(opp1.ID); cur1.Status != shared.HygieneStatusPending {
		t.Fatalf("IDs-only batch mutated opp1: %+v", cur1)
	}

	// Mixed batch with explicit revisions: opp1 & opp2 approved, oppRO & missing fail with clear per-item errors.
	body, _ := json.Marshal(HygieneBatchApproveRequest{
		IDs: []string{opp1.ID, oppRO.ID, "missing-id", opp2.ID, opp1.ID},
		Revisions: map[string]string{
			opp1.ID:     opp1.Revision,
			oppRO.ID:    oppRO.Revision,
			"missing-id": "rev-any",
			opp2.ID:     opp2.Revision,
		},
	})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", string(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("batch approve = %d %s", w.Code, w.Body.String())
	}
	var res HygieneBatchApproveResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Approved) != 2 || len(res.Failed) != 2 {
		t.Fatalf("batch result = %+v, want 2 approved and 2 failed", res)
	}
	for _, item := range res.Approved {
		if item.Job == nil || item.Job.JobType != syncjobs.SyncJobTypeHygieneApply || item.Opportunity.Status != shared.HygieneStatusApplying {
			t.Fatalf("approved item = %+v", item)
		}
	}
	for _, item := range res.Failed {
		if item.ID == oppRO.ID && (item.StatusCode != http.StatusBadRequest || !strings.Contains(item.Error, connectors.ErrHygieneReadOnly.Error())) {
			t.Fatalf("RO batch failure = %+v", item)
		}
		if item.ID == "missing-id" && item.StatusCode != http.StatusNotFound {
			t.Fatalf("missing batch failure = %+v", item)
		}
	}
	// oppRO stayed pending; opp1 and opp2 each enqueued one hygiene_apply job.
	if cur, _ := h.Hygiene.GetOpportunity(oppRO.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("RO opp mutated: %+v", cur)
	}
	if len(h.SyncJobs.List(syncjobs.SyncFilter{JobType: syncjobs.SyncJobTypeHygieneApply})) != 2 {
		t.Fatalf("expected 2 hygiene_apply jobs")
	}
	if len(host.audits) != 2 {
		t.Fatalf("expected 2 approve audits, got %+v", host.audits)
	}

	// Finding 2: mixed batch with missing revision + stale revision + valid item -> ONLY valid item queues.
	oppValid, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-b3", Summary: "Batch valid",
	})
	oppStale, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-b4", Summary: "Batch stale",
	})
	oppMissingRev, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-b5", Summary: "Batch missing rev",
	})
	jobsBefore := len(h.SyncJobs.List(syncjobs.SyncFilter{JobType: syncjobs.SyncJobTypeHygieneApply}))
	revBody, _ := json.Marshal(HygieneBatchApproveRequest{
		IDs: []string{oppValid.ID, oppMissingRev.ID, oppStale.ID},
		Revisions: map[string]string{
			oppValid.ID: oppValid.Revision,
			oppStale.ID: "stale-wrong-rev",
			// oppMissingRev intentionally omitted!
		},
	})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", string(revBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("mixed revision batch = %d %s", w.Code, w.Body.String())
	}
	var revRes HygieneBatchApproveResult
	_ = json.Unmarshal(w.Body.Bytes(), &revRes)
	if len(revRes.Approved) != 1 || revRes.Approved[0].ID != oppValid.ID || len(revRes.Failed) != 2 {
		t.Fatalf("batch revision result = %+v", revRes)
	}
	for _, f := range revRes.Failed {
		if f.ID == oppMissingRev.ID && f.StatusCode != http.StatusBadRequest {
			t.Fatalf("missing rev item = %+v, want 400", f)
		}
		if f.ID == oppStale.ID && f.StatusCode != http.StatusConflict {
			t.Fatalf("stale rev item = %+v, want 409", f)
		}
	}
	if got := len(h.SyncJobs.List(syncjobs.SyncFilter{JobType: syncjobs.SyncJobTypeHygieneApply})); got != jobsBefore+1 {
		t.Fatalf("expected exactly 1 new hygiene_apply job, got %d (was %d)", got, jobsBefore)
	}
	if cur, _ := h.Hygiene.GetOpportunity(oppStale.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("stale opp mutated: %+v", cur)
	}
	if cur, _ := h.Hygiene.GetOpportunity(oppMissingRev.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("missing-rev opp mutated: %+v", cur)
	}
}

// Finding 4 regression (admin layer): orphaned applying opportunities (claimed
// with no active apply job) can be approved or dismissed cleanly.
func TestHandleAdminHygiene_OrphanedApplyingCanBeApprovedOrDismissed(t *testing.T) {
	h, _, _, _ := newHygieneTestHandlers(t)

	orphanApprove, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-orph-1", Summary: "Orphan approve",
	})
	_, _ = h.Hygiene.ClaimOpportunityApplying(orphanApprove.ID, orphanApprove.Revision)

	orphanDismiss, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-orph-2", Summary: "Orphan dismiss",
	})
	_, _ = h.Hygiene.ClaimOpportunityApplying(orphanDismiss.ID, orphanDismiss.Revision)

	// Approving an orphaned applying row recovers it and queues a fresh apply job.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+orphanApprove.ID+"/approve", approveBody(orphanApprove.Revision)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve orphaned applying = %d %s", w.Code, w.Body.String())
	}
	rev, jobID, ok := h.Hygiene.GetOpportunityApproval(orphanApprove.ID)
	if !ok || rev != orphanApprove.Revision || jobID == "" {
		t.Fatalf("approved orphan metadata = (%q,%q,%v)", rev, jobID, ok)
	}

	// Dismissing an orphaned applying row recovers it and marks it dismissed.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+orphanDismiss.ID+"/dismiss", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss orphaned applying = %d %s", w.Code, w.Body.String())
	}
	if cur, _ := h.Hygiene.GetOpportunity(orphanDismiss.ID); cur.Status != shared.HygieneStatusDismissed {
		t.Fatalf("dismissed orphan = %+v", cur)
	}
}

func TestHandleAdminSync_RejectsGenericHygieneApplyEnqueue(t *testing.T) {
	h, _, _, _ := newHygieneTestHandlers(t)
	opp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees",
		Fingerprint: "fp-sync-bypass", Summary: "Pending opp",
	})
	if err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(SyncEnqueueRequest{
		Kind:      "records",
		JobType:   syncjobs.SyncJobTypeHygieneApply,
		Service:   "svc-write",
		EntityKey: "opp:" + opp.ID,
		Payload:   map[string]any{"opportunity_id": opp.ID, "revision": opp.Revision},
	})
	w := httptest.NewRecorder()
	h.HandleAdminSync(w, hygieneReq(http.MethodPost, "/v1/admin/sync", string(body)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST /v1/admin/sync hygiene_apply = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if got := len(h.SyncJobs.List(syncjobs.SyncFilter{})); got != 0 {
		t.Fatalf("generic sync enqueue created %d jobs, want 0", got)
	}
}

func TestHandleAdminHygiene_ApproveSurvivorSwapReturns409ZeroEnqueues(t *testing.T) {
	h, _, applyConn, _ := newHygieneTestHandlers(t)
	applyConn.detected = []shared.CleanupOpportunity{
		{
			Summary:       "Duplicate payees",
			Reason:        "normalized name match",
			Items:         []shared.HygieneItemRef{{ID: "A", Label: "Alpha"}, {ID: "B", Label: "Beta"}},
			ActionLabel:   "Merge B into A",
			ActionPayload: map[string]any{"keeper_id": "A", "merge_ids": []string{"B"}},
		},
	}

	// Enable and queue check -> execute via worker -> list opportunity ("Merge B into A").
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("enable = %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("run 1 = %d %s", w.Code, w.Body.String())
	}
	runQueuedJobs(t, h)

	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities", ""))
	var list1 struct {
		Opportunities []shared.CleanupOpportunity `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list1); err != nil || len(list1.Opportunities) != 1 {
		t.Fatalf("list1 = %+v err=%v", list1, err)
	}
	reviewed := list1.Opportunities[0]
	if reviewed.Revision == "" || reviewed.ActionPayload["keeper_id"] != "A" {
		t.Fatalf("reviewed opp = %+v", reviewed)
	}

	// Rerun swaps survivor to B ("Merge A into B") with same stable fingerprint/ID.
	applyConn.detected = []shared.CleanupOpportunity{
		{
			Summary:       "Duplicate payees",
			Reason:        "normalized name match",
			Items:         []shared.HygieneItemRef{{ID: "A", Label: "Alpha"}, {ID: "B", Label: "Beta"}},
			ActionLabel:   "Merge A into B",
			ActionPayload: map[string]any{"keeper_id": "B", "merge_ids": []string{"A"}},
		},
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("run 2 = %d %s", w.Code, w.Body.String())
	}
	runQueuedJobs(t, h)

	// Stale revision -> 409 Conflict, ZERO jobs enqueued, ZERO provider writes!
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+reviewed.ID+"/approve", approveBody(reviewed.Revision)))
	if w.Code != http.StatusConflict {
		t.Fatalf("stale approve = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if applyConn.applyCalled != 0 || len(h.SyncJobs.List(syncjobs.SyncFilter{JobType: syncjobs.SyncJobTypeHygieneApply})) != 0 {
		t.Fatalf("expected zero enqueues/writes on revision mismatch")
	}

	// Admin refreshes list, reviews "Merge A into B" with fresh revision, approves -> worker applies with keeper_id=B.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities", ""))
	var list2 struct {
		Opportunities []shared.CleanupOpportunity `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list2); err != nil || len(list2.Opportunities) != 1 {
		t.Fatalf("list2 = %+v err=%v", list2, err)
	}
	fresh := list2.Opportunities[0]
	if fresh.ID != reviewed.ID || fresh.Fingerprint != reviewed.Fingerprint || fresh.Revision == reviewed.Revision || fresh.ActionPayload["keeper_id"] != "B" {
		t.Fatalf("fresh opp = %+v (reviewed=%+v)", fresh, reviewed)
	}

	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+fresh.ID+"/approve", approveBody(fresh.Revision)))
	if w.Code != http.StatusOK {
		t.Fatalf("fresh approve = %d body=%s", w.Code, w.Body.String())
	}
	runQueuedJobs(t, h)
	if applyConn.applyCalled != 1 || applyConn.lastApplied.ActionPayload["keeper_id"] != "B" {
		t.Fatalf("expected 1 provider write with keeper_id=B: calls=%d opp=%+v", applyConn.applyCalled, applyConn.lastApplied)
	}
}

func runQueuedJobs(t *testing.T, h *Handlers) {
	t.Helper()
	run := &syncjobs.Runners{
		Host:       noopSyncHost{},
		Connectors: h.Connectors,
		Jobs:       h.SyncJobs,
		Hygiene:    h.Hygiene,
	}
	reg := syncjobs.NewRunnerRegistry()
	run.Register(reg)
	w := syncjobs.NewSyncWorker(h.SyncJobs, reg, syncjobs.SyncWorkerOptions{Workers: 1})
	for w.RunOnce(context.Background(), "test") {
	}
}

type noopSyncHost struct{}

func (noopSyncHost) OwnerGrants() shared.GrantMap                           { return nil }
func (noopSyncHost) ServiceBlocked(string) bool                             { return false }
func (noopSyncHost) SyncGroup(string) (string, []string)                    { return "", nil }
func (noopSyncHost) SyncDeletePolicy(string) (string, string)                { return shared.SyncDeletePolicyManual, "" }
func (noopSyncHost) InvalidateLibraryKind(string)                           {}
func (noopSyncHost) InvalidateService(string)                               {}
func (noopSyncHost) AuditSyncAction(string, string, string, bool)           {}

func TestHandleAdminHygiene_UnknownPathsAndMethods(t *testing.T) {
	h, _, _, _ := newHygieneTestHandlers(t)

	cases := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/v1/admin/hygiene/unknown", http.StatusNotFound},
		{http.MethodGet, "/v1/admin/hygiene/checks/svc/chk/extra", http.StatusNotFound},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/id1/unknown", http.StatusNotFound},
		{http.MethodPost, "/v1/admin/hygiene/checks", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/admin/hygiene/checks/svc/chk", http.StatusMethodNotAllowed},
		{http.MethodPut, "/v1/admin/hygiene/checks/svc/chk/run", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/v1/admin/hygiene/opportunities", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/admin/hygiene/opportunities/approve", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/admin/hygiene/opportunities/id1/approve", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/admin/hygiene/opportunities/id1/dismiss", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/%20/approve", http.StatusBadRequest},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/%20/dismiss", http.StatusBadRequest},
		{http.MethodPost, "/v1/admin/hygiene/checks/%20/chk/run", http.StatusBadRequest},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		h.HandleAdminHygiene(w, hygieneReq(tc.method, tc.path, ""))
		if w.Code != tc.want {
			t.Errorf("%s %s = %d, want %d; body=%s", tc.method, tc.path, w.Code, tc.want, w.Body.String())
		}
	}

	// Nil Host fails open on isServiceBlocked / logInfo / logWarn / auditAdminAction.
	nh, _, _, _ := newHygieneTestHandlers(t)
	nh.Host = nil
	w := httptest.NewRecorder()
	nh.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"every_seconds":60}`))
	if w.Code != http.StatusOK {
		t.Fatalf("nil Host PUT = %d", w.Code)
	}
	// Closed hygiene store fails open on read (404) and fails closed on disabled store (503).
	oppClosed, _ := nh.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-cls", Summary: "Closed",
	})
	_ = nh.Hygiene.Close()
	w = httptest.NewRecorder()
	nh.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+oppClosed.ID+"/approve", approveBody(oppClosed.Revision)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("closed store approve = %d, want 404; body=%s", w.Code, w.Body.String())
	}
	_ = errors.New
}

type fakeHygieneDryConnector struct {
	*fakeHygieneConnector
}

func (f *fakeHygieneDryConnector) DryRunHygiene(_ context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	return shared.HygieneApplyResult{Applied: false, Message: "dry ok"}, nil
}

var _ connectors.HygieneDryRunner = (*fakeHygieneDryConnector)(nil)

func TestHandleAdminHygiene_EnrichedUIReadModels(t *testing.T) {
	h, _, _, _ := newHygieneTestHandlers(t)
	// Add a dry-run capable connector and set service display names.
	h.Connectors["svc-write"] = &fakeHygieneDryConnector{fakeHygieneConnector: h.Connectors["svc-write"].(*fakeHygieneConnector)}
	host := h.Host.(*fakeAdminHost)
	h.Host = &namedAdminHost{
		fakeAdminHost: host,
		names: map[string]string{
			"svc-write": "Write Service",
			"svc-ro":    "Read-Only Service",
		},
	}

	// 1. Enable svc-write/dup-payees with daily cadence (86400) so schedule next_run_at is populated.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees",
		`{"enabled":true,"rules":{"threshold":90},"every_seconds":86400}`))
	if w.Code != http.StatusOK {
		t.Fatalf("enable = %d %s", w.Code, w.Body.String())
	}

	// Record a run job on the check and run it to completion so last_job_state is populated.
	job, err := syncjobs.EnqueueHygieneCheck(h.SyncJobs, "records", "svc-write", "dup-payees")
	if err != nil {
		t.Fatal(err)
	}
	_ = h.Hygiene.UpdateCheckLastJob("svc-write", "dup-payees", job.ID)
	runQueuedJobs(t, h)

	// Seed pending opportunities (including one for the read-only check) and run a dry-run apply on writeOpp.
	writeOpp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees",
		Fingerprint: "fp-ui-1", Summary: "Duplicate record pair",
		Reason: "exact match", Items: []shared.HygieneItemRef{{ID: "r1", Label: "Alpha"}},
		ActionLabel: "Merge pair",
	})
	if err != nil {
		t.Fatal(err)
	}
	roOpp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-ro", Kind: "people", CheckID: "dup-contacts",
		Fingerprint: "fp-ui-ro", Summary: "Read-only candidate",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := syncjobs.EnqueueHygieneApply(h.SyncJobs, "records", writeOpp, writeOpp.Revision, true); err != nil {
		t.Fatal(err)
	}
	runQueuedJobs(t, h)

	// 2. GET /v1/admin/hygiene/checks returns enriched display names, job state, next_run_at, and envelope metadata.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/checks", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("list checks = %d %s", w.Code, w.Body.String())
	}
	var checksResp struct {
		Checks               []HygieneCheckView `json:"checks"`
		SyncQueueEnabled     bool               `json:"sync_queue_enabled"`
		SyncSchedulesEnabled bool               `json:"sync_schedules_enabled"`
		PendingTotal         int                `json:"pending_total"`
		PendingByKind        map[string]int     `json:"pending_by_kind"`
		PendingByService     map[string]int     `json:"pending_by_service"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &checksResp); err != nil {
		t.Fatal(err)
	}
	if !checksResp.SyncQueueEnabled || !checksResp.SyncSchedulesEnabled || checksResp.PendingTotal != 2 {
		t.Fatalf("checks envelope = %+v", checksResp)
	}
	if checksResp.PendingByKind["records"] != 1 || checksResp.PendingByKind["people"] != 1 {
		t.Fatalf("pending_by_kind = %+v", checksResp.PendingByKind)
	}
	if checksResp.PendingByService["svc-write"] != 1 || checksResp.PendingByService["svc-ro"] != 1 {
		t.Fatalf("pending_by_service = %+v", checksResp.PendingByService)
	}
	var foundWrite, foundRO bool
	for _, c := range checksResp.Checks {
		if c.Service == "svc-write" && c.CheckID == "dup-payees" {
			foundWrite = true
			if c.ServiceName != "Write Service" || c.LastJobState != syncjobs.SyncJobSucceeded || c.NextRunAt.IsZero() {
				t.Fatalf("write check view = %+v", c)
			}
		}
		if c.Service == "svc-ro" && c.CheckID == "dup-contacts" {
			foundRO = true
			if c.ServiceName != "Read-Only Service" || c.CanApply {
				t.Fatalf("ro check view = %+v", c)
			}
		}
	}
	if !foundWrite || !foundRO {
		t.Fatalf("missing expected checks: write=%v ro=%v", foundWrite, foundRO)
	}

	// 3. GET /v1/admin/hygiene/opportunities returns declared check metadata + dry-run progress.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("list opps = %d %s", w.Code, w.Body.String())
	}
	var oppsResp struct {
		Opportunities   []HygieneOpportunityView `json:"opportunities"`
		SyncQueueEnabled bool                    `json:"sync_queue_enabled"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &oppsResp); err != nil {
		t.Fatal(err)
	}
	if !oppsResp.SyncQueueEnabled || len(oppsResp.Opportunities) != 2 {
		t.Fatalf("oppsResp = %+v", oppsResp)
	}
	for _, o := range oppsResp.Opportunities {
		switch o.ID {
		case writeOpp.ID:
			if o.ServiceName != "Write Service" || o.CheckLabel != "Duplicate payees" || !o.CanApply || o.ReadOnly || !o.SupportsDryRun || !o.HasConnectorDryRun {
				t.Fatalf("write opp view = %+v", o)
			}
			if o.DryRunState != syncjobs.SyncJobSucceeded || len(o.DryRunProgress) == 0 {
				t.Fatalf("write opp dry run state/progress = %q %s", o.DryRunState, string(o.DryRunProgress))
			}
		case roOpp.ID:
			if o.ServiceName != "Read-Only Service" || o.CheckLabel != "Duplicate contacts" || o.CanApply || !o.ReadOnly || o.SupportsDryRun {
				t.Fatalf("ro opp view = %+v", o)
			}
		default:
			t.Fatalf("unexpected opp %+v", o)
		}
	}

	// 4. Orphaned applying opportunity recovers back to pending on list.
	orphan, _ := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees",
		Fingerprint: "fp-ui-orphan", Summary: "Orphaned applying candidate",
	})
	_, _ = h.Hygiene.ClaimOpportunityApplying(orphan.ID, orphan.Revision)
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities", ""))
	var afterOrphan struct {
		Opportunities []HygieneOpportunityView `json:"opportunities"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &afterOrphan)
	recovered := false
	for _, o := range afterOrphan.Opportunities {
		if o.ID == orphan.ID && o.Status == shared.HygieneStatusPending {
			recovered = true
		}
	}
	if !recovered {
		t.Fatalf("expected orphaned applying opp to recover to pending: %+v", afterOrphan.Opportunities)
	}
}

type namedAdminHost struct {
	*fakeAdminHost
	names map[string]string
}

func (n *namedAdminHost) ServiceRow(id string) (ServiceFacts, bool) {
	f, ok := n.fakeAdminHost.ServiceRow(id)
	if name, exists := n.names[id]; exists {
		if !ok {
			return ServiceFacts{ID: id, Name: name}, true
		}
		f.Name = name
		return f, true
	}
	return f, ok
}

func TestHandleAdminHygiene_ApproveWithCanonicalNameOverride(t *testing.T) {
	h, _, conn, _ := newHygieneTestHandlers(t)
	opp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service:       "svc-write",
		Kind:          "records",
		CheckID:       "dup-payees",
		Fingerprint:   "fp-canon-name",
		Summary:       "Merge duplicate",
		ActionPayload: map[string]any{"keeper_id": "r1", "merge_ids": []string{"r2"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Oversized canonical_name is rejected with 400.
	longName := strings.Repeat("a", shared.MaxHygieneCanonicalNameLen+1)
	badBody, _ := json.Marshal(HygieneApproveRequest{Revision: opp.Revision, CanonicalName: longName})
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", string(badBody)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("oversized canonical_name = %d body=%s, want 400", w.Code, w.Body.String())
	}

	// Stale revision with canonical_name must return 409 and zero writes.
	staleBody, _ := json.Marshal(HygieneApproveRequest{Revision: "stale", CanonicalName: "Clean Name"})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", string(staleBody)))
	if w.Code != http.StatusConflict {
		t.Fatalf("stale revision = %d body=%s, want 409", w.Code, w.Body.String())
	}

	// Valid reviewed revision + canonical_name updates payload & revision atomically, worker receives override.
	okBody, _ := json.Marshal(HygieneApproveRequest{Revision: opp.Revision, CanonicalName: "Clean Name"})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", string(okBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve with canonical_name = %d body=%s", w.Code, w.Body.String())
	}
	runQueuedJobs(t, h)
	if conn.applyCalled != 1 {
		t.Fatalf("applyCalled = %d, want 1", conn.applyCalled)
	}
	if got := conn.lastApplied.ActionPayload[shared.HygieneCanonicalDisplayNameKey]; got != "Clean Name" {
		t.Fatalf("applied payload[%q] = %#v, want Clean Name", shared.HygieneCanonicalDisplayNameKey, got)
	}
}

func TestHandleAdminHygiene_SupportsCanonicalRenameAndBatchCanonicalNames(t *testing.T) {
	h, _, conn, _ := newHygieneTestHandlers(t)
	conn.specs[0].SupportsCanonicalRename = true

	// 1. GET /v1/admin/hygiene/checks exposes supports_canonical_rename.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/checks", ""))
	var checksResp struct {
		Checks []HygieneCheckView `json:"checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &checksResp); err != nil {
		t.Fatal(err)
	}
	var dupPayeesChk *HygieneCheckView
	for i := range checksResp.Checks {
		if checksResp.Checks[i].Service == "svc-write" && checksResp.Checks[i].CheckID == "dup-payees" {
			dupPayeesChk = &checksResp.Checks[i]
			break
		}
	}
	if dupPayeesChk == nil || !dupPayeesChk.SupportsCanonicalRename {
		t.Fatalf("expected supports_canonical_rename=true on svc-write/dup-payees: %+v", checksResp.Checks)
	}

	// 2. GET /v1/admin/hygiene/opportunities exposes supports_canonical_rename, default_canonical_name, and custom_canonical_name.
	opp1, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     "svc-write",
		Kind:        "records",
		CheckID:     "dup-payees",
		Fingerprint: "fp-batch-cname-1",
		Summary:     "Merge dup 1",
		Items: []shared.HygieneItemRef{
			{ID: "r1", Label: "Orig One", Extra: map[string]any{shared.HygieneCanonicalRoleKey: shared.HygieneCanonicalRoleValue}},
			{ID: "r2", Label: "Dup One", Extra: map[string]any{shared.HygieneCanonicalRoleKey: "duplicate"}},
		},
		ActionPayload: map[string]any{"keeper_id": "r1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	opp2, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     "svc-write",
		Kind:        "records",
		CheckID:     "dup-payees",
		Fingerprint: "fp-batch-cname-2",
		Summary:     "Merge dup 2",
		Items: []shared.HygieneItemRef{
			{ID: "r3", Label: "Orig Two", Extra: map[string]any{shared.HygieneCanonicalRoleKey: shared.HygieneCanonicalRoleValue}},
			{ID: "r4", Label: "Dup Two", Extra: map[string]any{shared.HygieneCanonicalRoleKey: "duplicate"}},
		},
		ActionPayload: map[string]any{"keeper_id": "r3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/opportunities?service=svc-write", ""))
	var oppResp struct {
		Opportunities []HygieneOpportunityView `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &oppResp); err != nil || len(oppResp.Opportunities) != 2 {
		t.Fatalf("oppResp = %+v err=%v", oppResp, err)
	}
	for _, o := range oppResp.Opportunities {
		if !o.SupportsCanonicalRename || o.DefaultCanonicalName == "" || o.CustomCanonicalName != "" {
			t.Fatalf("unexpected canonical metadata on opp: %+v", o)
		}
	}

	// 3. Batch approve with canonical_names overrides opp1's display name, rejects oversized on opp2.
	tooLong := strings.Repeat("x", shared.MaxHygieneCanonicalNameLen+1)
	batchReq, _ := json.Marshal(HygieneBatchApproveRequest{
		IDs:       []string{opp1.ID, opp2.ID},
		Revisions: map[string]string{opp1.ID: opp1.Revision, opp2.ID: opp2.Revision},
		CanonicalNames: map[string]string{
			opp1.ID: "Clean One",
			opp2.ID: tooLong,
		},
	})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/approve", string(batchReq)))
	if w.Code != http.StatusOK {
		t.Fatalf("batch approve = %d body=%s", w.Code, w.Body.String())
	}
	var batchRes HygieneBatchApproveResult
	if err := json.Unmarshal(w.Body.Bytes(), &batchRes); err != nil {
		t.Fatal(err)
	}
	if len(batchRes.Approved) != 1 || batchRes.Approved[0].ID != opp1.ID || len(batchRes.Failed) != 1 || batchRes.Failed[0].ID != opp2.ID {
		t.Fatalf("batchRes = %+v", batchRes)
	}
	if got := batchRes.Approved[0].Opportunity.ActionPayload[shared.HygieneCanonicalDisplayNameKey]; got != "Clean One" {
		t.Fatalf("batch approved canonical name = %#v, want Clean One", got)
	}
	if batchRes.Approved[0].Opportunity.Revision == opp1.Revision {
		t.Fatal("expected revision to update when canonical_name is supplied in batch")
	}
	runQueuedJobs(t, h)
	if conn.applyCalled != 1 || conn.lastApplied.ActionPayload[shared.HygieneCanonicalDisplayNameKey] != "Clean One" {
		t.Fatalf("worker applied = (%d, %+v)", conn.applyCalled, conn.lastApplied.ActionPayload)
	}
}

func TestHandleAdminHygiene_DryRunAuditActionDistinct(t *testing.T) {
	h, host, applyConn, _ := newHygieneTestHandlers(t)
	h.Connectors["svc-write"] = &fakeHygieneDryConnector{fakeHygieneConnector: applyConn}

	opp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     "svc-write",
		Kind:        "records",
		CheckID:     "dup-payees",
		Fingerprint: "fp-dry-audit",
		Summary:     "Merge duplicate",
		ActionLabel: "Merge duplicate",
		Items:       []shared.HygieneItemRef{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
		ActionPayload: map[string]any{
			"keeper_id": "a",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{"revision": opp.Revision, "dry_run": true})
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", string(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("dry-run approve = %d body=%s", w.Code, w.Body.String())
	}
	if len(host.audits) == 0 || host.audits[len(host.audits)-1].action != "hygiene.opportunity.dry_run" {
		t.Fatalf("audits = %+v, want hygiene.opportunity.dry_run", host.audits)
	}

	// Live approval uses hygiene.opportunity.approve.
	liveBody, _ := json.Marshal(map[string]any{"revision": opp.Revision, "dry_run": false})
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", string(liveBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("live approve = %d body=%s", w.Code, w.Body.String())
	}
	if host.audits[len(host.audits)-1].action != "hygiene.opportunity.approve" {
		t.Fatalf("live audit = %+v, want hygiene.opportunity.approve", host.audits[len(host.audits)-1])
	}
}
