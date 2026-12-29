package kinds

import (
	"fmt"
	"sort"
	"strings"
)

// photoContentKey is the preferred sort/content key for a photo: a content
// hash when the provider supplied one, otherwise capture time + dimensions.
// Filename alone is never used — two "IMG_0001.jpg" files from different days
// must not merge.
func photoContentKey(p Photo) string {
	id := ExtractPhotoIdentity(p)
	if id.ContentHash.Digest != "" {
		return "hash:" + id.ContentHash.Digest
	}
	if id.TakenAt == "" {
		return ""
	}
	return photoCaptureKey(id)
}

// PhotoIdentityKey is the sort key used by the library aggregate.
// Photos with no content identity fall back to service:id so they stay distinct.
func PhotoIdentityKey(p Photo) string {
	if k := photoContentKey(p); k != "" {
		return k
	}
	if len(p.Sources) > 0 && p.Sources[0].Service != "" && p.Sources[0].ID != "" {
		return "src:" + p.Sources[0].Service + ":" + p.Sources[0].ID
	}
	return "anon:" + PhotoServiceName(p) + ":" + p.Filename + ":" + p.Caption
}

// PhotoServiceName returns the display name of the first source, or "".
func PhotoServiceName(p Photo) string {
	if len(p.Sources) > 0 {
		return p.Sources[0].ServiceName
	}
	return ""
}

func mergePhotoInto(dst *Photo, src Photo) {
	if dst.TakenAt == "" {
		dst.TakenAt = src.TakenAt
	}
	if dst.Width == 0 {
		dst.Width = src.Width
	}
	if dst.Height == 0 {
		dst.Height = src.Height
	}
	if dst.MimeType == "" {
		dst.MimeType = src.MimeType
	}
	if dst.Filename == "" {
		dst.Filename = src.Filename
	}
	if dst.Caption == "" {
		dst.Caption = src.Caption
	}
	if dst.EntityID == "" && src.EntityID != "" {
		dst.EntityID = src.EntityID
	} else if dst.EntityID == "" {
		if h := ExtractPhotoIdentity(src).ContentHash; h.Digest != "" {
			dst.EntityID = photoHashCanonical(h)
		}
	}
	dst.Sources = appendPhotoSources(dst.Sources, src.Sources)
	dst.People = mergePhotoPeople(dst.People, src.People)
	dst.Extra = mergePhotoExtra(dst.Extra, src.Extra)
}

func mergePhotoExtra(dst, src map[string]any) map[string]any {
	if len(src) == 0 {
		return dst
	}
	if len(dst) == 0 {
		out := make(map[string]any, len(src))
		for k, v := range src {
			out[k] = v
		}
		return out
	}
	// Preserve identity keys (content_hash, camera_make, camera_model) when
	// dst lacks them so asymmetric merges retain rich metadata.
	for _, k := range []string{"content_hash", "content_hash_algo", "camera_make", "camera_model", "byte_size", "perceptual_hash"} {
		if cur, exists := dst[k]; !exists || cur == nil || strings.TrimSpace(fmt.Sprint(cur)) == "" {
			if v, ok := src[k]; ok && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
				dst[k] = v
			}
		}
	}
	return dst
}

// appendPhotoSources appends only the locations dst does not already hold so
// repeated walks never stack duplicate (service, id) entries.
func appendPhotoSources(dst, src []PhotoSource) []PhotoSource {
	for _, s := range src {
		dup := false
		for _, d := range dst {
			if d.Service == s.Service && d.ID == s.ID && (s.ID != "" || d.URL == s.URL) {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, s)
		}
	}
	return dst
}

// mergePhotoPeople unions people across photo sources using the same contact
// identity matching as the contacts library (email → phone → handle → name).
// This is the first cross-type link: photo.people[] can resolve to a Google
// Contacts (or other) Contact entity.
func mergePhotoPeople(dst, src []Contact) []Contact {
	if len(src) == 0 {
		return dst
	}
	if len(dst) == 0 {
		out := make([]Contact, len(src))
		copy(out, src)
		return out
	}
	return MergeContacts(append(append([]Contact(nil), dst...), src...))
}

type photoMergeSlot struct {
	p           Photo
	id          PhotoIdentity
	matchMethod string
	firstIdx    int
}

// MergePhotos groups photos that share a content identity (content hash, or
// taken_at plus dimensions when at least one source lacks a hash) into one
// user-facing photo with multiple Sources. Photos without a content key are
// kept distinct via service:id. Canonical flags from any merged source are
// preserved so agents still know where the bytes live.
func MergePhotos(in []Photo) []Photo {
	return MergePhotosWith(in, DefaultPhotoMatchLadder())
}

