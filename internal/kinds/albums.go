package kinds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

type albumsKind struct {
	providerKind
	h       Host
	e       *Engine
	resolve func(context.Context, []Album)
}

func newAlbumsKind(h Host, e *Engine, d Deps) Kind {
	k := &albumsKind{h: h, e: e, resolve: d.ResolveAlbums}
	def := *BuiltinKindByID("albums")
	k.providerKind = providerKind{
		def:          def,
		provides:     providerProvides[AlbumProvider],
		writeCapable: providerProvides[AlbumWriteProvider],
		converge:     albumsConvergePlan(h),
		routes: []Route{{
			Pattern:     def.Path,
			AppReadable: def.AppReadable,
			Handler:     k.serve,
		}},
	}
	return k
}

func (k *albumsKind) serve(w http.ResponseWriter, r *http.Request) {
	kind := k.def
	Aggregate(k.h, k.e, w, r, Spec[Album]{
		Kind: kind,
		Targets: func(r *http.Request) ([]NamedLister[Album], []string) {
			return Collect[Album, AlbumProvider](k.h, r, kind.PermType,
				func(p AlbumProvider) func(context.Context) ([]Album, bool, error) {
					return p.ListUserSavedAlbums
				})
		},
		ServiceOf: AlbumServiceName,
		SortKey:   AlbumIdentityKey,
		Merge:     MergeAlbumsSync,
		Enrich: func(ctx context.Context, albums []Album) {
			if k.resolve != nil {
				k.resolve(ctx, albums)
			}
		},
		Encode: func(items []Album, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			pageItems, pr := SlicePage(items, page)
			return AlbumList{Albums: pageItems, LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc)}
		},
	})
}

