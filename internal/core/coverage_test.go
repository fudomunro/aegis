package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/coverage"
	"github.com/fudomunro/aegis/internal/core/metrics"
	"github.com/fudomunro/aegis/internal/core/ownership"
	"github.com/fudomunro/aegis/internal/core/policy"
	"github.com/fudomunro/aegis/internal/core/tokens"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func TestCoverageEndToEnd_AdminAuthListenerAndPersistence(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &Config{
		Connections: map[string]Connection{
			"google": {Name: "Google", ClientID: "cid", ClientSecret: "csec"},
		},
		Services: []Service{
			{
				ID:          "google-gmail",
				Name:        "Google Gmail",
				Action:      "inject",
				Connection:  "google",
				OAuthScopes: []string{"https://www.googleapis.com/auth/gmail.readonly", "https://www.googleapis.com/auth/contacts.readonly"},
			},
		},
	}
	srv := testServerWithBase(cfg, "https://aegis.example.com")
	srv.dataDir = dataDir
	covPath := filepath.Join(dataDir, "coverage.json")
	covStore, err := coverage.NewStore(covPath)
	if err != nil {
		t.Fatalf("coverage store: %v", err)
	}
	srv.coverage = covStore
	ownStore, err := ownership.NewStore(filepath.Join(dataDir, "ownership.json"))
	if err != nil {
		t.Fatalf("ownership store: %v", err)
	}
	srv.ownership = ownStore
	srv.connectors["google-gmail"] = connectors.NewGoogleGmailConnector(srv)
	// Seed a Google token missing contacts.readonly scope so MissingOAuthScopes fires!
	if err := srv.tokens.Save("google", &tokens.OAuthToken{
		AccessToken: "access-1",
		Expiry:      time.Now().Add(time.Hour),
		Scopes:     []string{"https://www.googleapis.com/auth/gmail.readonly"},
	}); err != nil {
		t.Fatalf("save token: %v", err)
	}
	cfg.typePolicies = policy.DataGrants{
		"messages": {Default: shared.AccessRead},
	}

	mux := http.NewServeMux()
	registerRoutes(mux, srv, nil)

	// 1. Unauthenticated GET /v1/admin/coverage returns 401.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/admin/coverage", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET coverage = %d, want 401", w.Code)
	}

	// 2. Valid agent key cannot call /v1/admin/coverage (403).
	srv.apiKey = "agent-key"
	srv.adminAPIKey = "admin-secret-key"
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/coverage", nil)
	req.Header.Set("Authorization", "Bearer agent-key")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("agent key GET coverage = %d, want 403", w.Code)
	}

	// 3. Admin key GET /v1/admin/coverage returns 200 with missing-scopes setup gap + sibling setup gap.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/admin/coverage", nil)
	req.Header.Set("Authorization", "Bearer admin-secret-key")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin GET coverage = %d; body=%s", w.Code, w.Body.String())
	}
	var ass shared.CoverageAssessment
	if err := json.Unmarshal(w.Body.Bytes(), &ass); err != nil {
		t.Fatal(err)
	}
	foundMissingScopes := false
	foundSibling := false
	for _, g := range ass.Gaps {
		if g.ID == "setup-gap:google-gmail:scopes" {
			foundMissingScopes = true
		}
		if g.ID == "setup-gap:google-calendar:unconfigured" {
			foundSibling = true
		}
	}
	if !foundMissingScopes {
		t.Fatalf("expected missing-scopes gap from real Server.MissingOAuthScopes; got %+v", ass.Gaps)
	}
	if !foundSibling {
		t.Fatalf("expected unconfigured sibling gap for google-calendar; got %+v", ass.Gaps)
	}

	// 4. Cross-origin browser write (ambient tailnet identity + wrong Origin) rejected by csrfGuard (403).
	srv.authMode = AuthModeAuto
	srv.identity = ServeHeaderResolver{}
	srv.adminLogins = []string{"alice@example.com"}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"response":"Apple Notes"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	req.Header.Set("Origin", "https://evil.example.com")
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin checkin = %d, want 403; body=%s", w.Code, w.Body.String())
	}

	// 5. Admin key POST /v1/admin/coverage/checkin works and persists to coverage.json (0600).
	// Verify ownership.json and coverage share the exact same per-kind OwnershipStatus view.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"response":"Missing my Apple Notes","confirm_kinds":["messages"]}`))
	req.Header.Set("Authorization", "Bearer admin-secret-key")
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin POST checkin = %d; body=%s", w.Code, w.Body.String())
	}
	var checkRes shared.CoverageCheckInResult
	if err := json.Unmarshal(w.Body.Bytes(), &checkRes); err != nil {
		t.Fatal(err)
	}
	if len(checkRes.CodeOpportunities) == 0 {
		t.Fatalf("expected Apple Notes code opportunity, got %+v", checkRes)
	}
	if checkRes.Assessment.LastCheckInAt == nil || checkRes.Assessment.NeedsCheckIn {
		t.Fatalf("expected LastCheckInAt set and NeedsCheckIn=false, got %+v", checkRes.Assessment)
	}
	// Confirming "messages" in coverage check-in must persist directly in ownership.json.
	if !ownStore.Get("messages").Confirmed {
		t.Fatal("expected confirm_kinds in coverage check-in to confirm messages in ownership.json")
	}
	foundMessagesKind := false
	for _, k := range checkRes.Assessment.Kinds {
		if k.Kind == "messages" && k.Confirmed {
			foundMessagesKind = true
		}
	}
	if !foundMessagesKind {
		t.Fatal("expected CoverageAssessment.Kinds to reflect confirmed OwnershipStatus for messages")
	}

	// 6. POST /v1/admin/maintenance/coverage writes a 0600 bundle under <dataDir>/maintenance/.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/maintenance/coverage", nil)
	req.Header.Set("Authorization", "Bearer admin-secret-key")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST maintenance coverage = %d; body=%s", w.Code, w.Body.String())
	}
	var capRes coverage.CoverageCaptureResult
	if err := json.Unmarshal(w.Body.Bytes(), &capRes); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(capRes.Path); err != nil {
		t.Fatalf("expected bundle on disk at %s: %v", capRes.Path, err)
	}
}

