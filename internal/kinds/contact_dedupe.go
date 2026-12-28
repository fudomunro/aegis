package kinds

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Within-service contact duplicate detection and merged-card preview helpers
// (issue #437). Pure domain helpers built on Contact, ContactsMatch, and the
// contact normalization primitives so every contact-capable connector shares
// consistent matching, confidence tiers, canonical selection, and merged
// previews without depending on other connected services.

const (
	// ContactDuplicateConfidenceHigh marks duplicate groups joined by strong
	// identity keys (email, phone, handle, or explicit durable vCard UID).
	ContactDuplicateConfidenceHigh = "high"
	// ContactDuplicateConfidenceReview marks duplicate groups joined only by
	// guarded display-name matching so admins can review more carefully.
	ContactDuplicateConfidenceReview = "review"

	// Match reasons recorded on ContactDuplicateGroup.Reasons.
	ContactDuplicateReasonEmail  = "shared email"
	ContactDuplicateReasonPhone  = "shared phone"
	ContactDuplicateReasonHandle = "shared handle"
	ContactDuplicateReasonName   = "matching name"
	ContactDuplicateReasonUID    = "shared uid"
)

// ContactDuplicateOptions configures within-service contact duplicate grouping.
type ContactDuplicateOptions struct {
	// ServiceID identifies the single connected service whose contacts are
	// being grouped. When empty, the service ID is inferred from Sources.
	ServiceID string
	// MatchUIDs joins cards that share an explicit durable vCard UID.
	MatchUIDs bool
	// MatchEmails joins cards sharing an exact normalized email address.
	MatchEmails bool
	// MatchPhones joins cards sharing an exact normalized phone number.
	MatchPhones bool
	// MatchHandles joins cards sharing an exact normalized handle.
	MatchHandles bool
	// MatchNames enables opt-in guarded display-name matching for cards that
	// do not share an email, phone number, or handle.
	MatchNames bool
	// RequireOrganizationOnName requires matching non-empty organization when
	// MatchNames is enabled.
	RequireOrganizationOnName bool
	// RequireOrgOrEmailDomainOnName, when true with MatchNames, accepts either
	// a matching non-empty organization or a matching non-generic email domain
	// as the guard for display-name matching.
	RequireOrgOrEmailDomainOnName bool
	// MinConfidence optionally filters returned groups to a minimum confidence
	// tier: "" (all) or ContactDuplicateConfidenceHigh ("high").
	MinConfidence string
}

// ContactDuplicateGroup is one within-service cluster of two or more duplicate
// contact cards together with the chosen canonical card and merged preview.
type ContactDuplicateGroup struct {
	ServiceID  string
	Contacts   []Contact // all cards in the group (canonical first, duplicates deterministic)
	Canonical  Contact   // chosen surviving card
	Duplicates []Contact // non-canonical duplicate cards to merge and remove
	Merged     Contact   // merged contact preview (union of name, emails, phones, handles, organization)
	Reasons    []string  // ordered match reasons within the group
	Confidence string    // ContactDuplicateConfidenceHigh or ContactDuplicateConfidenceReview
}

// DefaultContactDedupeOptions returns conservative within-service duplicate
// detection defaults: match on shared email, phone, handle, or durable vCard
// UID, with guarded display-name matching disabled by default and organization
// required whenever display-name matching is opted into.
func DefaultContactDedupeOptions() ContactDuplicateOptions {
	return ContactDuplicateOptions{
		MatchUIDs:                 true,
		MatchEmails:               true,
		MatchPhones:               true,
		MatchHandles:              true,
		MatchNames:                false,
		RequireOrganizationOnName: true,
	}
}

type preparedContactCard struct {
	id       string
	contact  Contact
	emails   []string
	phones   []string
	handles  []string
	uid      string
	normName string
	normOrg  string
	domains  []string
	hasID    bool
}

