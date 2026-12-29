package kinds

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/library/search"
	"github.com/fudomunro/aegis/internal/shared"
)

func TestHygieneDedupe_UnicodeLongStringsAndEdgeBranches(t *testing.T) {
	// 1. Non-ASCII merchant/payee names exercise levenshteinRunes stack-buffer path (<=32 runes).
	if sim := editSimilarityAtLeast("Café Roma", "Caffe Roma", 0.7); sim < 0.79 {
		t.Fatalf("Unicode editSimilarityAtLeast(Café Roma, Caffe Roma) = %g, want >= 0.79", sim)
	}
	if sim := editSimilarityAtLeast("Müller GmbH", "Muller GmbH", 0.8); sim < 0.9 {
		t.Fatalf("Unicode editSimilarityAtLeast(Müller, Muller) = %g, want >= 0.9", sim)
	}
	// Exact Unicode match.
	if sim := editSimilarityAtLeast("東京カフェ", "東京カフェ", 0.9); sim != 1.0 {
		t.Fatalf("exact Unicode sim = %g, want 1.0", sim)
	}
	// Below threshold on Unicode path.
	if sim := editSimilarityAtLeast("Café Roma", "Tokyo Bar", 0.8); sim != 0 {
		t.Fatalf("dissimilar Unicode sim = %g, want 0", sim)
	}

	// 2. >32-rune ASCII and Unicode strings exercise heap allocation paths in editSimilarityAtLeast & levenshteinRunes.
	longA := "the-very-long-international-coffee-roastery-café-location-one"
	longB := "the-very-long-international-coffee-roastery-caffe-location-one"
	if sim := editSimilarityAtLeast(longA, longB, 0.9); sim < 0.95 {
		t.Fatalf("long Unicode sim = %g, want >= 0.95", sim)
	}
	longASCIIA := "the-very-long-ascii-merchant-payee-name-number-one-2026"
	longASCIIB := "the-very-long-ascii-merchant-payee-name-number-two-2026"
	if sim := editSimilarityAtLeast(longASCIIA, longASCIIB, 0.9); sim < 0.94 {
		t.Fatalf("long ASCII sim = %g, want >= 0.94", sim)
	}
	// Long dissimilar strings hit dist >= maxLen / below minSim on rune path.
	longDiffA := "completely-different-payee-name-alpha-beta-gamma-delta"
	longDiffB := "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	if sim := editSimilarityAtLeast(longDiffA, longDiffB, 0.5); sim != 0 {
		t.Fatalf("long dissimilar sim = %g, want 0", sim)
	}

	// 3. Empty strings, minSim==0, and L1 frequency early exit on ASCII path.
	if editSimilarityAtLeast("", "", 0) != 0 {
		t.Fatal("empty/empty must return 0")
	}
	if sim := editSimilarityAtLeast("abcd", "abc", 0); sim != 0.75 {
		t.Fatalf("minSim==0 sim = %g, want 0.75", sim)
	}
	if editSimilarityAtLeast("abcd", "wxyz", 0.5) != 0 {
		t.Fatal("disjoint ASCII letters must early-exit 0 via L1 bound")
	}
	if d := levenshteinRunes(nil, []rune("abc")); d != 3 {
		t.Fatalf("levenshteinRunes(nil, abc) = %d, want 3", d)
	}
	if d := levenshteinRunes([]rune("abc"), nil); d != 3 {
		t.Fatalf("levenshteinRunes(abc, nil) = %d, want 3", d)
	}

	// 4. FoldMerchantName extra store-prefix & keyword variants + >8 tokens heap path.
	if got := FoldMerchantName("Blue Bottle Loc 4"); got != "blue bottle" {
		t.Fatalf("FoldMerchantName loc = %q", got)
	}
	if got := FoldMerchantName("Blue Bottle Branch 12"); got != "blue bottle" {
		t.Fatalf("FoldMerchantName branch = %q", got)
	}
	if got := FoldMerchantName("PAYPAL : Netflix"); got != "netflix" {
		t.Fatalf("FoldMerchantName star prefix = %q", got)
	}
	if got := FoldMerchantName("SQ: Joe's Diner"); got != "joes diner" {
		t.Fatalf("FoldMerchantName prefix colon = %q", got)
	}
	manyA := []string{"w1", "w2", "w3", "w4", "w5", "w6", "w7", "w8", "w9", "w10"}
	manyB := []string{"w1", "w2", "w3", "w4", "w5", "w6", "w7", "w8", "w9", "w11"}
	if sim, ok := tokenSliceSimilarityAtLeast(manyA, manyB, 0.7); !ok || sim < 0.85 {
		t.Fatalf(">8 tokens similarity = (%g, %v)", sim, ok)
	}

	// 5. GroupDedupeCandidates transitive non-directly-matched pair score + non-ASCII grouping.
	groups := GroupDedupeCandidates([]DedupeCandidate{
		{ID: "a", Label: "Blue Bottle Coffee Shop"},
		{ID: "b", Label: "Blue Bottle Coffee Shop Downtown"},
		{ID: "c", Label: "Blue Bottle Shop Downtown"},
		{ID: "u1", Label: "Café Müller"},
		{ID: "u2", Label: "Cafe Muller"},
	}, DedupeOptions{Threshold: 0.7})
	if len(groups) < 2 {
		t.Fatalf("expected ASCII cluster + Unicode cluster, got %+v", groups)
	}
	// Threshold > 1 clamps to 1.0 so near-duplicate labels do not group.
	if got := GroupDedupeCandidates([]DedupeCandidate{{ID: "1", Label: "Alpha Cafe"}, {ID: "2", Label: "Alpha Cafes"}}, DedupeOptions{Threshold: 1.5}); got != nil {
		t.Fatalf("threshold > 1 clamped to 1.0 must not group near-matches, got %+v", got)
	}
}

