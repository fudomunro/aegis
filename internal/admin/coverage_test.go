package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"log/slog"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/coverage"
	"github.com/fudomunro/aegis/internal/core/mail"
	"github.com/fudomunro/aegis/internal/core/metrics"
	"github.com/fudomunro/aegis/internal/core/ownership"
	"github.com/fudomunro/aegis/internal/core/tokens"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

type coverageTestHost struct {
	fakeAdminHost
	services      []ServiceFacts
	missingScopes map[string][]string
	connIDs       map[string]string
	connNames     map[string]string
	grants        shared.GrantMap
}

func (h *coverageTestHost) ServiceRows() []ServiceFacts { return h.services }
func (h *coverageTestHost) ServiceRow(id string) (ServiceFacts, bool) {
	for _, s := range h.services {
		if s.ID == id {
			return s, true
		}
	}
	return ServiceFacts{}, false
}
func (h *coverageTestHost) OwnerGrants() shared.GrantMap {
	if h.grants != nil {
		return h.grants
	}
	return shared.GrantMap{}
}
func (h *coverageTestHost) ConnectionIDForService(id string) string {
	if cid, ok := h.connIDs[id]; ok && cid != "" {
		return cid
	}
	return id
}
func (h *coverageTestHost) ConnectionName(connID string) string {
	if n, ok := h.connNames[connID]; ok {
		return n
	}
	return ""
}
func (h *coverageTestHost) MissingOAuthScopes(serviceID string) []string {
	return h.missingScopes[serviceID]
}
func (h *coverageTestHost) BaseURL() string { return "https://aegis.example.com" }
func (h *coverageTestHost) ServiceConfig(string) *connectors.ServiceInfo { return nil }
func (h *coverageTestHost) UpstreamBaseFor(_, fallback string) string    { return fallback }
func (h *coverageTestHost) GetValidToken(string, *slog.Logger) string    { return "" }
func (h *coverageTestHost) CacheGet(string) (string, bool)               { return "", false }
func (h *coverageTestHost) CacheSet(string, string, time.Duration)       {}
func (h *coverageTestHost) ObserveUpstream(string, time.Duration, int)   {}
func (h *coverageTestHost) LibraryReadable(string) bool                  { return true }
func (h *coverageTestHost) CanonicalOwner(string) string                 { return "" }
func (h *coverageTestHost) SetupSecret(string) string                    { return "" }
func (h *coverageTestHost) SetupSettings(string) map[string]string       { return nil }
func (h *coverageTestHost) RequireFormCSRF(http.ResponseWriter, *http.Request, url.Values) bool {
	return true
}

type coverageTestCatalog struct {
	kinds []kinds.LibraryKind
	reg   map[string]kinds.Kind
}

type coverageKindsHost struct{ grants shared.GrantMap }

func (coverageKindsHost) Connectors() map[string]any                      { return nil }
func (coverageKindsHost) Service(string) (kinds.ServiceView, bool)       { return kinds.ServiceView{}, false }
func (coverageKindsHost) Services() []kinds.ServiceView                  { return nil }
func (h coverageKindsHost) Grants(*http.Request) (shared.GrantMap, kinds.Principal) {
	return h.grants, kinds.PrincipalOwner
}
func (h coverageKindsHost) OwnerGrants() shared.GrantMap                 { return h.grants }
func (coverageKindsHost) RecordAccess(*http.Request, kinds.AccessEvent)  {}
func (coverageKindsHost) Logger(*http.Request, string) *slog.Logger      { return slog.Default() }
func (coverageKindsHost) Agent(*http.Request) string                     { return "test-agent" }
func (coverageKindsHost) SourceName(id string) string                    { return id }
func (coverageKindsHost) CopyInfo(string, string, string) *kinds.CopyInfo { return nil }

func newCoverageTestCatalog(grants shared.GrantMap) coverageTestCatalog {
	builtins := kinds.Builtin(coverageKindsHost{grants: grants}, nil, kinds.Deps{})
	reg := make(map[string]kinds.Kind, len(builtins))
	for _, k := range builtins {
		reg[k.Def().ID] = k
	}
	return coverageTestCatalog{kinds: kinds.BuiltinLibraryKinds, reg: reg}
}

func (c coverageTestCatalog) AllLibraryKinds() []kinds.LibraryKind { return c.kinds }
func (c coverageTestCatalog) RegistryKind(id string) (kinds.Kind, bool) {
	k, ok := c.reg[id]
	return k, ok
}
func (c coverageTestCatalog) UDKSchemaForKind(string) (kinds.UserDefinedKindSchema, bool) {
	return kinds.UserDefinedKindSchema{}, false
}
func (c coverageTestCatalog) LibraryReadableFor(string) bool { return true }

