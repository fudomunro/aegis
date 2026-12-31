package kinds

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

type activityPhotoConn struct {
	photos []Photo
	err    error
}

func (c activityPhotoConn) ListUserPhotos(context.Context) ([]Photo, bool, error) { return c.photos, false, c.err }

type activityDocConn struct {
	docs []Document
	err  error
}

func (c activityDocConn) ListUserDocuments(context.Context) ([]Document, bool, error) { return c.docs, false, c.err }
func (c activityDocConn) FetchDocumentText(context.Context, string) (string, bool, error) {
	return "", false, nil
}

type activityEventConn struct {
	events []CalendarEvent
}

func (c activityEventConn) ListCalendarEvents(context.Context) ([]CalendarEvent, bool, error) {
	return c.events, false, nil
}

type activityPlaylistConn struct {
	playlists []Playlist
}

func (c activityPlaylistConn) ListUserPlaylists(context.Context) ([]Playlist, bool, error) {
	return c.playlists, false, nil
}

type activityContactConn struct {
	contacts []Contact
}

func (c activityContactConn) ListUserContacts(context.Context) ([]Contact, bool, error) {
	return c.contacts, false, nil
}

type activityTrackConn struct {
	tracks []Track
}

func (c activityTrackConn) ListUserLikedTracks(context.Context) ([]Track, bool, error) {
	return c.tracks, false, nil
}

type activityAlbumConn struct {
	albums []Album
}

func (c activityAlbumConn) ListUserSavedAlbums(context.Context) ([]Album, bool, error) {
	return c.albums, false, nil
}

type activityPlaceConn struct {
	visits []PlaceVisit
}

func (c activityPlaceConn) ListUserPlaceVisits(context.Context) ([]PlaceVisit, bool, error) {
	return c.visits, false, nil
}

type activityTxConn struct {
	txs []Transaction
}

func (c activityTxConn) ListUserTransactions(context.Context) ([]Transaction, bool, error) {
	return c.txs, false, nil
}

type activityMsgConn struct {
	msgs []Message
}

func (c activityMsgConn) ListMessages(context.Context) ([]Message, bool, error) {
	return c.msgs, false, nil
}

type fakeActivityMail struct {
	avail bool
	msgs  []Message
	docs  []Document
	err   error
}

func (f *fakeActivityMail) Available() bool                               { return f.avail }
func (f *fakeActivityMail) Readable(*http.Request) bool                   { return true }
func (f *fakeActivityMail) Get(string, string, string) (Message, bool)    { return Message{}, false }
func (f *fakeActivityMail) Inventory() []MailSourceStatus                 { return nil }
func (f *fakeActivityMail) SourceLastSynced(string) (string, bool)        { return "", false }
func (f *fakeActivityMail) Parent(string) string                          { return "" }
func (f *fakeActivityMail) AttachmentText(string, string, string) (string, bool) { return "", false }
func (f *fakeActivityMail) AttachmentBytes(string, string, string) ([]byte, string, string, bool) {
	return nil, "", "", false
}
func (f *fakeActivityMail) List(_ context.Context, q MailQuery) ([]Message, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	return f.msgs, false, nil
}
func (f *fakeActivityMail) ListAttachments(_ context.Context, q MailAttachmentQuery) ([]Document, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	return f.docs, false, nil
}

func TestBuiltinKinds_ActivityClassesDeclared(t *testing.T) {
	valid := map[string]bool{
		shared.ActivityClassCreation:        true,
		shared.ActivityClassCorrespondence:  true,
		shared.ActivityClassPassive:         true,
	}
	for _, k := range BuiltinLibraryKinds {
		if !valid[k.ActivityClass] {
			t.Errorf("kind %q has invalid ActivityClass %q", k.ID, k.ActivityClass)
		}
		if k.ActivityLabel == "" {
			t.Errorf("kind %q missing ActivityLabel", k.ID)
		}
		if shared.ActivityClassRank(k.ActivityClass) < 0 {
			t.Errorf("kind %q rank invalid", k.ID)
		}
	}
}

