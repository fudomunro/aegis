package syncjobs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/shared"
)

// Verifies that applying duplicate-contacts hygiene cleanups through syncjobs
// invalidates the contacts library kind cache and the targeted service cache,
// writes redacted sync audit events, and fails terminally without retrying on
// read-only OAuth tokens (issue #437).

func runContactHygieneApplyCacheInvalidationCase(t *testing.T, serviceID string, conn connectors.ServiceConnector, opp shared.CleanupOpportunity) {
	t.Helper()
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
	jobStore, err := OpenJobStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })

	if _, err := hygStore.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: serviceID,
		CheckID: connectors.DuplicateContactsCheckID,
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	h := newFixtureHost("https://aegis.example.com")
	h.services[serviceID] = fixtureService{Name: serviceID, Action: "inject"}
	h.connectors[serviceID] = conn
	h.syncGroups["contacts"] = fixtureSyncGroup{hub: serviceID}

	runners := &Runners{
		Jobs:       jobStore,
		Hygiene:    hygStore,
		Host:       h,
		Connectors: h.connectors,
	}
	reg := NewRunnerRegistry()
	runners.Register(reg)
	worker := NewSyncWorker(jobStore, reg, SyncWorkerOptions{Workers: 1})

	// 1. Detect opportunities via hygiene_check job.
	chkJob, err := EnqueueHygieneCheck(jobStore, "contacts", serviceID, connectors.DuplicateContactsCheckID)
	if err != nil {
		t.Fatal(err)
	}
	if !worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected hygiene_check job to run")
	}
	gotChk, _ := jobStore.GetByID(chkJob.ID)
	if gotChk.State != SyncJobSucceeded {
		t.Fatalf("hygiene_check = %+v (err=%s), want succeeded", gotChk, gotChk.LastError)
	}
	opps := hygStore.ListOpportunities(hygiene.OpportunityFilter{Service: serviceID, CheckID: connectors.DuplicateContactsCheckID})
	if len(opps) != 1 {
		t.Fatalf("detected opportunities = %d, want 1 (input=%+v)", len(opps), opp)
	}
	stored := opps[0]

	// 2. Dry-run apply must NOT invalidate contacts or service caches.
	dryJob, err := EnqueueHygieneApply(jobStore, "contacts", stored, stored.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	if !worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected dry-run hygiene_apply to run")
	}
	gotDry, _ := jobStore.GetByID(dryJob.ID)
	if gotDry.State != SyncJobSucceeded {
		t.Fatalf("dry-run job = %+v (err=%s), want succeeded", gotDry, gotDry.LastError)
	}
	if len(h.invalidatedKinds) != 0 || len(h.invalidatedServices) != 0 {
		t.Fatalf("dry-run must not invalidate caches: kinds=%v services=%v", h.invalidatedKinds, h.invalidatedServices)
	}

	// 3. Approved real apply MUST invalidate contacts library kind + service caches and audit completion.
	_, applyJob, err := ApproveAndEnqueueHygieneApply(hygStore, jobStore, "contacts", stored, stored.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if !worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected approved hygiene_apply to run")
	}
	gotApply, _ := jobStore.GetByID(applyJob.ID)
	if gotApply.State != SyncJobSucceeded {
		t.Fatalf("apply job = %+v (err=%s), want succeeded", gotApply, gotApply.LastError)
	}
	if !slices.Contains(h.invalidatedKinds, "contacts") {
		t.Fatalf("expected InvalidateLibraryKind(\"contacts\"), got %v", h.invalidatedKinds)
	}
	if !slices.Contains(h.invalidatedServices, serviceID) {
		t.Fatalf("expected InvalidateService(%q), got %v", serviceID, h.invalidatedServices)
	}
	var sawCompletedAudit bool
	for _, a := range h.syncAudits {
		if a.target == serviceID+"/"+connectors.DuplicateContactsCheckID && a.kind == "contacts" && a.action == "hygiene.apply.completed" && a.allowed {
			sawCompletedAudit = true
		}
	}
	if !sawCompletedAudit {
		t.Fatalf("expected hygiene.apply.completed audit, got %+v", h.syncAudits)
	}
}