// FindDuplicateContacts groups duplicate contact cards within a single
// service's contact list using deterministic union-find over strong and
// guarded keys. Input order does not affect group membership, canonical
// selection, merged preview, reasons, or group ordering.
func FindDuplicateContacts(contacts []Contact, opts ContactDuplicateOptions) []ContactDuplicateGroup {
	if len(contacts) < 2 {
		return nil
	}

	serviceID := strings.TrimSpace(opts.ServiceID)
	seenIDs := make(map[string]bool, len(contacts))
	prepared := make([]preparedContactCard, 0, len(contacts))

	for i, raw := range contacts {
		c := cloneContact(raw)
		id := ContactServiceLocalID(c, serviceID)
		hasID := id != ""
		if hasID {
			if seenIDs[id] {
				continue
			}
			seenIDs[id] = true
		} else {
			// Allow pure in-memory callers without Sources to participate.
			id = fmt.Sprintf("\x00idx:%06d", i)
		}

		var durableUID string
		if HasDurableContactUID(c) {
			durableUID = strings.ToLower(strings.TrimSpace(ContactUID(c)))
		}

		prepared = append(prepared, preparedContactCard{
			id:       id,
			contact:  c,
			emails:   NormalizeEmailList(c.Emails),
			phones:   NormalizePhoneList(c.Phones),
			handles:  NormalizeHandleList(c.Handles),
			uid:      durableUID,
			normName: NormalizeIdentityKey(c.Name),
			normOrg:  NormalizeIdentityKey(c.Organization),
			domains:  contactNonGenericEmailDomains(c),
			hasID:    hasID,
		})
	}
	if len(prepared) < 2 {
		return nil
	}

	// Sort deterministically before union-find so output is independent of
	// input order.
	sort.SliceStable(prepared, func(i, j int) bool {
		pi, pj := prepared[i], prepared[j]
		if pi.hasID != pj.hasID {
			return pi.hasID
		}
		if pi.hasID && pi.id != pj.id {
			return pi.id < pj.id
		}
		ki, kj := contactFallbackSortKey(pi.contact), contactFallbackSortKey(pj.contact)
		if ki != kj {
			return ki < kj
		}
		return pi.id < pj.id
	})

	n := len(prepared)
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

	unionBucket := func(keyPrefix string, extract func(preparedContactCard) []string, reason string) {
		first := make(map[string]int, n)
		for i, card := range prepared {
			for _, val := range extract(card) {
				if val == "" {
					continue
				}
				k := keyPrefix + ":" + val
				if prev, ok := first[k]; ok {
					link(prev, i, reason)
				} else {
					first[k] = i
				}
			}
		}
	}

	// Pass 1: strong identity keys (durable vCard UID, email, phone, handle).
	if opts.MatchUIDs {
		unionBucket("uid", func(c preparedContactCard) []string {
			if c.uid == "" {
				return nil
			}
			return []string{c.uid}
		}, ContactDuplicateReasonUID)
	}
	if opts.MatchEmails {
		unionBucket("email", func(c preparedContactCard) []string { return c.emails }, ContactDuplicateReasonEmail)
	}
	if opts.MatchPhones {
		unionBucket("phone", func(c preparedContactCard) []string { return c.phones }, ContactDuplicateReasonPhone)
	}
	if opts.MatchHandles {
		unionBucket("handle", func(c preparedContactCard) []string { return c.handles }, ContactDuplicateReasonHandle)
	}

	// Pass 2: opt-in guarded display-name matching.
	if opts.MatchNames {
		byName := make(map[string][]int, n)
		for i, card := range prepared {
			if card.normName == "" {
				continue
			}
			byName[card.normName] = append(byName[card.normName], i)
		}
		for _, idxs := range byName {
			if len(idxs) < 2 {
				continue
			}
			for a := 0; a < len(idxs); a++ {
				ia := idxs[a]
				for b := a + 1; b < len(idxs); b++ {
					ib := idxs[b]
					if guardedNameMatchEligible(prepared[ia], prepared[ib], opts) {
						link(ia, ib, ContactDuplicateReasonName)
					}
				}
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
		ContactDuplicateReasonEmail,
		ContactDuplicateReasonPhone,
		ContactDuplicateReasonHandle,
		ContactDuplicateReasonUID,
		ContactDuplicateReasonName,
	}
	isStrongReason := func(r string) bool {
		return r == ContactDuplicateReasonEmail ||
			r == ContactDuplicateReasonPhone ||
			r == ContactDuplicateReasonHandle ||
			r == ContactDuplicateReasonUID
	}

	minConf := strings.ToLower(strings.TrimSpace(opts.MinConfidence))
	groups := make([]ContactDuplicateGroup, 0, len(roots))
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
				if isStrongReason(r) {
					hasStrong = true
				}
			}
		}
		reasons := make([]string, 0, len(reasonsSeen))
		for _, r := range reasonOrder {
			if reasonsSeen[r] {
				reasons = append(reasons, r)
			}
		}

		confidence := ContactDuplicateConfidenceReview
		if hasStrong {
			confidence = ContactDuplicateConfidenceHigh
		}
		if minConf == ContactDuplicateConfidenceHigh && confidence != ContactDuplicateConfidenceHigh {
			continue
		}

		members := make([]Contact, 0, len(idxs))
		for _, idx := range idxs {
			members = append(members, prepared[idx].contact)
		}

		canonical := SelectCanonicalContact(members)
		canonicalID := ContactServiceLocalID(canonical, serviceID)

		duplicates := make([]Contact, 0, len(members)-1)
		skippedCanonical := false
		for _, m := range members {
			if !skippedCanonical {
				mID := ContactServiceLocalID(m, serviceID)
				if (canonicalID != "" && mID == canonicalID) || (canonicalID == "" && contactEqualIdentity(m, canonical)) {
					skippedCanonical = true
					continue
				}
			}
			duplicates = append(duplicates, m)
		}
		sort.SliceStable(duplicates, func(i, j int) bool {
			li := strings.ToLower(ContactDisplayLabel(duplicates[i]))
			lj := strings.ToLower(ContactDisplayLabel(duplicates[j]))
			if li != lj {
				return li < lj
			}
			idi := ContactServiceLocalID(duplicates[i], serviceID)
			idj := ContactServiceLocalID(duplicates[j], serviceID)
			if idi != idj {
				return idi < idj
			}
			return contactFallbackSortKey(duplicates[i]) < contactFallbackSortKey(duplicates[j])
		})

		ordered := make([]Contact, 0, len(members))
		ordered = append(ordered, canonical)
		ordered = append(ordered, duplicates...)

		merged := MergeContactPreview(canonical, duplicates)

		grpService := serviceID
		if grpService == "" {
			for _, m := range ordered {
				if svc := contactServiceID(m); svc != "" {
					grpService = svc
					break
				}
			}
		}

		groups = append(groups, ContactDuplicateGroup{
			ServiceID:  grpService,
			Contacts:   ordered,
			Canonical:  canonical,
			Duplicates: duplicates,
			Merged:     merged,
			Reasons:    reasons,
			Confidence: confidence,
		})
	}

	sort.SliceStable(groups, func(i, j int) bool {
		li := strings.ToLower(ContactDisplayLabel(groups[i].Canonical))
		lj := strings.ToLower(ContactDisplayLabel(groups[j].Canonical))
		if li != lj {
			return li < lj
		}
		idi := ContactServiceLocalID(groups[i].Canonical, serviceID)
		idj := ContactServiceLocalID(groups[j].Canonical, serviceID)
		if idi != idj {
			return idi < idj
		}
		return contactFallbackSortKey(groups[i].Canonical) < contactFallbackSortKey(groups[j].Canonical)
	})

	return groups
}

