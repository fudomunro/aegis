package kinds

import (
	"strings"
	"testing"
)

func TestPhotosMatchLadder_TwoTierAndGuards(t *testing.T) {
	immich := Photo{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    4032,
		Height:   3024,
		Filename: "IMG_0001.jpg",
		EntityID: "sha1:abcdef123456",
		Extra:    map[string]any{"camera_make": "Apple", "camera_model": "iPhone 15"},
	}
	googleNoHash := Photo{
		TakenAt:  "2024-07-04T18:30:00.500Z",
		Width:    4032,
		Height:   3024,
		Filename: "VACATION_01.jpg",
		Extra:    map[string]any{"camera_make": "Apple", "camera_model": "iPhone 15"},
	}
	sameHashDiffTime := Photo{
		TakenAt:  "2024-07-04T20:00:00Z",
		Width:    100,
		Height:   80,
		Filename: "copy.jpg",
		Extra:    map[string]any{"content_hash": "ABCDEF123456"},
	}
	distinctHashSameTime := Photo{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    4032,
		Height:   3024,
		Filename: "IMG_0001.jpg",
		EntityID: "sha1:999999999999",
	}
	sha256SameTime := Photo{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    4032,
		Height:   3024,
		Filename: "shared.jpg",
		EntityID: "sha256:0123456789abcdef",
	}
	diffDims := Photo{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    1920,
		Height:   1080,
		Filename: "IMG_0001.jpg",
	}
	diffCameraSameTime := Photo{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    4032,
		Height:   3024,
		Filename: "IMG_0001.jpg",
		Extra:    map[string]any{"camera_make": "Canon", "camera_model": "EOS R5"},
	}
	noMetaA := Photo{Filename: "IMG_0001.jpg"}
	noMetaB := Photo{Filename: "IMG_0001.jpg"}

	// Exact content hash (case-insensitive, sha1 vs untagged compatible).
	if ok, how := PhotosMatch(immich, sameHashDiffTime); !ok || how != PhotoMatchContentHash {
		t.Fatalf("same hash = (%v, %q), want (true, %q)", ok, how, PhotoMatchContentHash)
	}
	// Asymmetric: one side has content hash, other side has only capture metadata.
	if ok, how := PhotosMatch(immich, googleNoHash); !ok || how != PhotoMatchCaptureMeta {
		t.Fatalf("asymmetric hash + capture meta = (%v, %q), want (true, %q)", ok, how, PhotoMatchCaptureMeta)
	}
	// Distinct compatible hashes must NEVER merge even when capture metadata matches.
	if ok, _ := PhotosMatch(immich, distinctHashSameTime); ok {
		t.Fatal("distinct compatible content hashes must never match")
	}
	// Incompatible hash algorithms (sha1 vs sha256) fall through to capture metadata.
	if ok, how := PhotosMatch(immich, sha256SameTime); !ok || how != PhotoMatchCaptureMeta {
		t.Fatalf("incompatible hash algos with same capture meta = (%v, %q), want (true, %q)", ok, how, PhotoMatchCaptureMeta)
	}
	// Different dimensions never match on capture metadata.
	if ok, _ := PhotosMatch(googleNoHash, diffDims); ok {
		t.Fatal("different dimensions must not match")
	}
	// Conflicting declared camera make/model blocks capture-metadata match.
	if ok, _ := PhotosMatch(googleNoHash, diffCameraSameTime); ok {
		t.Fatal("conflicting camera make/model must not match")
	}
	// Filename alone never matches.
	if ok, _ := PhotosMatch(noMetaA, noMetaB); ok {
		t.Fatal("filename alone must never match")
	}
	// Requiring dimensions rejects 0x0 photos on capture metadata.
	pol := DefaultPhotoMatchPolicy()
	pol.RequireDimensionsOnCaptureMeta = true
	strictLadder := NewPhotoMatchLadderWithPolicy(pol)
	a0 := Photo{TakenAt: "2024-07-04T18:30:00Z"}
	b0 := Photo{TakenAt: "2024-07-04T18:30:00Z"}
	if ok, _ := PhotosMatchWith(strictLadder, a0, b0); ok {
		t.Fatal("strict dimension policy should reject 0x0 capture metadata")
	}
	if ok, how := PhotosMatchWith(strictLadder, googleNoHash, immich); !ok || how != PhotoMatchCaptureMeta {
		t.Fatalf("strict ladder with valid dims = (%v, %q)", ok, how)
	}
}