func TestContactsHygieneRunner_CacheInvalidationForGoogleCardDAVAndMicrosoft(t *testing.T) {
	t.Run("google", func(t *testing.T) {
		var mu sync.Mutex
		people := []map[string]any{
			{
				"resourceName":   "people/c1",
				"etag":           "e1",
				"names":          []map[string]any{{"displayName": "Ada Lovelace"}},
				"emailAddresses": []map[string]any{{"value": "ada@example.com"}},
				"phoneNumbers":   []map[string]any{{"value": "+15550100"}},
				"organizations":  []map[string]any{{"name": "Analytical Engines"}},
			},
			{
				"resourceName":   "people/c2",
				"etag":           "e2",
				"names":          []map[string]any{{"displayName": "Ada L."}},
				"emailAddresses": []map[string]any{{"value": "ada@example.com"}, {"value": "ada@work.example"}},
			},
		}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/people/me/connections":
				_ = json.NewEncoder(w).Encode(map[string]any{"connections": people})
			case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, ":updateContact"):
				_, _ = w.Write([]byte(`{"resourceName":"people/c1","etag":"e1-new"}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/people/c2":
				people = people[:1]
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newFixtureHost("https://aegis.example.com")
		h.services[connectors.GoogleContactsServiceID] = fixtureService{Action: "inject", Endpoint: ts.URL}
		h.tokens[connectors.GoogleContactsServiceID] = "tok"
		h.tokenScopes[connectors.GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
		conn := connectors.NewGoogleContactsConnector(h)
		runContactHygieneApplyCacheInvalidationCase(t, connectors.GoogleContactsServiceID, conn, shared.CleanupOpportunity{})
	})

	t.Run("dav-contacts", func(t *testing.T) {
		var mu sync.Mutex
		base := "/dav/addressbooks/alice/default/"
		vcards := map[string]string{
			base + "ada.vcf":     "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada Lovelace\r\nEMAIL:ada@example.com\r\nTEL:+15550100\r\nORG:Analytical Engines\r\nEND:VCARD\r\n",
			base + "ada-dup.vcf": "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada L.\r\nEMAIL:ada@example.com\r\nEMAIL:ada@work.example\r\nEND:VCARD\r\n",
		}
		etags := map[string]string{base + "ada.vcf": `"e1"`, base + "ada-dup.vcf": `"e2"`}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch r.Method {
			case "PROPFIND":
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>` + base + `</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><c:addressbook/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`))
			case "REPORT":
				w.Header().Set("Content-Type", "application/xml")
				var sb strings.Builder
				sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav">`)
				for href, body := range vcards {
					esc := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(body, "&", "&amp;"), "<", "&lt;"), ">", "&gt;")
					sb.WriteString(`<d:response><d:href>` + href + `</d:href><d:propstat><d:prop><d:getetag>` + etags[href] + `</d:getetag><c:address-data>` + esc + `</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
				}
				sb.WriteString(`</d:multistatus>`)
				_, _ = w.Write([]byte(sb.String()))
			case http.MethodPut:
				etags[r.URL.Path] = `"e1-new"`
				w.Header().Set("ETag", `"e1-new"`)
				w.WriteHeader(http.StatusNoContent)
			case http.MethodDelete:
				delete(vcards, r.URL.Path)
				delete(etags, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newFixtureHost("https://aegis.example.com")
		h.services[connectors.CardDAVServiceID] = fixtureService{
			Action:   "inject",
			Endpoint: ts.URL + base,
			Headers:  map[string]string{"X-DAV-Username": "alice", "X-DAV-Password": "pw"},
		}
		conn := connectors.NewCardDAVConnector(h)
		runContactHygieneApplyCacheInvalidationCase(t, connectors.CardDAVServiceID, conn, shared.CleanupOpportunity{})
	})

	t.Run("microsoft-contacts", func(t *testing.T) {
		var mu sync.Mutex
		contacts := []map[string]any{
			{
				"id":              "c1",
				"@odata.etag":     `W/"e1"`,
				"displayName":     "Ada Lovelace",
				"emailAddresses":  []map[string]any{{"address": "ada@example.com"}},
				"businessPhones":  []string{"+15550100"},
				"companyName":     "Analytical Engines",
			},
			{
				"id":             "c2",
				"@odata.etag":    `W/"e2"`,
				"displayName":    "Ada L.",
				"emailAddresses": []map[string]any{{"address": "ada@example.com"}, {"address": "ada@work.example"}},
			},
		}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/me/contacts":
				_ = json.NewEncoder(w).Encode(map[string]any{"value": contacts})
			case r.Method == http.MethodPatch && r.URL.Path == "/me/contacts/c1":
				_, _ = w.Write([]byte(`{"id":"c1","@odata.etag":"W/\"e1-new\""}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/me/contacts/c2":
				contacts = contacts[:1]
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newFixtureHost("https://aegis.example.com")
		h.services[connectors.MicrosoftContactsServiceID] = fixtureService{Action: "inject", Endpoint: ts.URL}
		h.tokens[connectors.MicrosoftContactsServiceID] = "tok"
		h.tokenScopes[connectors.MicrosoftContactsServiceID] = []string{"Contacts.ReadWrite"}
		conn := connectors.NewMicrosoftContactsConnector(h)
		runContactHygieneApplyCacheInvalidationCase(t, connectors.MicrosoftContactsServiceID, conn, shared.CleanupOpportunity{})
	})
}

