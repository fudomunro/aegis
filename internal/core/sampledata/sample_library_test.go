package sampledata

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/kinds"
)

func TestSampleLibraryConnector_CapabilitiesProxyAndDocumentText(t *testing.T) {
	if !IsSampleLibraryService("custom", SampleLibraryEndpoint) || !IsSampleLibraryService("sample-library-shire", "https://example.com") || IsSampleLibraryService("spotify", "https://api.spotify.com") {
		t.Fatal("IsSampleLibraryService broken")
	}

	set := GenerateSampleLibraryFor("shire")
	// Add one document with empty excerpt so FetchDocumentText exercises the synthetic fallback.
	set.Documents = append(set.Documents, kinds.Document{
		Title:   "Empty Excerpt Doc",
		Sources: []kinds.DocumentSource{{Service: "sample-library-shire", ID: "doc-no-excerpt"}},
	})

	c := NewSampleLibraryConnector("sample-library-shire", "shire", set)

	// Capabilities declares all 11 library kinds.
	caps := c.Capabilities()
	if len(caps.Kinds) != 11 {
		t.Fatalf("Capabilities len = %d, want 11", len(caps.Kinds))
	}
	if instr := c.SystemInstructions("https://aegis.example.com/"); !strings.Contains(instr, "https://aegis.example.com/me/") {
		t.Fatalf("SystemInstructions = %q", instr)
	}

	// HandleProxy rejects non-GET/HEAD with 405 and GET/HEAD with 404.
	w := httptest.NewRecorder()
	c.HandleProxy(w, httptest.NewRequest(http.MethodPost, "/v1/services/sample-library-shire/x", nil), "/x")
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST proxy = %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	c.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/v1/services/sample-library-shire/x", nil), "/x")
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET proxy = %d, want 404", w.Code)
	}

	// FetchDocumentText handles empty-excerpt fallback and unknown id error.
	ctx := context.Background()
	txt, trunc, err := c.FetchDocumentText(ctx, "doc-no-excerpt")
	if err != nil || trunc || !strings.Contains(txt, "Empty Excerpt Doc") {
		t.Fatalf("FetchDocumentText fallback = (%q, %v, %v)", txt, trunc, err)
	}
	if _, _, err := c.FetchDocumentText(ctx, "missing-doc"); err == nil {
		t.Fatal("expected error for missing document id")
	}

	// Exercise all fixture list getters and empty-dataset name default.
	if pls, _, err := c.ListUserPlaylists(ctx); err != nil || len(pls) == 0 {
		t.Fatalf("ListUserPlaylists = (%d, %v)", len(pls), err)
	}
	if trks, _, err := c.ListUserLikedTracks(ctx); err != nil || len(trks) == 0 {
		t.Fatalf("ListUserLikedTracks = (%d, %v)", len(trks), err)
	}
	if albs, _, err := c.ListUserSavedAlbums(ctx); err != nil || len(albs) == 0 {
		t.Fatalf("ListUserSavedAlbums = (%d, %v)", len(albs), err)
	}
	if arts, _, err := c.ListUserFollowedArtists(ctx); err != nil || len(arts) == 0 {
		t.Fatalf("ListUserFollowedArtists = (%d, %v)", len(arts), err)
	}
	if cList, _, err := c.ListUserContacts(ctx); err != nil || len(cList) == 0 {
		t.Fatalf("ListUserContacts = (%d, %v)", len(cList), err)
	}
	if photos, _, err := c.ListUserPhotos(ctx); err != nil || len(photos) == 0 {
		t.Fatalf("ListUserPhotos = (%d, %v)", len(photos), err)
	}
	if evs, _, err := c.ListCalendarEvents(ctx); err != nil || len(evs) == 0 {
		t.Fatalf("ListCalendarEvents = (%d, %v)", len(evs), err)
	}
	if msgs, _, err := c.ListMessages(ctx); err != nil || len(msgs) == 0 {
		t.Fatalf("ListMessages = (%d, %v)", len(msgs), err)
	}
	if txs, _, err := c.ListUserTransactions(ctx); err != nil || len(txs) == 0 {
		t.Fatalf("ListUserTransactions = (%d, %v)", len(txs), err)
	}
	if vis, _, err := c.ListUserPlaceVisits(ctx); err != nil || len(vis) == 0 {
		t.Fatalf("ListUserPlaceVisits = (%d, %v)", len(vis), err)
	}
	if docs, _, err := c.ListUserDocuments(ctx); err != nil || len(docs) == 0 {
		t.Fatalf("ListUserDocuments = (%d, %v)", len(docs), err)
	}
	if cEmpty := NewSampleLibraryConnector("sample-library-empty", "", SampleLibrarySet{}); cEmpty.serviceName != "Sample Library" {
		t.Fatalf("empty dataset name = %q, want Sample Library", cEmpty.serviceName)
	}
}