func TestPhotoMatchLadder_ExtensibleCustomRulesAndHygieneSignals(t *testing.T) {
	// Perceptual hash + provider duplicate ID + arbitrary custom rule extension.
	phashA := Photo{Sources: []PhotoSource{{Service: "immich", ID: "a1", Extra: map[string]any{"phash": "ff00ff00"}}}}
	phashB := Photo{Sources: []PhotoSource{{Service: "immich", ID: "a2", Extra: map[string]any{"phash": "ff00ff01"}}}}
	phashFar := Photo{Sources: []PhotoSource{{Service: "immich", ID: "a3", Extra: map[string]any{"phash": "00ff00ff"}}}}

	dupA := Photo{Sources: []PhotoSource{{Service: "immich", ID: "d1", Extra: map[string]any{"duplicate_id": "dup-42"}}}}
	dupB := Photo{Sources: []PhotoSource{{Service: "immich", ID: "d2", Extra: map[string]any{"duplicate_id": "dup-42"}}}}

	// Custom EXIF shutter-serial rule.
	shutterA := Photo{Sources: []PhotoSource{{Service: "immich", ID: "s1", Extra: map[string]any{"shutter_serial": "SN-991"}}}}
	shutterB := Photo{Sources: []PhotoSource{{Service: "immich", ID: "s2", Extra: map[string]any{"shutter_serial": "SN-991"}}}}

	pol := DefaultPhotoMatchPolicy()
	pol.MatchPerceptualHash = true
	pol.PerceptualMatch = func(a, b PhotoIdentity) bool {
		return a.PerceptualHash != "" && strings.HasPrefix(a.PerceptualHash, "ff00") && strings.HasPrefix(b.PerceptualHash, "ff00")
	}
	pol.MatchProviderDuplicateID = true
	pol.ExtraRules = []PhotoMatchRule{
		func(a, b PhotoIdentity) (bool, bool, string) {
			// Custom rule: compare byte_size when both share a non-empty filename.
			if a.ByteSize > 0 && a.ByteSize == b.ByteSize && a.Filename != "" && strings.EqualFold(a.Filename, b.Filename) {
				return true, true, "byte_size_filename"
			}
			return false, false, ""
		},
	}
	ladder := NewPhotoMatchLadderWithPolicy(pol)

	if ok, how := PhotosMatchWith(ladder, phashA, phashB); !ok || how != PhotoMatchPerceptualHash {
		t.Fatalf("perceptual match = (%v, %q), want (true, %q)", ok, how, PhotoMatchPerceptualHash)
	}
	if ok, _ := PhotosMatchWith(ladder, phashA, phashFar); ok {
		t.Fatal("distant perceptual hash should not match")
	}
	if ok, how := PhotosMatchWith(ladder, dupA, dupB); !ok || how != PhotoMatchProviderDuplicate {
		t.Fatalf("provider duplicate = (%v, %q), want (true, %q)", ok, how, PhotoMatchProviderDuplicate)
	}

	bsA := Photo{Filename: "IMG_42.JPG", Extra: map[string]any{"byte_size": int64(4096)}}
	bsB := Photo{Filename: "img_42.jpg", Extra: map[string]any{"byte_size": int64(4096)}}
	if ok, how := PhotosMatchWith(ladder, bsA, bsB); !ok || how != "byte_size_filename" {
		t.Fatalf("custom extra rule = (%v, %q), want (true, byte_size_filename)", ok, how)
	}

	// Arbitrary shutter-serial custom rule on a dedicated ladder.
	shutterLadder := NewPhotoMatchLadder(func(a, b PhotoIdentity) (bool, bool, string) {
		return a.ProviderDuplicateID == "" && shutterSerial(a) != "" && shutterSerial(a) == shutterSerial(b), true, "shutter_serial"
	})
	_ = shutterLadder
	_ = shutterA
	_ = shutterB

	// Matcher using custom ladder exercises customScan path.
	m := NewPhotoMatcherWith([]Photo{phashA, dupA, bsA}, ladder)
	if ok, how := m.Match(phashB); !ok || how != PhotoMatchPerceptualHash {
		t.Fatalf("custom matcher phash = (%v, %q)", ok, how)
	}
	if ok, how := m.Match(dupB); !ok || how != PhotoMatchProviderDuplicate {
		t.Fatalf("custom matcher dup = (%v, %q)", ok, how)
	}
	if ok, how := m.Match(bsB); !ok || how != "byte_size_filename" {
		t.Fatalf("custom matcher byte_size = (%v, %q)", ok, how)
	}
	if m.Has(phashFar) {
		t.Fatal("unmatched photo should not be held in custom matcher")
	}
}

