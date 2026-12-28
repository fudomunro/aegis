package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

type googleMockPerson struct {
	ResourceName   string
	ETag           string
	DisplayName    string
	GivenName      string
	FamilyName     string
	Emails         []string
	Phones         []string
	Handles        []string
	Organization   string
	UpdateTime     string
}

type googleContactsMockServer struct {
	mu              sync.Mutex
	server          *httptest.Server
	people          []googleMockPerson
	updateIfMatch   string
	updateStatus    int
	updateBody      string
	deleteStatusMap map[string]int
	deleteRetry     string
	deleteFailCall  int
	deleteCalls     []string
	batchDelCalls   [][]string
	patchedPeople   map[string]googlePeopleCreate
}

func newGoogleContactsMockServer(t *testing.T, people []googleMockPerson) *googleContactsMockServer {
	t.Helper()
	m := &googleContactsMockServer{
		people:          append([]googleMockPerson(nil), people...),
		deleteStatusMap: map[string]int{},
		patchedPeople:   map[string]googlePeopleCreate{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/people/me/connections", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m.mu.Lock()
		conns := make([]map[string]any, 0, len(m.people))
		for _, p := range m.people {
			item := map[string]any{
				"resourceName": p.ResourceName,
				"etag":         p.ETag,
			}
			if p.DisplayName != "" || p.GivenName != "" || p.FamilyName != "" {
				item["names"] = []map[string]any{{
					"displayName": p.DisplayName,
					"givenName":   p.GivenName,
					"familyName":  p.FamilyName,
				}}
			}
			if len(p.Emails) > 0 {
				var es []map[string]any
				for _, e := range p.Emails {
					es = append(es, map[string]any{"value": e})
				}
				item["emailAddresses"] = es
			}
			if len(p.Phones) > 0 {
				var ps []map[string]any
				for _, ph := range p.Phones {
					ps = append(ps, map[string]any{"value": ph})
				}
				item["phoneNumbers"] = ps
			}
			if len(p.Handles) > 0 {
				var hs []map[string]any
				for _, h := range p.Handles {
					hs = append(hs, map[string]any{"value": h})
				}
				item["nicknames"] = hs
			}
			if p.Organization != "" {
				item["organizations"] = []map[string]any{{"name": p.Organization}}
			}
			if p.UpdateTime != "" {
				item["metadata"] = map[string]any{
					"sources": []map[string]any{{"type": "CONTACT", "updateTime": p.UpdateTime}},
				}
			}
			conns = append(conns, item)
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"connections": conns})
	})
	mux.HandleFunc("/people:batchDelete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body googlePeopleBatchDelete
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.batchDelCalls = append(m.batchDelCalls, body.ResourceNames)
		status := m.deleteStatusMap["batch"]
		if status == 0 {
			status = http.StatusOK
			var kept []googleMockPerson
			delSet := map[string]bool{}
			for _, rn := range body.ResourceNames {
				delSet[rn] = true
			}
			for _, p := range m.people {
				if !delSet[p.ResourceName] {
					kept = append(kept, p)
				}
			}
			m.people = kept
		}
		m.mu.Unlock()
		w.WriteHeader(status)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		switch {
		case strings.HasSuffix(p, ":updateContact") && r.Method == http.MethodPatch:
			rn := strings.TrimSuffix(p, ":updateContact")
			ifMatch := r.Header.Get("If-Match")
			var body googlePeopleCreate
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.updateIfMatch = ifMatch
			if m.updateStatus != 0 {
				st, b := m.updateStatus, m.updateBody
				m.mu.Unlock()
				w.WriteHeader(st)
				if b != "" {
					_, _ = w.Write([]byte(b))
				}
				return
			}
			// Simulate etag conflict when If-Match or body etag disagrees with live person.
			for i := range m.people {
				if m.people[i].ResourceName == rn {
					if ifMatch != "" && m.people[i].ETag != "" && ifMatch != m.people[i].ETag {
						m.mu.Unlock()
						w.WriteHeader(http.StatusConflict)
						return
					}
					m.patchedPeople[rn] = body
					if len(body.Names) > 0 {
						m.people[i].DisplayName = body.Names[0].DisplayName
					}
					var emails []string
					for _, e := range body.EmailAddresses {
						emails = append(emails, e.Value)
					}
					m.people[i].Emails = emails
					var phones []string
					for _, ph := range body.PhoneNumbers {
						phones = append(phones, ph.Value)
					}
					m.people[i].Phones = phones
					if len(body.Organizations) > 0 {
						m.people[i].Organization = body.Organizations[0].Name
					}
					var handles []string
					for _, nk := range body.Nicknames {
						handles = append(handles, nk.Value)
					}
					m.people[i].Handles = handles
					newETag := "etag-updated"
					m.people[i].ETag = newETag
					m.mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"resourceName": rn,
						"etag":         newETag,
					})
					return
				}
			}
			m.mu.Unlock()
			http.NotFound(w, r)

		case strings.HasPrefix(p, "people/") && r.Method == http.MethodDelete:
			m.mu.Lock()
			m.deleteCalls = append(m.deleteCalls, p)
			st := m.deleteStatusMap[p]
			if st == 0 && m.deleteFailCall > 0 && len(m.deleteCalls) == m.deleteFailCall {
				ra := m.deleteRetry
				m.mu.Unlock()
				if ra != "" {
					w.Header().Set("Retry-After", ra)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if st != 0 {
				m.mu.Unlock()
				w.WriteHeader(st)
				return
			}
			found := false
			var kept []googleMockPerson
			for _, person := range m.people {
				if person.ResourceName == p {
					found = true
					continue
				}
				kept = append(kept, person)
			}
			m.people = kept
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

func (m *googleContactsMockServer) connector(t *testing.T, scopes []string) (*GoogleContactsConnector, *testHost) {
	t.Helper()
	h := newTestHostWithService(GoogleContactsServiceID, m.server.URL, "https://aegis.example.com")
	h.setToken(GoogleContactsServiceID, "test-tok")
	if scopes != nil {
		h.setTokenScopes(GoogleContactsServiceID, scopes)
	}
	return NewGoogleContactsConnector(h), h
}

func TestGoogleContactsHygiene_SpecDeclaration(t *testing.T) {
	c := NewGoogleContactsConnector(newTestHost("https://aegis.example.com"))
	var _ HygieneProvider = c
	var _ HygieneDryRunner = c

	specs := c.HygieneChecks()
	if err := ValidateHygieneProviderSpecs(GoogleContactsServiceID, specs); err != nil {
		t.Fatalf("ValidateHygieneProviderSpecs: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("got %d specs, want 1", len(specs))
	}
	spec := specs[0]
	if spec.ID != DuplicateContactsCheckID || spec.Service != GoogleContactsServiceID || spec.Kind != "contacts" || !spec.CanApply || !spec.SupportsCanonicalRename {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if len(spec.Rules) != 5 {
		t.Fatalf("expected 5 declared rule fields, got %d: %+v", len(spec.Rules), spec.Rules)
	}
	defaults := shared.DefaultHygieneRules(spec)
	if defaults["match_emails"] != true || defaults["match_phones"] != true || defaults["match_handles"] != true ||
		defaults["match_names"] != false || defaults["require_organization_on_name"] != true {
		t.Fatalf("unexpected rule defaults: %+v", defaults)
	}
	if _, err := shared.ValidateHygieneRules(spec, nil); err != nil {
		t.Fatalf("ValidateHygieneRules(nil): %v", err)
	}

	reg := map[string]ServiceConnector{GoogleContactsServiceID: c}
	found, hp, ok := FindHygieneCheck(reg, GoogleContactsServiceID, DuplicateContactsCheckID)
	if !ok || hp == nil || found.ID != DuplicateContactsCheckID {
		t.Fatalf("FindHygieneCheck = (%+v, %v, %v)", found, hp, ok)
	}
}

func TestGoogleContactsHygiene_DetectSingleServiceRulesAndPreview(t *testing.T) {
	ctx := context.Background()
	mock := newGoogleContactsMockServer(t, []googleMockPerson{
		{
			ResourceName: "people/c1",
			ETag:         "etag-c1",
			DisplayName:  "Ada Lovelace",
			Emails:       []string{"ada@example.com"},
			Phones:       []string{"+1 (555) 100-2000"},
			Organization: "Analytical Engines",
			UpdateTime:   "2026-01-01T00:00:00Z",
		},
		{
			ResourceName: "people/c2",
			ETag:         "etag-c2",
			DisplayName:  "Ada L.",
			Emails:       []string{"ADA@example.com", "ada@work.example"},
			Phones:       []string{"+1-555-900-8000"},
			Handles:      []string{"@ada"},
			UpdateTime:   "2025-12-01T00:00:00Z",
		},
		{
			ResourceName: "people/c3",
			ETag:         "etag-c3",
			DisplayName:  "Alex Kim",
			Emails:       []string{"alex1@acme.example"},
			Organization: "Acme",
		},
		{
			ResourceName: "people/c4",
			ETag:         "etag-c4",
			DisplayName:  "Alex Kim",
			Emails:       []string{"alex2@acme.example"},
			Organization: "Acme",
		},
		{
			ResourceName: "people/c5",
			ETag:         "etag-c5",
			DisplayName:  "Alex Kim",
			Emails:       []string{"alex@globex.example"},
			Organization: "Globex",
		},
	})
	// Single service with contacts.readonly scope — detection must succeed!
	c, _ := mock.connector(t, []string{"https://www.googleapis.com/auth/contacts.readonly"})

	opps, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil {
		t.Fatalf("DetectHygiene(defaults): %v", err)
	}
	if len(opps) != 1 {
		t.Fatalf("expected 1 duplicate group with default rules (match_names=false), got %d: %+v", len(opps), opps)
	}
	opp := opps[0]
	if opp.Service != GoogleContactsServiceID || opp.Kind != "contacts" || opp.CheckID != DuplicateContactsCheckID {
		t.Fatalf("opp identity = %+v", opp)
	}
	if opp.ActionPayload["canonical_id"] != "people/c1" || opp.ActionPayload["confidence"] != kinds.ContactDuplicateConfidenceHigh {
		t.Fatalf("expected people/c1 high-confidence canonical, got payload=%+v", opp.ActionPayload)
	}
	prev, ok := opp.ActionPayload["merged_preview"].(map[string]any)
	if !ok {
		t.Fatalf("expected merged_preview map, got %#v", opp.ActionPayload["merged_preview"])
	}
	emails, _ := shared.AsStringSlice(prev["emails"])
	phones, _ := shared.AsStringSlice(prev["phones"])
	handles, _ := shared.AsStringSlice(prev["handles"])
	if !slices.Equal(emails, []string{"ada@example.com", "ada@work.example"}) {
		t.Fatalf("preview emails = %v", emails)
	}
	if !slices.Equal(phones, []string{"+15551002000", "+15559008000"}) {
		t.Fatalf("preview phones = %v", phones)
	}
	if !slices.Equal(handles, []string{"ada"}) {
		t.Fatalf("preview handles = %v", handles)
	}

	// Enable guarded name matching with organization requirement: Acme Alex Kims match (review), Globex stays separate.
	oppsWithName, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, map[string]any{
		"match_names":                 true,
		"require_organization_on_name": true,
	})
	if err != nil {
		t.Fatalf("DetectHygiene(match_names): %v", err)
	}
	if len(oppsWithName) != 2 {
		t.Fatalf("expected 2 groups with match_names=true + org required, got %d: %+v", len(oppsWithName), oppsWithName)
	}
	var sawReview bool
	for _, o := range oppsWithName {
		if o.ActionPayload["confidence"] == kinds.ContactDuplicateConfidenceReview {
			sawReview = true
		}
	}
	if !sawReview {
		t.Fatalf("expected review-tier name match opportunity: %+v", oppsWithName)
	}

	// Disable match_emails -> email duplicates no longer detected.
	oppsNoEmail, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, map[string]any{"match_emails": false})
	if err != nil {
		t.Fatalf("DetectHygiene(match_emails=false): %v", err)
	}
	if len(oppsNoEmail) != 0 {
		t.Fatalf("expected 0 groups when match_emails=false and match_names=false, got %+v", oppsNoEmail)
	}

	// Invalid check ID and invalid rule return expected errors.
	if _, err := c.DetectHygiene(ctx, "other-check", nil); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("unknown check err = %v, want ErrHygieneCheckNotFound", err)
	}
	if _, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, map[string]any{"bogus": true}); !errors.Is(err, shared.ErrHygieneConfig) {
		t.Fatalf("unknown rule err = %v, want ErrHygieneConfig", err)
	}
}