// albumsConvergePlan is the albums kind's converge plan (issue #382):
// create-only saves of the whole saved-albums collection. Saving never
// un-saves — a member's own saves survive untouched.
func albumsConvergePlan(h Host) *ConvergePlan {
	return &ConvergePlan{
		Shape:   ConvergeSaves,
		RowName: "saved albums",
		TargetReady: func(conn any) bool {
			return providerProvides[AlbumProvider](conn)
		},
		LoadMember: func(ctx context.Context, member, _ string) (MemberState, error) {
			src, err := OpFor[AlbumProvider](h, member, "converge target")
			if err != nil {
				return MemberState{}, err
			}
			albums, _, err := src.ListUserSavedAlbums(ctx)
			if err != nil {
				return MemberState{}, err
			}
			return MemberState{Count: len(albums), held: NewAlbumMatcher(albums)}, nil
		},
		ReadSource: func(ctx context.Context, hub, _, _ string, _ int) (SourcePage, error) {
			src, err := OpFor[AlbumProvider](h, hub, "converge source")
			if err != nil {
				return SourcePage{}, err
			}
			albums, truncated, err := src.ListUserSavedAlbums(ctx)
			if err != nil {
				return SourcePage{}, err
			}
			return SourcePage{Items: batchOf(albums), HubTotal: len(albums), Truncated: truncated}, nil
		},
		FilterHeld: func(state MemberState, items Batch) (Batch, int) {
			m, _ := state.held.(*AlbumMatcher)
			if m == nil {
				return items, 0
			}
			return filterHeld(items, m.Has)
		},
		Place: func(ctx context.Context, service, _, _ string, items Batch) (PlaceResult, error) {
			albums := batchItems[Album](items)
			if len(albums) == 0 {
				return PlaceResult{}, nil
			}
			dst, err := OpFor[AlbumWriteProvider](h, service, "converge target")
			if err != nil {
				return PlaceResult{}, err
			}
			res, err := dst.SaveAlbums(ctx, albums)
			return PlaceResult{Copied: res.Copied, Placed: res.Placed, Skips: res.Skips}, err
		},
		MemberExtras: func(ctx context.Context, hub, member, _, _ string) (int, func(context.Context) error, error) {
			memberList, err := savedAlbumsFor(ctx, h, member, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubList, err := savedAlbumsFor(ctx, h, hub, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			count, adopt := extrasOf(hubList, memberList, NewAlbumMatcher(hubList).Has,
				func(ctx context.Context, extras []Album) error {
					dst, err := OpFor[AlbumWriteProvider](h, hub, "conflict target")
					if err != nil {
						return err
					}
					_, err = dst.SaveAlbums(ctx, extras)
					return err
				})
			return count, adopt, nil
		},
		DeleteOps: albumsDeleteOps(h),
	}
}

type albumDeleteSnapshot struct {
	Album Album `json:"album"`
}

func albumsDeleteOps(h Host) *DeleteOps {
	return &DeleteOps{
		Semantics: DeleteSemantics{
			Supported:       true,
			Mode:            shared.TombstoneDeleteModeUnsave,
			SupportedModes:  []string{shared.TombstoneDeleteModeUnsave},
			ItemLevelOnly:   true,
			DivergenceGuard: true,
			Note:            "Removes only the previously synced saved album on replicas that support unsave; member-only saves survive untouched.",
		},
		ListHubKeys: func(ctx context.Context, hub string) (map[string]bool, bool, error) {
			albums, truncated, err := savedAlbumsForWithTrunc(ctx, h, hub, "delete detect")
			if err != nil {
				return nil, false, err
			}
			keys := make(map[string]bool, len(albums)*3)
			for _, a := range albums {
				if k, _ := AlbumMatchKey(a); k != "" {
					keys[ItemEntityKey("albums", k)] = true
				}
				if id := AlbumEntityID(a); id != "" {
					keys[ItemEntityKey("albums", id)] = true
				}
				if name := strings.TrimSpace(a.Name); name != "" {
					keys[ItemEntityKey("albums", name)] = true
				}
			}
			return keys, truncated, nil
		},
		CaptureSnapshot: func(ctx context.Context, service, sourceID, entityKey, itemKey string) (json.RawMessage, string, error) {
			albums, err := savedAlbumsFor(ctx, h, service, "delete snapshot")
			if err != nil {
				return nil, "", err
			}
			a, found := matchAlbumForDelete(albums, service, sourceID, entityKey, itemKey, "")
			if !found {
				return nil, "", nil
			}
			snap, err := json.Marshal(albumDeleteSnapshot{Album: a})
			if err != nil {
				return nil, "", err
			}
			return snap, a.Name, nil
		},
		FindSurvivingSource: func(ctx context.Context, member, sourceID, entityKey, itemKey, subject string) (bool, error) {
			albums, err := savedAlbumsFor(ctx, h, member, "restore source")
			if err != nil {
				return false, err
			}
			_, found := matchAlbumForDelete(albums, member, sourceID, entityKey, itemKey, subject)
			return found, nil
		},
		DeleteOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, _, _ string, snapshot json.RawMessage) (bool, error) {
			dp, err := OpFor[AlbumDeleteProvider](h, hub, "unsave hub")
			if err != nil {
				return false, err
			}
			var target Album
			found := false
			if albums, lerr := savedAlbumsFor(ctx, h, hub, "unsave hub read"); lerr == nil {
				target, found = matchAlbumForDelete(albums, hub, sourceID, entityKey, itemKey, "")
				if !found && strings.TrimSpace(sourceID) == "" && len(snapshot) == 0 {
					return true, nil
				}
			}
			if !found && len(snapshot) > 0 {
				var snap albumDeleteSnapshot
				if json.Unmarshal(snapshot, &snap) == nil && snap.Album.Name != "" {
					target = snap.Album
					found = true
				}
			}
			if !found && sourceID != "" {
				target = Album{Name: sourceID, Sources: []AlbumSource{{Service: hub, ID: sourceID}}}
				found = true
			}
			if !found {
				return true, nil
			}
			res, err := dp.UnsaveAlbums(ctx, []Album{target})
			if err != nil {
				return false, err
			}
			if res.Removed == 0 && res.AlreadyGone == 0 && len(res.Skipped) > 0 {
				return false, fmt.Errorf("cannot unsave album on canonical home: %s", res.Skipped[0].Reason)
			}
			return res.AlreadyGone > 0 && res.Removed == 0, nil
		},
		DeleteOnMember: func(ctx context.Context, input DeleteMemberInput) (DeleteMemberResult, error) {
			dp, err := OpFor[AlbumDeleteProvider](h, input.Member, "unsave target")
			if err != nil {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "unsave_album",
					SkippedReason: "unsaving albums on replicas is not supported by this member",
				}, nil
			}
			albums, _, lerr := savedAlbumsForWithTrunc(ctx, h, input.Member, "unsave member check")
			if lerr != nil {
				return DeleteMemberResult{}, lerr
			}
			target, found := matchAlbumForDelete(albums, input.Member, input.ExternalID, input.EntityKey, input.ItemKey, input.Subject)
			if !found {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberUnsaved,
					Mode:        "unsave_album",
					AlreadyGone: true,
				}, nil
			}
			if input.DryRun {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberUnsaved,
					Mode:        "unsave_album",
					WouldDelete: true,
				}, nil
			}
			res, err := dp.UnsaveAlbums(ctx, []Album{target})
			if err != nil {
				return DeleteMemberResult{}, err
			}
			if res.Removed == 0 && res.AlreadyGone == 0 && len(res.Skipped) > 0 {
				reason := res.Skipped[0].Reason
				if reason == "" {
					reason = "album could not be unsaved on this member"
				}
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "unsave_album",
					SkippedReason: reason,
				}, nil
			}
			return DeleteMemberResult{
				Status:      shared.TombstoneMemberUnsaved,
				Mode:        "unsave_album",
				AlreadyGone: res.AlreadyGone > 0 && res.Removed == 0,
			}, nil
		},
		RestoreOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, subject, fromService string, snapshot json.RawMessage) ([]ItemStamp, error) {
			dst, err := OpFor[AlbumWriteProvider](h, hub, "restore hub")
			if err != nil {
				return nil, err
			}
			var snap albumDeleteSnapshot
			hasSnap := false
			if len(snapshot) > 0 {
				if json.Unmarshal(snapshot, &snap) == nil && snap.Album.Name != "" {
					hasSnap = true
					if subject == "" {
						subject = snap.Album.Name
					}
				}
			}
			// Check if already present on hub first to avoid duplicates (issue #369).
			if fromService == "" {
				if albums, _, lerr := savedAlbumsForWithTrunc(ctx, h, hub, "restore check"); lerr == nil {
					if a, ok := matchAlbumForDelete(albums, hub, sourceID, entityKey, itemKey, subject); ok {
						return []ItemStamp{{
							EntityName: AlbumIdentityKey(a),
							Service:    hub,
							ExternalID: sourceID,
							Name:       a.Name,
						}}, nil
					}
					if hasSnap {
						for _, existing := range albums {
							if AlbumsMatch(existing, snap.Album) {
								return []ItemStamp{{
									EntityName: AlbumIdentityKey(existing),
									Service:    hub,
									ExternalID: sourceID,
									Name:       existing.Name,
								}}, nil
							}
						}
					}
				}
			}
			var target Album
			found := false
			if fromService != "" {
				albums, lerr := savedAlbumsFor(ctx, h, fromService, "restore source")
				if lerr != nil {
					return nil, lerr
				}
				target, found = matchAlbumForDelete(albums, fromService, sourceID, entityKey, itemKey, subject)
				if !found {
					return nil, fmt.Errorf("saved album not found on %s", fromService)
				}
			} else if hasSnap {
				target = snap.Album
				found = true
			}
			if !found {
				return nil, fmt.Errorf("no album snapshot or surviving copy available to restore")
			}
			target.Sources = nil
			res, err := dst.SaveAlbums(ctx, []Album{target})
			if err != nil {
				return nil, err
			}
			var stamps []ItemStamp
			for _, rec := range res.Placed {
				stamps = append(stamps, ItemStamp{
					EntityName: rec.StampName(),
					Service:    hub,
					ExternalID: rec.ExternalID,
					Name:       rec.Name,
					ETag:       rec.ETag,
				})
			}
			return stamps, nil
		},
	}
}

