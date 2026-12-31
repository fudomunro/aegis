package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/coverage"
	"github.com/fudomunro/aegis/internal/core/mail"
	"github.com/fudomunro/aegis/internal/core/ownership"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

type stubActivityKind struct {
	def kinds.LibraryKind
	res kinds.ActivityFetchResult
}

func (s stubActivityKind) Def() kinds.LibraryKind                     { return s.def }
func (s stubActivityKind) Routes() []kinds.Route                     { return nil }
func (s stubActivityKind) Provides(any) bool                         { return false }
func (s stubActivityKind) WriteCapable(any) bool                     { return false }
func (s stubActivityKind) Converge() *kinds.ConvergePlan             { return nil }
func (s stubActivityKind) HasProviders(kinds.Host) bool              { return true }
func (s stubActivityKind) Readable(kinds.Host) bool                  { return true }
func (s stubActivityKind) RecentActivity(context.Context, time.Time, time.Time, kinds.ActivityFetchOptions) kinds.ActivityFetchResult {
	return s.res
}

func TestDailyActivity_PrioritizesActiveCreationAndSurfacesKnownGaps(t *testing.T) {
	h, host := newCoverageHandlers(t)
	dir := t.TempDir()
	h.DataDir = dir

	// Build custom kind catalog with active creation (photos, documents, authored messages)
	// AND passive (places, tracks) plus received-only correspondence.
	cat := newCoverageTestCatalog(host.grants)
	recent := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)

	// Replace catalog with kinds that return realistic mixed active + passive activity,
	// including private item titles that must never leak into maintenance bundles.
	photosDef := *kinds.BuiltinKindByID("photos")
	docsDef := *kinds.BuiltinKindByID("documents")
	msgsDef := *kinds.BuiltinKindByID("messages")
	placesDef := *kinds.BuiltinKindByID("places")
	tracksDef := *kinds.BuiltinKindByID("tracks")

	cat.reg["photos"] = stubActivityKind{
		def: photosDef,
		res: kinds.ActivityFetchResult{
			SourcesOK: 1,
			Group: shared.DailyActivityGroup{
				Kind:          "photos",
				KindLabel:     "photos added",
				ActivityClass: shared.ActivityClassCreation,
				AuthoredCount: 2,
				TotalCount:    2,
				Summary:       "2 photos added",
				Sources:       []string{"Photo Vault"},
				Items: []shared.DailyActivityItem{
					{Label: "Birthday Cake Private Caption", Source: "Photo Vault", At: recent, Authored: true, Action: shared.ActivityActionCreated},
				},
			},
		},
	}
	cat.reg["documents"] = stubActivityKind{
		def: docsDef,
		res: kinds.ActivityFetchResult{
			SourcesOK: 1,
			Group: shared.DailyActivityGroup{
				Kind:          "documents",
				KindLabel:     "documents added",
				ActivityClass: shared.ActivityClassCreation,
				AuthoredCount: 1,
				TotalCount:    1,
				Summary:       "1 document added",
				Sources:       []string{"Drive"},
				Items: []shared.DailyActivityItem{
					{Label: "Tax Return 2026 Private.pdf", Source: "Drive", At: recent, Authored: true, Action: shared.ActivityActionCreated},
				},
			},
		},
	}
	cat.reg["messages"] = stubActivityKind{
		def: msgsDef,
		res: kinds.ActivityFetchResult{
			SourcesOK: 2,
			SourcesFailed: []kinds.ActivitySourceFailure{
				{ServiceID: "google-contacts", ServiceName: "Google Contacts", Status: "timeout"},
			},
			Group: shared.DailyActivityGroup{
				Kind:          "messages",
				KindLabel:     "messages",
				ActivityClass: shared.ActivityClassCorrespondence,
				AuthoredCount: 1,
				ReceivedCount: 3,
				TotalCount:    4,
				Summary:       "1 sent, 3 received",
				Sources:       []string{"Mail archive", "Social"},
				Items: []shared.DailyActivityItem{
					{Label: "Sent: Project Launch Note", Source: "Social", At: recent, Authored: true, Action: shared.ActivityActionSent},
				},
			},
		},
	}
	// Large passive activity stream (50 locations visited) must STILL rank behind active creation!
	cat.reg["places"] = stubActivityKind{
		def: placesDef,
		res: kinds.ActivityFetchResult{
			SourcesOK: 1,
			Group: shared.DailyActivityGroup{
				Kind:          "places",
				KindLabel:     "locations visited",
				ActivityClass: shared.ActivityClassPassive,
				ReceivedCount: 50,
				TotalCount:    50,
				Summary:       "50 locations visited",
				Sources:       []string{"Timeline"},
				Items: []shared.DailyActivityItem{
					{Label: "Private Cafe Visit", Source: "Timeline", At: recent, Action: shared.ActivityActionVisited},
				},
			},
		},
	}
	cat.reg["tracks"] = stubActivityKind{
		def: tracksDef,
		res: kinds.ActivityFetchResult{
			SourcesOK: 1,
			Group: shared.DailyActivityGroup{
				Kind:          "tracks",
				KindLabel:     "tracks played or saved",
				ActivityClass: shared.ActivityClassPassive,
				ReceivedCount: 30,
				TotalCount:    30,
				Summary:       "30 tracks played or saved",
				Sources:       []string{"Streamer"},
			},
		},
	}
	h.KindCatalog = cat

	// Add a recent sync operation mutation and a copy ledger record too.
	opStore, err := syncjobs.OpenJobStore(nil, filepath.Join(dir, "sync_jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opStore.Close() })
	h.SyncJobs = opStore
	tombStore, err := syncjobs.OpenTombstoneStore(nil, filepath.Join(dir, "tombstones.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tombStore.Close() })
	h.SyncTombstones = tombStore
	copyLedger, err := copies.Open(filepath.Join(dir, "copies.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = copyLedger.Close() })
	h.Copies = copyLedger

	// Call GET /v1/admin/coverage/activity?window=24h&live=0
	w := httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodGet, "/v1/admin/coverage/activity?window=24h&live=0", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET activity = %d body=%s", w.Code, w.Body.String())
	}
	var sum shared.DailyActivitySummary
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}

	if sum.Window != "24h" {
		t.Fatalf("window = %q", sum.Window)
	}
	if len(sum.ActiveCreation) != 3 {
		t.Fatalf("expected 3 active creation groups (photos, documents, authored messages), got %+v", sum.ActiveCreation)
	}
	// Active creation MUST be prioritized ahead of passive streams:
	// photos & documents (active_creation) first, then authored messages (correspondence),
	// while high-volume passive (50 locations, 30 tracks) sit in Passive.
	if sum.ActiveCreation[0].Kind != "photos" && sum.ActiveCreation[1].Kind != "photos" {
		t.Fatalf("expected photos in top active creation: %+v", sum.ActiveCreation)
	}
	for _, g := range sum.ActiveCreation {
		if g.ActivityClass == shared.ActivityClassPassive {
			t.Fatalf("passive kind %q leaked into ActiveCreation: %+v", g.Kind, sum.ActiveCreation)
		}
	}
	if len(sum.Passive) != 2 {
		t.Fatalf("expected 2 passive groups (places, tracks), got %+v", sum.Passive)
	}
	// Headline must mention active creation first, and concisely summarize passive streams.
	if !strings.Contains(sum.Headline, "photos added") || !strings.Contains(sum.Headline, "passive activity stream") {
		t.Fatalf("unexpected headline: %q", sum.Headline)
	}
	// Known gaps should flag expired-svc (rank 0), timeout failure on google-contacts, missing scopes, empty signal store, grant-disabled places.
	gapText := ""
	for _, g := range sum.KnownGaps {
		gapText += g.Label + " | " + g.Detail + "\n"
	}
	for _, want := range []string{"Expired Service: sign-in expired", "Google Contacts: timed out", "import"} {
		if !strings.Contains(strings.ToLower(gapText), strings.ToLower(want)) {
			t.Errorf("expected known gap containing %q; got:\n%s", want, gapText)
		}
	}
	// Expired auth gap should be prioritized right near the front.
	if len(sum.KnownGaps) == 0 || !strings.Contains(sum.KnownGaps[0].Label, "Expired Service") {
		t.Fatalf("expected expired auth first in known gaps, got %+v", sum.KnownGaps)
	}
	if sum.TotalModified != 87 {
		t.Fatalf("TotalModified = %d, want 87", sum.TotalModified)
	}

	// GET /v1/admin/coverage embeds Activity immediately from warm cache.
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodGet, "/v1/admin/coverage", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET coverage = %d", w.Code)
	}
	var ass shared.CoverageAssessment
	if err := json.Unmarshal(w.Body.Bytes(), &ass); err != nil {
		t.Fatal(err)
	}
	if ass.Activity == nil || len(ass.Activity.ActiveCreation) != 3 {
		t.Fatalf("expected CoverageAssessment.Activity populated, got %+v", ass.Activity)
	}

	// Exported maintenance bundle MUST NOT leak private daily activity item labels.
	w = httptest.NewRecorder()
	h.HandleAdminMaintenanceCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/maintenance/coverage", strings.NewReader("{}")))
	if w.Code != http.StatusOK {
		t.Fatalf("capture bundle = %d", w.Code)
	}
	var capRes coverage.CoverageCaptureResult
	_ = json.Unmarshal(w.Body.Bytes(), &capRes)
	if strings.Contains(string(mustReadFile(t, capRes.Path)), "Birthday Cake Private Caption") ||
		strings.Contains(string(mustReadFile(t, capRes.Path)), "Tax Return 2026 Private.pdf") {
		t.Fatalf("maintenance coverage bundle leaked private activity labels")
	}
}

func TestDailyActivity_ReceivedOnlyCorrespondenceAndSyncAndTombstones(t *testing.T) {
	h, host := newCoverageHandlers(t)
	dir := t.TempDir()
	h.DataDir = dir
	recent := time.Now().UTC().Add(-time.Hour)

	// Received-only messages (AuthoredCount == 0) should fall into Passive, NOT ActiveCreation.
	cat := newCoverageTestCatalog(host.grants)
	msgsDef := *kinds.BuiltinKindByID("messages")
	cat.reg["messages"] = stubActivityKind{
		def: msgsDef,
		res: kinds.ActivityFetchResult{
			SourcesOK: 1,
			Group: shared.DailyActivityGroup{
				Kind:          "messages",
				KindLabel:     "messages",
				ActivityClass: shared.ActivityClassCorrespondence,
				ReceivedCount: 4,
				TotalCount:    4,
				Summary:       "4 messages received",
				Sources:       []string{"Mail archive"},
			},
		},
	}
	h.KindCatalog = cat

	// Seed a sync operation and a tombstone on playlists.
	opStore, err := syncjobs.OpenJobStore(nil, filepath.Join(dir, "sync_jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opStore.Close() })
	if _, err := opStore.RecordOperation(syncjobs.SyncOperation{
		Trigger:    "manual",
		Service:    "spotify",
		Kind:       "playlists",
		JobType:    "converge",
		Effect:     "write",
		Outcome:    "succeeded",
		Counts:     shared.SyncOperationCounts{Created: 1, Updated: 2},
		StartedAt:  recent,
		FinishedAt: recent,
	}); err != nil {
		t.Fatalf("record op: %v", err)
	}
	h.SyncJobs = opStore

	tombStore, err := syncjobs.OpenTombstoneStore(nil, filepath.Join(dir, "tombstones.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tombStore.Close() })
	if _, err := tombStore.Upsert(shared.SyncTombstone{
		Kind:          "playlists",
		SourceService: "spotify",
		EntityKey:     "playlists:spotify:p1",
		Subject:       "Old Deleted Mix",
		DeleteMode:    shared.TombstoneDeleteModeEntity,
		Source:        shared.TombstoneSourceAdminDelete,
		Status:        shared.TombstoneStatusPropagated,
		DeletedAt:     recent,
		ExpiresAt:     recent.Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("upsert tombstone: %v", err)
	}
	h.SyncTombstones = tombStore

	sum, err := h.DailyActivity(context.Background(), "24h", false, true)
	if err != nil {
		t.Fatal(err)
	}
	// Playlists had 1 created + 2 updated + 1 tombstone -> ActiveCreation with 4 items.
	if len(sum.ActiveCreation) != 1 || sum.ActiveCreation[0].Kind != "playlists" || sum.ActiveCreation[0].TotalCount != 4 || sum.ActiveCreation[0].DeletedCount != 1 {
		t.Fatalf("expected playlists active creation with sync + tombstone, got %+v", sum.ActiveCreation)
	}
	if !strings.Contains(sum.ActiveCreation[0].Summary, "removed") {
		t.Fatalf("expected summary to include removal, got %q", sum.ActiveCreation[0].Summary)
	}
	// Received-only messages sit in Passive.
	if len(sum.Passive) != 1 || sum.Passive[0].Kind != "messages" {
		t.Fatalf("expected received-only messages in Passive, got %+v", sum.Passive)
	}
}

func TestCoverageActivityHTTPValidationAndSummaryAccurateCheckIn(t *testing.T) {
	h, _ := newCoverageHandlers(t)
	h.DataDir = t.TempDir()

	// Invalid window -> 400.
	w := httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodGet, "/v1/admin/coverage/activity?window=99h", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid window = %d, want 400", w.Code)
	}
	// Wrong method -> 405.
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/activity", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST activity = %d, want 405", w.Code)
	}
	// Nil handler safety.
	var nilH *Handlers
	if emptyDaily := nilH.cachedOrLocalDailyActivity(time.Now()); emptyDaily != nil {
		t.Fatalf("nil handlers cachedOrLocalDailyActivity = %+v, want nil", emptyDaily)
	}
	if sum, err := nilH.DailyActivity(context.Background(), "24h", false, false); err != nil || sum.Window != "24h" {
		t.Fatalf("nil handlers DailyActivity = %+v, err=%v", sum, err)
	}

	// summary_accurate check-in records SummaryAccurate=true without falsely confirming empty kinds.
	w = httptest.NewRecorder()
	h.HandleAdminCoverage(w, httptest.NewRequest(http.MethodPost, "/v1/admin/coverage/checkin", strings.NewReader(`{"summary_accurate":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("summary_accurate checkin = %d body=%s", w.Code, w.Body.String())
	}
	var res shared.CoverageCheckInResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.CheckIn.SummaryAccurate || res.CheckIn.Complete {
		t.Fatalf("expected SummaryAccurate=true and Complete=false, got %+v", res.CheckIn)
	}
	if len(res.CheckIn.ConfirmedKinds) != 0 {
		t.Fatalf("summary_accurate must not falsely confirm empty kinds, got %+v", res.CheckIn.ConfirmedKinds)
	}
	if res.Assessment.NeedsCheckIn {
		t.Fatalf("expected NeedsCheckIn=false after summary_accurate check-in, got true")
	}
	// Verify ownership.json still has unconfirmed kinds!
	ownStore, err := ownership.NewStore(filepath.Join(h.DataDir, "ownership.json"))
	if err == nil {
		if ownStore.Get("contacts").Confirmed {
			t.Fatalf("summary_accurate check-in must not confirm contacts in ownership.json")
		}
	}
}

func TestDailyActivity_MailFallbackAndWindowHelpers(t *testing.T) {
	h, _ := newCoverageHandlers(t)
	arch, err := mail.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer arch.Close()
	now := time.Now().UTC()
	_ = arch.Upsert(mail.Record{
		Service:     "mail-archive",
		ServiceName: "Mail archive",
		ID:          "m1",
		Subject:     "Daily Digest",
		SentAt:      now.Add(-time.Hour).Format(time.RFC3339),
		Direction:   "inbound",
	})
	h.Mail = arch
	h.KindCatalog = nil
	h.Copies = nil
	h.SyncJobs = nil
	h.SyncTombstones = nil
	h.LocalStores = nil

	sum, err := h.DailyActivity(context.Background(), "7d", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Window != "7d" || len(sum.Passive) != 1 || sum.Passive[0].TotalCount != 1 {
		t.Fatalf("mail fallback activity = %+v", sum)
	}
	_ = connectors.SignalServiceID
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}