// MergePhotosWith groups photos using an explicit PhotoMatchLadder. Asymmetric
// pairs where one service supplies a content hash (e.g. Immich) and another
// supplies capture metadata only (e.g. Google Photos Picker) merge
// order-independently when the capture metadata match is unambiguous.
func MergePhotosWith(in []Photo, ladder PhotoMatchLadder) []Photo {
	if len(in) == 0 {
		return nil
	}
	if len(ladder.rules) == 0 {
		ladder = DefaultPhotoMatchLadder()
	}

	type entry struct {
		idx int
		p   Photo
		id  PhotoIdentity
	}
	entries := make([]entry, 0, len(in))
	for i, p := range in {
		cp := clonePhoto(p)
		if cp.EntityID == "" {
			if h := ExtractPhotoIdentity(cp).ContentHash; h.Digest != "" {
				cp.EntityID = photoHashCanonical(h)
			}
		}
		entries = append(entries, entry{
			idx: i,
			p:   cp,
			id:  ExtractPhotoIdentity(cp),
		})
	}

	var slots []*photoMergeSlot
	addSlot := func(e entry) {
		slots = append(slots, &photoMergeSlot{
			p:        e.p,
			id:       e.id,
			firstIdx: e.idx,
		})
	}

	// Pass 1: process photos that carry a content hash first so hashed clusters
	// are established order-independently before hashless photos arrive.
	var hashless []entry
	for _, e := range entries {
		if e.id.ContentHash.Digest == "" {
			hashless = append(hashless, e)
			continue
		}
		merged := false
		for _, sl := range slots {
			// Only merge into an existing hashed slot when the ladder matches.
			if sl.id.ContentHash.Digest == "" {
				continue
			}
			res := ladder.Evaluate(e.id, sl.id)
			if !res.Matched {
				continue
			}
			// Guard against ambiguous capture-meta merge when two distinct
			// compatible hashes already exist at the same capture metadata.
			if res.Method == PhotoMatchCaptureMeta &&
				hasConflictingHashAtCapture(slots, e.id, sl.id.ContentHash) {
				continue
			}
			mergePhotoInto(&sl.p, e.p)
			sl.id = ExtractPhotoIdentity(sl.p)
			if sl.matchMethod == "" {
				sl.matchMethod = res.Method
			}
			if e.idx < sl.firstIdx {
				sl.firstIdx = e.idx
			}
			merged = true
			break
		}
		if !merged {
			addSlot(e)
		}
	}

	// Pass 2: process photos without a content hash against established hashed
	// slots (when unambiguous) and against each other.
	for _, e := range hashless {
		merged := false
		for _, sl := range slots {
			res := ladder.Evaluate(e.id, sl.id)
			if !res.Matched {
				continue
			}
			if sl.id.ContentHash.Digest != "" && res.Method == PhotoMatchCaptureMeta {
				if hasConflictingHashAtCapture(slots, e.id, sl.id.ContentHash) {
					// Ambiguous between multiple distinct images with different
					// hashes at the same capture metadata — keep distinct.
					continue
				}
			}
			mergePhotoInto(&sl.p, e.p)
			sl.id = ExtractPhotoIdentity(sl.p)
			if sl.matchMethod == "" {
				sl.matchMethod = res.Method
			}
			if e.idx < sl.firstIdx {
				sl.firstIdx = e.idx
			}
			merged = true
			break
		}
		if !merged {
			addSlot(e)
		}
	}

	sort.SliceStable(slots, func(i, j int) bool {
		return slots[i].firstIdx < slots[j].firstIdx
	})

	out := make([]Photo, 0, len(slots))
	for _, sl := range slots {
		if len(sl.p.Sources) > 1 && sl.matchMethod != "" {
			sl.p.Match = sl.matchMethod
		}
		sort.SliceStable(sl.p.Sources, func(i, j int) bool {
			// Prefer canonical sources first so blob location is obvious.
			if sl.p.Sources[i].Canonical != sl.p.Sources[j].Canonical {
				return sl.p.Sources[i].Canonical
			}
			if sl.p.Sources[i].ServiceName != sl.p.Sources[j].ServiceName {
				return sl.p.Sources[i].ServiceName < sl.p.Sources[j].ServiceName
			}
			return sl.p.Sources[i].Service < sl.p.Sources[j].Service
		})
		out = append(out, sl.p)
	}

	sort.SliceStable(out, func(i, j int) bool {
		// Newest captures first — photos are usually sought by recency.
		ti, tj := out[i].TakenAt, out[j].TakenAt
		if ti != tj {
			return ti > tj
		}
		return PhotoIdentityKey(out[i]) < PhotoIdentityKey(out[j])
	})
	return out
}

// hasConflictingHashAtCapture reports whether any existing slot at the same
// capture metadata (taken_at + dimensions) carries a compatible content hash
// different from keepHash.
func hasConflictingHashAtCapture(slots []*photoMergeSlot, target PhotoIdentity, keepHash PhotoHash) bool {
	if target.TakenAt == "" {
		return false
	}
	for _, sl := range slots {
		if sl.id.ContentHash.Digest == "" {
			continue
		}
		if compatiblePhotoHashes(sl.id.ContentHash, keepHash) && sl.id.ContentHash.Digest == keepHash.Digest {
			continue
		}
		if sl.id.TakenAt == target.TakenAt && sl.id.Width == target.Width && sl.id.Height == target.Height {
			return true
		}
	}
	return false
}
