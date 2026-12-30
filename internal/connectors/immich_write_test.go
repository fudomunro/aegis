package connectors

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/kinds"
)

func TestImmichConnector_PhotoWriteDeletePageMetaAndTrashRestore(t *testing.T) {
	var (
		bulkCheckCalls int
		uploadCalls    int
		deleteCalls    int
		restoreCalls   int
		lastDeleteBody map[string]any
		existingAssets = map[string]map[string]any{
			"a1": {
				"id":               "a1",
				"type":             "IMAGE",
				"originalFileName": "beach.jpg",
				"fileCreatedAt":    "2024-06-01T12:00:00Z",
				"updatedAt":        "2024-06-02T08:00:00Z",
				"checksum":         "abcdef123456",
				"exifInfo": map[string]any{
					"dateTimeOriginal": "2024-06-01T12:00:00Z",
					"exifImageWidth":   4032,
					"exifImageHeight":  3024,
					"description":      "Sunny beach",
					"make":             "Apple",
					"model":            "iPhone 15 Pro",
					"fileSizeInByte":   2048000,
				},
			},
		}
	)

	existingBytes := []byte("ALREADY-IN-IMMICH")
	sum := sha1.Sum(existingBytes)
	existingB64 := base64.StdEncoding.EncodeToString(sum[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/search/metadata":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			page, _ := body["page"].(float64)
			if page == 1 {
				json.NewEncoder(w).Encode(map[string]any{
					"assets": map[string]any{
						"total":    2,
						"count":    1,
						"items":    []any{existingAssets["a1"]},
						"nextPage": "2",
					},
				})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"assets": map[string]any{
					"total":    2,
					"count":    1,
					"items":    []any{map[string]any{"id": "a2", "type": "IMAGE", "originalFileName": "hill.jpg", "fileCreatedAt": "2024-06-03T12:00:00Z"}},
					"nextPage": nil,
				},
			})
			return

		case r.Method == http.MethodGet && r.URL.Path == "/assets/a1":
			json.NewEncoder(w).Encode(existingAssets["a1"])
			return
		case r.Method == http.MethodGet && r.URL.Path == "/assets/gone":
			w.WriteHeader(http.StatusNotFound)
			return

		case r.Method == http.MethodPost && r.URL.Path == "/assets/bulk-upload-check":
			bulkCheckCalls++
			var body struct {
				Assets []immichBulkCheckItem `json:"assets"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			var results []map[string]any
			for _, a := range body.Assets {
				if a.Checksum == existingB64 {
					results = append(results, map[string]any{
						"id":      a.ID,
						"action":  "reject",
						"assetId": "a1",
						"reason":  "duplicate",
					})
				} else {
					results = append(results, map[string]any{
						"id":     a.ID,
						"action": "accept",
					})
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"results": results})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/assets":
			uploadCalls++
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.FormValue("deviceId") != "aegis" || r.FormValue("deviceAssetId") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.FormValue("description") != "New upload" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("assetData")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			gotBytes, _ := io.ReadAll(f)
			f.Close()
			if string(gotBytes) != "NEW-PHOTO-BYTES" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{
				"id":        "a-new",
				"status":    "created",
				"updatedAt": "2024-06-05T10:00:00Z",
				"checksum":  "newchecksum",
			})
			return

		case r.Method == http.MethodDelete && r.URL.Path == "/assets":
			deleteCalls++
			json.NewDecoder(r.Body).Decode(&lastDeleteBody)
			w.WriteHeader(http.StatusNoContent)
			return

		case r.Method == http.MethodPost && r.URL.Path == "/trash/restore/assets":
			restoreCalls++
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	host := newTestHostWithService(ImmichServiceID, ts.URL, "https://aegis.example.com")
	host.services[ImmichServiceID].Headers = map[string]string{"X-API-Key": "test-key"}
	conn := NewImmichConnector(host)
	ctx := context.Background()

	// 1. ListUserPhotosPage
	pg1, err := conn.ListUserPhotosPage(ctx, "", 10)
	if err != nil || len(pg1.Photos) != 1 || pg1.Next != "2" || pg1.Total != 2 {
		t.Fatalf("ListUserPhotosPage(1) = (%+v, %v)", pg1, err)
	}
	if pg1.Photos[0].EntityID != "sha1:abcdef123456" ||
		pg1.Photos[0].Extra["camera_make"] != "Apple" ||
		pg1.Photos[0].Extra["camera_model"] != "iPhone 15 Pro" ||
		pg1.Photos[0].Extra["byte_size"] != int64(2048000) ||
		pg1.Photos[0].Sources[0].Extra["etag"] != "2024-06-02T08:00:00Z" {
		t.Fatalf("enriched Immich photo = %+v", pg1.Photos[0])
	}
	pg2, err := conn.ListUserPhotosPage(ctx, pg1.Next, 10)
	if err != nil || len(pg2.Photos) != 1 || pg2.Next != "" {
		t.Fatalf("ListUserPhotosPage(2) = (%+v, %v)", pg2, err)
	}
	if _, err := conn.ListUserPhotosPage(ctx, "not-a-page", 10); err == nil {
		t.Fatal("invalid cursor should error")
	}

	// 2. GetPhotoMeta
	meta, ok, err := conn.GetPhotoMeta(ctx, "a1")
	if err != nil || !ok || meta.Filename != "beach.jpg" {
		t.Fatalf("GetPhotoMeta(a1) = (%+v, %v, %v)", meta, ok, err)
	}
	_, ok, err = conn.GetPhotoMeta(ctx, "gone")
	if err != nil || ok {
		t.Fatalf("GetPhotoMeta(gone) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// 3. PlacePhotos: item 0 already exists (bulk-upload-check hit), item 1 is new upload, item 2 has no bytes.
	placeRes, err := conn.PlacePhotos(ctx, []kinds.PhotoWriteRequest{
		{
			Photo: kinds.Photo{Filename: "dup.jpg", TakenAt: "2024-06-01T12:00:00Z"},
			Bytes: existingBytes, MimeType: "image/jpeg",
		},
		{
			Photo: kinds.Photo{Filename: "new.jpg", Caption: "New upload", TakenAt: "2024-06-05T10:00:00Z"},
			Bytes: []byte("NEW-PHOTO-BYTES"), MimeType: "image/jpeg",
		},
		{
			Photo: kinds.Photo{Filename: "empty.jpg", TakenAt: "2024-06-06T10:00:00Z"},
		},
	})
	if err != nil {
		t.Fatalf("PlacePhotos: %v", err)
	}
	if bulkCheckCalls != 1 || uploadCalls != 1 {
		t.Fatalf("calls: bulk=%d upload=%d, want 1 each", bulkCheckCalls, uploadCalls)
	}
	if placeRes.Copied != 1 || len(placeRes.Placed) != 2 || len(placeRes.Skips) != 1 {
		t.Fatalf("PlacePhotos result = %+v", placeRes)
	}
	if placeRes.Placed[0].ExternalID != "a1" || placeRes.Placed[0].MatchedBy != kinds.PhotoMatchContentHash {
		t.Fatalf("duplicate bulk-check hit = %+v", placeRes.Placed[0])
	}
	if placeRes.Placed[1].ExternalID != "a-new" || placeRes.Placed[1].ETag != "2024-06-05T10:00:00Z" {
		t.Fatalf("new upload record = %+v", placeRes.Placed[1])
	}

	// 4. DeletePhotos: a1 with matching etag succeeds; a1 with stale etag conflicts; gone is AlreadyGone.
	delRes, err := conn.DeletePhotos(ctx, []kinds.DeleteEntityRef{
		{ID: "a1", ETag: "2024-06-02T08:00:00Z", Name: "beach.jpg"},
		{ID: "a1", ETag: "stale-etag", Name: "beach.jpg"},
		{ID: "gone", ETag: "any", Name: "gone.jpg"},
		{ID: "", Name: "missing.jpg"},
	})
	if err != nil {
		t.Fatalf("DeletePhotos: %v", err)
	}
	if delRes.Deleted != 1 || delRes.AlreadyGone != 1 || len(delRes.Conflicts) != 1 || len(delRes.Skipped) != 1 {
		t.Fatalf("DeletePhotos result = %+v", delRes)
	}
	if deleteCalls != 1 || lastDeleteBody["force"] != false {
		t.Fatalf("delete calls=%d body=%v", deleteCalls, lastDeleteBody)
	}

	// 5. RestoreDeletedPhotos
	n, err := conn.RestoreDeletedPhotos(ctx, []string{"a1", " "})
	if err != nil || n != 1 || restoreCalls != 1 {
		t.Fatalf("RestoreDeletedPhotos = (%d, %v, calls=%d)", n, err, restoreCalls)
	}
}

func TestImmichConnector_WriteErrorPaths(t *testing.T) {
	ctx := context.Background()

	// Unauthorized responses return ErrUnauthorized.
	unauthTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer unauthTS.Close()
	hUnauth := newTestHostWithService(ImmichServiceID, unauthTS.URL, "https://aegis.example.com")
	hUnauth.services[ImmichServiceID].Headers = map[string]string{"X-API-Key": "bad"}
	cUnauth := NewImmichConnector(hUnauth)

	if _, err := cUnauth.ListUserPhotosPage(ctx, "", 10); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("ListUserPhotosPage unauth = %v", err)
	}
	if _, _, err := cUnauth.GetPhotoMeta(ctx, "a1"); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("GetPhotoMeta unauth = %v", err)
	}
	if _, err := cUnauth.PlacePhotos(ctx, []kinds.PhotoWriteRequest{{Photo: kinds.Photo{Filename: "a.jpg"}, Bytes: []byte("x")}}); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("PlacePhotos unauth = %v", err)
	}
	if _, err := cUnauth.DeletePhotos(ctx, []kinds.DeleteEntityRef{{ID: "a1"}}); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("DeletePhotos unauth = %v", err)
	}
	if _, err := cUnauth.RestoreDeletedPhotos(ctx, []string{"a1"}); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("RestoreDeletedPhotos unauth = %v", err)
	}

	// Empty inputs and 404s handled cleanly.
	hEmpty := newTestHostWithService(ImmichServiceID, unauthTS.URL, "https://aegis.example.com")
	cEmpty := NewImmichConnector(hEmpty)
	if res, err := cEmpty.PlacePhotos(ctx, nil); err != nil || res.Copied != 0 {
		t.Fatalf("empty PlacePhotos = (%+v, %v)", res, err)
	}
	if res, err := cEmpty.DeletePhotos(ctx, nil); err != nil || res.Deleted != 0 {
		t.Fatalf("empty DeletePhotos = (%+v, %v)", res, err)
	}
	if n, err := cEmpty.RestoreDeletedPhotos(ctx, nil); err != nil || n != 0 {
		t.Fatalf("empty RestoreDeletedPhotos = (%d, %v)", n, err)
	}
	notFoundTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFoundTS.Close()
	h404 := newTestHostWithService(ImmichServiceID, notFoundTS.URL, "https://aegis.example.com")
	c404 := NewImmichConnector(h404)
	if n, err := c404.RestoreDeletedPhotos(ctx, []string{"gone"}); err != nil || n != 0 {
		t.Fatalf("RestoreDeletedPhotos 404 = (%d, %v), want (0, nil)", n, err)
	}
}

func TestGooglePhotosAndBluesky_RemainReadOnlyForSync(t *testing.T) {
	h := newTestHost("https://aegis.example.com")
	gp := NewGooglePhotosConnector(h)
	bsky := NewBlueskyConnector(h)
	imm := NewImmichConnector(h)

	if _, ok := any(gp).(kinds.PhotoWriteProvider); ok {
		t.Fatal("Google Photos (Picker API) must remain read-only for sync")
	}
	if _, ok := any(gp).(kinds.PhotoDeleteProvider); ok {
		t.Fatal("Google Photos (Picker API) must not implement PhotoDeleteProvider")
	}
	if _, ok := any(bsky).(kinds.PhotoWriteProvider); ok {
		t.Fatal("Bluesky must remain share-only (PhotoShareTarget), never PhotoWriteProvider")
	}
	if _, ok := any(bsky).(kinds.PhotoDeleteProvider); ok {
		t.Fatal("Bluesky must not implement PhotoDeleteProvider")
	}
	if _, ok := any(bsky).(kinds.PhotoShareTarget); !ok {
		t.Fatal("Bluesky should still implement PhotoShareTarget")
	}
	if _, ok := any(imm).(kinds.PhotoWriteProvider); !ok {
		t.Fatal("Immich must implement PhotoWriteProvider")
	}
	if _, ok := any(imm).(kinds.PhotoDeleteProvider); !ok {
		t.Fatal("Immich must implement PhotoDeleteProvider")
	}
}

func TestImmichWriteHelpersAndUpstreamFailureModes(t *testing.T) {
	ctx := context.Background()

	// Helpers: display fallbacks, etag variants, deviceAssetId, checksum base64, truncation.
	if got := immichPhotoDisplay(kinds.Photo{Filename: "a.jpg"}); got != "a.jpg" {
		t.Fatalf("display filename = %q", got)
	}
	if got := immichPhotoDisplay(kinds.Photo{Caption: "Sunset"}); got != "Sunset" {
		t.Fatalf("display caption = %q", got)
	}
	if got := immichPhotoDisplay(kinds.Photo{TakenAt: "2024-01-01T00:00:00Z"}); got != "2024-01-01T00:00:00Z" {
		t.Fatalf("display takenAt = %q", got)
	}
	if got := immichPhotoDisplay(kinds.Photo{Sources: []kinds.PhotoSource{{ID: "id-1"}}}); got != "id-1" {
		t.Fatalf("display id = %q", got)
	}
	if got := immichPhotoDisplay(kinds.Photo{}); got != "photo" {
		t.Fatalf("display fallback = %q", got)
	}

	if got := immichPhotoETag(kinds.Photo{Sources: []kinds.PhotoSource{{Service: ImmichServiceID, Extra: map[string]any{"updated_at": "u1"}}}}); got != "u1" {
		t.Fatalf("etag updated_at = %q", got)
	}
	if got := immichPhotoETag(kinds.Photo{Sources: []kinds.PhotoSource{{Service: ImmichServiceID, Extra: map[string]any{"content_hash": "ABC"}}}}); got != "abc" {
		t.Fatalf("etag content_hash = %q", got)
	}

	if got := immichStableDeviceAssetID(kinds.PhotoWriteRequest{ContentSHA256: "DEADBEEF"}, "fb"); got != "sha256-deadbeef" {
		t.Fatalf("deviceAssetId sha256 = %q", got)
	}
	if got := immichStableDeviceAssetID(kinds.PhotoWriteRequest{SourceService: "gp", SourceID: "p1"}, "fb"); got != "gp-p1" {
		t.Fatalf("deviceAssetId src = %q", got)
	}
	if got := immichStableDeviceAssetID(kinds.PhotoWriteRequest{}, "fb"); got != "fb" {
		t.Fatalf("deviceAssetId fb = %q", got)
	}

	raw20 := sha1.Sum([]byte("hello"))
	b64 := base64.StdEncoding.EncodeToString(raw20[:])
	if immichBase64Checksum(b64) != b64 || immichBase64Checksum("not-b64!") != "not-b64!" || immichBase64Checksum("") != "" {
		t.Fatalf("immichBase64Checksum failed")
	}
	longBody := []byte(strings.Repeat("x", 250))
	if got := truncateImmichBody(longBody); len(got) != 203 || !strings.HasSuffix(got, "…") {
		t.Fatalf("truncateImmichBody len=%d", len(got))
	}

	// Duplicate status from upload, long upstream error truncation, delete error skip.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/assets/bulk-upload-check":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/assets":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{
				"id":     "dup-1",
				"status": "duplicate",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/assets":
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(strings.Repeat("e", 250)))
		case r.Method == http.MethodPost && r.URL.Path == "/trash/restore/assets":
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte("bad gateway"))
		case r.Method == http.MethodGet && r.URL.Path == "/assets/badjson":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("{invalid"))
		}
	}))
	defer ts.Close()

	h := newTestHostWithService(ImmichServiceID, ts.URL, "https://aegis.example.com")
	h.services[ImmichServiceID].Headers = map[string]string{"X-API-Key": "k"}
	conn := NewImmichConnector(h)

	if _, _, err := conn.GetPhotoMeta(ctx, "  "); err == nil {
		t.Fatal("empty id should error")
	}
	if _, _, err := conn.GetPhotoMeta(ctx, "badjson"); err == nil {
		t.Fatal("invalid json should error")
	}
	res, err := conn.PlacePhotos(ctx, []kinds.PhotoWriteRequest{
		{Photo: kinds.Photo{Filename: "d.jpg"}, Bytes: []byte("DUP"), MimeType: "image/jpeg"},
		{Photo: kinds.Photo{Sources: []kinds.PhotoSource{{Service: ImmichServiceID, ID: "existing-local"}}}},
	})
	if err != nil || res.Copied != 0 || len(res.Placed) != 2 || res.Placed[0].MatchedBy != kinds.PhotoMatchContentHash || res.Placed[1].MatchedBy != kinds.PhotoMatchRef {
		t.Fatalf("PlacePhotos dup+local = (%+v, %v)", res, err)
	}
	delRes, err := conn.DeletePhotos(ctx, []kinds.DeleteEntityRef{{ID: "a1", Name: "bad.jpg"}})
	if err != nil || delRes.Deleted != 0 || len(delRes.Skipped) != 1 {
		t.Fatalf("DeletePhotos 500 skip = (%+v, %v)", delRes, err)
	}
	if _, err := conn.RestoreDeletedPhotos(ctx, []string{"a1"}); err == nil {
		t.Fatal("RestoreDeletedPhotos 502 should error")
	}
}