func newCoverageHandlers(t *testing.T) (*Handlers, *coverageTestHost) {
	t.Helper()
	grantMap := shared.GrantMap{
		"contacts":     shared.AccessRead,
		"photos":       shared.AccessRead,
		"events":       shared.AccessRead,
		"messages":     shared.AccessRead,
		"transactions": shared.AccessRead,
		"places":       shared.AccessNone,
		"documents":    shared.AccessRead,
		"tracks":       shared.AccessRead,
		"playlists":    shared.AccessRead,
		"albums":       shared.AccessRead,
		"artists":      shared.AccessRead,
	}
	host := &coverageTestHost{
		services: []ServiceFacts{
			{ID: "spotify", Name: "Spotify", Action: "inject", Connection: "spotify"},
			{ID: "google-contacts", Name: "Google Contacts", Action: "inject", Connection: "google"},
			{ID: "google-gmail", Name: "Google Gmail", Action: "inject", Connection: "google"},
			{ID: "google-calendar", Name: "Google Calendar", Action: "inject", Connection: "google"},
			{ID: "expired-svc", Name: "Expired Service", Action: "inject", Connection: "expired-svc"},
			{ID: "blocked-svc", Name: "Blocked Service", Action: "block", Connection: "blocked-svc"},
			{ID: "dav-calendar", Name: "CalDAV", Action: "inject", StaticCredentialLabel: "Username / password", Endpoint: "https://dav.example.com"},
			{ID: connectors.SignalServiceID, Name: connectors.SignalServiceName, Action: "inject"},
			{ID: connectors.ImmichServiceID, Name: connectors.ImmichServiceName, Action: "inject", StaticCredentialLabel: "API key", Endpoint: "https://immich.example.com"},
		},
		missingScopes: map[string][]string{
			"google-contacts": {"https://www.googleapis.com/auth/contacts.readonly"},
		},
		connIDs: map[string]string{
			"google-contacts": "google",
			"google-gmail":    "google",
			"google-calendar": "google",
		},
		connNames: map[string]string{
			"google":  "Google",
			"spotify": "Spotify",
		},
		grants: grantMap,
	}

	tokStore, err := tokens.NewStoreWithIterations("", "test-pass", 1000)
	if err != nil {
		t.Fatalf("tokens: %v", err)
	}
	// Active Google connection + Spotify + Expired token + Needs-auth service.
	_ = tokStore.Save("google", &tokens.OAuthToken{
		AccessToken: "tok-google",
		Expiry:      time.Now().Add(time.Hour),
		Scopes:     []string{"https://www.googleapis.com/auth/gmail.readonly"},
	})
	_ = tokStore.Save("spotify", &tokens.OAuthToken{
		AccessToken: "tok-spotify",
		Expiry:      time.Now().Add(time.Hour),
	})
	_ = tokStore.Save("expired-svc", &tokens.OAuthToken{
		AccessToken: "tok-expired",
		Expiry:      time.Now().Add(-time.Hour),
	})

	reg := map[string]connectors.ServiceConnector{
		"spotify":                      connectors.NewSpotifyConnector(host),
		"google-contacts":              connectors.NewGoogleContactsConnector(host),
		"google-gmail":                 connectors.NewGoogleGmailConnector(host),
		"google-calendar":              connectors.NewGoogleCalendarConnector(host),
		connectors.CalDAVServiceID:     connectors.NewCalDAVConnector(host),
		connectors.ImmichServiceID:     connectors.NewImmichConnector(host),
	}
	for _, spec := range connectors.LocalImportStoreSpecs() {
		if st, err := spec.Open(filepath.Join(t.TempDir(), spec.Stem+".db")); err == nil && st != nil {
			t.Cleanup(func() { _ = st.Close() })
			if spec.Service.ID == connectors.SignalServiceID {
				// Leave signal store empty to test empty-store capture gap.
				reg[spec.Service.ID] = spec.NewConnector(st)
			}
		}
	}

	localStores := map[string]connectors.ImportStore{}
	sigStore, err := connectors.OpenSignalStore(filepath.Join(t.TempDir(), "sig.db"))
	if err != nil {
		t.Fatalf("open signal: %v", err)
	}
	t.Cleanup(func() { _ = sigStore.Close() })
	localStores["signal"] = sigStore

	ownStore, err := ownership.NewStore("")
	if err != nil {
		t.Fatalf("ownership: %v", err)
	}
	covStore, err := coverage.NewStore("")
	if err != nil {
		t.Fatalf("coverage: %v", err)
	}

	// Confirm contacts ownership and enable SQLite-backed copy ledger + mail archive.
	_, _ = ownStore.Confirm("contacts", "complete")
	copyLedger, err := copies.Open(filepath.Join(t.TempDir(), "copies.db"))
	if err != nil {
		t.Fatalf("copies: %v", err)
	}
	t.Cleanup(func() { _ = copyLedger.Close() })
	mailArch, err := mail.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatalf("mail: %v", err)
	}
	t.Cleanup(func() { _ = mailArch.Close() })
	// Access metrics with a recent denial on photos.
	am := metrics.NewAccessMetrics(16)
	am.Record(metrics.AccessEvent{
		At:       time.Now().UTC(),
		Agent:    "agent-1",
		Surface:  metrics.MetricSurfaceLibrary,
		Target:   "photos",
		Kind:     "photos",
		Decision: "deny",
		Reason:   "permission",
	})

	h := &Handlers{
		Host:          host,
		KindCatalog:   newCoverageTestCatalog(grantMap),
		Tokens:        tokStore,
		Connectors:    reg,
		LocalStores:   localStores,
		MailIngests:   map[string]connectors.MailIngest{"google-gmail": connectors.NewGoogleGmailConnector(host)},
		Mail:          mailArch,
		Copies:        copyLedger,
		Ownership:     ownStore,
		Coverage:      covStore,
		Metrics:       am,
		Version:       "test-ver",
		Commit:        "abc1234",
	}
	return h, host
}

