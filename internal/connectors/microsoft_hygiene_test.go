package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

type microsoftMockContact struct {
	ID                   string
	ETag                 string
	DisplayName          string
	GivenName            string
	Surname              string
	Emails               []string
	Phones               []string
	Handles              []string
	CompanyName          string
	LastModifiedDateTime string
}

type microsoftContactsMockServer struct {
	mu              sync.Mutex
	server          *httptest.Server
	contacts        []microsoftMockContact
	patchIfMatch    string
	patchStatus     int
	patchBody       string
	deleteStatusMap map[string]int
	deleteIfMatch   map[string]string
	deletedIDs      []string
	patchedBodies   map[string]microsoftContactWrite
}

func newMicrosoftContactsMockServer(t *testing.T, contacts []microsoftMockContact) *microsoftContactsMockServer {
	t.Helper()
	m := &microsoftContactsMockServer{
		contacts:        append([]microsoftMockContact(nil), contacts...),
		deleteStatusMap: map[string]int{},
		deleteIfMatch:   map[string]string{},
		patchedBodies:   map[string]microsoftContactWrite{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer graph-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/me/contacts":
			m.mu.Lock()
			vals := make([]map[string]any, 0, len(m.contacts))
			for _, ct := range m.contacts {
				item := map[string]any{
					"id":                   ct.ID,
					"@odata.etag":          ct.ETag,
					"displayName":          ct.DisplayName,
					"givenName":            ct.GivenName,
					"surname":              ct.Surname,
					"businessPhones":       ct.Phones,
					"companyName":          ct.CompanyName,
					"lastModifiedDateTime": ct.LastModifiedDateTime,
				}
				var es []map[string]any
				for _, e := range ct.Emails {
					es = append(es, map[string]any{"address": e})
				}
				item["emailAddresses"] = es
				vals = append(vals, item)
			}
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"value": vals})

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/me/contacts/"):
			rawID := strings.TrimPrefix(r.URL.Path, "/me/contacts/")
			id, _ := url.PathUnescape(rawID)
			ifMatch := r.Header.Get("If-Match")
			var body microsoftContactWrite
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.patchIfMatch = ifMatch
			if m.patchStatus != 0 {
				st, b := m.patchStatus, m.patchBody
				m.mu.Unlock()
				w.WriteHeader(st)
				if b != "" {
					_, _ = w.Write([]byte(b))
				}
				return
			}
			for i := range m.contacts {
				if m.contacts[i].ID == id {
					if ifMatch != "" && m.contacts[i].ETag != "" && ifMatch != m.contacts[i].ETag {
						m.mu.Unlock()
						w.WriteHeader(http.StatusPreconditionFailed)
						return
					}
					m.patchedBodies[id] = body
					m.contacts[i].DisplayName = body.DisplayName
					m.contacts[i].CompanyName = body.CompanyName
					var es []string
					for _, e := range body.EmailAddresses {
						es = append(es, e.Address)
					}
					m.contacts[i].Emails = es
					var ps []string
					if body.MobilePhone != "" {
						ps = append(ps, body.MobilePhone)
					}
					ps = append(ps, body.BusinessPhones...)
					m.contacts[i].Phones = ps
					newETag := `W/"etag-updated"`
					m.contacts[i].ETag = newETag
					m.mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "@odata.etag": newETag})
					return
				}
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/me/contacts/"):
			rawID := strings.TrimPrefix(r.URL.Path, "/me/contacts/")
			id, _ := url.PathUnescape(rawID)
			ifMatch := r.Header.Get("If-Match")
			m.mu.Lock()
			m.deletedIDs = append(m.deletedIDs, id)
			m.deleteIfMatch[id] = ifMatch
			if st := m.deleteStatusMap[id]; st != 0 {
				m.mu.Unlock()
				w.WriteHeader(st)
				return
			}
			found := false
			var kept []microsoftMockContact
			for _, ct := range m.contacts {
				if ct.ID == id {
					found = true
					if ifMatch != "" && ct.ETag != "" && ifMatch != ct.ETag {
						m.mu.Unlock()
						w.WriteHeader(http.StatusPreconditionFailed)
						return
					}
					continue
				}
				kept = append(kept, ct)
			}
			m.contacts = kept
			m.mu.Unlock()
			if !found {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *microsoftContactsMockServer) connector(t *testing.T, scopes []string) (*MicrosoftContactsConnector, *testHost) {
	t.Helper()
	h := newTestHostWithService(MicrosoftContactsServiceID, m.server.URL, "https://aegis.example.com")
	h.setToken(MicrosoftContactsServiceID, "graph-tok")
	if scopes != nil {
		h.setTokenScopes(MicrosoftContactsServiceID, scopes)
	}
	return NewMicrosoftContactsConnector(h), h
}

