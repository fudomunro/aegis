package kinds

import (
	"github.com/fudomunro/aegis/internal/shared"
)

// BuiltinLibraryKinds is the registry for every unified library dataset
// (issue #183). Order is stable and used for route registration and
// pre-request injection priority.
//
// This is the single source for per-kind policy flags (AppReadable,
// CanonicalAllowed, AllowedLevels, DefaultNone). Derived lists — reserved
// UDK ids, app-token paths, canonical_for keys, access-level allowlists —
// are computed from this slice. Do not copy the kind list by hand.
//
// Runtime visibility predicates (HasProviders / Readable) live on the
// kinds package's Kind implementations (issue #312), not here (issue #15).

var BuiltinLibraryKinds = []LibraryKind{
	{
		ID:              "playlists",
		Path:            "/me/playlists",
		PermType:        "playlists",
		Label:           "playlists",
		Usage:           "playlists or their music library",
		Summary:         "all user playlists from every connected service in one neutral list (name, description, owner, track_count, sources[])",
		SyncRule:        "Same-named playlists are synced into one entry with multiple sources[].",
		ExampleQuestion: "what playlists do I have?",
		Keywords: []string{
			"playlist", "play list", "music library", "my library", "saved playlists",
		},
		DiscoveryAliases: []string{"playlist", "playlists", "music playlists"},
		ActivityClass:    shared.ActivityClassCreation,
		ActivityLabel:    "playlists",
		SyncIdentity: SyncIdentity{
			Primary:  "user-confirmed playlist link",
			Fallback: "duration-guarded name (items)",
			Ready:    true,
			Note:     "Item identity is ISRC-first with a duration-guarded name fallback; reorders of already-placed items are not re-ordered on members.",
		},
		EmptyMsg:         "no playlist-capable services configured",
		DenyMsg:          "denied: data grant for agent access to playlists is not allowed",
		FailMsg:          "failed to fetch playlists",
		AppReadable:      true,
		CanonicalAllowed: true,
		SyncParticipant:  true,
		DefaultNone:      false,
		Search:           &SearchSpec{Fields: []string{"name", "description"}, TitleField: "name"},
	},
	{
		ID:              "tracks",
		Path:            "/me/tracks",
		PermType:        "tracks",
		Label:           "liked tracks",
		Usage:           "songs they like, saved tracks, or favorites",
		Summary:         "all liked/saved tracks from every connected music service in one neutral list (name, artists, album, duration, entity_id, sources[])",
		SyncRule:        "Tracks merge on durable entity_id (ISRC or MusicBrainz recording MBID) when present; otherwise same title + primary artist when durations agree (match=name).",
		ExampleQuestion: "what songs have I liked?",
		Keywords: []string{
			"liked song", "liked track", "liked music",
			"saved song", "saved track",
			"favorite song", "favourite song", "favorite track", "favourite track",
			"have i liked", "songs i like", "tracks i like",
			"songs i've liked", "tracks i've liked",
			"songs have i liked", "tracks have i liked",
			"my likes", "my favorites", "my favourites",
		},
		DiscoveryAliases: []string{"track", "tracks", "liked songs", "saved songs", "songs"},
		ActivityClass:    shared.ActivityClassPassive,
		ActivityLabel:    "tracks played or saved",
		SyncParticipant: true,
		SyncIdentity: SyncIdentity{
			Primary:  "ISRC / recording MBID",
			Fallback: "duration-guarded name",
			Ready:    true,
			Note:     "YouTube Music exposes no ISRC and no search durations — its copies match on the title key.",
		},
		EmptyMsg:         "no liked-track-capable services configured",
		DenyMsg:          "denied: data grant for agent access to tracks is not allowed",
		FailMsg:          "failed to fetch liked tracks",
		AppReadable:      true,
		CanonicalAllowed: true,
		DefaultNone:      false,
		Search:           &SearchSpec{Fields: []string{"name", "artists", "album"}, TitleField: "name"},
	},
	{
		ID:              "albums",
		Path:            "/me/albums",
		PermType:        "albums",
		Label:           "saved albums",
		Usage:           "albums they saved or their album library",
		Summary:         "all saved albums from every connected music service in one neutral list (name, artists, entity_id, sources[])",
		SyncRule:        "Albums merge on durable entity_id (UPC or MusicBrainz release-group MBID) when present; otherwise same title + primary artist (match=name).",
		ExampleQuestion: "what albums have I saved?",
		Keywords: []string{
			"saved album", "liked album", "favorite album", "favourite album",
			"albums i've saved", "albums have i saved", "albums i saved",
			"my albums", "album library",
		},
		DiscoveryAliases: []string{"album", "albums", "saved albums", "photo albums"},
		ActivityClass:    shared.ActivityClassPassive,
		ActivityLabel:    "albums saved",
		SyncParticipant: true,
		SyncIdentity: SyncIdentity{
			Primary:  "UPC / MBID",
			Fallback: "title + primary artist",
			Ready:    true,
			Note:     "YouTube Music exposes no saved-albums library on its API surface — album placement runs on providers that can save albums.",
		},
		EmptyMsg:         "no album-capable services configured",
		DenyMsg:          "denied: data grant for agent access to albums is not allowed",
		FailMsg:          "failed to fetch albums",
		AppReadable:      true,
		CanonicalAllowed: true,
		DefaultNone:      false,
		Search:           &SearchSpec{Fields: []string{"name", "artists"}, TitleField: "name"},
	},
	{
		ID:              "artists",
		Path:            "/me/artists",
		PermType:        "artists",
		Label:           "followed artists",
		Usage:           "artists they follow or favorite artists",
		Summary:         "all followed/top artists from every connected music service in one neutral list (name, entity_id, sources[])",
		SyncRule:        "Artists merge on durable entity_id (MusicBrainz MBID) when resolved (match=mbid); otherwise same normalized name (match=name).",
		ExampleQuestion: "what artists do I follow?",
		Keywords: []string{
			"followed artist", "artists i follow", "artists do i follow",
			"who do i follow", "do i follow", "artists i've followed",
			"favorite artist", "favourite artist", "my artists",
			"top artists", "artists i like",
		},
		DiscoveryAliases: []string{"artist", "artists", "followed artists"},
		ActivityClass:    shared.ActivityClassPassive,
		ActivityLabel:    "artists followed",
		SyncParticipant: true,
		SyncIdentity: SyncIdentity{
			Primary:  "MBID",
			Fallback: "name",
			Ready:    true,
			Note:     "YouTube Music follows are channel subscriptions — placement matches on the channel title key.",
		},
		EmptyMsg:         "no artist-capable services configured",
		DenyMsg:          "denied: data grant for agent access to artists is not allowed",
		FailMsg:          "failed to fetch artists",
		AppReadable:      true,
		CanonicalAllowed: true,
		DefaultNone:      false,
		Search:           &SearchSpec{Fields: []string{"name"}, TitleField: "name"},
	},
	{
		ID:              "contacts",
		Path:            "/me/contacts",
		PermType:        "contacts",
		Label:           "contacts",
		Usage:           "people, contacts, or their address book",
		Summary:         "all user contacts from every connected service in one neutral list (name, emails, phones, handles, organization, sources[])",
		SyncRule:        "Contacts that share a vCard UID, email, phone, or handle are synced into one entry with multiple sources[]; the display name folds only cards that carry none of those, so two different people with the same name stay separate.",
		ExampleQuestion: "who is in my contacts?",
		Keywords: []string{
			"my contacts", "address book", "contact list", "contacts list",
			"who is in my contacts", "people i know",
		},
		DiscoveryAliases: []string{"contact", "contacts", "address book", "phonebook"},
		ActivityClass:    shared.ActivityClassCreation,
		ActivityLabel:    "contacts",
		SyncIdentity: SyncIdentity{
			Primary:  "vCard UID / email",
			Fallback: "phone → handle → name",
			Ready:    true,
			Note:     "Member-side creates are undetected until an entity freshness checker lands.",
		},
		EmptyMsg:         "no contact-capable services configured",
		DenyMsg:          "denied: data grant for agent access to contacts is not allowed",
		FailMsg:          "failed to fetch contacts",
		AppReadable:      true,
		CanonicalAllowed: true,
		SyncParticipant:  true,
		DefaultNone:      false,
		Search:           &SearchSpec{Fields: []string{"name", "emails", "phones", "handles", "organization"}, TitleField: "name"},
	},
	{
		ID:              "photos",
		Path:            "/me/photos",
		PermType:        "photos",
		Label:           "photos",
		Usage:           "photos, pictures, or their photo library",
		Summary:         "all user photos from every connected photo service in one neutral list (taken_at, dimensions, mime_type, filename, people[] as Contact identities, sources[] with canonical blob location). Google Photos contributes the user's last picker selection.",
		SyncRule:        "Photos merge on durable content hash (match=content_hash) when both sources carry a compatible digest; when one side lacks a hash, on matching normalized taken_at plus dimensions (match=taken_at_dimensions; filename alone never merges). people[] entries merge with the same contact identity matching used by /me/contacts. Photo bytes are never stored in Aegis. Google Photos uses the Picker API: the user must pick photos once before they appear here.",
		ExampleQuestion: "what photos do I have?",
		Keywords: []string{
			"my photos", "photo library", "my pictures", "picture library",
			"photos from", "pictures from", "photos do i have",
			"photos i have", "list my photos", "list my pictures",
			"google photos", "camera roll",
			// Singular / collection phrasing missed before issue #125
			// ("oldest photo in my collection" matched nothing).
			"photo", "picture",
			"photo collection", "photos in my", "pictures in my",
		},
		DiscoveryAliases: []string{"photo", "photos", "picture", "pictures", "camera roll", "images", "photo library"},
		ActivityClass:    shared.ActivityClassCreation,
		ActivityLabel:    "photos added",
		SyncParticipant: true,
		SyncIdentity: SyncIdentity{
			Primary:  "content hash",
			Fallback: "taken_at + dimensions",
			Ready:    true,
			Note:     "Immich provides upload and delete surfaces via ephemeral byte transfer (never stored in Aegis); Google Photos stays read-only (Picker API) and Bluesky stays share-only.",
		},
		EmptyMsg:          "no photo-capable services configured",
		DenyMsg:           "denied: data grant for agent access to photos is not allowed",
		FailMsg:           "failed to fetch photos",
		AppReadable:       true,
		CanonicalAllowed:  true,
		DefaultNone:       false,
		ExtraInstructions: "\n" + PhotoSourceDiscipline(),
		Search:            &SearchSpec{Fields: []string{"filename", "caption", "people"}, TitleField: "filename"},
	},
	{
		ID:              "events",
		Path:            "/me/events",
		PermType:        "events",
		Label:           "calendar events",
		Usage:           "calendar events, meetings, appointments, or their schedule",
		Summary:         "all calendar events from every connected calendar service in one neutral list (title, description, start_at, end_at, all_day, location, status, organizer, attendees as Contact identities, sources[])",
		SyncRule:        "Events merge on durable iCalUID + start when present (match=ical_uid); otherwise same title + start time + all-day flag (match=title_start). Each occurrence of a recurring event is its own entry. Event content stays on the source service.",
		ExampleQuestion: "what is on my calendar?",
		Keywords: []string{
			"my calendar", "my schedule", "on my calendar",
			"calendar events", "upcoming events", "upcoming meetings",
			"what meetings", "meetings do i have", "meetings i have",
			"appointments", "my events", "events this week",
			"google calendar", "what's on my calendar", "whats on my calendar",
		},
		DiscoveryAliases: []string{"calendar", "calendars", "events", "meetings", "appointments", "schedule", "agenda"},
		ActivityClass:    shared.ActivityClassCreation,
		ActivityLabel:    "calendar events",
		SyncIdentity: SyncIdentity{
			Primary:  "iCal UID",
			Fallback: "title + start",
			Ready:    true,
			Note:     "Member-side creates are undetected until an entity freshness checker lands.",
		},
		EmptyMsg:          "no calendar-capable services configured",
		DenyMsg:           "denied: data grant for agent access to events is not allowed",
		FailMsg:           "failed to fetch calendar events",
		AppReadable:       true,
		CanonicalAllowed:  true,
		SyncParticipant:   true,
		DefaultNone:       false,
		ExtraInstructions: " For scheduling or availability-only questions use GET {root}/me/freebusy — busy intervals only (start_at, end_at, all_day); never includes titles or attendees.",
		Search:            &SearchSpec{Fields: []string{"title", "description", "location", "calendar_name"}, TitleField: "title"},
	},
	{
		ID:              "messages",
		Path:            "/me/messages",
		PermType:        "messages",
		Label:           "messages",
		Usage:           "emails, messages, inbox, mail, or recent correspondence between people (not app notifications)",
		Summary:         "the user's mail collection from every message source in one neutral list (channel, subject, snippet, from/to/cc as Contact identities, sent_at, direction, read, entity_id, sources[]). Sources include live Gmail, Outlook (Microsoft 365) mail, IMAP and POP3 mailboxes, and the local archive (Gmail sync + Google Takeout). Messages are person-to-person text — not app/service notifications.",
		SyncRule:        "Gmail, Outlook (Microsoft 365) mail, IMAP and POP3 mailboxes, and Google Takeout are sources of one mail collection, synchronized on RFC Message-ID (match=message_id); otherwise same subject + from + sent_at (match=subject_from_time). Message bodies stay on the source service. Messages are person-to-person text (sent by or to the user) — app/service notifications are out of scope (future Notifications type). SMS/WhatsApp connectors are not implemented yet. Bluesky contributes the user's own posts and replies only.",
		ExampleQuestion: "what emails have I received recently?",
		Keywords: []string{
			"my email", "my emails", "my mail", "my inbox",
			"recent email", "recent emails", "recent messages",
			"emails have i", "emails i have", "emails i received",
			"check my email", "check my mail", "check my inbox",
			"messages in my inbox", "unread email", "unread emails",
			"google mail", "gmail inbox", "correspondence",
		},
		DiscoveryAliases: []string{"email", "emails", "mail", "inbox", "messages", "chats", "chat", "sms", "text messages", "dms", "direct messages", "correspondence", "drafts"},
		ActivityClass:    shared.ActivityClassCorrespondence,
		ActivityLabel:    "messages",
		SyncParticipant: false,
		SyncIdentity: SyncIdentity{
			Primary:  "RFC Message-ID",
			Fallback: "subject + from + sent_at",
			Ready:    false,
			Note:     "Read-only ingest into the local mail archive by design — messages are never written back to providers.",
		},
		EmptyMsg:          "no message-capable services configured",
		DenyMsg:           "denied: data grant for agent access to messages is not allowed",
		FailMsg:           "failed to fetch messages",
		AppReadable:       true,
		CanonicalAllowed:  true,
		DefaultNone:       false,
		OptimisticCopies:  true,
		ExtraInstructions: " Find mail on the same list endpoint: GET {root}/me/messages?q=…&from=…&to=…&after=YYYY-MM-DD&before=YYYY-MM-DD&label=…&sort=asc|desc&include_body=1 — q searches subject, snippet, and archived body text; from/to are addresses, never time bounds; use sort=asc for oldest/earliest/first message questions; include_body=1 fills body. Fetch one message with body at GET {root}/me/messages/{sources[].service}/{sources[].id}.",
		Search:            &SearchSpec{Fields: []string{"subject", "snippet"}, TitleField: "subject"},
	},
	{
		ID:              "transactions",
		Path:            "/me/transactions",
		PermType:        "transactions",
		Label:           "transactions",
		Usage:           "transactions, charges, spending, bank activity, budget line items, or money history",
		Summary:         "all financial transactions from every connected source in one neutral list (posted_at, authorized_at, amount as a signed decimal string, currency, description, merchant, category[] (multi-valued for YNAB splits), status, sources[]). Account fields never include full account numbers.",
		SyncRule:        "Transactions merge on durable provider_id (YNAB import_id, Quicken FITID) when present; otherwise same amount + posted day + normalized merchant (match=amount_date_merchant), with an adjacent-day (±1) pass for cross-provider duplicates. No Aegis category taxonomy — provider category only.",
		ExampleQuestion: "did we go over on groceries this month?",
		Keywords: []string{
			"transaction", "transactions", "my transactions",
			"spending", "my spending", "how much did i spend",
			"how much have i spent", "what did i spend",
			"charge", "charges", "card charge", "bank charge",
			"bank", "banking", "bank account", "bank activity",
			"card", "credit card", "debit card",
			"budget", "budgeting", "my budget",
			"money", "expenses", "expense", "spent",
			"groceries", "subscription", "subscriptions",
			"ynab", "quicken", "mint",
		},
		DiscoveryAliases: []string{"transaction", "transactions", "spending", "bank", "banking", "budget", "budgets", "expenses", "finances"},
		ActivityClass:    shared.ActivityClassPassive,
		ActivityLabel:    "transactions",
		SyncParticipant: false,
		SyncIdentity: SyncIdentity{
			Primary:  "provider id",
			Fallback: "amount + posted day + merchant",
			Ready:    false,
			Note:     "Local import store only — financial data is read-only by design.",
		},
		EmptyMsg:         "no transaction-capable services configured",
		DenyMsg:          "denied: data grant for agent access to transactions is not allowed",
		FailMsg:          "failed to fetch transactions",
		AppReadable:      true,
		CanonicalAllowed: true,
		DefaultNone:      false,
		Search:           &SearchSpec{Fields: []string{"description", "merchant", "category", "memo"}, TitleField: "description"},
	},
	{
		ID:              "places",
		Path:            "/me/places",
		PermType:        "places",
		Label:           "places",
		Usage:           "where I was, location history, visits, trips, places I've been, travel chronology, time at a place, or residence/absence timelines",
		Summary:         "visits and trips from every connected source in one neutral list (start_at, end_at, place{name,address,locality,country,lat,lng}, kind=visit|trip, mode for trips, confidence, sources[]). Models visit windows — not raw GPS streams. Coordinates require the precise permission.",
		SyncRule:        "Visits merge on durable provider_id when present; otherwise same start/end window + normalized place (match=window_place). Photos can be joined to visits by taken_at inside the window.",
		ExampleQuestion: "where was I last summer?",
		Keywords: []string{
			"where was i", "where was i?", "where have i been",
			"where did i go", "where did we go", "where were we",
			"location history", "my locations", "places i've been",
			"places i have been", "visit", "visits", "trip", "trips",
			"travel history", "travel chronology", "my travel",
			"was i out of town", "out of town", "was i away",
			"when was i in", "when did i visit", "when did we visit",
			"how long was i in", "how long did we stay",
			"timeline", "google timeline", "maps timeline",
			"owntracks", "dawarich", "significant locations",
			"residence", "absence timeline", "when was i home",
			"which beach was that", "where was that photo taken",
		},
		DiscoveryAliases: []string{"location", "locations", "places", "timeline", "visits", "trips", "travel", "gps", "location history"},
		ActivityClass:    shared.ActivityClassPassive,
		ActivityLabel:    "locations visited",
		SyncParticipant: false,
		SyncIdentity: SyncIdentity{
			Primary:  "provider id",
			Fallback: "days + rounded place key",
			Ready:    false,
			Note:     "Local import store only — visits are read-only by design.",
		},
		EmptyMsg:         "no places-capable services configured (enable places permissions and connect OwnTracks or import a Google Timeline export)",
		DenyMsg:          "denied: data grant for agent access to places is not allowed (places default to none — enable city, read, or precise)",
		FailMsg:          "failed to fetch places",
		AppReadable:      true,
		CanonicalAllowed: true,
		DefaultNone:      true,
		Search:           &SearchSpec{Fields: []string{"place"}, TitleField: "place"},
	},
	{
		ID:              "documents",
		Path:            "/me/documents",
		PermType:        "documents",
		Label:           "documents",
		Usage:           "documents, receipts, warranties, leases, insurance policies, tax letters, medical letters, or paperwork",
		Summary:         "user documents from every connected source in one neutral list (title, mime_type, created_at, modified_at, correspondent, document_type, tags[], excerpt when read is allowed, people[] as Contact identities, sources[] with blob_url on the canonical source). Document bytes stay on the source service. Full text is only at GET /me/documents/{service}/{id}/text.",
		SyncRule:        "Documents merge on durable entity_id (content checksum, then archive serial) when present; otherwise same title + created_at (match=title_created). metadata access returns titles/dates/tags only — no excerpt or text. Aegis does not store or OCR document files.",
		ExampleQuestion: "where is my lease?",
		Keywords: []string{
			"my documents", "document library", "paperwork",
			"receipt", "receipts", "warranty", "warranties",
			"lease", "leases", "rental agreement",
			"insurance policy", "insurance", "policy document",
			"tax letter", "tax document", "tax form",
			"medical letter", "medical document",
			"invoice", "invoices", "statement", "statements",
			"where is my", "find my document", "find my receipt",
			"find my warranty", "find my lease", "find my policy",
			"paperless",
		},
		DiscoveryAliases: []string{"document", "documents", "paperwork", "receipts", "leases", "warranties", "pdfs"},
		ActivityClass:    shared.ActivityClassCreation,
		ActivityLabel:    "documents added",
		SyncParticipant: false,
		SyncIdentity: SyncIdentity{
			Primary:  "content checksum",
			Fallback: "archive serial → title + created",
			Ready:    false,
			Note:     "Read-only ingest by design — document bytes stay at the source.",
		},
		EmptyMsg:         "no document-capable services configured",
		DenyMsg:          "denied: data grant for agent access to documents is not allowed",
		FailMsg:          "failed to fetch documents",
		AppReadable:      true,
		CanonicalAllowed: true,
		DefaultNone:      false,
		Search:           &SearchSpec{Fields: []string{"title", "correspondent", "document_type", "tags"}, TitleField: "title"},
	},
}