func TestCoverageAssessment_AllGapCategories(t *testing.T) {
	h, _ := newCoverageHandlers(t)

	// Fail-open nil handler check.
	var nilH *Handlers
	nilAss := nilH.CoverageAssessment()
	if len(nilAss.Kinds) != 0 || len(nilAss.Gaps) != 0 || !nilAss.NeedsCheckIn {
		t.Fatalf("nil handler should fail open cleanly: %+v", nilAss)
	}

	ass := h.CoverageAssessment()
	if !ass.NeedsCheckIn || ass.LastCheckInAt != nil {
		t.Fatalf("expected NeedsCheckIn=true on fresh store: %+v", ass)
	}
	if len(ass.Kinds) != len(kinds.BuiltinLibraryKinds) {
		t.Fatalf("kinds = %d, want %d", len(ass.Kinds), len(kinds.BuiltinLibraryKinds))
	}

	byID := map[string]shared.CoverageGap{}
	byCat := map[string]int{}
	for _, g := range ass.Gaps {
		byID[g.ID] = g
		byCat[g.Category]++
	}

	// Setup gaps: missing scopes (google-contacts), expired (expired-svc),
	// unconfigured sibling on active google connection (e.g. google-drive / google-photos),
	// needs-auth (if any configured service lacks token).
	if _, ok := byID["setup-gap:google-contacts:scopes"]; !ok {
		t.Fatalf("expected missing-scopes setup gap for google-contacts; got %v", gapIDs(ass.Gaps))
	}
	if _, ok := byID["setup-gap:expired-svc:expired"]; !ok {
		t.Fatalf("expected expired setup gap for expired-svc; got %v", gapIDs(ass.Gaps))
	}
	// Active google connection has unconfigured siblings like google-drive.
	if _, ok := byID["setup-gap:google-drive:unconfigured"]; !ok {
		t.Fatalf("expected unconfigured sibling setup gap for google-drive; got %v", gapIDs(ass.Gaps))
	}

	// Capture gaps: empty library kinds + empty signal import store + empty gmail archive.
	if _, ok := byID["capture-gap:signal:empty-store"]; !ok {
		t.Fatalf("expected empty-store capture gap for signal; got %v", gapIDs(ass.Gaps))
	}
	if _, ok := byID["capture-gap:google-gmail:messages:archive-empty"]; !ok {
		t.Fatalf("expected mail archive-empty capture gap for google-gmail; got %v", gapIDs(ass.Gaps))
	}

	// Ownership summary: contacts is confirmed, so KindsConfirmed >= 1 and KindsUnconfirmed > 0.
	// Unconfirmed kinds live directly on Kinds ([]shared.OwnershipStatus) rather than as ownership_gap entries.
	kindByID := map[string]shared.OwnershipStatus{}
	for _, k := range ass.Kinds {
		kindByID[k.Kind] = k
	}
	if !kindByID["contacts"].Confirmed || kindByID["places"].Confirmed {
		t.Fatalf("expected contacts confirmed and places unconfirmed on Kinds: contacts=%+v places=%+v", kindByID["contacts"], kindByID["places"])
	}
	if ass.Summary.KindsConfirmed != 1 || ass.Summary.KindsUnconfirmed != len(kinds.BuiltinLibraryKinds)-1 {
		t.Fatalf("unexpected kind confirmation summary: %+v", ass.Summary)
	}
	if _, ok := byID["capture-gap:places:empty"]; ok {
		t.Fatal("empty kind should live on Kinds (OwnershipStatus), not be duplicated as capture_gap")
	}

	// Connector gaps on connected services: spotify shows/audiobooks, dav-calendar todos.
	if _, ok := byID["connector-gap:spotify:shows"]; !ok {
		t.Fatalf("expected connector_gap for spotify shows; got %v", gapIDs(ass.Gaps))
	}
	if _, ok := byID["connector-gap:dav-calendar:todos"]; !ok {
		t.Fatalf("expected connector_gap for dav-calendar todos; got %v", gapIDs(ass.Gaps))
	}
	// Blocked service must NOT emit connector gaps.
	for _, g := range ass.Gaps {
		if g.Service == "blocked-svc" {
			t.Fatalf("blocked service emitted gap: %+v", g)
		}
	}
	// SkipCoverage entries (freebusy on google-calendar) must NOT emit gaps.
	if _, ok := byID["connector-gap:google-calendar:freebusy"]; ok {
		t.Fatal("SkipCoverage row freebusy should not emit connector_gap")
	}

	// Recent denial grant gap on photos.
	if _, ok := byID["grant-gap:photos:denied"]; !ok {
		t.Fatalf("expected denied grant_gap for photos; got %v", gapIDs(ass.Gaps))
	}

	// Summary counts must be non-zero across categories.
	if ass.Summary.SetupGaps == 0 || ass.Summary.CaptureGaps == 0 || ass.Summary.KindsUnconfirmed == 0 || ass.Summary.ConnectorGaps == 0 {
		t.Fatalf("unexpected summary: %+v", ass.Summary)
	}
}

