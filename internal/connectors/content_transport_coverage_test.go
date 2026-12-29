package connectors

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func TestBluesky_BlobAndXRPCGet_AuthAndUpstreamErrors(t *testing.T) {
	const blobPath = "/xrpc/com.atproto.sync.getBlob"
	// 1. Missing credentials -> 401 for both handleGetBlob and handleXRPCGet.
	hNoCreds := newTestHostWithService(BlueskyServiceID, "http://127.0.0.1:1", "https://aegis.example.com")
	cNoCreds := NewBlueskyConnector(hNoCreds)
	w := httptest.NewRecorder()
	cNoCreds.HandleProxy(w, httptest.NewRequest(http.MethodGet, blobPath+"?did=did:plc:1&cid=baf1", nil), blobPath)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("blob no creds = %d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	cNoCreds.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/xrpc/app.bsky.feed.getAuthorFeed?actor=alice", nil), "/xrpc/app.bsky.feed.getAuthorFeed")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("xrpc no creds = %d, want 401", w.Code)
	}

	// 2. Upstream session failure -> 502 for both.
	hBadSess := newTestHostWithService(BlueskyServiceID, "http://127.0.0.1:1", "https://aegis.example.com")
	hBadSess.services[BlueskyServiceID].Headers = map[string]string{
		"X-Bluesky-Handle":       "alice.bsky.social",
		"X-Bluesky-App-Password": "app-pw",
	}
	cBadSess := NewBlueskyConnector(hBadSess)
	w = httptest.NewRecorder()
	cBadSess.HandleProxy(w, httptest.NewRequest(http.MethodGet, blobPath+"?did=did:plc:1&cid=baf1", nil), blobPath)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("blob session err = %d, want 502", w.Code)
	}
	w = httptest.NewRecorder()
	cBadSess.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/xrpc/app.bsky.feed.getAuthorFeed", nil), "/xrpc/app.bsky.feed.getAuthorFeed")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("xrpc session err = %d, want 502", w.Code)
	}

	// 3. Mock upstream: missing Content-Type fallbacks, 401/403, and 502 error bodies.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.createSession":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accessJwt":"jwt-1","did":"did:plc:1"}`))
		case "/xrpc/com.atproto.sync.getBlob":
			switch r.URL.Query().Get("cid") {
			case "unauth":
				w.WriteHeader(http.StatusForbidden)
			case "fail":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte("upstream broke"))
			case "no-mime":
				// Omit Content-Type so connector defaults to application/octet-stream.
				w.Header()["Content-Type"] = nil
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte{0x01, 0x02, 0x03})
			}
		case "/xrpc/app.bsky.feed.getAuthorFeed":
			if r.URL.Query().Get("actor") == "forbidden" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header()["Content-Type"] = nil
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"feed":[]}`))
		}
	}))
	defer ts.Close()

	h := newTestHostWithService(BlueskyServiceID, ts.URL, "https://aegis.example.com")
	h.services[BlueskyServiceID].Headers = map[string]string{
		"X-Bluesky-Handle":       "alice.bsky.social",
		"X-Bluesky-App-Password": "app-pw",
	}
	c := NewBlueskyConnector(h)

	// Blob 403 -> 401; Blob 502 -> 502; Blob empty Content-Type -> application/octet-stream.
	w = httptest.NewRecorder()
	c.HandleProxy(w, httptest.NewRequest(http.MethodGet, blobPath+"?did=did:plc:1&cid=unauth", nil), blobPath)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("blob 403 = %d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	c.HandleProxy(w, httptest.NewRequest(http.MethodGet, blobPath+"?did=did:plc:1&cid=fail", nil), blobPath)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("blob 502 = %d, want 502", w.Code)
	}
	w = httptest.NewRecorder()
	c.HandleProxy(w, httptest.NewRequest(http.MethodGet, blobPath+"?did=did:plc:1&cid=no-mime", nil), blobPath)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("blob default mime = %d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}

	// XRPC 403 -> 401; XRPC empty Content-Type -> application/json.
	w = httptest.NewRecorder()
	c.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/xrpc/app.bsky.feed.getAuthorFeed?actor=forbidden", nil), "/xrpc/app.bsky.feed.getAuthorFeed")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("xrpc 403 = %d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	c.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/xrpc/app.bsky.feed.getAuthorFeed?actor=ok", nil), "/xrpc/app.bsky.feed.getAuthorFeed")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("xrpc default mime = %d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
}

func TestGoogleCalendar_ListCalendarEventsAndCalendars_AuthAndUpstreamErrors(t *testing.T) {
	// Missing token -> 401 for both endpoints.
	hNoTok := newTestHostWithService(GoogleCalendarServiceID, "http://127.0.0.1:1", "https://aegis.example.com")
	cNoTok := NewGoogleCalendarConnector(hNoTok)
	w := httptest.NewRecorder()
	cNoTok.HandleListCalendarEvents(w, httptest.NewRequest(http.MethodGet, "/calendars/primary/events", nil), "primary")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("calendar events no tok = %d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	cNoTok.HandleListCalendars(w, httptest.NewRequest(http.MethodGet, "/me/calendars", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("list calendars no tok = %d, want 401", w.Code)
	}

	// Upstream 500 -> 502 for both endpoints, and 200 neutral list for calendar events + query overrides + 20-cal cap.
	tsErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer tsErr.Close()
	hErr := newTestHostWithService(GoogleCalendarServiceID, tsErr.URL, "https://aegis.example.com")
	hErr.setToken(GoogleCalendarServiceID, "tok")
	cErr := NewGoogleCalendarConnector(hErr)
	w = httptest.NewRecorder()
	cErr.HandleListCalendarEvents(w, httptest.NewRequest(http.MethodGet, "/calendars/primary/events", nil), "primary")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("calendar events upstream 500 = %d, want 502", w.Code)
	}
	w = httptest.NewRecorder()
	cErr.HandleListCalendars(w, httptest.NewRequest(http.MethodGet, "/me/calendars", nil))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("list calendars upstream 500 = %d, want 502", w.Code)
	}

	// Happy path: HandleListCalendarEvents + ListCalendars (with deleted/empty skipped and >20 cap).
	tsOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendars/primary/events":
			_, _ = w.Write([]byte(`{"items":[{"id":"e1","summary":"Standup","start":{"dateTime":"2026-06-01T10:00:00Z"},"end":{"dateTime":"2026-06-01T10:30:00Z"}}]}`))
		case "/users/me/calendarList":
			items := make([]map[string]any, 0, 23)
			items = append(items, map[string]any{"id": "", "summary": "Empty"}, map[string]any{"id": "del", "summary": "Deleted", "deleted": true})
			for i := 0; i < 22; i++ {
				items = append(items, map[string]any{"id": "cal-" + string(rune('a'+i)), "summary": "Cal"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "nextPageToken": "p2"})
		}
	}))
	defer tsOK.Close()
	hOK := newTestHostWithService(GoogleCalendarServiceID, tsOK.URL, "https://aegis.example.com")
	hOK.setToken(GoogleCalendarServiceID, "tok")
	cOK := NewGoogleCalendarConnector(hOK)

	w = httptest.NewRecorder()
	cOK.HandleListCalendarEvents(w, httptest.NewRequest(http.MethodGet, "/calendars/primary/events", nil), "primary")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Standup") {
		t.Fatalf("HandleListCalendarEvents 200 = %d body=%s", w.Code, w.Body.String())
	}
	cals, trunc, err := cOK.ListCalendars(context.Background(), "tok", nil)
	if err != nil || !trunc || len(cals) != 20 {
		t.Fatalf("ListCalendars cap = (len=%d, trunc=%v, err=%v), want (20, true, nil)", len(cals), trunc, err)
	}
}

func TestContentTransportProxies_GoogleDrivePaperlessImmichAuthAndErrorPaths(t *testing.T) {
	longBody := strings.Repeat("e", 300)

	// --- Google Drive ---
	driveNoTok := NewGoogleDriveConnector(newTestHostWithService(GoogleDriveServiceID, "http://127.0.0.1:1", "https://aegis.example.com"))
	w := httptest.NewRecorder()
	driveNoTok.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/files/f1/export?mimeType=text/html", nil), "/files/f1/export")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("drive no tok = %d, want 401", w.Code)
	}

	driveTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/export-noct/export":
			w.Header()["Content-Type"] = nil
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<h1>doc</h1>"))
		case "/files/export-plain/export":
			w.Header()["Content-Type"] = nil
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("plain"))
		case "/files/fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(longBody))
		case "/files/unauth":
			w.WriteHeader(http.StatusForbidden)
		case "/files/meta":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"meta"}`))
		}
	}))
	defer driveTS.Close()
	hDrive := newTestHostWithService(GoogleDriveServiceID, driveTS.URL, "https://aegis.example.com")
	hDrive.setToken(GoogleDriveServiceID, "tok")
	cDrive := NewGoogleDriveConnector(hDrive)

	// Export default HTML and plain text fallbacks.
	w = httptest.NewRecorder()
	cDrive.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/files/export-noct/export?mimeType=text/html", nil), "/files/export-noct/export")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("drive export html fallback = %d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	w = httptest.NewRecorder()
	cDrive.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/files/export-plain/export", nil), "/files/export-plain/export")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("drive export plain fallback = %d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	// Forbidden -> 403 re-auth hint; 500 -> truncated error; non-export JSON; POST forwarding; dial error -> 502.
	w = httptest.NewRecorder()
	cDrive.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/files/unauth", nil), "/files/unauth")
	if w.Code != http.StatusForbidden {
		t.Fatalf("drive 403 = %d", w.Code)
	}
	w = httptest.NewRecorder()
	cDrive.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/files/fail", nil), "/files/fail")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "…") {
		t.Fatalf("drive 500 trunc = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	cDrive.HandleProxy(w, httptest.NewRequest(http.MethodPost, "/files/meta", strings.NewReader(`{"a":1}`)), "/files/meta")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"meta"`) {
		t.Fatalf("drive non-export POST = %d body=%s", w.Code, w.Body.String())
	}
	hDriveBad := newTestHostWithService(GoogleDriveServiceID, "http://127.0.0.1:1", "https://aegis.example.com")
	hDriveBad.setToken(GoogleDriveServiceID, "tok")
	w = httptest.NewRecorder()
	NewGoogleDriveConnector(hDriveBad).HandleProxy(w, httptest.NewRequest(http.MethodGet, "/files/meta", nil), "/files/meta")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("drive dial err = %d, want 502", w.Code)
	}

	// --- Paperless & Immich (identical binary/JSON/auth/truncation proxy contracts) ---
	makeProxyTS := func(binaryPath, jsonPath string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case binaryPath:
				w.Header()["Content-Type"] = nil
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte{0xDE, 0xAD})
			case jsonPath:
				if r.URL.Query().Get("fail") == "1" {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(longBody))
					return
				}
				if r.URL.Query().Get("unauth") == "1" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		}))
	}

	papTS := makeProxyTS("/documents/5/download", "/api/documents/5/")
	defer papTS.Close()
	hPap := newTestHostWithService(PaperlessServiceID, papTS.URL, "https://aegis.example.com")
	hPap.services[PaperlessServiceID].Headers = map[string]string{"Authorization": "Token secret"}
	cPap := NewPaperlessConnector(hPap)

	w = httptest.NewRecorder()
	cPap.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/documents/5/download", nil), "/documents/5/download")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("paperless binary default mime = %d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	w = httptest.NewRecorder()
	cPap.HandleProxy(w, httptest.NewRequest(http.MethodPost, "/api/documents/5/", strings.NewReader(`{"a":1}`)), "/api/documents/5/")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok"`) {
		t.Fatalf("paperless json proxy = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	cPap.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/api/documents/5/?unauth=1", nil), "/api/documents/5/")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("paperless 401 = %d", w.Code)
	}
	w = httptest.NewRecorder()
	cPap.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/api/documents/5/?fail=1", nil), "/api/documents/5/")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "…") {
		t.Fatalf("paperless 500 trunc = %d", w.Code)
	}
	hPapBad := newTestHostWithService(PaperlessServiceID, "http://127.0.0.1:1", "https://aegis.example.com")
	w = httptest.NewRecorder()
	NewPaperlessConnector(hPapBad).HandleProxy(w, httptest.NewRequest(http.MethodGet, "/api/documents/5/", nil), "/api/documents/5/")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("paperless dial err = %d, want 502", w.Code)
	}

	immTS := makeProxyTS("/assets/a1/original", "/api/albums/1")
	defer immTS.Close()
	hImm := newTestHostWithService(ImmichServiceID, immTS.URL, "https://aegis.example.com")
	hImm.services[ImmichServiceID].Headers = map[string]string{"X-API-Key": "k"}
	cImm := NewImmichConnector(hImm)

	w = httptest.NewRecorder()
	cImm.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/assets/a1/original", nil), "/assets/a1/original")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("immich binary default mime = %d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	w = httptest.NewRecorder()
	cImm.HandleProxy(w, httptest.NewRequest(http.MethodPost, "/api/albums/1", strings.NewReader(`{"a":1}`)), "/api/albums/1")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok"`) {
		t.Fatalf("immich json proxy = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	cImm.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/api/albums/1?unauth=1", nil), "/api/albums/1")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("immich 401 = %d", w.Code)
	}
	w = httptest.NewRecorder()
	cImm.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/api/albums/1?fail=1", nil), "/api/albums/1")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "…") {
		t.Fatalf("immich 500 trunc = %d", w.Code)
	}
	hImmBad := newTestHostWithService(ImmichServiceID, "http://127.0.0.1:1", "https://aegis.example.com")
	w = httptest.NewRecorder()
	NewImmichConnector(hImmBad).HandleProxy(w, httptest.NewRequest(http.MethodGet, "/api/albums/1", nil), "/api/albums/1")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("immich dial err = %d, want 502", w.Code)
	}
}

