package kinds

import (
	"fmt"
	"strings"
)

// Extensible photo identity ladder (issue #376).
//
// Cross-service merge, sync placement, and future within-service photo hygiene
// share one extensible signal model:
//
//  1. Primary: durable content hash (when both sides carry a compatible digest,
//     equal hashes match and distinct compatible hashes never merge).
//  2. Fallback: capture metadata — normalized taken_at (UTC RFC3339 second
//     precision) plus pixel dimensions, guarded by camera make/model when both
//     sides declare one. Filename alone never matches photos across services.
//  3. Extensible rules: callers (including future photo hygiene / cleanup
//     checks for perceptual hashes, EXIF shutter serials, or provider-native
//     duplicate clusters) can compose additional PhotoMatchRule steps via
//     PhotoMatchPolicy / PhotoMatchLadder without changing existing callers.

// Photo match method tokens recorded on Photo.Match, PlaceRecord.MatchedBy,
// and PhotoDuplicateGroup.Reasons.
const (
	// PhotoMatchContentHash marks an exact content-digest match.
	PhotoMatchContentHash = "content_hash"
	// PhotoMatchCaptureMeta marks a capture-metadata fallback match (taken_at + dimensions).
	PhotoMatchCaptureMeta = "taken_at_dimensions"
	// PhotoMatchRef marks a service-local reference match during placement.
	PhotoMatchRef = "ref"
	// PhotoMatchPerceptualHash marks a perceptual-hash match (dHash / pHash).
	PhotoMatchPerceptualHash = "perceptual_hash"
	// PhotoMatchProviderDuplicate marks a provider-native duplicate group ID
	// (e.g. Immich's duplicateId) used by within-service hygiene checks.
	PhotoMatchProviderDuplicate = "provider_duplicate"
)

// PhotoHash carries a normalized content digest and its optional algorithm
// tag (e.g. "sha1", "sha256", "md5", or "" when unspecified).
type PhotoHash struct {
	Algorithm string
	Digest    string
}

// PhotoIdentity extracts every identity signal carried by a neutral Photo.
// Future identification methods add fields here and/or a PhotoMatchRule on a
// PhotoMatchLadder without breaking existing merge or sync callers.
type PhotoIdentity struct {
	// ContentHash is the exact content digest when supplied by the provider.
	ContentHash PhotoHash
	// PerceptualHash holds an optional perceptual hash (e.g. dHash / pHash).
	PerceptualHash string
	// ProviderDuplicateID holds an optional provider-assigned duplicate group ID.
	ProviderDuplicateID string
	// TakenAt is the capture time normalized to UTC RFC3339 second precision.
	TakenAt string
	// Width and Height are pixel dimensions when known.
	Width  int
	Height int
	// MimeType is the lowercased trimmed media type.
	MimeType string
	// Filename is the trimmed original filename (never used alone for
	// cross-service identity, retained for hygiene inspection).
	Filename string
	// CameraMake and CameraModel hold normalized EXIF camera info when known.
	CameraMake  string
	CameraModel string
	// ByteSize is the file byte length when known (0 when unknown).
	ByteSize int64
}

// PhotoMatchResult reports whether two photos matched and which signal decided.
type PhotoMatchResult struct {
	Matched bool
	Method  string
}

// PhotoMatchRule is one pluggable identification rule inside a PhotoMatchLadder.
// Returning (matched=true, conclusive=true, method) accepts the pair; returning
// (matched=false, conclusive=true, "") rejects the pair and stops lower rules
// (e.g. two distinct compatible content hashes prove the images differ); returning
// (matched=false, conclusive=false, "") passes to the next rule.
type PhotoMatchRule func(a, b PhotoIdentity) (matched bool, conclusive bool, method string)

