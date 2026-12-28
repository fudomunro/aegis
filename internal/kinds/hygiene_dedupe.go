package kinds

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/fudomunro/aegis/internal/shared"
)

// Shared deduplication primitives for data hygiene (issue #433). Pure,
// domain-level normalization, similarity, candidate grouping, and
// deterministic opportunity fingerprinting so connectors serving the same
// library kind share consistent matching behavior.

// DefaultDedupeThreshold is the default similarity threshold in [0, 1] used
// when grouping duplicate candidates by label similarity.
const DefaultDedupeThreshold = 0.8

// Token-match thresholds recorded on DedupeGroup.MatchBasis.
const (
	DedupeMatchExactKey         = "exact_key"
	DedupeMatchExactLabel       = "exact_label"
	DedupeMatchFoldedLabel      = "folded_label"
	DedupeMatchTokenSimilarity  = "token_similarity"
	dedupeMinTokenEditThreshold = 0.75
)

var merchantPrefixPhrases = []string{
	"debit card purchase",
	"pos debit purchase",
	"debit purchase",
	"card purchase",
	"pos debit",
	"pos purchase",
	"debit card",
	"credit card",
	"check card",
	"checkcard",
	"visa purchase",
	"visa debit",
	"mc purchase",
	"mastercard purchase",
	"mastercard",
	"recurring debit",
	"ach debit",
	"ach credit",
	"dbt crd",
	"paypal",
	"visa",
	"pos",
	"ach",
	"tst",
	"sq",
	"pp",
	"sp",
	"in",
	"mc",
}

// merchantStarPrefixPhrases are payment-processor prefixes stripped only when
// followed by "*" or ":" (so genuine merchant names like "Square" or "Google"
// are never stripped unless tagged as a card-processor prefix).
var merchantStarPrefixPhrases = []string{
	"apple pay",
	"square",
	"google",
	"stripe",
	"clover",
	"sumup",
	"toast",
	"venmo",
	"clv",
	"wpy",
	"par",
	"dd",
	"bt",
	"py",
	"iz",
}

var merchantTrailingProcessorTokens = map[string]bool{
	"pos":        true,
	"debit":      true,
	"purchase":   true,
	"checkcard":  true,
	"visa":       true,
	"mastercard": true,
	"ach":        true,
	"recurring":  true,
}

var merchantLegalSuffixes = map[string]bool{
	"inc":          true,
	"incorporated": true,
	"llc":          true,
	"ltd":          true,
	"limited":      true,
	"corp":         true,
	"corporation":  true,
	"co":           true,
	"company":      true,
}

