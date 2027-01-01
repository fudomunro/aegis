package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/admin"
	"github.com/fudomunro/aegis/internal/connectors"
)

// TestAdminHTML_UICleanup pins the restructured 4-area daily-use admin UI:
// Overview (/), Library (/library, /sources), Connections (/connections, /services),
// Maintenance (/maintenance, /hygiene, /sync), and narrow Advanced (/advanced).
func TestAdminHTML_UICleanup(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()

	for _, want := range []string{
		`class="brand-home"`,
		`id="tab-home" href="/"`,
		`aria-current="page"`,
		`id="panel-home"`,
		`id="tab-library"`,
		`id="panel-library"`,
		`id="tab-connections"`,
		`id="panel-connections"`,
		`id="tab-maintenance"`,
		`id="panel-maintenance"`,
		`id="tab-advanced"`,
		`id="panel-advanced"`,
		// Sub-navigation inside Library, Connections, Maintenance
		`data-library-view="browse"`,
		`data-library-view="sources"`,
		`data-conn-view="services"`,
		`data-conn-view="grants"`,
		`data-maint-view="hygiene"`,
		`data-maint-view="sync"`,
		// Overview summary cards, unified attention list, collapsible flow map
		`id="overview-metrics"`,
		`id="home-attention"`,
		`id="flow-map-details"`,
		`id="home-coverage-strip"`,
		`id="home-sync-strip"`,
		// Advanced table of contents stays narrow (ops & diagnostics only)
		`class="toc"`,
		"On this page",
		`href="#section-aperture"`,
		`href="#section-runtime"`,
		`href="#section-cache"`,
		`href="#section-coverage"`,
		`href="#section-copies"`,
		`id="section-aperture"`,
		`id="panel-aperture"`,
		`id="section-cache"`,
		`id="section-runtime"`,
		`id="aperture-open"`,
		`id="aperture-config-snippet"`,
		`id="aperture-health-summary"`,
		"Point Aperture at Aegis",
		"loadApertureSetup",
		"expectedApertureConfig",
		"/v1/admin/hook-health",
		// Friendly durable URLs including new routes + backward-compatible aliases
		"TAB_ROUTES",
		"tabFromPath",
		"pathForTab",
		"history.pushState",
		"history.replaceState",
		`"home"`,
		`"library"`,
		`"sources"`,
		`"connections"`,
		`"services"`,
		`"maintenance"`,
		`"hygiene"`,
		`"sync"`,
		`"advanced"`,
		`id="services-help"`,
		`id="map-recent"`,
		`id="cache-body"`,
		`id="runtime-body"`,
		"renderServicesHelp",
		"FLOW_TABS",
		"map-svg-wrap",
		// Dedicated Library renderers for transactions, documents, places, and custom kinds
		"renderTransactionCards",
		"renderDocumentCards",
		"renderPlaceCards",
		"renderGenericKindCards",
		// Service card hierarchy
		"svc-card",
		"svc-title-row",
		"svc-name",
		"svc-body",
		"svc-flow",
		"svc-connection",
		"svc-details",
		"serviceConnectionInline",
		"supports_photo_picker",
		"Pick photos",
		"svc-advanced",
		"data-service-advanced",
		"openAdvanced",
		"serviceFlowRows",
		"serviceConnectionStatus",
		"serviceLibraryKinds",
		"data-service-flow",
		"data-service-status",
		"Agents → Aegis → service",
		"has_event_provider",
		"has_message_provider",
		"svc-setup-drawer",
		// Data grants live in Connections -> Data grants
		`id="agent-data-access-help"`,
		`id="data-grant-panel"`,
		"typeOtherAccessorsHTML",
		"type-access-row",
		"Saves to",
		"NARROWED_LEVEL_LABELS",
		"dataTypeIconHTML",
		"perm-type-icon",
		"data-type-icon",
		// Mail archive & Takeout moved into Library -> Sources & imports
		`id="section-mail-archive"`,
		`id="mail-archive-summary"`,
		`id="mail-archive-body"`,
		`id="sync-mail-archive"`,
		`id="sync-mail-archive-restart"`,
		`id="reload-mail-archive"`,
		"/v1/admin/mail/status",
		"/v1/admin/mail/sync",
		"/v1/admin/mail/import",
		"runMailArchiveSync",
		"MAIL_SYNC_MAX_BATCHES",
		"takeout-path",
		"sync-takeout",
		"runTakeoutSync",
		"Google Takeout",
		"read-only sync",
		`id="import-store-panels"`,
		"/v1/admin/import-stores",
		"loadImportStores",
		"renderImportStorePanels",
		"wireImportStorePanel",
		"importSummaryLine",
		// User-defined kinds live in Library -> Sources & imports
		`id="section-user-kinds"`,
		// Data directory surface
		"data_dir",
		"Data dir:",
		// Search index surface
		"/v1/admin/search/status",
		"loadSearchStatus",
		"searchBadgeFor",
		"q-chip",
		// Branding
		`rel="icon"`,
		"/favicon.ico",
		"/favicon.svg",
		"/logo.svg",
		"brand-mark",
		"brand-name",
		// Copy ledger in Advanced (collapsed details)
		`id="copy-status-filter"`,
		`data-copy-filter`,
		"copySummaryBadge",
		"copyStatusChip",
		"sourceCopyDetailLines",
		`id="copies-summary"`,
		`id="copies-body"`,
		`id="reload-copies"`,
		`data-copies-status`,
		"/me/copies",
		"Copy ledger",
		"matchesCopyFilter",
		"copyStatusOfSources",
		// Single unified maintenance badge (no duplicate badges across two tabs)
		`id="maintenance-badge"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin HTML missing UI cleanup marker %q", want)
		}
	}

	for _, gone := range []string{
		`id="status-strip"`,
		"renderStatusStrip",
		`>Overview</button>`,
		`class="brand-group"`,
		`id="tab-cache"`,
		`id="tab-runtime"`,
		`id="panel-cache"`,
		`id="panel-runtime"`,
		`id="tab-map"`,
		`id="panel-map"`,
		`id="tab-aperture"`,
		"Setup wizard",
		"/v1/setup",
		"Aegis Admin",
		// Removed duplicated / confusing surfaces
		`id="setup-immich"`,
		`id="setup-ynab"`,
		`id="library-hygiene-badge"`,
		`id="hygiene-tab-badge"`,
		`id="library-hygiene-hint"`,
		`id="map-libraries"`,
		`id="advanced-open-sync"`,
		`id="toc-import-stores"`,
		`agents call " + endpoint`,
	} {
		if strings.Contains(body, gone) {
			t.Fatalf("admin HTML still contains removed piece %q", gone)
		}
	}
}