// PhotoMatchPolicy configures which built-in signals are active in a
// PhotoMatchLadder and allows callers to attach custom identification rules.
type PhotoMatchPolicy struct {
	// MatchContentHash enables exact content-hash matching.
	MatchContentHash bool
	// MatchCaptureMeta enables capture-metadata fallback matching when at least
	// one side lacks a comparable content hash.
	MatchCaptureMeta bool
	// RequireDimensionsOnCaptureMeta requires Width > 0 && Height > 0 on both
	// photos before capture metadata can match.
	RequireDimensionsOnCaptureMeta bool
	// MatchCameraOnCaptureMeta requires camera make/model to agree whenever both
	// photos declare one.
	MatchCameraOnCaptureMeta bool
	// MatchPerceptualHash enables perceptual-hash comparison via PerceptualMatch.
	MatchPerceptualHash bool
	// PerceptualMatch compares two photos' perceptual hashes when
	// MatchPerceptualHash is true. Nil disables perceptual matching.
	PerceptualMatch func(a, b PhotoIdentity) bool
	// MatchProviderDuplicateID joins photos sharing a non-empty provider
	// duplicate cluster ID (within-service hygiene; off by default for sync).
	MatchProviderDuplicateID bool
	// ExtraRules are evaluated in order after the built-in rules so callers can
	// extend photo identification with arbitrary new methods.
	ExtraRules []PhotoMatchRule
}

// DefaultPhotoMatchPolicy returns the standard cross-service sync and merge
// policy: content hash first, then taken_at + dimensions (with camera guard
// when both sides declare one). Perceptual and provider-duplicate rules stay
// off until opted into for hygiene workflows.
func DefaultPhotoMatchPolicy() PhotoMatchPolicy {
	return PhotoMatchPolicy{
		MatchContentHash:               true,
		MatchCaptureMeta:               true,
		RequireDimensionsOnCaptureMeta: false,
		MatchCameraOnCaptureMeta:       true,
	}
}

// DefaultPhotoMatchRules builds the ordered rule slice for policy.
func DefaultPhotoMatchRules(policy PhotoMatchPolicy) []PhotoMatchRule {
	var rules []PhotoMatchRule
	if policy.MatchContentHash {
		rules = append(rules, photoContentHashRule)
	}
	if policy.MatchProviderDuplicateID {
		rules = append(rules, photoProviderDuplicateRule)
	}
	if policy.MatchPerceptualHash && policy.PerceptualMatch != nil {
		cmp := policy.PerceptualMatch
		rules = append(rules, func(a, b PhotoIdentity) (bool, bool, string) {
			if a.PerceptualHash == "" || b.PerceptualHash == "" {
				return false, false, ""
			}
			if cmp(a, b) {
				return true, true, PhotoMatchPerceptualHash
			}
			return false, false, ""
		})
	}
	if policy.MatchCaptureMeta {
		reqDims := policy.RequireDimensionsOnCaptureMeta
		matchCam := policy.MatchCameraOnCaptureMeta
		rules = append(rules, func(a, b PhotoIdentity) (bool, bool, string) {
			return photoCaptureMetaRule(a, b, reqDims, matchCam)
		})
	}
	if len(policy.ExtraRules) > 0 {
		rules = append(rules, policy.ExtraRules...)
	}
	return rules
}

// PhotoMatchLadder evaluates an ordered sequence of PhotoMatchRule functions
// over extracted PhotoIdentity values.
type PhotoMatchLadder struct {
	rules         []PhotoMatchRule
	hasCustomScan bool
}

// NewPhotoMatchLadder constructs a ladder from explicit rules in evaluation order.
func NewPhotoMatchLadder(rules ...PhotoMatchRule) PhotoMatchLadder {
	return PhotoMatchLadder{rules: append([]PhotoMatchRule(nil), rules...), hasCustomScan: len(rules) > 0}
}

// NewPhotoMatchLadderWithPolicy constructs a ladder from policy.
func NewPhotoMatchLadderWithPolicy(policy PhotoMatchPolicy) PhotoMatchLadder {
	rules := DefaultPhotoMatchRules(policy)
	custom := len(policy.ExtraRules) > 0 || (policy.MatchPerceptualHash && policy.PerceptualMatch != nil)
	return PhotoMatchLadder{rules: rules, hasCustomScan: custom}
}

