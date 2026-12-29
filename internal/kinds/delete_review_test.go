package kinds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/fudomunro/aegis/internal/shared"
)

// --- Review regression tests (PR #448 Must-Fix & Should-Fix items) ---

type truncStubConn struct {
	*deleteStubConn
	contactsTrunc bool
	eventsTrunc   bool
	albumsTrunc   bool
	artistsTrunc  bool
}

func (s *truncStubConn) ListUserContacts(ctx context.Context) ([]Contact, bool, error) {
	list, _, err := s.deleteStubConn.ListUserContacts(ctx)
	return list, s.contactsTrunc, err
}
func (s *truncStubConn) ListCalendarEvents(ctx context.Context) ([]CalendarEvent, bool, error) {
	list, _, err := s.deleteStubConn.ListCalendarEvents(ctx)
	return list, s.eventsTrunc, err
}
func (s *truncStubConn) ListUserSavedAlbums(ctx context.Context) ([]Album, bool, error) {
	list, _, err := s.deleteStubConn.ListUserSavedAlbums(ctx)
	return list, s.albumsTrunc, err
}
func (s *truncStubConn) ListUserFollowedArtists(ctx context.Context) ([]Artist, bool, error) {
	list, _, err := s.deleteStubConn.ListUserFollowedArtists(ctx)
	return list, s.artistsTrunc, err
}

// MF-1: ListHubKeys propagates truncated=true for all 6 convergent kinds.
func TestListHubKeys_PropagatesTruncatedForAllKinds(t *testing.T) {
	ctx := context.Background()
	stub := &truncStubConn{
		deleteStubConn: newDeleteStubConn(),
		contactsTrunc:  true,
		eventsTrunc:    true,
		albumsTrunc:    true,
		artistsTrunc:   true,
	}
	h := newConvergeStubHost(map[string]any{"hub": stub})

	// Contacts
	if _, trunc, err := contactsConvergePlan(h, "contacts").DeleteOps.ListHubKeys(ctx, "hub"); err != nil || !trunc {
		t.Fatalf("contacts ListHubKeys truncated = (%v, %v), want true", trunc, err)
	}
	// Events
	evPlan := eventsConvergePlan(h, "events")
	if _, trunc, err := evPlan.DeleteOps.ListHubKeys(ctx, "hub"); err != nil || !trunc {
		t.Fatalf("events ListHubKeys truncated = (%v, %v), want true", trunc, err)
	}
	// Albums
	if _, trunc, err := albumsConvergePlan(h).DeleteOps.ListHubKeys(ctx, "hub"); err != nil || !trunc {
		t.Fatalf("albums ListHubKeys truncated = (%v, %v), want true", trunc, err)
	}
	// Artists
	if _, trunc, err := artistsConvergePlan(h).DeleteOps.ListHubKeys(ctx, "hub"); err != nil || !trunc {
		t.Fatalf("artists ListHubKeys truncated = (%v, %v), want true", trunc, err)
	}
	// Tracks exceeding LibraryPageCap (forces page-cap truncation)
	endlessTracks := &endlessTrackStub{}
	tPlan := tracksConvergePlan(newConvergeStubHost(map[string]any{"hub": endlessTracks}))
	keys, trunc, err := tPlan.DeleteOps.ListHubKeys(ctx, "hub")
	if err != nil || !trunc || keys["tracks:isrc:"] {
		t.Fatalf("tracks ListHubKeys = (len=%d, trunc=%v, err=%v, hasEmptyIsrc=%v), want trunc=true and no empty isrc key", len(keys), trunc, err, keys["tracks:isrc:"])
	}
}

type endlessTrackStub struct{}

func (e *endlessTrackStub) ListUserLikedTracks(context.Context) ([]Track, bool, error) {
	return nil, true, nil
}
func (e *endlessTrackStub) ListUserLikedTracksPage(_ context.Context, cursor string, _ int) (TrackPage, error) {
	if cursor == "" {
		cursor = "0"
	}
	var page int
	_, _ = fmt.Sscanf(cursor, "%d", &page)
	return TrackPage{
		Tracks: []Track{{Name: fmt.Sprintf("Track %d", page)}},
		Next:   fmt.Sprintf("%d", page+1),
	}, nil
}

// SF-11: Contact/Event DeleteOnMember returns list error when !Force and clears ETag up front when Force.
type failingListEntityStub struct {
	*deleteStubConn
	listErr error
}

