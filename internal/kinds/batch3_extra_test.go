package kinds

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDocumentFilters_CacheKeySuffixAndPlaylistOrderOpsEdges(t *testing.T) {
	// 1. documentFilters.cacheKeySuffix empty vs populated.
	if s := (documentFilters{}).cacheKeySuffix(); s != "" {
		t.Fatalf("empty cacheKeySuffix = %q, want \"\"", s)
	}
	f := documentFilters{Q: "Lease", Tag: "Home", After: "2026-01-01", Before: "2026-12-31"}
	got := f.cacheKeySuffix()
	for _, part := range []string{"|q=lease", "|tag=home", "|after=2026-01-01", "|before=2026-12-31"} {
		if !strings.Contains(got, part) {
			t.Fatalf("cacheKeySuffix = %q, missing %q", got, part)
		}
	}

	// 2. playlistOrderOps.Propagate detects member reorder, propagates canonical order when unmoved,
	// and skips cleanly when member lacks PlaylistOrderProvider.
	hub := newDeleteStubConn()
	hub.playlists["h1"] = &stubDeletePlaylist{id: "h1", name: "Mix", tracks: []Track{
		{Name: "A", Sources: []TrackSource{{Service: "hub", ID: "tA"}}},
		{Name: "B", Sources: []TrackSource{{Service: "hub", ID: "tB"}}},
	}}
	hub.playlistOrder = []string{"h1"}

	mem := &orderCapableDeleteStub{deleteStubConn: newDeleteStubConn()}
	mem.playlists["m1"] = &stubDeletePlaylist{id: "m1", name: "Mix", tracks: []Track{
		{Name: "B", Sources: []TrackSource{{Service: "mem", ID: "tB"}}},
		{Name: "A", Sources: []TrackSource{{Service: "mem", ID: "tA"}}},
	}}
	mem.playlistOrder = []string{"m1"}

	roMem := newDeleteStubConn()
	roMem.playlists["r1"] = &stubDeletePlaylist{id: "r1", name: "Mix", tracks: []Track{
		{Name: "A", Sources: []TrackSource{{Service: "ro", ID: "tA"}}},
		{Name: "B", Sources: []TrackSource{{Service: "ro", ID: "tB"}}},
	}}
	roMem.playlistOrder = []string{"r1"}

	h := newConvergeStubHost(map[string]any{"hub": hub, "mem": mem, "ro": roMem})
	oops := playlistsConvergePlan(h).OrderOps
	if oops == nil {
		t.Fatal("playlist OrderOps nil")
	}
	ctx := context.Background()

	// Member reordered vs recorded watermark -> probe.Moved=true, no upstream write!
	markAB := OrderWatermark([]string{"tA", "tB"})
	probe, err := oops.Propagate(ctx, "hub", "mem", "h1", "m1", markAB)
	if err != nil || !probe.Moved || mem.setOrderCalls != 0 {
		t.Fatalf("reordered Propagate = (%+v, %v, calls=%d), want Moved=true calls=0", probe, err, mem.setOrderCalls)
	}
	// Matching watermark -> writes canonical order to member!
	markBA := OrderWatermark([]string{"tB", "tA"})
	probe2, err := oops.Propagate(ctx, "hub", "mem", "h1", "m1", markBA)
	if err != nil || probe2.Moved || mem.setOrderCalls != 1 {
		t.Fatalf("unmoved Propagate = (%+v, %v, calls=%d), want Moved=false calls=1", probe2, err, mem.setOrderCalls)
	}
	// Member without PlaylistOrderProvider -> no-op, preserves recorded watermark.
	probe3, err := oops.Propagate(ctx, "hub", "ro", "h1", "r1", markAB)
	if err != nil || probe3.Watermark != markAB {
		t.Fatalf("readonly Propagate = (%+v, %v)", probe3, err)
	}
	// Resolve with empty ids -> no-op.
	if resMark, acted, err := oops.Resolve(ctx, "hub", "mem", "", "", true); err != nil || acted || resMark != "" {
		t.Fatalf("Resolve empty ids = (%q, %v, %v)", resMark, acted, err)
	}
}

type orderCapableDeleteStub struct {
	*deleteStubConn
	setOrderCalls int
}

func (s *orderCapableDeleteStub) SetPlaylistOrder(_ context.Context, playlistID string, orderedIDs []string) error {
	s.setOrderCalls++
	pl := s.playlists[playlistID]
	if pl == nil {
		return nil
	}
	byName := map[string]Track{}
	for _, tr := range pl.tracks {
		byName[tr.Name] = tr
	}
	next := make([]Track, 0, len(orderedIDs))
	for _, id := range orderedIDs {
		for _, tr := range pl.tracks {
			if len(tr.Sources) > 0 && tr.Sources[0].ID == id {
				next = append(next, tr)
			}
		}
	}
	if len(next) > 0 {
		pl.tracks = next
	}
	return nil
}

func TestFetchUserDefinedSource_FileAndHTTPErrors(t *testing.T) {
	ctx := context.Background()
	schema := UserDefinedKindSchema{
		ID:     "notes",
		Fields: map[string]UserDefinedField{"title": {Type: "string"}},
	}

	// Unsupported kind -> error.
	if _, _, err := fetchUserDefinedSource(ctx, schema, UserDefinedSourceSpec{ID: "s1", Kind: "ftp"}, ""); err == nil {
		t.Fatal("expected unsupported source kind error")
	}
	// Missing file_json -> error.
	if _, _, err := fetchUserDefinedSource(ctx, schema, UserDefinedSourceSpec{ID: "s1", Kind: "file_json", Path: "missing.json"}, t.TempDir()); err == nil {
		t.Fatal("expected missing file_json error")
	}
	// Valid relative file_json -> succeeds.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.json"), []byte(`[{"title":"Hello"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	items, _, err := fetchUserDefinedSource(ctx, schema, UserDefinedSourceSpec{ID: "s1", Kind: "file_json", Path: "notes.json", FieldMap: map[string]string{"title": "title"}}, dir)
	if err != nil || len(items) != 1 || items[0].Name != "Hello" {
		t.Fatalf("file_json = (%+v, %v)", items, err)
	}
	// http_json non-2xx -> error; valid 200 -> succeeds.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/err" {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{{"title": "From HTTP"}})
	}))
	defer ts.Close()
	if _, _, err := fetchUserDefinedSource(ctx, schema, UserDefinedSourceSpec{ID: "h1", Kind: "http_json", Endpoint: ts.URL + "/err"}, ""); err == nil {
		t.Fatal("expected http_json 502 error")
	}
	items2, _, err := fetchUserDefinedSource(ctx, schema, UserDefinedSourceSpec{ID: "h1", Kind: "http_json", Endpoint: ts.URL + "/ok", Headers: map[string]string{"X-Test": "1"}, FieldMap: map[string]string{"title": "title"}}, "")
	if err != nil || len(items2) != 1 || items2[0].Name != "From HTTP" {
		t.Fatalf("http_json = (%+v, %v)", items2, err)
	}
}