// DefaultPhotoMatchLadder returns the standard cross-service photo match ladder.
func DefaultPhotoMatchLadder() PhotoMatchLadder {
	return NewPhotoMatchLadderWithPolicy(DefaultPhotoMatchPolicy())
}

// Evaluate runs the ladder's rules in order and returns the first conclusive result.
func (l PhotoMatchLadder) Evaluate(a, b PhotoIdentity) PhotoMatchResult {
	for _, rule := range l.rules {
		if rule == nil {
			continue
		}
		matched, conclusive, method := rule(a, b)
		if matched {
			if method == "" {
				method = PhotoMatchContentHash
			}
			return PhotoMatchResult{Matched: true, Method: method}
		}
		if conclusive {
			return PhotoMatchResult{Matched: false}
		}
	}
	return PhotoMatchResult{}
}

// PhotosMatch reports whether two photos represent the same image under the
// default two-tier photo identity ladder (content hash first, else capture
// metadata — taken_at + dimensions, with camera guard when both declare one).
func PhotosMatch(a, b Photo) (matched bool, method string) {
	return PhotosMatchWith(DefaultPhotoMatchLadder(), a, b)
}

// PhotosMatchWith evaluates two photos using an explicit PhotoMatchLadder.
func PhotosMatchWith(ladder PhotoMatchLadder, a, b Photo) (matched bool, method string) {
	if len(ladder.rules) == 0 {
		ladder = DefaultPhotoMatchLadder()
	}
	res := ladder.Evaluate(ExtractPhotoIdentity(a), ExtractPhotoIdentity(b))
	return res.Matched, res.Method
}

// PhotoMatchKey returns the strongest canonical identity key and match method
// carried by p ("hash:<digest>" / PhotoMatchContentHash, or
// "meta:<taken>|dim:<w>x<h>" / PhotoMatchCaptureMeta, or ("", "")).
func PhotoMatchKey(p Photo) (key, how string) {
	id := ExtractPhotoIdentity(p)
	if id.ContentHash.Digest != "" {
		return "hash:" + photoHashCanonical(id.ContentHash), PhotoMatchContentHash
	}
	if id.TakenAt != "" {
		return photoCaptureKey(id), PhotoMatchCaptureMeta
	}
	return "", ""
}

// PhotoItemKey is the copy-watermark key for one photo (mirroring
// ContactItemKey and EventItemKey): stable across filename/caption edits so a
// rename on the canonical home does not orphan copy-ledger rows.
func PhotoItemKey(p Photo) string {
	id := ExtractPhotoIdentity(p)
	if id.ContentHash.Digest != "" {
		return "hash:" + photoHashCanonical(id.ContentHash)
	}
	if id.TakenAt != "" {
		return photoCaptureKey(id)
	}
	if svcID := PhotoServiceLocalID(p, ""); svcID != "" {
		svc := ""
		if len(p.Sources) > 0 {
			svc = strings.TrimSpace(p.Sources[0].Service)
		}
		return "src:" + svc + ":" + svcID
	}
	return ""
}

// PhotoServiceLocalID returns the service-local photo ID for serviceID (or the
// first non-empty source ID when serviceID is empty).
func PhotoServiceLocalID(p Photo, serviceID string) string {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID != "" {
		for _, src := range p.Sources {
			if strings.TrimSpace(src.Service) == serviceID && strings.TrimSpace(src.ID) != "" {
				return strings.TrimSpace(src.ID)
			}
		}
		return ""
	}
	for _, src := range p.Sources {
		if id := strings.TrimSpace(src.ID); id != "" {
			return id
		}
	}
	return ""
}