func TestGoogleContactsHygiene_ApplyMergeDeleteAndHelpers(t *testing.T) {
	ctx := context.Background()
	mock := newGoogleContactsMockServer(t, []googleMockPerson{
		{
			ResourceName: "people/c1",
			ETag:         "etag-c1",
			DisplayName:  "Ada Lovelace",
			Emails:       []string{"ada@example.com"},
			Phones:       []string{"+15550100"},
			Organization: "Analytical Engines",
		},
		{
			ResourceName: "people/c2",
			ETag:         "etag-c2",
			DisplayName:  "Ada L.",
			Emails:       []string{"ada@example.com", "ada@work.example"},
			Handles:      []string{"@ada"},
		},
		{
			ResourceName: "people/c3",
			ETag:         "etag-c3",
			DisplayName:  "Ada Lovelace Dup",
			Emails:       []string{"ada@example.com"},
		},
	})
	c, _ := mock.connector(t, []string{"https://www.googleapis.com/auth/contacts"})

	opps, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(opps) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v)", opps, err)
	}
	opp := opps[0]

	// DryRunHygiene must validate without mutating upstream.
	dryRes, err := c.DryRunHygiene(ctx, opp)
	if err != nil || dryRes.Applied || !dryRes.Done {
		t.Fatalf("DryRunHygiene = (%+v, %v)", dryRes, err)
	}
	mock.mu.Lock()
	if len(mock.patchedPeople) != 0 || len(mock.deleteCalls) != 0 {
		t.Fatalf("dry run mutated upstream: patched=%v deleted=%v", mock.patchedPeople, mock.deleteCalls)
	}
	mock.mu.Unlock()

	// ApplyHygiene patches canonical with If-Match and deletes both duplicates.
	res, err := c.ApplyHygiene(ctx, opp)
	if err != nil || !res.Applied || !res.Done || res.AlreadyApplied {
		t.Fatalf("ApplyHygiene = (%+v, %v)", res, err)
	}
	mock.mu.Lock()
	if mock.updateIfMatch != "etag-c1" {
		t.Fatalf("update If-Match = %q, want etag-c1", mock.updateIfMatch)
	}
	patched := mock.patchedPeople["people/c1"]
	var gotEmails []string
	for _, e := range patched.EmailAddresses {
		gotEmails = append(gotEmails, e.Value)
	}
	if !slices.Equal(gotEmails, []string{"ada@example.com", "ada@work.example"}) || len(patched.PhoneNumbers) != 1 {
		t.Fatalf("patched canonical body = %+v", patched)
	}
	if len(mock.deleteCalls) != 2 {
		t.Fatalf("deleteCalls = %v, want 2", mock.deleteCalls)
	}
	if len(mock.people) != 1 || mock.people[0].ResourceName != "people/c1" {
		t.Fatalf("surviving people = %+v, want only people/c1", mock.people)
	}
	mock.mu.Unlock()

	// Applying the same opportunity again when duplicates are already gone is idempotent.
	resAgain, err := c.ApplyHygiene(ctx, opp)
	if err != nil || !resAgain.Applied || !resAgain.AlreadyApplied {
		t.Fatalf("idempotent re-apply = (%+v, %v), want Applied=true AlreadyApplied=true", resAgain, err)
	}

	// Direct helper coverage: DeleteGoogleContact (204, 404 idempotent, 403, 401) and BatchDeleteGoogleContacts.
	if err := c.DeleteGoogleContact(ctx, "people/c2"); !errors.Is(err, shared.ErrHygieneAlreadyApplied) {
		t.Fatalf("DeleteGoogleContact(404) = %v, want ErrHygieneAlreadyApplied", err)
	}
	mock.mu.Lock()
	mock.deleteStatusMap["people/c1"] = http.StatusForbidden
	mock.mu.Unlock()
	if err := c.DeleteGoogleContact(ctx, "people/c1"); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrGoogleContactsWriteForbidden) {
		t.Fatalf("DeleteGoogleContact(403) = %v, want ErrHygieneConfig+ErrGoogleContactsWriteForbidden", err)
	}

	mock2 := newGoogleContactsMockServer(t, []googleMockPerson{
		{ResourceName: "people/b1", ETag: "e1", DisplayName: "B1"},
		{ResourceName: "people/b2", ETag: "e2", DisplayName: "B2"},
	})
	c2, _ := mock2.connector(t, []string{"https://www.googleapis.com/auth/contacts"})
	if err := c2.BatchDeleteGoogleContacts(ctx, []string{"people/b1", "b2"}); err != nil {
		t.Fatalf("BatchDeleteGoogleContacts: %v", err)
	}
	mock2.mu.Lock()
	if len(mock2.batchDelCalls) != 1 || len(mock2.people) != 0 {
		t.Fatalf("batchDelete result: calls=%v remaining=%+v", mock2.batchDelCalls, mock2.people)
	}
	mock2.mu.Unlock()
}

