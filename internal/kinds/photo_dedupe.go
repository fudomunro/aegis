package kinds

import (
	"fmt"
	"sort"
	"strings"
)

// Within-service / hygiene-ready photo duplicate grouping helpers (issue #376).
// Pure domain helpers built on Photo, PhotoIdentity, and PhotoMatchLadder so
// future photo hygiene and cleanup checks (such as Immich duplicate detection)
// can reuse the same extensible identification ladder without duplicating
// matching logic in connectors.

const (
	// PhotoDuplicateConfidenceHigh marks duplicate groups joined by strong exact
	// content-digest matches or provider-native duplicate cluster IDs.
	PhotoDuplicateConfidenceHigh = "high"
	// PhotoDuplicateConfidenceReview marks duplicate groups joined only by
	// capture-metadata or heuristic rules so admins can review carefully.
	PhotoDuplicateConfidenceReview = "review"
)

// PhotoDuplicateOptions configures within-service photo duplicate grouping.
type PhotoDuplicateOptions struct {
	// ServiceID scopes grouping to one connected service when non-empty.
	// When empty, photos from all services in the input slice may be grouped.
	ServiceID string
	// Ladder selects the photo identification rules to evaluate. Zero value
	// uses DefaultPhotoMatchLadder(). Hygiene callers can supply custom rules
	// (e.g. perceptual hash, provider duplicate ID, or custom heuristics).
	Ladder PhotoMatchLadder
	// MinConfidence optionally filters returned groups to a minimum confidence
	// tier: "" (all) or PhotoDuplicateConfidenceHigh ("high").
	MinConfidence string
}

// PhotoDuplicateGroup is one cluster of two or more duplicate photos together
// with the chosen canonical photo, duplicate copies, match reasons, and
// confidence tier.
type PhotoDuplicateGroup struct {
	ServiceID  string
	Photos     []Photo // all photos in the group (canonical first, duplicates deterministic)
	Canonical  Photo   // chosen surviving photo
	Duplicates []Photo // non-canonical duplicate candidates
	Reasons    []string
	Confidence string // PhotoDuplicateConfidenceHigh or PhotoDuplicateConfidenceReview
}

// DefaultPhotoDuplicateOptions returns conservative within-service photo
// duplicate grouping defaults scoped to serviceID.
func DefaultPhotoDuplicateOptions(serviceID string) PhotoDuplicateOptions {
	return PhotoDuplicateOptions{
		ServiceID: strings.TrimSpace(serviceID),
		Ladder:    DefaultPhotoMatchLadder(),
	}
}