// ExtractPhotoIdentity pulls every known identity signal from p across both
// the neutral Photo fields and per-source Extra maps.
func ExtractPhotoIdentity(p Photo) PhotoIdentity {
	id := PhotoIdentity{
		TakenAt:  NormalizePhotoTakenAt(p.TakenAt),
		Width:    p.Width,
		Height:   p.Height,
		MimeType: strings.ToLower(strings.TrimSpace(p.MimeType)),
		Filename: strings.TrimSpace(p.Filename),
	}

	// Content hash: prefer explicit EntityID, then top-level Extra, then per-source Extra.
	if raw := strings.TrimSpace(p.EntityID); raw != "" {
		id.ContentHash = parsePhotoHash(raw, ExtraString(p.Extra, "content_hash_algo"))
	}
	if id.ContentHash.Digest == "" {
		id.ContentHash = extractPhotoHashFromMap(p.Extra)
	}
	for _, src := range p.Sources {
		if id.ContentHash.Digest == "" {
			id.ContentHash = extractPhotoHashFromMap(src.Extra)
		}
		if id.PerceptualHash == "" {
			if ph := firstExtraString(src.Extra, "perceptual_hash", "phash", "dhash"); ph != "" {
				id.PerceptualHash = strings.ToLower(ph)
			}
		}
		if id.ProviderDuplicateID == "" {
			if dup := firstExtraString(src.Extra, "duplicate_id"); dup != "" {
				id.ProviderDuplicateID = dup
			}
		}
		if id.CameraMake == "" {
			id.CameraMake = firstExtraString(src.Extra, "camera_make")
		}
		if id.CameraModel == "" {
			id.CameraModel = firstExtraString(src.Extra, "camera_model")
		}
		if id.ByteSize == 0 {
			id.ByteSize = extraInt64(src.Extra, "byte_size", "file_size_in_byte")
		}
	}
	if id.PerceptualHash == "" {
		if ph := firstExtraString(p.Extra, "perceptual_hash", "phash", "dhash"); ph != "" {
			id.PerceptualHash = strings.ToLower(ph)
		}
	}
	if id.ProviderDuplicateID == "" {
		id.ProviderDuplicateID = firstExtraString(p.Extra, "duplicate_id")
	}
	if id.CameraMake == "" {
		id.CameraMake = firstExtraString(p.Extra, "camera_make")
	}
	if id.CameraModel == "" {
		id.CameraModel = firstExtraString(p.Extra, "camera_model")
	}
	if id.ByteSize == 0 {
		id.ByteSize = extraInt64(p.Extra, "byte_size", "file_size_in_byte")
	}
	if id.PerceptualHash != "" {
		id.PerceptualHash = strings.ToLower(strings.TrimSpace(id.PerceptualHash))
	}
	return id
}

// PhotoMatcher indexes a held list of photos for "is this photo already here?"
// checks using a PhotoMatchLadder (defaults to DefaultPhotoMatchLadder).
// Zero value is ready to use with the default ladder.
type PhotoMatcher struct {
	ladder      PhotoMatchLadder
	customScan  bool
	byHash      map[string][]PhotoIdentity
	byCapture   map[string][]PhotoIdentity
	byDupID     map[string][]PhotoIdentity
	byPerc      map[string][]PhotoIdentity
	byRef       map[string]bool
	items       []PhotoIdentity
}

// NewPhotoMatcher indexes photos using the default photo match ladder.
func NewPhotoMatcher(photos []Photo) *PhotoMatcher {
	return NewPhotoMatcherWith(photos, DefaultPhotoMatchLadder())
}

// NewPhotoMatcherWith indexes photos using a custom PhotoMatchLadder.
func NewPhotoMatcherWith(photos []Photo, ladder PhotoMatchLadder) *PhotoMatcher {
	if len(ladder.rules) == 0 {
		ladder = DefaultPhotoMatchLadder()
	}
	m := &PhotoMatcher{
		ladder:     ladder,
		customScan: ladder.hasCustomScan,
		byHash:     make(map[string][]PhotoIdentity),
		byCapture:  make(map[string][]PhotoIdentity),
		byDupID:    make(map[string][]PhotoIdentity),
		byPerc:     make(map[string][]PhotoIdentity),
		byRef:      make(map[string]bool),
	}
	for _, p := range photos {
		m.Add(p)
	}
	return m
}