func TestContactDedupe_PreviewTieBreaksUIDsAndDeepClone(t *testing.T) {
	// 1. SelectCanonicalContact empty -> zero value.
	if got := SelectCanonicalContact(nil); got.Name != "" || len(got.Emails) != 0 {
		t.Fatalf("SelectCanonicalContact(nil) = %+v", got)
	}

	// 2. SelectCanonicalContact tie-breakers: name quality (mixed > lower > ALL CAPS > empty),
	// lex name order, and ID order when field score, UID, timestamp, and quality tie.
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowPtr := now
	t0 := Contact{
		Name:    "ADA LOVELACE",
		Emails:  []string{"ada@example.com"},
		Extra:   map[string]any{"updated_at": nowPtr},
		Sources: []ContactSource{{Service: "google", ID: "id-z"}},
	}
	t1 := Contact{
		Name:    "ada lovelace",
		Emails:  []string{"ada@example.com"},
		Extra:   map[string]any{"last_modified": "2026-06-01T12:00:00Z"},
		Sources: []ContactSource{{Service: "google", ID: "id-m"}},
	}
	t2 := Contact{
		Name:    "Ada Lovelace",
		Emails:  []string{"ada@example.com"},
		Phones:  []string{"555-1"},
		Handles: []string{"ada"},
		Extra:   map[string]any{"modified_at": "2026-06-01T12:00:00Z"},
		Sources: []ContactSource{{Service: "google", ID: "id-a", Emails: []string{"ada@example.com"}, Phones: []string{"555-1"}, Extra: map[string]any{"k": "v"}}},
	}
	if best := SelectCanonicalContact([]Contact{t0, t1, t2}); best.Name != "Ada Lovelace" {
		t.Fatalf("SelectCanonicalContact mixed-case winner = %+v, want Ada Lovelace", best)
	}
	// Lexicographic & ID tie-break when name quality ties.
	lexA := Contact{Name: "Alice Smith", Emails: []string{"a@example.com"}, Extra: map[string]any{"updated": now}, Sources: []ContactSource{{Service: "s", ID: "2"}}}
	lexB := Contact{Name: "Bob Smith", Emails: []string{"b@example.com"}, Extra: map[string]any{"updated": "not-a-time"}, Sources: []ContactSource{{Service: "s", ID: "1"}}}
	if best := SelectCanonicalContact([]Contact{lexB, lexA}); best.Name != "Alice Smith" {
		t.Fatalf("lex tie-break winner = %+v, want Alice Smith", best)
	}
	// Same name + same quality -> lower ServiceLocalID wins.
	idA := Contact{Name: "Alex Kim", Emails: []string{"a@example.com"}, Sources: []ContactSource{{Service: "s", ID: "id-1"}}}
	idB := Contact{Name: "Alex Kim", Emails: []string{"a@example.com"}, Sources: []ContactSource{{Service: "s", ID: "id-2"}}}
	if best := SelectCanonicalContact([]Contact{idB, idA}); ContactServiceLocalID(best, "") != "id-1" {
		t.Fatalf("ID tie-break winner = %+v, want id-1", best)
	}

	// 3. MergeContactPreview fills blank Name & Organization, inherits durable UID + explicit_uid,
	// and propagates newer updated_at from duplicates.
	blankCanon := Contact{
		Emails:  []string{"ada@example.com"},
		Handles: []string{"ada"},
		Extra:   map[string]any{"updated_at": "2026-01-01T00:00:00Z"},
	}
	dup1 := Contact{
		Name:         "Ada Lovelace",
		Organization: "Analytical Engines",
		Emails:       []string{"ada@work.example"},
		Phones:       []string{"+15550100"},
		Extra: map[string]any{
			"uid":          "vcard-uid-1",
			"explicit_uid": true,
			"updated_at":   "2026-06-01T15:00:00Z",
		},
		Sources: []ContactSource{{
			Service: "carddav",
			ID:      "card-1",
			Extra:   map[string]any{"explicit_uid": true, "updated_at": "2026-06-02T00:00:00Z"},
		}},
	}
	merged := MergeContactPreview(blankCanon, []Contact{dup1})
	if merged.Name != "Ada Lovelace" || merged.Organization != "Analytical Engines" ||
		!HasDurableContactUID(merged) || ContactUID(merged) != "vcard-uid-1" ||
		len(merged.Emails) != 2 || len(merged.Phones) != 1 || len(merged.Handles) != 1 {
		t.Fatalf("MergeContactPreview = %+v", merged)
	}
	if gotTime := ContactUpdatedAt(merged); gotTime.Year() != 2026 || gotTime.Month() != 6 || gotTime.Day() != 2 {
		t.Fatalf("merged updated_at = %v, want 2026-06-02", gotTime)
	}

	// 4. ContactServiceLocalID fallbacks & HasDurableContactUID source vs Extra branches.
	if got := ContactServiceLocalID(Contact{Extra: map[string]any{"id": "ex-1"}}, "google"); got != "ex-1" {
		t.Fatalf("Extra[id] fallback = %q", got)
	}
	if got := ContactServiceLocalID(Contact{Extra: map[string]any{"resource_name": "people/r1"}}, ""); got != "people/r1" {
		t.Fatalf("Extra[resource_name] fallback = %q", got)
	}
	if got := ContactServiceLocalID(Contact{Extra: map[string]any{"uid": "u-1", "explicit_uid": true}}, ""); got != "u-1" {
		t.Fatalf("durable UID fallback = %q", got)
	}
	// HasDurableContactUID: uid matching src.ID is NOT durable; distinct from src.ID IS durable.
	filenameFallback := Contact{
		Extra:   map[string]any{"uid": "ada.vcf"},
		Sources: []ContactSource{{Service: "carddav", ID: "ada.vcf"}},
	}
	if HasDurableContactUID(filenameFallback) {
		t.Fatal("uid matching src.ID must not be treated as durable vCard UID")
	}
	srcDurable := Contact{
		Sources: []ContactSource{{Service: "carddav", ID: "ada.vcf", Extra: map[string]any{"uid": "real-vcard-uid"}}},
	}
	if !HasDurableContactUID(srcDurable) {
		t.Fatal("source Extra[uid] distinct from src.ID must be durable")
	}

	// 5. ContactFieldsDiffer across org, email, phone, handle.
	baseC := Contact{Name: "Ada", Organization: "Acme", Emails: []string{"a@x"}, Phones: []string{"555-1"}, Handles: []string{"ada"}}
	if ContactFieldsDiffer(baseC, baseC) {
		t.Fatal("identical contacts must not differ")
	}
	if !ContactFieldsDiffer(baseC, Contact{Organization: "Other"}) ||
		!ContactFieldsDiffer(baseC, Contact{Phones: []string{"555-2"}}) ||
		!ContactFieldsDiffer(baseC, Contact{Handles: []string{"ada2"}}) {
		t.Fatal("org/phone/handle changes must report ContactFieldsDiffer=true")
	}

	// 6. FindDuplicateContacts with RequireOrgOrEmailDomainOnName (sameOrg) and pure in-memory contacts.
	nameOpts := DefaultContactDedupeOptions()
	nameOpts.MatchNames = true
	nameOpts.RequireOrgOrEmailDomainOnName = true
	nameOpts.RequireOrganizationOnName = false
	pureDups := FindDuplicateContacts([]Contact{
		{Name: "Sam Lee", Organization: "Acme", Emails: []string{"sam@acme.example"}},
		{Name: "Sam Lee", Organization: "Acme", Emails: []string{"lee@other.example"}},
		{Name: "Sam Lee", Organization: "Other", Emails: []string{"sam@gmail.com"}},
	}, nameOpts)
	if len(pureDups) != 1 || len(pureDups[0].Contacts) != 2 {
		t.Fatalf("pure in-memory org match = %+v, want 1 group with 2 contacts", pureDups)
	}

	// 7. cloneContact deep-copies every mutable slice/map so mutations never leak.
	cloned := cloneContact(t2)
	cloned.Emails[0] = "mutated@x"
	cloned.Phones[0] = "mutated"
	cloned.Extra["k2"] = "mut"
	cloned.Sources[0].Extra["k"] = "mut"
	if t2.Emails[0] == "mutated@x" || t2.Sources[0].Extra["k"] == "mut" {
		t.Fatal("cloneContact must deep-copy Emails, Phones, Extra, and Sources")
	}
}