// FindDuplicatePhotos groups duplicate photos using deterministic union-find
// over the configured PhotoMatchLadder. Input order does not affect group
// membership, canonical selection, reasons, confidence, or group ordering.
func FindDuplicatePhotos(photos []Photo, opts PhotoDuplicateOptions) []PhotoDuplicateGroup {
	if len(photos) < 2 {
		return nil
	}
	ladder := opts.Ladder
	if len(ladder.rules) == 0 {
		ladder = DefaultPhotoMatchLadder()
	}
	serviceID := strings.TrimSpace(opts.ServiceID)

	type prepared struct {
		id       string
		photo    Photo
		identity PhotoIdentity
		hasID    bool
	}

	seenIDs := make(map[string]bool, len(photos))
	items := make([]prepared, 0, len(photos))
	for i, raw := range photos {
		p := clonePhoto(raw)
		var localID string
		if serviceID != "" {
			localID = PhotoServiceLocalID(p, serviceID)
			if localID == "" {
				continue
			}
		} else {
			localID = PhotoServiceLocalID(p, "")
		}
		hasID := localID != ""
		if hasID {
			if seenIDs[localID] {
				continue
			}
			seenIDs[localID] = true
		} else {
			localID = fmt.Sprintf("\x00idx:%06d", i)
		}
		items = append(items, prepared{
			id:       localID,
			photo:    p,
			identity: ExtractPhotoIdentity(p),
			hasID:    hasID,
		})
	}
	if len(items) < 2 {
		return nil
	}

	// Deterministic order before union-find.
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].hasID != items[j].hasID {
			return items[i].hasID
		}
		if items[i].id != items[j].id {
			return items[i].id < items[j].id
		}
		return PhotoItemKey(items[i].photo) < PhotoItemKey(items[j].photo)
	})

	n := len(items)
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}

	type reasonSet map[string]bool
	edgeReasons := make(map[[2]int]reasonSet)
	link := func(a, b int, reason string) {
		if a == b {
			return
		}
		lo, hi := a, b
		if lo > hi {
			lo, hi = hi, lo
		}
		k := [2]int{lo, hi}
		if edgeReasons[k] == nil {
			edgeReasons[k] = reasonSet{}
		}
		edgeReasons[k][reason] = true
		union(a, b)
	}

	// Compare pairs through the extensible PhotoMatchLadder.
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			if res := ladder.Evaluate(items[i].identity, items[j].identity); res.Matched {
				link(i, j, res.Method)
			}
		}
	}

	compMembers := make(map[int][]int)
	var roots []int
	for i := 0; i < n; i++ {
		r := find(i)
		if _, exists := compMembers[r]; !exists {
			roots = append(roots, r)
		}
		compMembers[r] = append(compMembers[r], i)
	}

	reasonOrder := []string{
		PhotoMatchContentHash,
		PhotoMatchProviderDuplicate,
		PhotoMatchPerceptualHash,
		PhotoMatchCaptureMeta,
	}
	isStrong := func(r string) bool {
		return r == PhotoMatchContentHash || r == PhotoMatchProviderDuplicate
	}

	minConf := strings.ToLower(strings.TrimSpace(opts.MinConfidence))
	groups := make([]PhotoDuplicateGroup, 0, len(roots))
	for _, root := range roots {
		idxs := compMembers[root]
		if len(idxs) < 2 {
			continue
		}
		inComp := make(map[int]bool, len(idxs))
		for _, idx := range idxs {
			inComp[idx] = true
		}
		reasonsSeen := make(map[string]bool)
		hasStrong := false
		for edge, rs := range edgeReasons {
			if !inComp[edge[0]] || !inComp[edge[1]] {
				continue
			}
			for r := range rs {
				reasonsSeen[r] = true
				if isStrong(r) {
					hasStrong = true
				}
			}
		}
		var reasons []string
		seenOrder := make(map[string]bool)
		for _, r := range reasonOrder {
			if reasonsSeen[r] {
				reasons = append(reasons, r)
				seenOrder[r] = true
			}
		}
		var extraReasons []string
		for r := range reasonsSeen {
			if !seenOrder[r] && r != "" {
				extraReasons = append(extraReasons, r)
			}
		}
		sort.Strings(extraReasons)
		reasons = append(reasons, extraReasons...)

		confidence := PhotoDuplicateConfidenceReview
		if hasStrong {
			confidence = PhotoDuplicateConfidenceHigh
		}
		if minConf == PhotoDuplicateConfidenceHigh && confidence != PhotoDuplicateConfidenceHigh {
			continue
		}

		members := make([]Photo, 0, len(idxs))
		for _, idx := range idxs {
			members = append(members, items[idx].photo)
		}
		canonical := SelectCanonicalPhoto(members)
		canonicalID := PhotoServiceLocalID(canonical, serviceID)

		duplicates := make([]Photo, 0, len(members)-1)
		skippedCanonical := false
		for _, m := range members {
			if !skippedCanonical {
				mID := PhotoServiceLocalID(m, serviceID)
				if (canonicalID != "" && mID == canonicalID) || (canonicalID == "" && PhotoItemKey(m) == PhotoItemKey(canonical)) {
					skippedCanonical = true
					continue
				}
			}
			duplicates = append(duplicates, m)
		}
		sort.SliceStable(duplicates, func(i, j int) bool {
			idi := PhotoServiceLocalID(duplicates[i], serviceID)
			idj := PhotoServiceLocalID(duplicates[j], serviceID)
			if idi != idj {
				return idi < idj
			}
			return PhotoItemKey(duplicates[i]) < PhotoItemKey(duplicates[j])
		})

		ordered := make([]Photo, 0, len(members))
		ordered = append(ordered, canonical)
		ordered = append(ordered, duplicates...)

		groups = append(groups, PhotoDuplicateGroup{
			ServiceID:  serviceID,
			Photos:     ordered,
			Canonical:  canonical,
			Duplicates: duplicates,
			Reasons:    reasons,
			Confidence: confidence,
		})
	}

	sort.SliceStable(groups, func(i, j int) bool {
		ki, kj := PhotoItemKey(groups[i].Canonical), PhotoItemKey(groups[j].Canonical)
		if ki != kj {
			return ki < kj
		}
		idi := PhotoServiceLocalID(groups[i].Canonical, serviceID)
		idj := PhotoServiceLocalID(groups[j].Canonical, serviceID)
		return idi < idj
	})

	return groups
}

