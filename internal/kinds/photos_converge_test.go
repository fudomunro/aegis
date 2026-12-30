package kinds

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/shared"
)

type photoPlanStub struct {
	photos        []Photo
	truncated     bool
	bytesByID     map[string][]byte
	fetchErr      error
	unauthFetch   bool
	placeErr      error
	placedReqs    []PhotoWriteRequest
	deletedRefs   []DeleteEntityRef
	deleteErr     error
	restoredIDs   []string
	restoredCount int
	restoreErr    error
	metaByID      map[string]Photo
}

func (s *photoPlanStub) ListUserPhotos(context.Context) ([]Photo, bool, error) {
	return append([]Photo(nil), s.photos...), s.truncated, nil
}

func (s *photoPlanStub) GetPhotoMeta(_ context.Context, id string) (Photo, bool, error) {
	if s.metaByID == nil {
		return Photo{}, false, nil
	}
	p, ok := s.metaByID[id]
	return p, ok, nil
}

func (s *photoPlanStub) FetchPhotoBytes(_ context.Context, id string) ([]byte, string, error) {
	if s.unauthFetch {
		return nil, "", ErrUnauthorized
	}
	if s.fetchErr != nil {
		return nil, "", s.fetchErr
	}
	b, ok := s.bytesByID[id]
	if !ok {
		return nil, "", nil
	}
	return b, "image/jpeg", nil
}

func (s *photoPlanStub) PlacePhotos(_ context.Context, reqs []PhotoWriteRequest) (PlacePhotosResult, error) {
	if s.placeErr != nil {
		return PlacePhotosResult{}, s.placeErr
	}
	var res PlacePhotosResult
	for _, req := range reqs {
		// Record copy of request without retaining backing bytes.
		cp := req
		cp.Bytes = append([]byte(nil), req.Bytes...)
		s.placedReqs = append(s.placedReqs, cp)
		id := "placed-" + req.SourceID
		etag := "etag-1"
		found := false
		for _, existing := range s.photos {
			if sid := PhotoServiceLocalID(existing, "member"); sid == id || PhotoItemKey(existing) == PhotoItemKey(req.Photo) {
				found = true
				break
			}
		}
		if !found {
			p := req.Photo
			p.Sources = []PhotoSource{{
				Service: "member",
				ID:      id,
				Extra: map[string]any{
					"etag":               etag,
					"content_hash":       "h-" + id,
					"content_hash_algo":  "sha1",
				},
			}}
			s.photos = append(s.photos, p)
			s.bytesByID[id] = req.Bytes
			res.Copied++
		}
		res.Placed = append(res.Placed, PlaceRecord{
			Name:       photoDisplayName(req.Photo),
			ExternalID: id,
			ETag:       etag,
			MatchedBy:  PhotoMatchContentHash,
			EntityName: PhotoItemKey(req.Photo),
		})
	}
	return res, nil
}

func (s *photoPlanStub) DeletePhotos(_ context.Context, refs []DeleteEntityRef) (DeleteEntitiesResult, error) {
	s.deletedRefs = append(s.deletedRefs, refs...)
	if s.deleteErr != nil {
		return DeleteEntitiesResult{}, s.deleteErr
	}
	var res DeleteEntitiesResult
	for _, ref := range refs {
		next := s.photos[:0]
		found := false
		for _, p := range s.photos {
			if PhotoServiceLocalID(p, "hub") == ref.ID || PhotoServiceLocalID(p, "member") == ref.ID {
				found = true
				continue
			}
			next = append(next, p)
		}
		s.photos = next
		if !found {
			res.AlreadyGone++
		} else {
			res.Deleted++
		}
	}
	return res, nil
}

func (s *photoPlanStub) RestoreDeletedPhotos(_ context.Context, ids []string) (int, error) {
	s.restoredIDs = append(s.restoredIDs, ids...)
	if s.restoreErr != nil {
		return 0, s.restoreErr
	}
	return s.restoredCount, nil
}