type searchTestHost struct {
	*convergeStubHost
	grants   shared.GrantMap
	services []ServiceView
	audits   []AccessEvent
}

func (h *searchTestHost) Grants(*http.Request) (shared.GrantMap, Principal) {
	return h.grants, PrincipalOwner
}
func (h *searchTestHost) Services() []ServiceView              { return h.services }
func (h *searchTestHost) RecordAccess(_ *http.Request, ev AccessEvent) { h.audits = append(h.audits, ev) }

func TestAggregateRunSearch_CacheHitLocalSourceAndErrorPaths(t *testing.T) {
	idx, err := search.Open(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// Seed index with a valid local-archive doc AND a corrupt-payload doc AND a remote doc.
	if err := idx.Upsert("documents", "", []shared.SearchDocument{
		{
			ItemID:   "doc-local",
			Title:    "Lease Agreement",
			Body:     "apartment lease",
			Services: []string{"paperless-local"},
			Payload:  json.RawMessage(`{"title":"Lease Agreement"}`),
		},
		{
			ItemID:   "doc-corrupt",
			Title:    "Lease Corrupt",
			Body:     "apartment lease",
			Services: []string{"paperless-local"},
			Payload:  json.RawMessage(`{not-valid-json`),
		},
		{
			ItemID:   "doc-hidden",
			Title:    "Lease Secret",
			Body:     "apartment lease",
			Services: []string{"other-svc"},
			Payload:  json.RawMessage(`{"title":"Lease Secret"}`),
		},
	}); err != nil {
		t.Fatal(err)
	}

	cache := shared.NewCache()
	eng := &Engine{search: idx, cache: cache}

	kind := BuiltinKindByID("documents")

	// 1. Denied targets -> 403 + deny audit; no targets -> 404.
	deniedHost := &searchTestHost{
		convergeStubHost: newConvergeStubHost(nil),
		grants:           shared.GrantMap{},
	}
	req := httptest.NewRequest(http.MethodGet, "/me/documents?q=lease", nil)
	w := httptest.NewRecorder()
	runSearch(deniedHost, eng, w, req, Spec[Document]{
		Kind: *kind,
		Targets: func(*http.Request) ([]NamedLister[Document], []string) {
			return nil, []string{"docs"}
		},
	}, "lease", PageRequest{}, "agent1")
	if w.Code != http.StatusForbidden {
		t.Fatalf("denied search = %d, want 403", w.Code)
	}
	w = httptest.NewRecorder()
	runSearch(deniedHost, eng, w, req, Spec[Document]{
		Kind: *kind,
		Targets: func(*http.Request) ([]NamedLister[Document], []string) {
			return nil, nil
		},
	}, "lease", PageRequest{}, "agent1")
	if w.Code != http.StatusNotFound {
		t.Fatalf("empty targets search = %d, want 404", w.Code)
	}

	// 2. Local source readable (unconfigured local archive allowed; unconfigured non-local dropped; corrupt JSON skipped) + Cache HIT on second call!
	localHost := &searchTestHost{
		convergeStubHost: newConvergeStubHost(nil),
		grants:           shared.GrantMap{"documents": shared.AccessRead},
		services:         []ServiceView{{ID: "other-svc"}},
	}
	localSpec := Spec[Document]{
		Kind:     *kind,
		CacheKey: "test-docs-search",
		Targets: func(*http.Request) ([]NamedLister[Document], []string) {
			return []NamedLister[Document]{{ID: "mail-archive", Local: true}}, nil
		},
		Encode: func(items []Document, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			return map[string]any{"count": len(items), "items": items}
		},
	}

	w1 := httptest.NewRecorder()
	runSearch(localHost, eng, w1, req, localSpec, "lease", PageRequest{}, "agent1")
	if w1.Code != http.StatusOK || w1.Header().Get("X-Aegis-Cache") != "miss" {
		t.Fatalf("first search = %d cache=%q body=%s", w1.Code, w1.Header().Get("X-Aegis-Cache"), w1.Body.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(w1.Body.Bytes(), &parsed); err != nil || parsed["count"] != float64(1) {
		t.Fatalf("search filtered/corrupt result = %s, want count=1", w1.Body.String())
	}

	// Second identical query hits cache and records CacheHit audit!
	w2 := httptest.NewRecorder()
	runSearch(localHost, eng, w2, req, localSpec, "lease", PageRequest{}, "agent1")
	if w2.Code != http.StatusOK || w2.Header().Get("X-Aegis-Cache") != "hit" {
		t.Fatalf("second search = %d cache=%q, want 200 hit", w2.Code, w2.Header().Get("X-Aegis-Cache"))
	}
	if len(localHost.audits) == 0 || localHost.audits[len(localHost.audits)-1].Cache != CacheHit {
		t.Fatalf("expected CacheHit access audit, got %+v", localHost.audits)
	}

	// Direct unit checks of searchHitReadable edge cases.
	if searchHitReadable(nil, map[string]bool{}, map[string]bool{}, true) {
		t.Fatal("empty services must not be readable")
	}
	if !searchHitReadable([]string{"local-arch"}, map[string]bool{}, map[string]bool{"configured": true}, true) {
		t.Fatal("unconfigured local archive source must be readable when localSource=true")
	}
	if searchHitReadable([]string{"configured"}, map[string]bool{}, map[string]bool{"configured": true}, true) {
		t.Fatal("configured unreadable non-local source must NOT be readable")
	}
}