func (s *failingListEntityStub) ListUserContacts(context.Context) ([]Contact, bool, error) {
	return nil, false, s.listErr
}
func (s *failingListEntityStub) ListCalendarEvents(context.Context) ([]CalendarEvent, bool, error) {
	return nil, false, s.listErr
}
func (s *failingListEntityStub) DeleteContacts(_ context.Context, refs []DeleteEntityRef) (DeleteEntitiesResult, error) {
	for _, r := range refs {
		if r.ETag != "" {
			return DeleteEntitiesResult{}, fmt.Errorf("expected empty etag under Force, got %q", r.ETag)
		}
	}
	return DeleteEntitiesResult{Deleted: len(refs)}, nil
}
func (s *failingListEntityStub) DeleteEvents(_ context.Context, refs []DeleteEntityRef) (DeleteEntitiesResult, error) {
	for _, r := range refs {
		if r.ETag != "" {
			return DeleteEntitiesResult{}, fmt.Errorf("expected empty etag under Force, got %q", r.ETag)
		}
	}
	return DeleteEntitiesResult{Deleted: len(refs)}, nil
}

func TestContactsAndEventsDeleteOnMember_ListErrorAndForceClearsETag(t *testing.T) {
	ctx := context.Background()
	failing := &failingListEntityStub{deleteStubConn: newDeleteStubConn(), listErr: errors.New("list unavailable")}
	h := newConvergeStubHost(map[string]any{"hub": newDeleteStubConn(), "stub": failing})

	// Contacts: !Force returns list error; Force clears ETag before calling DeleteContacts.
	cOps := contactsConvergePlan(h, "contacts").DeleteOps
	if _, err := cOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", ExternalID: "c1", ETag: "stale-etag", Force: false,
	}); err == nil {
		t.Fatal("expected list error when Force=false")
	}
	res, err := cOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", ExternalID: "c1", ETag: "stale-etag", Force: true,
	})
	if err != nil || res.Status != shared.TombstoneMemberDeleted {
		t.Fatalf("Force contact delete = (%+v, %v), want deleted with cleared etag", res, err)
	}

	// Events: !Force returns list error; Force clears ETag before calling DeleteEvents.
	eOps := eventsConvergePlan(h, "events").DeleteOps
	if _, err := eOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", ExternalID: "e1", ETag: "stale-etag", Force: false,
	}); err == nil {
		t.Fatal("expected list error when Force=false")
	}
	res, err = eOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", ExternalID: "e1", ETag: "stale-etag", Force: true,
	})
	if err != nil || res.Status != shared.TombstoneMemberDeleted {
		t.Fatalf("Force event delete = (%+v, %v), want deleted with cleared etag", res, err)
	}
}

// MF-4: UnsaveResult.Skipped returns TombstoneMemberSkipped, NOT TombstoneMemberUnsaved.
type skippingUnsaveStub struct {
	*deleteStubConn
}

func (s *skippingUnsaveStub) UnlikeTracks(_ context.Context, tracks []Track) (UnsaveResult, error) {
	return UnsaveResult{Skipped: []PlaceSkip{{Name: tracks[0].Name, Reason: "no local track id"}}}, nil
}
func (s *skippingUnsaveStub) UnsaveAlbums(_ context.Context, albums []Album) (UnsaveResult, error) {
	return UnsaveResult{Skipped: []PlaceSkip{{Name: albums[0].Name, Reason: "no local album id"}}}, nil
}
func (s *skippingUnsaveStub) UnfollowArtists(_ context.Context, artists []Artist) (UnsaveResult, error) {
	return UnsaveResult{Skipped: []PlaceSkip{{Name: artists[0].Name, Reason: "no local artist id"}}}, nil
}

func TestUnsaveKindsDeleteOnMember_ReturnsSkippedWhenUnsaveSkipped(t *testing.T) {
	ctx := context.Background()
	mem := &skippingUnsaveStub{deleteStubConn: newDeleteStubConn()}
	mem.liked = []Track{{Name: "T1"}}
	mem.albums = []Album{{Name: "A1"}}
	mem.artists = []Artist{{Name: "R1"}}
	h := newConvergeStubHost(map[string]any{"hub": newDeleteStubConn(), "stub": mem})

	res, err := tracksConvergePlan(h).DeleteOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", EntityKey: "tracks:T1", ItemKey: "T1", Subject: "T1",
	})
	if err != nil || res.Status != shared.TombstoneMemberSkipped || res.SkippedReason != "no local track id" {
		t.Fatalf("tracks skipped unsave = (%+v, %v), want skipped", res, err)
	}
	res, err = albumsConvergePlan(h).DeleteOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", EntityKey: "albums:A1", ItemKey: "A1", Subject: "A1",
	})
	if err != nil || res.Status != shared.TombstoneMemberSkipped || res.SkippedReason != "no local album id" {
		t.Fatalf("albums skipped unsave = (%+v, %v), want skipped", res, err)
	}
	res, err = artistsConvergePlan(h).DeleteOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", EntityKey: "artists:R1", ItemKey: "R1", Subject: "R1",
	})
	if err != nil || res.Status != shared.TombstoneMemberSkipped || res.SkippedReason != "no local artist id" {
		t.Fatalf("artists skipped unsave = (%+v, %v), want skipped", res, err)
	}
}

