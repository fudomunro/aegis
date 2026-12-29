package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

type fakeImportStore struct {
	enabled bool
	admin   connectors.ImportAdmin
}

func (f *fakeImportStore) Path() string  { return "/tmp/fake.db" }
func (f *fakeImportStore) Enabled() bool { return f.enabled }
func (f *fakeImportStore) Close() error  { return nil }
func (f *fakeImportStore) Admin() connectors.ImportAdmin {
	return f.admin
}

type plainImportOutcome struct {
	summary string
	failed  bool
}

func (p plainImportOutcome) LogAttrs() []any   { return nil }
func (p plainImportOutcome) Failed() bool     { return p.failed }
func (p plainImportOutcome) Summary() string  { return p.summary }

func TestAdminImportStore_RecordsSyncOperations(t *testing.T) {
	jobStore, err := syncjobs.OpenJobStore(nil, filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })

	h := &Handlers{
		Host:     &fakeAdminHost{},
		SyncJobs: jobStore,
	}

	// 1. Store implementing ImportOperationReporter (multi-kind Signal result).
	sigStore := &fakeImportStore{
		enabled: true,
		admin: connectors.ImportAdmin{
			FlagName: "-fake-store",
			PathHint: "a file",
			Import: func(path string) (connectors.ImportOutcome, error) {
				if strings.TrimSpace(path) == "" {
					return nil, shared.ErrMailConfig
				}
				return connectors.SignalImportResult{
					ContactsScanned: 2, ContactsStored: 2,
					MessagesScanned: 5, MessagesStored: 4, MessagesSkipped: 1,
					Done: true,
				}, nil
			},
		},
	}
	spec := ImportStoreAdmin{
		Spec:  connectors.LocalImportStoreSpec{Stem: "fake", Service: connectors.LocalStoreService{ID: "fake-local"}},
		Store: sigStore,
	}

	// Client validation error (empty path) must not record a sync operation.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/fake/import", strings.NewReader(`{"path":""}`))
	h.HandleAdminImportStore(w, req, spec)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty path status = %d, want 400", w.Code)
	}
	if ops, _ := jobStore.ListOperations(syncjobs.SyncOperationFilter{JobTypes: []string{syncjobs.SyncJobTypeLocalImport}}); ops.Total != 0 {
		t.Fatalf("validation error must not record operations, got %d", ops.Total)
	}

	// Valid import records one local_import operation per kind.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/fake/import", strings.NewReader(`{"path":"/tmp/export"}`))
	h.HandleAdminImportStore(w, req, spec)
	if w.Code != http.StatusOK {
		t.Fatalf("valid import status = %d body=%s", w.Code, w.Body.String())
	}
	ops, err := jobStore.ListOperations(syncjobs.SyncOperationFilter{JobTypes: []string{syncjobs.SyncJobTypeLocalImport}})
	if err != nil {
		t.Fatalf("ListOperations: %v", err)
	}
	if ops.Total != 2 {
		t.Fatalf("recorded operations total = %d, want 2 (%+v)", ops.Total, ops.Operations)
	}
	seenKinds := map[string]syncjobs.SyncOperation{}
	for _, op := range ops.Operations {
		seenKinds[op.Kind] = op
		if op.Service != "fake-local" || op.Effect != shared.SyncEffectRead || op.Trigger != shared.SyncTriggerManual || op.Outcome != shared.SyncOutcomeSucceeded {
			t.Errorf("unexpected op: %+v", op)
		}
	}
	if seenKinds["contacts"].Counts.Extra["stored"] != 2 || seenKinds["messages"].Counts.Extra["stored"] != 4 || seenKinds["messages"].Counts.Skipped != 1 {
		t.Errorf("unexpected kind counts: %+v", seenKinds)
	}

	// 2. Store returning a plain ImportOutcome (without ImportOperationReporter) still records via fallback.
	plainStore := &fakeImportStore{
		enabled: true,
		admin: connectors.ImportAdmin{
			FlagName: "-plain-store",
			PathHint: "a file",
			Import: func(path string) (connectors.ImportOutcome, error) {
				return plainImportOutcome{summary: "imported ok"}, nil
			},
		},
	}
	plainSpec := ImportStoreAdmin{
		Spec:  connectors.LocalImportStoreSpec{Stem: "plain", Service: connectors.LocalStoreService{ID: "plain-local"}},
		Store: plainStore,
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/plain/import", bytes.NewBufferString(`{"path":"/tmp/plain"}`))
	h.HandleAdminImportStore(w, req, plainSpec)
	if w.Code != http.StatusOK {
		t.Fatalf("plain import status = %d", w.Code)
	}
	ops, _ = jobStore.ListOperations(syncjobs.SyncOperationFilter{JobTypes: []string{syncjobs.SyncJobTypeLocalImport}})
	if ops.Total != 3 {
		t.Fatalf("after plain import total = %d, want 3", ops.Total)
	}

	// Facets include local_import with label "Local import".
	facets := h.buildSyncOperationFacets()
	foundLocal := false
	for _, jt := range facets.JobTypes {
		if jt.ID == syncjobs.SyncJobTypeLocalImport && jt.Label == "Local import" {
			foundLocal = true
		}
	}
	if !foundLocal {
		b, _ := json.Marshal(facets.JobTypes)
		t.Fatalf("facets missing local_import: %s", string(b))
	}
}
