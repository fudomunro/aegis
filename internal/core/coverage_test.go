package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