// SF-12: RestoreOnHub does NOT duplicate when the item is already back on hub and a snapshot exists.
func TestRestoreOnHub_DoesNotDuplicateWhenAlreadyPresentWithSnapshot(t *testing.T) {
	ctx := context.Background()
	hub := newDeleteStubConn()
	hub.contacts = []Contact{{Name: "Ada", Emails: []string{"ada@example.com"}, Extra: map[string]any{"uid": "u1"}}}
	hub.events = []CalendarEvent{{Title: "Standup", StartAt: "2026-06-01T10:00:00Z", EntityID: "ical-1"}}
	hub.playlists["p1"] = &stubDeletePlaylist{id: "p1", name: "Road trip", tracks: []Track{{Name: "A"}}}
	hub.playlistOrder = []string{"p1"}
	hub.liked = []Track{{Name: "Song A", EntityID: "ISRC1"}}
	hub.albums = []Album{{Name: "Blue", EntityID: "UPC1"}}
	hub.artists = []Artist{{Name: "Miles", EntityID: "MBID1"}}

	h := newConvergeStubHost(map[string]any{"hub": hub})

	// Contact
	ctSnap, _ := json.Marshal(contactDeleteSnapshot{Contact: hub.contacts[0]})
	if _, err := contactsConvergePlan(h, "contacts").DeleteOps.RestoreOnHub(ctx, "hub", "c1", "contacts:uid:u1", "", "Ada", "", ctSnap); err != nil {
		t.Fatalf("contact restore: %v", err)
	}
	if len(hub.contacts) != 1 {
		t.Fatalf("contact duplicated: %d", len(hub.contacts))
	}
	// Event
	evSnap, _ := json.Marshal(eventDeleteSnapshot{Event: hub.events[0]})
	if _, err := eventsConvergePlan(h, "events").DeleteOps.RestoreOnHub(ctx, "hub", "e1", "events:ical:ical-1", "", "Standup", "", evSnap); err != nil {
		t.Fatalf("event restore: %v", err)
	}
	if len(hub.events) != 1 {
		t.Fatalf("event duplicated: %d", len(hub.events))
	}
	// Playlist
	plSnap, _ := json.Marshal(playlistDeleteSnapshot{ID: "p1", Name: "Road trip", Tracks: []Track{{Name: "A"}}})
	if _, err := playlistsConvergePlan(h).DeleteOps.RestoreOnHub(ctx, "hub", "p1", "playlists:hub:p1", "", "Road trip", "", plSnap); err != nil {
		t.Fatalf("playlist restore: %v", err)
	}
	if len(hub.playlists) != 1 {
		t.Fatalf("playlist duplicated: %d", len(hub.playlists))
	}
	// Track
	trSnap, _ := json.Marshal(trackDeleteSnapshot{Track: hub.liked[0]})
	if _, err := tracksConvergePlan(h).DeleteOps.RestoreOnHub(ctx, "hub", "", "tracks:ISRC1", "ISRC1", "Song A", "", trSnap); err != nil {
		t.Fatalf("track restore: %v", err)
	}
	if len(hub.liked) != 1 {
		t.Fatalf("track duplicated: %d", len(hub.liked))
	}
	// Album
	alSnap, _ := json.Marshal(albumDeleteSnapshot{Album: hub.albums[0]})
	if _, err := albumsConvergePlan(h).DeleteOps.RestoreOnHub(ctx, "hub", "", "albums:UPC1", "UPC1", "Blue", "", alSnap); err != nil {
		t.Fatalf("album restore: %v", err)
	}
	if len(hub.albums) != 1 {
		t.Fatalf("album duplicated: %d", len(hub.albums))
	}
	// Artist
	arSnap, _ := json.Marshal(artistDeleteSnapshot{Artist: hub.artists[0]})
	if _, err := artistsConvergePlan(h).DeleteOps.RestoreOnHub(ctx, "hub", "", "artists:MBID1", "MBID1", "Miles", "", arSnap); err != nil {
		t.Fatalf("artist restore: %v", err)
	}
	if len(hub.artists) != 1 {
		t.Fatalf("artist duplicated: %d", len(hub.artists))
	}
}
