package kinds

import (
	"fmt"
	"strings"
)

// SearchSpec declares how one library kind is searched (issue #178). It is
// part of the kind definition — builtin kinds declare it in the registry and
// user-defined packs declare it in the schema — so search stays pluggable
// instead of a per-handler afterthought.
type SearchSpec struct {
	// Fields lists neutral item JSON keys to full-text index. Values are
	// flattened to text (strings as-is; arrays and nested objects contribute
	// their display text, minus identity/transport keys).
	Fields []string
	// TitleField is the JSON key whose value titles a search hit. Defaults
	// to the first entry in Fields.
	TitleField string
}

// SyncIdentity is one kind's identity-readiness declaration (issue #367):
// what identifies "the same item" across services, and whether that is
// strong enough for the kind's sync group to converge today. The declaration
// is kind-owned — it rides the registry entry, and the inventory table lives
// in docs/sync-identity.md. A kind whose Ready is false stays out of sync
// groups ("no sync yet"); its Note says what blocks it.
type SyncIdentity struct {
	// Primary names the durable identity source ("ISRC", "vCard UID",
	// "iCal UID", "provider id", …). Empty when the kind has none.
	Primary string
	// Fallback names the weaker match used when the primary is absent
	// ("duration-guarded name", "title + start", …).
	Fallback string
	// Ready reports whether cross-service matching — and the surface
	// convergence writes through — can run safely today.
	Ready bool
	// Note explains the verdict: the gap, the caveat, or the follow-up.
	Note string
}

// LibraryKind describes one unified library dataset (type-layer metadata).
// Runtime visibility predicates (HasProviders / Readable) live on the core
// registration wrapper, not on this data struct (issue #15).
type LibraryKind struct {
	// ID is the short name ("tracks") used in cache keys and logs.
	ID string
	// Path is the agent-facing endpoint ("/me/tracks").
	Path string
	// PermType is the permissions map key and path classifier type.
	PermType string
	// Label is the human name used in messages ("liked tracks").
	Label string
	// Usage is how agents should think about the dataset (instructions).
	Usage string
	// Summary describes the neutral list shape.
	Summary string
	// SyncRule explains cross-service merge behavior.
	SyncRule string
	// ExampleQuestion is a canonical user prompt.
	ExampleQuestion string
	// Keywords detect service-less questions that should inject this endpoint.
	Keywords []string
	// DiscoveryAliases are provider-neutral domain phrases identifying this
	// dataset in operator coverage check-ins (issue #453). Owned beside the
	// kind so core never switches on kind IDs.
	DiscoveryAliases []string
	// ActivityClass classifies how changes in this kind are prioritized in
	// daily activity summaries (shared.ActivityClassCreation,
	// shared.ActivityClassCorrespondence, or shared.ActivityClassPassive).
	// Owned beside the kind so core and admin never switch on kind IDs.
	ActivityClass string
	// ActivityLabel is a concise human phrase used in daily activity summaries
	// (e.g. "photos", "documents", "locations visited").
	ActivityLabel string
	// EmptyMsg / DenyMsg / FailMsg are API error strings.
	EmptyMsg string
	DenyMsg  string
	FailMsg  string

	// AppReadable reports whether a third-party app token may GET this
	// kind's list path (issue #131). Subpaths (full text, review) stay out
	// of the app scope. User-defined kinds are never app-readable unless a
	// future schema field opts in.
	AppReadable bool

	// CanonicalAllowed reports whether this kind may appear in a service's
	// canonical_for list (issue #16).
	CanonicalAllowed bool

	// SyncParticipant reports whether this kind takes part in sync
	// relationships (issue #365): connecting a source establishes one
	// relationship row per participating kind it provides. Kinds opt in as
	// their identity story allows (docs/sync-identity.md).
	SyncParticipant bool

	// SyncIdentity is this kind's identity-readiness declaration (issue
	// #367): what identifies the same item across services, and whether
	// that is strong enough to converge. Kind-owned — the verdict lives
	// here, not in the hub. The inventory table is docs/sync-identity.md.
	SyncIdentity SyncIdentity

	// DefaultNone keeps the kind hidden unless a permissions map / data
	// grant names it explicitly (places pattern, issue #142).
	DefaultNone bool

	// OptimisticCopies gives this kind optimistic snapshot watermarks in the
	// copy ledger instead of full per-object sync (mail-like streams,
	// issue #76).
	OptimisticCopies bool

	// ExtraInstructions is kind-specific agent copy appended to the system
	// message hint (issue #254). "{root}" expands to the instance base URL.
	// Kind copy lives here, not in core's dispatch.
	ExtraInstructions string

	// Search declares how this kind is searched (issue #178). Nil means
	// the kind has no q= support. Builtin specs live with the registry;
	// user-defined packs declare theirs in the schema file.
	Search *SearchSpec
}

// Mentions reports whether the user message looks like a question about this
// dataset without naming a service.
func (k LibraryKind) Mentions(msg string) bool {
	lower := strings.ToLower(msg)
	for _, keyword := range k.Keywords {
		if strings.Contains(lower, keyword) {
			return true
		}
	}
	return false
}

// Instructions builds the system-message hint for this library endpoint.
func (k LibraryKind) Instructions(baseURL string) string {
	root := strings.TrimRight(baseURL, "/")
	searchHint := ""
	if k.Search != nil {
		searchHint = fmt.Sprintf(
			"Search with q= (full-text over %s): GET %s%s?q=… — use this instead "+
				"of paging the whole list when the user is looking for specific %s.\n",
			strings.Join(k.Search.Fields, "/"), root, k.Path, k.Label,
		)
	}
	return fmt.Sprintf(
		"Unified %s library (use when the user asks about %s):\n"+
			"GET %s%s — %s.\n"+
			"%s%s Prefer this endpoint for questions like %q so the answer includes "+
			"every connected service.\n"+
			"Page with limit (default 100, max 500) and cursor (opaque; response "+
			"next_cursor continues the walk). total counts the matches loaded, not "+
			"necessarily every match — keep paging until next_cursor is omitted; "+
			"do not stop at the first page and do not read total as exact.\n"+
			"Check response.truncated (and by_service[].truncated) before claiming the list is complete; "+
			"when true, say so and note that some items may still be missing upstream. "+
			"truncated means upstream page-cap incompleteness, not 'more pages in this response'.\n"+
			"sources[].canonical marks the authoritative non-Aegis location for that item; "+
			"prefer that service for writes.%s",
		k.Label, k.Usage, root, k.Path, k.Summary, k.SyncRule, searchHint, k.ExampleQuestion,
		k.instructionSuffix(root),
	)
}

// instructionSuffix expands the kind's extra agent copy for the instance.
// ExtraInstructions carries its own leading separator (space or newline).
func (k LibraryKind) instructionSuffix(root string) string {
	return strings.ReplaceAll(k.ExtraInstructions, "{root}", root)
}

// CacheKey is the in-memory cache key for the aggregate response.
func (k LibraryKind) CacheKey() string { return "library:" + k.ID }