// SelectCanonicalContact chooses the preferred surviving card from a duplicate
// group: most populated fields first, then explicit durable vCard UID, then
// newest update timestamp, then cleanest/fuller display name and deterministic
// ID order.
func SelectCanonicalContact(contacts []Contact) Contact {
	if len(contacts) == 0 {
		return Contact{}
	}
	best := contacts[0]
	for _, cand := range contacts[1:] {
		if compareCanonicalContacts(cand, best) > 0 {
			best = cand
		}
	}
	return cloneContact(best)
}

// MergeContactPreview computes the merged surviving contact preview for a
// canonical card and its duplicates: union of normalized emails, phones, and
// handles, preserving canonical's non-empty name and organization (filling any
// blank field from duplicates) and retaining a durable vCard UID when present.
func MergeContactPreview(canonical Contact, duplicates []Contact) Contact {
	out := cloneContact(canonical)
	out.Name = strings.TrimSpace(out.Name)
	out.Organization = strings.TrimSpace(out.Organization)
	out.Emails = NormalizeEmailList(out.Emails)
	out.Phones = NormalizePhoneList(out.Phones)
	out.Handles = NormalizeHandleList(out.Handles)

	// Process duplicates deterministically so input order never affects the preview.
	sortedDups := make([]Contact, len(duplicates))
	copy(sortedDups, duplicates)
	sort.SliceStable(sortedDups, func(i, j int) bool {
		qi, qj := contactNameQuality(sortedDups[i].Name), contactNameQuality(sortedDups[j].Name)
		if qi != qj {
			return qi > qj
		}
		si, sj := contactFieldScore(sortedDups[i]), contactFieldScore(sortedDups[j])
		if si != sj {
			return si > sj
		}
		return contactFallbackSortKey(sortedDups[i]) < contactFallbackSortKey(sortedDups[j])
	})

	for _, dup := range sortedDups {
		if out.Name == "" {
			if n := strings.TrimSpace(dup.Name); n != "" {
				out.Name = n
			}
		}
		if out.Organization == "" {
			if org := strings.TrimSpace(dup.Organization); org != "" {
				out.Organization = org
			}
		}
		out.Emails = NormalizeEmailList(unionStrings(out.Emails, NormalizeEmailList(dup.Emails)))
		out.Phones = NormalizePhoneList(unionStrings(out.Phones, NormalizePhoneList(dup.Phones)))
		out.Handles = NormalizeHandleList(unionStrings(out.Handles, NormalizeHandleList(dup.Handles)))

		if !HasDurableContactUID(out) && HasDurableContactUID(dup) {
			if uid := ContactUID(dup); uid != "" {
				if out.Extra == nil {
					out.Extra = map[string]any{}
				}
				out.Extra["uid"] = uid
				if extraBool(dup.Extra, "explicit_uid") || contactSourcesHaveExplicitUID(dup) {
					out.Extra["explicit_uid"] = true
				}
			}
		}
		if dupUpdated := ContactUpdatedAt(dup); !dupUpdated.IsZero() && dupUpdated.After(ContactUpdatedAt(out)) {
			if out.Extra == nil {
				out.Extra = map[string]any{}
			}
			out.Extra["updated_at"] = dupUpdated.UTC().Format(time.RFC3339Nano)
		}
	}

	return out
}