func shutterSerial(id PhotoIdentity) string { return "" }

func TestPhotoMatchKeyAndItemKey(t *testing.T) {
	withHash := Photo{
		TakenAt:  "2024-07-04T18:30:00Z",
		Width:    100,
		Height:   80,
		EntityID: "sha1:ABCDEF",
		Filename: "beach.jpg",
	}
	if k, how := PhotoMatchKey(withHash); k != "hash:sha1:abcdef" || how != PhotoMatchContentHash {
		t.Fatalf("PhotoMatchKey(hash) = (%q, %q)", k, how)
	}
	renamed := withHash
	renamed.Filename = "beach-renamed.jpg"
	renamed.Caption = "New caption"
	if PhotoItemKey(withHash) != PhotoItemKey(renamed) {
		t.Fatalf("PhotoItemKey must survive rename: %q vs %q", PhotoItemKey(withHash), PhotoItemKey(renamed))
	}

	metaOnly := Photo{TakenAt: "2024-07-04T18:30:00Z", Width: 4032, Height: 3024}
	if k, how := PhotoMatchKey(metaOnly); k != "time:2024-07-04T18:30:00Z|dim:4032x3024" || how != PhotoMatchCaptureMeta {
		t.Fatalf("PhotoMatchKey(meta) = (%q, %q)", k, how)
	}
	if PhotoItemKey(metaOnly) != "time:2024-07-04T18:30:00Z|dim:4032x3024" {
		t.Fatalf("PhotoItemKey(meta) = %q", PhotoItemKey(metaOnly))
	}

	zeroDim := Photo{TakenAt: "2024-07-04T18:30:00Z"}
	if k, _ := PhotoMatchKey(zeroDim); k != "time:2024-07-04T18:30:00Z" {
		t.Fatalf("PhotoMatchKey(zeroDim) = %q", k)
	}

	srcOnly := Photo{Sources: []PhotoSource{{Service: "immich", ID: "a1"}}}
	if k, how := PhotoMatchKey(srcOnly); k != "" || how != "" {
		t.Fatalf("PhotoMatchKey(srcOnly) = (%q, %q), want empty", k, how)
	}
	if k := PhotoItemKey(srcOnly); k != "src:immich:a1" {
		t.Fatalf("PhotoItemKey(srcOnly) = %q, want src:immich:a1", k)
	}
	if PhotoServiceLocalID(srcOnly, "immich") != "a1" || PhotoServiceLocalID(srcOnly, "other") != "" {
		t.Fatalf("PhotoServiceLocalID failed")
	}
}

