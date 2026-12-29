package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

type fakeTombstoneControl struct {
	createRes    syncjobs.SyncTombstoneCreateResult
	createErr    error
	createCalls  []syncjobs.SyncTombstoneCreateRequest
	propagateRes syncjobs.PropagateTombstoneResult
	propagateErr error
	restoreRes   syncjobs.RestoreTombstoneResult
	restoreErr   error
	restoreCalls []syncjobs.RestoreTombstoneRequest
	dismissRes   shared.SyncTombstone
	dismissErr   error
	dismissNote  string
}

func (f *fakeTombstoneControl) CreateTombstone(_ context.Context, req syncjobs.SyncTombstoneCreateRequest) (syncjobs.SyncTombstoneCreateResult, error) {
	f.createCalls = append(f.createCalls, req)
	return f.createRes, f.createErr
}
func (f *fakeTombstoneControl) PropagateTombstone(_ context.Context, _ string, _ bool, _ string) (syncjobs.PropagateTombstoneResult, error) {
	return f.propagateRes, f.propagateErr
}
func (f *fakeTombstoneControl) RestoreTombstone(_ context.Context, _ string, req syncjobs.RestoreTombstoneRequest) (syncjobs.RestoreTombstoneResult, error) {
	f.restoreCalls = append(f.restoreCalls, req)
	return f.restoreRes, f.restoreErr
}
func (f *fakeTombstoneControl) DismissTombstone(_ string, note string) (shared.SyncTombstone, error) {
	f.dismissNote = note
	return f.dismissRes, f.dismissErr
}

func openAdminTombstoneStore(t *testing.T) *syncjobs.TombstoneStore {
	t.Helper()
	st, err := syncjobs.OpenTombstoneStore(nil, filepath.Join(t.TempDir(), "ts.db"))
	if err != nil {
		t.Fatalf("OpenTombstoneStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestHandleAdminSyncTombstones_ListCreatePropagateRestoreDismiss(t *testing.T) {
	store := openAdminTombstoneStore(t)
	now := time.Now().UTC()
	_, err := store.Upsert(shared.SyncTombstone{
		Kind: "records", SourceService: "svc-a", EntityKey: "records:1", Subject: "Item 1",
		Status: shared.TombstoneStatusPending, DeleteMode: shared.TombstoneDeleteModeEntity,
		DeletedAt: now, ExpiresAt: now.Add(30 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctrl := &fakeTombstoneControl{
		createRes: syncjobs.SyncTombstoneCreateResult{
			Tombstone: shared.SyncTombstone{ID: "2", Kind: "records", SourceService: "svc-a", EntityKey: "records:2", Status: shared.TombstoneStatusPending},
		},
		propagateRes: syncjobs.PropagateTombstoneResult{
			Tombstone: shared.SyncTombstone{ID: "1", Kind: "records", Status: shared.TombstoneStatusPropagating},
			Note:      "queued",
		},
		restoreRes: syncjobs.RestoreTombstoneResult{
			Tombstone:    shared.SyncTombstone{ID: "1", Kind: "records", Status: shared.TombstoneStatusRestored},
			RestoredFrom: "snapshot",
		},
		dismissRes: shared.SyncTombstone{ID: "1", Kind: "records", Status: shared.TombstoneStatusDismissed},
	}
	host := &fakeAdminHost{}
	h := &Handlers{Host: host, SyncTombstones: store, Tombstones: ctrl}

	// 1. GET list
	w := httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/tombstones?kind=records", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", w.Code, w.Body.String())
	}
	var listResp struct {
		Enabled         bool            `json:"enabled"`
		Tombstones      []TombstoneView `json:"tombstones"`
		DeleteSemantics map[string]any  `json:"delete_semantics"`
		RetentionDays   int             `json:"retention_days"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if !listResp.Enabled || len(listResp.Tombstones) != 1 || !listResp.Tombstones[0].CanRestore || listResp.RetentionDays != 30 {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// 2. POST create (201 Created) + dry_run (200 OK)
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones", strings.NewReader(`{"kind":"records","source_service":"svc-a","entity_key":"records:2","delete_on_hub":true,"propagate":true}`))
	h.HandleAdminSyncTombstones(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST create status = %d body=%s", w.Code, w.Body.String())
	}
	if len(host.audits) == 0 {
		t.Fatal("expected admin audit on tombstone create")
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones", strings.NewReader(`{"kind":"records","entity_key":"records:2","dry_run":true}`))
	h.HandleAdminSyncTombstones(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST dry_run status = %d body=%s", w.Code, w.Body.String())
	}

	// 3. POST propagate / restore / dismiss
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/propagate", strings.NewReader(`{"dry_run":false}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST propagate status = %d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/restore", strings.NewReader(`{"from_service":"svc-b"}`)))
	if w.Code != http.StatusOK || len(ctrl.restoreCalls) != 1 || ctrl.restoreCalls[0].FromService != "svc-b" {
		t.Fatalf("POST restore status = %d body=%s calls=%+v", w.Code, w.Body.String(), ctrl.restoreCalls)
	}

	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/dismiss", strings.NewReader(`{"note":"ok"}`)))
	if w.Code != http.StatusOK || ctrl.dismissNote != "ok" {
		t.Fatalf("POST dismiss status = %d note=%q", w.Code, ctrl.dismissNote)
	}

	// 4. Validation, error mapping, and method guards
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/unknown", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown action = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/tombstones/1", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET with id = %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodDelete, "/v1/admin/sync/tombstones", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE = %d, want 405", w.Code)
	}

	// Error status mapping
	ctrl.restoreErr = syncjobs.ErrTombstoneNotFound
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/999/restore", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("not found restore = %d, want 404", w.Code)
	}

	ctrl.restoreErr = syncjobs.ErrTombstoneExpired
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/restore", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("expired restore = %d, want 409", w.Code)
	}

	ctrl.createErr = syncjobs.ErrSyncTerminal
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones", strings.NewReader(`{"kind":"bad"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("terminal create = %d, want 400", w.Code)
	}

	ctrl.createErr = errors.New("upstream unreachable")
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones", strings.NewReader(`{"kind":"records","entity_key":"x"}`)))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("upstream error = %d, want 502", w.Code)
	}

	// Disabled store returns 503 on writes and enabled=false on GET.
	disabledH := &Handlers{}
	w = httptest.NewRecorder()
	disabledH.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodGet, "/v1/admin/sync/tombstones", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("disabled GET = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	disabledH.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones", strings.NewReader(`{}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled POST = %d, want 503", w.Code)
	}

	// Bad JSON body rejected with 400 on create and action endpoints.
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones", strings.NewReader(`{not-json`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad create JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/propagate", strings.NewReader(`{not-json`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad propagate JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/restore", strings.NewReader(`{not-json`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad restore JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/dismiss", strings.NewReader(`{not-json`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad dismiss JSON = %d, want 400", w.Code)
	}
	ctrl.propagateErr = syncjobs.ErrSyncQueueDisabled
	w = httptest.NewRecorder()
	h.HandleAdminSyncTombstones(w, httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/1/propagate", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("queue disabled propagate = %d, want 503", w.Code)
	}
}