func TestDeniedLibraryCounts(t *testing.T) {
	var nilM *metrics.AccessMetrics
	if got := nilM.DeniedLibraryCounts(time.Hour); len(got) != 0 {
		t.Fatalf("nil metrics = %v", got)
	}
	am := metrics.NewAccessMetrics(8)
	am.Record(metrics.AccessEvent{At: time.Now().UTC(), Surface: metrics.MetricSurfaceLibrary, Target: "events", Kind: "events", Decision: "deny"})
	am.Record(metrics.AccessEvent{At: time.Now().UTC(), Surface: metrics.MetricSurfaceLibrary, Target: "events", Kind: "events", Decision: "allow"})
	am.Record(metrics.AccessEvent{At: time.Now().UTC().Add(-3 * time.Hour), Surface: metrics.MetricSurfaceLibrary, Target: "events", Kind: "events", Decision: "deny"})
	got := am.DeniedLibraryCounts(time.Hour)
	if got["events"] != 1 {
		t.Fatalf("denied counts = %v, want events=1", got)
	}
}

func TestMissingOAuthScopes_EdgeCases(t *testing.T) {
	var nilSrv *Server
	if got := nilSrv.MissingOAuthScopes("x"); got != nil {
		t.Fatalf("nil srv = %v", got)
	}
	srv := testServerWithBase(&Config{
		Services: []Service{
			{ID: "plain", Name: "Plain", Action: "inject"},
			{ID: "scoped", Name: "Scoped", Action: "inject", Connection: "c1", OAuthScopes: []string{"scope.a", "scope.b"}},
		},
	}, "https://aegis.example.com")
	if got := srv.MissingOAuthScopes("plain"); got != nil {
		t.Fatalf("plain = %v, want nil", got)
	}
	if got := srv.MissingOAuthScopes("scoped"); got != nil {
		t.Fatalf("no token yet should return nil, got %v", got)
	}
	_ = srv.tokens.Save("c1", &tokens.OAuthToken{
		AccessToken: "tok",
		Expiry:      time.Now().Add(time.Hour),
		Scopes:     []string{"scope.a"},
	})
	got := srv.MissingOAuthScopes("scoped")
	if len(got) != 1 || got[0] != "scope.b" {
		t.Fatalf("missing scopes = %v, want [scope.b]", got)
	}
}