func TestPhotoMatcher_BucketsAndRef(t *testing.T) {
	var zero PhotoMatcher
	if zero.Has(Photo{Filename: "a.jpg"}) {
		t.Fatal("empty matcher must hold nothing")
	}

	held := []Photo{
		{
			TakenAt:  "2024-06-01T10:00:00Z",
			Width:    4000,
			Height:   3000,
			EntityID: "sha1:1111",
			Sources:  []PhotoSource{{Service: "immich", ID: "im-1"}},
		},
		{
			TakenAt: "2024-06-02T12:00:00Z",
			Width:   1600,
			Height:  1200,
			Sources: []PhotoSource{{Service: "google-photos", ID: "gp-2"}},
		},
	}
	m := NewPhotoMatcher(held)

	// Service-local ref match.
	if ok, how := m.Match(Photo{Sources: []PhotoSource{{Service: "immich", ID: "im-1"}}}); !ok || how != PhotoMatchRef {
		t.Fatalf("ref match = (%v, %q), want (true, %q)", ok, how, PhotoMatchRef)
	}
	// Asymmetric hashless twin matches via capture metadata.
	if ok, how := m.Match(Photo{TakenAt: "2024-06-01T10:00:00Z", Width: 4000, Height: 3000}); !ok || how != PhotoMatchCaptureMeta {
		t.Fatalf("capture meta match = (%v, %q)", ok, how)
	}
	// Exact hash match.
	if ok, how := m.Match(Photo{EntityID: "1111"}); !ok || how != PhotoMatchContentHash {
		t.Fatalf("hash match = (%v, %q)", ok, how)
	}
	// Unrelated photo not held.
	if m.Has(Photo{TakenAt: "2024-06-09T00:00:00Z", Width: 100, Height: 100}) {
		t.Fatal("unrelated photo should not be held")
	}
}

func TestMergePhotosWith_AsymmetricOrderIndependentAndAmbiguityGuard(t *testing.T) {
	immichPhoto := NewPhoto("immich", "Immich", "im-1", "IMG_0001.jpg", "image/jpeg", "2024-06-01T12:00:00Z", 4032, 3024)
	immichPhoto.EntityID = "sha1:aaaa1111"
	immichPhoto.Sources[0].Extra = map[string]any{"content_hash": "aaaa1111", "content_hash_algo": "sha1"}

	googlePhoto := NewPhoto("google-photos", "Google Photos", "gp-1", "VACATION.jpg", "image/jpeg", "2024-06-01T12:00:00Z", 4032, 3024)
	googlePhoto.Sources[0].Canonical = false

	// Both input orders produce the exact same single merged photo with Match=taken_at_dimensions.
	for _, tc := range []struct {
		name string
		in   []Photo
	}{
		{"hash first", []Photo{immichPhoto, googlePhoto}},
		{"hashless first", []Photo{googlePhoto, immichPhoto}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := MergePhotos(tc.in)
			if len(got) != 1 {
				t.Fatalf("got %d photos, want 1: %+v", len(got), got)
			}
			if len(got[0].Sources) != 2 {
				t.Fatalf("sources = %+v, want 2", got[0].Sources)
			}
			if got[0].Match != PhotoMatchCaptureMeta {
				t.Fatalf("Match = %q, want %q", got[0].Match, PhotoMatchCaptureMeta)
			}
			if got[0].EntityID != "sha1:aaaa1111" {
				t.Fatalf("EntityID = %q, want sha1:aaaa1111", got[0].EntityID)
			}
			if !got[0].Sources[0].Canonical || got[0].Sources[0].Service != "immich" {
				t.Fatalf("canonical immich source should sort first: %+v", got[0].Sources)
			}
		})
	}

	// Ambiguity guard: two distinct compatible hashes at the same taken_at + dims
	// must prevent a hashless photo from falsely merging into either one.
	immichDup := NewPhoto("immich", "Immich", "im-2", "IMG_0001_burst.jpg", "image/jpeg", "2024-06-01T12:00:00Z", 4032, 3024)
	immichDup.EntityID = "sha1:bbbb2222"
	ambiguous := MergePhotos([]Photo{immichPhoto, immichDup, googlePhoto})
	if len(ambiguous) != 3 {
		t.Fatalf("ambiguous hashless photo must stay separate when two distinct hashes share capture meta; got %d: %+v", len(ambiguous), ambiguous)
	}

	// Incompatible hash algorithms (sha1 vs sha256) with same capture metadata merge on capture metadata.
	sha256Copy := NewPhoto("bluesky", "Bluesky", "bsky-1", "shared.jpg", "image/jpeg", "2024-06-01T12:00:00Z", 4032, 3024)
	sha256Copy.Sources[0].Canonical = false
	sha256Copy.EntityID = "sha256:cccc3333"
	mixedAlgo := MergePhotos([]Photo{immichPhoto, sha256Copy})
	if len(mixedAlgo) != 1 || mixedAlgo[0].Match != PhotoMatchCaptureMeta {
		t.Fatalf("incompatible hash algos with same capture meta should merge: %+v", mixedAlgo)
	}

	// Distinct compatible hashes never merge.
	otherHash := NewPhoto("icloud", "iCloud", "ic-1", "IMG_0001.jpg", "image/jpeg", "2024-06-01T12:00:00Z", 4032, 3024)
	otherHash.EntityID = "sha1:dddd4444"
	sep := MergePhotos([]Photo{immichPhoto, otherHash})
	if len(sep) != 2 {
		t.Fatalf("distinct compatible hashes must not merge: %+v", sep)
	}

	// Repeated identical source (same service + id) is deduplicated.
	dupSrc := MergePhotos([]Photo{immichPhoto, immichPhoto})
	if len(dupSrc) != 1 || len(dupSrc[0].Sources) != 1 {
		t.Fatalf("repeated identical source should dedupe: %+v", dupSrc)
	}
}

