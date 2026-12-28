package core

import (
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
	"github.com/fudomunro/aegis/internal/core/audit"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/core/metrics"
	"github.com/fudomunro/aegis/internal/core/tokens"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

func wireHygieneHubWithStores(t *testing.T) (*Server, *hygiene.Store, *audit.Log) {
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
	auditLog, err := audit.Open(filepath.Join(dir, "audit_log.db"), 30)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })
	tokStore, err := tokens.NewStoreWithIterations("", "test-pass", 1000)
	if err != nil {
		t.Fatal(err)
	}

	srv := adminSplitServer(t)
	srv.copyLedger = ledger
	srv.hygiene = hygStore
	srv.syncJobs = jobStore
	srv.syncSchedules = schedStore
	srv.audit = auditLog
	srv.tokens = tokStore
	srv.cache = shared.NewCache()
	srv.mbCache = shared.NewCache()
	srv.prom = metrics.NewPromMetrics("test", "abc123")
	srv.metrics = metrics.NewAccessMetrics(64)
	srv.syncRunners = newSyncRunnerRegistry(srv)
	srv.syncWorker = syncjobs.NewSyncWorker(srv.syncJobs, srv.syncRunners, syncjobs.SyncWorkerOptions{
		Workers:   1,
		Prom:      srv.prom,
		Schedules: srv.syncSchedules,
	})
	return srv, hygStore, auditLog
}

