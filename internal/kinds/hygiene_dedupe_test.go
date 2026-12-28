package kinds

import (
	"reflect"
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

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