// pagedPhotoStub embeds photoPlanStub and adds PhotoPageProvider.
type pagedPhotoStub struct{ photoPlanStub }

func (s *pagedPhotoStub) ListUserPhotosPage(_ context.Context, cursor string, limit int) (PhotoPage, error) {
	all := s.photos
	if cursor == "1" {
		return PhotoPage{Photos: append([]Photo(nil), all[:1]...), Total: len(all), Next: "2"}, nil
	}
	if cursor == "2" && len(all) > 1 {
		return PhotoPage{Photos: append([]Photo(nil), all[1:]...), Total: len(all), Next: ""}, nil
	}
	if len(all) <= 1 {
		return PhotoPage{Photos: append([]Photo(nil), all...), Total: len(all)}, nil
	}
	end := limit
	if end > len(all) {
		end = len(all)
	}
	return PhotoPage{Photos: append([]Photo(nil), all[:end]...), Total: len(all), Next: "2"}, nil
}

// listOnlyPhotoStub embeds photoPlanStub (does NOT implement PhotoPageProvider).
type listOnlyPhotoStub struct{ photoPlanStub }

func TestPhotosConvergePlan_LoadReadFilterPlaceClassifyExtras(t *testing.T) {
	p1 := Photo{
		TakenAt:  "2024-05-01T10:00:00Z",
		Width:    1000,
		Height:   800,
		Filename: "one.jpg",
		EntityID: "sha1:hash1",
		Sources:  []PhotoSource{{Service: "hub", ID: "h1", Canonical: true, Extra: map[string]any{"content_hash": "hash1", "etag": "e1"}}},
	}
	p2 := Photo{
		TakenAt:  "2024-05-02T11:00:00Z",
		Width:    1200,
		Height:   900,
		Filename: "two.jpg",
		EntityID: "sha1:hash2",
		Sources:  []PhotoSource{{Service: "hub", ID: "h2", Canonical: true, Extra: map[string]any{"content_hash": "hash2", "etag": "e2"}}},
	}
	p3 := Photo{
		TakenAt:  "2024-05-03T12:00:00Z",
		Width:    1200,
		Height:   900,
		Filename: "three.jpg",
		Sources:  []PhotoSource{{Service: "hub", ID: "h3", Canonical: true}},
	}
	pMemberExtra := Photo{
		TakenAt:  "2024-05-04T13:00:00Z",
		Width:    800,
		Height:   600,
		Filename: "member-only.jpg",
		Sources:  []PhotoSource{{Service: "member", ID: "m-extra", Extra: map[string]any{"etag": "em1"}}},
	}

	hub := &pagedPhotoStub{photoPlanStub{
		photos: []Photo{p1, p2, p3},
		bytesByID: map[string][]byte{
			"h1": []byte("BYTES1"),
			"h2": []byte("BYTES2"),
			// h3 intentionally missing bytes -> skip
		},
	}}
	member := &listOnlyPhotoStub{photoPlanStub{
		photos:    []Photo{p1, pMemberExtra},
		bytesByID: map[string][]byte{"m-extra": []byte("EXTRABYTES")},
	}}

	// Clean service-local refs on member copy of p1.
	member.photos[0].Sources = []PhotoSource{{Service: "member", ID: "m1", Extra: map[string]any{"content_hash": "hash1", "etag": "e1"}}}

	h := newConvergeStubHost(map[string]any{"hub": hub, "member": member})
	plan := photosConvergePlan(h)
	ctx := context.Background()

	if !plan.TargetReady(member) {
		t.Fatal("member implementing PhotoProvider must be TargetReady")
	}

	// LoadMember
	st, err := plan.LoadMember(ctx, "member", "")
	if err != nil || st.Count != 2 || st.Truncated {
		t.Fatalf("LoadMember = (%+v, %v), want count=2", st, err)
	}

	// ReadSource (paged)
	pg1, err := plan.ReadSource(ctx, "hub", "", "", 1)
	if err != nil || pg1.Items.Len() != 1 || pg1.Next != "2" {
		t.Fatalf("ReadSource page 1 = (%+v, %v)", pg1, err)
	}
	pg2, err := plan.ReadSource(ctx, "hub", "", pg1.Next, 10)
	if err != nil || pg2.Items.Len() != 2 || pg2.Next != "" {
		t.Fatalf("ReadSource page 2 = (%+v, %v)", pg2, err)
	}

	// ReadSource (non-paged source)
	hList := newConvergeStubHost(map[string]any{"hub": &listOnlyPhotoStub{photoPlanStub{photos: []Photo{p1}, truncated: true}}})
	pgList, err := photosConvergePlan(hList).ReadSource(ctx, "hub", "", "", 10)
	if err != nil || pgList.Items.Len() != 1 || !pgList.Truncated {
		t.Fatalf("ReadSource list-only = (%+v, %v)", pgList, err)
	}
	// Non-paged source with non-empty cursor returns empty page.
	pgDone, err := photosConvergePlan(hList).ReadSource(ctx, "hub", "", "next", 10)
	if err != nil || pgDone.Items.Len() != 0 {
		t.Fatalf("ReadSource exhausted = (%+v, %v)", pgDone, err)
	}

	// FilterHeld drops p1 (already held on member by hash1).
	allItems := batchOf([]Photo{p1, p2, p3})
	kept, held := plan.FilterHeld(st, allItems)
	if held != 1 || kept.Len() != 2 {
		t.Fatalf("FilterHeld = (kept=%d, held=%d), want (2, 1)", kept.Len(), held)
	}

	// Place transfers p2 ephemerally and skips p3 (no bytes available on source).
	res, err := plan.Place(ctx, "member", "", "", kept)
	if err != nil {
		t.Fatalf("Place: %v", err)
	}
	if res.Copied != 1 || len(res.Placed) != 1 || len(res.Skips) != 1 {
		t.Fatalf("Place result = %+v, want copied=1 placed=1 skip=1", res)
	}
	if string(member.placedReqs[0].Bytes) != "BYTES2" {
		t.Fatalf("uploaded bytes = %q, want BYTES2", member.placedReqs[0].Bytes)
	}

	// Empty batch place is a no-op.
	if emptyRes, err := plan.Place(ctx, "member", "", "", batchOf([]Photo{})); err != nil || emptyRes.Copied != 0 {
		t.Fatalf("empty Place = (%+v, %v)", emptyRes, err)
	}

	// Place with existing target ref fast-path (no byte download).
	pWithMemberRef := p1
	pWithMemberRef.Sources = append([]PhotoSource(nil), p1.Sources...)
	pWithMemberRef.Sources = append(pWithMemberRef.Sources, PhotoSource{Service: "member", ID: "m1", Extra: map[string]any{"etag": "e1"}})
	refRes, err := plan.Place(ctx, "member", "", "", batchOf([]Photo{pWithMemberRef}))
	if err != nil || refRes.Copied != 0 || len(refRes.Placed) != 1 || refRes.Placed[0].MatchedBy != PhotoMatchRef {
		t.Fatalf("ref fast-path Place = (%+v, %v)", refRes, err)
	}

	// Place when source is unauthorized propagates ErrUnauthorized.
	hub.unauthFetch = true
	if _, err := plan.Place(ctx, "member", "", "", batchOf([]Photo{p2})); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth Place err = %v, want ErrUnauthorized", err)
	}
	hub.unauthFetch = false

	// Classify dry-run: matched (p1), created (p3, not yet on member), conflicting (vanished ref).
	vanished := Photo{
		TakenAt:  "2024-05-09T10:00:00Z",
		Filename: "vanished.jpg",
		Sources:  []PhotoSource{{Service: "member", ID: "gone-id"}},
	}
	rep, err := plan.Classify(ctx, "member", batchOf([]Photo{p1, p3, vanished}))
	if err != nil || rep.Matched != 1 || rep.Created != 1 || rep.Conflicting != 1 {
		t.Fatalf("Classify = (%+v, %v), want matched=1 created=1 conflicting=1", rep, err)
	}

	// MemberExtras detects m-extra and adopts it onto hub ephemerally.
	count, adopt, err := plan.MemberExtras(ctx, "hub", "member", "", "")
	if err != nil || count != 1 {
		t.Fatalf("MemberExtras = (%d, %v)", count, err)
	}
	if err := adopt(ctx); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if len(hub.placedReqs) != 1 || string(hub.placedReqs[0].Bytes) != "EXTRABYTES" {
		t.Fatalf("adopted onto hub = %+v", hub.placedReqs)
	}
}