func matchAlbumForDelete(albums []Album, service, sourceID, entityKey, itemKey, subject string) (Album, bool) {
	wantKey := itemKey
	if wantKey == "" {
		wantKey = itemKeyFromEntityKey(entityKey, "albums")
	}
	for _, a := range albums {
		if sourceID != "" {
			for _, src := range a.Sources {
				if src.Service == service && src.ID == sourceID {
					return a, true
				}
			}
		}
		if entityKey != "" {
			if k, _ := AlbumMatchKey(a); k != "" && (ItemEntityKey("albums", k) == entityKey || "albums:"+k == entityKey) {
				return a, true
			}
			if AlbumEntityID(a) != "" && (ItemEntityKey("albums", AlbumEntityID(a)) == entityKey ||
				ItemEntityKey("albums", AlbumIdentityKey(a)) == entityKey) {
				return a, true
			}
			if ItemEntityKey("albums", a.Name) == entityKey {
				return a, true
			}
		}
		if wantKey != "" && (a.Name == wantKey || AlbumIdentityKey(a) == wantKey || AlbumEntityID(a) == wantKey) {
			return a, true
		}
		if subject != "" && NormalizeIdentityKey(a.Name) == NormalizeIdentityKey(subject) {
			return a, true
		}
	}
	return Album{}, false
}