// NormalizeDedupeLabel lowercases raw, removes apostrophes (so "Joe's" folds
// to "joes" alongside "Joes"), replaces remaining punctuation with spaces,
// and collapses whitespace.
func NormalizeDedupeLabel(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r == '\'' || r == '\u2019' || r == '`':
			// Drop apostrophes inside words so "Joe's" and "Joes" align.
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// FoldMerchantName normalizes a merchant or payee label and folds common
// payment-processor prefixes (e.g. "SQ *", "TST*", "PAYPAL *", "CHECKCARD"),
// trailing store numbers ("#04812", "store 12"), and corporate suffixes
// (", LLC", "Inc.").
func FoldMerchantName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}

	// Strip leading payment-processor / bank prefixes in a fixpoint loop so
	// stacked prefixes like "POS DEBIT SQ *Coffee" fold cleanly.
	for changed := true; changed && s != ""; {
		changed = false
		for _, prefix := range merchantPrefixPhrases {
			// Match "<prefix>*", "<prefix>:", "<prefix> *", or "<prefix> " at start.
			if strings.HasPrefix(s, prefix+"*") {
				rest := strings.TrimLeft(s[len(prefix)+1:], " \t-:")
				if rest != "" {
					s = rest
					changed = true
					break
				}
			}
			if strings.HasPrefix(s, prefix+":") && len(prefix) >= 2 {
				rest := strings.TrimLeft(s[len(prefix)+1:], " \t*-:")
				if rest != "" {
					s = rest
					changed = true
					break
				}
			}
			if strings.HasPrefix(s, prefix+" ") {
				rest := strings.TrimLeft(s[len(prefix)+1:], " \t*-:")
				if rest != "" {
					s = rest
					changed = true
					break
				}
			}
		}
		if changed {
			continue
		}
		for _, prefix := range merchantStarPrefixPhrases {
			if strings.HasPrefix(s, prefix+"*") {
				rest := strings.TrimLeft(s[len(prefix)+1:], " \t-:")
				if rest != "" {
					s = rest
					changed = true
					break
				}
			}
			if strings.HasPrefix(s, prefix+" *") {
				rest := strings.TrimLeft(s[len(prefix)+2:], " \t-:")
				if rest != "" {
					s = rest
					changed = true
					break
				}
			}
			if strings.HasPrefix(s, prefix+":") {
				rest := strings.TrimLeft(s[len(prefix)+1:], " \t*-:")
				if rest != "" {
					s = rest
					changed = true
					break
				}
			}
		}
	}

	// Strip trailing "#1234" or "# 1234" store numbers before punctuation folding.
	words := strings.Fields(s)
	for len(words) >= 2 && isStoreNumberToken(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	if len(words) >= 3 && isStoreKeyword(words[len(words)-2]) && isAllDigits(words[len(words)-1]) {
		words = words[:len(words)-2]
	}

	norm := NormalizeDedupeLabel(strings.Join(words, " "))
	toks := strings.Fields(norm)

	// Strip trailing bank/card processor suffixes (e.g. "Blue Bottle POS Debit")
	// and corporate suffixes (e.g. ", LLC", "Inc.").
	for len(toks) > 1 && merchantTrailingProcessorTokens[toks[len(toks)-1]] {
		toks = toks[:len(toks)-1]
	}
	toks = stripTrailingLegalSuffixes(toks)
	return strings.Join(toks, " ")
}

func isStoreNumberToken(tok string) bool {
	if !strings.HasPrefix(tok, "#") || len(tok) < 2 {
		return false
	}
	return isAllDigits(tok[1:])
}

