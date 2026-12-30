package connectors

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Immich photo sync write, delete, paging, metadata, and trash-restore surface
// (issue #376). Bytes are streamed ephemerally in memory for each call only —
// Aegis never stores or caches photo media on disk.

var (
	_ kinds.PhotoWriteProvider        = (*ImmichConnector)(nil)
	_ kinds.PhotoDeleteProvider       = (*ImmichConnector)(nil)
	_ kinds.PhotoTrashRestoreProvider = (*ImmichConnector)(nil)
	_ kinds.PhotoPageProvider         = (*ImmichConnector)(nil)
	_ kinds.PhotoMetaProvider         = (*ImmichConnector)(nil)
	_ kinds.PhotoBytesProvider        = (*ImmichConnector)(nil)
)

// ListUserPhotosPage implements kinds.PhotoPageProvider over Immich's
// POST /search/metadata endpoint. cursor is the 1-based page number (empty
// starts at page 1).
func (c *ImmichConnector) ListUserPhotosPage(ctx context.Context, cursor string, limit int) (kinds.PhotoPage, error) {
	pageNum := 1
	if s := strings.TrimSpace(cursor); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return kinds.PhotoPage{}, fmt.Errorf("invalid Immich page cursor %q", cursor)
		}
		pageNum = n
	}
	if limit <= 0 || limit > immichPageSize {
		limit = immichPageSize
	}

	payload := map[string]any{
		"page":     pageNum,
		"size":     limit,
		"withExif": true,
		"order":    "desc",
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return kinds.PhotoPage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ImmichUpstreamBase()+"/search/metadata", bytes.NewReader(buf))
	if err != nil {
		return kinds.PhotoPage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.ApplyImmichAuth(req, slog.Default())

	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return kinds.PhotoPage{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return kinds.PhotoPage{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return kinds.PhotoPage{}, kinds.ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		msg := truncateImmichBody(data)
		return kinds.PhotoPage{}, fmt.Errorf("immich search/metadata returned %d: %s", resp.StatusCode, msg)
	}

	var raw immichSearchResponse
	if err := json.Unmarshal(data, &raw); err != nil {
		return kinds.PhotoPage{}, fmt.Errorf("decode immich search response: %w", err)
	}

	out := make([]kinds.Photo, 0, len(raw.Assets.Items))
	for _, asset := range raw.Assets.Items {
		if p := c.NeutralPhoto(asset); p.TakenAt != "" || p.Filename != "" || len(p.Sources) > 0 {
			out = append(out, p)
		}
	}
	next := ""
	if raw.Assets.NextPage.raw != nil && len(out) > 0 {
		if nextNum, ok := raw.Assets.NextPage.AsInt(); ok && nextNum > pageNum {
			next = strconv.Itoa(nextNum)
		}
	}
	return kinds.PhotoPage{
		Photos: out,
		Total:  raw.Assets.Total,
		Next:   next,
	}, nil
}

// GetPhotoMeta implements kinds.PhotoMetaProvider via Immich GET /assets/{id}.
// Returns ok=false without error when the asset is absent (404).
func (c *ImmichConnector) GetPhotoMeta(ctx context.Context, id string) (kinds.Photo, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return kinds.Photo{}, false, fmt.Errorf("immich asset id is required")
	}
	upstream := c.ImmichUpstreamBase() + "/assets/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream, nil)
	if err != nil {
		return kinds.Photo{}, false, err
	}
	c.ApplyImmichAuth(req, slog.Default())

	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return kinds.Photo{}, false, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return kinds.Photo{}, false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return kinds.Photo{}, false, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return kinds.Photo{}, false, kinds.ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return kinds.Photo{}, false, fmt.Errorf("immich asset lookup returned %d: %s", resp.StatusCode, truncateImmichBody(data))
	}
	var asset immichAsset
	if err := json.Unmarshal(data, &asset); err != nil {
		return kinds.Photo{}, false, fmt.Errorf("decode immich asset: %w", err)
	}
	if asset.ID == "" {
		asset.ID = id
	}
	return c.NeutralPhoto(asset), true, nil
}