func TestPhotosDeleteOps_SnapshotDivergenceDeleteAndRestore(t *testing.T) {
	hubPhoto := Photo{
		TakenAt:  "2024-05-01T10:00:00Z",
		Width:    2000,
		Height:   1500,
		Filename: "harbor.jpg",
		Caption:  "Harbor sunset",
		EntityID: "sha1:harbor1",
		Sources: []PhotoSource{{
			Service:      "hub",
			ID:           "h1",
			Canonical:    true,
			BlobURL:      "https://ephemeral.invalid/h1",
			ThumbnailURL: "https://ephemeral.invalid/h1-thumb",
			Extra:        map[string]any{"content_hash": "harbor1", "etag": "etag-hub-1"},
		}},
	}
	memberPhoto := Photo{
		TakenAt:  "2024-05-01T10:00:00Z",
		Width:    2000,
		Height:   1500,
		Filename: "harbor.jpg",
		Caption:  "Harbor sunset",
		EntityID: "sha1:harbor1",
		Sources: []PhotoSource{{
			Service: "member",
			ID:      "m1",
			Extra:   map[string]any{"content_hash": "harbor1", "etag": "etag-mem-1"},
		}},
	}

	hub := &photoPlanStub{
		photos:        []Photo{hubPhoto},
		bytesByID:     map[string][]byte{"h1": []byte("HARBORBYTES")},
		restoredCount: 1,
	}
	member := &photoPlanStub{
		photos:    []Photo{memberPhoto},
		bytesByID: map[string][]byte{"m1": []byte("HARBORBYTES")},
	}
	h := newConvergeStubHost(map[string]any{"hub": hub, "member": member})
	ops := photosConvergePlan(h).DeleteOps
	if ops == nil || !ops.Semantics.Supported || !ops.Semantics.DivergenceGuard {
		t.Fatalf("DeleteOps semantics = %+v", ops)
	}
	ctx := context.Background()

	// ListHubKeys
	keys, trunc, err := ops.ListHubKeys(ctx, "hub")
	if err != nil || trunc || !keys["photos:harbor.jpg"] || !keys["photos:hub:h1"] {
		t.Fatalf("ListHubKeys = (%v, %v, %v)", keys, trunc, err)
	}

	// CaptureSnapshot strips ephemeral URLs and carries metadata only.
	snap, subj, err := ops.CaptureSnapshot(ctx, "hub", "h1", "photos:hub:h1", "h1")
	if err != nil || subj != "harbor.jpg" {
		t.Fatalf("CaptureSnapshot = (%s, %q, %v)", snap, subj, err)
	}
	if strings.Contains(string(snap), "ephemeral.invalid") {
		t.Fatalf("snapshot must strip ephemeral URLs: %s", snap)
	}

	// FindSurvivingSource
	found, err := ops.FindSurvivingSource(ctx, "member", "m1", "photos:harbor.jpg", "", "harbor.jpg")
	if err != nil || !found {
		t.Fatalf("FindSurvivingSource = (%v, %v)", found, err)
	}

	// DeleteOnMember detects etag divergence when member changed.
	memChanged := memberPhoto
	memChanged.Sources = []PhotoSource{{Service: "member", ID: "m1", Extra: map[string]any{"etag": "etag-mem-EDITED"}}}
	member.photos = []Photo{memChanged}
	divRes, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "member", ExternalID: "m1", EntityKey: "photos:harbor.jpg", ETag: "etag-mem-1", Subject: "harbor.jpg",
	})
	if err != nil || divRes.Status != shared.TombstoneMemberConflicted {
		t.Fatalf("DeleteOnMember diverged = (%+v, %v), want conflicted", divRes, err)
	}

	// DeleteOnMember dry run does not mutate member.
	member.photos = []Photo{memberPhoto}
	dryRes, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "member", ExternalID: "m1", EntityKey: "photos:harbor.jpg", ETag: "etag-mem-1", DryRun: true,
	})
	if err != nil || !dryRes.WouldDelete || len(member.photos) != 1 {
		t.Fatalf("DeleteOnMember dryRun = (%+v, %v)", dryRes, err)
	}

	// DeleteOnMember succeeds when etag matches.
	delRes, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "member", ExternalID: "m1", EntityKey: "photos:harbor.jpg", ETag: "etag-mem-1", Subject: "harbor.jpg",
	})
	if err != nil || delRes.Status != shared.TombstoneMemberDeleted || len(member.photos) != 0 {
		t.Fatalf("DeleteOnMember = (%+v, %v), remaining=%d", delRes, err, len(member.photos))
	}

	// DeleteOnMember with Force bypasses stale etag guard.
	member.photos = []Photo{memChanged}
	forceRes, err := ops.DeleteOnMember(ctx, DeleteMemberInput{
		Hub: "hub", Member: "member", ExternalID: "m1", ETag: "etag-old", Force: true,
	})
	if err != nil || forceRes.Status != shared.TombstoneMemberDeleted || len(member.photos) != 0 {
		t.Fatalf("DeleteOnMember force = (%+v, %v)", forceRes, err)
	}

	// RestoreOnHub from surviving member.
	hub.photos = nil
	stamps, err := ops.RestoreOnHub(ctx, "hub", "h1", "photos:harbor.jpg", "", "harbor.jpg", "member", nil)
	// Member no longer has harbor.jpg, so put it back and retry.
	if err == nil {
		t.Fatalf("expected error when photo absent on member, got %v", stamps)
	}
	member.photos = []Photo{memberPhoto}
	stamps, err = ops.RestoreOnHub(ctx, "hub", "h1", "photos:harbor.jpg", "", "harbor.jpg", "member", nil)
	if err != nil || len(stamps) != 1 || stamps[0].Service != "hub" {
		t.Fatalf("RestoreOnHub fromService = (%+v, %v)", stamps, err)
	}

	// RestoreOnHub via hub's native trash restore (when no fromService and snapshot present).
	hub.photos = nil
	trashStamps, err := ops.RestoreOnHub(ctx, "hub", "h1", "photos:harbor.jpg", "", "harbor.jpg", "", snap)
	if err != nil || len(trashStamps) != 1 || len(hub.restoredIDs) != 1 || hub.restoredIDs[0] != "h1" {
		t.Fatalf("RestoreOnHub trash = (%+v, %v, restored=%v)", trashStamps, err, hub.restoredIDs)
	}

	// RestoreOnHub auto-discovers surviving connected service when not in trash.
	hub.restoredCount = 0
	hub.photos = nil
	member.photos = []Photo{memberPhoto}
	autoStamps, err := ops.RestoreOnHub(ctx, "hub", "", "photos:harbor.jpg", "", "harbor.jpg", "", snap)
	if err != nil || len(autoStamps) != 1 {
		t.Fatalf("RestoreOnHub auto surviving = (%+v, %v)", autoStamps, err)
	}

	// DeleteOnHub deletes on hub.
	hub.photos = []Photo{hubPhoto}
	alreadyGone, err := ops.DeleteOnHub(ctx, "hub", "h1", "photos:hub:h1", "h1", "etag-hub-1", "entity", snap)
	if err != nil || alreadyGone || len(hub.photos) != 0 {
		t.Fatalf("DeleteOnHub = (%v, %v, remaining=%d)", alreadyGone, err, len(hub.photos))
	}

	// RestoreOnHub errors cleanly when no bytes exist anywhere.
	member.photos = nil
	hub.restoredCount = 0
	hub.photos = nil
	if _, err := ops.RestoreOnHub(ctx, "hub", "", "photos:missing.jpg", "", "missing.jpg", "", nil); err == nil {
		t.Fatal("expected error when no photo bytes available to restore")
	}
}

