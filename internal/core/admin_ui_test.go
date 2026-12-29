package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Issue #69 UI cleanup markers: no top-bar stats, Advanced tab consolidates
// cache/runtime/map details, setup wizard removed, Services help when empty.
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
		`id="tab-home"`,
		`id="panel-home"`,
		`id="tab-services"`,
		`id="tab-library"`,
		`id="tab-hygiene"`,
		`id="panel-hygiene"`,
		`id="tab-advanced"`,
		`id="panel-advanced"`,
		// Aperture setup lives under Advanced (issue #150), not a top-level tab
		`id="section-aperture"`,
		`id="panel-aperture"`,
		// TOC jumps across Advanced's mixed sections
		`class="toc"`,
		"On this page",
		`href="#section-library-datasets"`,
		`href="#section-mail-archive"`,
		`href="#section-copies"`,
		`id="section-cache"`,
		`id="section-runtime"`,
		`id="aperture-open"`,
		`id="aperture-config-snippet"`,
		`id="aperture-health-summary"`,
		"Point Aperture at Aegis",
		"loadApertureSetup",
		"expectedApertureConfig",
		"/v1/admin/hook-health",
		// Friendly durable URLs (issue #150)
		"TAB_ROUTES",
		"tabFromPath",
		"pathForTab",
		"history.pushState",
		"history.replaceState",
		`"home"`,
		`"library"`,
		`"services"`,
		`"hygiene"`,
		`"advanced"`,
		`id="services-help"`,
		`id="map-libraries"`,
		`id="map-recent"`,
		`id="cache-body"`,
		`id="runtime-body"`,
		"Connect your services",
		"renderServicesHelp",
		"FLOW_TABS",
		"map-svg-wrap",
		// Map icons cover every library kind including newer ones (issue #150 follow-up)
		`transactions: "M4 2h8v12l-2-1.2L8 14l-2-1.2L4 14V2Zm2 3.5h4M6 8h4M6 10.5h2.5"`,
		`places: "M8 13.8c2.9-3.4 4.3-5.5 4.3-7.3a4.3 4.3 0 1 0-8.6 0c0 1.8 1.4 3.9 4.3 7.3ZM8 7.8a1.6 1.6 0 1 0 0-3.2 1.6 1.6 0 0 0 0 3.2Z"`,
		// Services card hierarchy (polish): name + data flow + connection first
		"svc-card",
		"svc-title-row",
		"svc-name",
		"svc-flow",
		"svc-connection",
		"svc-details",
		"svc-body",
		"serviceConnectionInline",
		// Photo picker shares the title-line connection cluster
		"supports_photo_picker",
		"Pick photos",
		// Advanced toggle under the permissions form (flow + details)
		"svc-advanced",
		"data-service-advanced",
		"openAdvanced",
		"<summary>Advanced</summary>",
		"serviceFlowRows",
		"serviceConnectionStatus",
		"serviceLibraryKinds",
		"data-service-flow",
		"data-service-status",
		"Agents → Aegis → service",
		"has_event_provider",
		"has_message_provider",
		// Connect/Reconnect only when not connected (issue #69 polish)
		"!status.connected",
		`"Reconnect"`,
		// Shared instructions above filter; form stays on each card
		`id="agent-data-access-help"`,
		`id="data-grant-panel"`,
		"typeOtherAccessorsHTML",
		"type-access-row",
		"Saves to",
		// Kind icons on permission form labels
		"dataTypeIconHTML",
		"perm-type-icon",
		"data-type-icon",
		// Mail archive sync controls on Advanced (local compressed mailbox)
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
		// Local import store panels (issue #393) render from the
		// connectors registry — declared copy, no per-store markup.
		`id="import-store-panels"`,
		`id="toc-import-stores"`,
		"/v1/admin/import-stores",
		"loadImportStores",
		"renderImportStorePanels",
		"wireImportStorePanel",
		"importSummaryLine",
		// Data directory surface (issue #74)
		"data_dir",
		"Data dir:",
		// Search index surface (issue #178): status endpoint + q= chips
		"/v1/admin/search/status",
		"loadSearchStatus",
		"searchBadgeFor",
		"q-chip",
		"Search index",
		// Branding (issue #87): favicon + logo
		`rel="icon"`,
		"/favicon.ico",
		"/favicon.svg",
		"/logo.svg",
		"brand-mark",
		"brand-name",
		// Copy ledger visualization (issue #90)
		`id="copy-status-filter"`,
		`data-copy-filter`,
		"copySummaryBadge",
		"copyStatusChip",
		"sourceCopyDetailLines",
		"sourceSection",
		`id="copies-summary"`,
		`id="copies-body"`,
		`id="reload-copies"`,
		`data-copies-status`,
		"/me/copies",
		"Copy ledger",
		"matchesCopyFilter",
		"copyStatusOfSources",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin HTML missing UI cleanup marker %q", want)
		}
	}

	for _, gone := range []string{
		`id="status-strip"`,
		"renderStatusStrip",
		`id="tab-cache"`,
		`id="tab-runtime"`,
		`id="panel-cache"`,
		`id="panel-runtime"`,
		`id="tab-map"`,
		`id="panel-map"`,
		// Dead boot-time listeners on elements the onboarding seam removed:
		// a null addEventListener aborts the whole init sequence.
		"copyFromEl",
		"copy-immich-install",
		"copy-immich-env",
		"copy-immich-go-install",
		// Aperture is under Advanced, not a top-level tab (issue #150)
		`id="tab-aperture"`,
		"Setup wizard",
		"/v1/setup",
		"Aegis Admin",
		// Instructions are not repeated on every card form
		"<h4>Agent data access</h4>",
		"Choose what agents can use on this service",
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

// TestAdminHTML_HygienePanel pins the Data hygiene admin surface: dedicated SPA
// route, declaration-driven check & rule-fields rendering, cleanup opportunity
// queue controls, Library pending count badge, and admin-only API paths.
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
		`id="tab-hygiene"`,
		`id="panel-hygiene"`,
		`id="library-hygiene-badge"`,
		`id="hygiene-tab-badge"`,
		`id="library-hygiene-hint"`,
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
		`id="toc-hygiene"`,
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

// TestAdminHTML_SyncActivityPanel pins the Sync activity admin surface: durable
// /sync SPA route, summary strip & breakdowns, multi-axis filters, Home strip,
// Hygiene cross-link, and admin-only API paths.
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
		`id="tab-sync"`,
		`id="sync-tab-badge"`,
		`id="panel-sync"`,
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
		`id="advanced-open-sync"`,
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
// recovery, and delete-conflict UI markers (issue #369).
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
		`delete: "Deleted on canonical home"`,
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