func gapIDs(gaps []shared.CoverageGap) []string {
	out := make([]string, len(gaps))
	for i, g := range gaps {
		out[i] = g.ID
	}
	return out
}

func TestCoverageCheckInParser_Deterministic(t *testing.T) {
	h, _ := newCoverageHandlers(t)

	// 1. Affirmative complete confirms all registered library kinds in ownership.json
	// (single source of truth shared with Data Ownership) and preserves existing notes.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"response":"Yes, Aegis captured all my data"}`))
	h.HandleAdminCoverage(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("affirmative status=%d body=%s", w.Code, w.Body.String())
	}
	var res shared.CoverageCheckInResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.CheckIn.Complete || res.Assessment.LastCheckInAt == nil {
		t.Fatalf("expected complete checkin and recorded timestamp: %+v", res)
	}
	if res.Assessment.Summary.KindsUnconfirmed != 0 || res.Assessment.Summary.KindsConfirmed != len(kinds.BuiltinLibraryKinds) {
		t.Fatalf("expected complete check-in to confirm all kinds in ownership store, got summary %+v", res.Assessment.Summary)
	}
	if res.Assessment.NeedsCheckIn {
		t.Fatal("expected NeedsCheckIn=false right after confirming complete")
	}
	// Existing user note on contacts must be preserved.
	if got := h.Ownership.Get("contacts"); !got.Confirmed || got.Note != "complete" {
		t.Fatalf("expected contacts confirmation note preserved, got %+v", got)
	}
	// Reopening a kind in Data Ownership immediately surfaces in Data Coverage.
	_, _ = h.Ownership.Reopen("contacts")
	afterReopen := h.CoverageAssessment()
	if afterReopen.Summary.KindsUnconfirmed != 1 {
		t.Fatalf("expected reopening contacts in ownership to show 1 unconfirmed kind in coverage, got %+v", afterReopen.Summary)
	}

	// 2. Mixed free-text response covering:
	//    - connected service + unsupported kind ("Immich photo albums")
	//    - connected service + unsupported kind ("Spotify podcasts")
	//    - unconnected Aegis-supported service ("Google Drive") -> CaptureNow
	//    - unrepresented domains + named external sources ("WhatsApp chats", "Apple Notes", "Todoist tasks")
	//    - completely novel unmatched phrase ("Blink camera clips")
	body := `{
		"response": "Missing my Immich photo albums, Spotify podcasts, Google Drive, WhatsApp chats, Apple Notes, Todoist tasks, and Blink camera clips. Contact me at private@your-tailnet.ts.net",
		"confirm_kinds": ["contacts"]
	}`
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(body))
	h.HandleAdminCoverage(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("mixed checkin status=%d body=%s", w.Code, w.Body.String())
	}
	res = shared.CoverageCheckInResult{}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.CaptureNow) == 0 {
		t.Fatalf("expected CaptureNow opportunities (e.g. Google Drive), got %+v", res)
	}
	hasCodeTitle := func(substr string) bool {
		for _, g := range res.CodeOpportunities {
			if strings.Contains(strings.ToLower(g.Title), strings.ToLower(substr)) {
				return true
			}
		}
		return false
	}
	if !hasCodeTitle("Immich") {
		t.Fatalf("expected Immich albums code opportunity, got %+v", res.CodeOpportunities)
	}
	if !hasCodeTitle("Spotify") {
		t.Fatalf("expected Spotify shows/podcasts code opportunity, got %+v", res.CodeOpportunities)
	}
	if !hasCodeTitle("WhatsApp") {
		t.Fatalf("expected WhatsApp messages code opportunity, got %+v", res.CodeOpportunities)
	}
	if !hasCodeTitle("Apple Notes") {
		t.Fatalf("expected Apple Notes code opportunity, got %+v", res.CodeOpportunities)
	}
	if !hasCodeTitle("Todoist") {
		t.Fatalf("expected Todoist tasks code opportunity, got %+v", res.CodeOpportunities)
	}
	if len(res.UnmatchedMentions) == 0 || !strings.Contains(strings.ToLower(res.UnmatchedMentions[0]), "blink camera") {
		t.Fatalf("expected unmatched mention for Blink camera clips, got %+v", res.UnmatchedMentions)
	}
	// Verify email from raw user response did NOT leak into any WorkItem title/scope!
	for _, g := range res.CodeOpportunities {
		if g.WorkItem != nil && (strings.Contains(g.WorkItem.Title, "private@your-tailnet") || strings.Contains(g.WorkItem.ProposedScope, "private@your-tailnet")) {
			t.Fatalf("WorkItem leaked raw email: %+v", g.WorkItem)
		}
	}

	// 3. Custom parser seam + fail-open fallback on error.
	h.CoverageParser = failingCoverageParser{}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"response":"Apple Notes"}`))
	h.HandleAdminCoverage(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("fallback parser status=%d body=%s", w.Code, w.Body.String())
	}
	res = shared.CoverageCheckInResult{}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Parser != shared.CoverageParserDeclaredRegistry {
		t.Fatalf("expected fallback to declared-registry parser, got %q", res.Parser)
	}

	// 4. Bare kind mention ("my calendar") -> CaptureNow using declared unused route,
	// and kind mention when all routes exhausted -> fallback review action.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"response":"missing my calendar"}`))
	h.HandleAdminCoverage(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("bare kind checkin status=%d body=%s", w.Code, w.Body.String())
	}
	res = shared.CoverageCheckInResult{}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if len(res.CaptureNow) == 0 {
		t.Fatalf("expected CaptureNow action for bare kind 'calendar', got %+v", res)
	}
	act := defaultKindCaptureActionForDecl(CoverageKindDecl{ID: "custom-kind", Label: "custom kind"})
	if act == nil || act.Kind != "review" || act.Target != "custom-kind" {
		t.Fatalf("fallback action = %+v", act)
	}
	if !domainAliasMatchesDescription("missing podcasts", "Podcasts and episodes") {
		t.Fatal("expected domainAliasMatchesDescription to match podcasts")
	}
}