func TestHandleSetup_Removed(t *testing.T) {
	// The setup wizard route is gone; /v1/setup must not be a documented admin path.
	// Route wiring lives in main(); assert the HTML/markup no longer advertises it.
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)
	if strings.Contains(w.Body.String(), "/v1/setup") {
		t.Fatal("admin HTML must not reference removed /v1/setup wizard")
	}
}

// TestAdminHTML_OwnershipPanel pins the data-ownership surface (issue #165)
// where it now lives: merged into the library sources display, with the
// toggle that carries the confirmation state, and rendering connector-
// declared labels from the API rather than restating them.
func TestAdminHTML_OwnershipPanel(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()

	for _, want := range []string{
		`id="library-sources"`,
		"renderLibrarySourceOverview",
		"renderOwnershipIntoSources",
		"ownershipByKind",
		"ensureLibraryKindEntry",
		"loadOwnership",
		"ownershipHref",
		"data-ownership-toggle",
		`role="switch"`,
		"aria-checked",
		"/v1/admin/ownership",
		"I have all my ",
		// Kinds that used to have no library page stay confirmable.
		`data-library-kind="documents"`,
		`data-library-kind="places"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin HTML missing ownership marker %q", want)
		}
	}
	// The toggle carries the state, so status badges and the old standalone
	// panel are gone.
	for _, gone := range []string{
		"needs confirmation",
		"data-ownership-confirm",
		"data-ownership-reopen",
		`id="ownership-kinds"`,
		`id="ownership-summary"`,
		`id="reload-ownership"`,
	} {
		if strings.Contains(body, gone) {
			t.Fatalf("admin HTML still contains %q — the toggle in the sources box is the state", gone)
		}
	}
	// A fetch POST without a Content-Type sends text/plain and the write
	// guard rejects it; the toggle must declare JSON like every other write.
	if !strings.Contains(body, `method: "POST", body: "{}", headers: { "Content-Type": "application/json" }`) {
		t.Fatal("ownership toggle POST must set Content-Type: application/json")
	}
	// Provider copy stays with the connectors: the panel must not restate
	// the declared route labels (issue #254).
	for _, label := range []string{
		"Import Signal chats",
		"Import Quicken exports",
		"Import Timeline exports",
		"Import a mail export",
		"Set up Immich",
		"Set up YNAB",
		"Connect Spotify",
	} {
		if strings.Contains(body, label) {
			t.Fatalf("admin HTML restates connector route label %q — render it from /v1/admin/ownership", label)
		}
	}
}

func TestAdminHTML_ConflictsPanel(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()

	for _, want := range []string{
		`id="library-conflicts"`,
		"loadSyncConflicts",
		"conflictFieldLabels",
		"data-conflict-resolve",
		"data-conflict-action",
		`/v1/admin/sync/conflicts`,
		"Accept makes the edit canonical",
		"Reject restores the canonical version",
		"Sync conflicts (",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin HTML missing conflicts marker %q", want)
		}
	}
	// The panel writes through the same JSON fetch guard as every other
	// admin write.
	if !strings.Contains(body, `encodeURIComponent(id) + "/" + (accept ? "accept" : "reject")`) {
		t.Fatal("conflict buttons must post accept/reject by id")
	}
}

// TestAdminHTML_HygienePanel pins the Data hygiene admin surface inside
// Maintenance: durable /hygiene SPA route, declaration-driven check &
// rule-fields rendering, cleanup opportunity queue first, single Maintenance
// badge, and admin-only API paths.
func TestAdminHTML_HygienePanel(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()

	for _, want := range []string{
		`data-maint-view="hygiene"`,
		`id="panel-hygiene"`,
		`id="maintenance-badge"`,
		`id="maint-hygiene-count"`,
		`id="hygiene-checks"`,
		`id="hygiene-opportunities"`,
		`id="hygiene-filter-service"`,
		`id="hygiene-filter-kind"`,
		`id="hygiene-status-filter"`,
		`id="hygiene-batch-bar"`,
		`id="hygiene-batch-approve"`,
		`id="hygiene-batch-dismiss"`,
		`id="hygiene-select-all"`,
		`id="hygiene-store-notice"`,
		`id="hygiene-queue-notice"`,
		`id="hygiene-checks-section"`,
		`hygiene: "/hygiene"`,
		`"/hygiene"`,
		"/v1/admin/hygiene/checks",
		"/v1/admin/hygiene/opportunities",
		"loadHygieneTab",
		"loadHygieneBadge",
		"applyHygieneBadges",
		"hygieneRuleFieldHTML",
		`data-hyg-type="bool"`,
		`data-hyg-type="int"`,
		`data-hyg-type="string"`,
		`data-hyg-type="string[]"`,
		`data-hyg-check-toggle`,
		`data-hyg-check-save`,
		`data-hyg-check-run`,
		`data-hyg-cadence`,
		`data-hyg-opp-approve`,
		`data-hyg-opp-confirm-approve`,
		`data-hyg-opp-edit-canonical`,
		`data-hyg-canonical-name`,
		`data-hyg-canonical-reset`,
		`data-hyg-canonical-preview`,
		`data-hyg-canonical-summary`,
		`data-hyg-canonical-done`,
		`data-hyg-canonical-cancel`,
		`data-hyg-opp-dry-run`,
		`data-hyg-opp-dismiss`,
		`data-hyg-opp-select`,
		`data-hyg-cancel-job`,
		"Edit canonical name",
		"Canonical display name",
		"supports_canonical_rename",
		"default_canonical_name",
		"custom_canonical_name",
		"canonical_name",
		"canonical_names",
		"Confirm upstream change",
		"This connector cannot apply changes automatically",
		"isSafeHttpUrl",
		"hygHasRealTime",
		`rel="noopener noreferrer"`,
		"Dry run passed",
		"Sync job queue is disabled",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin HTML missing hygiene UI marker %q", want)
		}
	}
	if strings.Contains(body, "/me/hygiene") {
		t.Fatal("admin HTML must not reference agent-facing /me/hygiene paths")
	}
}

// TestAdminHTML_SyncActivityPanel pins the unified Sync & changes surface inside
// Maintenance: durable /sync SPA route, summary strip & breakdowns, multi-axis
// filters, Home strip, Hygiene cross-link, and admin-only API paths.
func TestAdminHTML_SyncActivityPanel(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()

	for _, want := range []string{
		`data-maint-view="sync"`,
		`id="maint-sync-count"`,
		`id="maintenance-view-sync"`,
		`sync: "/sync"`,
		`id="home-sync-strip"`,
		`id="home-sync-mutating-link"`,
		`id="home-sync-view-link"`,
		`id="sync-window-filter"`,
		`data-sync-window="24h"`,
		`data-sync-window="7d"`,
		`data-sync-window="30d"`,
		`id="sync-summary-cards"`,
		`id="sync-breakdowns"`,
		`id="sync-recent-mutations"`,
		`id="sync-effect-filter"`,
		`data-sync-effect="mutating"`,
		`data-sync-effect="delete"`,
		`data-sync-effect="write"`,
		`data-sync-effect="read"`,
		`id="sync-filter-service"`,
		`id="sync-filter-kind"`,
		`id="sync-filter-job-type"`,
		`id="sync-filter-outcome"`,
		`id="sync-ops-body"`,
		`id="sync-ops-pager"`,
		`/v1/admin/sync/operations`,
		`/v1/admin/sync/summary`,
		`id="hygiene-recent-ops"`,
		`id="hygiene-view-sync-ops"`,
		`/sync?job_type=hygiene_check,hygiene_apply`,
		`loadSyncPage`,
		`isUnfiltered24h`,
		`syncEffectBadgeHTML(op.effect, false)`,
		`local_import: "Local import"`,
		`loadSyncBadgeAndHomeStrip`,
		`loadHygieneRecentOperations`,
		`applySyncQueryParams`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin HTML missing sync activity marker %q", want)
		}
	}
	for _, forbidden := range []string{"/me/sync/operations", "/me/sync/summary"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("admin HTML must not reference agent-facing %q", forbidden)
		}
	}
}

// TestAdminHTML_TombstonesPanel pins the sync tombstones, delete propagation,
// recovery, and delete-conflict UI markers unified in Maintenance (issue #369).
func TestAdminHTML_TombstonesPanel(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()

	for _, want := range []string{
		`id="library-tombstones"`,
		`id="sync-tombstones-panel"`,
		`id="sync-tombstones-body"`,
		`data-copy-filter="deleted"`,
		`deleted: "deleted on purpose"`,
		"/v1/admin/sync/tombstones",
		"loadSyncTombstones",
		"loadSyncPageTombstones",
		"bindTombstoneActions",
		"data-tombstone-propagate",
		"data-tombstone-restore",
		"data-tombstone-dismiss",
		"delete_propagate: \"Delete propagation\"",
		"conflicted (",
		"looksLikeEntityKey",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin HTML missing tombstone UI marker %q", want)
		}
	}
	if strings.Contains(body, "/me/sync/tombstones") {
		t.Fatal("admin HTML must not reference agent-facing /me/sync/tombstones")
	}
}

// TestAdminLoginHTML_BrowserSignInGate verifies that unauthenticated browser
// navigations (Accept: text/html) to admin SPA shell routes receive a clean
// 401 HTML sign-in page with no admin API surface exposed, while non-HTML
// requests still receive 401 JSON, agent keys receive 403, and the published
// API listener still returns 404.
func TestAdminLoginHTML_BrowserSignInGate(t *testing.T) {
	srv := adminSplitServer(t)

	// Browser navigation without credentials on admin listener -> 401 HTML sign-in.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("browser unauth GET / = %d, want 401", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "Admin key required") || !strings.Contains(body, "aegis.admin.apiKey") {
		t.Fatalf("expected sign-in HTML, got %q", body)
	}
	if strings.Contains(body, "/v1/admin/") {
		t.Fatalf("sign-in HTML must not advertise admin API routes")
	}

	// Non-HTML unauthenticated request still gets 401 JSON.
	reqJSON := httptest.NewRequest(http.MethodGet, "/", nil)
	wJSON := httptest.NewRecorder()
	dispatchAdmin(srv, wJSON, reqJSON)
	if wJSON.Code != http.StatusUnauthorized || !strings.HasPrefix(wJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("non-HTML unauth GET / = %d (%s), want 401 JSON", wJSON.Code, wJSON.Header().Get("Content-Type"))
	}

	// Agent key with Accept: text/html still gets 403 forbidden (never login page).
	reqAgent := httptest.NewRequest(http.MethodGet, "/", nil)
	reqAgent.Header.Set("Accept", "text/html")
	reqAgent.Header.Set("Authorization", "Bearer agent-key")
	wAgent := httptest.NewRecorder()
	dispatchAdmin(srv, wAgent, reqAgent)
	if wAgent.Code != http.StatusForbidden {
		t.Fatalf("agent key GET / = %d, want 403", wAgent.Code)
	}

	// Published API listener still returns 404 even with Accept: text/html.
	reqPub := withExternalAPI(httptest.NewRequest(http.MethodGet, "/", nil))
	reqPub.Header.Set("Accept", "text/html")
	wPub := httptest.NewRecorder()
	apiAllowlistGate(srv.AdminMiddleware(srv.admin().HandleAdmin)).ServeHTTP(wPub, reqPub)
	if wPub.Code != http.StatusNotFound {
		t.Fatalf("published API listener GET / = %d, want 404", wPub.Code)
	}
}

// TestAdminSummary_HonestCredentialFlags verifies /v1/admin/summary exposes
// presence-only static credential, onboarder, and sample fixture flags so the
// Connections UI shows accurate status badges instead of "No OAuth".
func TestAdminSummary_HonestCredentialFlags(t *testing.T) {
	cfg := &Config{
		Services: []Service{
			{ID: "sample-shire", Name: "Sample Shire", Action: "inject", Endpoint: "sample://library", Dataset: "shire"},
			{ID: "immich", Name: "Immich", Action: "inject", Endpoint: "http://127.0.0.1:2283/api", Headers: map[string]string{"X-API-Key": "secret-value"}},
		},
	}
	srv := testServerWithBase(cfg, "https://aegis.example.com")
	srv.connectors["immich"] = connectors.NewImmichConnector(srv)

	req := httptest.NewRequest(http.MethodGet, "/v1/admin/summary", nil)
	req.Header.Set("X-Api-Key", "test-key")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(srv.admin().HandleAdminSummary)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "secret-value") {
		t.Fatal("summary leaked static API key value")
	}
	var payload admin.AdminSummary
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byID := map[string]admin.AdminService{}
	for _, s := range payload.Services {
		byID[s.ID] = s
	}
	if !byID["sample-shire"].IsSample {
		t.Fatalf("expected sample-shire IsSample=true, got %+v", byID["sample-shire"])
	}
	imm := byID["immich"]
	if !imm.HasAPIKey || imm.StaticCredentialLabel == "" || !imm.HasOnboarder {
		t.Fatalf("expected immich HasAPIKey=true, StaticCredentialLabel set, HasOnboarder=true, got %+v", imm)
	}
}