// SelectCanonicalPhoto chooses the preferred surviving photo from a duplicate
// group: canonical source first, richest metadata score, newest capture time,
// and deterministic source ID tie-breaker.
func SelectCanonicalPhoto(photos []Photo) Photo {
	if len(photos) == 0 {
		return Photo{}
	}
	best := photos[0]
	for _, cand := range photos[1:] {
		if compareCanonicalPhotos(cand, best) > 0 {
			best = cand
		}
	}
	return clonePhoto(best)
}

func compareCanonicalPhotos(a, b Photo) int {
	ca, cb := photoHasCanonicalSource(a), photoHasCanonicalSource(b)
	if ca != cb {
		if ca {
			return 1
		}
		return -1
	}
	sa, sb := photoFieldScore(a), photoFieldScore(b)
	if sa != sb {
		if sa > sb {
			return 1
		}
		return -1
	}
	ta, tb := NormalizePhotoTakenAt(a.TakenAt), NormalizePhotoTakenAt(b.TakenAt)
	if ta != tb {
		if ta > tb {
			return 1
		}
		return -1
	}
	ida, idb := PhotoServiceLocalID(a, ""), PhotoServiceLocalID(b, "")
	if ida != idb {
		if ida < idb {
			return 1
		}
		return -1
	}
	return 0
}

func photoHasCanonicalSource(p Photo) bool {
	for _, src := range p.Sources {
		if src.Canonical {
			return true
		}
	}
	return false
}

func photoFieldScore(p Photo) int {
	score := 0
	if ExtractPhotoIdentity(p).ContentHash.Digest != "" {
		score += 3
	}
	if strings.TrimSpace(p.Caption) != "" {
		score += 2
	}
	if len(p.People) > 0 {
		score += 1
	}
	if p.Width > 0 && p.Height > 0 {
		score += 1
	}
	if strings.TrimSpace(p.TakenAt) != "" {
		score += 1
	}
	return score
}

func clonePhoto(p Photo) Photo {
	out := p
	if p.People != nil {
		out.People = append([]Contact(nil), p.People...)
	}
	if p.Sources != nil {
		out.Sources = make([]PhotoSource, len(p.Sources))
		for i, s := range p.Sources {
			cp := s
			if s.Extra != nil {
				cp.Extra = make(map[string]any, len(s.Extra))
				for k, v := range s.Extra {
					cp.Extra[k] = v
				}
			}
			out.Sources[i] = cp
		}
	}
	if p.Extra != nil {
		out.Extra = make(map[string]any, len(p.Extra))
		for k, v := range p.Extra {
			out.Extra[k] = v
		}
	}
	return out
}