func TestKinds_RecentActivityExtractors(t *testing.T) {
	now := time.Date(2026, 6, 15, 18, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now

	recent := now.Add(-2 * time.Hour).Format(time.RFC3339)
	old := now.Add(-72 * time.Hour).Format(time.RFC3339)
	future := now.Add(24 * time.Hour).Format(time.RFC3339)

	h := &fakeHost{
		connectors: map[string]any{
			"photo-svc": activityPhotoConn{
				photos: []Photo{
					{Filename: "sunset.jpg", TakenAt: recent, Sources: []PhotoSource{{Service: "photo-svc", ServiceName: "Photo Vault"}}},
					{Filename: "old.jpg", TakenAt: old, Sources: []PhotoSource{{Service: "photo-svc", ServiceName: "Photo Vault"}}},
					{Filename: "corrupt.jpg", TakenAt: future, Sources: []PhotoSource{{Service: "photo-svc", ServiceName: "Photo Vault"}}},
				},
			},
			"auth-err-svc": activityPhotoConn{err: ErrUnauthorized},
			"blocked-doc":  activityDocConn{docs: []Document{{Title: "blocked.pdf", CreatedAt: recent}}},
			"doc-svc": activityDocConn{
				docs: []Document{
					{Title: "Lease Renewal.pdf", CreatedAt: recent, Sources: []DocumentSource{{Service: "doc-svc", ServiceName: "Drive"}}},
					{Title: "Old.pdf", CreatedAt: old, Sources: []DocumentSource{{Service: "doc-svc", ServiceName: "Drive"}}},
				},
			},
			"cal-svc": activityEventConn{
				events: []CalendarEvent{
					{Title: "Design review", StartAt: recent, Extra: map[string]any{"created": recent}, Sources: []CalendarEventSource{{Service: "cal-svc", ServiceName: "Calendar"}}},
					{Title: "Standup", StartAt: recent, Sources: []CalendarEventSource{{Service: "cal-svc", ServiceName: "Calendar"}}},
					{Title: "Cancelled", Status: "cancelled", StartAt: recent, Sources: []CalendarEventSource{{Service: "cal-svc", ServiceName: "Calendar"}}},
					{Title: "Next month", StartAt: future, Sources: []CalendarEventSource{{Service: "cal-svc", ServiceName: "Calendar"}}},
				},
			},
			"pl-svc": activityPlaylistConn{
				playlists: []Playlist{
					{Name: "Summer Mix", Sources: []PlaylistSource{{Service: "pl-svc", ServiceName: "Music", Copy: &CopyInfo{AsOf: recent}}}},
					{Name: "Old Mix", Sources: []PlaylistSource{{Service: "pl-svc", ServiceName: "Music", Copy: &CopyInfo{AsOf: old}}}},
				},
			},
			"ct-svc": activityContactConn{
				contacts: []Contact{
					{Name: "Alex Rivera", Extra: map[string]any{"updated_at": recent}, Sources: []ContactSource{{Service: "ct-svc", ServiceName: "Contacts"}}},
				},
			},
			"tr-svc": activityTrackConn{
				tracks: []Track{
					{Name: "Blue Hour", Artists: []Artist{{Name: "Echo"}}, Extra: map[string]any{"played_at": recent}, Sources: []TrackSource{{Service: "tr-svc", ServiceName: "Streamer"}}},
				},
			},
			"al-svc": activityAlbumConn{
				albums: []Album{
					{Name: "Night Drive", Sources: []AlbumSource{{Service: "al-svc", ServiceName: "Streamer", Extra: map[string]any{"added_at": recent}}}},
				},
			},
			"plc-svc": activityPlaceConn{
				visits: []PlaceVisit{
					{StartAt: recent, Kind: PlaceKindVisit, Place: Place{Name: "Corner Cafe", Locality: "Portland", Country: "US"}, Sources: []PlaceVisitSource{{Service: "plc-svc", ServiceName: "Timeline"}}},
					{StartAt: old, Kind: PlaceKindVisit, Place: Place{Locality: "Seattle"}, Sources: []PlaceVisitSource{{Service: "plc-svc", ServiceName: "Timeline"}}},
				},
			},
			"tx-svc": activityTxConn{
				txs: []Transaction{
					{PostedAt: recent, Amount: "-12.50", Merchant: "Neighborhood Bakery", Sources: []TransactionSource{{Service: "tx-svc", ServiceName: "Budget"}}},
				},
			},
			"social-svc": activityMsgConn{
				msgs: []Message{
					{Channel: MessageChannelSocial, Subject: "Shipping update", SentAt: recent, Direction: "outbound", Sources: []MessageSource{{Service: "social-svc", ServiceName: "Social"}}},
					{Channel: MessageChannelSocial, Subject: "Second post", SentAt: recent, Direction: "outbound", Sources: []MessageSource{{Service: "social-svc", ServiceName: "Social"}}},
				},
			},
		},
		services: []ServiceView{
			{ID: "auth-err-svc", Name: "Auth Error Service", Action: "inject"},
			{ID: "blocked-doc", Name: "Blocked", Action: "block"},
			{ID: "doc-svc", Name: "Doc Service", Action: "inject"},
		},
	}

	mailArch := &fakeActivityMail{
		avail: true,
		msgs: []Message{
			{Channel: MessageChannelEmail, Subject: "Hello from Sam", SentAt: recent, Direction: "inbound", From: &Contact{Name: "Sam"}, Sources: []MessageSource{{Service: "mail-archive", ServiceName: "Mail archive"}}},
			{Channel: MessageChannelEmail, Subject: "Future corrupt", SentAt: future, Direction: "inbound", Sources: []MessageSource{{Service: "mail-archive", ServiceName: "Mail archive"}}},
		},
		docs: []Document{
			{Title: "Receipt.pdf", CreatedAt: recent, Sources: []DocumentSource{{Service: "mail-archive", ServiceName: "Mail archive"}}},
		},
	}
	deps := Deps{MailArchive: mailArch}

	extractors := Builtin(h, &Engine{}, deps)
	byID := map[string]RecentActivityExtractor{}
	for _, k := range extractors {
		if ext, ok := k.(RecentActivityExtractor); ok {
			byID[k.Def().ID] = ext
		}
	}

	opts := ActivityFetchOptions{AllowLive: true, MaxSamples: 3}

	// Photos: active_creation, 1 added (ignores old & corrupt future), 1 configured auth failure reported.
	phRes := byID["photos"].RecentActivity(context.Background(), since, until, opts)
	if phRes.Group.ActivityClass != shared.ActivityClassCreation || phRes.Group.TotalCount != 1 || phRes.Group.AuthoredCount != 1 {
		t.Fatalf("photos activity = %+v", phRes.Group)
	}
	if len(phRes.SourcesFailed) != 1 || phRes.SourcesFailed[0].Status != "unauthorized" {
		t.Fatalf("photos failures = %+v", phRes.SourcesFailed)
	}
	if phRes.Group.Summary != "1 photo added" {
		t.Fatalf("photos summary = %q", phRes.Group.Summary)
	}
	// Unconfigured unauthorized connector does not flood SourcesFailed.
	unauthOnlyHost := &fakeHost{connectors: map[string]any{"unconfigured-photo": activityPhotoConn{err: ErrUnauthorized}}}
	unauthOnlyRes := newPhotosKind(unauthOnlyHost, &Engine{}, Deps{}).(*photosKind).RecentActivity(context.Background(), since, until, opts)
	if len(unauthOnlyRes.SourcesFailed) != 0 {
		t.Fatalf("expected unconfigured ErrUnauthorized omitted, got %+v", unauthOnlyRes.SourcesFailed)
	}

	// AllowLive=false skips live photo providers.
	phLocal := byID["photos"].RecentActivity(context.Background(), since, until, ActivityFetchOptions{AllowLive: false})
	if phLocal.Group.TotalCount != 0 || phLocal.SourcesOK != 0 {
		t.Fatalf("photos AllowLive=false = %+v", phLocal)
	}

	// Documents: active_creation, combines live doc-svc + local mail archive, skips blocked-doc.
	docRes := byID["documents"].RecentActivity(context.Background(), since, until, opts)
	if docRes.Group.TotalCount != 2 || docRes.Group.AuthoredCount != 2 || len(docRes.Group.Sources) != 2 {
		t.Fatalf("documents activity = %+v", docRes.Group)
	}
	if docRes.Group.Summary != "2 documents added" {
		t.Fatalf("documents summary = %q", docRes.Group.Summary)
	}

	// Events: active_creation, 2 non-cancelled events in window (1 created, 1 scheduled).
	evRes := byID["events"].RecentActivity(context.Background(), since, until, opts)
	if evRes.Group.TotalCount != 2 || evRes.Group.AuthoredCount != 1 {
		t.Fatalf("events activity = %+v", evRes.Group)
	}

	// Playlists & Contacts: active_creation.
	plRes := byID["playlists"].RecentActivity(context.Background(), since, until, opts)
	if plRes.Group.TotalCount != 1 || plRes.Group.ActivityClass != shared.ActivityClassCreation {
		t.Fatalf("playlists activity = %+v", plRes.Group)
	}
	ctRes := byID["contacts"].RecentActivity(context.Background(), since, until, opts)
	if ctRes.Group.TotalCount != 1 || ctRes.Group.ActivityClass != shared.ActivityClassCreation {
		t.Fatalf("contacts activity = %+v", ctRes.Group)
	}

	// Messages: correspondence — 2 outbound social posts + 1 inbound email from archive, ignores future 2038-style corrupt date.
	msgRes := byID["messages"].RecentActivity(context.Background(), since, until, opts)
	if msgRes.Group.ActivityClass != shared.ActivityClassCorrespondence {
		t.Fatalf("messages class = %q", msgRes.Group.ActivityClass)
	}
	if msgRes.Group.AuthoredCount != 2 || msgRes.Group.ReceivedCount != 1 || msgRes.Group.TotalCount != 3 {
		t.Fatalf("messages activity = %+v", msgRes.Group)
	}
	if msgRes.Group.Summary != "2 sent, 1 received" {
		t.Fatalf("messages summary = %q", msgRes.Group.Summary)
	}

	// Messages AllowLive=false still inspects local mail archive.
	msgLocal := byID["messages"].RecentActivity(context.Background(), since, until, ActivityFetchOptions{AllowLive: false})
	if msgLocal.Group.ReceivedCount != 1 || msgLocal.Group.AuthoredCount != 0 {
		t.Fatalf("messages AllowLive=false = %+v", msgLocal.Group)
	}

	// Passive kinds: places, tracks, albums, transactions.
	for _, tc := range []struct {
		id        string
		wantTotal int
	}{
		{"places", 1},
		{"tracks", 1},
		{"albums", 1},
		{"transactions", 1},
	} {
		r := byID[tc.id].RecentActivity(context.Background(), since, until, opts)
		if r.Group.ActivityClass != shared.ActivityClassPassive || r.Group.TotalCount != tc.wantTotal {
			t.Errorf("%s activity = %+v", tc.id, r.Group)
		}
	}
}

func TestUserDefinedKind_RecentActivity_LocalFileJSON(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now

	feed := `[
		{"id":"1","title":"Systems Design","added_at":"` + now.Add(-time.Hour).Format(time.RFC3339) + `"},
		{"id":"2","title":"Old Book","added_at":"` + now.Add(-96*time.Hour).Format(time.RFC3339) + `"}
	]`
	if err := os.WriteFile(filepath.Join(dir, "books.json"), []byte(feed), 0o600); err != nil {
		t.Fatal(err)
	}
	schema := UserDefinedKindSchema{
		Version: "1",
		ID:      "reading-list",
		Label:   "reading list",
		Usage:   "books",
		Summary: "books",
		Fields: map[string]UserDefinedField{
			"title":    {Type: "string"},
			"added_at": {Type: "date"},
		},
		Identity: UserDefinedIdentity{Fields: []string{"title"}},
		Sources: []UserDefinedSourceSpec{
			{ID: "local-books", Name: "Local Books", Kind: "file_json", Path: "books.json", FieldMap: map[string]string{"title": "title", "added_at": "added_at"}},
		},
	}
	if err := schema.Normalize(); err != nil {
		t.Fatal(err)
	}
	k := UserDefined(&fakeHost{}, &Engine{}, schema, UserDefinedDeps{
		BaseDir: func(string) string { return dir },
	})
	ext, ok := k.(RecentActivityExtractor)
	if !ok {
		t.Fatal("userDefinedKind must implement RecentActivityExtractor")
	}
	// Works even with AllowLive=false because file_json is local.
	res := ext.RecentActivity(context.Background(), since, until, ActivityFetchOptions{AllowLive: false})
	if res.Group.ActivityClass != shared.ActivityClassCreation || res.Group.TotalCount != 1 || res.Group.AuthoredCount != 1 {
		t.Fatalf("udk activity = %+v", res.Group)
	}
	if len(res.Group.Items) != 1 || res.Group.Items[0].Label != "Systems Design" {
		t.Fatalf("udk items = %+v", res.Group.Items)
	}

	// Mail archive error is fail-open and surfaces failure status.
	badMail := &fakeActivityMail{avail: true, err: errors.New("db locked")}
	mk := newMessagesKind(&fakeHost{}, &Engine{}, Deps{MailArchive: badMail}).(*messagesKind)
	mRes := mk.RecentActivity(context.Background(), since, until, ActivityFetchOptions{AllowLive: false})
	if mRes.Group.TotalCount != 0 || len(mRes.SourcesFailed) != 1 {
		t.Fatalf("fail-open mail error = %+v", mRes)
	}
}