// ContactServiceLocalID extracts the service-local identifier for c (matching
// serviceID when specified, otherwise the first non-empty source ID, extra ID,
// or durable vCard UID).
func ContactServiceLocalID(c Contact, serviceID string) string {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID != "" {
		for _, src := range c.Sources {
			if strings.TrimSpace(src.Service) == serviceID && strings.TrimSpace(src.ID) != "" {
				return strings.TrimSpace(src.ID)
			}
		}
	}
	for _, src := range c.Sources {
		if strings.TrimSpace(src.ID) != "" {
			return strings.TrimSpace(src.ID)
		}
	}
	if id := strings.TrimSpace(ExtraString(c.Extra, "id")); id != "" {
		return id
	}
	if rn := strings.TrimSpace(ExtraString(c.Extra, "resource_name")); rn != "" {
		return rn
	}
	if HasDurableContactUID(c) {
		return strings.TrimSpace(ContactUID(c))
	}
	return ""
}

// ContactDisplayLabel returns a concise human-readable label for a contact card.
func ContactDisplayLabel(c Contact) string {
	if n := strings.TrimSpace(c.Name); n != "" {
		return n
	}
	for _, e := range c.Emails {
		if t := strings.TrimSpace(e); t != "" {
			return t
		}
	}
	for _, p := range c.Phones {
		if t := strings.TrimSpace(p); t != "" {
			return t
		}
	}
	for _, h := range c.Handles {
		if t := strings.TrimSpace(h); t != "" {
			return "@" + t
		}
	}
	if id := ContactServiceLocalID(c, ""); id != "" {
		return id
	}
	return "Unnamed contact"
}

// HasDurableContactUID reports whether c carries an explicit durable vCard UID
// (as opposed to a filename fallback copied from a CardDAV href).
func HasDurableContactUID(c Contact) bool {
	if extraBool(c.Extra, "explicit_uid") {
		return true
	}
	if contactSourcesHaveExplicitUID(c) {
		return true
	}
	uid := ContactUID(c)
	if uid == "" {
		return false
	}
	if c.Extra != nil {
		if raw, ok := c.Extra["uid"].(string); ok && strings.TrimSpace(raw) != "" {
			uidVal := strings.TrimSpace(raw)
			for _, src := range c.Sources {
				if strings.TrimSpace(src.ID) == uidVal {
					return false
				}
			}
			return true
		}
	}
	for _, src := range c.Sources {
		if raw, ok := src.Extra["uid"].(string); ok && strings.TrimSpace(raw) != "" {
			return strings.TrimSpace(raw) != strings.TrimSpace(src.ID)
		}
	}
	return false
}

