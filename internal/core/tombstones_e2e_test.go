package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

type e2eDeletablePlaylistConn struct {
	id   string
	list []*e2ePlaylistItem
}

type e2ePlaylistItem struct {
	id     string
	name   string
	tracks []kinds.Track
}

func (c *e2eDeletablePlaylistConn) Capabilities() shared.ServiceCapabilities {
	return shared.ServiceCapabilities{}
}
func (c *e2eDeletablePlaylistConn) SystemInstructions(string) string { return "" }
func (c *e2eDeletablePlaylistConn) HandleProxy(http.ResponseWriter, *http.Request, string) {
}
func (c *e2eDeletablePlaylistConn) ListUserPlaylists(_ context.Context) ([]kinds.Playlist, bool, error) {
	out := make([]kinds.Playlist, 0, len(c.list))
	for _, pl := range c.list {
		out = append(out, kinds.Playlist{
			Name:       pl.name,
			TrackCount: len(pl.tracks),
			Sources:    []kinds.PlaylistSource{{Service: c.id, ID: pl.id}},
		})
	}
	return out, false, nil
}
func (c *e2eDeletablePlaylistConn) ListPlaylistItems(_ context.Context, playlistID, _ string, _ int) (kinds.Playlist, kinds.TrackPage, error) {
	for _, pl := range c.list {
		if pl.id == playlistID {
			return kinds.Playlist{Name: pl.name, TrackCount: len(pl.tracks)}, kinds.TrackPage{Tracks: append([]kinds.Track(nil), pl.tracks...), Total: len(pl.tracks)}, nil
		}
	}
	return kinds.Playlist{}, kinds.TrackPage{}, http.ErrHandlerTimeout
}
func (c *e2eDeletablePlaylistConn) PlacePlaylistItems(_ context.Context, playlistID, name string, tracks []kinds.Track) (kinds.PlacePlaylistItemsResult, error) {
	if playlistID == "" {
		id := c.id + "-pl-1"
		c.list = append(c.list, &e2ePlaylistItem{id: id, name: name, tracks: append([]kinds.Track(nil), tracks...)})
		return kinds.PlacePlaylistItemsResult{PlaylistID: id, Copied: len(tracks)}, nil
	}
	for _, pl := range c.list {
		if pl.id == playlistID {
			pl.tracks = append(pl.tracks, tracks...)
			if name != "" {
				pl.name = name
			}
			return kinds.PlacePlaylistItemsResult{PlaylistID: playlistID, Copied: len(tracks)}, nil
		}
	}
	return kinds.PlacePlaylistItemsResult{}, http.ErrHandlerTimeout
}
func (c *e2eDeletablePlaylistConn) SetPlaylistOrder(_ context.Context, _ string, _ []string) error {
	return nil
}
func (c *e2eDeletablePlaylistConn) DeletePlaylist(_ context.Context, playlistID string) (bool, error) {
	for i, pl := range c.list {
		if pl.id == playlistID {
			c.list = append(c.list[:i], c.list[i+1:]...)
			return false, nil
		}
	}
	return true, nil
}
func (c *e2eDeletablePlaylistConn) EmptyPlaylist(_ context.Context, playlistID string) (int, bool, error) {
	for _, pl := range c.list {
		if pl.id == playlistID {
			n := len(pl.tracks)
			pl.tracks = nil
			return n, false, nil
		}
	}
	return 0, true, nil
}

func TestSyncTombstones_AdminPerimeterAndListenerIsolation(t *testing.T) {
	srv := adminSplitServer(t)
	// Agent key must NEVER reach /v1/admin/sync/tombstones* on the admin listener.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/admin/sync/tombstones"},
		{http.MethodPost, "/v1/admin/sync/tombstones"},
		{http.MethodPost, "/v1/admin/sync/tombstones/1/propagate"},
		{http.MethodPost, "/v1/admin/sync/tombstones/1/restore"},
		{http.MethodPost, "/v1/admin/sync/tombstones/1/dismiss"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer agent-key")
		w := httptest.NewRecorder()
		srv.AdminMiddleware(srv.admin().HandleAdminSyncTombstones)(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s %s with agent key = %d, want 403", tc.method, tc.path, w.Code)
		}
		// Published API listener MUST return 404 for all /v1/admin/sync/tombstones* routes.
		if apiRouteAllowed(tc.method, tc.path) {
			t.Fatalf("%s %s leaked onto published API listener allowlist", tc.method, tc.path)
		}
	}
}