// TestCoverageUI_EndToEndFlowAndOwnershipSync exercises the Phase 2 data
// coverage UI serving, interactive check-in endpoints, gap actions, bundle
// capture, and bidirectional ownership.json synchronization (issue #454).
func TestCoverageUI_EndToEndFlowAndOwnershipSync(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &Config{
		Connections: map[string]Connection{
			"google": {Name: "Google", ClientID: "cid", ClientSecret: "csec"},
		},
		Services: []Service{
			{
				ID:          "spotify",
				Name:        "Spotify",
				Action:      "inject",
				Connection:  "spotify",
			},
			{
				ID:         "immich",
				Name:       "Immich",
				Action:     "inject",
				Endpoint:   "https://photos.example.com",
				Headers:    map[string]string{"x-api-key": "secret-key"},
				OAuthScopes: nil,
			},
			{
				ID:         connectors.SignalServiceID,
				Name:       connectors.SignalServiceName,
				Action:     "inject",
			},
			{
				ID:          "google-gmail",
				Name:        "Google Gmail",
				Action:      "inject",
				Connection:  "google",
				OAuthScopes: []string{"https://www.googleapis.com/auth/gmail.readonly", "https://www.googleapis.com/auth/contacts.readonly"},
			},
		},
	}
	srv := testServerWithBase(cfg, "https://aegis.example.com")
	srv.dataDir = dataDir
	srv.apiKey = "agent-key"
	srv.adminAPIKey = "admin-key"

	ownStore, err := ownership.NewStore(filepath.Join(dataDir, "ownership.json"))
	if err != nil {
		t.Fatalf("ownership store: %v", err)
	}
	srv.ownership = ownStore
	covStore, err := coverage.NewStore(filepath.Join(dataDir, "coverage.json"))
	if err != nil {
		t.Fatalf("coverage store: %v", err)
	}
	srv.coverage = covStore

	sigStore, err := connectors.OpenSignalStore(filepath.Join(dataDir, "signal.db"))
	if err != nil {
		t.Fatalf("open signal: %v", err)
	}
	t.Cleanup(func() { _ = sigStore.Close() })
	srv.localStores[connectors.SignalServiceID] = sigStore

	srv.connectors["spotify"] = connectors.NewSpotifyConnector(srv)
	srv.connectors["immich"] = connectors.NewImmichConnector(srv)
	srv.connectors[connectors.SignalServiceID] = connectors.NewSignalConnector(sigStore)
	srv.connectors["google-gmail"] = connectors.NewGoogleGmailConnector(srv)

	if err := srv.tokens.Save("spotify", &tokens.OAuthToken{
		AccessToken: "sp-tok",
		Expiry:      time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.tokens.Save("google", &tokens.OAuthToken{
		AccessToken: "gg-tok",
		Expiry:      time.Now().Add(time.Hour),
		Scopes:      []string{"https://www.googleapis.com/auth/gmail.readonly"},
	}); err != nil {
		t.Fatal(err)
	}
	cfg.typePolicies = policy.DataGrants{
		"playlists": {Default: shared.AccessNone},
		"messages":  {Default: shared.AccessRead},
	}

	mux := http.NewServeMux()
	registerRoutes(mux, srv, nil)

	// 1. Admin HTML shell serves on / and /library with Phase 2 coverage UI controls
	// and documents in LIBRARY_DATA_TYPES.
	for _, p := range []string{"/", "/library"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, adminRequest(http.MethodGet, p, "admin-key", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", p, w.Code)
		}
		body := w.Body.String()
		for _, want := range []string{
			`id="home-coverage-strip"`,
			`id="coverage-wizard"`,
			`id="coverage-wizard-body"`,
			`id="coverage-wizard-footer"`,
			`id="coverage-daily-summary"`,
			`id="coverage-daily-question"`,
			`id="section-coverage"`,
			"Did Aegis capture all your data today?",
			"What you did recently",
			"Did this summary miss anything you did or created?",
			"No, nothing was missed",
			"Yes, something is missing",
			"Yes, Aegis captured all my data",
			"What kind of data is missing?",
			"Where is this data found?",
			"How can this data be accessed or exported?",
			"Ready to capture now",
			"Noted for future Aegis support",
			"Capture coverage bundle",
			"Report missing data",
			`const LIBRARY_DATA_TYPES = ["playlists", "tracks", "albums", "artists", "contacts", "photos", "events", "messages", "transactions", "documents", "places"]`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("GET %s missing %q", p, want)
			}
		}
	}

	// 2. Initial GET /v1/admin/coverage surfaces capturing, empty, grant-off,
	// setup gaps (missing scopes + unconfigured sibling), code gaps (connected
	// spotify unsupported kinds), and NeedsCheckIn=true.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/coverage", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/admin/coverage = %d body=%s", w.Code, w.Body.String())
	}
	var ass shared.CoverageAssessment
	if err := json.Unmarshal(w.Body.Bytes(), &ass); err != nil {
		t.Fatal(err)
	}
	if !ass.NeedsCheckIn || ass.LastCheckInAt != nil {
		t.Fatalf("fresh instance should need check-in: %+v", ass)
	}
	if ass.Summary.KindsCapturing == 0 || ass.Summary.KindsUnconfirmed == 0 || ass.Summary.SetupGaps == 0 || ass.Summary.CodeWorkGaps == 0 {
		t.Fatalf("expected rich initial summary: %+v", ass.Summary)
	}
	var playlistsOwn, contactsOwn shared.OwnershipStatus
	for _, k := range ass.Kinds {
		if k.Kind == "playlists" {
			playlistsOwn = k
		}
		if k.Kind == "contacts" {
			contactsOwn = k
		}
	}
	if !playlistsOwn.GrantDisabled {
		t.Fatalf("expected playlists to show GrantDisabled=true when grant=none and spotify connected: %+v", playlistsOwn)
	}
	if len(contactsOwn.UnderManagement) != 0 {
		t.Fatalf("expected contacts empty initially: %+v", contactsOwn)
	}

	// 3. Bidirectional ownership sync (Library toggle -> Coverage -> Library toggle):
	// Confirm "contacts" on /v1/admin/ownership/contacts and verify /v1/admin/coverage updates immediately.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/ownership/contacts", "admin-key", `{"note":"from library"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("confirm contacts = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/coverage", "admin-key", ""))
	ass = shared.CoverageAssessment{}
	_ = json.Unmarshal(w.Body.Bytes(), &ass)
	if ass.Summary.KindsConfirmed != 1 {
		t.Fatalf("expected KindsConfirmed=1 after Library toggle, got %+v", ass.Summary)
	}

	// 4. Interactive check-in: toggle a detected gap ("Not relevant to me"),
	// toggle another ("I want this"), and submit structured missing-data items
	// (without relying on free-form LLM parsing) including private paths that
	// must be scrubbed out of work items.
	var dismissGapID, wantGapID, queueGapID string
	for _, g := range ass.Gaps {
		if g.Category == shared.CoverageGapCapture && dismissGapID == "" {
			dismissGapID = g.ID
		}
		if g.Category == shared.CoverageGapSetup && wantGapID == "" {
			wantGapID = g.ID
		}
		if g.Category == shared.CoverageGapConnector && g.WorkItem != nil && queueGapID == "" {
			queueGapID = g.ID
		}
	}
	checkinPayload, _ := json.Marshal(shared.CoverageCheckInRequest{
		Complete: false,
		MissingItems: []shared.CoverageMissingItem{
			{DataKind: "documents", SourceName: "Google Drive", AccessMethod: shared.CoverageAccessOAuthAPI},
			{DataKind: "notes", SourceName: "Apple Notes", AccessMethod: shared.CoverageAccessLocalFiles, LocationHint: "Stored at /Users/owner/Notes and owner@your-tailnet.ts.net"},
			{DataKind: "podcasts", SourceName: "Spotify", AccessMethod: shared.CoverageAccessOAuthAPI},
		},
		WantGapIDs:    []string{wantGapID},
		DismissGapIDs: []string{dismissGapID},
		ConfirmKinds:  []string{"playlists"},
	})
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/coverage/checkin", "admin-key", string(checkinPayload)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST checkin = %d body=%s", w.Code, w.Body.String())
	}
	var checkRes shared.CoverageCheckInResult
	if err := json.Unmarshal(w.Body.Bytes(), &checkRes); err != nil {
		t.Fatal(err)
	}
	if len(checkRes.CaptureNow) == 0 || len(checkRes.CodeOpportunities) == 0 || len(checkRes.MatchedItems) != 3 {
		t.Fatalf("expected CaptureNow, CodeOpportunities, and 3 MatchedItems: %+v", checkRes)
	}
	if len(checkRes.Dismissed) != 1 || checkRes.Dismissed[0].ID != dismissGapID {
		t.Fatalf("expected dismissed gap %s, got %+v", dismissGapID, checkRes.Dismissed)
	}
	for _, g := range checkRes.CodeOpportunities {
		if g.WorkItem != nil && (strings.Contains(g.WorkItem.Title, "your-tailnet") || strings.Contains(g.WorkItem.ProposedScope, "your-tailnet") || strings.Contains(g.Summary, "/Users/owner")) {
			t.Fatalf("work item leaked private info: gap=%+v wi=%+v", g, g.WorkItem)
		}
	}

	// Confirming "playlists" via check-in must immediately reflect in /v1/admin/ownership.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/ownership", "admin-key", ""))
	var ownList struct {
		Ownership []shared.OwnershipStatus `json:"ownership"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &ownList)
	foundPlaylistsConfirmed := false
	for _, o := range ownList.Ownership {
		if o.Kind == "playlists" && o.Confirmed {
			foundPlaylistsConfirmed = true
		}
	}
	if !foundPlaylistsConfirmed {
		t.Fatal("confirming playlists in coverage check-in must immediately reflect in /v1/admin/ownership")
	}

	// 5. Code-work controls: queue, dismiss, reopen, and capture coverage bundle.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+url.PathEscape(queueGapID)+"/queue", "admin-key", "{}"))
	if w.Code != http.StatusOK {
		t.Fatalf("queue gap = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+url.PathEscape(queueGapID)+"/dismiss", "admin-key", "{}"))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss gap = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+url.PathEscape(queueGapID)+"/reopen", "admin-key", "{}"))
	if w.Code != http.StatusOK {
		t.Fatalf("reopen gap = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+url.PathEscape(queueGapID)+"/queue", "admin-key", "{}"))
	if w.Code != http.StatusOK {
		t.Fatalf("re-queue gap = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/maintenance/coverage", "admin-key", "{}"))
	if w.Code != http.StatusOK {
		t.Fatalf("capture coverage bundle = %d body=%s", w.Code, w.Body.String())
	}
	var capRes coverage.CoverageCaptureResult
	if err := json.Unmarshal(w.Body.Bytes(), &capRes); err != nil {
		t.Fatal(err)
	}
	rawBundle, err := os.ReadFile(capRes.Path)
	if err != nil {
		t.Fatalf("read captured bundle: %v", err)
	}
	if strings.Contains(string(rawBundle), "owner@your-tailnet") || strings.Contains(string(rawBundle), "Missing my Apple Notes") {
		t.Fatalf("captured bundle leaked raw check-in prose:\n%s", string(rawBundle))
	}

	// 6. One-click "Yes, Aegis captured all my data" confirms all kinds in ownership.json.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/coverage/checkin", "admin-key", `{"complete":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("complete checkin = %d body=%s", w.Code, w.Body.String())
	}
	checkRes = shared.CoverageCheckInResult{}
	_ = json.Unmarshal(w.Body.Bytes(), &checkRes)
	if !checkRes.CheckIn.Complete || checkRes.Assessment.Summary.KindsUnconfirmed != 0 || checkRes.Assessment.NeedsCheckIn {
		t.Fatalf("complete checkin should confirm all kinds and clear NeedsCheckIn: %+v", checkRes)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/ownership", "admin-key", ""))
	ownList.Ownership = nil
	_ = json.Unmarshal(w.Body.Bytes(), &ownList)
	for _, o := range ownList.Ownership {
		if !o.Confirmed {
			t.Fatalf("expected all kinds confirmed in ownership.json after complete check-in, %s was false", o.Kind)
		}
	}
}

func TestCoverageActivityEndToEnd_AuthIsolationPrivacyAndSummaryAccurate(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Hour).Format(time.RFC3339)
	old := now.Add(-96 * time.Hour).Format(time.RFC3339)

	cfg := &Config{
		Services: []Service{
			{ID: connectors.SignalServiceID, Name: connectors.SignalServiceName, Action: "inject"},
			{ID: connectors.QuickenServiceID, Name: connectors.QuickenServiceName, Action: "inject"},
			{ID: "expired-svc", Name: "Expired Service", Action: "inject", Connection: "expired-svc"},
		},
	}
	srv := testServerWithBase(cfg, "https://aegis.example.com")
	srv.dataDir = dataDir
	srv.apiKey = "agent-key"
	srv.adminAPIKey = "admin-key"

	ownStore, err := ownership.NewStore(filepath.Join(dataDir, "ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv.ownership = ownStore
	covStore, err := coverage.NewStore(filepath.Join(dataDir, "coverage.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv.coverage = covStore

	sigStore, err := connectors.OpenSignalStore(filepath.Join(dataDir, "signal.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sigStore.Close() })
	if err := sigStore.UpsertMessage("export.jsonl", kinds.Message{
		EntityID:  "sig-1",
		Subject:   "Private Dinner Plans With Alex",
		SentAt:    recent,
		Direction: "outbound",
	}); err != nil {
		t.Fatal(err)
	}
	if err := sigStore.UpsertMessage("export.jsonl", kinds.Message{
		EntityID:  "sig-old",
		Subject:   "Old Archived Note",
		SentAt:    old,
		Direction: "inbound",
	}); err != nil {
		t.Fatal(err)
	}
	srv.localStores[connectors.SignalServiceID] = sigStore
	srv.connectors[connectors.SignalServiceID] = connectors.NewSignalConnector(sigStore)

	qStore, err := connectors.OpenQuickenStore(filepath.Join(dataDir, "quicken.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = qStore.Close() })
	if err := qStore.Upsert("export.qfx", kinds.Transaction{
		EntityID: "q-1",
		PostedAt: recent,
		Amount:   "-18.25",
		Merchant: "Neighborhood Bookshop",
	}); err != nil {
		t.Fatal(err)
	}
	srv.localStores[connectors.QuickenServiceID] = qStore
	srv.connectors[connectors.QuickenServiceID] = connectors.NewQuickenConnector(qStore)

	if err := srv.tokens.Save("expired-svc", &tokens.OAuthToken{
		AccessToken: "expired-tok",
		Expiry:      now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerRoutes(mux, srv, nil)

	// 1. Unauthenticated & agent key rejected on /v1/admin/coverage/activity.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/admin/coverage/activity", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth activity = %d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/coverage/activity", nil)
	req.Header.Set("Authorization", "Bearer agent-key")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("agent key activity = %d, want 403", w.Code)
	}

	// 2. Published API listener allowlist rejects /v1/admin/coverage/activity (404).
	if apiRouteAllowed(http.MethodGet, "/v1/admin/coverage/activity") {
		t.Fatal("published API allowlist must not allow /v1/admin/coverage/activity")
	}
	w = httptest.NewRecorder()
	req = withExternalAPI(adminRequest(http.MethodGet, "/v1/admin/coverage/activity", "agent-key", ""))
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("published API listener /v1/admin/coverage/activity = %d, want 404", w.Code)
	}

	// 3. Admin key GET /v1/admin/coverage/activity?window=24h&live=0 returns active creation (sent Signal message)
	// ahead of passive (Quicken transaction) plus known gaps (expired-svc).
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodGet, "/v1/admin/coverage/activity?window=24h&live=0", "admin-key", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("admin GET activity = %d body=%s", w.Code, w.Body.String())
	}
	var sum shared.DailyActivitySummary
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if len(sum.ActiveCreation) != 1 || sum.ActiveCreation[0].Kind != "messages" || sum.ActiveCreation[0].AuthoredCount != 1 {
		t.Fatalf("expected authored message in ActiveCreation, got %+v", sum.ActiveCreation)
	}
	if len(sum.Passive) != 1 || sum.Passive[0].Kind != "transactions" || sum.Passive[0].TotalCount != 1 {
		t.Fatalf("expected recent Quicken transaction in Passive, got %+v", sum.Passive)
	}
	if len(sum.KnownGaps) == 0 || !strings.Contains(sum.KnownGaps[0].Label, "Expired Service") {
		t.Fatalf("expected Expired Service in KnownGaps, got %+v", sum.KnownGaps)
	}

	// 4. Captured maintenance coverage bundle MUST NOT leak private item labels from daily activity.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/maintenance/coverage", "admin-key", "{}"))
	if w.Code != http.StatusOK {
		t.Fatalf("capture bundle = %d body=%s", w.Code, w.Body.String())
	}
	var capRes coverage.CoverageCaptureResult
	if err := json.Unmarshal(w.Body.Bytes(), &capRes); err != nil {
		t.Fatal(err)
	}
	rawBundle, err := os.ReadFile(capRes.Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawBundle), "Private Dinner Plans With Alex") || strings.Contains(string(rawBundle), "Neighborhood Bookshop") {
		t.Fatalf("captured coverage bundle leaked private daily activity item labels:\n%s", string(rawBundle))
	}

	// 5. Submitting summary_accurate=true records the daily check-in without falsely confirming empty kinds in ownership.json.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, adminRequest(http.MethodPost, "/v1/admin/coverage/checkin", "admin-key", `{"summary_accurate":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("summary_accurate checkin = %d body=%s", w.Code, w.Body.String())
	}
	var checkRes shared.CoverageCheckInResult
	if err := json.Unmarshal(w.Body.Bytes(), &checkRes); err != nil {
		t.Fatal(err)
	}
	if !checkRes.CheckIn.SummaryAccurate || checkRes.CheckIn.Complete {
		t.Fatalf("expected SummaryAccurate=true and Complete=false, got %+v", checkRes.CheckIn)
	}
	if ownStore.Get("contacts").Confirmed {
		t.Fatal("summary_accurate check-in must not falsely confirm empty kind contacts in ownership.json")
	}
}