func isStoreKeyword(tok string) bool {
	return tok == "store" || tok == "loc" || tok == "location" || tok == "branch" || tok == "#"
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func stripTrailingLegalSuffixes(toks []string) []string {
	for len(toks) > 1 && merchantLegalSuffixes[toks[len(toks)-1]] {
		toks = toks[:len(toks)-1]
	}
	return toks
}

// DedupeTokens splits raw into normalized tokens (using FoldMerchantName when
// foldMerchant is true, otherwise NormalizeDedupeLabel).
func DedupeTokens(raw string, foldMerchant bool) []string {
	var norm string
	if foldMerchant {
		norm = FoldMerchantName(raw)
	} else {
		norm = NormalizeDedupeLabel(raw)
	}
	if norm == "" {
		return nil
	}
	return strings.Fields(norm)
}

// TokenSimilarity computes a symmetric similarity score in [0, 1] between two
// labels using normalized tokens. Exact tokens score 1.0; close single-word
// typos within each pair score their normalized edit similarity when at least
// dedupeMinTokenEditThreshold (0.75). Returns 0 when either input is empty.
func TokenSimilarity(a, b string) float64 {
	ta := strings.Fields(NormalizeDedupeLabel(a))
	tb := strings.Fields(NormalizeDedupeLabel(b))
	return tokenSliceSimilarity(ta, tb)
}

func tokenSliceSimilarity(ta, tb []string) float64 {
	score, _ := tokenSliceSimilarityAtLeast(ta, tb, 0)
	return score
}

func tokenSliceSimilarityAtLeast(ta, tb []string, minScore float64) (float64, bool) {
	if len(ta) == 0 || len(tb) == 0 {
		return 0, false
	}
	if len(ta) == len(tb) {
		equal := true
		for i := range ta {
			if ta[i] != tb[i] {
				equal = false
				break
			}
		}
		if equal {
			return 1.0, 1.0 >= minScore
		}
	}
	// Upper bound: each matched token pair contributes at most 1.0.
	minLen := len(ta)
	if len(tb) < minLen {
		minLen = len(tb)
	}
	denom := float64(len(ta) + len(tb))
	if maxPossible := (2 * float64(minLen)) / denom; maxPossible < minScore {
		return 0, false
	}
	// Single-token fast path avoids pair-matching overhead and allocations.
	// Both the configured minScore and the per-token 0.75 floor must hold.
	if len(ta) == 1 && len(tb) == 1 {
		req := minScore
		if req < dedupeMinTokenEditThreshold {
			req = dedupeMinTokenEditThreshold
		}
		sc := wordSimilarityAtLeast(ta[0], tb[0], req)
		if sc < req {
			return 0, false
		}
		return sc, true
	}

	// Greedy optimal pair matching (m, n for labels are tiny) using stack-backed
	// scratch buffers so sparse pair comparisons allocate zero heap memory.
	type tokenPair struct {
		i, j  int
		score float64
	}
	var pairBuf [16]tokenPair
	pairs := pairBuf[:0]
	for i := range ta {
		for j := range tb {
			if sc := wordSimilarityAtLeast(ta[i], tb[j], dedupeMinTokenEditThreshold); sc >= dedupeMinTokenEditThreshold {
				pairs = append(pairs, tokenPair{i: i, j: j, score: sc})
			}
		}
	}
	if len(pairs) == 0 {
		return 0, false
	}
	if len(pairs) > 1 {
		slices.SortFunc(pairs, func(a, b tokenPair) int {
			if a.score != b.score {
				if a.score > b.score {
					return -1
				}
				return 1
			}
			if a.i != b.i {
				if a.i < b.i {
					return -1
				}
				return 1
			}
			if a.j < b.j {
				return -1
			}
			if a.j > b.j {
				return 1
			}
			return 0
		})
	}

	var usedABuf, usedBBuf [8]bool
	var usedA, usedB []bool
	if len(ta) <= len(usedABuf) {
		usedA = usedABuf[:len(ta)]
	} else {
		usedA = make([]bool, len(ta))
	}
	if len(tb) <= len(usedBBuf) {
		usedB = usedBBuf[:len(tb)]
	} else {
		usedB = make([]bool, len(tb))
	}
	var matchedSum float64
	for _, p := range pairs {
		if usedA[p.i] || usedB[p.j] {
			continue
		}
		usedA[p.i] = true
		usedB[p.j] = true
		matchedSum += p.score
	}
	score := (2 * matchedSum) / denom
	if score > 1.0 {
		score = 1.0
	}
	if score < minScore {
		return 0, false
	}
	return score, true
}

func wordSimilarityAtLeast(a, b string, minSim float64) float64 {
	if a == "" || b == "" {
		return 0
	}
	if a == b {
		return 1.0
	}
	return editSimilarityAtLeast(a, b, minSim)
}

func editSimilarityAtLeast(a, b string, minSim float64) float64 {
	la := utf8.RuneCountInString(a)
	lb := utf8.RuneCountInString(b)
	maxLen := la
	if lb > maxLen {
		maxLen = lb
	}
	if maxLen == 0 {
		return 0
	}
	// Length difference is a lower bound on Levenshtein distance.
	minLen := la
	if lb < minLen {
		minLen = lb
	}
	if maxPossible := float64(minLen) / float64(maxLen); maxPossible < minSim {
		return 0
	}

	if isASCIIString(a) && isASCIIString(b) && maxLen <= 32 {
		if minSim > 0 {
			maxAllowedDist := int(math.Floor((1.0-minSim)*float64(maxLen) + 1e-9))
			if absInt(la-lb) > maxAllowedDist {
				return 0
			}
			// Exact multiset lower bound on Levenshtein distance: each edit
			// changes the character-frequency L1 distance by at most 2, so
			// levenshtein(a, b) >= ceil(L1(a, b) / 2).
			var freq [128]int8
			for i := 0; i < len(a); i++ {
				freq[a[i]]++
			}
			for i := 0; i < len(b); i++ {
				freq[b[i]]--
			}
			var l1 int
			for _, d := range freq {
				if d < 0 {
					l1 -= int(d)
				} else {
					l1 += int(d)
				}
			}
			if (l1+1)/2 > maxAllowedDist {
				return 0
			}
		}
		dist := levenshteinASCII(a, b)
		if dist >= maxLen {
			return 0
		}
		sim := 1.0 - float64(dist)/float64(maxLen)
		if sim < minSim {
			return 0
		}
		return sim
	}

	var bufA, bufB [32]rune
	var ra, rb []rune
	if la <= len(bufA) {
		ra = bufA[:0]
		for _, r := range a {
			ra = append(ra, r)
		}
	} else {
		ra = []rune(a)
	}
	if lb <= len(bufB) {
		rb = bufB[:0]
		for _, r := range b {
			rb = append(rb, r)
		}
	} else {
		rb = []rune(b)
	}

	dist := levenshteinRunes(ra, rb)
	if dist >= maxLen {
		return 0
	}
	sim := 1.0 - float64(dist)/float64(maxLen)
	if sim < minSim {
		return 0
	}
	return sim
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func levenshteinASCII(a, b string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	var prevBuf, currBuf [33]int
	prev := prevBuf[:len(b)+1]
	curr := currBuf[:len(b)+1]
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

func levenshteinRunes(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	var prevBuf, currBuf [33]int
	var prev, curr []int
	if len(b) < len(prevBuf) {
		prev = prevBuf[:len(b)+1]
		curr = currBuf[:len(b)+1]
	} else {
		prev = make([]int, len(b)+1)
		curr = make([]int, len(b)+1)
	}
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

// DedupeLabelSimilarity computes token similarity in [0, 1] between a and b,
// applying merchant folding to both inputs when foldMerchant is true.
func DedupeLabelSimilarity(a, b string, foldMerchant bool) float64 {
	return tokenSliceSimilarity(DedupeTokens(a, foldMerchant), DedupeTokens(b, foldMerchant))
}

// NamesSimilar reports whether a and b meet the similarity threshold in (0, 1]
// (defaulting to DefaultDedupeThreshold when threshold <= 0).
func NamesSimilar(a, b string, threshold float64, foldMerchant bool) bool {
	ta := DedupeTokens(a, foldMerchant)
	tb := DedupeTokens(b, foldMerchant)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	if threshold <= 0 {
		threshold = DefaultDedupeThreshold
	}
	if threshold > 1 {
		threshold = 1
	}
	return tokenSliceSimilarity(ta, tb) >= threshold
}

// DedupeCandidate is one service-local record considered for duplicate grouping.
type DedupeCandidate struct {
	ID    string
	Label string
	Key   string // optional explicit exact-match key (e.g. email or phone)
}

// DedupeOptions configures duplicate candidate grouping.
type DedupeOptions struct {
	FoldMerchant bool
	Threshold    float64 // minimum similarity in (0, 1]; defaults to DefaultDedupeThreshold
	PreferredID  string  // optional candidate ID to prefer as Canonical when present in a group
}

// DedupeGroup is one cluster of two or more duplicate candidates.
type DedupeGroup struct {
	Items      []DedupeCandidate
	Canonical  DedupeCandidate
	Score      float64
	MatchBasis string
}

// GroupDedupeCandidates clusters duplicate candidates deterministically.
// Input order does not affect group membership, item ordering, canonical
// selection (unless PreferredID is used), or group ordering.
func GroupDedupeCandidates(candidates []DedupeCandidate, opts DedupeOptions) []DedupeGroup {
	if len(candidates) < 2 {
		return nil
	}
	threshold := opts.Threshold
	if threshold <= 0 {
		threshold = DefaultDedupeThreshold
	}
	if threshold > 1 {
		threshold = 1
	}

	// Deduplicate input by ID (first occurrence wins) and sort by ID for
	// deterministic, input-order-independent clustering.
	byID := make(map[string]DedupeCandidate, len(candidates))
	for _, c := range candidates {
		c.ID = strings.TrimSpace(c.ID)
		if c.ID == "" {
			continue
		}
		if _, exists := byID[c.ID]; !exists {
			c.Label = strings.TrimSpace(c.Label)
			c.Key = strings.TrimSpace(c.Key)
			byID[c.ID] = c
		}
	}
	if len(byID) < 2 {
		return nil
	}
	items := make([]DedupeCandidate, 0, len(byID))
	for _, c := range byID {
		items = append(items, c)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })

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

	foldedTokens := make([][]string, n)
	foldedLabels := make([]string, n)
	normLabels := make([]string, n)
	normKeys := make([]string, n)
	tokenMasks := make([]uint64, n)
	allASCIITokens := make([]bool, n)
	for i, c := range items {
		foldedTokens[i] = DedupeTokens(c.Label, opts.FoldMerchant)
		foldedLabels[i] = strings.Join(foldedTokens[i], " ")
		normLabels[i] = NormalizeDedupeLabel(c.Label)
		normKeys[i] = strings.ToLower(c.Key)
		mask, ok := asciiTokensMask(foldedTokens[i])
		tokenMasks[i] = mask
		allASCIITokens[i] = ok
	}

	// Pass 1: union exact key / label / folded-label matches in O(n), then
	// union token-similarity matches without allocating an n×n edge matrix.
	// Pairwise scores and match bases are recomputed only within final
	// non-singleton components below.
	unionExactBuckets(n, normKeys, normLabels, foldedLabels, union)

	for i := 0; i < n; i++ {
		ti := foldedTokens[i]
		if len(ti) == 0 {
			continue
		}
		ai := allASCIITokens[i]
		mi := tokenMasks[i]
		for j := i + 1; j < n; j++ {
			if len(foldedTokens[j]) == 0 {
				continue
			}
			// Two non-empty ASCII token sets sharing zero characters have
			// Levenshtein distance == maxLen on every pair of tokens, so
			// token similarity is guaranteed 0.
			if ai && allASCIITokens[j] && (mi&tokenMasks[j]) == 0 {
				continue
			}
			if _, ok := tokenSliceSimilarityAtLeast(ti, foldedTokens[j], threshold); ok {
				union(i, j)
			}
		}
	}

	// Identify only non-singleton components in O(n) without allocating
	// per-singleton maps or slices.
	rootCounts := make([]int, n)
	for i := 0; i < n; i++ {
		rootCounts[find(i)]++
	}
	var nonSingletonRoots []int
	for i := 0; i < n; i++ {
		if rootCounts[i] >= 2 {
			nonSingletonRoots = append(nonSingletonRoots, i)
		}
	}
	if len(nonSingletonRoots) == 0 {
		return nil
	}
	sort.Ints(nonSingletonRoots)

	groupIdxByRoot := make(map[int]int, len(nonSingletonRoots))
	compMembers := make([][]int, len(nonSingletonRoots))
	for gi, r := range nonSingletonRoots {
		groupIdxByRoot[r] = gi
	}
	for i := 0; i < n; i++ {
		if gi, ok := groupIdxByRoot[find(i)]; ok {
			compMembers[gi] = append(compMembers[gi], i)
		}
	}

	basisRank := func(b string) int {
		switch b {
		case DedupeMatchExactKey:
			return 4
		case DedupeMatchExactLabel:
			return 3
		case DedupeMatchFoldedLabel:
			return 2
		default:
			return 1
		}
	}

	// Pass 2: build groups and recompute pair scores/bases only within final
	// non-singleton components.
	groups := make([]DedupeGroup, 0, len(nonSingletonRoots))
	for _, idxs := range compMembers {
		groupItems := make([]DedupeCandidate, 0, len(idxs))
		for _, idx := range idxs {
			groupItems = append(groupItems, items[idx])
		}
		// items was sorted by ID so groupItems is already sorted by ID.
		canonical := groupItems[0]
		if pref := strings.TrimSpace(opts.PreferredID); pref != "" {
			for _, it := range groupItems {
				if it.ID == pref {
					canonical = it
					break
				}
			}
		}

		minScore := 1.0
		bestBasis := DedupeMatchTokenSimilarity
		for a := 0; a < len(idxs); a++ {
			for b := a + 1; b < len(idxs); b++ {
				sc, basis, matched := matchDedupePair(idxs[a], idxs[b], normKeys, normLabels, foldedLabels, foldedTokens, threshold)
				if matched {
					if basis != DedupeMatchTokenSimilarity && basisRank(basis) > basisRank(bestBasis) {
						bestBasis = basis
					}
					if sc < minScore {
						minScore = sc
					}
				} else {
					// Transitive pair not directly matched: compute actual score
					// so group Score stays honest.
					sc := tokenSliceSimilarity(foldedTokens[idxs[a]], foldedTokens[idxs[b]])
					if sc < minScore {
						minScore = sc
					}
				}
			}
		}

		groups = append(groups, DedupeGroup{
			Items:      groupItems,
			Canonical:  canonical,
			Score:      minScore,
			MatchBasis: bestBasis,
		})
	}
	return groups
}

func unionExactBuckets(n int, normKeys, normLabels, foldedLabels []string, union func(int, int)) {
	unionSlice := func(vals []string) {
		first := make(map[string]int, n)
		for i, v := range vals {
			if v == "" {
				continue
			}
			if prev, ok := first[v]; ok {
				union(prev, i)
			} else {
				first[v] = i
			}
		}
	}
	unionSlice(normKeys)
	unionSlice(normLabels)
	unionSlice(foldedLabels)
}

func asciiTokensMask(tokens []string) (uint64, bool) {
	if len(tokens) == 0 {
		return 0, false
	}
	var mask uint64
	for _, tok := range tokens {
		if tok == "" {
			return 0, false
		}
		for i := 0; i < len(tok); i++ {
			c := tok[i]
			if c >= utf8.RuneSelf {
				return 0, false
			}
			mask |= 1 << (c & 63)
		}
	}
	return mask, true
}

func matchDedupePair(i, j int, normKeys, normLabels, foldedLabels []string, foldedTokens [][]string, threshold float64) (float64, string, bool) {
	if normKeys[i] != "" && normKeys[i] == normKeys[j] {
		return 1.0, DedupeMatchExactKey, true
	}
	if normLabels[i] != "" && normLabels[i] == normLabels[j] {
		return 1.0, DedupeMatchExactLabel, true
	}
	if foldedLabels[i] != "" && foldedLabels[i] == foldedLabels[j] {
		return 1.0, DedupeMatchFoldedLabel, true
	}
	if len(foldedTokens[i]) == 0 || len(foldedTokens[j]) == 0 {
		return 0, "", false
	}
	sim, ok := tokenSliceSimilarityAtLeast(foldedTokens[i], foldedTokens[j], threshold)
	if ok {
		return sim, DedupeMatchTokenSimilarity, true
	}
	return 0, "", false
}

// HygieneOpportunityFingerprint returns a deterministic, order-independent
// SHA-256 hex fingerprint for a cleanup opportunity keyed by (service,
// checkID, itemIDs).
func HygieneOpportunityFingerprint(service, checkID string, itemIDs []string) string {
	cleaned := make([]string, 0, len(itemIDs))
	seen := make(map[string]bool, len(itemIDs))
	for _, id := range itemIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		cleaned = append(cleaned, id)
	}
	sort.Strings(cleaned)
	return HygieneFingerprintKey(service, checkID, cleaned...)
}

// NormalizeDetectedHygieneOpportunities normalizes connector-detected cleanup
// opportunities for (service, checkID, kind): filling identifying defaults,
// computing fallback fingerprints when items are present, and setting default
// pending status.
func NormalizeDetectedHygieneOpportunities(service, checkID, kind string, detected []shared.CleanupOpportunity) []shared.CleanupOpportunity {
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	kind = strings.TrimSpace(kind)
	out := make([]shared.CleanupOpportunity, len(detected))
	for i, raw := range detected {
		opp := raw
		if strings.TrimSpace(opp.Service) == "" {
			opp.Service = service
		}
		if strings.TrimSpace(opp.CheckID) == "" {
			opp.CheckID = checkID
		}
		if strings.TrimSpace(opp.Kind) == "" {
			opp.Kind = kind
		}
		if strings.TrimSpace(opp.Status) == "" {
			opp.Status = shared.HygieneStatusPending
		}
		if strings.TrimSpace(opp.Fingerprint) == "" && len(opp.Items) > 0 {
			ids := make([]string, 0, len(opp.Items))
			for _, it := range opp.Items {
				ids = append(ids, it.ID)
			}
			opp.Fingerprint = HygieneOpportunityFingerprint(opp.Service, opp.CheckID, ids)
		}
		out[i] = opp
	}
	return out
}

// HygieneFingerprintKey returns a deterministic SHA-256 hex fingerprint over
// service, checkID, and ordered parts using length-prefixed framing so
// different boundaries never collide.
func HygieneFingerprintKey(service, checkID string, parts ...string) string {
	h := sha256.New()
	writePart := func(s string) {
		fmt.Fprintf(h, "%d:%s|", len(s), s)
	}
	writePart(strings.ToLower(strings.TrimSpace(service)))
	writePart(strings.ToLower(strings.TrimSpace(checkID)))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		writePart(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}
