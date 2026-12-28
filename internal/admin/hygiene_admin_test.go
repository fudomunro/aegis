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
func (f *fakeAdminHost) OwnerGrants() shared.GrantMap                          { return nil }
func (f *fakeAdminHost) WithSkipAccessMetrics(r *http.Request) *http.Request  { return r }
func (f *fakeAdminHost) ServiceRows() []ServiceFacts                          { return nil }
func (f *fakeAdminHost) ServiceRow(id string) (ServiceFacts, bool) {
	if f.blocked[id] {
		return ServiceFacts{ID: id, Action: "block"}, true
	}
	return ServiceFacts{}, false
}
func (f *fakeAdminHost) DataGrants() policy.DataGrants                               { return nil }
func (f *fakeAdminHost) SetDataGrants(policy.DataGrants) error                       { return nil }
func (f *fakeAdminHost) DataGrantsFormatVersion() int                               { return 3 }
func (f *fakeAdminHost) ConnectionIDForService(string) string                        { return "" }
func (f *fakeAdminHost) ConnectionSecretState(string) (string, bool, bool)           { return "", false, false }
func (f *fakeAdminHost) RequiredScopes(string) []string                             { return nil }
func (f *fakeAdminHost) ConnectionName(string) string                               { return "" }
func (f *fakeAdminHost) SetConnection(string, shared.ConnectionMetadata, shared.ConnectionUpdate) error {
	return nil
}
func (f *fakeAdminHost) SetSyncRelationship(string, shared.SyncRelationship) error { return nil }
func (f *fakeAdminHost) SetTailscaleAdminSettings(shared.TailscaleAdminUpdate) error {
	return nil
}
func (f *fakeAdminHost) RuntimeFacts() RuntimeFacts                               { return RuntimeFacts{} }
func (f *fakeAdminHost) RequireFormCSRF(http.ResponseWriter, *http.Request, url.Values) bool {
	return true
}
func (f *fakeAdminHost) IssueCSRFToken() (string, error)                 { return "tok", nil }
func (f *fakeAdminHost) RunMailIngest(context.Context, string, shared.MailIngestOptions) (shared.MailIngestResult, error) {
	return shared.MailIngestResult{}, nil
}
func (f *fakeAdminHost) InvalidateCaches()                {}
func (f *fakeAdminHost) InvalidateAllCaches()             {}
func (f *fakeAdminHost) InvalidateService(string)         {}
func (f *fakeAdminHost) InvalidateLibraryKind(string)     {}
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

type stubHygieneRunner struct {
	triggerRes          HygieneRunResult
	triggerErr          error
	approveOpp          shared.CleanupOpportunity
	approveRes          shared.HygieneApplyResult
	approveErr          error
	trigService         string
	trigCheckID         string
	lastExpectedRev     string
	approveCalled       int
}

func (s *stubHygieneRunner) TriggerHygieneCheck(_ context.Context, service, checkID string) (HygieneRunResult, error) {
	s.trigService = service
	s.trigCheckID = checkID
	return s.triggerRes, s.triggerErr
}

func (s *stubHygieneRunner) ApproveCleanupOpportunity(_ context.Context, opp shared.CleanupOpportunity, expectedRevision string) (shared.CleanupOpportunity, shared.HygieneApplyResult, error) {
	s.approveCalled++
	s.lastExpectedRev = expectedRevision
	return s.approveOpp, s.approveRes, s.approveErr
}

