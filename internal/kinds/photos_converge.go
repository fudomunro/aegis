package kinds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fudomunro/aegis/internal/shared"
)

// photosConvergePlan is the photos kind's converge and delete-propagation plan
// (issue #376). Placement transfers original photo bytes ephemerally in memory
// (never stored or cached by Aegis) from a source implementing
// PhotoBytesProvider to a write-capable target implementing PhotoWriteProvider
// (such as Immich). Google Photos (Picker API) and Bluesky (share-only) do not
// implement PhotoWriteProvider, so they remain read-only sync members.
func photosConvergePlan(h Host) *ConvergePlan {
	return &ConvergePlan{
		Shape:   ConvergeSaves,
		RowName: "photos",
		TargetReady: func(conn any) bool {
			return providerProvides[PhotoProvider](conn)
		},
		LoadMember: func(ctx context.Context, member, _ string) (MemberState, error) {
			photos, truncated, err := listPhotosFor(ctx, h, member, "converge target")
			if err != nil {
				return MemberState{}, err
			}
			return MemberState{
				Count:     len(photos),
				Truncated: truncated,
				held:      NewPhotoMatcher(photos),
			}, nil
		},
		ReadSource: func(ctx context.Context, hub, _, cursor string, limit int) (SourcePage, error) {
			photos, next, total, truncated, err := readPhotosPageFor(ctx, h, hub, cursor, limit, "converge source")
			if err != nil {
				return SourcePage{}, err
			}
			return SourcePage{
				Items:     batchOf(photos),
				Next:      next,
				HubTotal:  total,
				Truncated: truncated,
			}, nil
		},
		FilterHeld: func(state MemberState, items Batch) (Batch, int) {
			m, _ := state.held.(*PhotoMatcher)
			if m == nil {
				return items, 0
			}
			return filterHeld(items, m.Has)
		},
		Place: func(ctx context.Context, service, _, _ string, items Batch) (PlaceResult, error) {
			photos := batchItems[Photo](items)
			if len(photos) == 0 {
				return PlaceResult{}, nil
			}
			dst, err := OpFor[PhotoWriteProvider](h, service, "converge target")
			if err != nil {
				return PlaceResult{}, err
			}
			return placePhotosEphemeral(ctx, h, service, "", photos, dst)
		},
		MemberExtras: func(ctx context.Context, hub, member, _, _ string) (int, func(context.Context) error, error) {
			memberList, _, err := listPhotosFor(ctx, h, member, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubList, _, err := listPhotosFor(ctx, h, hub, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubMatcher := NewPhotoMatcher(hubList)
			var extras []Photo
			for _, p := range memberList {
				if !hubMatcher.Has(p) {
					extras = append(extras, p)
				}
			}
			adopt := func(ctx context.Context) error {
				if len(extras) == 0 {
					return nil
				}
				dst, err := OpFor[PhotoWriteProvider](h, hub, "conflict target")
				if err != nil {
					return err
				}
				res, err := placePhotosEphemeral(ctx, h, hub, member, extras, dst)
				if err != nil {
					return err
				}
				if len(res.Skips) > 0 && res.Copied == 0 {
					return fmt.Errorf("adopt member photos failed: %s", res.Skips[0].Reason)
				}
				return nil
			}
			return len(extras), adopt, nil
		},
		Classify: func(ctx context.Context, member string, items Batch) (DryRunReport, error) {
			live, _, err := listPhotosFor(ctx, h, member, "dry-run source")
			if err != nil {
				return DryRunReport{}, err
			}
			liveIDs := make(map[string]bool, len(live))
			for _, p := range live {
				if id := photoRefID(p, member); id != "" {
					liveIDs[id] = true
				}
			}
			liveMatcher := NewPhotoMatcher(live)
			photos := batchItems[Photo](items)
			var rep DryRunReport
			for _, p := range photos {
				if id := photoRefID(p, member); id != "" {
					if liveIDs[id] {
						rep.Matched++
					} else {
						rep.Conflicting++
					}
					continue
				}
				if liveMatcher.Has(p) {
					rep.Matched++
				} else {
					rep.Created++
				}
			}
			return rep, nil
		},
		DeleteOps: photosDeleteOps(h),
	}
}

// placePhotosEphemeral uploads photos onto targetService by streaming original
// bytes from a PhotoBytesProvider in memory for this call only. No bytes are
// ever cached or persisted by Aegis.
func placePhotosEphemeral(
	ctx context.Context,
	h Host,
	targetService string,
	preferredSource string,
	photos []Photo,
	dst PhotoWriteProvider,
) (PlaceResult, error) {
	var (
		prePlaced []PlaceRecord
		skips     []PlaceSkip
		reqs      = make([]PhotoWriteRequest, 0, len(photos))
	)
	defer func() {
		for i := range reqs {
			reqs[i].Bytes = nil
		}
	}()

	for _, p := range photos {
		if id := photoRefID(p, targetService); id != "" {
			prePlaced = append(prePlaced, PlaceRecord{
				Name:       photoDisplayName(p),
				ExternalID: id,
				ETag:       photoRefETag(p, targetService),
				MatchedBy:  PhotoMatchRef,
				EntityName: PhotoItemKey(p),
			})
			continue
		}
		data, mime, srcSvc, srcID, shaHex, ok, ferr := fetchPhotoBytesEphemeral(ctx, h, p, preferredSource)
		if ferr != nil {
			if errors.Is(ferr, ErrUnauthorized) {
				return PlaceResult{}, ferr
			}
			skips = append(skips, PlaceSkip{Name: photoDisplayName(p), Reason: ferr.Error()})
			continue
		}
		if !ok || len(data) == 0 {
			reason := "source service cannot stream photo bytes"
			if ferr != nil {
				reason = ferr.Error()
			}
			skips = append(skips, PlaceSkip{Name: photoDisplayName(p), Reason: reason})
			continue
		}
		reqs = append(reqs, PhotoWriteRequest{
			Photo:         p,
			SourceService: srcSvc,
			SourceID:      srcID,
			Bytes:         data,
			MimeType:      mime,
			ContentSHA256: shaHex,
		})
	}

	if len(reqs) == 0 {
		return PlaceResult{Copied: 0, Placed: prePlaced, Skips: skips}, nil
	}
	res, err := dst.PlacePhotos(ctx, reqs)
	if err != nil {
		return PlaceResult{}, err
	}
	placed := make([]PlaceRecord, 0, len(prePlaced)+len(res.Placed))
	placed = append(placed, prePlaced...)
	placed = append(placed, res.Placed...)
	allSkips := make([]PlaceSkip, 0, len(skips)+len(res.Skips))
	allSkips = append(allSkips, skips...)
	allSkips = append(allSkips, res.Skips...)
	return PlaceResult{
		Copied: res.Copied,
		Placed: placed,
		Skips:  allSkips,
	}, nil
}

// fetchPhotoBytesEphemeral downloads one photo's original bytes in memory for
// the current call only. Never caches or persists bytes.
func fetchPhotoBytesEphemeral(ctx context.Context, h Host, p Photo, preferredService string) (data []byte, mime, sourceSvc, sourceID, shaHex string, ok bool, err error) {
	if h == nil {
		return nil, "", "", "", "", false, nil
	}
	type candidate struct {
		svc string
		id  string
	}
	var candidates []candidate
	seen := map[string]bool{}
	add := func(svc, id string) {
		svc = strings.TrimSpace(svc)
		id = strings.TrimSpace(id)
		if svc == "" || id == "" {
			return
		}
		k := svc + "\x00" + id
		if seen[k] {
			return
		}
		seen[k] = true
		candidates = append(candidates, candidate{svc: svc, id: id})
	}
	if preferredService != "" {
		if id := photoRefID(p, preferredService); id != "" {
			add(preferredService, id)
		}
	}
	for _, src := range p.Sources {
		if src.Canonical && src.Service != "" && src.ID != "" {
			add(src.Service, src.ID)
		}
	}
	for _, src := range p.Sources {
		if src.Service != "" && src.ID != "" {
			add(src.Service, src.ID)
		}
	}

	var lastErr error
	for _, cand := range candidates {
		if sv, known := h.Service(cand.svc); known && strings.EqualFold(sv.Action, "block") {
			continue
		}
		conn, exists := h.Connectors()[cand.svc]
		if !exists || conn == nil {
			continue
		}
		bp, canFetch := conn.(PhotoBytesProvider)
		if !canFetch {
			continue
		}
		b, m, ferr := bp.FetchPhotoBytes(ctx, cand.id)
		if ferr != nil {
			if errors.Is(ferr, ErrUnauthorized) {
				return nil, "", "", "", "", false, ferr
			}
			lastErr = ferr
			continue
		}
		if len(b) == 0 {
			lastErr = fmt.Errorf("%s returned empty photo bytes", cand.svc)
			continue
		}
		if strings.TrimSpace(m) == "" {
			m = p.MimeType
		}
		sum := sha256.Sum256(b)
		return b, m, cand.svc, cand.id, hex.EncodeToString(sum[:]), true, nil
	}
	return nil, "", "", "", "", false, lastErr
}

// --- photo delete propagation & recovery (issue #376) ---

type photoDeleteSnapshot struct {
	Photo    Photo  `json:"photo"`
	SourceID string `json:"source_id,omitempty"`
	ETag     string `json:"etag,omitempty"`
}

func photosDeleteOps(h Host) *DeleteOps {
	return &DeleteOps{
		Semantics: DeleteSemantics{
			Supported:       true,
			Mode:            shared.TombstoneDeleteModeEntity,
			SupportedModes:  []string{shared.TombstoneDeleteModeEntity},
			ItemLevelOnly:   false,
			DivergenceGuard: true,
			Note:            "Deletes the member photo asset after checking checksum/etag divergence; a modified copy raises a delete conflict instead of being deleted. Tombstone snapshots store metadata only, never image bytes.",
		},
		ListHubKeys: func(ctx context.Context, hub string) (map[string]bool, bool, error) {
			list, truncated, err := listPhotosFor(ctx, h, hub, "delete detect")
			if err != nil {
				return nil, false, err
			}
			keys := make(map[string]bool, len(list)*4)
			for _, p := range list {
				if k := PhotoItemKey(p); k != "" {
					keys[ItemEntityKey("photos", k)] = true
				}
				if k, _ := PhotoMatchKey(p); k != "" {
					keys[ItemEntityKey("photos", k)] = true
				}
				if id := photoRefID(p, hub); id != "" {
					keys[ItemEntityKey("photos", id)] = true
					keys[CollectionEntityKey("photos", hub, id)] = true
				}
				if fn := strings.TrimSpace(p.Filename); fn != "" {
					keys[ItemEntityKey("photos", fn)] = true
				}
			}
			return keys, truncated, nil
		},
		CaptureSnapshot: func(ctx context.Context, service, sourceID, entityKey, itemKey string) (json.RawMessage, string, error) {
			list, _, err := listPhotosFor(ctx, h, service, "delete snapshot")
			if err != nil {
				return nil, "", err
			}
			p, found := matchPhotoForDelete(list, service, sourceID, entityKey, itemKey, "")
			if !found {
				return nil, "", nil
			}
			clean := sanitizePhotoForSnapshot(p)
			snap, err := json.Marshal(photoDeleteSnapshot{
				Photo:    clean,
				SourceID: photoRefID(p, service),
				ETag:     photoRefETag(p, service),
			})
			if err != nil {
				return nil, "", err
			}
			return snap, photoDisplayName(p), nil
		},
		FindSurvivingSource: func(ctx context.Context, member, sourceID, entityKey, itemKey, subject string) (bool, error) {
			list, _, err := listPhotosFor(ctx, h, member, "restore source")
			if err != nil {
				return false, err
			}
			_, found := matchPhotoForDelete(list, member, sourceID, entityKey, itemKey, subject)
			return found, nil
		},
		DeleteOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, etag, _ string, snapshot json.RawMessage) (bool, error) {
			dp, err := OpFor[PhotoDeleteProvider](h, hub, "delete hub")
			if err != nil {
				return false, err
			}
			id, liveETag, name := sourceID, strings.TrimSpace(etag), ""
			if list, _, lerr := listPhotosFor(ctx, h, hub, "delete hub read"); lerr == nil {
				p, found := matchPhotoForDelete(list, hub, sourceID, entityKey, itemKey, "")
				if !found && strings.TrimSpace(sourceID) == "" {
					if len(snapshot) == 0 {
						return true, nil
					}
				} else if found {
					if rid := photoRefID(p, hub); rid != "" {
						id = rid
					}
					if re := photoRefETag(p, hub); re != "" {
						liveETag = re
					}
					name = photoDisplayName(p)
				}
			}
			if id == "" && len(snapshot) > 0 {
				var snap photoDeleteSnapshot
				if json.Unmarshal(snapshot, &snap) == nil {
					id = snap.SourceID
					if liveETag == "" {
						liveETag = snap.ETag
					}
					if name == "" {
						name = photoDisplayName(snap.Photo)
					}
				}
			}
			if id == "" {
				return true, nil
			}
			res, err := dp.DeletePhotos(ctx, []DeleteEntityRef{{
				ID:         id,
				ETag:       liveETag,
				Name:       name,
				EntityName: itemKeyFromEntityKey(entityKey, "photos"),
			}})
			if err != nil {
				return false, err
			}
			if len(res.Conflicts) > 0 {
				reason := res.Conflicts[0].Reason
				if reason == "" {
					reason = "checksum/etag mismatch"
				}
				return false, fmt.Errorf("canonical photo changed concurrently: %s", reason)
			}
			return res.AlreadyGone > 0 && res.Deleted == 0, nil
		},
		DeleteOnMember: func(ctx context.Context, input DeleteMemberInput) (DeleteMemberResult, error) {
			dp, err := OpFor[PhotoDeleteProvider](h, input.Member, "delete target")
			if err != nil {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "delete_photo",
					SkippedReason: "photo deletion is not supported on this member",
				}, nil
			}
			memberID := strings.TrimSpace(input.ExternalID)
			if memberID == "" {
				memberID = strings.TrimSpace(input.MemberID)
			}
			etagGuard := strings.TrimSpace(input.ETag)
			if input.Force {
				etagGuard = ""
			}
			subject := strings.TrimSpace(input.Subject)
			itemKey := itemKeyFromEntityKey(input.EntityKey, "photos")

			if list, _, lerr := listPhotosFor(ctx, h, input.Member, "delete member check"); lerr != nil {
				if !input.Force {
					return DeleteMemberResult{}, lerr
				}
			} else {
				liveP, found := matchPhotoForDelete(list, input.Member, memberID, input.EntityKey, input.ItemKey, subject)
				if !found && memberID == "" {
					return DeleteMemberResult{
						Status:      shared.TombstoneMemberDeleted,
						Mode:        "delete_photo",
						AlreadyGone: true,
					}, nil
				}
				if found {
					if rid := photoRefID(liveP, input.Member); rid != "" {
						memberID = rid
					}
					liveETag := photoRefETag(liveP, input.Member)
					if subject == "" {
						subject = photoDisplayName(liveP)
					}
					if !input.Force && etagGuard != "" && liveETag != "" && liveETag != etagGuard {
						return DeleteMemberResult{
							Status:         shared.TombstoneMemberConflicted,
							Mode:           "delete_photo",
							ConflictField:  "delete",
							ConflictReason: "photo changed on this copy since last sync (checksum/etag mismatch)",
							MemberValue:    "modified on this copy",
							LastValue:      subject,
						}, nil
					}
					if !input.Force && etagGuard == "" && liveETag != "" {
						etagGuard = liveETag
					}
				}
			}
			if memberID == "" {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberDeleted,
					Mode:        "delete_photo",
					AlreadyGone: true,
				}, nil
			}
			if input.DryRun {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberDeleted,
					Mode:        "delete_photo",
					WouldDelete: true,
				}, nil
			}
			res, err := dp.DeletePhotos(ctx, []DeleteEntityRef{{
				ID:         memberID,
				ETag:       etagGuard,
				Name:       subject,
				EntityName: itemKey,
			}})
			if err != nil {
				return DeleteMemberResult{}, err
			}
			if len(res.Conflicts) > 0 {
				return DeleteMemberResult{
					Status:         shared.TombstoneMemberConflicted,
					Mode:           "delete_photo",
					ConflictField:  "delete",
					ConflictReason: res.Conflicts[0].Reason,
					MemberValue:    "changed on this copy (checksum/etag mismatch)",
					LastValue:      "not deleted",
				}, nil
			}
			if res.AlreadyGone > 0 && res.Deleted == 0 {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberDeleted,
					Mode:        "delete_photo",
					AlreadyGone: true,
				}, nil
			}
			if res.Deleted > 0 {
				return DeleteMemberResult{
					Status: shared.TombstoneMemberDeleted,
					Mode:   "delete_photo",
				}, nil
			}
			if len(res.Skipped) > 0 {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "delete_photo",
					SkippedReason: res.Skipped[0].Reason,
				}, nil
			}
			return DeleteMemberResult{Status: shared.TombstoneMemberDeleted, Mode: "delete_photo"}, nil
		},
		RestoreOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, subject, fromService string, snapshot json.RawMessage) ([]ItemStamp, error) {
			dst, err := OpFor[PhotoWriteProvider](h, hub, "restore hub")
			if err != nil {
				return nil, err
			}
			var snap photoDeleteSnapshot
			hasSnap := false
			if len(snapshot) > 0 {
				if json.Unmarshal(snapshot, &snap) == nil && photoHasRestorableMeta(snap.Photo) {
					hasSnap = true
					if subject == "" {
						subject = photoDisplayName(snap.Photo)
					}
				}
			}

			// Avoid duplicate placement when already present back on the canonical home.
			if fromService == "" {
				if list, _, lerr := listPhotosFor(ctx, h, hub, "restore check"); lerr == nil {
					if p, found := matchPhotoForDelete(list, hub, sourceID, entityKey, itemKey, subject); found {
						return []ItemStamp{{
							EntityName: PhotoItemKey(p),
							Service:    hub,
							ExternalID: photoRefID(p, hub),
							Name:       photoDisplayName(p),
							ETag:       photoRefETag(p, hub),
						}}, nil
					}
					if hasSnap && NewPhotoMatcher(list).Has(snap.Photo) {
						for _, existing := range list {
							if ok, _ := PhotosMatch(existing, snap.Photo); ok {
								return []ItemStamp{{
									EntityName: PhotoItemKey(existing),
									Service:    hub,
									ExternalID: photoRefID(existing, hub),
									Name:       photoDisplayName(existing),
									ETag:       photoRefETag(existing, hub),
								}}, nil
							}
						}
					}
				}
			}

			// Path 1: re-place ephemerally from an explicit surviving member.
			if fromService != "" {
				list, _, err := listPhotosFor(ctx, h, fromService, "restore source")
				if err != nil {
					return nil, err
				}
				p, found := matchPhotoForDelete(list, fromService, sourceID, entityKey, itemKey, subject)
				if !found && hasSnap {
					for _, cand := range list {
						if ok, _ := PhotosMatch(cand, snap.Photo); ok {
							p, found = cand, true
							break
						}
					}
				}
				if !found {
					return nil, fmt.Errorf("photo not found on %s", fromService)
				}
				res, err := placePhotosEphemeral(ctx, h, hub, fromService, []Photo{p}, dst)
				if err != nil {
					return nil, err
				}
				if len(res.Placed) == 0 && len(res.Skips) > 0 {
					return nil, fmt.Errorf("cannot restore photo from %s: %s", fromService, res.Skips[0].Reason)
				}
				return itemStampsFrom(res.Placed, hub), nil
			}

			// Path 2: native trash restore on the canonical home itself (e.g. Immich trash).
			trashID := strings.TrimSpace(sourceID)
			if trashID == "" && hasSnap {
				trashID = strings.TrimSpace(snap.SourceID)
			}
			if trashID != "" && h != nil {
				if conn, ok := h.Connectors()[hub].(PhotoTrashRestoreProvider); ok {
					if n, rerr := conn.RestoreDeletedPhotos(ctx, []string{trashID}); rerr == nil && n > 0 {
						ek := itemKeyFromEntityKey(entityKey, "photos")
						if hasSnap {
							if k := PhotoItemKey(snap.Photo); k != "" {
								ek = k
							}
						}
						return []ItemStamp{{
							EntityName: ek,
							Service:    hub,
							ExternalID: trashID,
							Name:       subject,
							ETag:       snap.ETag,
						}}, nil
					}
				}
			}

			// Path 3: look for a surviving copy on any connected photo service with bytes.
			if hasSnap && h != nil {
				for svcID, conn := range h.Connectors() {
					if svcID == hub || conn == nil {
						continue
					}
					if sv, known := h.Service(svcID); known && strings.EqualFold(sv.Action, "block") {
						continue
					}
					if _, canBytes := conn.(PhotoBytesProvider); !canBytes {
						continue
					}
					if _, canList := conn.(PhotoProvider); !canList {
						continue
					}
					list, _, lerr := listPhotosFor(ctx, h, svcID, "restore surviving source")
					if lerr != nil {
						continue
					}
					for _, cand := range list {
						if ok, _ := PhotosMatch(cand, snap.Photo); ok {
							res, perr := placePhotosEphemeral(ctx, h, hub, svcID, []Photo{cand}, dst)
							if perr == nil && len(res.Placed) > 0 {
								return itemStampsFrom(res.Placed, hub), nil
							}
						}
					}
				}
			}

			return nil, fmt.Errorf("no photo bytes available to restore (Aegis does not store photo bytes; specify from_service with a surviving copy or restore from the service trash)")
		},
	}
}