// ContactUpdatedAt extracts the newest known update timestamp from c's Extra
// or Sources[].Extra ("updated_at", "last_modified", "modified_at", "updated").
// Returns the zero time when no valid timestamp is present.
func ContactUpdatedAt(c Contact) time.Time {
	var latest time.Time
	checkMap := func(m map[string]any) {
		if len(m) == 0 {
			return
		}
		for _, key := range []string{"updated_at", "last_modified", "modified_at", "updated"} {
			t, ok := parseAnyTime(m[key])
			if ok && t.After(latest) {
				latest = t
			}
		}
	}
	checkMap(c.Extra)
	for _, src := range c.Sources {
		checkMap(src.Extra)
	}
	return latest
}

// ContactFieldsDiffer reports whether applying updated onto current would
// change any standard writable contact field (name, organization, emails,
// phones, or handles).
func ContactFieldsDiffer(current, updated Contact) bool {
	if strings.TrimSpace(updated.Name) != "" && strings.TrimSpace(current.Name) != strings.TrimSpace(updated.Name) {
		return true
	}
	if strings.TrimSpace(updated.Organization) != "" && strings.TrimSpace(current.Organization) != strings.TrimSpace(updated.Organization) {
		return true
	}
	if !slices.Equal(NormalizeEmailList(current.Emails), NormalizeEmailList(updated.Emails)) {
		return true
	}
	if !slices.Equal(NormalizePhoneList(current.Phones), NormalizePhoneList(updated.Phones)) {
		return true
	}
	if !slices.Equal(NormalizeHandleList(current.Handles), NormalizeHandleList(updated.Handles)) {
		return true
	}
	return false
}

func guardedNameMatchEligible(a, b preparedContactCard, opts ContactDuplicateOptions) bool {
	if a.normName == "" || a.normName != b.normName {
		return false
	}
	sameOrg := a.normOrg != "" && a.normOrg == b.normOrg

	if opts.RequireOrgOrEmailDomainOnName {
		if sameOrg {
			return true
		}
		return hasSharedString(a.domains, b.domains)
	}
	if opts.RequireOrganizationOnName {
		return sameOrg
	}
	return true
}

var freeWebmailDomains = map[string]bool{
	"gmail.com":      true,
	"googlemail.com": true,
	"outlook.com":    true,
	"hotmail.com":    true,
	"live.com":       true,
	"msn.com":        true,
	"yahoo.com":      true,
	"ymail.com":      true,
	"icloud.com":     true,
	"me.com":         true,
	"mac.com":        true,
	"aol.com":        true,
	"proton.me":      true,
	"protonmail.com": true,
	"fastmail.com":   true,
	"hey.com":        true,
}

func contactNonGenericEmailDomains(c Contact) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range c.Emails {
		norm := NormalizeContactEmail(raw)
		at := strings.LastIndexByte(norm, '@')
		if at <= 0 || at+1 >= len(norm) {
			continue
		}
		dom := strings.TrimSpace(norm[at+1:])
		if dom == "" || freeWebmailDomains[dom] || seen[dom] {
			continue
		}
		seen[dom] = true
		out = append(out, dom)
	}
	sort.Strings(out)
	return out
}

func compareCanonicalContacts(a, b Contact) int {
	sa, sb := contactFieldScore(a), contactFieldScore(b)
	if sa != sb {
		if sa > sb {
			return 1
		}
		return -1
	}
	ua, ub := HasDurableContactUID(a), HasDurableContactUID(b)
	if ua != ub {
		if ua {
			return 1
		}
		return -1
	}
	ta, tb := ContactUpdatedAt(a), ContactUpdatedAt(b)
	if !ta.Equal(tb) {
		if ta.After(tb) {
			return 1
		}
		return -1
	}
	qa, qb := contactNameQuality(a.Name), contactNameQuality(b.Name)
	if qa != qb {
		if qa > qb {
			return 1
		}
		return -1
	}
	la := strings.ToLower(strings.TrimSpace(a.Name))
	lb := strings.ToLower(strings.TrimSpace(b.Name))
	if la != lb {
		if la < lb {
			return 1
		}
		return -1
	}
	ida := ContactServiceLocalID(a, "")
	idb := ContactServiceLocalID(b, "")
	if ida != idb {
		if ida < idb {
			return 1
		}
		return -1
	}
	ka, kb := PrimaryContactKey(a), PrimaryContactKey(b)
	if ka != kb {
		if ka < kb {
			return 1
		}
		return -1
	}
	return 0
}