func newHygieneTestHandlers(t *testing.T) (*Handlers, *fakeAdminHost, *fakeHygieneConnector, *fakeHygieneConnector) {
	t.Helper()
	store, err := hygiene.OpenStore(nil, filepath.Join(t.TempDir(), "hygiene.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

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
		Host:    host,
		Hygiene: store,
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

	// Seed a pending opportunity for svc-write/dup-payees.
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
	// Blocked service is excluded, plain connector is skipped; 2 declared checks remain.
	if len(resp.Checks) != 2 {
		t.Fatalf("checks = %d, want 2: %+v", len(resp.Checks), resp.Checks)
	}
	// Sorted deterministically: svc-ro then svc-write.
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

	// Empty connectors list returns [] (non-null).
	_ = applyConn
	emptyH := &Handlers{Host: &fakeAdminHost{}, Hygiene: h.Hygiene, Connectors: map[string]connectors.ServiceConnector{}}
	w = httptest.NewRecorder()
	emptyH.HandleAdminHygiene(w, hygieneReq(http.MethodGet, "/v1/admin/hygiene/checks", ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"checks":[]`) {
		t.Fatalf("empty checks = %d %s", w.Code, w.Body.String())
	}
}

func TestHandleAdminHygiene_UpdateCheck(t *testing.T) {
	h, host, _, _ := newHygieneTestHandlers(t)

	// Pre-record a run so we verify metadata preservation.
	ranAt := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	if _, err := h.Hygiene.RecordCheckRun("svc-write", "dup-payees", ranAt, "", "job-7"); err != nil {
		t.Fatal(err)
	}

	// Enable and set validated rules + cadence.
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

	// Disable while preserving rules.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":false}`))
	if w.Code != http.StatusOK {
		t.Fatalf("disable = %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Check.Enabled || resp.Check.RuleValues["threshold"] != float64(90) && resp.Check.RuleValues["threshold"] != 90 {
		t.Fatalf("disable should preserve rules: %+v", resp.Check)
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

	// Oversized body -> 413.
	big := bytes.Repeat([]byte("a"), int(shared.MaxAdminBodyBytes)+1024)
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, httptest.NewRequest(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", bytes.NewReader(big)))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", w.Code)
	}
}

func TestHandleAdminHygiene_RunCheck(t *testing.T) {
	h, _, applyConn, _ := newHygieneTestHandlers(t)
	applyConn.detected = []shared.CleanupOpportunity{
		{
			Summary: "Duplicate payees detected",
			Reason:  "normalized name match",
			Items: []shared.HygieneItemRef{
				{ID: "p1", Label: "Blue Bottle"},
				{ID: "p2", Label: "Blue Bottle Coffee"},
			},
			ActionLabel: "Merge into Blue Bottle Coffee",
		},
	}

	// Disabled check cannot run -> 400.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("disabled run = %d, want 400", w.Code)
	}

	// Enable check, then run.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true,"rules":{"threshold":80}}`))
	if w.Code != http.StatusOK {
		t.Fatalf("enable = %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("run status = %d body=%s", w.Code, w.Body.String())
	}
	if applyConn.detectCalled != 1 || (applyConn.lastRules["threshold"] != float64(80) && applyConn.lastRules["threshold"] != 80) {
		t.Fatalf("detectCalled=%d rules=%+v", applyConn.detectCalled, applyConn.lastRules)
	}
	var runRes HygieneRunResult
	if err := json.Unmarshal(w.Body.Bytes(), &runRes); err != nil {
		t.Fatal(err)
	}
	if runRes.Status != "completed" || runRes.Detected != 1 || len(runRes.Opportunities) != 1 {
		t.Fatalf("runRes = %+v", runRes)
	}
	opp := runRes.Opportunities[0]
	if opp.ID == "" || opp.Fingerprint == "" || opp.Service != "svc-write" || opp.CheckID != "dup-payees" || opp.Kind != "records" || opp.Status != shared.HygieneStatusPending {
		t.Fatalf("persisted opp = %+v", opp)
	}
	if runRes.Config.LastRunAt.IsZero() || runRes.Config.LastError != "" {
		t.Fatalf("config not updated: %+v", runRes.Config)
	}

	// Provider error persists LastError and returns 502.
	applyConn.detectErr = errors.New("upstream timeout")
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("upstream err = %d, want 502", w.Code)
	}
	cfg, ok := h.Hygiene.GetCheckConfig("svc-write", "dup-payees")
	if !ok || cfg.LastError != "upstream timeout" {
		t.Fatalf("LastError not recorded: %+v", cfg)
	}

	// Unknown check -> 404, blocked -> 403, bad JSON -> 400, wrong method -> 405.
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

	// Delegation seam (HygieneRunner) when wired + error mappings.
	runner := &stubHygieneRunner{triggerRes: HygieneRunResult{Status: "queued", JobID: "job-123"}}
	h.HygieneRunner = runner
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusOK || runner.trigService != "svc-write" || runner.trigCheckID != "dup-payees" {
		t.Fatalf("runner delegation: code=%d svc=%q chk=%q body=%s", w.Code, runner.trigService, runner.trigCheckID, w.Body.String())
	}
	for _, tc := range []struct {
		err  error
		want int
	}{
		{connectors.ErrHygieneCheckNotFound, http.StatusNotFound},
		{hygiene.ErrStoreDisabled, http.StatusServiceUnavailable},
		{context.DeadlineExceeded, http.StatusGatewayTimeout},
		{errors.New("upstream fail"), http.StatusBadGateway},
	} {
		runner.triggerErr = tc.err
		w = httptest.NewRecorder()
		h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
		if w.Code != tc.want {
			t.Errorf("runner run err %v = %d, want %d; body=%s", tc.err, w.Code, tc.want, w.Body.String())
		}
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

	// Invalid status -> 400; wrong method -> 405.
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

	// Seed one opportunity on writable check and one on read-only check.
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

	// 0. Missing revision on approve returns 400 Bad Request with zero provider writes.
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/approve", `{}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing revision approve = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if applyConn.applyCalled != 0 {
		t.Fatalf("ApplyHygiene must not be called without revision")
	}

	// 1. Read-only check approval with reviewed revision is rejected cleanly (400 ErrHygieneReadOnly) and stays pending!
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/approve", approveBody(roOpp.Revision)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), connectors.ErrHygieneReadOnly.Error()) {
		t.Fatalf("read-only approve = %d %s", w.Code, w.Body.String())
	}
	if roConn.applyCalled != 0 {
		t.Fatalf("ApplyHygiene must not be called when spec.CanApply is false")
	}
	if cur, ok := h.Hygiene.GetOpportunity(roOpp.ID); !ok || cur.Status != shared.HygieneStatusPending {
		t.Fatalf("read-only opp status changed: %+v", cur)
	}

	// 2. Writable check approval with reviewed revision succeeds, calls ApplyHygiene, marks applied, audits.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/approve", approveBody(writeOpp.Revision)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body.String())
	}
	if applyConn.applyCalled != 1 || applyConn.lastApplied.ID != writeOpp.ID {
		t.Fatalf("ApplyHygiene call = %d %+v", applyConn.applyCalled, applyConn.lastApplied)
	}
	var appResp struct {
		Opportunity shared.CleanupOpportunity `json:"opportunity"`
		Result      shared.HygieneApplyResult `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &appResp); err != nil {
		t.Fatal(err)
	}
	if appResp.Opportunity.Status != shared.HygieneStatusApplied || !appResp.Result.Applied {
		t.Fatalf("approve resp = %+v", appResp)
	}

	// Re-approving an already-applied opportunity returns 409 Conflict; dismissing it returns 400.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/approve", approveBody(writeOpp.Revision)))
	if w.Code != http.StatusConflict {
		t.Fatalf("re-approve applied = %d, want 409", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp.ID+"/dismiss", `{}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("dismiss applied = %d, want 400", w.Code)
	}

	// 3. Dismissing the read-only opportunity succeeds, persists dismissed, and audits.
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/dismiss", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss = %d %s", w.Code, w.Body.String())
	}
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
	if len(host.audits) != 3 {
		t.Fatalf("expected 3 audit records (approve + dismiss + idempotent dismiss), got %+v", host.audits)
	}

	// 4. Dynamic ErrHygieneReadOnly from ApplyHygiene restores pending and returns 400.
	writeOpp2, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-w2", Summary: "Dynamic RO",
	})
	if err != nil {
		t.Fatal(err)
	}
	applyConn.applyErr = connectors.ErrHygieneReadOnly
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp2.ID+"/approve", approveBody(writeOpp2.Revision)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("dynamic RO approve = %d %s", w.Code, w.Body.String())
	}
	if cur, ok := h.Hygiene.GetOpportunity(writeOpp2.ID); !ok || cur.Status != shared.HygieneStatusPending {
		t.Fatalf("dynamic RO should restore pending: %+v", cur)
	}

	// 5. ApplyHygiene failure marks opportunity failed and returns 502.
	applyConn.applyErr = errors.New("upstream 500")
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp2.ID+"/approve", approveBody(writeOpp2.Revision)))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("apply err = %d %s", w.Code, w.Body.String())
	}
	if cur, ok := h.Hygiene.GetOpportunity(writeOpp2.ID); !ok || cur.Status != shared.HygieneStatusFailed || cur.Error != "upstream 500" {
		t.Fatalf("apply failure state = %+v", cur)
	}

	// 6. ApplyHygiene returning Applied: false marks failed and returns 502.
	writeOpp3, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-w3", Summary: "No-op apply",
	})
	if err != nil {
		t.Fatal(err)
	}
	applyConn.applyErr = nil
	applyConn.applyRes = shared.HygieneApplyResult{Applied: false, Message: "already removed upstream"}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp3.ID+"/approve", approveBody(writeOpp3.Revision)))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("applied=false = %d %s", w.Code, w.Body.String())
	}
	if cur, ok := h.Hygiene.GetOpportunity(writeOpp3.ID); !ok || cur.Status != shared.HygieneStatusFailed || cur.Error != "already removed upstream" {
		t.Fatalf("applied=false state = %+v", cur)
	}

	// 7. Already-applying opportunity rejected (409), unknown opp (404), missing check (404), blocked (403).
	inFlight, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-inf", Summary: "In flight",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Hygiene.ClaimOpportunityApplying(inFlight.ID, inFlight.Revision); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+inFlight.ID+"/approve", approveBody(inFlight.Revision)))
	if w.Code != http.StatusConflict {
		t.Fatalf("approve applying = %d, want 409", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+inFlight.ID+"/dismiss", `{}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("dismiss applying = %d, want 400", w.Code)
	}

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

	orphan, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "gone-svc", Kind: "records", CheckID: "gone-chk", Fingerprint: "fp-gone", Summary: "Orphan",
	})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+orphan.ID+"/approve", approveBody(orphan.Revision)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing check approve = %d, want 404", w.Code)
	}

	blockedOpp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-blocked", Kind: "records", CheckID: "blocked-chk", Fingerprint: "fp-blk", Summary: "Blocked",
	})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+blockedOpp.ID+"/approve", approveBody(blockedOpp.Revision)))
	if w.Code != http.StatusForbidden {
		t.Fatalf("blocked opp approve = %d, want 403", w.Code)
	}

	// 8. HygieneRunner delegation on approve + reviewed revision forwarding + error mappings.
	writeOpp4, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-w4", Summary: "Runner opp",
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := &stubHygieneRunner{
		approveOpp: writeOpp4,
		approveRes: shared.HygieneApplyResult{Applied: true},
	}
	h.HygieneRunner = runner
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+writeOpp4.ID+"/approve", approveBody(writeOpp4.Revision)))
	if w.Code != http.StatusOK || runner.lastExpectedRev != writeOpp4.Revision {
		t.Fatalf("runner approve = %d rev=%q (want %q) body=%s", w.Code, runner.lastExpectedRev, writeOpp4.Revision, w.Body.String())
	}

	runnerApplyErrs := []struct {
		name string
		err  error
		want int
	}{
		{"read-only", connectors.ErrHygieneReadOnly, http.StatusBadRequest},
		{"not-found", hygiene.ErrOpportunityNotFound, http.StatusNotFound},
		{"rev-mismatch", hygiene.ErrRevisionMismatch, http.StatusConflict},
		{"invalid-trans", hygiene.ErrInvalidTransition, http.StatusConflict},
		{"store-disabled", hygiene.ErrStoreDisabled, http.StatusServiceUnavailable},
		{"upstream-fail", errors.New("boom"), http.StatusBadGateway},
	}
	for i, tc := range runnerApplyErrs {
		runnerOpp, err := h.Hygiene.UpsertOpportunity(shared.CleanupOpportunity{
			Service: "svc-write", Kind: "records", CheckID: "dup-payees",
			Fingerprint: "fp-runner-err-" + tc.name, Summary: "Runner err " + tc.name,
		})
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		runner.approveErr = tc.err
		w = httptest.NewRecorder()
		h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+runnerOpp.ID+"/approve", approveBody(runnerOpp.Revision)))
		if w.Code != tc.want {
			t.Errorf("runner approve %s = %d, want %d; body=%s", tc.name, w.Code, tc.want, w.Body.String())
		}
		if cur, ok := h.Hygiene.GetOpportunity(runnerOpp.ID); !ok || cur.Status != shared.HygieneStatusPending {
			t.Errorf("runner approve %s did not restore pending state: %+v", tc.name, cur)
		}
	}
	runner.approveErr = nil
	_ = applyConn
}

func TestHandleAdminHygiene_ApproveSurvivorSwapReturns409ZeroWrites(t *testing.T) {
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

	// Enable and run check -> admin lists opportunity ("Merge B into A").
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

	// Old page submits approval with stale revision -> 409 Conflict and ZERO provider writes!
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+reviewed.ID+"/approve", approveBody(reviewed.Revision)))
	if w.Code != http.StatusConflict {
		t.Fatalf("stale approve = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if applyConn.applyCalled != 0 {
		t.Fatalf("expected zero provider writes on revision mismatch, got %d", applyConn.applyCalled)
	}

	// Verify runner path ALSO rejects stale revision with 409 and zero runner calls.
	runner := &stubHygieneRunner{}
	h.HygieneRunner = runner
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/opportunities/"+reviewed.ID+"/approve", approveBody(reviewed.Revision)))
	if w.Code != http.StatusConflict || runner.approveCalled != 0 {
		t.Fatalf("stale runner approve = %d calls=%d, want 409 calls=0", w.Code, runner.approveCalled)
	}
	h.HygieneRunner = nil

	// Admin refreshes list, reviews "Merge A into B" with fresh revision, and approves -> 200 OK.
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
	if applyConn.applyCalled != 1 || applyConn.lastApplied.ActionPayload["keeper_id"] != "B" {
		t.Fatalf("expected 1 provider write with keeper_id=B: calls=%d opp=%+v", applyConn.applyCalled, applyConn.lastApplied)
	}
}

func TestHandleAdminHygiene_RunCannotSetReviewState(t *testing.T) {
	h, _, applyConn, _ := newHygieneTestHandlers(t)
	w := httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPut, "/v1/admin/hygiene/checks/svc-write/dup-payees", `{"enabled":true}`))
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	// Connector returns an opportunity attempting to pre-set applied/applying/resolved_at.
	applyConn.detected = []shared.CleanupOpportunity{
		{Fingerprint: "fp-spoof-1", Summary: "Spoofed applied", Status: shared.HygieneStatusApplied, Error: "x", ResolvedAt: time.Now().UTC()},
		{Fingerprint: "fp-spoof-2", Summary: "Spoofed applying", Status: shared.HygieneStatusApplying},
	}
	w = httptest.NewRecorder()
	h.HandleAdminHygiene(w, hygieneReq(http.MethodPost, "/v1/admin/hygiene/checks/svc-write/dup-payees/run", `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("run = %d %s", w.Code, w.Body.String())
	}
	var res HygieneRunResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Opportunities) != 2 {
		t.Fatalf("opportunities = %+v", res.Opportunities)
	}
	for _, opp := range res.Opportunities {
		if opp.Status != shared.HygieneStatusPending || opp.Error != "" || !opp.ResolvedAt.IsZero() {
			t.Fatalf("detection leaked review state: %+v", opp)
		}
	}
}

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
}
