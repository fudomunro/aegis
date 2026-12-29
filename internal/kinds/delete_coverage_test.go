package kinds

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/shared"
)

type deleteErrStub struct {
	*deleteStubConn
	listErr        error
	writeErr       error
	skipReason     string
	skipOnly       bool
	conflictDelete bool
}

func (s *deleteErrStub) ListUserLikedTracks(context.Context) ([]Track, bool, error) {
	if s.listErr != nil {
		return nil, false, s.listErr
	}
	return s.deleteStubConn.ListUserLikedTracks(context.Background())
}
func (s *deleteErrStub) ListUserSavedAlbums(context.Context) ([]Album, bool, error) {
	if s.listErr != nil {
		return nil, false, s.listErr
	}
	return s.deleteStubConn.ListUserSavedAlbums(context.Background())
}
func (s *deleteErrStub) ListUserFollowedArtists(context.Context) ([]Artist, bool, error) {
	if s.listErr != nil {
		return nil, false, s.listErr
	}
	return s.deleteStubConn.ListUserFollowedArtists(context.Background())
}
func (s *deleteErrStub) ListUserContacts(context.Context) ([]Contact, bool, error) {
	if s.listErr != nil {
		return nil, false, s.listErr
	}
	return s.deleteStubConn.ListUserContacts(context.Background())
}
func (s *deleteErrStub) ListCalendarEvents(context.Context) ([]CalendarEvent, bool, error) {
	if s.listErr != nil {
		return nil, false, s.listErr
	}
	return s.deleteStubConn.ListCalendarEvents(context.Background())
}
func (s *deleteErrStub) ListUserPlaylists(context.Context) ([]Playlist, bool, error) {
	if s.listErr != nil {
		return nil, false, s.listErr
	}
	return s.deleteStubConn.ListUserPlaylists(context.Background())
}

func (s *deleteErrStub) SaveLikedTracks(ctx context.Context, in []Track) (SaveLikedTracksResult, error) {
	if s.writeErr != nil {
		return SaveLikedTracksResult{}, s.writeErr
	}
	return s.deleteStubConn.SaveLikedTracks(ctx, in)
}
func (s *deleteErrStub) UnlikeTracks(ctx context.Context, in []Track) (UnsaveResult, error) {
	if s.writeErr != nil {
		return UnsaveResult{}, s.writeErr
	}
	if s.skipOnly {
		return UnsaveResult{Skipped: []PlaceSkip{{Name: in[0].Name, Reason: s.skipReason}}}, nil
	}
	return s.deleteStubConn.UnlikeTracks(ctx, in)
}
func (s *deleteErrStub) SaveAlbums(ctx context.Context, in []Album) (SaveAlbumsResult, error) {
	if s.writeErr != nil {
		return SaveAlbumsResult{}, s.writeErr
	}
	return s.deleteStubConn.SaveAlbums(ctx, in)
}
func (s *deleteErrStub) UnsaveAlbums(ctx context.Context, in []Album) (UnsaveResult, error) {
	if s.writeErr != nil {
		return UnsaveResult{}, s.writeErr
	}
	if s.skipOnly {
		return UnsaveResult{Skipped: []PlaceSkip{{Name: in[0].Name, Reason: s.skipReason}}}, nil
	}
	return s.deleteStubConn.UnsaveAlbums(ctx, in)
}
func (s *deleteErrStub) FollowArtists(ctx context.Context, in []Artist) (FollowArtistsResult, error) {
	if s.writeErr != nil {
		return FollowArtistsResult{}, s.writeErr
	}
	return s.deleteStubConn.FollowArtists(ctx, in)
}
func (s *deleteErrStub) UnfollowArtists(ctx context.Context, in []Artist) (UnsaveResult, error) {
	if s.writeErr != nil {
		return UnsaveResult{}, s.writeErr
	}
	if s.skipOnly {
		return UnsaveResult{Skipped: []PlaceSkip{{Name: in[0].Name, Reason: s.skipReason}}}, nil
	}
	return s.deleteStubConn.UnfollowArtists(ctx, in)
}
func (s *deleteErrStub) DeleteContacts(ctx context.Context, in []DeleteEntityRef) (DeleteEntitiesResult, error) {
	if s.writeErr != nil {
		return DeleteEntitiesResult{}, s.writeErr
	}
	if s.conflictDelete {
		return DeleteEntitiesResult{Conflicts: []PlaceConflict{{Name: in[0].Name, Reason: "etag changed upstream"}}}, nil
	}
	return s.deleteStubConn.DeleteContacts(ctx, in)
}
func (s *deleteErrStub) DeleteEvents(ctx context.Context, in []DeleteEntityRef) (DeleteEntitiesResult, error) {
	if s.writeErr != nil {
		return DeleteEntitiesResult{}, s.writeErr
	}
	if s.conflictDelete {
		return DeleteEntitiesResult{Conflicts: []PlaceConflict{{Name: in[0].Name, Reason: "etag changed upstream"}}}, nil
	}
	return s.deleteStubConn.DeleteEvents(ctx, in)
}