func TestMicrosoftContactsHygiene_SpecDeclaration(t *testing.T) {
	c := NewMicrosoftContactsConnector(newTestHost("https://aegis.example.com"))
	var _ HygieneProvider = c
	var _ HygieneDryRunner = c

	specs := c.HygieneChecks()
	if err := ValidateHygieneProviderSpecs(MicrosoftContactsServiceID, specs); err != nil {
		t.Fatalf("ValidateHygieneProviderSpecs: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("got %d specs, want 1", len(specs))
	}
	spec := specs[0]
	if spec.ID != DuplicateContactsCheckID || spec.Service != MicrosoftContactsServiceID || spec.Kind != "contacts" || !spec.CanApply || !spec.SupportsCanonicalRename {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	defaults := shared.DefaultHygieneRules(spec)
	if defaults["match_emails"] != true || defaults["match_phones"] != true || defaults["match_handles"] != true ||
		defaults["match_names"] != false || defaults["require_organization_on_name"] != true {
		t.Fatalf("unexpected rule defaults: %+v", defaults)
	}
}

func TestMicrosoftContactsHygiene_DetectRulesApplyMergeAndDelete(t *testing.T) {
	ctx := context.Background()
	mock := newMicrosoftContactsMockServer(t, []microsoftMockContact{
		{
			ID:                   "c1",
			ETag:                 `W/"e1"`,
			DisplayName:          "Ada Lovelace",
			Emails:               []string{"ada@example.com"},
			Phones:               []string{"+15550100"},
			CompanyName:          "Analytical Engines",
			LastModifiedDateTime: "2026-02-01T10:00:00Z",
		},
		{
			ID:                   "c2",
			ETag:                 `W/"e2"`,
			DisplayName:          "Ada L.",
			Emails:               []string{"ada@example.com", "ada@work.example"},
			Phones:               []string{"+15559900"},
			LastModifiedDateTime: "2025-11-01T10:00:00Z",
		},
		{
			ID:          "c3",
			ETag:        `W/"e3"`,
			DisplayName: "Alex Kim",
			Emails:      []string{"alex1@acme.example"},
			CompanyName: "Acme",
		},
		{
			ID:          "c4",
			ETag:        `W/"e4"`,
			DisplayName: "Alex Kim",
			Emails:      []string{"alex2@acme.example"},
			CompanyName: "Acme",
		},
	})
	// Single service with Contacts.Read scope — detection must succeed!
	c, _ := mock.connector(t, []string{"Contacts.Read"})

	opps, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(opps) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v), want 1 opp", opps, err)
	}
	opp := opps[0]
	if opp.ActionPayload["canonical_id"] != "c1" || opp.ActionPayload["canonical_etag"] != `W/"e1"` {
		t.Fatalf("unexpected payload: %+v", opp.ActionPayload)
	}

	// Enable guarded name matching -> detects Alex Kims with review tier.
	oppsName, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, map[string]any{
		"match_names":                 true,
		"require_organization_on_name": true,
	})
	if err != nil || len(oppsName) != 2 {
		t.Fatalf("DetectHygiene(match_names) = (%+v, %v), want 2", oppsName, err)
	}

	// Switch to Contacts.ReadWrite scope -> DryRunHygiene succeeds without mutating upstream, then ApplyHygiene merges & deletes.
	_, h := mock.connector(t, []string{"Contacts.ReadWrite"})
	cRW := NewMicrosoftContactsConnector(h)
	dryRes, err := cRW.DryRunHygiene(ctx, opp)
	if err != nil || dryRes.Applied || !dryRes.Done {
		t.Fatalf("DryRunHygiene = (%+v, %v)", dryRes, err)
	}
	mock.mu.Lock()
	if len(mock.patchedBodies) != 0 || len(mock.deletedIDs) != 0 {
		t.Fatalf("dry run mutated Graph: patched=%v deleted=%v", mock.patchedBodies, mock.deletedIDs)
	}
	mock.mu.Unlock()

	res, err := cRW.ApplyHygiene(ctx, opp)
	if err != nil || !res.Applied || !res.Done || res.AlreadyApplied {
		t.Fatalf("ApplyHygiene = (%+v, %v)", res, err)
	}
	mock.mu.Lock()
	if mock.patchIfMatch != `W/"e1"` {
		t.Fatalf("PATCH If-Match = %q, want W/\"e1\"", mock.patchIfMatch)
	}
	if body, ok := mock.patchedBodies["c1"]; !ok || len(body.EmailAddresses) != 2 || body.CompanyName != "Analytical Engines" {
		t.Fatalf("patched c1 body = %+v", body)
	}
	if !slices.Equal(mock.deletedIDs, []string{"c2"}) || mock.deleteIfMatch["c2"] != `W/"e2"` {
		t.Fatalf("deletedIDs=%v deleteIfMatch=%v", mock.deletedIDs, mock.deleteIfMatch)
	}
	mock.mu.Unlock()

	// Idempotent re-apply when duplicate is already gone.
	resAgain, err := cRW.ApplyHygiene(ctx, opp)
	if err != nil || !resAgain.Applied || !resAgain.AlreadyApplied {
		t.Fatalf("idempotent re-apply = (%+v, %v)", resAgain, err)
	}
}