// PlacePhotos implements kinds.PhotoWriteProvider over Immich's
// POST /assets/bulk-upload-check and multipart POST /assets endpoints.
// Bytes are uploaded directly from memory and never stored by Aegis.
func (c *ImmichConnector) PlacePhotos(ctx context.Context, reqs []kinds.PhotoWriteRequest) (kinds.PlacePhotosResult, error) {
	if len(reqs) == 0 {
		return kinds.PlacePhotosResult{}, nil
	}
	logger := slog.With("service", ImmichServiceID)

	// Pre-check duplicates against Immich's bulk-upload-check endpoint using
	// base64-encoded SHA-1 checksums (Immich's native checksum format).
	existingByIdx, err := c.immichBulkUploadCheck(ctx, reqs, logger)
	if err != nil {
		return kinds.PlacePhotosResult{}, err
	}

	var (
		copied int
		placed []kinds.PlaceRecord
		skips  []kinds.PlaceSkip
	)
	for i, req := range reqs {
		display := immichPhotoDisplay(req.Photo)
		itemKey := kinds.PhotoItemKey(req.Photo)
		if itemKey == "" {
			itemKey = immichStableDeviceAssetID(req, display)
		}

		if existingID, found := existingByIdx[i]; found && existingID != "" {
			etag := immichPhotoETag(req.Photo)
			if meta, ok, merr := c.GetPhotoMeta(ctx, existingID); merr == nil && ok {
				if me := immichPhotoETag(meta); me != "" {
					etag = me
				}
			}
			placed = append(placed, kinds.PlaceRecord{
				Name:       display,
				ExternalID: existingID,
				ETag:       etag,
				MatchedBy:  kinds.PhotoMatchContentHash,
				EntityName: itemKey,
			})
			continue
		}

		if len(req.Bytes) == 0 {
			if localID := kinds.PhotoServiceLocalID(req.Photo, ImmichServiceID); localID != "" {
				placed = append(placed, kinds.PlaceRecord{
					Name:       display,
					ExternalID: localID,
					ETag:       immichPhotoETag(req.Photo),
					MatchedBy:  kinds.PhotoMatchRef,
					EntityName: itemKey,
				})
				continue
			}
			skips = append(skips, kinds.PlaceSkip{
				Name:   display,
				Reason: "no photo bytes available to upload to Immich",
			})
			continue
		}

		rec, created, skip, uerr := c.uploadImmichAsset(ctx, req, display, itemKey, logger)
		if uerr != nil {
			return kinds.PlacePhotosResult{}, uerr
		}
		if skip != nil {
			skips = append(skips, *skip)
			continue
		}
		if created {
			copied++
		}
		placed = append(placed, rec)
	}
	return kinds.PlacePhotosResult{
		Copied: copied,
		Placed: placed,
		Skips:  skips,
	}, nil
}

type immichBulkCheckItem struct {
	ID       string `json:"id"`
	Checksum string `json:"checksum"`
}

type immichBulkCheckResult struct {
	ID      string `json:"id"`
	Action  string `json:"action"`
	AssetID string `json:"assetId"`
	Reason  string `json:"reason"`
}