func TestContactsHygiene_EndToEndGoogleSingleServiceCacheInvalidationRedactedAuditAndReadOnlyScope(t *testing.T) {
	var (
		mu            sync.Mutex
		people        = []map[string]any{
			{
				"resourceName":   "people/c1",
				"etag":           "etag-1",
				"names":          []map[string]any{{"displayName": "Ada Lovelace"}},
				"emailAddresses": []map[string]any{{"value": "ada@example.com"}},
				"phoneNumbers":   []map[string]any{{"value": "+15550100"}},
				"organizations":  []map[string]any{{"name": "Analytical Engines"}},
			},
			{
				"resourceName":   "people/c2",
				"etag":           "etag-2",
				"names":          []map[string]any{{"displayName": "Ada L."}},
				"emailAddresses": []map[string]any{{"value": "ada@example.com"}, {"value": "ada@work.example"}},
			},
		}
		patchedCount int
		deletedPaths []string
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/people/me/connections", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		cp := append([]map[string]any(nil), people...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"connections": cp})
	})
	mux.HandleFunc("/people/", func(w http.ResponseWriter, r *http.Request) {
		rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/people/"), "/")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPatch && strings.HasSuffix(rel, ":updateContact"):
			patchedCount++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resourceName":"people/c1","etag":"etag-1-new"}`))
		case r.Method == http.MethodDelete:
			deletedPaths = append(deletedPaths, rel)
			var kept []map[string]any
			for _, p := range people {
				if p["resourceName"] != "people/"+rel {
					kept = append(kept, p)
				}
			}
			people = kept
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	// Only ONE contact service ("google") is connected — single-service hygiene must work on its own!
	srv, hygStore, auditLog := wireHygieneHubWithStores(t)
	srv.config.EnsureService(Service{
		ID:          connectors.GoogleContactsServiceID,
		Name:        connectors.GoogleContactsServiceName,
		Action:      "inject",
		Endpoint:    upstream.URL,
		OAuthScopes: []string{"https://www.googleapis.com/auth/contacts"},
	})
	_ = srv.tokens.Save("google", &tokens.OAuthToken{
		AccessToken:  "google-rw-tok",
		RefreshToken: "rt",
		Expiry:       time.Now().Add(time.Hour),
		Scopes:       []string{"https://www.googleapis.com/auth/contacts"},
	})
	gConn := connectors.NewGoogleContactsConnector(srv)
	srv.connectors[connectors.GoogleContactsServiceID] = gConn

	// 1. Discover google/duplicate-contacts generically on /v1/admin/hygiene/checks.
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
	if chk.Service != "google" || chk.CheckID != "duplicate-contacts" || chk.Kind != "contacts" || !chk.CanApply || len(chk.Rules) != 5 {
		t.Fatalf("declared google check = %+v", chk)
	}

	// 2. Enable check, run detection, verify opportunity & merged preview.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/google/duplicate-contacts", "admin-key", `{"enabled":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT check = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/google/duplicate-contacts/run", "admin-key", `{}`))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("POST run = %d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/opportunities?service=google", "admin-key", ""))
	var oppResp struct {
		Opportunities []admin.HygieneOpportunityView `json:"opportunities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &oppResp); err != nil || len(oppResp.Opportunities) != 1 {
		t.Fatalf("oppResp = %+v err=%v", oppResp, err)
	}
	opp := oppResp.Opportunities[0]

	// 3. Dry run leaves upstream and caches untouched.
	srv.cache.Set("library:contacts|agg", "cached-contacts", time.Minute)
	srv.cache.Set("google:/me/contacts", "cached-google", time.Minute)
	srv.cache.Set("other:/keep", "keep-me", time.Minute)

	dryBody, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opp.Revision, DryRun: true})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", "admin-key", string(dryBody)))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("dry run = %d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	if patchedCount != 0 || len(deletedPaths) != 0 {
		t.Fatalf("dry run mutated upstream: patched=%d deleted=%v", patchedCount, deletedPaths)
	}
	mu.Unlock()
	if _, ok := srv.cache.Get("library:contacts|agg"); !ok {
		t.Fatal("dry run must not invalidate contacts library cache")
	}

	// 4. Real approve patches canonical, deletes duplicate, invalidates contacts & google caches, keeps unrelated cache, writes redacted audit.
	appBody, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opp.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opp.ID+"/approve", "admin-key", string(appBody)))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("approve = %d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	if patchedCount != 1 || len(deletedPaths) != 1 || deletedPaths[0] != "c2" {
		t.Fatalf("upstream mutations: patched=%d deleted=%v", patchedCount, deletedPaths)
	}
	mu.Unlock()
	if _, ok := hygStore.GetOpportunity(opp.ID); !ok {
		t.Fatal("opportunity missing")
	} else if cur, _ := hygStore.GetOpportunity(opp.ID); cur.Status != shared.HygieneStatusApplied {
		t.Fatalf("opportunity status = %q, want applied", cur.Status)
	}
	if _, ok := srv.cache.Get("library:contacts|agg"); ok {
		t.Fatal("contacts library cache must be invalidated after duplicate-contacts apply")
	}
	if _, ok := srv.cache.Get("google:/me/contacts"); ok {
		t.Fatal("google service cache must be invalidated after duplicate-contacts apply")
	}
	if v, ok := srv.cache.Get("other:/keep"); !ok || v != "keep-me" {
		t.Fatalf("unrelated cache must survive: (%q, %v)", v, ok)
	}

	// Redacted audit log: hygiene.apply.completed recorded, zero contact PII leaked.
	rows, err := auditLog.List(audit.Filter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var sawCompleted bool
	for _, r := range rows {
		if r.Reason == "hygiene.apply.completed" && r.Target == "google/duplicate-contacts" && r.Surface == metrics.MetricSurfaceSync {
			sawCompleted = true
		}
		combined := r.Target + " " + r.Reason + " " + r.Agent
		for _, pii := range []string{"Ada", "Lovelace", "ada@example.com", "google-rw-tok"} {
			if strings.Contains(combined, pii) {
				t.Fatalf("audit row leaked contact PII/token %q: %+v", pii, r)
			}
		}
	}
	if !sawCompleted {
		t.Fatalf("missing redacted hygiene.apply.completed audit row: %+v", rows)
	}

	// 5. Read-only Google token (contacts.readonly): detection and /me/contacts STILL work, apply fails cleanly with scope guidance!
	mu.Lock()
	people = []map[string]any{
		{
			"resourceName":   "people/r1",
			"etag":           "er1",
			"names":          []map[string]any{{"displayName": "Grace Hopper"}},
			"emailAddresses": []map[string]any{{"value": "grace@example.com"}},
			"phoneNumbers":   []map[string]any{{"value": "+15550200"}},
			"organizations":  []map[string]any{{"name": "USN"}},
		},
		{
			"resourceName":   "people/r2",
			"etag":           "er2",
			"names":          []map[string]any{{"displayName": "Grace H."}},
			"emailAddresses": []map[string]any{{"value": "grace@example.com"}, {"value": "grace@usn.example"}},
		},
	}
	mu.Unlock()
	srv.config.mu.Lock()
	for i := range srv.config.Services {
		if srv.config.Services[i].ID == connectors.GoogleContactsServiceID {
			srv.config.Services[i].OAuthScopes = []string{"https://www.googleapis.com/auth/contacts.readonly"}
		}
	}
	srv.config.mu.Unlock()
	_ = srv.tokens.Save("google", &tokens.OAuthToken{
		AccessToken:  "google-ro-tok",
		RefreshToken: "rt",
		Expiry:       time.Now().Add(time.Hour),
		Scopes:       []string{"https://www.googleapis.com/auth/contacts.readonly"},
	})
	srv.invalidateLibraryKind("contacts")

	// Agent /me/contacts stays healthy and strictly read-only.
	libReq := httptest.NewRequest(http.MethodGet, "/me/contacts", nil)
	libW := httptest.NewRecorder()
	srv.library().LibraryHandler("contacts")(libW, libReq)
	if libW.Code != http.StatusOK {
		t.Fatalf("GET /me/contacts under contacts.readonly = %d body=%s", libW.Code, libW.Body.String())
	}
	var ctList kinds.ContactList
	if err := json.Unmarshal(libW.Body.Bytes(), &ctList); err != nil || len(ctList.Contacts) != 1 {
		t.Fatalf("contact list = %+v err=%v", ctList, err)
	}
	// Agent-facing capabilities remain strictly GET-only.
	for _, kc := range gConn.Capabilities().Kinds {
		for _, op := range kc.Operations {
			if op.Method != http.MethodGet {
				t.Fatalf("agent /me/contacts capability must remain read-only, got %s %s", op.Method, op.Path)
			}
		}
	}

	// Detection succeeds under contacts.readonly.
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/google/duplicate-contacts/run", "admin-key", `{}`))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("run under contacts.readonly = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodGet, "/v1/admin/hygiene/opportunities?service=google&status=pending", "admin-key", ""))
	var pendResp struct {
		Opportunities []admin.HygieneOpportunityView `json:"opportunities"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pendResp)
	if len(pendResp.Opportunities) != 1 {
		t.Fatalf("expected 1 pending opportunity under contacts.readonly, got %+v", pendResp)
	}
	roOpp := pendResp.Opportunities[0]
	roReq, _ := json.Marshal(admin.HygieneApproveRequest{Revision: roOpp.Revision})
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+roOpp.ID+"/approve", "admin-key", string(roReq)))
	if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
		t.Fatalf("approve under contacts.readonly = %d body=%s", w.Code, w.Body.String())
	}
	failedOpp, ok := hygStore.GetOpportunity(roOpp.ID)
	if !ok || failedOpp.Status != shared.HygieneStatusFailed || !strings.Contains(failedOpp.Error, "https://www.googleapis.com/auth/contacts") {
		t.Fatalf("expected failed opportunity with actionable Google scope guidance, got %+v", failedOpp)
	}
}