// BuiltinKindByID returns the registered built-in kind, or nil.
func BuiltinKindByID(id string) *LibraryKind {
	for i := range BuiltinLibraryKinds {
		if BuiltinLibraryKinds[i].ID == id {
			return &BuiltinLibraryKinds[i]
		}
	}
	return nil
}

// BuiltinKindIDs returns every built-in kind ID in registry order.
func BuiltinKindIDs() []string {
	out := make([]string, 0, len(BuiltinLibraryKinds))
	for _, k := range BuiltinLibraryKinds {
		out = append(out, k.ID)
	}
	return out
}

// AppReadableKindPaths returns list paths third-party app tokens may GET.
func AppReadableKindPaths() []string {
	out := make([]string, 0, len(BuiltinLibraryKinds))
	for _, k := range BuiltinLibraryKinds {
		if k.AppReadable {
			out = append(out, k.Path)
		}
	}
	return out
}

// CanonicalKindIDs returns kinds allowed in a service's canonical_for list.
func CanonicalKindIDs() []string {
	out := make([]string, 0, len(BuiltinLibraryKinds))
	for _, k := range BuiltinLibraryKinds {
		if k.CanonicalAllowed {
			out = append(out, k.ID)
		}
	}
	return out
}

// IsCanonicalKindID reports whether the kind may appear in canonical_for.
func IsCanonicalKindID(id string) bool {
	k := BuiltinKindByID(id)
	return k != nil && k.CanonicalAllowed
}

// SyncParticipantKindIDs returns kinds that take part in sync relationships
// (issue #365): connecting a source establishes a row per kind provided.
func SyncParticipantKindIDs() []string {
	out := make([]string, 0, len(BuiltinLibraryKinds))
	for _, k := range BuiltinLibraryKinds {
		if k.SyncParticipant {
			out = append(out, k.ID)
		}
	}
	return out
}

// IsSyncParticipantKindID reports whether the kind takes part in sync
// relationships (issue #365).
func IsSyncParticipantKindID(id string) bool {
	k := BuiltinKindByID(id)
	return k != nil && k.SyncParticipant
}

// Register the built-in kind rules with the shared rule table at package
// init so policy resolves level tokens and opt-in flags without importing
// this layer. User-defined packs register at load (issue #15).
func init() {
	for _, k := range BuiltinLibraryKinds {
		shared.RegisterKindRule(k.ID, shared.KindRule{
			DefaultNone: k.DefaultNone,
		})
	}
	// Opt-in disclosure route keys inherit their kind's DefaultNone
	// property (issue #348): the default key never opens a places view.
	for _, id := range []string{placesNamesRouteKey, placesCityRouteKey} {
		shared.MarkKindDefaultNone(id)
	}
}