// Add indexes one more held photo.
func (m *PhotoMatcher) Add(p Photo) {
	if m == nil {
		return
	}
	if m.byRef == nil {
		m.byRef = make(map[string]bool)
	}
	if m.byHash == nil {
		m.byHash = make(map[string][]PhotoIdentity)
		m.byCapture = make(map[string][]PhotoIdentity)
		m.byDupID = make(map[string][]PhotoIdentity)
		m.byPerc = make(map[string][]PhotoIdentity)
	}
	if len(m.ladder.rules) == 0 {
		m.ladder = DefaultPhotoMatchLadder()
	}
	for _, src := range p.Sources {
		svc := strings.TrimSpace(src.Service)
		id := strings.TrimSpace(src.ID)
		if svc != "" && id != "" {
			m.byRef[svc+"\x00"+id] = true
		}
	}
	id := ExtractPhotoIdentity(p)
	m.items = append(m.items, id)
	if id.ContentHash.Digest != "" {
		m.byHash[id.ContentHash.Digest] = append(m.byHash[id.ContentHash.Digest], id)
	}
	if id.TakenAt != "" {
		k := photoCaptureKey(id)
		m.byCapture[k] = append(m.byCapture[k], id)
	}
	if id.ProviderDuplicateID != "" {
		m.byDupID[id.ProviderDuplicateID] = append(m.byDupID[id.ProviderDuplicateID], id)
	}
	if id.PerceptualHash != "" {
		m.byPerc[id.PerceptualHash] = append(m.byPerc[id.PerceptualHash], id)
	}
}

// Match reports whether the indexed collection already holds p and which
// method matched (PhotoMatchRef, PhotoMatchContentHash, PhotoMatchCaptureMeta,
// or a custom ladder method).
func (m *PhotoMatcher) Match(p Photo) (matched bool, method string) {
	if m == nil {
		return false, ""
	}
	for _, src := range p.Sources {
		svc := strings.TrimSpace(src.Service)
		id := strings.TrimSpace(src.ID)
		if svc != "" && id != "" && m.byRef[svc+"\x00"+id] {
			return true, PhotoMatchRef
		}
	}
	if len(m.items) == 0 {
		return false, ""
	}
	ladder := m.ladder
	if len(ladder.rules) == 0 {
		ladder = DefaultPhotoMatchLadder()
	}
	id := ExtractPhotoIdentity(p)

	// If the ladder includes arbitrary custom/perceptual rules, evaluate over
	// all indexed items so custom matchers never miss candidates.
	if m.customScan || ladder.hasCustomScan {
		for _, cand := range m.items {
			if res := ladder.Evaluate(id, cand); res.Matched {
				return true, res.Method
			}
		}
		return false, ""
	}

	// Fast bucketed lookup for the standard rules.
	if id.ContentHash.Digest != "" {
		for _, cand := range m.byHash[id.ContentHash.Digest] {
			if res := ladder.Evaluate(id, cand); res.Matched {
				return true, res.Method
			}
		}
	}
	if id.TakenAt != "" {
		for _, cand := range m.byCapture[photoCaptureKey(id)] {
			if res := ladder.Evaluate(id, cand); res.Matched {
				return true, res.Method
			}
		}
	}
	if id.ProviderDuplicateID != "" {
		for _, cand := range m.byDupID[id.ProviderDuplicateID] {
			if res := ladder.Evaluate(id, cand); res.Matched {
				return true, res.Method
			}
		}
	}
	return false, ""
}

// Has reports whether the indexed list already holds this photo.
func (m *PhotoMatcher) Has(p Photo) bool {
	ok, _ := m.Match(p)
	return ok
}

// --- built-in rules and helpers ---

func photoContentHashRule(a, b PhotoIdentity) (matched bool, conclusive bool, method string) {
	if a.ContentHash.Digest == "" || b.ContentHash.Digest == "" {
		return false, false, ""
	}
	if !compatiblePhotoHashes(a.ContentHash, b.ContentHash) {
		// Different hash algorithms cannot prove equality or inequality; let
		// lower rules (such as capture metadata) evaluate if enabled.
		return false, false, ""
	}
	if a.ContentHash.Digest == b.ContentHash.Digest {
		return true, true, PhotoMatchContentHash
	}
	// Two distinct compatible content digests are different files — do not
	// falsely merge an edited/recompressed image as identical.
	return false, true, ""
}