func TestContactsHygiene_EndToEndCardDAVAndMicrosoftSingleService(t *testing.T) {
	t.Run("dav-contacts single service", func(t *testing.T) {
		var mu sync.Mutex
		davReadOnly := false
		base := "/dav/addressbooks/alice/default/"
		vcards := map[string]string{
			base + "ada.vcf":     "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada Lovelace\r\nEMAIL:ada@example.com\r\nTEL:+15550100\r\nORG:Analytical Engines\r\nEND:VCARD\r\n",
			base + "ada-dup.vcf": "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada L.\r\nEMAIL:ada@example.com\r\nEMAIL:ada@work.example\r\nEND:VCARD\r\n",
		}
		etags := map[string]string{base + "ada.vcf": `"e1"`, base + "ada-dup.vcf": `"e2"`}
		davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				if davReadOnly {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				etags[r.URL.Path] = `"e1-new"`
				w.Header().Set("ETag", `"e1-new"`)
				w.WriteHeader(http.StatusNoContent)
			case http.MethodDelete:
				if davReadOnly {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				delete(vcards, r.URL.Path)
				delete(etags, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		defer davSrv.Close()

		// Only dav-contacts configured — no Google or Microsoft connected!
		srv, hygStore, _ := wireHygieneHubWithStores(t)
		srv.config.EnsureService(Service{
			ID:       connectors.CardDAVServiceID,
			Name:     connectors.CardDAVServiceName,
			Action:   "inject",
			Endpoint: davSrv.URL + base,
			Headers:  map[string]string{"X-DAV-Username": "alice", "X-DAV-Password": "app-pw"},
		})
		srv.connectors[connectors.CardDAVServiceID] = connectors.NewCardDAVConnector(srv)

		w := httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/dav-contacts/duplicate-contacts", "admin-key", `{"enabled":true}`))
		if w.Code != http.StatusOK {
			t.Fatalf("PUT dav check = %d body=%s", w.Code, w.Body.String())
		}
		w = httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/dav-contacts/duplicate-contacts/run", "admin-key", `{}`))
		if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
			t.Fatalf("run dav check = %d body=%s", w.Code, w.Body.String())
		}
		opps := hygStore.ListOpportunities(hygiene.OpportunityFilter{Service: connectors.CardDAVServiceID})
		if len(opps) != 1 {
			t.Fatalf("expected 1 dav opportunity, got %+v", opps)
		}

		srv.cache.Set("library:contacts|agg", "cached-dav-contacts", time.Minute)
		srv.cache.Set("dav-contacts:/x", "cached-dav-svc", time.Minute)
		appBody, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opps[0].Revision})
		w = httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opps[0].ID+"/approve", "admin-key", string(appBody)))
		if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
			t.Fatalf("approve dav opp = %d body=%s", w.Code, w.Body.String())
		}
		if _, ok := srv.cache.Get("library:contacts|agg"); ok {
			t.Fatal("contacts library cache must be invalidated after CardDAV apply")
		}
		if _, ok := srv.cache.Get("dav-contacts:/x"); ok {
			t.Fatal("dav-contacts service cache must be invalidated after CardDAV apply")
		}

		// Read-only DAV credentials fail cleanly with actionable guidance.
		mu.Lock()
		davReadOnly = true
		vcards[base+"b1.vcf"] = "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Bob\r\nEMAIL:bob@example.com\r\nTEL:+15550300\r\nORG:Acme\r\nEND:VCARD\r\n"
		vcards[base+"b2.vcf"] = "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Bob B\r\nEMAIL:bob@example.com\r\nEMAIL:bob2@acme.example\r\nEND:VCARD\r\n"
		etags[base+"b1.vcf"] = `"eb1"`
		etags[base+"b2.vcf"] = `"eb2"`
		mu.Unlock()
		w = httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/dav-contacts/duplicate-contacts/run", "admin-key", `{}`))
		if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
			t.Fatalf("run dav check (ro) = %d body=%s", w.Code, w.Body.String())
		}
		pend := hygStore.ListOpportunities(hygiene.OpportunityFilter{Service: connectors.CardDAVServiceID, Status: shared.HygieneStatusPending})
		if len(pend) != 1 {
			t.Fatalf("expected 1 pending dav opp, got %+v", pend)
		}
		roBody, _ := json.Marshal(admin.HygieneApproveRequest{Revision: pend[0].Revision})
		w = httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+pend[0].ID+"/approve", "admin-key", string(roBody)))
		if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
			t.Fatalf("approve dav ro = %d body=%s", w.Code, w.Body.String())
		}
		failed, _ := hygStore.GetOpportunity(pend[0].ID)
		if failed.Status != shared.HygieneStatusFailed || !strings.Contains(failed.Error, "carddav credentials lack write permission") {
			t.Fatalf("expected CardDAV write-permission guidance, got %+v", failed)
		}
	})

	t.Run("microsoft-contacts single service", func(t *testing.T) {
		var mu sync.Mutex
		contacts := []map[string]any{
			{
				"id":             "m1",
				"@odata.etag":    `W/"em1"`,
				"displayName":    "Alan Turing",
				"emailAddresses": []map[string]any{{"address": "alan@example.com"}},
				"businessPhones": []string{"+15550400"},
				"companyName":    "Bletchley",
			},
			{
				"id":             "m2",
				"@odata.etag":    `W/"em2"`,
				"displayName":    "Alan T.",
				"emailAddresses": []map[string]any{{"address": "alan@example.com"}, {"address": "alan@bletchley.example"}},
			},
		}
		graphSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/me/contacts":
				_ = json.NewEncoder(w).Encode(map[string]any{"value": contacts})
			case r.Method == http.MethodPatch && r.URL.Path == "/me/contacts/m1":
				_, _ = w.Write([]byte(`{"id":"m1","@odata.etag":"W/\"em1-new\""}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/me/contacts/m2":
				contacts = contacts[:1]
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer graphSrv.Close()

		// Only microsoft-contacts configured, starting with Contacts.Read.
		srv, hygStore, _ := wireHygieneHubWithStores(t)
		srv.config.EnsureService(Service{
			ID:          connectors.MicrosoftContactsServiceID,
			Name:        connectors.MicrosoftContactsServiceName,
			Action:      "inject",
			Endpoint:    graphSrv.URL,
			OAuthScopes: []string{"Contacts.Read"},
		})
		_ = srv.tokens.Save("microsoft-contacts", &tokens.OAuthToken{
			AccessToken:  "ms-ro-tok",
			RefreshToken: "rt",
			Expiry:       time.Now().Add(time.Hour),
			Scopes:       []string{"Contacts.Read"},
		})
		srv.connectors[connectors.MicrosoftContactsServiceID] = connectors.NewMicrosoftContactsConnector(srv)

		// Detect works under Contacts.Read, apply fails cleanly with Contacts.ReadWrite scope guidance.
		w := httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPut, "/v1/admin/hygiene/checks/microsoft-contacts/duplicate-contacts", "admin-key", `{"enabled":true}`))
		if w.Code != http.StatusOK {
			t.Fatalf("PUT ms check = %d body=%s", w.Code, w.Body.String())
		}
		w = httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/checks/microsoft-contacts/duplicate-contacts/run", "admin-key", `{}`))
		if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
			t.Fatalf("run ms check = %d body=%s", w.Code, w.Body.String())
		}
		opps := hygStore.ListOpportunities(hygiene.OpportunityFilter{Service: connectors.MicrosoftContactsServiceID})
		if len(opps) != 1 {
			t.Fatalf("expected 1 ms opp, got %+v", opps)
		}
		roBody, _ := json.Marshal(admin.HygieneApproveRequest{Revision: opps[0].Revision})
		w = httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+opps[0].ID+"/approve", "admin-key", string(roBody)))
		if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
			t.Fatalf("approve ms ro = %d body=%s", w.Code, w.Body.String())
		}
		failedOpp, _ := hygStore.GetOpportunity(opps[0].ID)
		if failedOpp.Status != shared.HygieneStatusFailed || !strings.Contains(failedOpp.Error, "Contacts.ReadWrite") {
			t.Fatalf("expected Contacts.ReadWrite scope guidance, got %+v", failedOpp)
		}

		// Upgrade token to Contacts.ReadWrite -> re-approve the failed opportunity succeeds and invalidates contacts cache!
		srv.config.EnsureService(Service{
			ID:          connectors.MicrosoftContactsServiceID,
			Name:        connectors.MicrosoftContactsServiceName,
			Action:      "inject",
			Endpoint:    graphSrv.URL,
			OAuthScopes: []string{"Contacts.ReadWrite"},
		})
		_ = srv.tokens.Save("microsoft-contacts", &tokens.OAuthToken{
			AccessToken:  "ms-rw-tok",
			RefreshToken: "rt",
			Expiry:       time.Now().Add(time.Hour),
			Scopes:       []string{"Contacts.ReadWrite"},
		})
		srv.cache.Set("library:contacts|agg", "cached-ms-contacts", time.Minute)
		retryBody, _ := json.Marshal(admin.HygieneApproveRequest{Revision: failedOpp.Revision})
		w = httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(http.MethodPost, "/v1/admin/hygiene/opportunities/"+failedOpp.ID+"/approve", "admin-key", string(retryBody)))
		if w.Code != http.StatusOK || drainSyncWorker(srv) != 1 {
			t.Fatalf("approve ms rw = %d body=%s", w.Code, w.Body.String())
		}
		if _, ok := srv.cache.Get("library:contacts|agg"); ok {
			t.Fatal("contacts library cache must be invalidated after Microsoft Contacts apply")
		}
		applied, _ := hygStore.GetOpportunity(failedOpp.ID)
		if applied.Status != shared.HygieneStatusApplied {
			t.Fatalf("expected applied opportunity, got %+v", applied)
		}
	})
}