// TestAlbumsAndArtistsDeleteOps_FullLifecycle exercises ListHubKeys, CaptureSnapshot,
// FindSurvivingSource, DeleteOnHub, DeleteOnMember, and RestoreOnHub for albums and artists.
func TestAlbumsAndArtistsDeleteOps_FullLifecycle(t *testing.T) {
	ctx := context.Background()

	// --- Albums ---
	t.Run("albums full lifecycle", func(t *testing.T) {
		hub := newDeleteStubConn()
		hub.albums = []Album{{Name: "Kind of Blue", EntityID: "UPC1"}}
		mem := newDeleteStubConn()
		mem.albums = []Album{{Name: "Kind of Blue", EntityID: "UPC1", Sources: []AlbumSource{{Service: "mem", ID: "m-alb-1"}}}}
		roAlb := &albumReadOnlyStub{albums: []Album{{Name: "Kind of Blue", EntityID: "UPC1"}}}
		errAlb := &deleteErrStub{deleteStubConn: newDeleteStubConn(), listErr: errors.New("list fail"), writeErr: errors.New("write fail")}
		skipAlb := &deleteErrStub{deleteStubConn: newDeleteStubConn(), skipOnly: true, skipReason: ""}
		skipAlb.albums = []Album{{Name: "Kind of Blue", EntityID: "UPC1"}}

		h := newConvergeStubHost(map[string]any{
			"hub": hub, "mem": mem, "ro": roAlb, "err": errAlb, "skip": skipAlb,
		})
		ops := albumsConvergePlan(h).DeleteOps

		// ListHubKeys (populated + error)
		keys, _, err := ops.ListHubKeys(ctx, "hub")
		if err != nil || !keys["albums:UPC1"] || !keys["albums:Kind of Blue"] {
			t.Fatalf("ListHubKeys = (%v, %v)", keys, err)
		}
		if _, _, err := ops.ListHubKeys(ctx, "err"); err == nil {
			t.Fatal("expected ListHubKeys error")
		}

		// CaptureSnapshot (hit, miss, error)
		snap, subj, err := ops.CaptureSnapshot(ctx, "hub", "", "albums:UPC1", "UPC1")
		if err != nil || subj != "Kind of Blue" || len(snap) == 0 {
			t.Fatalf("CaptureSnapshot = (%q, %d, %v)", subj, len(snap), err)
		}
		if missSnap, _, err := ops.CaptureSnapshot(ctx, "hub", "", "albums:NOPE", "NOPE"); err != nil || missSnap != nil {
			t.Fatalf("CaptureSnapshot miss = (%v, %v), want (nil, nil)", missSnap, err)
		}
		if _, _, err := ops.CaptureSnapshot(ctx, "err", "", "albums:UPC1", "UPC1"); err == nil {
			t.Fatal("expected CaptureSnapshot error")
		}

		// FindSurvivingSource (found, not found, error)
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", "albums:UPC1", "UPC1", ""); err != nil || !found {
			t.Fatalf("FindSurvivingSource = (%v, %v), want true", found, err)
		}
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", "albums:NOPE", "NOPE", "Missing"); err != nil || found {
			t.Fatalf("FindSurvivingSource miss = (%v, %v), want false", found, err)
		}
		if _, err := ops.FindSurvivingSource(ctx, "err", "", "albums:UPC1", "UPC1", ""); err == nil {
			t.Fatal("expected FindSurvivingSource error")
		}

		// DeleteOnMember: unsupported provider, already-gone, dry-run, empty skip reason, list error, upstream error
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "ro", EntityKey: "albums:UPC1", ItemKey: "UPC1"}); err != nil || res.Status != shared.TombstoneMemberSkipped {
			t.Fatalf("readonly DeleteOnMember = (%+v, %v), want skipped", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", EntityKey: "albums:NOPE", ItemKey: "NOPE"}); err != nil || !res.AlreadyGone {
			t.Fatalf("alreadyGone DeleteOnMember = (%+v, %v), want AlreadyGone", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", EntityKey: "albums:UPC1", ItemKey: "UPC1", DryRun: true}); err != nil || !res.WouldDelete {
			t.Fatalf("dryRun DeleteOnMember = (%+v, %v), want WouldDelete", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "skip", EntityKey: "albums:UPC1", ItemKey: "UPC1"}); err != nil || res.Status != shared.TombstoneMemberSkipped || res.SkippedReason == "" {
			t.Fatalf("empty skip reason = (%+v, %v)", res, err)
		}
		if _, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "err", EntityKey: "albums:UPC1", ItemKey: "UPC1"}); err == nil {
			t.Fatal("expected list error on DeleteOnMember")
		}

		// DeleteOnHub: live match, already-gone, snapshot fallback, sourceID fallback, unsupported, skipped error
		if _, err := ops.DeleteOnHub(ctx, "ro", "UPC1", "albums:UPC1", "UPC1", "", "", nil); err == nil {
			t.Fatal("expected DeleteOnHub unsupported error")
		}
		if _, err := ops.DeleteOnHub(ctx, "skip", "UPC1", "albums:UPC1", "UPC1", "", "", nil); err == nil || !strings.Contains(err.Error(), "cannot unsave album") {
			t.Fatalf("DeleteOnHub skipped error = %v", err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "albums:NOPE", "NOPE", "", "", nil); err != nil || !alreadyGone {
			t.Fatalf("DeleteOnHub empty alreadyGone = (%v, %v), want true", alreadyGone, err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "al-UPC1", "albums:UPC1", "UPC1", "", "", nil); err != nil || alreadyGone || len(hub.albums) != 0 {
			t.Fatalf("DeleteOnHub live = (%v, %v), rem=%d", alreadyGone, err, len(hub.albums))
		}
		// Re-delete via sourceID-only fallback when list is empty
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "al-UPC2", "albums:OTHER", "", "", "", nil); err != nil || !alreadyGone {
			t.Fatalf("DeleteOnHub sourceID fallback = (%v, %v), want alreadyGone=true", alreadyGone, err)
		}
		// DeleteOnHub via snapshot fallback when hub list is empty
		hub.albums = nil
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "albums:UPC1", "", "", "", snap); err != nil || !alreadyGone {
			t.Fatalf("DeleteOnHub snapshot fallback = (%v, %v), want alreadyGone=true", alreadyGone, err)
		}

		// RestoreOnHub: missing snapshot/copy error, from surviving member, from snapshot, dedup via AlbumsMatch
		if _, err := ops.RestoreOnHub(ctx, "hub", "", "albums:UPC1", "", "", "", nil); err == nil {
			t.Fatal("expected RestoreOnHub missing snapshot/copy error")
		}
		if _, err := ops.RestoreOnHub(ctx, "hub", "", "albums:UPC1", "", "", "mem", nil); err != nil || len(hub.albums) != 1 {
			t.Fatalf("RestoreOnHub from surviving member = %v, len=%d", err, len(hub.albums))
		}
		// Dedup via AlbumsMatch even with different entity key/id
		if stamps, err := ops.RestoreOnHub(ctx, "hub", "", "albums:DIFFERENT", "", "", "", snap); err != nil || len(stamps) != 1 || len(hub.albums) != 1 {
			t.Fatalf("RestoreOnHub dedup via AlbumsMatch = (%+v, %v), len=%d", stamps, err, len(hub.albums))
		}
		// Restore from snapshot after clearing hub
		hub.albums = nil
		if stamps, err := ops.RestoreOnHub(ctx, "hub", "", "albums:UPC1", "", "", "", snap); err != nil || len(stamps) != 1 || len(hub.albums) != 1 {
			t.Fatalf("RestoreOnHub from snapshot = (%+v, %v), len=%d", stamps, err, len(hub.albums))
		}
		if _, err := ops.RestoreOnHub(ctx, "err", "", "albums:UPC1", "", "", "", snap); err == nil {
			t.Fatal("expected RestoreOnHub write error")
		}
	})

	// --- Artists ---
	t.Run("artists full lifecycle", func(t *testing.T) {
		hub := newDeleteStubConn()
		hub.artists = []Artist{{Name: "Miles Davis", EntityID: "MBID1"}}
		mem := newDeleteStubConn()
		mem.artists = []Artist{{Name: "Miles Davis", EntityID: "MBID1", Sources: []ArtistSource{{Service: "mem", ID: "m-art-1"}}}}
		roArt := &artistReadOnlyStub{artists: []Artist{{Name: "Miles Davis", EntityID: "MBID1"}}}
		errArt := &deleteErrStub{deleteStubConn: newDeleteStubConn(), listErr: errors.New("list fail"), writeErr: errors.New("write fail")}
		skipArt := &deleteErrStub{deleteStubConn: newDeleteStubConn(), skipOnly: true, skipReason: ""}
		skipArt.artists = []Artist{{Name: "Miles Davis", EntityID: "MBID1"}}

		h := newConvergeStubHost(map[string]any{
			"hub": hub, "mem": mem, "ro": roArt, "err": errArt, "skip": skipArt,
		})
		ops := artistsConvergePlan(h).DeleteOps

		// ListHubKeys
		keys, _, err := ops.ListHubKeys(ctx, "hub")
		if err != nil || !keys["artists:mbid1"] || !keys["artists:Miles Davis"] {
			t.Fatalf("artists ListHubKeys = (%v, %v)", keys, err)
		}
		if _, _, err := ops.ListHubKeys(ctx, "err"); err == nil {
			t.Fatal("expected artists ListHubKeys error")
		}

		// CaptureSnapshot
		snap, subj, err := ops.CaptureSnapshot(ctx, "hub", "", "artists:mbid1", "mbid1")
		if err != nil || subj != "Miles Davis" || len(snap) == 0 {
			t.Fatalf("artists CaptureSnapshot = (%q, %d, %v)", subj, len(snap), err)
		}
		if missSnap, _, err := ops.CaptureSnapshot(ctx, "hub", "", "artists:NOPE", "NOPE"); err != nil || missSnap != nil {
			t.Fatalf("artists CaptureSnapshot miss = (%v, %v)", missSnap, err)
		}
		if _, _, err := ops.CaptureSnapshot(ctx, "err", "", "artists:mbid1", "mbid1"); err == nil {
			t.Fatal("expected artists CaptureSnapshot error")
		}

		// FindSurvivingSource
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", "artists:mbid1", "mbid1", ""); err != nil || !found {
			t.Fatalf("FindSurvivingSource = (%v, %v)", found, err)
		}
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", "artists:NOPE", "NOPE", "Nobody"); err != nil || found {
			t.Fatalf("FindSurvivingSource miss = (%v, %v)", found, err)
		}
		if _, err := ops.FindSurvivingSource(ctx, "err", "", "artists:mbid1", "mbid1", ""); err == nil {
			t.Fatal("expected FindSurvivingSource error")
		}

		// DeleteOnMember edge paths
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "ro", EntityKey: "artists:MBID1", ItemKey: "MBID1"}); err != nil || res.Status != shared.TombstoneMemberSkipped {
			t.Fatalf("readonly DeleteOnMember = (%+v, %v), want skipped", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", EntityKey: "artists:NOPE", ItemKey: "NOPE"}); err != nil || !res.AlreadyGone {
			t.Fatalf("alreadyGone DeleteOnMember = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", EntityKey: "artists:mbid1", ItemKey: "mbid1", DryRun: true}); err != nil || !res.WouldDelete {
			t.Fatalf("dryRun DeleteOnMember = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "skip", EntityKey: "artists:mbid1", ItemKey: "mbid1", Subject: "Miles Davis"}); err != nil || res.Status != shared.TombstoneMemberSkipped || res.SkippedReason == "" {
			t.Fatalf("empty skip reason = (%+v, %v)", res, err)
		}
		if _, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "err", EntityKey: "artists:MBID1", ItemKey: "MBID1"}); err == nil {
			t.Fatal("expected list error on DeleteOnMember")
		}

		// DeleteOnHub edge paths
		if _, err := ops.DeleteOnHub(ctx, "ro", "mbid1", "artists:mbid1", "mbid1", "", "", nil); err == nil {
			t.Fatal("expected DeleteOnHub unsupported error")
		}
		if _, err := ops.DeleteOnHub(ctx, "skip", "mbid1", "artists:mbid1", "mbid1", "", "", nil); err == nil || !strings.Contains(err.Error(), "cannot unfollow artist") {
			t.Fatalf("DeleteOnHub skipped error = %v", err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "artists:NOPE", "NOPE", "", "", nil); err != nil || !alreadyGone {
			t.Fatalf("DeleteOnHub empty alreadyGone = (%v, %v)", alreadyGone, err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "ar-MBID1", "artists:mbid1", "mbid1", "", "", nil); err != nil || alreadyGone || len(hub.artists) != 0 {
			t.Fatalf("DeleteOnHub live = (%v, %v), rem=%d", alreadyGone, err, len(hub.artists))
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "ar-MBID2", "artists:OTHER", "", "", "", nil); err != nil || !alreadyGone {
			t.Fatalf("DeleteOnHub sourceID fallback = (%v, %v)", alreadyGone, err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "artists:mbid1", "", "", "", snap); err != nil || !alreadyGone {
			t.Fatalf("DeleteOnHub snapshot fallback = (%v, %v)", alreadyGone, err)
		}

		// RestoreOnHub edge paths
		if _, err := ops.RestoreOnHub(ctx, "hub", "", "artists:mbid1", "", "", "", nil); err == nil {
			t.Fatal("expected RestoreOnHub missing snapshot/copy error")
		}
		if stamps, err := ops.RestoreOnHub(ctx, "hub", "", "artists:mbid1", "", "", "mem", nil); err != nil || len(stamps) != 1 || len(hub.artists) != 1 {
			t.Fatalf("RestoreOnHub from surviving member = (%+v, %v), len=%d", stamps, err, len(hub.artists))
		}
		if stamps, err := ops.RestoreOnHub(ctx, "hub", "", "artists:DIFFERENT", "", "", "", snap); err != nil || len(stamps) != 1 || len(hub.artists) != 1 {
			t.Fatalf("RestoreOnHub dedup via ArtistsMatch = (%+v, %v), len=%d", stamps, err, len(hub.artists))
		}
		hub.artists = nil
		if stamps, err := ops.RestoreOnHub(ctx, "hub", "", "artists:mbid1", "", "", "", snap); err != nil || len(stamps) != 1 || len(hub.artists) != 1 {
			t.Fatalf("RestoreOnHub from snapshot = (%+v, %v), len=%d", stamps, err, len(hub.artists))
		}
		if _, err := ops.RestoreOnHub(ctx, "err", "", "artists:mbid1", "", "", "", snap); err == nil {
			t.Fatal("expected RestoreOnHub write error")
		}
	})

	// --- Tracks ---
	t.Run("tracks full lifecycle", func(t *testing.T) {
		hub := newDeleteStubConn()
		hub.liked = []Track{{Name: "Song A", EntityID: "ISRC1"}}
		mem := newDeleteStubConn()
		mem.liked = []Track{{Name: "Song A", EntityID: "ISRC1", Sources: []TrackSource{{Service: "mem", ID: "m-tr-1"}}}}
		roTrk := &readOnlySaveStub{liked: []Track{{Name: "Song A", EntityID: "ISRC1"}}}
		errTrk := &deleteErrStub{deleteStubConn: newDeleteStubConn(), listErr: errors.New("list fail"), writeErr: errors.New("write fail")}
		skipTrk := &deleteErrStub{deleteStubConn: newDeleteStubConn(), skipOnly: true, skipReason: ""}
		skipTrk.liked = []Track{{Name: "Song A", EntityID: "ISRC1"}}

		h := newConvergeStubHost(map[string]any{
			"hub": hub, "mem": mem, "ro": roTrk, "err": errTrk, "skip": skipTrk,
		})
		ops := tracksConvergePlan(h).DeleteOps

		keys, _, err := ops.ListHubKeys(ctx, "hub")
		if err != nil || !keys["tracks:ISRC1"] {
			t.Fatalf("tracks ListHubKeys = (%v, %v)", keys, err)
		}
		snap, subj, err := ops.CaptureSnapshot(ctx, "hub", "", "tracks:ISRC1", "ISRC1")
		if err != nil || subj != "Song A" || len(snap) == 0 {
			t.Fatalf("tracks CaptureSnapshot = (%q, %d, %v)", subj, len(snap), err)
		}
		if missSnap, _, err := ops.CaptureSnapshot(ctx, "hub", "", "tracks:NOPE", "NOPE"); err != nil || missSnap != nil {
			t.Fatalf("tracks CaptureSnapshot miss = (%v, %v)", missSnap, err)
		}
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", "tracks:ISRC1", "ISRC1", ""); err != nil || !found {
			t.Fatalf("tracks FindSurvivingSource = (%v, %v)", found, err)
		}
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", "tracks:NOPE", "NOPE", "Missing"); err != nil || found {
			t.Fatalf("tracks FindSurvivingSource miss = (%v, %v)", found, err)
		}
		// DeleteOnMember: dry-run, already-gone, empty skip reason
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", EntityKey: "tracks:ISRC1", ItemKey: "ISRC1", DryRun: true}); err != nil || !res.WouldDelete {
			t.Fatalf("tracks dryRun = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", EntityKey: "tracks:NOPE", ItemKey: "NOPE"}); err != nil || !res.AlreadyGone {
			t.Fatalf("tracks alreadyGone = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "skip", EntityKey: "tracks:ISRC1", ItemKey: "ISRC1"}); err != nil || res.Status != shared.TombstoneMemberSkipped || res.SkippedReason == "" {
			t.Fatalf("tracks empty skip reason = (%+v, %v)", res, err)
		}
		// DeleteOnHub: live, already-gone, snapshot fallback, skipped error
		if _, err := ops.DeleteOnHub(ctx, "skip", "ISRC1", "tracks:ISRC1", "ISRC1", "", "", nil); err == nil || !strings.Contains(err.Error(), "cannot unlike track") {
			t.Fatalf("tracks DeleteOnHub skipped = %v", err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "tracks:NOPE", "NOPE", "", "", nil); err != nil || !alreadyGone {
			t.Fatalf("tracks DeleteOnHub alreadyGone = (%v, %v)", alreadyGone, err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "tracks:ISRC1", "ISRC1", "", "", nil); err != nil || alreadyGone || len(hub.liked) != 0 {
			t.Fatalf("tracks DeleteOnHub live = (%v, %v), rem=%d", alreadyGone, err, len(hub.liked))
		}
		// RestoreOnHub: missing error, from surviving member, from snapshot
		if _, err := ops.RestoreOnHub(ctx, "hub", "", "tracks:ISRC1", "ISRC1", "", "", nil); err == nil {
			t.Fatal("expected tracks RestoreOnHub missing error")
		}
		if stamps, err := ops.RestoreOnHub(ctx, "hub", "", "tracks:ISRC1", "ISRC1", "", "mem", nil); err != nil || len(stamps) != 1 || len(hub.liked) != 1 {
			t.Fatalf("tracks RestoreOnHub from member = (%+v, %v), len=%d", stamps, err, len(hub.liked))
		}
		hub.liked = nil
		if stamps, err := ops.RestoreOnHub(ctx, "hub", "", "tracks:ISRC1", "ISRC1", "", "", snap); err != nil || len(stamps) != 1 || len(hub.liked) != 1 {
			t.Fatalf("tracks RestoreOnHub from snapshot = (%+v, %v), len=%d", stamps, err, len(hub.liked))
		}
		if _, err := ops.RestoreOnHub(ctx, "err", "", "tracks:ISRC1", "ISRC1", "", "", snap); err == nil {
			t.Fatal("expected tracks RestoreOnHub write error")
		}
	})
}

