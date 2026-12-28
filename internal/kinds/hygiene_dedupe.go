package kinds

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode"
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
	"pos purchase",
	"pos debit",
	"visa purchase",
	"mc purchase",
	"mastercard purchase",
	"ach debit",
	"checkcard",
	"mastercard",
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
			// Match "<prefix>*", "<prefix> *", or "<prefix> " at start.
			if strings.HasPrefix(s, prefix+"*") {
				rest := strings.TrimLeft(s[len(prefix)+1:], " \t-:")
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

	// Strip trailing store numbers that survived punctuation folding (e.g. "#04812" -> "04812" when preceded by "#").
	// Check original tokens before folding for "#" markers.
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
	if len(ta) == 0 || len(tb) == 0 {
		return 0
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
			return 1.0
		}
	}

	// Greedy optimal pair matching (m, n for labels are tiny) so similarity is
	// symmetric and order-independent.
	usedB := make([]bool, len(tb))
	var matchedSum float64
	// Collect all candidate pairs above threshold, pick highest first.
	type pair struct {
		i, j  int
		score float64
	}
	var pairs []pair
	for i := range ta {
		for j := range tb {
			sc := wordSimilarity(ta[i], tb[j])
			if sc >= dedupeMinTokenEditThreshold {
				pairs = append(pairs, pair{i: i, j: j, score: sc})
			}
		}
	}
	sort.Slice(pairs, func(a, b int) bool {
		if pairs[a].score != pairs[b].score {
			return pairs[a].score > pairs[b].score
		}
		if pairs[a].i != pairs[b].i {
			return pairs[a].i < pairs[b].i
		}
		return pairs[a].j < pairs[b].j
	})
	usedA := make([]bool, len(ta))
	for _, p := range pairs {
		if usedA[p.i] || usedB[p.j] {
			continue
		}
		usedA[p.i] = true
		usedB[p.j] = true
		matchedSum += p.score
	}
	score := (2 * matchedSum) / float64(len(ta)+len(tb))
	if score > 1.0 {
		return 1.0
	}
	return score
}

func wordSimilarity(a, b string) float64 {
	if a == "" || b == "" {
		return 0
	}
	if a == b {
		return 1.0
	}
	return editSimilarity(a, b)
}

func editSimilarity(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	maxLen := len(ra)
	if len(rb) > maxLen {
		maxLen = len(rb)
	}
	if maxLen == 0 {
		return 0
	}
	dist := levenshteinRunes(ra, rb)
	if dist >= maxLen {
		return 0
	}
	return 1.0 - float64(dist)/float64(maxLen)
}

func levenshteinRunes(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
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
	for i, c := range items {
		foldedTokens[i] = DedupeTokens(c.Label, opts.FoldMerchant)
		foldedLabels[i] = strings.Join(foldedTokens[i], " ")
		normLabels[i] = NormalizeDedupeLabel(c.Label)
		normKeys[i] = strings.ToLower(c.Key)
	}

	// Track pairwise matches for each component.
	type edgeInfo struct {
		score float64
		basis string
	}
	edges := make([][]edgeInfo, n)
	for i := range edges {
		edges[i] = make([]edgeInfo, n)
	}

	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			sc, basis, matched := matchDedupePair(i, j, normKeys, normLabels, foldedLabels, foldedTokens, threshold)
			if !matched {
				continue
			}
			union(i, j)
			edges[i][j] = edgeInfo{score: sc, basis: basis}
			edges[j][i] = edgeInfo{score: sc, basis: basis}
		}
	}

	comps := map[int][]int{}
	var roots []int
	for i := 0; i < n; i++ {
		r := find(i)
		if _, exists := comps[r]; !exists {
			roots = append(roots, r)
		}
		comps[r] = append(comps[r], i)
	}
	sort.Ints(roots)

	var groups []DedupeGroup
	for _, r := range roots {
		idxs := comps[r]
		if len(idxs) < 2 {
			continue
		}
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
		for a := 0; a < len(idxs); a++ {
			for b := a + 1; b < len(idxs); b++ {
				ei := edges[idxs[a]][idxs[b]]
				if ei.basis != "" {
					if ei.basis == DedupeMatchExactKey || ei.basis == DedupeMatchExactLabel || ei.basis == DedupeMatchFoldedLabel {
						if basisRank(ei.basis) > basisRank(bestBasis) {
							bestBasis = ei.basis
						}
					}
					if ei.score < minScore {
						minScore = ei.score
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
	sim := tokenSliceSimilarity(foldedTokens[i], foldedTokens[j])
	if sim >= threshold {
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
