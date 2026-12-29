package connectors

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/kinds"
)

func TestGoogleContacts_DeleteContacts_IfMatchAndIdempotent404(t *testing.T) {
	var sawIfMatch string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawIfMatch = r.Header.Get("If-Match")
		if r.Method != http.MethodDelete {
			t.Fatalf("method = %s, want DELETE", r.Method)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "people/ok"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "people/gone"):
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "people/changed"):
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			http.Error(w, "bad", http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	h := newTestHostWithService(GoogleContactsServiceID, ts.URL, "https://aegis.example.com")
	h.setToken(GoogleContactsServiceID, "tok")
	c := NewGoogleContactsConnector(h)

	res, err := c.DeleteContacts(context.Background(), []kinds.DeleteEntityRef{
		{ID: "people/ok", ETag: "e1", Name: "Ada", EntityName: "uid:1"},
		{ID: "people/gone", ETag: "e2", Name: "Bob", EntityName: "uid:2"},
		{ID: "people/changed", ETag: "e3", Name: "Cara", EntityName: "uid:3"},
	})
	if err != nil {
		t.Fatalf("DeleteContacts: %v", err)
	}
	if sawIfMatch != "e3" {
		t.Fatalf("If-Match header = %q, want e3", sawIfMatch)
	}
	if res.Deleted != 1 || res.AlreadyGone != 1 || len(res.Conflicts) != 1 {
		t.Fatalf("result = %+v, want deleted=1 alreadyGone=1 conflicts=1", res)
	}
}