func TestMicrosoftCalendarAndGoogleContacts_AuthMethodAndErrorPaths(t *testing.T) {
	// --- Microsoft Calendar: 401 missing token, 405 non-GET on all 4 route shapes, /me/events & bare /events/{id} ---
	msNoTok := NewMicrosoftCalendarConnector(newTestHostWithService(MicrosoftCalendarServiceID, "http://127.0.0.1:1", "https://aegis.example.com"))
	w := httptest.NewRecorder()
	msNoTok.HandleProxy(w, httptest.NewRequest(http.MethodGet, "/me/events", nil), "/me/events")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("ms calendar no tok = %d, want 401", w.Code)
	}

	msTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/me/events":
			_, _ = w.Write([]byte(`{"value":[{"id":"e1","subject":"Sync","start":{"dateTime":"2026-06-01T10:00:00Z"},"end":{"dateTime":"2026-06-01T10:30:00Z"}}]}`))
		case "/me/events/ev1":
			_, _ = w.Write([]byte(`{"id":"ev1","subject":"One","start":{"dateTime":"2026-06-01T10:00:00Z"},"end":{"dateTime":"2026-06-01T10:30:00Z"}}`))
		case "/me/calendars/cal1/events/ev2":
			_, _ = w.Write([]byte(`{"id":"ev2","subject":"Scoped","start":{"dateTime":"2026-06-01T10:00:00Z"},"end":{"dateTime":"2026-06-01T10:30:00Z"}}`))
		default:
			_, _ = w.Write([]byte(`{"value":[]}`))
		}
	}))
	defer msTS.Close()
	hMS := newTestHostWithService(MicrosoftCalendarServiceID, msTS.URL, "https://aegis.example.com")
	hMS.setToken(MicrosoftCalendarServiceID, "tok")
	cMS := NewMicrosoftCalendarConnector(hMS)

	// 405 on POST across all 4 route shapes.
	for _, p := range []string{"/me/events", "/calendars", "/calendars/c1/events", "/events/ev1"} {
		w = httptest.NewRecorder()
		cMS.HandleProxy(w, httptest.NewRequest(http.MethodPost, p, nil), p)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d, want 405", p, w.Code)
		}
	}
	// GET /me/events, bare /events/ev1, and scoped /calendars/cal1/events/ev2.
	for _, p := range []string{"/me/events", "/events/ev1", "/calendars/cal1/events/ev2"} {
		w = httptest.NewRecorder()
		cMS.HandleProxy(w, httptest.NewRequest(http.MethodGet, p, nil), p)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d body=%s", p, w.Code, w.Body.String())
		}
	}

	// --- Google Contacts HandleGetContact: 404 passthrough & bad JSON 502 ---
	gcTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/people/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		case "/people/badjson":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{not-json`))
		}
	}))
	defer gcTS.Close()
	hGC := newTestHostWithService(GoogleContactsServiceID, gcTS.URL, "https://aegis.example.com")
	hGC.setToken(GoogleContactsServiceID, "tok")
	cGC := NewGoogleContactsConnector(hGC)

	w = httptest.NewRecorder()
	cGC.HandleGetContact(w, httptest.NewRequest(http.MethodGet, "/contacts/people/missing", nil), "tok", "people/missing")
	if w.Code != http.StatusNotFound {
		t.Fatalf("HandleGetContact 404 passthrough = %d", w.Code)
	}
	w = httptest.NewRecorder()
	cGC.HandleGetContact(w, httptest.NewRequest(http.MethodGet, "/contacts/people/badjson", nil), "tok", "people/badjson")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("HandleGetContact bad JSON = %d, want 502", w.Code)
	}
}

func TestDAVFirstCollection_CalDAVGenericFallbackAndErrors(t *testing.T) {
	xmlResp := func(inner string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav" xmlns:a="urn:ietf:params:xml:ns:caldav">` + inner + `</d:multistatus>`
	}
	auth := davAuth{Username: "alice", Password: "pw"}

	// 1. CalDAV match.
	tsCal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmlResp(`<d:response><d:href>/cals/personal/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><a:calendar/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)))
	}))
	defer tsCal.Close()
	if col, ok := davFirstCollection(context.Background(), tsCal.URL+"/", "caldav", auth); !ok || !strings.HasSuffix(col, "/cals/personal/") {
		t.Fatalf("caldav first collection = (%q, %v)", col, ok)
	}

	// 2. Generic <d:collection/> fallback (server omits <c:addressbook/>).
	tsGen := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmlResp(
			`<d:response><d:href>/not-a-col</d:href><d:propstat><d:prop><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>` +
				`<d:response><d:href>/plain-col</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`,
		)))
	}))
	defer tsGen.Close()
	if col, ok := davFirstCollection(context.Background(), tsGen.URL+"/", "carddav", auth); !ok || !strings.HasSuffix(col, "/plain-col/") {
		t.Fatalf("generic collection fallback = (%q, %v)", col, ok)
	}

	// 3. No collection, HTTP 500, and bad XML return ("", false).
	tsEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmlResp(``)))
	}))
	defer tsEmpty.Close()
	if col, ok := davFirstCollection(context.Background(), tsEmpty.URL+"/", "carddav", auth); ok || col != "" {
		t.Fatalf("empty multistatus = (%q, %v), want (\"\", false)", col, ok)
	}
	tsErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "fail", http.StatusInternalServerError)
	}))
	defer tsErr.Close()
	if _, ok := davFirstCollection(context.Background(), tsErr.URL+"/", "carddav", auth); ok {
		t.Fatal("expected false on HTTP 500")
	}
	if _, ok := davFirstCollection(context.Background(), "http://127.0.0.1:1/", "carddav", auth); ok {
		t.Fatal("expected false on dial error")
	}
}

func TestImmichTailnetApply_ApproveConnectPersistAndStepErrors(t *testing.T) {
	ctx := context.Background()

	// 1. Empty stepIDs persists changed hostDeviceID/hostTag and reports "no steps requested".
	mock := newMockTailscaleAdmin()
	h, cleanup := vipTestHost(t, mock)
	defer cleanup()
	c := NewImmichConnector(h)

	resEmpty, updates := c.immichTailnetApply(ctx, nil, "n2", "tag:custom-photos")
	if len(updates) != 1 || updates[0].TailscaleAdmin == nil || updates[0].TailscaleAdmin.HostDeviceID != "n2" || updates[0].TailscaleAdmin.HostTag != "tag:custom-photos" {
		t.Fatalf("host selection update = (%+v, %+v)", resEmpty, updates)
	}
	if len(resEmpty.Details) == 0 {
		t.Fatalf("expected no steps requested detail, got %+v", resEmpty)
	}

	// 2. Failing upstream Tailscale Admin API -> requested steps report failures cleanly.
	errMock := newMockTailscaleAdmin()
	failTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer failTS.Close()
	prevBase := TailscaleAdminAPIBase
	TailscaleAdminAPIBase = failTS.URL + "/api/v2"
	hFail := newTestHost("https://aegis.example.ts.net")
	hFail.secrets[shared.SetupSecretTailscaleAPIKey] = "tskey-api-test"
	hFail.settings[shared.SetupFlowTailscale] = map[string]string{
		"host_device_id": "n1",
		"host_tag":       immichDefaultHostTag,
	}
	resFail, _ := NewImmichConnector(hFail).immichTailnetApply(ctx, []string{"acl_tag", "create_service", "tag_host", "approve", "connect"}, "n1", immichDefaultHostTag)
	TailscaleAdminAPIBase = prevBase
	_ = errMock
	if len(resFail.Failed) < 2 || len(resFail.Details) == 0 {
		t.Fatalf("expected failing step details, got %+v", resFail)
	}

	// 3. Approve + connect emit StateUpdates when host isn't yet connected on Immich.
	mock2 := newMockTailscaleAdmin()
	mock2.policy.TagOwners = nil
	mock2.devices = []TailscaleDevice{{ID: "n1", Hostname: "photos-box"}}
	mock2.approved = map[string]bool{}
	h2, cleanup2 := vipTestHost(t, mock2)
	defer cleanup2()
	h2.setService(ImmichServiceID, "http://photos.home.ts.net:2283/api")
	resOK, upsOK := NewImmichConnector(h2).immichTailnetApply(ctx, []string{"acl_tag", "create_service", "approve", "connect", "serve"}, "n1", immichDefaultHostTag)
	if len(resOK.Applied) == 0 || len(upsOK) == 0 {
		t.Fatalf("expected applied steps + connection update, got res=%+v ups=%+v", resOK, upsOK)
	}

	// 4. Unconfigured Tailscale API key fails requested steps cleanly.
	hNoKey := newTestHostWithService(ImmichServiceID, "http://127.0.0.1:1", "https://aegis.example.com")
	resNoKey, _ := NewImmichConnector(hNoKey).immichTailnetApply(ctx, []string{"connect"}, "", "")
	if len(resNoKey.Failed) != 1 {
		t.Fatalf("unconfigured tailnet apply = %+v, want 1 failed step", resNoKey)
	}
}

type failingMailSink struct {
	meta       map[string]string
	hasMsgErr  error
	storeErr   error
	metaGetErr error
	metaSetErr error
}

func (s *failingMailSink) Store(string, kinds.Message, []byte) error { return s.storeErr }
func (s *failingMailSink) HasMessage(string, kinds.Message) (bool, error) {
	if s.hasMsgErr != nil {
		return false, s.hasMsgErr
	}
	return false, nil
}
func (s *failingMailSink) MetaGet(key string) (string, error) {
	if s.metaGetErr != nil {
		return "", s.metaGetErr
	}
	if s.meta == nil {
		return "", nil
	}
	return s.meta[key], nil
}
func (s *failingMailSink) MetaSet(key, val string) error {
	if s.metaSetErr != nil {
		return s.metaSetErr
	}
	if s.meta == nil {
		s.meta = map[string]string{}
	}
	s.meta[key] = val
	return nil
}
func (s *failingMailSink) LoadCursor(string) (shared.MailIngestCursor, error) {
	return shared.MailIngestCursor{}, nil
}
func (s *failingMailSink) SaveCursor(string, shared.MailIngestCursor) error { return nil }

func TestTakeoutIngest_SinkErrorsQueryPrefixAndZipResume(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	msgRaw := "From a@example.com Mon Jun  1 10:00:00 2026\r\nFrom: a@example.com\r\nTo: b@example.com\r\nSubject: Hi\r\nMessage-ID: <m1@example.com>\r\nDate: Mon, 01 Jun 2026 10:00:00 +0000\r\n\r\nBody\r\n\n"
	mboxPath := filepath.Join(dir, "Mail.mbox")
	if err := os.WriteFile(mboxPath, []byte(msgRaw), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. MetaSet failure on explicit path returns ErrMailConfig.
	ing := NewTakeoutIngest()
	_, err := ing.IngestMail(ctx, &failingMailSink{metaSetErr: errors.New("disk full")}, shared.MailIngestOptions{Path: mboxPath, MaxMessages: 1})
	if !errors.Is(err, shared.ErrMailConfig) {
		t.Fatalf("metaSet err = %v, want ErrMailConfig", err)
	}

	// 2. Query "takeout:<mbox>" prefix stripping + sink.Store error increments Failed fail-open.
	storeErrSink := &failingMailSink{storeErr: errors.New("write failed")}
	resStore, err := ing.IngestMail(ctx, storeErrSink, shared.MailIngestOptions{Query: "takeout:" + mboxPath, MaxMessages: 5000})
	if err != nil || resStore.Failed != 1 || resStore.Stored != 0 {
		t.Fatalf("Store fail-open = (%+v, %v), want Failed=1 Stored=0", resStore, err)
	}

	// 3. sink.HasMessage error aborts walk and propagates error.
	hasErrSink := &failingMailSink{hasMsgErr: errors.New("db locked")}
	resHas, err := ing.IngestMail(ctx, hasErrSink, shared.MailIngestOptions{Query: "takeout:" + mboxPath, MaxMessages: 5000})
	if err == nil || !strings.Contains(err.Error(), "db locked") {
		t.Fatalf("HasMessage err = (%+v, %v), want db locked", resHas, err)
	}

	// 4. Mid-walk corrupt zip error preserves cursor and returns error.
	badZip := filepath.Join(t.TempDir(), "corrupt.zip")
	if err := os.WriteFile(badZip, []byte("not a zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	sinkBadZip := &failingMailSink{meta: map[string]string{}}
	if _, err := ing.IngestMail(ctx, sinkBadZip, shared.MailIngestOptions{Path: badZip, MaxMessages: 10}); err == nil {
		t.Fatal("expected corrupt zip error")
	}

	// 5. Valid zip archive with mbox imported cleanly and path change invalidates stored cursor.
	validZip := filepath.Join(t.TempDir(), "mail.zip")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fw, err := zw.Create("Takeout/Mail/All mail Including Spam and Mail.mbox")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(msgRaw))
	_ = zw.Close()
	if err := os.WriteFile(validZip, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	zipSink := &failingMailSink{meta: map[string]string{}}
	resZip, err := ing.IngestMail(ctx, zipSink, shared.MailIngestOptions{Path: validZip, MaxMessages: 10})
	if err != nil || resZip.Stored != 1 || !resZip.Done {
		t.Fatalf("valid zip ingest = (%+v, %v), want Stored=1 Done=true", resZip, err)
	}
	// Switching path to dir invalidates previous cursor cleanly.
	resSw, err := ing.IngestMail(ctx, zipSink, shared.MailIngestOptions{Path: dir, MaxMessages: 10})
	if err != nil || resSw.Stored != 1 {
		t.Fatalf("switched path ingest = (%+v, %v), want Stored=1", resSw, err)
	}
}