func TestPhotosConvergePlan_TruncatedMemberFlaggedAndUnsupportedSkipped(t *testing.T) {
	p := Photo{
		TakenAt:  "2024-05-01T10:00:00Z",
		Filename: "a.jpg",
		Sources:  []PhotoSource{{Service: "hub", ID: "h1"}},
	}
	hub := &listOnlyPhotoStub{photoPlanStub{photos: []Photo{p}, bytesByID: map[string][]byte{"h1": []byte("IMG")}}}
	member := &listOnlyPhotoStub{photoPlanStub{photos: []Photo{{TakenAt: "2024-05-02T10:00:00Z", Sources: []PhotoSource{{Service: "member", ID: "m1"}}}}, truncated: true}}
	plan := photosConvergePlan(newConvergeStubHost(map[string]any{"hub": hub, "member": member}))

	st, err := plan.LoadMember(context.Background(), "member", "")
	if err != nil || !st.Truncated {
		t.Fatalf("LoadMember truncated = (%+v, %v)", st, err)
	}
	// DeleteOnMember on a read-only member (no PhotoDeleteProvider) skips cleanly.
	roPlan := photosConvergePlan(newConvergeStubHost(map[string]any{"hub": hub, "ro": struct{ PhotoProvider }{}}))
	delRes, err := roPlan.DeleteOps.DeleteOnMember(context.Background(), DeleteMemberInput{Member: "ro", ExternalID: "x"})
	if err != nil || delRes.Status != shared.TombstoneMemberSkipped {
		t.Fatalf("DeleteOnMember ro = (%+v, %v)", delRes, err)
	}
	// Snapshot JSON round-trip contains no binary bytes.
	raw, _ := json.Marshal(sanitizePhotoForSnapshot(p))
	if strings.Contains(string(raw), "bytes") {
		t.Fatalf("snapshot json should not contain bytes: %s", raw)
	}
}