// --- photo converge / delete helpers ---

func photoDisplayName(p Photo) string {
	if fn := strings.TrimSpace(p.Filename); fn != "" {
		return fn
	}
	if cap := strings.TrimSpace(p.Caption); cap != "" {
		return cap
	}
	if t := strings.TrimSpace(p.TakenAt); t != "" {
		return t
	}
	if k := PhotoItemKey(p); k != "" {
		return k
	}
	return "photo"
}

func photoRefID(p Photo, service string) string {
	return PhotoServiceLocalID(p, service)
}

func photoRefETag(p Photo, service string) string {
	service = strings.TrimSpace(service)
	for _, src := range p.Sources {
		if src.Service != service {
			continue
		}
		if et := strings.TrimSpace(ExtraString(src.Extra, "etag")); et != "" {
			return et
		}
		if et := strings.TrimSpace(ExtraString(src.Extra, "updated_at")); et != "" {
			return et
		}
		if h := strings.TrimSpace(ExtraString(src.Extra, "content_hash")); h != "" {
			return strings.ToLower(h)
		}
		if h := strings.TrimSpace(ExtraString(src.Extra, "checksum")); h != "" {
			return strings.ToLower(h)
		}
	}
	return ""
}

func listPhotosFor(ctx context.Context, h Host, service, what string) ([]Photo, bool, error) {
	if pp, err := OpFor[PhotoPageProvider](h, service, what); err == nil {
		var out []Photo
		cursor := ""
		truncated := false
		for i := 0; i < shared.LibraryPageCap; i++ {
			page, perr := pp.ListUserPhotosPage(ctx, cursor, 100)
			if perr != nil {
				return nil, false, perr
			}
			out = append(out, page.Photos...)
			if page.Next == "" {
				return out, truncated, nil
			}
			cursor = page.Next
			if i == shared.LibraryPageCap-1 {
				truncated = true
			}
		}
		return out, truncated, nil
	}
	src, err := OpFor[PhotoProvider](h, service, what)
	if err != nil {
		return nil, false, err
	}
	return src.ListUserPhotos(ctx)
}