func TestMicrosoftContactsHygiene_ReadOnlyScopeAndEtagConflictAnd404(t *testing.T) {
	ctx := context.Background()

	// 1. Token with Contacts.Read scope: DetectHygiene succeeds, ApplyHygiene & DryRunHygiene fail cleanly with actionable message.
	mock := newMicrosoftContactsMockServer(t, []microsoftMockContact{
		{ID: "c1", ETag: `W/"e1"`, DisplayName: "Ada Lovelace", Emails: []string{"ada@example.com"}, Phones: []string{"+15550100"}, CompanyName: "Analytical Engines"},
		{ID: "c2", ETag: `W/"e2"`, DisplayName: "Ada L.", Emails: []string{"ada@example.com", "ada@work.example"}},
	})
	cRO, _ := mock.connector(t, []string{"Contacts.Read"})
	opps, err := cRO.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(opps) != 1 {
		t.Fatalf("DetectHygiene under Contacts.Read = (%+v, %v), want 1 opp and nil err", opps, err)
	}
	if _, err := cRO.ApplyHygiene(ctx, opps[0]); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrMicrosoftContactsWriteForbidden) {
		t.Fatalf("ApplyHygiene under Contacts.Read = %v, want ErrHygieneConfig + ErrMicrosoftContactsWriteForbidden", err)
	}
	if _, err := cRO.DryRunHygiene(ctx, opps[0]); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrMicrosoftContactsWriteForbidden) {
		t.Fatalf("DryRunHygiene under Contacts.Read = %v, want ErrHygieneConfig + ErrMicrosoftContactsWriteForbidden", err)
	}

	// 2. Upstream 403 ErrorAccessDenied when scopes not locally recorded -> ErrHygieneConfig + ErrMicrosoftContactsWriteForbidden.
	mock403 := newMicrosoftContactsMockServer(t, []microsoftMockContact{
		{ID: "c1", ETag: `W/"e1"`, DisplayName: "Ada Lovelace", Emails: []string{"ada@example.com"}, Phones: []string{"+15550100"}, CompanyName: "Analytical Engines"},
		{ID: "c2", ETag: `W/"e2"`, DisplayName: "Ada L.", Emails: []string{"ada@example.com", "ada@work.example"}},
	})
	mock403.patchStatus = http.StatusForbidden
	mock403.patchBody = `{"error":{"code":"ErrorAccessDenied","message":"Access is denied"}}`
	c403, _ := mock403.connector(t, nil)
	opps403, _ := c403.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if _, err := c403.ApplyHygiene(ctx, opps403[0]); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrMicrosoftContactsWriteForbidden) {
		t.Fatalf("ApplyHygiene on Graph 403 = %v, want ErrHygieneConfig + ErrMicrosoftContactsWriteForbidden", err)
	}

	// 3. Etag conflict on live drift & upstream 412 aborts without deleting duplicates.
	mock412 := newMicrosoftContactsMockServer(t, []microsoftMockContact{
		{ID: "c1", ETag: `W/"e1"`, DisplayName: "Ada Lovelace", Emails: []string{"ada@example.com"}, Phones: []string{"+15550100"}, CompanyName: "Analytical Engines"},
		{ID: "c2", ETag: `W/"e2"`, DisplayName: "Ada L.", Emails: []string{"ada@example.com", "ada@work.example"}},
	})
	mock412.patchStatus = http.StatusPreconditionFailed
	c412, _ := mock412.connector(t, []string{"https://graph.microsoft.com/Contacts.ReadWrite"})
	opps412, _ := c412.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if _, err := c412.ApplyHygiene(ctx, opps412[0]); !errors.Is(err, ErrConflict) {
		t.Fatalf("ApplyHygiene on Graph 412 = %v, want ErrConflict", err)
	}
	mock412.mu.Lock()
	if len(mock412.deletedIDs) != 0 || len(mock412.contacts) != 2 {
		t.Fatalf("Graph 412 must not delete duplicates: deleted=%v contacts=%d", mock412.deletedIDs, len(mock412.contacts))
	}
	mock412.mu.Unlock()

	// Live @odata.etag drift check before any writes.
	mockLiveDrift := newMicrosoftContactsMockServer(t, []microsoftMockContact{
		{ID: "c1", ETag: `W/"e-newer"`, DisplayName: "Ada Lovelace", Emails: []string{"ada@example.com"}},
		{ID: "c2", ETag: `W/"e2"`, DisplayName: "Ada L.", Emails: []string{"ada@example.com", "ada@work.example"}},
	})
	cDrift, _ := mockLiveDrift.connector(t, []string{"Contacts.ReadWrite"})
	storedDrift := shared.CleanupOpportunity{
		Service: MicrosoftContactsServiceID,
		Kind:    "contacts",
		CheckID: DuplicateContactsCheckID,
		Summary: "Merge duplicate Ada",
		ActionPayload: map[string]any{
			"canonical_id":   "c1",
			"canonical_name": "Ada Lovelace",
			"canonical_etag": `W/"e1-stale"`,
			"duplicate_ids":  []string{"c2"},
		},
	}
	if _, err := cDrift.ApplyHygiene(ctx, storedDrift); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on live Graph @odata.etag drift, got %v", err)
	}

	// 4. Upstream 404 on DELETE handled idempotently.
	mock404 := newMicrosoftContactsMockServer(t, []microsoftMockContact{
		{ID: "c1", ETag: `W/"e1"`, DisplayName: "Ada Lovelace", Emails: []string{"ada@example.com"}},
		{ID: "c2", ETag: `W/"e2"`, DisplayName: "Ada L.", Emails: []string{"ada@example.com"}},
	})
	mock404.deleteStatusMap["c2"] = http.StatusNotFound
	c404, _ := mock404.connector(t, []string{"Contacts.ReadWrite"})
	opps404, _ := c404.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	res404, err := c404.ApplyHygiene(ctx, opps404[0])
	if err != nil || !res404.Applied || !res404.AlreadyApplied {
		t.Fatalf("idempotent 404 on Graph DELETE = (%+v, %v), want Applied=true AlreadyApplied=true", res404, err)
	}

	// 5. Scope helper unit checks.
	if !microsoftContactsHasWriteScope([]string{"Contacts.ReadWrite"}) ||
		!microsoftContactsHasWriteScope([]string{"https://graph.microsoft.com/Contacts.ReadWrite"}) ||
		!microsoftContactsHasWriteScope([]string{"contacts.readwrite.shared"}) {
		t.Fatal("expected Microsoft write scopes to return true")
	}
	if microsoftContactsHasWriteScope([]string{"Contacts.Read", "Mail.Read"}) {
		t.Fatal("expected Contacts.Read to return false for write scope")
	}

	// 6. Direct UpdateMicrosoftContact & DeleteMicrosoftContact helper coverage.
	if _, err := c404.UpdateMicrosoftContact(ctx, "c1", `W/"stale"`, kinds.NewContact(MicrosoftContactsServiceID, MicrosoftContactsServiceName, "c1", "Ada", nil, nil)); !errors.Is(err, ErrConflict) {
		t.Fatalf("UpdateMicrosoftContact(412) = %v, want ErrConflict", err)
	}
	if err := c404.DeleteMicrosoftContact(ctx, "c2", `W/"e2"`); !errors.Is(err, shared.ErrHygieneAlreadyApplied) {
		t.Fatalf("DeleteMicrosoftContact(404) = %v, want ErrHygieneAlreadyApplied", err)
	}
	// 7. Read-error classification, HTTP error formatting, cursor helpers, 403 on DELETE, and validation errors.
	if err := classifyMicrosoftContactsReadError(nil); err != nil {
		t.Fatalf("nil ms read err = %v", err)
	}
	if err := classifyMicrosoftContactsReadError(&microsoftHTTPError{op: "list", statusCode: http.StatusForbidden}); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("403 ms read err = %v", err)
	}
	if err := classifyMicrosoftContactsReadError(&microsoftHTTPError{op: "list", statusCode: http.StatusTooManyRequests}); err == nil {
		t.Fatal("expected 429 ms read err")
	}
	if _, ok := asMicrosoftHTTPError(errors.New("plain")); ok {
		t.Fatal("plain error must not match asMicrosoftHTTPError")
	}
	if !isMicrosoftETagConflictBody([]byte(`{"error":{"code":"ErrorIrresolvableConflict"}}`)) {
		t.Fatal("expected ErrorIrresolvableConflict to match")
	}
	if decodeMicrosoftContactApplyCursor("bad").NextIndex != 0 || cursorHasMicrosoftContactProgress(microsoftContactApplyCursor{}, 0) {
		t.Fatal("bad/empty cursor should have no progress")
	}
	cNoTok := NewMicrosoftContactsConnector(newTestHost("https://aegis.example.com"))
	if _, err := cNoTok.DetectHygiene(ctx, DuplicateContactsCheckID, nil); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("missing token DetectHygiene = %v", err)
	}
	if _, err := c404.ApplyHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check ApplyHygiene = %v", err)
	}
	if _, err := c404.DryRunHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check DryRunHygiene = %v", err)
	}
	if _, err := c404.UpdateMicrosoftContact(ctx, "", "", kinds.Contact{}); err == nil {
		t.Fatal("expected error on empty id UpdateMicrosoftContact")
	}
	if err := c404.DeleteMicrosoftContact(ctx, "", ""); err == nil {
		t.Fatal("expected error on empty id DeleteMicrosoftContact")
	}
	mock403del := newMicrosoftContactsMockServer(t, nil)
	mock403del.deleteStatusMap["c1"] = http.StatusForbidden
	c403del, _ := mock403del.connector(t, []string{"Contacts.ReadWrite"})
	if err := c403del.DeleteMicrosoftContact(ctx, "c1", `W/"e1"`); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrMicrosoftContactsWriteForbidden) {
		t.Fatalf("DeleteMicrosoftContact(403) = %v, want ErrHygieneConfig+ErrMicrosoftContactsWriteForbidden", err)
	}
}