type failingCoverageParser struct{}

func (failingCoverageParser) Name() string { return "custom-llm" }
func (failingCoverageParser) Parse(context.Context, string, CoverageParseContext) (CoverageParseOutput, error) {
	return CoverageParseOutput{}, errors.New("upstream unavailable")
}

func TestCoverageAdmin_LifecycleAndMaintenanceBundle(t *testing.T) {
	h, host := newCoverageHandlers(t)
	dataDir := t.TempDir()
	h.DataDir = dataDir

	// GET /v1/admin/coverage
	w := httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodGet, "/v1/admin/coverage", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET coverage = %d", w.Code)
	}
	var ass shared.CoverageAssessment
	_ = json.Unmarshal(w.Body.Bytes(), &ass)
	var connectorGapID, setupGapID string
	for _, g := range ass.Gaps {
		if g.Category == shared.CoverageGapConnector && g.WorkItem != nil && connectorGapID == "" {
			connectorGapID = g.ID
		}
		if g.Category == shared.CoverageGapSetup && setupGapID == "" {
			setupGapID = g.ID
		}
	}
	if connectorGapID == "" || setupGapID == "" {
		t.Fatalf("expected both setup and connector gaps, got %v", gapIDs(ass.Gaps))
	}

	// Queue operator gap must be rejected with 400.
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+setupGapID+"/queue", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("queue setup gap = %d, want 400; body=%s", w.Code, w.Body.String())
	}

	// Dismiss & reopen setup gap.
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+setupGapID+"/dismiss", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("dismiss setup gap = %d; body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+setupGapID+"/reopen", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("reopen setup gap = %d; body=%s", w.Code, w.Body.String())
	}

	// Queue connector gap (URL-escaped ID).
	escaped := url.PathEscape(connectorGapID)
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/gaps/"+escaped+"/queue", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("queue connector gap = %d; body=%s", w.Code, w.Body.String())
	}
	var queued shared.CoverageGap
	_ = json.Unmarshal(w.Body.Bytes(), &queued)
	if queued.Status != shared.CoverageStatusQueued || queued.WorkItem == nil || queued.WorkItem.Status != shared.CoverageWorkStatusQueued {
		t.Fatalf("unexpected queued gap: %+v", queued)
	}

	// GET & POST /v1/admin/maintenance/coverage
	w = httptest.NewRecorder()
	h.HandleAdminMaintenanceCoverage(w, httptest.NewRequest(http.MethodGet, "/v1/admin/maintenance/coverage", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET maintenance coverage = %d", w.Code)
	}
	var bundle shared.CoverageBundle
	_ = json.Unmarshal(w.Body.Bytes(), &bundle)
	if len(bundle.QueuedWorkItems) != 1 {
		t.Fatalf("QueuedWorkItems len = %d, want 1", len(bundle.QueuedWorkItems))
	}

	// Add a check-in with private text, then verify exported bundle omits raw response.
	_ = os.MkdirAll(filepath.Join(dataDir, "maintenance"), 0o700)
	_, _ = h.Coverage.AppendCheckIn(shared.CoverageCheckInRecord{
		Response: "Very private personal text user@your-tailnet.ts.net",
		Parser:   shared.CoverageParserDeclaredRegistry,
	})
	w = httptest.NewRecorder()
	h.HandleAdminMaintenanceCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/maintenance/coverage", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST maintenance coverage = %d; body=%s", w.Code, w.Body.String())
	}
	var capRes coverage.CoverageCaptureResult
	_ = json.Unmarshal(w.Body.Bytes(), &capRes)
	raw, err := os.ReadFile(capRes.Path)
	if err != nil {
		t.Fatalf("read bundle: %v", err)
	}
	if bytes.Contains(raw, []byte("Very private personal text")) || bytes.Contains(raw, []byte("user@your-tailnet.ts.net")) {
		t.Fatalf("exported bundle leaked private check-in prose:\n%s", string(raw))
	}

	// Record ticket back to Aegis.
	ticketBody := `{"updates":[{"gap_id":"` + connectorGapID + `","ticket_number":499,"ticket_url":"https://github.com/fudomunro/aegis/issues/499"}]}`
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/tickets", strings.NewReader(ticketBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("record tickets = %d; body=%s", w.Code, w.Body.String())
	}
	after := h.CoverageAssessment()
	foundTicket := false
	for _, g := range after.Gaps {
		if g.ID == connectorGapID && g.Status == shared.CoverageStatusTicketed && g.TicketNumber == 499 {
			foundTicket = true
		}
	}
	if !foundTicket {
		t.Fatal("expected gap to show ticketed status and issue #499")
	}
	if len(host.audits) == 0 {
		t.Fatal("expected redacted admin audit actions")
	}
	for _, a := range host.audits {
		if strings.Contains(a.action, "private") || strings.Contains(a.target, "private") {
			t.Fatalf("audit record leaked user prose: %+v", a)
		}
	}
}