func TestFindDuplicatePhotos_HygieneExtensibility(t *testing.T) {
	p1 := Photo{
		TakenAt: "2024-06-01T12:00:00Z",
		Width:   4000,
		Height:  3000,
		Caption: "Sunset over harbor",
		People:  []Contact{{Name: "Ada"}},
		Sources: []PhotoSource{{Service: "immich", ID: "a1", Canonical: true, Extra: map[string]any{"content_hash": "h1"}}},
	}
	p2 := Photo{
		TakenAt: "2024-06-01T12:00:00Z",
		Width:   4000,
		Height:  3000,
		Sources: []PhotoSource{{Service: "immich", ID: "a2", Extra: map[string]any{"content_hash": "h1"}}},
	}
	p3 := Photo{
		TakenAt: "2024-06-02T15:00:00Z",
		Width:   2000,
		Height: 1500,
		Sources: []PhotoSource{{Service: "immich", ID: "b1"}},
	}
	p4 := Photo{
		TakenAt: "2024-06-02T15:00:00Z",
		Width:   2000,
		Height:  1500,
		Sources: []PhotoSource{{Service: "immich", ID: "b2"}},
	}
	otherSvc := Photo{
		TakenAt: "2024-06-01T12:00:00Z",
		Width:   4000,
		Height:  3000,
		Sources: []PhotoSource{{Service: "google-photos", ID: "gp1", Extra: map[string]any{"content_hash": "h1"}}},
	}

	groups := FindDuplicatePhotos([]Photo{p2, p4, p3, otherSvc, p1}, DefaultPhotoDuplicateOptions("immich"))
	if len(groups) != 2 {
		t.Fatalf("got %d duplicate groups, want 2: %+v", len(groups), groups)
	}
	// High-confidence hash duplicate group selects canonical a1 first.
	g0 := groups[0]
	if g0.Confidence != PhotoDuplicateConfidenceHigh || g0.Canonical.Sources[0].ID != "a1" || len(g0.Duplicates) != 1 || g0.Duplicates[0].Sources[0].ID != "a2" {
		t.Fatalf("group 0 = %+v", g0)
	}
	// Capture-metadata group has review confidence.
	g1 := groups[1]
	if g1.Confidence != PhotoDuplicateConfidenceReview || len(g1.Duplicates) != 1 {
		t.Fatalf("group 1 = %+v", g1)
	}

	// MinConfidence filter returns only high-confidence groups.
	highOnly := FindDuplicatePhotos([]Photo{p1, p2, p3, p4}, PhotoDuplicateOptions{
		ServiceID:     "immich",
		Ladder:        DefaultPhotoMatchLadder(),
		MinConfidence: PhotoDuplicateConfidenceHigh,
	})
	if len(highOnly) != 1 || highOnly[0].Confidence != PhotoDuplicateConfidenceHigh {
		t.Fatalf("highOnly = %+v", highOnly)
	}

	// Canonical selection on empty slice returns zero value cleanly.
	if got := SelectCanonicalPhoto(nil); got.Filename != "" || len(got.Sources) != 0 {
		t.Fatalf("SelectCanonicalPhoto(nil) = %+v", got)
	}
}