func TestContactsHygieneRunner_ReadOnlyScopeFailsTerminally(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value": []map[string]any{
				{"id": "c1", "@odata.etag": `W/"e1"`, "displayName": "Ada Lovelace", "emailAddresses": []map[string]any{{"address": "ada@example.com"}}, "businessPhones": []string{"+15550100"}, "companyName": "Analytical Engines"},
				{"id": "c2", "@odata.etag": `W/"e2"`, "displayName": "Ada L.", "emailAddresses": []map[string]any{{"address": "ada@example.com"}, {"address": "ada@work.example"}}},
			},
		})
	}))
	defer ts.Close()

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
	jobStore, err := OpenJobStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })

	if _, err := hygStore.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: connectors.MicrosoftContactsServiceID,
		CheckID: connectors.DuplicateContactsCheckID,
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	h := newFixtureHost("https://aegis.example.com")
	h.services[connectors.MicrosoftContactsServiceID] = fixtureService{Action: "inject", Endpoint: ts.URL}
	h.tokens[connectors.MicrosoftContactsServiceID] = "ro-tok"
	h.tokenScopes[connectors.MicrosoftContactsServiceID] = []string{"Contacts.Read"}
	conn := connectors.NewMicrosoftContactsConnector(h)
	h.connectors[connectors.MicrosoftContactsServiceID] = conn

	runners := &Runners{Jobs: jobStore, Hygiene: hygStore, Host: h, Connectors: h.connectors}
	reg := NewRunnerRegistry()
	runners.Register(reg)
	worker := NewSyncWorker(jobStore, reg, SyncWorkerOptions{Workers: 1})

	// Detection succeeds with Contacts.Read!
	chkJob, err := EnqueueHygieneCheck(jobStore, "contacts", connectors.MicrosoftContactsServiceID, connectors.DuplicateContactsCheckID)
	if err != nil || !worker.RunOnce(context.Background(), "w1") {
		t.Fatalf("detection under Contacts.Read failed: err=%v job=%+v", err, chkJob)
	}
	opps := hygStore.ListOpportunities(hygiene.OpportunityFilter{Service: connectors.MicrosoftContactsServiceID})
	if len(opps) != 1 {
		t.Fatalf("expected 1 detected opportunity under Contacts.Read, got %d", len(opps))
	}

	// Approval fails terminally without retrying and with actionable Contacts.ReadWrite scope guidance.
	_, applyJob, err := ApproveAndEnqueueHygieneApply(hygStore, jobStore, "contacts", opps[0], opps[0].Revision)
	if err != nil || !worker.RunOnce(context.Background(), "w1") {
		t.Fatalf("apply execution failed to run: err=%v job=%+v", err, applyJob)
	}
	gotJob, _ := jobStore.GetByID(applyJob.ID)
	if gotJob.State != SyncJobFailed || gotJob.LastErrorClass != SyncErrorClassTerminal || gotJob.Attempts != 1 {
		t.Fatalf("expected terminal job failure for read-only scope, got %+v", gotJob)
	}
	failedOpp, _ := hygStore.GetOpportunity(opps[0].ID)
	if failedOpp.Status != shared.HygieneStatusFailed || !strings.Contains(failedOpp.Error, "Contacts.ReadWrite") {
		t.Fatalf("expected failed opp with Contacts.ReadWrite guidance, got %+v", failedOpp)
	}
}