// savedAlbumsFor reads one service's full saved-album list.
func savedAlbumsFor(ctx context.Context, h Host, service, what string) ([]Album, error) {
	albums, _, err := savedAlbumsForWithTrunc(ctx, h, service, what)
	return albums, err
}

// savedAlbumsForWithTrunc reads one service's saved-album list and preserves
// the upstream truncated flag (issue #369).
func savedAlbumsForWithTrunc(ctx context.Context, h Host, service, what string) ([]Album, bool, error) {
	src, err := OpFor[AlbumProvider](h, service, what)
	if err != nil {
		return nil, false, err
	}
	return src.ListUserSavedAlbums(ctx)
}

// RecentActivity inspects saved albums modified or synced inside [since, until].
func (k *albumsKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[Album, AlbumProvider](
		ctx, k.h, k.provides,
		func(p AlbumProvider) func(context.Context) ([]Album, bool, error) {
			return p.ListUserSavedAlbums
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed
	maxSamples := opts.MaxSamples
	for _, b := range batches {
		for _, al := range b.items {
			ts, rawTS, ok := inActivityWindowAny([]string{albumActivityTime(al)}, since, until)
			if !ok {
				continue
			}
			_ = ts
			res.Group.ReceivedCount++
			res.Group.TotalCount++
			res.Group.Sources = appendActivitySource(res.Group.Sources, b.serviceName)
			res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
				Label:  cleanActivityLabel(al.Name, "Album"),
				Source: b.serviceName,
				At:     rawTS,
				Action: shared.ActivityActionUpdated,
			}, maxSamples)
		}
	}
	if res.Group.TotalCount > 0 {
		res.Group.Summary = fmt.Sprintf("%d album%s saved", res.Group.TotalCount, pluralS(res.Group.TotalCount))
	}
	return res
}

func albumActivityTime(a Album) string {
	for _, s := range a.Sources {
		if ts := ExtraString(s.Extra, "added_at"); ts != "" {
			return ts
		}
	}
	return ""
}