func photoProviderDuplicateRule(a, b PhotoIdentity) (matched bool, conclusive bool, method string) {
	if a.ProviderDuplicateID != "" && a.ProviderDuplicateID == b.ProviderDuplicateID {
		return true, true, PhotoMatchProviderDuplicate
	}
	return false, false, ""
}

func photoCaptureMetaRule(a, b PhotoIdentity, requireDims, matchCamera bool) (matched bool, conclusive bool, method string) {
	if a.TakenAt == "" || a.TakenAt != b.TakenAt {
		return false, false, ""
	}
	if requireDims {
		if a.Width <= 0 || a.Height <= 0 || a.Width != b.Width || a.Height != b.Height {
			return false, false, ""
		}
	} else if a.Width != b.Width || a.Height != b.Height {
		return false, false, ""
	}
	if matchCamera {
		ma, mb := NormalizeIdentityKey(a.CameraMake), NormalizeIdentityKey(b.CameraMake)
		if ma != "" && mb != "" && ma != mb {
			return false, false, ""
		}
		ca, cb := NormalizeIdentityKey(a.CameraModel), NormalizeIdentityKey(b.CameraModel)
		if ca != "" && cb != "" && ca != cb {
			return false, false, ""
		}
	}
	return true, true, PhotoMatchCaptureMeta
}

func photoCaptureKey(id PhotoIdentity) string {
	if id.Width == 0 && id.Height == 0 {
		return "time:" + id.TakenAt
	}
	return fmt.Sprintf("time:%s|dim:%dx%d", id.TakenAt, id.Width, id.Height)
}

var knownPhotoHashAlgos = map[string]bool{
	"sha1":   true,
	"sha256": true,
	"sha512": true,
	"md5":    true,
	"blake3": true,
	"cid":    true,
	"phash":  true,
	"dhash":  true,
}

func parsePhotoHash(raw, defaultAlgo string) PhotoHash {
	s := strings.TrimSpace(raw)
	if s == "" {
		return PhotoHash{}
	}
	algo := strings.ToLower(strings.TrimSpace(defaultAlgo))
	if i := strings.IndexByte(s, ':'); i > 0 {
		candidate := strings.ToLower(strings.TrimSpace(s[:i]))
		rest := strings.ToLower(strings.TrimSpace(s[i+1:]))
		if knownPhotoHashAlgos[candidate] && rest != "" {
			return PhotoHash{Algorithm: candidate, Digest: rest}
		}
	}
	return PhotoHash{Algorithm: algo, Digest: strings.ToLower(s)}
}

func extractPhotoHashFromMap(extra map[string]any) PhotoHash {
	if len(extra) == 0 {
		return PhotoHash{}
	}
	algo := firstExtraString(extra, "content_hash_algo", "hash_algo")
	if h := firstExtraString(extra, "content_hash"); h != "" {
		return parsePhotoHash(h, algo)
	}
	if h := firstExtraString(extra, "content_sha256", "sha256"); h != "" {
		return parsePhotoHash(h, "sha256")
	}
	if h := firstExtraString(extra, "checksum"); h != "" {
		return parsePhotoHash(h, algo)
	}
	return PhotoHash{}
}

func compatiblePhotoHashes(a, b PhotoHash) bool {
	if a.Digest == "" || b.Digest == "" {
		return false
	}
	if a.Algorithm != "" && b.Algorithm != "" {
		return a.Algorithm == b.Algorithm
	}
	return true
}

func photoHashCanonical(h PhotoHash) string {
	if h.Algorithm != "" {
		return h.Algorithm + ":" + h.Digest
	}
	return h.Digest
}

func firstExtraString(extra map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(ExtraString(extra, k)); v != "" {
			return v
		}
	}
	return ""
}

func extraInt64(extra map[string]any, keys ...string) int64 {
	if len(extra) == 0 {
		return 0
	}
	for _, k := range keys {
		v, ok := extra[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case int:
			if n > 0 {
				return int64(n)
			}
		case int64:
			if n > 0 {
				return n
			}
		case float64:
			if n > 0 {
				return int64(n)
			}
		}
	}
	return 0
}