func TestPhotosConvergeAndDeleteHelpers_EdgeCases(t *testing.T) {
	// photoDisplayName fallbacks.
	if got := photoDisplayName(Photo{Filename: "f.jpg"}); got != "f.jpg" {
		t.Fatalf("display filename = %q", got)
	}
	if got := photoDisplayName(Photo{Caption: "cap"}); got != "cap" {
		t.Fatalf("display caption = %q", got)
	}
	if got := photoDisplayName(Photo{TakenAt: "2024-01-01T00:00:00Z"}); got != "2024-01-01T00:00:00Z" {
		t.Fatalf("display taken = %q", got)
	}
	if got := photoDisplayName(Photo{Sources: []PhotoSource{{Service: "s", ID: "1"}}}); got != "src:s:1" {
		t.Fatalf("display itemKey = %q", got)
	}
	if got := photoDisplayName(Photo{}); got != "photo" {
		t.Fatalf("display fallback = %q", got)
	}

	// photoRefETag precedence: etag -> updated_at -> content_hash -> checksum.
	if got := photoRefETag(Photo{Sources: []PhotoSource{{Service: "s", Extra: map[string]any{"updated_at": "u1"}}}}, "s"); got != "u1" {
		t.Fatalf("etag updated_at = %q", got)
	}
	if got := photoRefETag(Photo{Sources: []PhotoSource{{Service: "s", Extra: map[string]any{"content_hash": "ABC"}}}}, "s"); got != "abc" {
		t.Fatalf("etag content_hash = %q", got)
	}
	if got := photoRefETag(Photo{Sources: []PhotoSource{{Service: "s", Extra: map[string]any{"checksum": "DEF"}}}}, "s"); got != "def" {
		t.Fatalf("etag checksum = %q", got)
	}

	// matchPhotoForDelete by caption, itemKey, and CollectionEntityKey.
	p := Photo{
		Filename: "dock.jpg",
		Caption:  "Morning dock",
		TakenAt:  "2024-05-01T08:00:00Z",
		EntityID: "sha1:dock1",
		Sources:  []PhotoSource{{Service: "hub", ID: "h-dock"}},
	}
	list := []Photo{p}
	if _, ok := matchPhotoForDelete(list, "hub", "", CollectionEntityKey("photos", "hub", "h-dock"), "", ""); !ok {
		t.Fatal("should match by CollectionEntityKey")
	}
	if _, ok := matchPhotoForDelete(list, "hub", "", "", "sha1:dock1", ""); !ok {
		t.Fatal("should match by itemKey")
	}
	if _, ok := matchPhotoForDelete(list, "hub", "", "", "", "Morning dock"); !ok {
		t.Fatal("should match by caption")
	}

	// sanitizePhotoForSnapshot strips Extra byte keys and ephemeral URLs.
	pWithBytes := Photo{
		Filename: "x.jpg",
		Extra:    map[string]any{"bytes": "secret", "data": "secret", "blob_bytes": "secret", "camera_make": "Canon"},
		Sources:  []PhotoSource{{Service: "hub", ID: "1", BlobURL: "https://x", ThumbnailURL: "https://y"}},
	}
	san := sanitizePhotoForSnapshot(pWithBytes)
	if san.Sources[0].BlobURL != "" || san.Extra["bytes"] != nil || san.Extra["data"] != nil || san.Extra["camera_make"] != "Canon" {
		t.Fatalf("sanitizePhotoForSnapshot = %+v", san)
	}

	// DeleteOnHub when already gone (empty hub) or conflicting on hub.
	hub := &listOnlyPhotoStub{photoPlanStub{photos: nil}}
	plan := photosConvergePlan(newConvergeStubHost(map[string]any{"hub": hub}))
	alreadyGone, err := plan.DeleteOps.DeleteOnHub(context.Background(), "hub", "", "photos:missing", "", "", "entity", nil)
	if err != nil || !alreadyGone {
		t.Fatalf("DeleteOnHub already gone = (%v, %v)", alreadyGone, err)
	}
	// RestoreOnHub when already present on hub returns existing stamp without duplicate upload.
	hub.photos = []Photo{p}
	stamps, err := plan.DeleteOps.RestoreOnHub(context.Background(), "hub", "h-dock", "photos:hub:h-dock", "", "dock.jpg", "", nil)
	if err != nil || len(stamps) != 1 || stamps[0].ExternalID != "h-dock" {
		t.Fatalf("RestoreOnHub existing = (%+v, %v)", stamps, err)
	}

	// MemberExtras adopt error when member cannot supply bytes.
	memNoBytes := &listOnlyPhotoStub{photoPlanStub{photos: []Photo{{Filename: "only.jpg", TakenAt: "2024-05-09T00:00:00Z", Sources: []PhotoSource{{Service: "member", ID: "m-nobytes"}}}}}}
	hubWithP := &listOnlyPhotoStub{photoPlanStub{photos: []Photo{p}, bytesByID: map[string][]byte{"h-dock": []byte("X")}}}
	plan2 := photosConvergePlan(newConvergeStubHost(map[string]any{"hub": hubWithP, "member": memNoBytes}))
	count, adopt, err := plan2.MemberExtras(context.Background(), "hub", "member", "", "")
	if err != nil || count != 1 {
		t.Fatalf("MemberExtras = (%d, %v)", count, err)
	}
	if err := adopt(context.Background()); err == nil {
		t.Fatal("adopt should error when member has no bytes to stream")
	}
}