func readPhotosPageFor(ctx context.Context, h Host, service, cursor string, limit int, what string) ([]Photo, string, int, bool, error) {
	if limit <= 0 || limit > shared.LibraryPageCap {
		limit = 100
	}
	if pp, err := OpFor[PhotoPageProvider](h, service, what); err == nil {
		page, perr := pp.ListUserPhotosPage(ctx, cursor, limit)
		if perr != nil {
			return nil, "", 0, false, perr
		}
		return page.Photos, page.Next, page.Total, false, nil
	}
	if cursor != "" {
		return nil, "", 0, false, nil
	}
	src, err := OpFor[PhotoProvider](h, service, what)
	if err != nil {
		return nil, "", 0, false, err
	}
	photos, truncated, lerr := src.ListUserPhotos(ctx)
	if lerr != nil {
		return nil, "", 0, false, lerr
	}
	return photos, "", len(photos), truncated, nil
}

func matchPhotoForDelete(list []Photo, service, sourceID, entityKey, itemKey, subject string) (Photo, bool) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID != "" {
		for _, p := range list {
			if photoRefID(p, service) == sourceID {
				return p, true
			}
		}
	}
	wantKey := strings.TrimSpace(itemKey)
	if wantKey == "" {
		wantKey = itemKeyFromEntityKey(entityKey, "photos")
	}
	for _, p := range list {
		refID := photoRefID(p, service)
		pKey := PhotoItemKey(p)
		mKey, _ := PhotoMatchKey(p)
		if entityKey != "" {
			if pKey != "" && ItemEntityKey("photos", pKey) == entityKey {
				return p, true
			}
			if mKey != "" && ItemEntityKey("photos", mKey) == entityKey {
				return p, true
			}
			if refID != "" && (ItemEntityKey("photos", refID) == entityKey ||
				CollectionEntityKey("photos", service, refID) == entityKey) {
				return p, true
			}
			if fn := strings.TrimSpace(p.Filename); fn != "" && ItemEntityKey("photos", fn) == entityKey {
				return p, true
			}
		}
		if wantKey != "" {
			id := ExtractPhotoIdentity(p)
			if (pKey != "" && pKey == wantKey) ||
				(mKey != "" && mKey == wantKey) ||
				(refID != "" && refID == wantKey) ||
				(p.EntityID != "" && strings.EqualFold(p.EntityID, wantKey)) ||
				(id.ContentHash.Digest != "" && strings.EqualFold(id.ContentHash.Digest, wantKey)) {
				return p, true
			}
			if fn := strings.TrimSpace(p.Filename); fn != "" && strings.EqualFold(fn, wantKey) {
				return p, true
			}
		}
		if subject != "" {
			if fn := strings.TrimSpace(p.Filename); fn != "" && strings.EqualFold(fn, subject) {
				return p, true
			}
			if cap := strings.TrimSpace(p.Caption); cap != "" && strings.EqualFold(cap, subject) {
				return p, true
			}
			if strings.EqualFold(pKey, subject) {
				return p, true
			}
		}
	}
	return Photo{}, false
}

// sanitizePhotoForSnapshot returns a deep copy of p suitable for a durable
// tombstone snapshot: metadata only, ephemeral blob URLs cleared, never bytes.
func sanitizePhotoForSnapshot(p Photo) Photo {
	cp := clonePhoto(p)
	for i := range cp.Sources {
		cp.Sources[i].BlobURL = ""
		cp.Sources[i].ThumbnailURL = ""
	}
	if len(cp.Extra) > 0 {
		delete(cp.Extra, "bytes")
		delete(cp.Extra, "data")
		delete(cp.Extra, "blob_bytes")
	}
	return cp
}

func photoHasRestorableMeta(p Photo) bool {
	return strings.TrimSpace(p.Filename) != "" ||
		strings.TrimSpace(p.TakenAt) != "" ||
		strings.TrimSpace(p.Caption) != "" ||
		strings.TrimSpace(p.EntityID) != "" ||
		ExtractPhotoIdentity(p).ContentHash.Digest != ""
}
