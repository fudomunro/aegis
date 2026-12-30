package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/tokens"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

type e2ePhotoConn struct {
	svcID   string
	photos  []kinds.Photo
	placed  []kinds.PhotoWriteRequest
	deleted []kinds.DeleteEntityRef
	trash   map[string]kinds.Photo
}

func (c *e2ePhotoConn) Capabilities() shared.ServiceCapabilities { return shared.ServiceCapabilities{} }
func (c *e2ePhotoConn) SystemInstructions(string) string         { return "photo" }
func (c *e2ePhotoConn) HandleProxy(http.ResponseWriter, *http.Request, string) {
}
func (c *e2ePhotoConn) ListUserPhotos(context.Context) ([]kinds.Photo, bool, error) {
	return append([]kinds.Photo(nil), c.photos...), false, nil
}
func (c *e2ePhotoConn) FetchPhotoBytes(_ context.Context, id string) ([]byte, string, error) {
	return []byte("RAW-" + id), "image/jpeg", nil
}
func (c *e2ePhotoConn) PlacePhotos(_ context.Context, reqs []kinds.PhotoWriteRequest) (kinds.PlacePhotosResult, error) {
	var res kinds.PlacePhotosResult
	for _, req := range reqs {
		c.placed = append(c.placed, req)
		id := c.svcID + "-" + req.SourceID
		p := req.Photo
		p.Sources = []kinds.PhotoSource{{Service: c.svcID, ID: id, Extra: map[string]any{"etag": "e-" + id}}}
		c.photos = append(c.photos, p)
		res.Copied++
		res.Placed = append(res.Placed, kinds.PlaceRecord{
			Name: p.Filename, ExternalID: id, ETag: "e-" + id, EntityName: kinds.PhotoItemKey(p),
		})
	}
	return res, nil
}
func (c *e2ePhotoConn) DeletePhotos(_ context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	if c.trash == nil {
		c.trash = map[string]kinds.Photo{}
	}
	var res kinds.DeleteEntitiesResult
	for _, ref := range refs {
		c.deleted = append(c.deleted, ref)
		next := c.photos[:0]
		found := false
		for _, p := range c.photos {
			if kinds.PhotoServiceLocalID(p, c.svcID) == ref.ID {
				found = true
				c.trash[ref.ID] = p
				continue
			}
			next = append(next, p)
		}
		c.photos = next
		if found {
			res.Deleted++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}
func (c *e2ePhotoConn) RestoreDeletedPhotos(_ context.Context, ids []string) (int, error) {
	n := 0
	for _, id := range ids {
		if p, ok := c.trash[id]; ok {
			c.photos = append(c.photos, p)
			delete(c.trash, id)
			n++
		}
	}
	return n, nil
}

type readOnlyPhotoConn struct {
	photos []kinds.Photo
}

func (c *readOnlyPhotoConn) Capabilities() shared.ServiceCapabilities { return shared.ServiceCapabilities{} }
func (c *readOnlyPhotoConn) SystemInstructions(string) string         { return "ro-photo" }
func (c *readOnlyPhotoConn) HandleProxy(http.ResponseWriter, *http.Request, string) {
}
func (c *readOnlyPhotoConn) ListUserPhotos(context.Context) ([]kinds.Photo, bool, error) {
	return c.photos, false, nil
}

type e2eShareOnlyBluesky struct {
	*connectors.BlueskyConnector
	shareCalls int
}

func (b *e2eShareOnlyBluesky) SharePhoto(ctx context.Context, req kinds.PhotoShareRequest) (kinds.PhotoShareResult, error) {
	b.shareCalls++
	return b.BlueskyConnector.SharePhoto(ctx, req)
}

func TestPhotosSyncE2E_RelationshipsAsymmetricMergeAndTombstoneAPI(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")
	ledger, err := copies.Open(dbPath)
	if err != nil {
		t.Fatalf("open copies: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })
	jobs, err := syncjobs.OpenJobStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatalf("open jobs: %v", err)
	}
	conflicts, err := syncjobs.OpenConflictStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatalf("open conflicts: %v", err)
	}
	tombstones, err := syncjobs.OpenTombstoneStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatalf("open tombstones: %v", err)
	}

	cfg := &Config{
		Services: []Service{
			{ID: "immich-a", Name: "Immich A", Action: "inject", Endpoint: "https://immich-a.example.com", CanonicalFor: []string{"photos"}},
			{ID: "immich-b", Name: "Immich B", Action: "inject", Endpoint: "https://immich-b.example.com"},
			{ID: "google-photos", Name: "Google Photos", Action: "inject", Endpoint: "https://photos.example.com", Connection: "google-photos"},
			{ID: "bluesky", Name: "Bluesky", Action: "inject", Endpoint: "https://bsky.social"},
		},
		Connections: map[string]Connection{
			"google-photos": {ClientID: "test-client", Scopes: []string{"photos"}},
		},
		svcConnPath: filepath.Join(dir, "service_connections.json"),
	}
	srv := testServerWithBase(cfg, "https://aegis.example.com")
	srv.apiKey = "owner-key"
	srv.adminAPIKey = "admin-key"
	srv.copyLedger = ledger
	srv.syncJobs = jobs
	srv.syncConflicts = conflicts
	srv.syncTombstones = tombstones
	srv.tokens = mustSecretStore(t, filepath.Join(dir, "tokens.json"))
	srv.tokens.Save("google-photos", &tokens.OAuthToken{AccessToken: "tok"})

	immA := &e2ePhotoConn{svcID: "immich-a", photos: []kinds.Photo{{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    4032,
		Height:   3024,
		Filename: "beach.jpg",
		EntityID: "sha1:beach123",
		Sources:  []kinds.PhotoSource{{Service: "immich-a", ServiceName: "Immich A", ID: "a1", Canonical: true, Extra: map[string]any{"content_hash": "beach123", "etag": "u1"}}},
	}}}
	immB := &e2ePhotoConn{svcID: "immich-b"}
	gp := &readOnlyPhotoConn{photos: []kinds.Photo{{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    4032,
		Height:   3024,
		Filename: "VACATION.jpg",
		Sources:  []kinds.PhotoSource{{Service: "google-photos", ServiceName: "Google Photos", ID: "gp1", Canonical: false}},
	}}}
	bsky := &e2eShareOnlyBluesky{BlueskyConnector: connectors.NewBlueskyConnector(srv)}
	srv.connectors = map[string]connectors.ServiceConnector{
		"immich-a":      immA,
		"immich-b":      immB,
		"google-photos": gp,
		"bluesky":       bsky,
	}

	// 1. EstablishSyncRelationships registers all 4 photo providers in the photos group:
	// immich-a is hub, immich-b is write-capable member, google-photos and bluesky are read-only members.
	srv.EstablishSyncRelationships()
	hub, members := srv.SyncGroup("photos")
	if hub != "immich-a" || len(members) != 4 {
		t.Fatalf("SyncGroup(photos) = (%q, %v), want immich-a and 4 members", hub, members)
	}
	if !srv.config.SyncRelationshipsFor("immich-a")["photos"] ||
		srv.config.SyncRelationshipsFor("immich-b")["photos"] ||
		srv.config.SyncRelationshipsFor("bluesky")["photos"] {
		t.Fatalf("unexpected photo sync flags: a=%v b=%v bsky=%v",
			srv.config.SyncRelationshipsFor("immich-a"), srv.config.SyncRelationshipsFor("immich-b"), srv.config.SyncRelationshipsFor("bluesky"))
	}

	// 2. GET /me/photos merges asymmetric Immich(content_hash) + Google Photos(taken_at+dims) into 1 photo.
	req := httptest.NewRequest("GET", "/me/photos", nil)
	req.Header.Set("Authorization", "Bearer owner-key")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(srv.library().LibraryHandler("photos"))(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /me/photos = %d %s", w.Code, w.Body.String())
	}
	var list kinds.PhotoList
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal photos: %v", err)
	}
	if list.Total != 1 || len(list.Photos) != 1 || len(list.Photos[0].Sources) != 2 {
		t.Fatalf("asymmetric merged photos = %+v", list.Photos)
	}
	if list.Photos[0].Match != kinds.PhotoMatchCaptureMeta || list.Photos[0].EntityID != "sha1:beach123" {
		t.Fatalf("merged photo identity = %+v", list.Photos[0])
	}

	// 3. Admin tombstone API works for photos, enforces admin perimeter, and never targets Bluesky/Google Photos.
	srv.runners().Mirror.RecordMirrorItemCopy("photos", kinds.PhotoItemKey(immA.photos[0]), "immich-b", "b1", "beach.jpg", "eb1")
	immB.photos = []kinds.Photo{{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    4032,
		Height:   3024,
		Filename: "beach.jpg",
		EntityID: "sha1:beach123",
		Sources:  []kinds.PhotoSource{{Service: "immich-b", ID: "b1", Extra: map[string]any{"etag": "eb1"}}},
	}}

	adminBody := []byte(`{"kind":"photos","source_service":"immich-a","source_id":"a1","entity_key":"photos:immich-a:a1","subject":"beach.jpg","delete_on_hub":true,"propagate":true}`)
	agentReq := httptest.NewRequest("POST", "/v1/admin/sync/tombstones", bytes.NewReader(adminBody))
	agentReq.Header.Set("Authorization", "Bearer owner-key")
	agentW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminSyncTombstones)(agentW, agentReq)
	if agentW.Code != http.StatusForbidden {
		t.Fatalf("agent key on admin tombstones = %d, want 403", agentW.Code)
	}

	adminReq := httptest.NewRequest("POST", "/v1/admin/sync/tombstones", bytes.NewReader(adminBody))
	adminReq.Header.Set("Authorization", "Bearer admin-key")
	adminReq.Header.Set("Content-Type", "application/json")
	adminW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminSyncTombstones)(adminW, adminReq)
	if adminW.Code != http.StatusOK && adminW.Code != http.StatusCreated {
		t.Fatalf("admin create photo tombstone = %d %s", adminW.Code, adminW.Body.String())
	}
	if len(immA.photos) != 0 {
		t.Fatalf("expected photo deleted on immich-a, remaining=%d", len(immA.photos))
	}
	if bsky.shareCalls != 0 {
		t.Fatalf("bluesky must never receive delete propagation or auto-share: shareCalls=%d", bsky.shareCalls)
	}

	// 4. ConvergeKindIDs includes photos and ConvergeDeleteSemantics declares photos.
	foundConverge := false
	for _, id := range kinds.ConvergeKindIDs() {
		if id == "photos" {
			foundConverge = true
			break
		}
	}
	if !foundConverge {
		t.Fatalf("ConvergeKindIDs missing photos: %v", kinds.ConvergeKindIDs())
	}
	if sem, ok := kinds.ConvergeDeleteSemantics()["photos"]; !ok || sem.Mode != shared.TombstoneDeleteModeEntity {
		t.Fatalf("ConvergeDeleteSemantics[photos] = (%+v, %v)", sem, ok)
	}

	// 5. Reassigning photos hub via SetSyncRelationship updates canonical_for in step.
	if err := cfg.SetSyncRelationship("immich-b", shared.SyncRelationship{Kind: "photos", Canonical: true}); err != nil {
		t.Fatalf("SetSyncRelationship: %v", err)
	}
	if cfg.GetService("immich-a").IsCanonicalFor("photos") || !cfg.GetService("immich-b").IsCanonicalFor("photos") {
		t.Fatalf("hub reassignment did not update canonical_for: a=%+v b=%+v",
			cfg.GetService("immich-a"), cfg.GetService("immich-b"))
	}
	if !strings.Contains(adminW.Body.String(), `"photos"`) {
		t.Fatalf("expected tombstone response to mention photos: %s", adminW.Body.String())
	}
}