func contactFieldScore(c Contact) int {
	score := 0
	if strings.TrimSpace(c.Name) != "" {
		score += 3
	}
	if strings.TrimSpace(c.Organization) != "" {
		score += 2
	}
	if emails := NormalizeEmailList(c.Emails); len(emails) > 0 {
		score += 2 + minInt(len(emails)-1, 3)
	}
	if phones := NormalizePhoneList(c.Phones); len(phones) > 0 {
		score += 2 + minInt(len(phones)-1, 3)
	}
	if handles := NormalizeHandleList(c.Handles); len(handles) > 0 {
		score += 1 + minInt(len(handles)-1, 2)
	}
	return score
}

// contactNameQuality ranks display-name cleanliness and completeness on ties:
// collapse repeated whitespace, prefer mixed case over all-lowercase over
// ALL CAPS, then more words and greater rune length.
func contactNameQuality(name string) int {
	trimmed := strings.Join(strings.Fields(name), " ")
	if trimmed == "" {
		return 0
	}
	words := strings.Fields(trimmed)
	hasUpper := false
	hasLower := false
	for _, r := range trimmed {
		if unicode.IsLetter(r) {
			if unicode.IsUpper(r) {
				hasUpper = true
			}
			if unicode.IsLower(r) {
				hasLower = true
			}
		}
	}
	score := len(words)*100 + minInt(utf8.RuneCountInString(trimmed), 80)
	switch {
	case hasUpper && hasLower:
		score += 120
	case hasLower:
		score += 60
	}
	return score
}

func contactFallbackSortKey(c Contact) string {
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(c.Name)),
		strings.TrimSpace(c.Organization),
		strings.Join(NormalizeEmailList(c.Emails), ","),
		strings.Join(NormalizePhoneList(c.Phones), ","),
		strings.Join(NormalizeHandleList(c.Handles), ","),
		strings.TrimSpace(ContactUID(c)),
	}, "\x00")
}

func contactEqualIdentity(a, b Contact) bool {
	return contactFallbackSortKey(a) == contactFallbackSortKey(b)
}

func contactServiceID(c Contact) string {
	for _, src := range c.Sources {
		if s := strings.TrimSpace(src.Service); s != "" {
			return s
		}
	}
	return ""
}

func contactSourcesHaveExplicitUID(c Contact) bool {
	for _, src := range c.Sources {
		if extraBool(src.Extra, "explicit_uid") {
			return true
		}
	}
	return false
}

func extraBool(m map[string]any, key string) bool {
	if len(m) == 0 {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func parseAnyTime(v any) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		if !x.IsZero() {
			return x.UTC(), true
		}
	case *time.Time:
		if x != nil && !x.IsZero() {
			return x.UTC(), true
		}
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

func cloneContact(c Contact) Contact {
	out := c
	if c.Emails != nil {
		out.Emails = append([]string(nil), c.Emails...)
	}
	if c.Phones != nil {
		out.Phones = append([]string(nil), c.Phones...)
	}
	if c.Handles != nil {
		out.Handles = append([]string(nil), c.Handles...)
	}
	if c.Sources != nil {
		out.Sources = make([]ContactSource, len(c.Sources))
		for i, s := range c.Sources {
			cp := s
			if s.Emails != nil {
				cp.Emails = append([]string(nil), s.Emails...)
			}
			if s.Phones != nil {
				cp.Phones = append([]string(nil), s.Phones...)
			}
			if s.Extra != nil {
				cp.Extra = make(map[string]any, len(s.Extra))
				for k, v := range s.Extra {
					cp.Extra[k] = v
				}
			}
			out.Sources[i] = cp
		}
	}
	if c.Extra != nil {
		out.Extra = make(map[string]any, len(c.Extra))
		for k, v := range c.Extra {
			out.Extra[k] = v
		}
	}
	return out
}

func hasSharedString(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