// immichBulkUploadCheck calls POST /assets/bulk-upload-check for items carrying
// ephemeral bytes or an existing SHA-1 checksum. Returns a map from input slice
// index to existing Immich asset ID when Immich reports action="reject".
func (c *ImmichConnector) immichBulkUploadCheck(ctx context.Context, reqs []kinds.PhotoWriteRequest, logger *slog.Logger) (map[int]string, error) {
	items := make([]immichBulkCheckItem, 0, len(reqs))
	indexByKey := make(map[string]int, len(reqs))
	for i, req := range reqs {
		sumB64 := ""
		if len(req.Bytes) > 0 {
			sum := sha1.Sum(req.Bytes)
			sumB64 = base64.StdEncoding.EncodeToString(sum[:])
		} else {
			id := kinds.ExtractPhotoIdentity(req.Photo)
			if id.ContentHash.Digest != "" && (id.ContentHash.Algorithm == "" || id.ContentHash.Algorithm == "sha1") {
				sumB64 = immichBase64Checksum(id.ContentHash.Digest)
			}
		}
		if sumB64 == "" {
			continue
		}
		key := strconv.Itoa(i)
		indexByKey[key] = i
		items = append(items, immichBulkCheckItem{ID: key, Checksum: sumB64})
	}
	if len(items) == 0 {
		return nil, nil
	}

	body, err := json.Marshal(map[string]any{"assets": items})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ImmichUpstreamBase()+"/assets/bulk-upload-check", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.ApplyImmichAuth(req, logger)

	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, kinds.ErrUnauthorized
	}
	// Fail-open when an Immich instance or mock does not expose bulk-upload-check:
	// uploadAsset itself remains idempotent via (deviceId, deviceAssetId).
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, nil
	}
	var parsed struct {
		Results []immichBulkCheckResult `json:"results"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, nil
	}
	hits := map[int]string{}
	for _, r := range parsed.Results {
		if !strings.EqualFold(strings.TrimSpace(r.Action), "reject") {
			continue
		}
		if strings.TrimSpace(r.AssetID) == "" {
			continue
		}
		if idx, ok := indexByKey[strings.TrimSpace(r.ID)]; ok {
			hits[idx] = strings.TrimSpace(r.AssetID)
		}
	}
	return hits, nil
}

func (c *ImmichConnector) uploadImmichAsset(ctx context.Context, req kinds.PhotoWriteRequest, display, itemKey string, logger *slog.Logger) (kinds.PlaceRecord, bool, *kinds.PlaceSkip, error) {
	mimeType := strings.TrimSpace(req.MimeType)
	if mimeType == "" {
		mimeType = strings.TrimSpace(req.Photo.MimeType)
	}
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	filename := strings.TrimSpace(req.Photo.Filename)
	if filename == "" {
		filename = "photo" + mimeExt(mimeType)
	}
	takenAt := kinds.NormalizePhotoTakenAt(req.Photo.TakenAt)
	if takenAt == "" {
		takenAt = time.Now().UTC().Format(time.RFC3339)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	deviceAssetID := immichStableDeviceAssetID(req, itemKey)
	fields := [][2]string{
		{"deviceAssetId", deviceAssetID},
		{"deviceId", "aegis"},
		{"fileCreatedAt", takenAt},
		{"fileModifiedAt", takenAt},
		{"filename", filename},
	}
	if capText := strings.TrimSpace(req.Photo.Caption); capText != "" {
		fields = append(fields, [2]string{"description", capText})
	}
	for _, kv := range fields {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return kinds.PlaceRecord{}, false, nil, err
		}
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="assetData"; filename="%s"`, strings.ReplaceAll(filename, `"`, "")))
	h.Set("Content-Type", mimeType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return kinds.PlaceRecord{}, false, nil, err
	}
	if _, err := part.Write(req.Bytes); err != nil {
		return kinds.PlaceRecord{}, false, nil, err
	}
	if err := mw.Close(); err != nil {
		return kinds.PlaceRecord{}, false, nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ImmichUpstreamBase()+"/assets", &buf)
	if err != nil {
		return kinds.PlaceRecord{}, false, nil, err
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	c.ApplyImmichAuth(httpReq, logger)

	resp, err := shared.HTTPClient.Do(httpReq)
	if err != nil {
		return kinds.PlaceRecord{}, false, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return kinds.PlaceRecord{}, false, nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return kinds.PlaceRecord{}, false, nil, kinds.ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return kinds.PlaceRecord{}, false, &kinds.PlaceSkip{
			Name:   display,
			Reason: fmt.Sprintf("immich upload returned %d: %s", resp.StatusCode, truncateImmichBody(data)),
		}, nil
	}

	var parsed struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		UpdatedAt string `json:"updatedAt"`
		Checksum  string `json:"checksum"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return kinds.PlaceRecord{}, false, &kinds.PlaceSkip{
			Name:   display,
			Reason: fmt.Sprintf("decode immich upload response: %v", err),
		}, nil
	}
	if strings.TrimSpace(parsed.ID) == "" {
		return kinds.PlaceRecord{}, false, &kinds.PlaceSkip{
			Name:   display,
			Reason: "immich upload response missing asset id",
		}, nil
	}

	created := !strings.EqualFold(strings.TrimSpace(parsed.Status), "duplicate")
	matchedBy := ""
	if !created {
		matchedBy = kinds.PhotoMatchContentHash
	}
	etag := strings.TrimSpace(parsed.UpdatedAt)
	if etag == "" && strings.TrimSpace(parsed.Checksum) != "" {
		etag = strings.ToLower(strings.TrimSpace(parsed.Checksum))
	}
	return kinds.PlaceRecord{
		Name:       display,
		ExternalID: strings.TrimSpace(parsed.ID),
		ETag:       etag,
		MatchedBy:  matchedBy,
		EntityName: itemKey,
	}, created, nil, nil
}

// DeletePhotos implements kinds.PhotoDeleteProvider over Immich DELETE /assets.
// When ref.ETag is non-empty, live metadata is probed first so a modified copy
// reports a PlaceConflict instead of being silently deleted. Upstream 404 is
// reported as AlreadyGone. Deletion uses force=false so assets move to Immich
// trash and remain restorable via RestoreDeletedPhotos.
func (c *ImmichConnector) DeletePhotos(ctx context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	if len(refs) == 0 {
		return kinds.DeleteEntitiesResult{}, nil
	}
	logger := slog.With("service", ImmichServiceID)
	var res kinds.DeleteEntitiesResult
	for _, ref := range refs {
		id := strings.TrimSpace(ref.ID)
		if id == "" {
			res.Skipped = append(res.Skipped, kinds.PlaceSkip{Name: ref.Name, Reason: "missing Immich asset id"})
			continue
		}
		etagGuard := strings.TrimSpace(ref.ETag)
		if etagGuard != "" {
			live, found, err := c.GetPhotoMeta(ctx, id)
			if err != nil {
				if errors.Is(err, kinds.ErrUnauthorized) {
					return kinds.DeleteEntitiesResult{}, err
				}
				return kinds.DeleteEntitiesResult{}, err
			}
			if !found {
				res.AlreadyGone++
				continue
			}
			liveETag := immichPhotoETag(live)
			if liveETag != "" && liveETag != etagGuard {
				res.Conflicts = append(res.Conflicts, kinds.PlaceConflict{
					Name:       ref.Name,
					Service:    ImmichServiceID,
					ID:         id,
					Reason:     "photo changed on Immich since last sync (etag mismatch)",
					EntityName: ref.EntityName,
				})
				continue
			}
		}

		payload, err := json.Marshal(map[string]any{
			"ids":   []string{id},
			"force": false,
		})
		if err != nil {
			return kinds.DeleteEntitiesResult{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.ImmichUpstreamBase()+"/assets", bytes.NewReader(payload))
		if err != nil {
			return kinds.DeleteEntitiesResult{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		c.ApplyImmichAuth(req, logger)

		resp, err := shared.HTTPClient.Do(req)
		if err != nil {
			return kinds.DeleteEntitiesResult{}, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if err != nil {
			return kinds.DeleteEntitiesResult{}, err
		}
		if resp.StatusCode == http.StatusNotFound {
			res.AlreadyGone++
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return kinds.DeleteEntitiesResult{}, kinds.ErrUnauthorized
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			res.Skipped = append(res.Skipped, kinds.PlaceSkip{
				Name:   ref.Name,
				Reason: fmt.Sprintf("immich delete returned %d: %s", resp.StatusCode, truncateImmichBody(data)),
			})
			continue
		}
		res.Deleted++
	}
	return res, nil
}

// RestoreDeletedPhotos implements kinds.PhotoTrashRestoreProvider over Immich's
// POST /trash/restore/assets endpoint so tombstone recovery can restore a
// soft-deleted asset on the canonical home without Aegis storing photo bytes.
func (c *ImmichConnector) RestoreDeletedPhotos(ctx context.Context, ids []string) (int, error) {
	var clean []string
	for _, id := range ids {
		if s := strings.TrimSpace(id); s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return 0, nil
	}
	payload, err := json.Marshal(map[string]any{"ids": clean})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ImmichUpstreamBase()+"/trash/restore/assets", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.ApplyImmichAuth(req, slog.Default())

	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return 0, kinds.ErrUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("immich trash restore returned %d: %s", resp.StatusCode, truncateImmichBody(data))
	}
	return len(clean), nil
}

func immichPhotoDisplay(p kinds.Photo) string {
	if fn := strings.TrimSpace(p.Filename); fn != "" {
		return fn
	}
	if cap := strings.TrimSpace(p.Caption); cap != "" {
		return cap
	}
	if t := strings.TrimSpace(p.TakenAt); t != "" {
		return t
	}
	if len(p.Sources) > 0 && p.Sources[0].ID != "" {
		return p.Sources[0].ID
	}
	return "photo"
}

func immichPhotoETag(p kinds.Photo) string {
	for _, src := range p.Sources {
		if src.Service != ImmichServiceID {
			continue
		}
		if et := strings.TrimSpace(kinds.ExtraString(src.Extra, "etag")); et != "" {
			return et
		}
		if et := strings.TrimSpace(kinds.ExtraString(src.Extra, "updated_at")); et != "" {
			return et
		}
		if h := strings.TrimSpace(kinds.ExtraString(src.Extra, "content_hash")); h != "" {
			return strings.ToLower(h)
		}
	}
	return ""
}

func immichStableDeviceAssetID(req kinds.PhotoWriteRequest, fallback string) string {
	if h := kinds.ExtractPhotoIdentity(req.Photo).ContentHash; h.Digest != "" {
		return "hash-" + h.Digest
	}
	if req.ContentSHA256 != "" {
		return "sha256-" + strings.ToLower(strings.TrimSpace(req.ContentSHA256))
	}
	if req.SourceService != "" && req.SourceID != "" {
		return req.SourceService + "-" + req.SourceID
	}
	return fallback
}

func immichBase64Checksum(digest string) string {
	d := strings.TrimSpace(digest)
	if d == "" {
		return ""
	}
	// Immich's checksum field is base64-encoded SHA-1 (28 chars ending in '=').
	// If already valid base64 of 20 bytes, preserve it; otherwise return as-is.
	if dec, err := base64.StdEncoding.DecodeString(d); err == nil && len(dec) == 20 {
		return d
	}
	return d
}

func truncateImmichBody(data []byte) string {
	msg := strings.TrimSpace(string(data))
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return msg
}
