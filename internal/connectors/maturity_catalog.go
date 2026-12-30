package connectors

import "github.com/fudomunro/aegis/internal/shared"

// Connection maturity catalog (issue #247): the per-connection declaration
// of what each service offers in theory and what Aegis serves through the
// connection. The dashboard grades it into the maturity mark; nothing here
// is runtime data, so both the release-published build and the instance
// build read the same coverage statement.
//
// Entries are hand-declared next to the connectors they describe, the same
// class of metadata as Capabilities(). core's maturity_test.go holds them
// honest against the connectors themselves: every callable capability and
// every implemented library feed must be marked supported, and no entry may
// claim support for a kind the connector does not recognize at all. Field
// coverage is graded against MaturityContentFields.
//
// Add a kind row when a service offers a recognizable kind of thing
// Aegis does not serve — shows, audiobooks, photo albums, drafts, posts,
// budgets — because the unsupported gap is the point of the catalog. Do not
// add rows for concepts a supported type already carries as populated
// fields (Paperless tags and correspondents live on Document, so the
// documents row grades them). A connection whose only offered type is
// fully served and fully filled does read as "complete"; the per-type table
// on the page is what shows how narrow that is.

// ConnectionMaturityCatalog returns the maturity declaration for every
// connector-owned service, whether the transport is a live API or a local
// import store. Sample fixtures and the drift-injection harness are
// excluded: they are test surfaces, not connections to mature.
func ConnectionMaturityCatalog() []ConnectionMaturity {
	out := []ConnectionMaturity{
		spotifyMaturity(),
		youtubeMusicMaturity(),
		amazonMusicMaturity(),
		appleMusicMaturity(),
		googleGmailMaturity(),
		googlePhotosMaturity(),
		googleContactsMaturity(),
		googleCalendarMaturity(),
		microsoftCalendarMaturity(),
		microsoftContactsMaturity(),
		microsoftMailMaturity(),
		googleDriveMaturity(),
		immichMaturity(),
		blueskyMaturity(),
		ynabMaturity(),
		ownTracksMaturity(),
		calDAVMaturity(),
		cardDAVMaturity(),
		paperlessMaturity(),
		githubMaturity(),
		imapMailMaturity(),
		pop3MailMaturity(),
	}
	// Local import stores declare maturity beside the store (issue #393).
	for _, spec := range LocalImportStoreSpecs() {
		out = append(out, spec.Maturity())
	}
	return out
}

func signalMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   SignalServiceID,
		Transport: TransportArchive,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionImport,
			Label: "Import Signal chats",
		},
		Kinds: []KindMaturity{
			{Name: "messages", Description: "Imported chat messages", Supported: true,
				Fields: FieldCoverageFor("messages", "channel", "subject", "snippet", "body", "from", "to",
					"sent_at", "received_at", "direction", "read", "thread_id", "labels")},
			{Name: "contacts", Description: "Imported contacts", Supported: true,
				Fields: FieldCoverageFor("contacts", "name", "emails", "phones", "handles", "organization")},
			{Name: "groups", Description: "Group threads and members", Supported: false, WorkKind: shared.CoverageWorkLocalImport, WorkHint: "Local Signal database tables"},
			{Name: "attachments", Description: "Media and file attachments", Supported: false, WorkKind: shared.CoverageWorkLocalImport, WorkHint: "Metadata only — do not store media bytes in Aegis"},
		},
	}
}

func quickenMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   QuickenServiceID,
		Transport: TransportArchive,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionImport,
			Label: "Import Quicken exports",
		},
		Kinds: []KindMaturity{
			{Name: "transactions", Description: "Imported QIF/QFX line items", Supported: true,
				Fields: FieldCoverageFor("transactions", "posted_at", "amount", "currency", "description",
					"merchant", "category", "memo", "account", "status", "entity_id")},
			{Name: "accounts", Description: "Account registers and balances", Supported: false, WorkKind: shared.CoverageWorkLocalImport},
			{Name: "investments", Description: "Holdings and investment activity", Supported: false, WorkKind: shared.CoverageWorkLocalImport},
		},
	}
}

func timelineMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   TimelineServiceID,
		Transport: TransportArchive,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionImport,
			Label: "Import Timeline exports",
		},
		Kinds: []KindMaturity{
			{Name: "places", Description: "Imported Timeline visits and trips", Supported: true,
				Fields: FieldCoverageFor("places", "start_at", "end_at", "place", "kind", "mode", "confidence", "entity_id")},
			{Name: "location_points", Description: "Raw Timeline location points", Supported: false, WorkKind: shared.CoverageWorkLocalImport},
		},
	}
}

func linkedinMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   LinkedInServiceID,
		Transport: TransportArchive,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionImport,
			Label: "Import LinkedIn connections",
		},
		Kinds: []KindMaturity{
			{Name: "contacts", Description: "Imported LinkedIn connections", Supported: true,
				Fields: FieldCoverageFor("contacts", "name", "emails", "phones", "handles", "organization")},
			{Name: "messaging", Description: "InMail and direct messages", Supported: false, WorkKind: shared.CoverageWorkLocalImport},
			{Name: "posts", Description: "Posts and feed activity", Supported: false, WorkKind: shared.CoverageWorkLocalImport},
			{Name: "jobs", Description: "Job applications and saved jobs", Supported: false, WorkKind: shared.CoverageWorkLocalImport},
			{Name: "recommendations", Description: "Given and received recommendations", Supported: false, WorkKind: shared.CoverageWorkLocalImport},
		},
	}
}

func spotifyMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    SpotifyServiceID,
		Transport:  TransportAPI,
		Connection: "spotify",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Spotify",
		},
		Kinds: []KindMaturity{
			{Name: "user", Description: "Current user profile", Supported: true},
			{Name: "tracks", Description: "Saved and top tracks", Supported: true,
				LibraryKind: "tracks",
				Fields:      FieldCoverageFor("tracks", "name", "artists", "album", "duration_ms", "entity_id")},
			{Name: "albums", Description: "Saved albums", Supported: true,
				LibraryKind: "albums",
				Fields:      FieldCoverageFor("albums", "name", "artists", "entity_id")},
			{Name: "artists", Description: "Followed and top artists", Supported: true,
				LibraryKind: "artists",
				Fields:      FieldCoverageFor("artists", "name")},
			{Name: "playlists", Description: "User playlists", Supported: true,
				LibraryKind: "playlists",
				Fields:      FieldCoverageFor("playlists", "name", "description", "owner", "track_count")},
			{Name: "search", Description: "Catalog search", Supported: true},
			{Name: "library", Description: "Saved music collection", Supported: true},
			{Name: "recommendations", Description: "Personalized suggestions", Supported: true},
			{Name: "player", Description: "Playback state and devices", Supported: true},
			{Name: "shows", Description: "Podcasts and episodes", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "Saved shows and episodes via Web API"},
			{Name: "audiobooks", Description: "Audiobook catalog and saved books", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "Saved audiobooks via Web API"},
		},
	}
}

func youtubeMusicMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    YouTubeMusicServiceID,
		Transport:  TransportReverseEngineered,
		Connection: "google",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect YouTube Music",
		},
		Kinds: []KindMaturity{
			{Name: "user", Description: "Current user profile", Supported: true},
			{Name: "tracks", Description: "Liked songs and videos", Supported: true,
				LibraryKind: "tracks",
				Fields:      FieldCoverageFor("tracks", "name", "artists", "duration_ms", "duration")},
			{Name: "artists", Description: "Subscribed channels as artists", Supported: true,
				LibraryKind: "artists",
				Fields:      FieldCoverageFor("artists", "name")},
			{Name: "playlists", Description: "User playlists", Supported: true,
				LibraryKind: "playlists",
				Fields:      FieldCoverageFor("playlists", "name", "description", "owner", "track_count")},
			{Name: "albums", Description: "Albums in the catalog", Supported: false, WorkKind: shared.CoverageWorkConnectorKind, LibraryKind: "albums"},
			{Name: "search", Description: "Catalog search", Supported: true},
			{Name: "library", Description: "Saved music collection", Supported: true},
			{Name: "channels", Description: "Channel subscriptions", Supported: true},
			{Name: "podcasts", Description: "Podcast shows and episodes", Supported: false, WorkKind: shared.CoverageWorkNewKind},
		},
	}
}

func amazonMusicMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    AmazonMusicServiceID,
		Transport:  TransportReverseEngineered,
		Connection: "amazon",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Amazon Music",
		},
		Kinds: []KindMaturity{
			{Name: "user", Description: "Current user profile", Supported: true},
			{Name: "tracks", Description: "Songs, including playlist items", Supported: true,
				LibraryKind: "tracks",
				Fields:      FieldCoverageFor("tracks", "name", "artists", "album", "duration_ms", "duration", "entity_id")},
			{Name: "albums", Description: "Albums", Supported: true,
				LibraryKind: "albums",
				Fields:      FieldCoverageFor("albums", "name")},
			{Name: "artists", Description: "Artists", Supported: true,
				LibraryKind: "artists",
				Fields:      FieldCoverageFor("artists", "name")},
			{Name: "playlists", Description: "User playlists", Supported: true,
				LibraryKind: "playlists",
				Fields:      FieldCoverageFor("playlists", "name", "description", "owner", "track_count")},
			{Name: "search", Description: "Catalog search", Supported: true},
			{Name: "library", Description: "Saved music collection", Supported: true},
			{Name: "recommendations", Description: "Personalized suggestions", Supported: true},
			{Name: "shows", Description: "Podcasts and stations", Supported: false, WorkKind: shared.CoverageWorkNewKind},
		},
	}
}

func appleMusicMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   AppleMusicServiceID,
		Transport: TransportAPI,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionSetup,
			Label: "Set up Apple Music",
		},
		Kinds: []KindMaturity{
			{Name: "tracks", Description: "Library songs (liked/saved tracks)", Supported: true,
				LibraryKind: "tracks",
				Fields:      FieldCoverageFor("tracks", "name", "artists", "album", "duration_ms", "entity_id")},
			{Name: "albums", Description: "Library albums", Supported: true,
				LibraryKind: "albums",
				Fields:      FieldCoverageFor("albums", "name", "artists", "entity_id")},
			{Name: "artists", Description: "Library artists", Supported: true,
				LibraryKind: "artists",
				Fields:      FieldCoverageFor("artists", "name")},
			{Name: "playlists", Description: "Library playlists", Supported: true,
				LibraryKind: "playlists",
				Fields:      FieldCoverageFor("playlists", "name", "description")},
			{Name: "shows", Description: "Podcasts and stations", Supported: false, WorkKind: shared.CoverageWorkNewKind},
		},
	}
}

func googleGmailMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    GoogleGmailServiceID,
		Transport:  TransportAPI,
		Connection: "google",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Gmail",
		},
		Kinds: []KindMaturity{
			{Name: "messages", Description: "Mail messages and threads", Supported: true,
				LibraryKind: "messages",
				Fields: FieldCoverageFor("messages", "channel", "subject", "snippet", "body", "from", "to", "cc",
					"sent_at", "received_at", "direction", "read", "thread_id", "entity_id", "labels")},
			{Name: "documents", Description: "Attachments surfaced as documents", Supported: true,
				LibraryKind: "documents",
				Fields: FieldCoverageFor("documents", "title", "mime_type", "created_at", "correspondent", "document_type", "excerpt", "people", "entity_id")},
			{Name: "drafts", Description: "Unsent draft messages", Supported: false, LibraryKind: "messages", WorkKind: shared.CoverageWorkConnectorKind, WorkHint: "Gmail drafts list endpoint"},
		},
	}
}

func googlePhotosMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    GooglePhotosServiceID,
		Transport:  TransportAPI,
		Connection: "google",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Google Photos",
		},
		Kinds: []KindMaturity{
			{Name: "photos", Description: "Picked library media items", Supported: true,
				LibraryKind: "photos",
				Fields:      FieldCoverageFor("photos", "taken_at", "width", "height", "mime_type", "filename")},
			{Name: "albums", Description: "Photo albums", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "Picker albums / Takeout metadata"},
			{Name: "people", Description: "Face groupings and people", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "Takeout export metadata"},
		},
	}
}

func googleContactsMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    GoogleContactsServiceID,
		Transport:  TransportAPI,
		Connection: "google",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Google Contacts",
		},
		Kinds: []KindMaturity{
			{Name: "contacts", Description: "People API contacts", Supported: true,
				LibraryKind: "contacts",
				Fields:      FieldCoverageFor("contacts", "name", "emails", "phones", "organization")},
		},
	}
}

func githubMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    GitHubServiceID,
		Transport:  TransportAPI,
		Connection: "github",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect GitHub",
		},
		Kinds: []KindMaturity{
			{Name: "contacts", Description: "Organization members and followed users", Supported: true,
				LibraryKind: "contacts",
				Fields:      FieldCoverageFor("contacts", "name", "emails", "handles", "organization")},
			{Name: "repositories", Description: "Source repositories and code", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "GitHub REST repositories API"},
			{Name: "issues", Description: "Issues and pull requests", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "GitHub REST issues API"},
			{Name: "activity", Description: "Contribution and event feed", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "GitHub events API"},
		},
	}
}

func googleCalendarMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    GoogleCalendarServiceID,
		Transport:  TransportAPI,
		Connection: "google",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Google Calendar",
		},
		Kinds: []KindMaturity{
			{Name: "events", Description: "Calendar entries", Supported: true,
				LibraryKind: "events",
				Fields: FieldCoverageFor("events", "title", "description", "start_at", "end_at", "all_day",
					"location", "status", "calendar_id", "calendar_name", "organizer", "attendees", "entity_id")},
			{Name: "freebusy", Description: "Free/busy availability blocks", Supported: false, SkipCoverage: true, WorkHint: "Served via /me/freebusy disclosure route"},
		},
	}
}

func microsoftCalendarMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    MicrosoftCalendarServiceID,
		Transport:  TransportAPI,
		Connection: "microsoft",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Microsoft Calendar",
		},
		Kinds: []KindMaturity{
			{Name: "events", Description: "Calendar entries", Supported: true,
				LibraryKind: "events",
				Fields: FieldCoverageFor("events", "title", "description", "start_at", "end_at", "all_day",
					"location", "status", "calendar_id", "organizer", "attendees", "entity_id")},
			{Name: "freebusy", Description: "Free/busy availability blocks", Supported: false, SkipCoverage: true, WorkHint: "Served via /me/freebusy disclosure route"},
			{Name: "messages", Description: "Outlook mail", Supported: false, SkipCoverage: true, WorkHint: "Served via the Microsoft Mail connector"},
		},
	}
}

func microsoftContactsMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    MicrosoftContactsServiceID,
		Transport:  TransportAPI,
		Connection: "microsoft",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Microsoft Contacts",
		},
		Kinds: []KindMaturity{
			{Name: "contacts", Description: "Microsoft Graph contacts", Supported: true,
				LibraryKind: "contacts",
				Fields:      FieldCoverageFor("contacts", "name", "emails", "phones", "organization")},
		},
	}
}

func microsoftMailMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    MicrosoftMailServiceID,
		Transport:  TransportAPI,
		Connection: "microsoft",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Microsoft Mail",
		},
		Kinds: []KindMaturity{
			{Name: "messages", Description: "Outlook mail messages", Supported: true,
				LibraryKind: "messages",
				Fields: FieldCoverageFor("messages", "channel", "subject", "snippet", "body", "from", "to", "cc",
					"sent_at", "received_at", "direction", "read", "thread_id", "entity_id", "labels")},
			{Name: "drafts", Description: "Unsent draft messages", Supported: false, LibraryKind: "messages", WorkKind: shared.CoverageWorkConnectorKind, WorkHint: "Graph Mail.Read drafts endpoint"},
		},
	}
}

func googleDriveMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:    GoogleDriveServiceID,
		Transport:  TransportAPI,
		Connection: "google",
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Google Drive",
		},
		Kinds: []KindMaturity{
			{Name: "documents", Description: "Drive files and exports", Supported: true,
				LibraryKind: "documents",
				Fields: FieldCoverageFor("documents", "title", "mime_type", "created_at", "modified_at",
					"correspondent", "document_type", "excerpt", "people", "entity_id")},
		},
	}
}

func immichMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   ImmichServiceID,
		Transport: TransportAPI,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionSetup,
			Label: "Set up Immich",
		},
		Kinds: []KindMaturity{
			{Name: "photos", Description: "Library assets", Supported: true,
				LibraryKind: "photos",
				Fields:      FieldCoverageFor("photos", "taken_at", "width", "height", "mime_type", "filename", "caption")},
			{Name: "albums", Description: "Photo albums and shared albums", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "Immich albums REST endpoints"},
			{Name: "people", Description: "Recognized people and faces", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "Immich people REST endpoints"},
		},
	}
}

func blueskyMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   BlueskyServiceID,
		Transport: TransportProtocol,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Bluesky",
		},
		Kinds: []KindMaturity{
			{Name: "messages", Description: "Notifications and chat messages", Supported: true,
				LibraryKind: "messages",
				Fields: FieldCoverageFor("messages", "channel", "subject", "snippet", "body", "from",
					"sent_at", "received_at", "direction", "read", "thread_id", "entity_id", "labels")},
			{Name: "photos", Description: "Post images and photo sharing", Supported: true,
				LibraryKind: "photos",
				Fields:      FieldCoverageFor("photos", "taken_at", "width", "height", "mime_type", "filename", "caption")},
			{Name: "contacts", Description: "Profiles and follows", Supported: true,
				LibraryKind: "contacts",
				Fields:      FieldCoverageFor("contacts", "name", "handles")},
			{Name: "posts", Description: "Feed posts and threads", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "AT Protocol repo records"},
			{Name: "feeds", Description: "Custom feeds and timelines", Supported: false, WorkKind: shared.CoverageWorkNewKind},
			{Name: "likes", Description: "Likes and reposts", Supported: false, WorkKind: shared.CoverageWorkNewKind},
		},
	}
}

func ynabMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   YNABServiceID,
		Transport: TransportAPI,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionSetup,
			Label: "Set up YNAB",
		},
		Kinds: []KindMaturity{
			{Name: "transactions", Description: "Budget transactions", Supported: true,
				LibraryKind: "transactions",
				Fields: FieldCoverageFor("transactions", "posted_at", "amount", "currency", "description",
					"merchant", "category", "memo", "account", "status", "entity_id")},
			{Name: "accounts", Description: "Budget accounts and balances", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "YNAB accounts endpoint"},
			{Name: "budgets", Description: "Budgets themselves", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "YNAB plans endpoint"},
			{Name: "categories", Description: "Category groups and targets", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "YNAB categories endpoint"},
		},
	}
}

func ownTracksMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   OwnTracksServiceID,
		Transport: TransportAPI,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect OwnTracks",
		},
		Kinds: []KindMaturity{
			{Name: "places", Description: "Recorder visits and trips", Supported: true,
				LibraryKind: "places",
				Fields:      FieldCoverageFor("places", "start_at", "end_at", "place", "kind", "mode", "confidence", "entity_id")},
			{Name: "location_points", Description: "Raw GPS samples", Supported: false, WorkKind: shared.CoverageWorkConnectorKind, LibraryKind: "places", WorkHint: "OwnTracks Recorder locations endpoint"},
		},
	}
}

func calDAVMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   CalDAVServiceID,
		Transport: TransportProtocol,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect CalDAV",
		},
		Kinds: []KindMaturity{
			{Name: "events", Description: "Calendar entries", Supported: true,
				LibraryKind: "events",
				Fields: FieldCoverageFor("events", "title", "description", "start_at", "end_at", "all_day",
					"location", "status", "calendar_id", "calendar_name", "organizer", "attendees", "entity_id")},
			{Name: "todos", Description: "VTODO tasks", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "CalDAV VTODO components"},
			{Name: "journals", Description: "VJOURNAL entries", Supported: false, WorkKind: shared.CoverageWorkNewKind, WorkHint: "CalDAV VJOURNAL components"},
		},
	}
}

func cardDAVMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   CardDAVServiceID,
		Transport: TransportProtocol,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect CardDAV",
		},
		Kinds: []KindMaturity{
			{Name: "contacts", Description: "Address book contacts", Supported: true,
				LibraryKind: "contacts",
				Fields:      FieldCoverageFor("contacts", "name", "emails", "phones", "handles", "organization")},
		},
	}
}

func paperlessMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   PaperlessServiceID,
		Transport: TransportAPI,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect Paperless",
		},
		Kinds: []KindMaturity{
			{Name: "documents", Description: "Archived documents", Supported: true,
				LibraryKind: "documents",
				Fields:      FieldCoverageFor("documents", "title", "mime_type", "created_at", "modified_at",
					"correspondent", "document_type", "tags", "excerpt", "people", "entity_id")},
		},
	}
}

func imapMailMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   ImapMailServiceID,
		Transport: TransportProtocol,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect IMAP Mail",
		},
		Kinds: []KindMaturity{
			{Name: "messages", Description: "Mail messages over IMAP", Supported: true,
				LibraryKind: "messages",
				Fields: FieldCoverageFor("messages", "channel", "subject", "snippet", "body", "from", "to",
					"sent_at", "received_at", "direction", "read", "thread_id", "entity_id", "labels")},
			{Name: "folders", Description: "Multi-folder archive sync beyond the configured mailbox", Supported: false, LibraryKind: "messages", WorkKind: shared.CoverageWorkConnectorKind, WorkHint: "IMAP LIST across subscribed folders"},
			{Name: "drafts", Description: "Unsent draft messages", Supported: false, LibraryKind: "messages", WorkKind: shared.CoverageWorkConnectorKind, WorkHint: "IMAP Drafts folder sync"},
		},
	}
}

func pop3MailMaturity() ConnectionMaturity {
	return ConnectionMaturity{
		Service:   Pop3MailServiceID,
		Transport: TransportProtocol,
		Start: shared.OwnershipAction{
			Kind:  shared.OwnershipActionConnect,
			Label: "Connect POP3 Mail",
		},
		Kinds: []KindMaturity{
			{Name: "messages", Description: "Mail messages over POP3", Supported: true,
				LibraryKind: "messages",
				Fields: FieldCoverageFor("messages", "channel", "subject", "snippet", "body", "from", "to",
					"sent_at", "received_at", "direction", "read", "entity_id")},
			{Name: "folders", Description: "Server-side folders (POP3 carries one inbox)", Supported: false, SkipCoverage: true},
		},
	}
}

// MaturityByService indexes the catalog by connector ID.
func MaturityByService() map[string]ConnectionMaturity {
	cat := ConnectionMaturityCatalog()
	out := make(map[string]ConnectionMaturity, len(cat))
	for _, m := range cat {
		out[m.Service] = m
	}
	return out
}

// ServiceMaturity returns the declared maturity entry for id, or false.
func ServiceMaturity(id string) (ConnectionMaturity, bool) {
	m, ok := MaturityByService()[id]
	return m, ok
}

// MaturityForConnection returns every catalog entry sharing connectionID
// (e.g. "google", "microsoft", "github"), in catalog order.
func MaturityForConnection(connectionID string) []ConnectionMaturity {
	if connectionID == "" {
		return nil
	}
	var out []ConnectionMaturity
	for _, m := range ConnectionMaturityCatalog() {
		if m.Connection == connectionID {
			out = append(out, m)
		}
	}
	return out
}