func TestSyncTombstones_HubE2E_CreatePropagateRestoreAndConfigDeletePolicy(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "aegis.json")
	overlayPath := filepath.Join(dir, "service_connections.json")
	ledger, err := copies.Open(filepath.Join(dir, "copy_ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	jobs, err := syncjobs.OpenJobStore(ledger.DB(), ledger.Path())
	if err != nil {
		t.Fatal(err)
	}
	schedules, err := syncjobs.OpenScheduleStore(ledger.DB(), ledger.Path())
	if err != nil {
		t.Fatal(err)
	}
	conflicts, err := syncjobs.OpenConflictStore(ledger.DB(), ledger.Path())
	if err != nil {
		t.Fatal(err)
	}
	tombstones, err := syncjobs.OpenTombstoneStore(jobs.DB(), ledger.Path())
	if err != nil {
		t.Fatal(err)
	}

	hubConn := &e2eDeletablePlaylistConn{
		id: "google",
		list: []*e2ePlaylistItem{
			{id: "hub-pl-1", name: "Road trip", tracks: []kinds.Track{{Name: "A"}, {Name: "B"}}},
		},
	}
	memConn := &e2eDeletablePlaylistConn{id: "spotify"}

	cfg := &Config{
		Services: []Service{
			{ID: "google", Name: "Google", Action: "inject", CanonicalFor: []string{"playlists"}, SyncRelationships: map[string]bool{"playlists": true}},
			{ID: "spotify", Name: "Spotify", Action: "inject", SyncRelationships: map[string]bool{"playlists": false}},
		},
		svcConnOverlay: map[string]serviceConnectionEntry{
			"google":  {Sync: map[string]syncRelEntry{"playlists": {Canonical: true}}},
			"spotify": {Sync: map[string]syncRelEntry{"playlists": {Canonical: false}}},
		},
		svcConnPath: overlayPath,
	}
	srv := testServerWithBase(cfg, "https://aegis.example.com")
	srv.adminAPIKey = "admin-secret"
	srv.apiKey = "agent-secret"
	srv.copyLedger = ledger
	srv.syncJobs = jobs
	srv.syncSchedules = schedules
	srv.syncConflicts = conflicts
	srv.syncTombstones = tombstones
	srv.connectors = map[string]connectors.ServiceConnector{
		"google":  hubConn,
		"spotify": memConn,
	}

	// 1. Update sync relationship delete_policy & delete_mode via POST /v1/admin/services/google/sync,
	// then verify omitting them in a subsequent canonical toggle preserves both (MF-6).
	polReq := httptest.NewRequest(http.MethodPost, "/v1/admin/services/google/sync",
		bytes.NewBufferString(`{"kind":"playlists","canonical":true,"delete_policy":"manual","delete_mode":"entity"}`))
	polReq.Header.Set("Authorization", "Bearer admin-secret")
	polReq.Header.Set("Content-Type", "application/json")
	polW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminServiceSync)(polW, polReq)
	if polW.Code != http.StatusOK {
		t.Fatalf("set sync delete policy = %d body=%s", polW.Code, polW.Body.String())
	}
	if pol, mode := srv.SyncDeletePolicy("playlists"); pol != shared.SyncDeletePolicyManual || mode != "entity" {
		t.Fatalf("SyncDeletePolicy = (%q, %q), want (manual, entity)", pol, mode)
	}

	// Enable propagate + empty, then toggle canonical without delete_policy/delete_mode -> must preserve both!
	setPropReq := httptest.NewRequest(http.MethodPost, "/v1/admin/services/google/sync",
		bytes.NewBufferString(`{"kind":"playlists","canonical":true,"delete_policy":"propagate","delete_mode":"empty"}`))
	setPropReq.Header.Set("Authorization", "Bearer admin-secret")
	setPropReq.Header.Set("Content-Type", "application/json")
	setPropW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminServiceSync)(setPropW, setPropReq)
	if setPropW.Code != http.StatusOK {
		t.Fatalf("set propagate = %d", setPropW.Code)
	}
	toggleReq := httptest.NewRequest(http.MethodPost, "/v1/admin/services/google/sync",
		bytes.NewBufferString(`{"kind":"playlists","canonical":true}`))
	toggleReq.Header.Set("Authorization", "Bearer admin-secret")
	toggleReq.Header.Set("Content-Type", "application/json")
	toggleW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminServiceSync)(toggleW, toggleReq)
	if toggleW.Code != http.StatusOK {
		t.Fatalf("toggle sync = %d", toggleW.Code)
	}
	if pol, mode := srv.SyncDeletePolicy("playlists"); pol != shared.SyncDeletePolicyPropagate || mode != "empty" {
		t.Fatalf("omitted delete fields must be preserved, got (%q, %q), want (propagate, empty)", pol, mode)
	}
	// Explicitly resetting delete_policy="manual" resets policy while preserving delete_mode="empty".
	resetPolReq := httptest.NewRequest(http.MethodPost, "/v1/admin/services/google/sync",
		bytes.NewBufferString(`{"kind":"playlists","canonical":true,"delete_policy":"manual"}`))
	resetPolReq.Header.Set("Authorization", "Bearer admin-secret")
	resetPolReq.Header.Set("Content-Type", "application/json")
	resetPolW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminServiceSync)(resetPolW, resetPolReq)
	if pol, mode := srv.SyncDeletePolicy("playlists"); pol != shared.SyncDeletePolicyManual || mode != "empty" {
		t.Fatalf("explicit manual reset = (%q, %q), want (manual, empty)", pol, mode)
	}
	// Explicitly clearing delete_mode="" resets mode back to default.
	clearModeReq := httptest.NewRequest(http.MethodPost, "/v1/admin/services/google/sync",
		bytes.NewBufferString(`{"kind":"playlists","canonical":true,"delete_mode":""}`))
	clearModeReq.Header.Set("Authorization", "Bearer admin-secret")
	clearModeReq.Header.Set("Content-Type", "application/json")
	clearModeW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminServiceSync)(clearModeW, clearModeReq)
	if pol, mode := srv.SyncDeletePolicy("playlists"); pol != shared.SyncDeletePolicyManual || mode != "" {
		t.Fatalf("explicit delete_mode clear = (%q, %q), want (manual, \"\")", pol, mode)
	}

	// 2. Converge initial playlist from google -> spotify.
	_, _ = jobs.Enqueue(syncjobs.NewSyncEnqueue("playlists", syncjobs.SyncJobTypeConverge, "", "init", nil))
	reg := newSyncRunnerRegistry(srv)
	w := syncjobs.NewSyncWorker(jobs, reg, syncjobs.SyncWorkerOptions{Workers: 1})
	for i := 0; i < 10 && w.RunOnce(context.Background(), "e2e"); i++ {
	}
	if len(memConn.list) != 1 {
		t.Fatalf("initial converge failed: spotify=%d", len(memConn.list))
	}

	// 3. Admin creates hub delete + tombstone + propagate via POST /v1/admin/sync/tombstones.
	body, _ := json.Marshal(map[string]any{
		"kind":           "playlists",
		"source_service": "google",
		"source_id":      "hub-pl-1",
		"subject":        "Road trip",
		"delete_on_hub":  true,
		"propagate":      true,
	})
	cReq := httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones", bytes.NewReader(body))
	cReq.Header.Set("Authorization", "Bearer admin-secret")
	cReq.Header.Set("Content-Type", "application/json")
	cW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminSyncTombstones)(cW, cReq)
	if cW.Code != http.StatusCreated {
		t.Fatalf("create tombstone = %d body=%s", cW.Code, cW.Body.String())
	}
	var created syncjobs.SyncTombstoneCreateResult
	if err := json.Unmarshal(cW.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !created.HubDeleted || len(hubConn.list) != 0 {
		t.Fatalf("expected hub deleted, res=%+v", created)
	}
	// Drain delete_propagate job.
	for i := 0; i < 10 && w.RunOnce(context.Background(), "e2e"); i++ {
	}
	if len(memConn.list) != 0 {
		t.Fatalf("spotify copy must be deleted, remaining=%d", len(memConn.list))
	}

	// 4. GET /v1/admin/sync/tombstones returns the propagated tombstone and declared delete_semantics.
	gReq := httptest.NewRequest(http.MethodGet, "/v1/admin/sync/tombstones?kind=playlists", nil)
	gReq.Header.Set("Authorization", "Bearer admin-secret")
	gW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminSyncTombstones)(gW, gReq)
	if gW.Code != http.StatusOK {
		t.Fatalf("GET tombstones = %d body=%s", gW.Code, gW.Body.String())
	}
	var listResp struct {
		Tombstones      []json.RawMessage `json:"tombstones"`
		DeleteSemantics map[string]struct {
			Supported bool   `json:"supported"`
			Mode      string `json:"mode"`
		} `json:"delete_semantics"`
	}
	if err := json.Unmarshal(gW.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Tombstones) != 1 || !listResp.DeleteSemantics["playlists"].Supported {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// 5. POST /v1/admin/sync/tombstones/{id}/restore undoes the delete within the retention window.
	rReq := httptest.NewRequest(http.MethodPost, "/v1/admin/sync/tombstones/"+created.Tombstone.ID+"/restore", bytes.NewBufferString(`{}`))
	rReq.Header.Set("Authorization", "Bearer admin-secret")
	rReq.Header.Set("Content-Type", "application/json")
	rW := httptest.NewRecorder()
	srv.AdminMiddleware(srv.admin().HandleAdminSyncTombstones)(rW, rReq)
	if rW.Code != http.StatusOK {
		t.Fatalf("restore = %d body=%s", rW.Code, rW.Body.String())
	}
	for i := 0; i < 10 && w.RunOnce(context.Background(), "e2e"); i++ {
	}
	if len(hubConn.list) != 1 || len(memConn.list) != 1 {
		t.Fatalf("after restore converge: hub=%d spotify=%d, want 1 each", len(hubConn.list), len(memConn.list))
	}
	_ = cfgPath
}