type albumReadOnlyStub struct {
	albums []Album
}

func (s *albumReadOnlyStub) ListUserSavedAlbums(context.Context) ([]Album, bool, error) {
	return s.albums, false, nil
}

type artistReadOnlyStub struct {
	artists []Artist
}

func (s *artistReadOnlyStub) ListUserFollowedArtists(context.Context) ([]Artist, bool, error) {
	return s.artists, false, nil
}

// TestPlaylistsDeleteOps_DivergenceGuardsAndMemberRestore covers rename & reorder
// divergence conflict guards, hub empty mode, dry runs, and surviving-member restore.
func TestPlaylistsDeleteOps_DivergenceGuardsAndMemberRestore(t *testing.T) {
	ctx := context.Background()

	hub := newDeleteStubConn()
	hub.playlists["h1"] = &stubDeletePlaylist{id: "h1", name: "Road trip", tracks: []Track{
		{Name: "A", Sources: []TrackSource{{Service: "stub", ID: "tA"}}},
		{Name: "B", Sources: []TrackSource{{Service: "stub", ID: "tB"}}},
	}}
	hub.playlistOrder = []string{"h1"}

	renamedMem := newDeleteStubConn()
	renamedMem.playlists["m1"] = &stubDeletePlaylist{id: "m1", name: "Renamed trip", tracks: []Track{
		{Name: "A", Sources: []TrackSource{{Service: "renamed", ID: "tA"}}},
		{Name: "B", Sources: []TrackSource{{Service: "renamed", ID: "tB"}}},
	}}
	renamedMem.playlistOrder = []string{"m1"}

	reorderedMem := newDeleteStubConn()
	reorderedMem.playlists["m2"] = &stubDeletePlaylist{id: "m2", name: "Road trip", tracks: []Track{
		{Name: "B", Sources: []TrackSource{{Service: "reordered", ID: "tB"}}},
		{Name: "A", Sources: []TrackSource{{Service: "reordered", ID: "tA"}}},
	}}
	reorderedMem.playlistOrder = []string{"m2"}

	emptyHub := &emptyCapableDeleteStub{deleteStubConn: newDeleteStubConn()}
	emptyHub.playlists["eh1"] = &stubDeletePlaylist{id: "eh1", name: "Clear me", tracks: []Track{{Name: "X"}}}
	emptyHub.playlistOrder = []string{"eh1"}

	emptyOnly := &playlistEmptyOnlyStub{playlists: map[string]*stubDeletePlaylist{
		"e1": {id: "e1", name: "Road trip", tracks: []Track{{Name: "A"}}},
	}}
	noPlaylistSupport := &readOnlySaveStub{}

	h := newConvergeStubHost(map[string]any{
		"hub":         hub,
		"renamed":     renamedMem,
		"reordered":   reorderedMem,
		"emptyhub":    emptyHub,
		"emptyonly":   emptyOnly,
		"unsupported": noPlaylistSupport,
	})
	ops := playlistsConvergePlan(h).DeleteOps
	ek := CollectionEntityKey("playlists", "hub", "h1")

	// ListHubKeys populated
	keys, _, err := ops.ListHubKeys(ctx, "hub")
	if err != nil || !keys[ek] {
		t.Fatalf("playlists ListHubKeys = (%v, %v), want key %s", keys, err, ek)
	}

	// CaptureSnapshot empty ID -> nil; not-found playlist -> nil
	if snap, _, err := ops.CaptureSnapshot(ctx, "hub", "", "", ""); err != nil || snap != nil {
		t.Fatalf("CaptureSnapshot empty = (%v, %v)", snap, err)
	}
	if snap, _, err := ops.CaptureSnapshot(ctx, "hub", "missing-pl", "", ""); err != nil || snap != nil {
		t.Fatalf("CaptureSnapshot missing = (%v, %v), want (nil, nil)", snap, err)
	}

	// Rename divergence conflict prevents destructive delete
	res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "renamed", MemberID: "m1", ExternalID: "m1",
		Name: "Road trip", ItemCount: 2, DeleteMode: shared.TombstoneDeleteModeEntity,
	})
	if err != nil || res.Status != shared.TombstoneMemberConflicted || !strings.Contains(res.ConflictReason, "renamed") || len(renamedMem.playlists) != 1 {
		t.Fatalf("rename divergence = (%+v, %v), want conflicted and playlist untouched", res, err)
	}

	// Reorder divergence conflict via OrderMark prevents destructive delete
	origOrderMark := OrderWatermark([]string{"tA", "tB"})
	res, err = ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "reordered", MemberID: "m2", ExternalID: "m2",
		Name: "Road trip", ItemCount: 2, OrderMark: origOrderMark, DeleteMode: shared.TombstoneDeleteModeEntity,
	})
	if err != nil || res.Status != shared.TombstoneMemberConflicted || !strings.Contains(res.ConflictReason, "order changed") || len(reorderedMem.playlists) != 1 {
		t.Fatalf("reorder divergence = (%+v, %v), want conflicted and playlist untouched", res, err)
	}

	// Empty memberID -> AlreadyGone; missing playlist -> AlreadyGone; dry-run entity & empty; unsupported empty mode
	if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Hub: "hub", Member: "hub"}); err != nil || !res.AlreadyGone {
		t.Fatalf("empty memberID = (%+v, %v), want AlreadyGone", res, err)
	}
	if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Hub: "hub", Member: "hub", ExternalID: "missing-id"}); err != nil || !res.AlreadyGone {
		t.Fatalf("missing playlist = (%+v, %v), want AlreadyGone", res, err)
	}
	if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Hub: "hub", Member: "hub", ExternalID: "h1", Name: "Road trip", DryRun: true}); err != nil || !res.WouldDelete {
		t.Fatalf("entity dryRun = (%+v, %v), want WouldDelete", res, err)
	}
	if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Hub: "hub", Member: "emptyonly", ExternalID: "e1", Name: "Road trip", DeleteMode: shared.TombstoneDeleteModeEmptyList, DryRun: true}); err != nil || !res.WouldDelete {
		t.Fatalf("empty dryRun = (%+v, %v), want WouldDelete", res, err)
	}
	if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Hub: "hub", Member: "unsupported", ExternalID: "u1", Force: true, DeleteMode: shared.TombstoneDeleteModeEmptyList}); err != nil || res.Status != shared.TombstoneMemberSkipped {
		t.Fatalf("unsupported empty mode = (%+v, %v), want skipped", res, err)
	}

	// DeleteOnHub in TombstoneDeleteModeEmptyList clears tracks on hub without deleting playlist container
	emptyOps := playlistsConvergePlan(newConvergeStubHost(map[string]any{"emptyhub": emptyHub})).DeleteOps
	if alreadyGone, err := emptyOps.DeleteOnHub(ctx, "emptyhub", "", "", "", "", shared.TombstoneDeleteModeEmptyList, nil); err != nil || !alreadyGone {
		t.Fatalf("DeleteOnHub empty plID = (%v, %v), want true", alreadyGone, err)
	}
	if alreadyGone, err := emptyOps.DeleteOnHub(ctx, "emptyhub", "eh1", "", "", "", shared.TombstoneDeleteModeEmptyList, nil); err != nil || alreadyGone || len(emptyHub.playlists["eh1"].tracks) != 0 {
		t.Fatalf("DeleteOnHub empty mode = (%v, %v), tracks=%d", alreadyGone, err, len(emptyHub.playlists["eh1"].tracks))
	}

	// RestoreOnHub from surviving member (fromService != "") creates playlist on hub and strips track refs
	hub.playlists = map[string]*stubDeletePlaylist{}
	hub.playlistOrder = nil
	memEK := CollectionEntityKey("playlists", "renamed", "m1")
	stamps, err := ops.RestoreOnHub(ctx, "hub", "", memEK, "", "", "renamed", nil)
	if err != nil || len(stamps) != 1 || stamps[0].Name != "Renamed trip" || len(hub.playlists) != 1 {
		t.Fatalf("RestoreOnHub from surviving member = (%+v, %v), hub=%+v", stamps, err, hub.playlists)
	}
	// Second restore from surviving member deduplicates by hub name guard!
	stamps2, err := ops.RestoreOnHub(ctx, "hub", "", memEK, "", "", "renamed", nil)
	if err != nil || len(stamps2) != 1 || len(hub.playlists) != 1 {
		t.Fatalf("RestoreOnHub member dup guard = (%+v, %v), len=%d", stamps2, err, len(hub.playlists))
	}
	// Missing snapshot & member -> error
	if _, err := ops.RestoreOnHub(ctx, "hub", "missing", "", "", "", "", nil); err == nil {
		t.Fatal("expected RestoreOnHub missing error")
	}
}