func TestGoogleCalendar_DeleteEvents_IfMatchAndConflict(t *testing.T) {
	var sawIfMatch string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawIfMatch = r.Header.Get("If-Match")
		if r.Method != http.MethodDelete {
			t.Fatalf("method = %s, want DELETE", r.Method)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/events/ev-ok"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/events/ev-gone"):
			w.WriteHeader(http.StatusGone)
		case strings.HasSuffix(r.URL.Path, "/events/ev-conflict"):
			w.WriteHeader(http.StatusConflict)
		default:
			http.Error(w, "bad", http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	h := newTestHostWithService(GoogleCalendarServiceID, ts.URL, "https://aegis.example.com")
	h.setToken(GoogleCalendarServiceID, "tok")
	c := NewGoogleCalendarConnector(h)

	res, err := c.DeleteEvents(context.Background(), []kinds.DeleteEntityRef{
		{ID: "ev-ok", ETag: "g1", Name: "Standup"},
		{ID: "ev-gone", ETag: "g2", Name: "Retro"},
		{ID: "ev-conflict", ETag: "g3", Name: "Planning"},
	})
	if err != nil {
		t.Fatalf("DeleteEvents: %v", err)
	}
	if sawIfMatch != "g3" {
		t.Fatalf("If-Match = %q, want g3", sawIfMatch)
	}
	if res.Deleted != 1 || res.AlreadyGone != 1 || len(res.Conflicts) != 1 {
		t.Fatalf("result = %+v, want deleted=1 alreadyGone=1 conflicts=1", res)
	}
}

func TestMicrosoftContactsAndCalendar_DeleteWithIfMatch(t *testing.T) {
	var lastIfMatch string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastIfMatch = r.Header.Get("If-Match")
		if r.Method != http.MethodDelete {
			t.Fatalf("method = %s, want DELETE", r.Method)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/me/contacts/c1"), strings.HasSuffix(r.URL.Path, "/me/events/e1"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/me/contacts/c-gone"), strings.HasSuffix(r.URL.Path, "/me/events/e-gone"):
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/me/contacts/c-cf"), strings.HasSuffix(r.URL.Path, "/me/events/e-cf"):
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			http.Error(w, "bad", http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	hc := newTestHostWithService(MicrosoftContactsServiceID, ts.URL, "https://aegis.example.com")
	hc.setToken(MicrosoftContactsServiceID, "tok")
	cc := NewMicrosoftContactsConnector(hc)
	cRes, err := cc.DeleteContacts(context.Background(), []kinds.DeleteEntityRef{
		{ID: "c1", ETag: "mc1", Name: "Ada"},
		{ID: "c-gone", ETag: "mc2", Name: "Bob"},
		{ID: "c-cf", ETag: "mc3", Name: "Cara"},
	})
	if err != nil || cRes.Deleted != 1 || cRes.AlreadyGone != 1 || len(cRes.Conflicts) != 1 || lastIfMatch != "mc3" {
		t.Fatalf("Microsoft DeleteContacts = (%+v, %v), ifMatch=%q", cRes, err, lastIfMatch)
	}

	he := newTestHostWithService(MicrosoftCalendarServiceID, ts.URL, "https://aegis.example.com")
	he.setToken(MicrosoftCalendarServiceID, "tok")
	ce := NewMicrosoftCalendarConnector(he)
	eRes, err := ce.DeleteEvents(context.Background(), []kinds.DeleteEntityRef{
		{ID: "e1", ETag: "me1", Name: "Standup"},
		{ID: "e-gone", ETag: "me2", Name: "Gone"},
		{ID: "e-cf", ETag: "me3", Name: "Changed"},
	})
	if err != nil || eRes.Deleted != 1 || eRes.AlreadyGone != 1 || len(eRes.Conflicts) != 1 || lastIfMatch != "me3" {
		t.Fatalf("Microsoft DeleteEvents = (%+v, %v), ifMatch=%q", eRes, err, lastIfMatch)
	}
}

func TestCalDAV_DeleteEvents_IfMatchAndConflict(t *testing.T) {
	var sawIfMatch string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawIfMatch = r.Header.Get("If-Match")
		if r.Method != http.MethodDelete {
			t.Fatalf("method = %s, want DELETE", r.Method)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/ev-ok.ics"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/ev-gone.ics"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/ev-cf.ics"):
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			http.Error(w, "bad", http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	h := newTestHostWithService(CalDAVServiceID, ts.URL, "https://aegis.example.com")
	h.services[CalDAVServiceID].Headers = map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}
	c := NewCalDAVConnector(h)
	res, err := c.DeleteEvents(context.Background(), []kinds.DeleteEntityRef{
		{ID: ts.URL + "/ev-ok.ics", ETag: "d1", Name: "Standup"},
		{ID: ts.URL + "/ev-gone.ics", ETag: "d2", Name: "Gone"},
		{ID: ts.URL + "/ev-cf.ics", ETag: "d3", Name: "Changed"},
	})
	if err != nil || res.Deleted != 1 || res.AlreadyGone != 1 || len(res.Conflicts) != 1 || sawIfMatch != "d3" {
		t.Fatalf("CalDAV DeleteEvents = (%+v, %v), ifMatch=%q", res, err, sawIfMatch)
	}
}

func TestSpotify_DeletePlaylistEmptyAndUnsave(t *testing.T) {
	var calls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/playlists/pl1/followers":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/playlists/pl-gone/followers":
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/playlists/pl-empty":
			_, _ = w.Write([]byte(`{"name":"Mix","tracks":{"total":2}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/playlists/pl-empty/tracks":
			_, _ = w.Write([]byte(`{"items":[{"track":{"id":"t1","name":"A","uri":"spotify:track:t1"}},{"track":{"id":"t2","name":"B","uri":"spotify:track:t2"}}],"total":2}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/playlists/pl-empty/tracks":
			_, _ = w.Write([]byte(`{"snapshot_id":"s2"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/me/tracks",
			r.Method == http.MethodDelete && r.URL.Path == "/me/albums",
			r.Method == http.MethodDelete && r.URL.Path == "/me/following":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer ts.Close()

	h := newTestHostWithService(SpotifyServiceID, ts.URL, "https://aegis.example.com")
	h.setToken(SpotifyServiceID, "tok")
	c := NewSpotifyConnector(h)
	ctx := context.Background()

	already, err := c.DeletePlaylist(ctx, "pl1")
	if err != nil || already {
		t.Fatalf("DeletePlaylist(pl1) = (%v, %v)", already, err)
	}
	already, err = c.DeletePlaylist(ctx, "pl-gone")
	if err != nil || !already {
		t.Fatalf("DeletePlaylist(pl-gone) = (%v, %v), want alreadyGone=true", already, err)
	}
	removed, already, err := c.EmptyPlaylist(ctx, "pl-empty")
	if err != nil || already || removed != 2 {
		t.Fatalf("EmptyPlaylist = (%d, %v, %v), want (2, false, nil)", removed, already, err)
	}
	uRes, err := c.UnlikeTracks(ctx, []kinds.Track{{Name: "A", Sources: []kinds.TrackSource{{Service: SpotifyServiceID, ID: "t1"}}}})
	if err != nil || uRes.Removed != 1 {
		t.Fatalf("UnlikeTracks = (%+v, %v)", uRes, err)
	}
	alRes, err := c.UnsaveAlbums(ctx, []kinds.Album{{Name: "Blue", Sources: []kinds.AlbumSource{{Service: SpotifyServiceID, ID: "al1"}}}})
	if err != nil || alRes.Removed != 1 {
		t.Fatalf("UnsaveAlbums = (%+v, %v)", alRes, err)
	}
	arRes, err := c.UnfollowArtists(ctx, []kinds.Artist{{Name: "Miles", Sources: []kinds.ArtistSource{{Service: SpotifyServiceID, ID: "ar1"}}}})
	if err != nil || arRes.Removed != 1 {
		t.Fatalf("UnfollowArtists = (%+v, %v)", arRes, err)
	}
	if len(calls) == 0 {
		t.Fatal("expected upstream calls")
	}
}

func TestYouTubeMusic_DeletePlaylistEmptyUnlikeUnfollow(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/playlists":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/playlistItems":
			_, _ = w.Write([]byte(`{"items":[{"id":"pi1","snippet":{"title":"Song","resourceId":{"videoId":"v1"}}}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/playlistItems":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/videos/rate":
			if r.URL.Query().Get("rating") != "none" {
				t.Fatalf("rating = %q, want none", r.URL.Query().Get("rating"))
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/subscriptions":
			if r.URL.Query().Get("mine") != "true" {
				t.Fatalf("youtube subscriptions.list missing mine=true: query=%v", r.URL.Query())
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"sub1"}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/subscriptions":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer ts.Close()

	h := newTestHostWithService(YouTubeMusicServiceID, ts.URL, "https://aegis.example.com")
	h.setToken(YouTubeMusicServiceID, "tok")
	c := NewYouTubeMusicConnector(h)
	ctx := context.Background()

	if already, err := c.DeletePlaylist(ctx, "PL1"); err != nil || already {
		t.Fatalf("DeletePlaylist = (%v, %v)", already, err)
	}
	if removed, already, err := c.EmptyPlaylist(ctx, "PL2"); err != nil || already || removed != 1 {
		t.Fatalf("EmptyPlaylist = (%d, %v, %v)", removed, already, err)
	}
	if res, err := c.UnlikeTracks(ctx, []kinds.Track{{Name: "Song", Sources: []kinds.TrackSource{{Service: YouTubeMusicServiceID, ID: "v1"}}}}); err != nil || res.Removed != 1 {
		t.Fatalf("UnlikeTracks = (%+v, %v)", res, err)
	}
	if res, err := c.UnfollowArtists(ctx, []kinds.Artist{{Name: "Chan", Sources: []kinds.ArtistSource{{Service: YouTubeMusicServiceID, ID: "ch1"}}}}); err != nil || res.Removed != 1 {
		t.Fatalf("UnfollowArtists = (%+v, %v)", res, err)
	}
}

func TestAppleMusic_DeletePlaylistEmptyUnlikeUnsave(t *testing.T) {
	c, _ := newAppleMusicTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/me/library/playlists/") && !strings.HasSuffix(r.URL.Path, "/tracks"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/me/library/playlists/p.2":
			_, _ = w.Write([]byte(`{"data":[{"id":"p.2","attributes":{"name":"Mix"}}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/tracks"):
			_, _ = w.Write([]byte(`{"data":[{"id":"i.1","attributes":{"name":"A"}}],"meta":{"total":1}}`))
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/tracks"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/me/library/songs":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/me/library/albums":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	ctx := context.Background()

	if already, err := c.DeletePlaylist(ctx, "p.1"); err != nil || already {
		t.Fatalf("DeletePlaylist = (%v, %v)", already, err)
	}
	if removed, already, err := c.EmptyPlaylist(ctx, "p.2"); err != nil || already || removed != 1 {
		t.Fatalf("EmptyPlaylist = (%d, %v, %v)", removed, already, err)
	}
	if res, err := c.UnlikeTracks(ctx, []kinds.Track{{Name: "A", Sources: []kinds.TrackSource{{Service: AppleMusicServiceID, ID: "a.1"}}}}); err != nil || res.Removed != 1 {
		t.Fatalf("UnlikeTracks = (%+v, %v)", res, err)
	}
	if res, err := c.UnsaveAlbums(ctx, []kinds.Album{{Name: "Blue", Sources: []kinds.AlbumSource{{Service: AppleMusicServiceID, ID: "l.1"}}}}); err != nil || res.Removed != 1 {
		t.Fatalf("UnsaveAlbums = (%+v, %v)", res, err)
	}
}

// MF-3: Transient 429 (with Retry-After) and 5xx errors are returned from connector deletes instead of swallowed into Skipped.
func TestConnectors_DeletePropagatesTransientHTTPAndRateLimitErrors(t *testing.T) {
	t.Run("google contacts 429 retry-after and 503", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "people/limited") {
				w.Header().Set("Retry-After", "42")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rateLimitExceeded"}`))
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"backend"}`))
		}))
		defer ts.Close()
		h := newTestHostWithService(GoogleContactsServiceID, ts.URL, "https://aegis.example.com")
		h.setToken(GoogleContactsServiceID, "tok")
		c := NewGoogleContactsConnector(h)
		_, err := c.DeleteContacts(context.Background(), []kinds.DeleteEntityRef{{ID: "people/limited", Name: "Ada"}})
		var he *googleHTTPError
		if err == nil || !errors.As(err, &he) || he.RetryAfterDuration().Seconds() != 42 {
			t.Fatalf("429 err = %v, want *googleHTTPError with RetryAfter=42s", err)
		}
		_, err = c.DeleteContacts(context.Background(), []kinds.DeleteEntityRef{{ID: "people/down", Name: "Bob"}})
		if err == nil || errors.As(err, &he) == false {
			t.Fatalf("503 err = %v, want *googleHTTPError", err)
		}
	})

	t.Run("microsoft contacts 429 retry-after and 500", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/me/contacts/throttled") {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer ts.Close()
		h := newTestHostWithService(MicrosoftContactsServiceID, ts.URL, "https://aegis.example.com")
		h.setToken(MicrosoftContactsServiceID, "tok")
		c := NewMicrosoftContactsConnector(h)
		_, err := c.DeleteContacts(context.Background(), []kinds.DeleteEntityRef{{ID: "throttled", Name: "Ada"}})
		var me *microsoftHTTPError
		if err == nil || !errors.As(err, &me) || me.RetryAfterDuration().Seconds() != 30 {
			t.Fatalf("429 err = %v, want *microsoftHTTPError with RetryAfter=30s", err)
		}
		_, err = c.DeleteContacts(context.Background(), []kinds.DeleteEntityRef{{ID: "broken", Name: "Bob"}})
		if err == nil || !errors.As(err, &me) {
			t.Fatalf("500 err = %v, want *microsoftHTTPError", err)
		}
	})
}

func TestAppleMusic_DeletePropagation_EmptyIDsIdempotencyPagingAndChunking(t *testing.T) {
	deleteSongsCalls := 0
	c, _ := newAppleMusicTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/me/library/playlists/p.gone"):
			w.WriteHeader(http.StatusGone)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/me/library/playlists/p.err"):
			http.Error(w, "server err", http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/me/library/playlists/p.page":
			_, _ = w.Write([]byte(`{"data":[{"id":"p.page","attributes":{"name":"Paged"}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/me/library/playlists/p.page/tracks":
			if r.URL.Query().Get("offset") == "2" {
				_, _ = w.Write([]byte(`{"data":[{"id":"i.3","attributes":{"name":"C"}}],"meta":{"total":3}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"i.1","attributes":{"name":"A"}},{"id":"i.2","attributes":{"name":"B"}}],"next":"/v1/me/library/playlists/p.page/tracks?offset=2","meta":{"total":3}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/me/library/playlists/p.page/tracks":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/me/library/playlists/p.missing":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/me/library/playlists/p.fail":
			http.Error(w, "fail", http.StatusInternalServerError)
		case r.Method == http.MethodDelete && r.URL.Path == "/me/library/songs":
			deleteSongsCalls++
			if r.URL.Query().Get("ids[songs]") == "gone.song" {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/me/library/albums":
			if r.URL.Query().Get("ids[albums]") == "gone.alb" {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	ctx := context.Background()

	// Empty IDs -> alreadyGone=true without upstream calls
	if ag, err := c.DeletePlaylist(ctx, "  "); err != nil || !ag {
		t.Fatalf("DeletePlaylist empty = (%v, %v), want (true, nil)", ag, err)
	}
	if rem, ag, err := c.EmptyPlaylist(ctx, ""); err != nil || rem != 0 || !ag {
		t.Fatalf("EmptyPlaylist empty = (%d, %v, %v), want (0, true, nil)", rem, ag, err)
	}
	// 410 Gone -> idempotent alreadyGone=true; 500 -> error
	if ag, err := c.DeletePlaylist(ctx, "p.gone"); err != nil || !ag {
		t.Fatalf("DeletePlaylist 410 = (%v, %v), want (true, nil)", ag, err)
	}
	if _, err := c.DeletePlaylist(ctx, "p.err"); err == nil {
		t.Fatal("expected DeletePlaylist 500 error")
	}
	// EmptyPlaylist multi-page cursor walk removes all 3 tracks across 2 pages
	if rem, ag, err := c.EmptyPlaylist(ctx, "p.page"); err != nil || ag || rem != 3 {
		t.Fatalf("EmptyPlaylist multi-page = (%d, %v, %v), want (3, false, nil)", rem, ag, err)
	}
	if rem, ag, err := c.EmptyPlaylist(ctx, "p.missing"); err != nil || rem != 0 || !ag {
		t.Fatalf("EmptyPlaylist 404 = (%d, %v, %v), want (0, true, nil)", rem, ag, err)
	}
	if _, _, err := c.EmptyPlaylist(ctx, "p.fail"); err == nil {
		t.Fatal("expected EmptyPlaylist 500 error")
	}
	// UnlikeTracks: 404 -> AlreadyGone, >50 items -> chunked into 2 DELETE requests, empty/skipped handled
	if res, err := c.UnlikeTracks(ctx, nil); err != nil || res.Removed != 0 {
		t.Fatalf("UnlikeTracks empty = (%+v, %v)", res, err)
	}
	resGone, err := c.UnlikeTracks(ctx, []kinds.Track{{Name: "Gone", Sources: []kinds.TrackSource{{Service: AppleMusicServiceID, ID: "gone.song"}}}})
	if err != nil || resGone.AlreadyGone != 1 || resGone.Removed != 0 {
		t.Fatalf("UnlikeTracks 404 = (%+v, %v), want AlreadyGone=1", resGone, err)
	}
	deleteSongsCalls = 0
	batch := make([]kinds.Track, 52)
	for i := range batch {
		id := "a." + strings.Repeat("0", 1) + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
		batch[i] = kinds.Track{Name: id, Sources: []kinds.TrackSource{{Service: AppleMusicServiceID, ID: id}}}
	}
	resChunk, err := c.UnlikeTracks(ctx, batch)
	if err != nil || resChunk.Removed != 52 || deleteSongsCalls != 2 {
		t.Fatalf("UnlikeTracks 52 items = (%+v, %v), calls=%d want 2", resChunk, err, deleteSongsCalls)
	}
	// UnsaveAlbums: 404 -> AlreadyGone, empty -> 0
	if res, err := c.UnsaveAlbums(ctx, nil); err != nil || res.Removed != 0 {
		t.Fatalf("UnsaveAlbums empty = (%+v, %v)", res, err)
	}
	resAlbGone, err := c.UnsaveAlbums(ctx, []kinds.Album{{Name: "Gone", Sources: []kinds.AlbumSource{{Service: AppleMusicServiceID, ID: "gone.alb"}}}})
	if err != nil || resAlbGone.AlreadyGone != 1 {
		t.Fatalf("UnsaveAlbums 404 = (%+v, %v), want AlreadyGone=1", resAlbGone, err)
	}
}