func TestCoverageAdmin_ErrorAndMethodEdges(t *testing.T) {
	h, _ := newCoverageHandlers(t)
	h.DataDir = ""

	cases := []struct {
		method string
		path   string
		body   string
		want   int
		fn     func(http.ResponseWriter, *http.Request)
	}{
		{http.MethodPut, "/v1/admin/coverage", "", http.StatusMethodNotAllowed, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage", "", http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodGet, "/v1/admin/coverage/checkin", "", http.StatusMethodNotAllowed, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/checkin", "{bad", http.StatusBadRequest, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/checkin", `{"confirm_kinds":["nonexistent"]}`, http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/checkin", `{"dismiss_gap_ids":["nonexistent"]}`, http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/checkin", `{"want_gap_ids":["nonexistent"]}`, http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodGet, "/v1/admin/coverage/tickets", "", http.StatusMethodNotAllowed, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/tickets", "{bad", http.StatusBadRequest, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/tickets", `{"updates":[]}`, http.StatusBadRequest, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/tickets", `{"updates":[{"gap_id":"x","ticket_number":0}]}`, http.StatusBadRequest, h.HandleAdminCoverage},
		{http.MethodGet, "/v1/admin/coverage/gaps/abc/dismiss", "", http.StatusMethodNotAllowed, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/gaps/abc/unknown", "", http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/gaps/missing/dismiss", "", http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/gaps/missing/reopen", "", http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/coverage/gaps/missing/queue", "", http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodGet, "/v1/admin/coverage/nope", "", http.StatusNotFound, h.HandleAdminCoverage},
		{http.MethodPost, "/v1/admin/maintenance/coverage", "", http.StatusInternalServerError, h.HandleAdminMaintenanceCoverage},
		{http.MethodPut, "/v1/admin/maintenance/coverage", "", http.StatusMethodNotAllowed, h.HandleAdminMaintenanceCoverage},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		var body *strings.Reader
		if tc.body != "" {
			body = strings.NewReader(tc.body)
			tc.fn(w, httptest.NewRequest(tc.method, tc.path, body))
		} else {
			tc.fn(w, httptest.NewRequest(tc.method, tc.path, nil))
		}
		if w.Code != tc.want {
			t.Errorf("%s %s (%s) = %d, want %d (body=%s)", tc.method, tc.path, tc.body, w.Code, tc.want, w.Body.String())
		}
	}

	// Disabled coverage store returns 503 on mutating routes.
	h.Coverage = nil
	for _, p := range []string{"/v1/admin/coverage/checkin", "/v1/admin/coverage/tickets", "/v1/admin/coverage/gaps/a/dismiss", "/v1/admin/coverage/gaps/a/reopen", "/v1/admin/coverage/gaps/a/queue"} {
		w := httptest.NewRecorder()
		h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, p, strings.NewReader("{}")))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with nil store = %d, want 503", p, w.Code)
		}
	}
}