// TestEventsAndContactsDeleteOps_ConflictsAndMemberRestore covers concurrent If-Match
// conflicts during DeleteOnHub, dry-run/unsupported member paths, and surviving-member restore.
func TestEventsAndContactsDeleteOps_ConflictsAndMemberRestore(t *testing.T) {
	ctx := context.Background()

	// --- Events ---
	t.Run("events conflicts and member restore", func(t *testing.T) {
		hub := newDeleteStubConn()
		hub.events = []CalendarEvent{{
			Title: "Standup", StartAt: "2026-06-01T10:00:00Z",
			Sources: []CalendarEventSource{{Service: "hub", ID: "eh1", Extra: map[string]any{"ical_uid": "u1", "etag": "e1"}}},
		}}
		mem := newDeleteStubConn()
		mem.events = []CalendarEvent{{
			Title: "Standup", StartAt: "2026-06-01T10:00:00Z",
			Sources: []CalendarEventSource{{Service: "mem", ID: "em1", Extra: map[string]any{"ical_uid": "u1", "etag": "em1"}}},
		}}
		cfHub := &deleteErrStub{deleteStubConn: hub, conflictDelete: true}
		roMem := &readOnlySaveStub{}

		h := newConvergeStubHost(map[string]any{"hub": cfHub, "mem": mem, "ro": roMem})
		ops := eventsConvergePlan(h, "events").DeleteOps

		ek := "events:ical:u1"
		// FindSurvivingSource (found + not found)
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", ek, "", "Standup"); err != nil || !found {
			t.Fatalf("events FindSurvivingSource = (%v, %v), want true", found, err)
		}
		if found, err := ops.FindSurvivingSource(ctx, "mem", "", "events:ical:nope", "", "Nope"); err != nil || found {
			t.Fatalf("events FindSurvivingSource miss = (%v, %v), want false", found, err)
		}
		// DeleteOnHub concurrent If-Match conflict returns error
		if _, err := ops.DeleteOnHub(ctx, "hub", "eh1", ek, "", "e0", "", nil); err == nil || !strings.Contains(err.Error(), "changed concurrently") {
			t.Fatalf("events DeleteOnHub conflict = %v", err)
		}
		// DeleteOnHub already-gone when missing & no sourceID
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "events:ical:missing", "", "", "", nil); err != nil || !alreadyGone {
			t.Fatalf("events DeleteOnHub alreadyGone = (%v, %v)", alreadyGone, err)
		}
		// DeleteOnMember unsupported, dry-run, already-gone, skipped
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "ro", ExternalID: "x"}); err != nil || res.Status != shared.TombstoneMemberSkipped {
			t.Fatalf("events readonly DeleteOnMember = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", ExternalID: "em1", EntityKey: ek, ETag: "em1", DryRun: true}); err != nil || !res.WouldDelete {
			t.Fatalf("events dryRun = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", ExternalID: "gone", EntityKey: "events:ical:missing"}); err != nil || !res.AlreadyGone {
			t.Fatalf("events alreadyGone = (%+v, %v)", res, err)
		}

		// RestoreOnHub from surviving member
		hub.events = nil
		stamps, err := ops.RestoreOnHub(ctx, "hub", "eh1", ek, "", "Standup", "mem", nil)
		if err != nil || len(stamps) != 1 || len(hub.events) != 1 {
			t.Fatalf("events RestoreOnHub from member = (%+v, %v), len=%d", stamps, err, len(hub.events))
		}
		if _, err := ops.RestoreOnHub(ctx, "hub", "", "events:ical:none", "", "None", "", nil); err == nil {
			t.Fatal("expected events RestoreOnHub missing error")
		}
	})

	// --- Contacts ---
	t.Run("contacts conflicts and member restore", func(t *testing.T) {
		hub := newDeleteStubConn()
		hub.contacts = []Contact{{
			Name: "Ada", Emails: []string{"ada@example.com"}, Extra: map[string]any{"uid": "u1"},
			Sources: []ContactSource{{Service: "hub", ID: "ch1", Extra: map[string]any{"etag": "e1"}}},
		}}
		mem := newDeleteStubConn()
		mem.contacts = []Contact{{
			Name: "Ada", Emails: []string{"ada@example.com"}, Extra: map[string]any{"uid": "u1"},
			Sources: []ContactSource{{Service: "mem", ID: "cm1", Extra: map[string]any{"etag": "em1"}}},
		}}
		cfHub := &deleteErrStub{deleteStubConn: hub, conflictDelete: true}
		roMem := &readOnlySaveStub{}

		h := newConvergeStubHost(map[string]any{"hub": cfHub, "mem": mem, "ro": roMem})
		ops := contactsConvergePlan(h, "contacts").DeleteOps

		ek := "contacts:uid:u1"
		if _, err := ops.DeleteOnHub(ctx, "hub", "ch1", ek, "", "e0", "", nil); err == nil || !strings.Contains(err.Error(), "changed concurrently") {
			t.Fatalf("contacts DeleteOnHub conflict = %v", err)
		}
		if alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "", "contacts:uid:missing", "", "", "", nil); err != nil || !alreadyGone {
			t.Fatalf("contacts DeleteOnHub alreadyGone = (%v, %v)", alreadyGone, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "ro", ExternalID: "x"}); err != nil || res.Status != shared.TombstoneMemberSkipped {
			t.Fatalf("contacts readonly DeleteOnMember = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", ExternalID: "cm1", EntityKey: ek, ETag: "em1", DryRun: true}); err != nil || !res.WouldDelete {
			t.Fatalf("contacts dryRun = (%+v, %v)", res, err)
		}
		if res, err := ops.DeleteOnMember(ctx, DeleteMemberInput{Member: "mem", ExternalID: "gone", EntityKey: "contacts:uid:missing"}); err != nil || !res.AlreadyGone {
			t.Fatalf("contacts alreadyGone = (%+v, %v)", res, err)
		}

		// RestoreOnHub from surviving member
		hub.contacts = nil
		stamps, err := ops.RestoreOnHub(ctx, "hub", "ch1", ek, "", "Ada", "mem", nil)
		if err != nil || len(stamps) != 1 || len(hub.contacts) != 1 {
			t.Fatalf("contacts RestoreOnHub from member = (%+v, %v), len=%d", stamps, err, len(hub.contacts))
		}
		if _, err := ops.RestoreOnHub(ctx, "hub", "", "contacts:uid:none", "", "None", "", nil); err == nil {
			t.Fatal("expected contacts RestoreOnHub missing error")
		}
	})
}

type emptyCapableDeleteStub struct {
	*deleteStubConn
}

func (s *emptyCapableDeleteStub) EmptyPlaylist(_ context.Context, playlistID string) (int, bool, error) {
	pl := s.playlists[playlistID]
	if pl == nil {
		return 0, true, nil
	}
	n := len(pl.tracks)
	pl.tracks = nil
	return n, false, nil
}
