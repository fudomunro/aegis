package kinds

import (
	"fmt"
	"reflect"
	"runtime"
	"testing"
)

func TestNormalizeDedupeLabel(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"Blue Bottle Coffee", "blue bottle coffee"},
		{"  Joe's Pizza, LLC! ", "joes pizza llc"},
		{"Joes Pizza", "joes pizza"},
		{"Blue-Bottle  #42", "blue bottle 42"},
		{"AT&T Store", "at t store"},
		{"Café Roma", "café roma"},
	}
	for _, tc := range cases {
		if got := NormalizeDedupeLabel(tc.in); got != tc.want {
			t.Errorf("NormalizeDedupeLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFoldMerchantName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"SQ *Blue Bottle Coffee", "blue bottle coffee"},
		{"sq*blue bottle coffee", "blue bottle coffee"},
		{"TST* Joe's Pizza, LLC", "joes pizza"},
		{"PAYPAL *Netflix Inc.", "netflix"},
		{"PP* Netflix", "netflix"},
		{"CHECKCARD  Blue Bottle Store 12", "blue bottle"},
		{"POS DEBIT SQ *Blue Bottle Coffee #04812", "blue bottle coffee"},
		{"7-Eleven #4021", "7 eleven"},
		{"Starbucks Corp.", "starbucks"},
		{"CO", "co"},
		{"Store 123", "store 123"},
	}
	for _, tc := range cases {
		if got := FoldMerchantName(tc.in); got != tc.want {
			t.Errorf("FoldMerchantName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTokenSimilarity_SymmetricAndBounded(t *testing.T) {
	cases := []struct {
		a, b string
		want float64
	}{
		{"", "", 0},
		{"Blue Bottle", "", 0},
		{"Blue Bottle Coffee", "Blue Bottle Coffee", 1.0},
		{"Joe's Pizza", "Joes Pizza", 1.0},
		{"Blue Bottle Coffee", "Blue Bottle", 0.8},
		{"Blue Bottle Coffee", "Blue Bottle Cafe", 4.0 / 6.0},
		{"Cafe Roma", "Cafe Milano", 0.5},
		{"Jon Smith", "John Smith", 0.875},
		{"Starbucks", "Starbcks", 1.0 - 1.0/9.0},
		{"Starbucks", "Target", 0},
	}
	for _, tc := range cases {
		got := TokenSimilarity(tc.a, tc.b)
		rev := TokenSimilarity(tc.b, tc.a)
		if absFloat(got-tc.want) > 1e-9 {
			t.Errorf("TokenSimilarity(%q, %q) = %g, want %g", tc.a, tc.b, got, tc.want)
		}
		if absFloat(got-rev) > 1e-9 {
			t.Errorf("asymmetric TokenSimilarity(%q, %q): %g vs %g", tc.a, tc.b, got, rev)
		}
	}
}

func TestDedupeLabelSimilarityAndNamesSimilar(t *testing.T) {
	if !NamesSimilar("SQ *Blue Bottle Coffee", "Blue Bottle Coffee #42", 0, true) {
		t.Fatal("merchant-folded labels should match at default threshold")
	}
	if NamesSimilar("SQ *Blue Bottle Coffee", "Blue Bottle Coffee #42", 1.0, false) {
		t.Fatal("unfolded merchant prefix + store number should not match at 1.0")
	}
	if NamesSimilar("", "Blue Bottle", 0.5, true) {
		t.Fatal("empty name should not match")
	}
	if !NamesSimilar("Blue Bottle Coffee", "Blue Bottle", 0.8, false) {
		t.Fatal("0.8 token similarity should pass 0.8 threshold")
	}
	if NamesSimilar("Blue Bottle Coffee", "Blue Bottle", 0.9, false) {
		t.Fatal("0.8 token similarity should fail 0.9 threshold")
	}
	if got := DedupeLabelSimilarity("Blue Bottle", "Blue Bottle", false); got != 1.0 {
		t.Fatalf("exact = %g", got)
	}
	if toks := DedupeTokens("", true); toks != nil {
		t.Fatalf("empty tokens = %v", toks)
	}
}

func TestGroupDedupeCandidates(t *testing.T) {
	cands := []DedupeCandidate{
		{ID: "p3", Label: "Blue Bottle Coffee #42"},
		{ID: "p1", Label: "SQ *Blue Bottle Coffee"},
		{ID: "p2", Label: "Blue Bottle"},
		{ID: "p4", Label: "Target"},
		{ID: "p5", Label: "Target Store 101"},
		{ID: "p6", Label: "Completely Unique"},
	}

	opts := DedupeOptions{FoldMerchant: true, Threshold: 0.8, PreferredID: "p2"}
	groups := GroupDedupeCandidates(cands, opts)
	if len(groups) != 2 {
		t.Fatalf("groups = %d, want 2: %+v", len(groups), groups)
	}

	// Group 1: Blue Bottle cluster (p1, p2, p3) sorted by ID, canonical = p2 (PreferredID).
	g1 := groups[0]
	if len(g1.Items) != 3 || g1.Items[0].ID != "p1" || g1.Items[1].ID != "p2" || g1.Items[2].ID != "p3" {
		t.Fatalf("g1 items = %+v", g1.Items)
	}
	if g1.Canonical.ID != "p2" {
		t.Fatalf("g1 canonical = %q, want p2", g1.Canonical.ID)
	}
	if g1.MatchBasis != DedupeMatchFoldedLabel {
		t.Fatalf("g1 basis = %q, want %q", g1.MatchBasis, DedupeMatchFoldedLabel)
	}
	if g1.Score < 0.8 {
		t.Fatalf("g1 score = %g", g1.Score)
	}

	// Group 2: Target cluster (p4, p5), canonical = p4 (lowest ID).
	g2 := groups[1]
	if len(g2.Items) != 2 || g2.Items[0].ID != "p4" || g2.Items[1].ID != "p5" || g2.Canonical.ID != "p4" {
		t.Fatalf("g2 = %+v", g2)
	}

	// Order independence: reversing input yields identical groups.
	rev := make([]DedupeCandidate, len(cands))
	for i := range cands {
		rev[i] = cands[len(cands)-1-i]
	}
	revGroups := GroupDedupeCandidates(rev, opts)
	if !reflect.DeepEqual(groups, revGroups) {
		t.Fatalf("order-dependent groups:\n%+v\nvs\n%+v", groups, revGroups)
	}

	// Duplicate IDs (first wins) and empty IDs (skipped).
	withDups := append(append([]DedupeCandidate{}, cands...),
		DedupeCandidate{ID: "p1", Label: "duplicate-id-ignored"},
		DedupeCandidate{ID: "", Label: "empty-id-skipped"},
	)
	if dupGroups := GroupDedupeCandidates(withDups, opts); !reflect.DeepEqual(groups, dupGroups) {
		t.Fatalf("duplicate/empty ids altered groups:\n%+v\nvs\n%+v", groups, dupGroups)
	}

	// Exact Key match takes precedence and reports exact_key.
	keyGroups := GroupDedupeCandidates([]DedupeCandidate{
		{ID: "c2", Label: "Bob", Key: "bob@example.com"},
		{ID: "c1", Label: "Robert Smith", Key: "BOB@example.com"},
	}, DedupeOptions{})
	if len(keyGroups) != 1 || keyGroups[0].MatchBasis != DedupeMatchExactKey || keyGroups[0].Score != 1.0 {
		t.Fatalf("keyGroups = %+v", keyGroups)
	}

	// Empty / singleton returns nil.
	if GroupDedupeCandidates(nil, DedupeOptions{}) != nil {
		t.Fatal("nil should yield nil")
	}
	if GroupDedupeCandidates([]DedupeCandidate{{ID: "only", Label: "One"}}, DedupeOptions{}) != nil {
		t.Fatal("single candidate should yield nil")
	}
}

func TestHygieneOpportunityFingerprint(t *testing.T) {
	a := HygieneOpportunityFingerprint("Example-Svc", "Duplicate-Payees", []string{"p3", "p1", "p2", "p1"})
	b := HygieneOpportunityFingerprint("example-svc", "duplicate-payees", []string{"p1", "p2", "p3"})
	if a != b || len(a) != 64 {
		t.Fatalf("fingerprint mismatch or bad length: %q vs %q", a, b)
	}
	diffCheck := HygieneOpportunityFingerprint("example-svc", "other-check", []string{"p1", "p2", "p3"})
	if a == diffCheck {
		t.Fatal("different check_id must produce different fingerprint")
	}
	diffItems := HygieneOpportunityFingerprint("example-svc", "duplicate-payees", []string{"p1", "p2", "p4"})
	if a == diffItems {
		t.Fatal("different item set must produce different fingerprint")
	}

	// Length-prefixed framing avoids boundary collisions.
	k1 := HygieneFingerprintKey("svc", "chk", "ab", "c")
	k2 := HygieneFingerprintKey("svc", "chk", "a", "bc")
	if k1 == k2 {
		t.Fatal("boundary shift must not collide")
	}
}

// sparseDedupeCandidates builds n distinct 5-letter words whose pairwise edit
// distance is at least 2 (similarity <= 0.6 < 0.8), so every item is a
// singleton (worst case for quadratic edge allocations).
func sparseDedupeCandidates(n int) []DedupeCandidate {
	out := make([]DedupeCandidate, n)
	var buf [5]byte
	for i := 0; i < n; i++ {
		d0 := i % 10
		d1 := (i / 10) % 10
		d2 := (i / 100) % 10
		d3 := (i / 1000) % 10
		d4 := (d0 + 2*d1 + 3*d2 + 4*d3) % 11
		buf[0] = byte('a' + d0)
		buf[1] = byte('a' + d1)
		buf[2] = byte('a' + d2)
		buf[3] = byte('a' + d3)
		buf[4] = byte('a' + d4)
		out[i] = DedupeCandidate{
			ID:    fmt.Sprintf("item-%05d", i),
			Label: string(buf[:]),
		}
	}
	return out
}

func TestGroupDedupeCandidates_SparseLinearMemory(t *testing.T) {
	opts := DedupeOptions{Threshold: 0.8}
	measure := func(n int) (uint64, uint64) {
		cands := sparseDedupeCandidates(n)
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		groups := GroupDedupeCandidates(cands, opts)
		runtime.ReadMemStats(&after)
		if len(groups) != 0 {
			t.Fatalf("sparse distinct input (n=%d) yielded %d groups, want 0", n, len(groups))
		}
		return after.TotalAlloc - before.TotalAlloc, after.Mallocs - before.Mallocs
	}

	bytes1k, allocs1k := measure(1000)
	bytes2k, allocs2k := measure(2000)

	// A quadratic edgeInfo matrix at n=2000 allocates ~96 MB; linear storage
	// stays well under 4 MB.
	const maxAllowed1kBytes = 2 << 20
	const maxAllowed2kBytes = 4 << 20
	if bytes1k > maxAllowed1kBytes {
		t.Fatalf("GroupDedupeCandidates(1k sparse) allocated %d bytes (limit %d)", bytes1k, maxAllowed1kBytes)
	}
	if bytes2k > maxAllowed2kBytes {
		t.Fatalf("GroupDedupeCandidates(2k sparse) allocated %d bytes (limit %d)", bytes2k, maxAllowed2kBytes)
	}
	// Doubling n from 1k to 2k should roughly double allocations (linear),
	// not quadruple them (quadratic).
	if allocs1k > 0 && allocs2k > allocs1k*3 {
		t.Fatalf("allocations grew super-linearly: 1k=%d allocs, 2k=%d allocs", allocs1k, allocs2k)
	}
}

func BenchmarkGroupDedupeCandidates_Sparse10k(b *testing.B) {
	cands := sparseDedupeCandidates(10000)
	opts := DedupeOptions{Threshold: 0.8}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if groups := GroupDedupeCandidates(cands, opts); len(groups) != 0 {
			b.Fatalf("unexpected groups: %d", len(groups))
		}
	}
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