type customOKCoverageParser struct{}

func (customOKCoverageParser) Name() string { return "custom-ok" }
func (customOKCoverageParser) Parse(context.Context, string, CoverageParseContext) (CoverageParseOutput, error) {
	return CoverageParseOutput{
		CodeOpportunities: []shared.CoverageGap{{
			ID:       "support-gap:custom:notes",
			Category: shared.CoverageGapSupport,
			Priority: shared.CoveragePriorityP1,
			Source:   shared.CoverageSourceUserCheckIn,
			Title:    "Add custom notes import",
			Status:   shared.CoverageStatusOpen,
			WorkItem: &shared.CoverageWorkItem{
				Signature: shared.CoverageSignature(shared.CoverageWorkLocalImport, "custom", "notes"),
				Title:     "Add custom notes import",
				WorkKind:  shared.CoverageWorkLocalImport,
			},
		}},
	}, nil
}

func TestCoverageAdmin_CustomParserSuccessAndStaleCheckIn(t *testing.T) {
	h, _ := newCoverageHandlers(t)
	h.CoverageParser = customOKCoverageParser{}

	// Empty body check-in records cleanly without error.
	w := httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("empty checkin = %d; body=%s", w.Code, w.Body.String())
	}

	// Custom parser success path.
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"response":"custom notes"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("custom parser checkin = %d; body=%s", w.Code, w.Body.String())
	}
	var res shared.CoverageCheckInResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Parser != "custom-ok" || len(res.CodeOpportunities) != 1 {
		t.Fatalf("unexpected custom parser result: %+v", res)
	}

	// Stale check-in timestamp (>7 days ago) re-triggers NeedsCheckIn when gaps remain.
	ass := h.buildCoverageAssessment(time.Now().UTC().Add(10 * 24 * time.Hour))
	if !ass.NeedsCheckIn {
		t.Fatalf("expected NeedsCheckIn=true when last check-in is stale: %+v", ass)
	}

	// Oversized body returns 413.
	oversized := strings.Repeat("a", shared.MaxAdminBodyBytes+10)
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"response":"`+oversized+`"}`)))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", w.Code)
	}
}

func TestCoverageAssessment_FreshnessAndNeedsAuthAndGrantOff(t *testing.T) {
	h, host := newCoverageHandlers(t)
	// Add a configured service that needs auth (no token).
	host.services = append(host.services, ServiceFacts{
		ID:         "youtube-music",
		Name:       "YouTube Music",
		Action:     "inject",
		Connection: "youtube-music",
	})
	// Track a stale copy and put spotify under management for playlists,
	// then set playlists grant to none so grant_gap:disabled fires.
	if _, err := h.Copies.Upsert(copies.Record{
		Kind:          "playlists",
		EntityKey:     "playlists:spotify:p1",
		SourceService: "spotify",
		SourceID:      "p1",
		Service:       "youtube-music",
		ExternalID:    "y1",
		Role:          copies.CopyRoleMirror,
		Version:       copies.Version{ItemCount: 1},
	}); err != nil {
		t.Fatalf("upsert copy: %v", err)
	}
	if err := h.Copies.MarkChecked("playlists", "playlists:spotify:p1", "youtube-music", "y1", copies.CopyStatusStale); err != nil {
		t.Fatalf("mark stale: %v", err)
	}
	_, _ = h.Ownership.Reopen("playlists")
	// Reopen contacts? No, confirm playlists' owner grant is none while contacts is under management
	// so grant-gap:disabled fires on contacts, and stale freshness fires on playlists!
	h.Connectors["youtube-music"] = connectors.NewYouTubeMusicConnector(host)
	h.Host.(*coverageTestHost).grants = shared.GrantMap{
		"contacts": shared.AccessNone,
		"playlists": shared.AccessRead,
	}

	ass := h.CoverageAssessment()
	byID := map[string]shared.CoverageGap{}
	for _, g := range ass.Gaps {
		byID[g.ID] = g
	}
	if _, ok := byID["setup-gap:youtube-music:auth"]; !ok {
		t.Fatalf("expected needs-auth setup gap for youtube-music; got %v", gapIDs(ass.Gaps))
	}
	if _, ok := byID["capture-gap:playlists:freshness"]; !ok {
		t.Fatalf("expected stale freshness capture gap for playlists; got %v", gapIDs(ass.Gaps))
	}
	if _, ok := byID["grant-gap:contacts:disabled"]; !ok {
		t.Fatalf("expected disabled grant gap for captured contacts; got %v", gapIDs(ass.Gaps))
	}
}

func TestCoverageCheckIn_StructuredMissingItems(t *testing.T) {
	h, _ := newCoverageHandlers(t)
	dataDir := t.TempDir()
	h.DataDir = dataDir

	// Assessment exposes declared domain and access-method options for the wizard UI.
	ass := h.CoverageAssessment()
	if len(ass.Domains) == 0 || len(ass.AccessMethods) != 6 {
		t.Fatalf("expected declared domains and access methods on assessment: domains=%d access=%d", len(ass.Domains), len(ass.AccessMethods))
	}

	// Submit structured missing items:
	// 1. Known Aegis service not yet configured (Google Drive) -> CaptureNow
	// 2. New source + domain + access method + private path (Apple Notes) -> CodeOpportunity (support_gap, scrubbed)
	// 3. Connected service with unsupported kind (Spotify podcasts) -> CodeOpportunity (connector_gap)
	// 4. Existing library kind without source (contacts) -> CaptureNow
	payload := `{
		"complete": false,
		"missing_items": [
			{"data_kind": "documents", "source_name": "Google Drive", "access_method": "oauth_api"},
			{"data_kind": "notes", "source_name": "Apple Notes", "access_method": "local_files", "location_hint": "Stored in /Users/alice/Notes as Markdown"},
			{"data_kind": "podcasts", "source_name": "Spotify", "access_method": "oauth_api"},
			{"data_kind": "contacts", "source_name": "", "access_method": "export_file"}
		]
	}`
	w := httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(payload)))
	if w.Code != http.StatusOK {
		t.Fatalf("structured checkin status=%d body=%s", w.Code, w.Body.String())
	}
	var res shared.CoverageCheckInResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.MatchedItems) != 4 {
		t.Fatalf("expected 4 matched items, got %+v", res.MatchedItems)
	}
	if res.MatchedItems[0].Disposition != shared.CoverageDispositionCaptureNow {
		t.Fatalf("expected Google Drive to resolve capture_now, got %+v", res.MatchedItems[0])
	}
	if res.MatchedItems[1].Disposition != shared.CoverageDispositionNeedsSupport {
		t.Fatalf("expected Apple Notes to resolve needs_support, got %+v", res.MatchedItems[1])
	}
	if res.MatchedItems[2].Disposition != shared.CoverageDispositionNeedsSupport {
		t.Fatalf("expected Spotify podcasts to resolve needs_support, got %+v", res.MatchedItems[2])
	}
	if res.MatchedItems[3].Disposition != shared.CoverageDispositionCaptureNow {
		t.Fatalf("expected bare contacts kind to resolve capture_now, got %+v", res.MatchedItems[3])
	}

	// Verify Apple Notes work item is scrubbed (no /Users/alice leak) and retains structured access method.
	foundAppleNotes := false
	for _, g := range res.CodeOpportunities {
		if strings.Contains(g.Title, "Apple Notes") {
			foundAppleNotes = true
			if g.AccessMethod != shared.CoverageAccessLocalFiles {
				t.Fatalf("expected AccessMethod=local_files, got %+v", g)
			}
			if g.WorkItem == nil || g.WorkItem.WorkKind != shared.CoverageWorkLocalImport {
				t.Fatalf("expected local-import work item, got %+v", g.WorkItem)
			}
			if strings.Contains(g.Summary, "/Users/alice") || (g.WorkItem != nil && strings.Contains(g.WorkItem.ProposedScope, "/Users/alice")) {
				t.Fatalf("structured missing item leaked local path: gap=%+v wi=%+v", g, g.WorkItem)
			}
		}
	}
	if !foundAppleNotes {
		t.Fatalf("expected Apple Notes code opportunity, got %+v", res.CodeOpportunities)
	}

	// Verify persisted assessment still carries AccessMethod and clean summary after reload.
	after := h.CoverageAssessment()
	foundPersisted := false
	for _, g := range after.Gaps {
		if strings.Contains(g.Title, "Apple Notes") {
			foundPersisted = true
			if g.AccessMethod != shared.CoverageAccessLocalFiles {
				t.Fatalf("expected persisted AccessMethod=local_files, got %+v", g)
			}
		}
	}
	if !foundPersisted {
		t.Fatalf("expected Apple Notes gap persisted in assessment, got %+v", after.Gaps)
	}

	// Verify captured maintenance bundle never leaks private location hint.
	w = httptest.NewRecorder()
	h.HandleAdminMaintenanceCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/maintenance/coverage", strings.NewReader("{}")))
	if w.Code != http.StatusOK {
		t.Fatalf("bundle status=%d body=%s", w.Code, w.Body.String())
	}
	var capRes coverage.CoverageCaptureResult
	_ = json.Unmarshal(w.Body.Bytes(), &capRes)
	raw, err := os.ReadFile(capRes.Path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("/Users/alice")) {
		t.Fatalf("coverage bundle leaked private path: %s", string(raw))
	}
}