func TestGoogleContactsHygiene_EtagConflictAndReadOnlyScope(t *testing.T) {
	ctx := context.Background()

	// 1. Live canonical etag drift aborts cleanly with ErrConflict and zero writes.
	mockDrift := newGoogleContactsMockServer(t, []googleMockPerson{
		{ResourceName: "people/c1", ETag: "etag-live-newer", DisplayName: "Ada Lovelace", Emails: []string{"ada@example.com"}},
		{ResourceName: "people/c2", ETag: "etag-c2", DisplayName: "Ada L.", Emails: []string{"ada@example.com", "ada@work.example"}},
	})
	cDrift, _ := mockDrift.connector(t, []string{"https://www.googleapis.com/auth/contacts"})
	storedOpp := shared.CleanupOpportunity{
		Service: GoogleContactsServiceID,
		Kind:    "contacts",
		CheckID: DuplicateContactsCheckID,
		Summary: "Merge duplicate Ada",
		ActionPayload: map[string]any{
			"canonical_id":   "people/c1",
			"canonical_name": "Ada Lovelace",
			"canonical_etag": "etag-stale-detected",
			"duplicate_ids":  []string{"people/c2"},
			"duplicate_etags": map[string]any{
				"people/c2": "etag-c2",
			},
		},
	}
	if _, err := cDrift.ApplyHygiene(ctx, storedOpp); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on live etag drift, got %v", err)
	}
	mockDrift.mu.Lock()
	if len(mockDrift.patchedPeople) != 0 || len(mockDrift.deleteCalls) != 0 {
		t.Fatalf("etag drift must make zero writes/deletes")
	}
	mockDrift.mu.Unlock()

	// 2. Upstream 409 on PATCH aborts with ErrConflict without deleting duplicates.
	mock409 := newGoogleContactsMockServer(t, []googleMockPerson{
		{
			ResourceName: "people/c1",
			ETag:         "etag-c1",
			DisplayName:  "Ada Lovelace",
			Emails:       []string{"ada@example.com"},
			Phones:       []string{"+15550100"},
			Organization: "Analytical Engines",
		},
		{
			ResourceName: "people/c2",
			ETag:         "etag-c2",
			DisplayName:  "Ada L.",
			Emails:       []string{"ada@example.com", "ada@work.example"},
		},
	})
	mock409.updateStatus = http.StatusConflict
	c409, _ := mock409.connector(t, []string{"https://www.googleapis.com/auth/contacts"})
	opp409, err := c409.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(opp409) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v)", opp409, err)
	}
	if _, err := c409.ApplyHygiene(ctx, opp409[0]); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on upstream 409, got %v", err)
	}
	mock409.mu.Lock()
	if len(mock409.deleteCalls) != 0 || len(mock409.people) != 2 {
		t.Fatalf("upstream 409 must not delete duplicates: deletes=%v people=%d", mock409.deleteCalls, len(mock409.people))
	}
	mock409.mu.Unlock()

	// 3. Read-only scope (contacts.readonly): detection succeeds, apply & dry-run fail cleanly with actionable scope guidance.
	mockRO := newGoogleContactsMockServer(t, []googleMockPerson{
		{
			ResourceName: "people/c1",
			ETag:         "etag-c1",
			DisplayName:  "Ada Lovelace",
			Emails:       []string{"ada@example.com"},
			Phones:       []string{"+15550100"},
			Organization: "Analytical Engines",
		},
		{
			ResourceName: "people/c2",
			ETag:         "etag-c2",
			DisplayName:  "Ada L.",
			Emails:       []string{"ada@example.com", "ada@work.example"},
		},
	})
	cRO, _ := mockRO.connector(t, []string{"https://www.googleapis.com/auth/contacts.readonly"})
	oppsRO, err := cRO.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(oppsRO) != 1 {
		t.Fatalf("DetectHygiene under contacts.readonly = (%+v, %v), want 1 opp and nil err", oppsRO, err)
	}
	if _, err := cRO.ApplyHygiene(ctx, oppsRO[0]); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrGoogleContactsWriteForbidden) {
		t.Fatalf("ApplyHygiene under contacts.readonly = %v, want ErrHygieneConfig + ErrGoogleContactsWriteForbidden", err)
	}
	if _, err := cRO.DryRunHygiene(ctx, oppsRO[0]); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrGoogleContactsWriteForbidden) {
		t.Fatalf("DryRunHygiene under contacts.readonly = %v, want ErrHygieneConfig + ErrGoogleContactsWriteForbidden", err)
	}

	// 4. Upstream 403 (when token scopes not locally recorded) also surfaces ErrHygieneConfig + ErrGoogleContactsWriteForbidden.
	mock403 := newGoogleContactsMockServer(t, []googleMockPerson{
		{
			ResourceName: "people/c1",
			ETag:         "etag-c1",
			DisplayName:  "Ada Lovelace",
			Emails:       []string{"ada@example.com"},
			Phones:       []string{"+15550100"},
			Organization: "Analytical Engines",
		},
		{
			ResourceName: "people/c2",
			ETag:         "etag-c2",
			DisplayName:  "Ada L.",
			Emails:       []string{"ada@example.com", "ada@work.example"},
		},
	})
	mock403.updateStatus = http.StatusForbidden
	c403, _ := mock403.connector(t, nil)
	opps403, err := c403.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(opps403) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v)", opps403, err)
	}
	if _, err := c403.ApplyHygiene(ctx, opps403[0]); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrGoogleContactsWriteForbidden) {
		t.Fatalf("ApplyHygiene on upstream 403 = %v, want ErrHygieneConfig + ErrGoogleContactsWriteForbidden", err)
	}

	// 5. Upstream 429 with Retry-After returns HygieneRetryAfter and resumes cleanly without re-deleting.
	mock429 := newGoogleContactsMockServer(t, []googleMockPerson{
		{
			ResourceName: "people/c1",
			ETag:         "etag-c1",
			DisplayName:  "Ada Lovelace",
			Emails:       []string{"ada@example.com"},
			Phones:       []string{"+15550100"},
			Organization: "Analytical Engines",
		},
		{
			ResourceName: "people/c2",
			ETag:         "etag-c2",
			DisplayName:  "Ada L.",
			Emails:       []string{"ada@example.com", "ada@work.example"},
		},
		{
			ResourceName: "people/c3",
			ETag:         "etag-c3",
			DisplayName:  "Ada L. 2",
			Emails:       []string{"ada@example.com"},
		},
	})
	mock429.deleteFailCall = 2
	mock429.deleteRetry = "15"
	c429, _ := mock429.connector(t, []string{"https://www.googleapis.com/auth/contacts"})
	opps429, err := c429.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(opps429) != 1 {
		t.Fatalf("DetectHygiene(429) = (%+v, %v)", opps429, err)
	}
	step1, err := c429.ApplyHygiene(ctx, opps429[0])
	if err != nil || !step1.Applied || step1.Done || step1.NextCursor == "" || step1.RetryAfter != 15*time.Second {
		t.Fatalf("429 partial step = (%+v, %v)", step1, err)
	}
	// Resume with returned cursor completes remaining duplicate without re-deleting first.
	mock429.mu.Lock()
	mock429.deleteFailCall = 0
	mock429.mu.Unlock()
	resumed, err := c429.ApplyHygiene(shared.WithHygieneApplyCursor(ctx, step1.NextCursor), opps429[0])
	if err != nil || !resumed.Applied || !resumed.Done {
		t.Fatalf("429 resumed step = (%+v, %v)", resumed, err)
	}
	mock429.mu.Lock()
	if len(mock429.deleteCalls) != 3 || mock429.deleteCalls[0] != "people/c2" || mock429.deleteCalls[1] != "people/c3" || mock429.deleteCalls[2] != "people/c3" {
		t.Fatalf("expected [people/c2 people/c3 people/c3] across 429+resume, got %v", mock429.deleteCalls)
	}
	mock429.mu.Unlock()

	// 6. Read-error classification, HTTP error formatting, cursor helpers, and missing token / bad payload validation.
	if err := classifyGoogleContactsReadError(nil); err != nil {
		t.Fatalf("nil read err = %v", err)
	}
	if err := classifyGoogleContactsReadError(&googleHTTPError{op: "list", statusCode: http.StatusUnauthorized}); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("401 read err = %v", err)
	}
	if err := classifyGoogleContactsReadError(&googleHTTPError{op: "list", statusCode: http.StatusTooManyRequests}); err == nil {
		t.Fatal("expected 429 read err")
	}
	if (&googleHTTPError{}).Error() != "google people request returned 0" {
		t.Fatalf("empty googleHTTPError = %q", (&googleHTTPError{}).Error())
	}
	if (&googleHTTPError{op: "list", statusCode: 500, detail: "boom"}).Error() != "google people list returned 500: boom" {
		t.Fatalf("detail googleHTTPError = %q", (&googleHTTPError{op: "list", statusCode: 500, detail: "boom"}).Error())
	}
	if !isGoogleETagConflictBody([]byte("FAILED_PRECONDITION: stale")) {
		t.Fatal("expected FAILED_PRECONDITION to count as etag conflict body")
	}
	if decodeGoogleContactApplyCursor("not-json").NextIndex != 0 {
		t.Fatal("bad cursor should decode to zero state")
	}
	if cursorHasGoogleContactProgress(googleContactApplyCursor{}, 0) {
		t.Fatal("empty cursor has no progress")
	}

	cNoTok := NewGoogleContactsConnector(newTestHost("https://aegis.example.com"))
	if _, err := cNoTok.DetectHygiene(ctx, DuplicateContactsCheckID, nil); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("missing token DetectHygiene = %v", err)
	}
	if _, err := cNoTok.ApplyHygiene(ctx, shared.CleanupOpportunity{CheckID: DuplicateContactsCheckID}); !errors.Is(err, shared.ErrHygieneConfig) {
		t.Fatalf("empty payload ApplyHygiene = %v, want ErrHygieneConfig", err)
	}
	if _, err := c429.ApplyHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check ApplyHygiene = %v", err)
	}
	if _, err := c429.DryRunHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check DryRunHygiene = %v", err)
	}
	if err := c429.BatchDeleteGoogleContacts(ctx, nil); err == nil {
		t.Fatal("expected error on empty BatchDeleteGoogleContacts")
	}
}
