package kinds

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/fudomunro/aegis/internal/shared"
)

// deleteStubConn is a stub connector implementing read/write/delete ops across
// contacts, events, playlists, tracks, albums, and artists for kind DeleteOps tests.
type deleteStubConn struct {
	contacts       []Contact
	events         []CalendarEvent
	playlists      map[string]*stubDeletePlaylist
	playlistOrder  []string
	liked          []Track
	albums         []Album
	artists        []Artist
	supportsDelete bool
	etagConflict   bool
	deletedIDs     []string
	unlikedNames   []string
}

type stubDeletePlaylist struct {
	id     string
	name   string
	tracks []Track
}

func newDeleteStubConn() *deleteStubConn {
	return &deleteStubConn{
		playlists:      map[string]*stubDeletePlaylist{},
		supportsDelete: true,
	}
}

func (s *deleteStubConn) ListUserContacts(context.Context) ([]Contact, bool, error) {
	return append([]Contact(nil), s.contacts...), false, nil
}
func (s *deleteStubConn) PlaceContacts(_ context.Context, in []Contact) (PlaceEntitiesResult, error) {
	var res PlaceEntitiesResult
	for _, c := range in {
		id := "id-" + c.Name
		if r := contactRefID(c, "hub"); r != "" {
			id = r
		}
		found := false
		for i := range s.contacts {
			if s.contacts[i].Name == c.Name {
				s.contacts[i] = c
				found = true
				break
			}
		}
		if !found {
			s.contacts = append(s.contacts, c)
		}
		res.Copied++
		res.Placed = append(res.Placed, PlaceRecord{Name: c.Name, ExternalID: id, ETag: "etag-" + c.Name, EntityName: ContactItemKey(c)})
	}
	return res, nil
}
func (s *deleteStubConn) DeleteContacts(_ context.Context, refs []DeleteEntityRef) (DeleteEntitiesResult, error) {
	var res DeleteEntitiesResult
	for _, ref := range refs {
		s.deletedIDs = append(s.deletedIDs, ref.ID)
		if s.etagConflict {
			res.Conflicts = append(res.Conflicts, PlaceConflict{Name: ref.Name, Service: "stub", ID: ref.ID, Reason: "etag mismatch"})
			continue
		}
		removed := false
		for i := range s.contacts {
			if contactRefID(s.contacts[i], "stub") == ref.ID || s.contacts[i].Name == ref.Name {
				s.contacts = append(s.contacts[:i], s.contacts[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			res.Deleted++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

func (s *deleteStubConn) ListCalendarEvents(context.Context) ([]CalendarEvent, bool, error) {
	return append([]CalendarEvent(nil), s.events...), false, nil
}
func (s *deleteStubConn) PlaceEvents(_ context.Context, in []CalendarEvent) (PlaceEntitiesResult, error) {
	var res PlaceEntitiesResult
	for _, e := range in {
		id := "id-" + e.Title
		if r := eventRefID(e, "hub"); r != "" {
			id = r
		}
		s.events = append(s.events, e)
		res.Copied++
		res.Placed = append(res.Placed, PlaceRecord{Name: e.Title, ExternalID: id, ETag: "etag-" + e.Title, EntityName: EventItemKey(e)})
	}
	return res, nil
}
func (s *deleteStubConn) DeleteEvents(_ context.Context, refs []DeleteEntityRef) (DeleteEntitiesResult, error) {
	var res DeleteEntitiesResult
	for _, ref := range refs {
		s.deletedIDs = append(s.deletedIDs, ref.ID)
		if s.etagConflict {
			res.Conflicts = append(res.Conflicts, PlaceConflict{Name: ref.Name, Service: "stub", ID: ref.ID, Reason: "etag mismatch"})
			continue
		}
		removed := false
		for i := range s.events {
			if eventRefID(s.events[i], "stub") == ref.ID || s.events[i].Title == ref.Name {
				s.events = append(s.events[:i], s.events[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			res.Deleted++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

func (s *deleteStubConn) ListUserPlaylists(context.Context) ([]Playlist, bool, error) {
	out := make([]Playlist, 0, len(s.playlistOrder))
	for _, id := range s.playlistOrder {
		pl := s.playlists[id]
		if pl == nil {
			continue
		}
		out = append(out, Playlist{
			Name:       pl.name,
			TrackCount: len(pl.tracks),
			Sources:    []PlaylistSource{{Service: "stub", ID: pl.id}},
		})
	}
	return out, false, nil
}
func (s *deleteStubConn) ListPlaylistItems(_ context.Context, playlistID, cursor string, limit int) (Playlist, TrackPage, error) {
	pl := s.playlists[playlistID]
	if pl == nil {
		return Playlist{}, TrackPage{}, errors.New("playlist not found")
	}
	offset := 0
	if cursor != "" {
		offset = len(pl.tracks)
	}
	end := len(pl.tracks)
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	return Playlist{Name: pl.name, TrackCount: len(pl.tracks), Sources: []PlaylistSource{{Service: "stub", ID: pl.id}}},
		TrackPage{Tracks: append([]Track(nil), pl.tracks[offset:end]...), Total: len(pl.tracks)}, nil
}
func (s *deleteStubConn) PlacePlaylistItems(_ context.Context, playlistID, name string, tracks []Track) (PlacePlaylistItemsResult, error) {
	if playlistID == "" {
		playlistID = "pl-restored-" + name
		s.playlists[playlistID] = &stubDeletePlaylist{id: playlistID, name: name, tracks: append([]Track(nil), tracks...)}
		s.playlistOrder = append(s.playlistOrder, playlistID)
		return PlacePlaylistItemsResult{PlaylistID: playlistID, Copied: len(tracks)}, nil
	}
	pl := s.playlists[playlistID]
	if pl == nil {
		return PlacePlaylistItemsResult{}, errors.New("playlist not found")
	}
	pl.tracks = append(pl.tracks, tracks...)
	return PlacePlaylistItemsResult{PlaylistID: playlistID, Copied: len(tracks)}, nil
}
func (s *deleteStubConn) DeletePlaylist(_ context.Context, playlistID string) (bool, error) {
	s.deletedIDs = append(s.deletedIDs, playlistID)
	if _, ok := s.playlists[playlistID]; !ok {
		return true, nil
	}
	delete(s.playlists, playlistID)
	for i, id := range s.playlistOrder {
		if id == playlistID {
			s.playlistOrder = append(s.playlistOrder[:i], s.playlistOrder[i+1:]...)
			break
		}
	}
	return false, nil
}
func (s *deleteStubConn) EmptyPlaylist(_ context.Context, playlistID string) (int, bool, error) {
	pl := s.playlists[playlistID]
	if pl == nil {
		return 0, true, nil
	}
	n := len(pl.tracks)
	pl.tracks = nil
	return n, false, nil
}

func (s *deleteStubConn) ListUserLikedTracks(context.Context) ([]Track, bool, error) {
	return append([]Track(nil), s.liked...), false, nil
}
func (s *deleteStubConn) ListUserLikedTracksPage(context.Context, string, int) (TrackPage, error) {
	return TrackPage{Tracks: append([]Track(nil), s.liked...), Total: len(s.liked)}, nil
}
func (s *deleteStubConn) SaveLikedTracks(_ context.Context, tracks []Track) (SaveLikedTracksResult, error) {
	var res SaveLikedTracksResult
	for _, t := range tracks {
		s.liked = append(s.liked, t)
		res.Copied++
		res.Placed = append(res.Placed, PlaceRecord{Name: t.Name, ExternalID: "t-" + t.Name})
	}
	return res, nil
}
func (s *deleteStubConn) UnlikeTracks(_ context.Context, tracks []Track) (UnsaveResult, error) {
	var res UnsaveResult
	for _, t := range tracks {
		s.unlikedNames = append(s.unlikedNames, t.Name)
		removed := false
		for i := range s.liked {
			if TracksMatch(s.liked[i], t) {
				s.liked = append(s.liked[:i], s.liked[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			res.Removed++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

func (s *deleteStubConn) ListUserSavedAlbums(context.Context) ([]Album, bool, error) {
	return append([]Album(nil), s.albums...), false, nil
}
func (s *deleteStubConn) SaveAlbums(_ context.Context, albums []Album) (SaveAlbumsResult, error) {
	var res SaveAlbumsResult
	for _, a := range albums {
		s.albums = append(s.albums, a)
		res.Copied++
		res.Placed = append(res.Placed, PlaceRecord{Name: a.Name, ExternalID: "al-" + a.Name})
	}
	return res, nil
}
func (s *deleteStubConn) UnsaveAlbums(_ context.Context, albums []Album) (UnsaveResult, error) {
	var res UnsaveResult
	for _, a := range albums {
		removed := false
		for i := range s.albums {
			if AlbumsMatch(s.albums[i], a) {
				s.albums = append(s.albums[:i], s.albums[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			res.Removed++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

func (s *deleteStubConn) ListUserFollowedArtists(context.Context) ([]Artist, bool, error) {
	return append([]Artist(nil), s.artists...), false, nil
}
func (s *deleteStubConn) FollowArtists(_ context.Context, artists []Artist) (FollowArtistsResult, error) {
	var res FollowArtistsResult
	for _, a := range artists {
		s.artists = append(s.artists, a)
		res.Copied++
		res.Placed = append(res.Placed, PlaceRecord{Name: a.Name, ExternalID: "ar-" + a.Name})
	}
	return res, nil
}
func (s *deleteStubConn) UnfollowArtists(_ context.Context, artists []Artist) (UnsaveResult, error) {
	var res UnsaveResult
	for _, a := range artists {
		removed := false
		for i := range s.artists {
			if ArtistsMatch(s.artists[i], a) {
				s.artists = append(s.artists[:i], s.artists[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			res.Removed++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

func TestConvergeDeleteSemantics_AllParticipatingKindsDeclared(t *testing.T) {
	sem := ConvergeDeleteSemantics()
	wantModes := map[string]string{
		"contacts":  shared.TombstoneDeleteModeEntity,
		"events":    shared.TombstoneDeleteModeEntity,
		"playlists": shared.TombstoneDeleteModeEntity,
		"photos":    shared.TombstoneDeleteModeEntity,
		"tracks":    shared.TombstoneDeleteModeUnsave,
		"albums":    shared.TombstoneDeleteModeUnsave,
		"artists":   shared.TombstoneDeleteModeUnsave,
	}
	if len(sem) != len(wantModes) {
		t.Fatalf("ConvergeDeleteSemantics count = %d (%v), want %d", len(sem), sem, len(wantModes))
	}
	for k, wantMode := range wantModes {
		got, ok := sem[k]
		if !ok || !got.Supported || got.Mode != wantMode || got.Note == "" {
			t.Fatalf("kind %q delete semantics = %+v, want supported mode %q", k, got, wantMode)
		}
	}
	if !sem["tracks"].ItemLevelOnly || !sem["albums"].ItemLevelOnly || !sem["artists"].ItemLevelOnly {
		t.Fatal("save-list kinds must declare ItemLevelOnly=true")
	}
	if !sem["contacts"].DivergenceGuard || !sem["events"].DivergenceGuard || !sem["playlists"].DivergenceGuard || !sem["photos"].DivergenceGuard {
		t.Fatal("entity/playlist/photo kinds must declare DivergenceGuard=true")
	}
	if sem["photos"].ItemLevelOnly {
		t.Fatal("photos should declare ItemLevelOnly=false (entity-level photo deletion)")
	}
}

func TestContactsDeleteOps_EtagGuardAndRestore(t *testing.T) {
	hub := newDeleteStubConn()
	hub.contacts = []Contact{{
		Name:    "Ada",
		Emails:  []string{"ada@example.com"},
		Extra:   map[string]any{"uid": "card-1"},
		Sources: []ContactSource{{Service: "stub", ID: "hub-ada", Extra: map[string]any{"etag": "h1"}}},
	}}
	member := newDeleteStubConn()
	member.contacts = []Contact{{
		Name:    "Ada",
		Emails:  []string{"ada@example.com"},
		Extra:   map[string]any{"uid": "card-1"},
		Sources: []ContactSource{{Service: "stub", ID: "mem-ada", Extra: map[string]any{"etag": "m2"}}},
	}}
	plan := contactsConvergePlan(newConvergeStubHost(map[string]any{"hub": hub, "stub": member}), "contacts")
	ops := plan.DeleteOps
	if ops == nil {
		t.Fatal("contacts DeleteOps nil")
	}

	ctx := context.Background()
	keys, trunc, err := ops.ListHubKeys(ctx, "hub")
	if err != nil || trunc || !keys["contacts:uid:card-1"] {
		t.Fatalf("ListHubKeys = (%v, %v, %v), want card-1", keys, trunc, err)
	}
	snap, subj, err := ops.CaptureSnapshot(ctx, "hub", "hub-ada", "contacts:uid:card-1", "")
	if err != nil || subj != "Ada" || len(snap) == 0 {
		t.Fatalf("CaptureSnapshot = (%q, %d bytes, %v)", subj, len(snap), err)
	}
	found, err := ops.FindSurvivingSource(ctx, "stub", "", "contacts:uid:card-1", "", "Ada")
	if err != nil || !found {
		t.Fatalf("FindSurvivingSource = (%v, %v), want true", found, err)
	}

	// Diverged etag on member raises a delete conflict without deleting!
	res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", MemberID: "mem-ada", ExternalID: "mem-ada",
		EntityKey: "contacts:uid:card-1", ETag: "m1", Subject: "Ada",
	})
	if err != nil || res.Status != shared.TombstoneMemberConflicted || len(member.contacts) != 1 {
		t.Fatalf("diverged delete = (%+v, %v), want conflicted and contact untouched", res, err)
	}

	// Matching etag deletes cleanly.
	res, err = ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", MemberID: "mem-ada", ExternalID: "mem-ada",
		EntityKey: "contacts:uid:card-1", ETag: "m2", Subject: "Ada",
	})
	if err != nil || res.Status != shared.TombstoneMemberDeleted || len(member.contacts) != 0 {
		t.Fatalf("matching etag delete = (%+v, %v), want deleted", res, err)
	}

	// Delete on hub then restore from snapshot.
	alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "hub-ada", "contacts:uid:card-1", "", "", shared.TombstoneDeleteModeEntity, snap)
	if err != nil || alreadyGone || len(hub.contacts) != 0 {
		t.Fatalf("DeleteOnHub = (%v, %v), len=%d", alreadyGone, err, len(hub.contacts))
	}
	stamps, err := ops.RestoreOnHub(ctx, "hub", "hub-ada", "contacts:uid:card-1", "", "Ada", "", snap)
	if err != nil || len(stamps) != 1 || len(hub.contacts) != 1 || ContactUID(hub.contacts[0]) != "card-1" {
		t.Fatalf("RestoreOnHub from snapshot = (%+v, %v), hub=%+v", stamps, err, hub.contacts)
	}
}

func TestEventsDeleteOps_EtagGuardAndRestore(t *testing.T) {
	hub := newDeleteStubConn()
	hub.events = []CalendarEvent{{
		Title:   "Standup",
		StartAt: "2026-06-01T10:00:00Z",
		Sources: []CalendarEventSource{{Service: "stub", ID: "ev-hub", Extra: map[string]any{"ical_uid": "uid-1", "etag": "eh1"}}},
	}}
	member := newDeleteStubConn()
	member.events = []CalendarEvent{{
		Title:   "Standup (moved)",
		StartAt: "2026-06-01T11:00:00Z",
		Sources: []CalendarEventSource{{Service: "stub", ID: "ev-mem", Extra: map[string]any{"ical_uid": "uid-1", "etag": "em2"}}},
	}}
	plan := eventsConvergePlan(newConvergeStubHost(map[string]any{"hub": hub, "stub": member}), "events")
	ops := plan.DeleteOps
	ctx := context.Background()

	keys, _, err := ops.ListHubKeys(ctx, "hub")
	if err != nil || !keys["events:ical:uid-1"] {
		t.Fatalf("ListHubKeys = %v, err=%v", keys, err)
	}
	snap, subj, err := ops.CaptureSnapshot(ctx, "hub", "ev-hub", "events:ical:uid-1", "")
	if err != nil || subj != "Standup" || len(snap) == 0 {
		t.Fatalf("CaptureSnapshot = (%q, %d, %v)", subj, len(snap), err)
	}
	// Etag mismatch -> conflict
	res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", ExternalID: "ev-mem", EntityKey: "events:ical:uid-1", ETag: "em1", Subject: "Standup",
	})
	if err != nil || res.Status != shared.TombstoneMemberConflicted {
		t.Fatalf("diverged event delete = (%+v, %v), want conflicted", res, err)
	}
	// Force=true deletes despite divergence
	res, err = ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", ExternalID: "ev-mem", EntityKey: "events:ical:uid-1", ETag: "em1", Subject: "Standup", Force: true,
	})
	if err != nil || res.Status != shared.TombstoneMemberDeleted || len(member.events) != 0 {
		t.Fatalf("forced event delete = (%+v, %v)", res, err)
	}
	// Restore from snapshot
	if _, err := ops.DeleteOnHub(ctx, "hub", "ev-hub", "events:ical:uid-1", "", "", shared.TombstoneDeleteModeEntity, snap); err != nil {
		t.Fatalf("DeleteOnHub: %v", err)
	}
	stamps, err := ops.RestoreOnHub(ctx, "hub", "ev-hub", "events:ical:uid-1", "", "Standup", "", snap)
	if err != nil || len(stamps) != 1 || len(hub.events) != 1 {
		t.Fatalf("RestoreOnHub = (%+v, %v), hub=%+v", stamps, err, hub.events)
	}
}

func TestPlaylistsDeleteOps_DeleteEmptyDivergenceAndRestore(t *testing.T) {
	hub := newDeleteStubConn()
	hub.playlists["h1"] = &stubDeletePlaylist{id: "h1", name: "Road trip", tracks: []Track{{Name: "A"}, {Name: "B"}}}
	hub.playlistOrder = []string{"h1"}

	member := newDeleteStubConn()
	member.playlists["m1"] = &stubDeletePlaylist{id: "m1", name: "Road trip", tracks: []Track{{Name: "A"}, {Name: "B"}, {Name: "Extra"}}}
	member.playlistOrder = []string{"m1"}

	emptyOnly := &playlistEmptyOnlyStub{playlists: map[string]*stubDeletePlaylist{
		"e1": {id: "e1", name: "Road trip", tracks: []Track{{Name: "A"}, {Name: "B"}}},
	}}

	plan := playlistsConvergePlan(newConvergeStubHost(map[string]any{"hub": hub, "stub": member, "empty": emptyOnly}))
	ops := plan.DeleteOps
	ctx := context.Background()
	ek := CollectionEntityKey("playlists", "hub", "h1")

	snap, subj, err := ops.CaptureSnapshot(ctx, "hub", "h1", ek, "")
	if err != nil || subj != "Road trip" || len(snap) == 0 {
		t.Fatalf("CaptureSnapshot = (%q, %d, %v)", subj, len(snap), err)
	}
	// Gained extra track on member -> conflict!
	res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", MemberID: "m1", ExternalID: "m1",
		EntityKey: ek, Name: "Road trip", ItemCount: 2, DeleteMode: shared.TombstoneDeleteModeEntity,
	})
	if err != nil || res.Status != shared.TombstoneMemberConflicted {
		t.Fatalf("diverged playlist delete = (%+v, %v), want conflicted", res, err)
	}
	// Force deletes playlist
	res, err = ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", MemberID: "m1", ExternalID: "m1",
		EntityKey: ek, Name: "Road trip", ItemCount: 2, DeleteMode: shared.TombstoneDeleteModeEntity, Force: true,
	})
	if err != nil || res.Status != shared.TombstoneMemberDeleted || len(member.playlists) != 0 {
		t.Fatalf("forced playlist delete = (%+v, %v)", res, err)
	}
	// Empty mode empties tracks without deleting container
	res, err = ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "empty", MemberID: "e1", ExternalID: "e1",
		EntityKey: ek, Name: "Road trip", ItemCount: 2, DeleteMode: shared.TombstoneDeleteModeEmptyList,
	})
	if err != nil || res.Status != shared.TombstoneMemberEmptied || emptyOnly.playlists["e1"] == nil || len(emptyOnly.playlists["e1"].tracks) != 0 {
		t.Fatalf("empty playlist = (%+v, %v)", res, err)
	}
	// Entity delete on empty-only member skips cleanly with guidance
	res, err = ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "empty", MemberID: "e1", ExternalID: "e1",
		EntityKey: ek, Name: "Road trip", ItemCount: 2, DeleteMode: shared.TombstoneDeleteModeEntity,
	})
	if err != nil || res.Status != shared.TombstoneMemberSkipped {
		t.Fatalf("entity delete on empty-only member = (%+v, %v), want skipped", res, err)
	}
	// Delete on hub and restore from snapshot
	if _, err := ops.DeleteOnHub(ctx, "hub", "h1", ek, "", "", shared.TombstoneDeleteModeEntity, snap); err != nil {
		t.Fatalf("DeleteOnHub: %v", err)
	}
	stamps, err := ops.RestoreOnHub(ctx, "hub", "h1", ek, "", "Road trip", "", snap)
	if err != nil || len(stamps) != 1 || len(hub.playlists) != 1 {
		t.Fatalf("RestoreOnHub = (%+v, %v), playlists=%d", stamps, err, len(hub.playlists))
	}
}

// playlistEmptyOnlyStub implements listing + EmptyPlaylist, NOT DeletePlaylist.
type playlistEmptyOnlyStub struct {
	playlists map[string]*stubDeletePlaylist
}

func (s *playlistEmptyOnlyStub) ListUserPlaylists(context.Context) ([]Playlist, bool, error) {
	var out []Playlist
	for _, pl := range s.playlists {
		out = append(out, Playlist{Name: pl.name, TrackCount: len(pl.tracks), Sources: []PlaylistSource{{Service: "empty", ID: pl.id}}})
	}
	return out, false, nil
}
func (s *playlistEmptyOnlyStub) ListPlaylistItems(_ context.Context, playlistID, _ string, _ int) (Playlist, TrackPage, error) {
	pl := s.playlists[playlistID]
	if pl == nil {
		return Playlist{}, TrackPage{}, errors.New("playlist not found")
	}
	return Playlist{Name: pl.name, TrackCount: len(pl.tracks)}, TrackPage{Tracks: append([]Track(nil), pl.tracks...), Total: len(pl.tracks)}, nil
}
func (s *playlistEmptyOnlyStub) EmptyPlaylist(_ context.Context, playlistID string) (int, bool, error) {
	pl := s.playlists[playlistID]
	if pl == nil {
		return 0, true, nil
	}
	n := len(pl.tracks)
	pl.tracks = nil
	return n, false, nil
}

func TestSaveKindsDeleteOps_UnsaveOnlySyncedItems(t *testing.T) {
	ctx := context.Background()

	// Tracks
	trackHub := newDeleteStubConn()
	trackHub.liked = []Track{{Name: "Song A", EntityID: "ISRC1"}}
	trackMem := newDeleteStubConn()
	trackMem.liked = []Track{{Name: "Song A", EntityID: "ISRC1"}, {Name: "Member Only", EntityID: "ISRC2"}}
	tPlan := tracksConvergePlan(newConvergeStubHost(map[string]any{"hub": trackHub, "stub": trackMem}))
	if tPlan.DeleteOps == nil {
		t.Fatal("tracks DeleteOps nil")
	}
	snap, _, err := tPlan.DeleteOps.CaptureSnapshot(ctx, "hub", "", "tracks:ISRC1", "ISRC1")
	if err != nil || len(snap) == 0 {
		t.Fatalf("track snapshot err=%v len=%d", err, len(snap))
	}
	res, err := tPlan.DeleteOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", EntityKey: "tracks:ISRC1", ItemKey: "ISRC1", Subject: "Song A", DeleteMode: shared.TombstoneDeleteModeUnsave,
	})
	if err != nil || res.Status != shared.TombstoneMemberUnsaved || len(trackMem.liked) != 1 || trackMem.liked[0].Name != "Member Only" {
		t.Fatalf("track unlike = (%+v, %v), remaining=%+v", res, err, trackMem.liked)
	}
	// Connector without UnlikeTracks skips cleanly.
	roMem := &readOnlySaveStub{liked: []Track{{Name: "Song A"}}}
	tPlan2 := tracksConvergePlan(newConvergeStubHost(map[string]any{"hub": trackHub, "ro": roMem}))
	res, err = tPlan2.DeleteOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "ro", EntityKey: "tracks:ISRC1", ItemKey: "ISRC1", Subject: "Song A", DeleteMode: shared.TombstoneDeleteModeUnsave,
	})
	if err != nil || res.Status != shared.TombstoneMemberSkipped {
		t.Fatalf("readonly track unlike = (%+v, %v), want skipped", res, err)
	}

	// Albums
	albHub := newDeleteStubConn()
	albHub.albums = []Album{{Name: "Kind of Blue", EntityID: "UPC1"}}
	albMem := newDeleteStubConn()
	albMem.albums = []Album{{Name: "Kind of Blue", EntityID: "UPC1"}, {Name: "Local Save", EntityID: "UPC2"}}
	aPlan := albumsConvergePlan(newConvergeStubHost(map[string]any{"hub": albHub, "stub": albMem}))
	res, err = aPlan.DeleteOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", EntityKey: "albums:UPC1", ItemKey: "UPC1", Subject: "Kind of Blue", DeleteMode: shared.TombstoneDeleteModeUnsave,
	})
	if err != nil || res.Status != shared.TombstoneMemberUnsaved || len(albMem.albums) != 1 || albMem.albums[0].Name != "Local Save" {
		t.Fatalf("album unsave = (%+v, %v), remaining=%+v", res, err, albMem.albums)
	}

	// Artists
	artHub := newDeleteStubConn()
	artHub.artists = []Artist{{Name: "Miles Davis", EntityID: "MBID1"}}
	artMem := newDeleteStubConn()
	artMem.artists = []Artist{{Name: "Miles Davis", EntityID: "MBID1"}, {Name: "Local Artist", EntityID: "MBID2"}}
	arPlan := artistsConvergePlan(newConvergeStubHost(map[string]any{"hub": artHub, "stub": artMem}))
	res, err = arPlan.DeleteOps.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "stub", EntityKey: "artists:MBID1", ItemKey: "MBID1", Subject: "Miles Davis", DeleteMode: shared.TombstoneDeleteModeUnsave,
	})
	if err != nil || res.Status != shared.TombstoneMemberUnsaved || len(artMem.artists) != 1 || artMem.artists[0].Name != "Local Artist" {
		t.Fatalf("artist unfollow = (%+v, %v), remaining=%+v", res, err, artMem.artists)
	}
	_ = json.Valid
}

type readOnlySaveStub struct {
	liked []Track
}

func (s *readOnlySaveStub) ListUserLikedTracks(context.Context) ([]Track, bool, error) {
	return s.liked, false, nil
}
func (s *readOnlySaveStub) ListUserLikedTracksPage(context.Context, string, int) (TrackPage, error) {
	return TrackPage{Tracks: s.liked, Total: len(s.liked)}, nil
}
func (s *readOnlySaveStub) SaveLikedTracks(context.Context, []Track) (SaveLikedTracksResult, error) {
	return SaveLikedTracksResult{}, nil
}
