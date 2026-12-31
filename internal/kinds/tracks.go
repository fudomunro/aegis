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

type tracksKind struct {
	providerKind
	h       Host
	e       *Engine
	resolve func(context.Context, []Track)
	mark    func([]Track, string)
	copies  func([]Track)
}

func newTracksKind(h Host, e *Engine, d Deps) Kind {
	k := &tracksKind{h: h, e: e, resolve: d.ResolveTracks}
	k.mark, k.copies = Stamps(h, "tracks", forEachTrackSource)
	def := *BuiltinKindByID("tracks")
	k.providerKind = providerKind{
		def:          def,
		provides:     providerProvides[LikedTrackProvider],
		writeCapable: providerProvides[LikedTrackWriteProvider],
		converge:     tracksConvergePlan(h),
		routes: []Route{{
			Pattern:     def.Path,
			AppReadable: def.AppReadable,
			Handler:     k.serve,
		}},
	}
	return k
}

func (k *tracksKind) serve(w http.ResponseWriter, r *http.Request) {
	kind := k.def
	Aggregate(k.h, k.e, w, r, Spec[Track]{
		Kind: kind,
		Targets: func(r *http.Request) ([]NamedLister[Track], []string) {
			return Collect[Track, LikedTrackProvider](k.h, r, kind.PermType,
				func(p LikedTrackProvider) func(context.Context) ([]Track, bool, error) {
					return p.ListUserLikedTracks
				})
		},
		ServiceOf: TrackServiceName,
		SortKey:   TrackIdentityKey,
		Merge:     MergeTracksSync,
		Enrich: func(ctx context.Context, tracks []Track) {
			if k.resolve != nil {
				k.resolve(ctx, tracks)
			}
		},
		Encode: func(items []Track, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			pageItems, pr := SlicePage(items, page)
			return TrackList{Tracks: pageItems, LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc)}
		},
		MarkCanonical: k.mark,
		StampCopies:   k.copies,
	})
}

func forEachTrackSource(t *Track, f func(SourceMut)) {
	for i := range t.Sources {
		src := &t.Sources[i]
		f(SourceMut{
			Service:       src.Service,
			ID:            src.ID,
			MarkCanonical: func() { src.Canonical = true },
			SetCopy:       func(info *CopyInfo) { src.Copy = info },
		})
	}
}

// tracksConvergePlan is the tracks kind's converge plan (issue #382):
// create-only saves of the liked/saved list, one cursor page at a time.
// Saving is create-or-update and never un-likes — a member's own likes
// survive untouched.
func tracksConvergePlan(h Host) *ConvergePlan {
	return &ConvergePlan{
		Shape:   ConvergeSaves,
		RowName: "liked/saved tracks",
		TargetReady: func(conn any) bool {
			return providerProvides[LikedTrackPageProvider](conn)
		},
		LoadMember: func(ctx context.Context, member, _ string) (MemberState, error) {
			src, err := OpFor[LikedTrackPageProvider](h, member, "converge target")
			if err != nil {
				return MemberState{}, err
			}
			m := NewTrackMatcher(nil)
			st := MemberState{held: m}
			cursor := ""
			for i := 0; i < shared.LibraryPageCap; i++ {
				page, err := src.ListUserLikedTracksPage(ctx, cursor, 100)
				if err != nil {
					return MemberState{}, err
				}
				for _, t := range page.Tracks {
					m.Add(t)
					st.Count++
				}
				if page.Next == "" {
					return st, nil
				}
				cursor = page.Next
			}
			return st, nil
		},
		ReadSource: func(ctx context.Context, hub, _, cursor string, limit int) (SourcePage, error) {
			src, err := OpFor[LikedTrackPageProvider](h, hub, "converge source")
			if err != nil {
				return SourcePage{}, err
			}
			page, err := src.ListUserLikedTracksPage(ctx, cursor, limit)
			if err != nil {
				return SourcePage{}, err
			}
			return SourcePage{Items: batchOf(page.Tracks), Next: page.Next, HubTotal: page.Total}, nil
		},
		FilterHeld: trackFilterHeld,
		Place: func(ctx context.Context, service, _, _ string, items Batch) (PlaceResult, error) {
			tracks := batchItems[Track](items)
			if len(tracks) == 0 {
				return PlaceResult{}, nil
			}
			dst, err := OpFor[LikedTrackWriteProvider](h, service, "converge target")
			if err != nil {
				return PlaceResult{}, err
			}
			res, err := dst.SaveLikedTracks(ctx, tracks)
			return PlaceResult{Copied: res.Copied, Placed: res.Placed, Skips: res.Skips}, err
		},
		MemberExtras: func(ctx context.Context, hub, member, _, _ string) (int, func(context.Context) error, error) {
			memberTracks, err := likedTracksFor(ctx, h, member, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubTracks, err := likedTracksFor(ctx, h, hub, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			count, adopt := extrasOf(hubTracks, memberTracks, NewTrackMatcher(hubTracks).Has,
				func(ctx context.Context, extras []Track) error {
					dst, err := OpFor[LikedTrackWriteProvider](h, hub, "conflict target")
					if err != nil {
						return err
					}
					_, err = dst.SaveLikedTracks(ctx, extras)
					return err
				})
			return count, adopt, nil
		},
		DeleteOps: tracksDeleteOps(h),
	}
}

type trackDeleteSnapshot struct {
	Track Track `json:"track"`
}

func tracksDeleteOps(h Host) *DeleteOps {
	return &DeleteOps{
		Semantics: DeleteSemantics{
			Supported:       true,
			Mode:            shared.TombstoneDeleteModeUnsave,
			SupportedModes:  []string{shared.TombstoneDeleteModeUnsave},
			ItemLevelOnly:   true,
			DivergenceGuard: true,
			Note:            "Unlikes only the previously synced track on replicas that support unlike; member-only likes are never touched.",
		},
		ListHubKeys: func(ctx context.Context, hub string) (map[string]bool, bool, error) {
			tracks, truncated, err := likedTracksForWithTrunc(ctx, h, hub, "delete detect")
			if err != nil {
				return nil, false, err
			}
			keys := make(map[string]bool, len(tracks)*3)
			for _, t := range tracks {
				if id := TrackEntityID(t); id != "" {
					if k, _ := TrackMatchKey(t); k != "" {
						keys[ItemEntityKey("tracks", k)] = true
					}
					keys[ItemEntityKey("tracks", "isrc:"+id)] = true
					keys[ItemEntityKey("tracks", id)] = true
				}
				if name := strings.TrimSpace(t.Name); name != "" {
					keys[ItemEntityKey("tracks", name)] = true
				}
			}
			return keys, truncated, nil
		},
		CaptureSnapshot: func(ctx context.Context, service, sourceID, entityKey, itemKey string) (json.RawMessage, string, error) {
			tracks, err := likedTracksFor(ctx, h, service, "delete snapshot")
			if err != nil {
				return nil, "", err
			}
			t, found := matchTrackForDelete(tracks, service, sourceID, entityKey, itemKey, "")
			if !found {
				return nil, "", nil
			}
			snap, err := json.Marshal(trackDeleteSnapshot{Track: t})
			if err != nil {
				return nil, "", err
			}
			return snap, t.Name, nil
		},
		FindSurvivingSource: func(ctx context.Context, member, sourceID, entityKey, itemKey, subject string) (bool, error) {
			tracks, err := likedTracksFor(ctx, h, member, "restore source")
			if err != nil {
				return false, err
			}
			_, found := matchTrackForDelete(tracks, member, sourceID, entityKey, itemKey, subject)
			return found, nil
		},
		DeleteOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, _, _ string, snapshot json.RawMessage) (bool, error) {
			dp, err := OpFor[LikedTrackDeleteProvider](h, hub, "unlike hub")
			if err != nil {
				return false, err
			}
			var target Track
			found := false
			if tracks, lerr := likedTracksFor(ctx, h, hub, "unlike hub read"); lerr == nil {
				target, found = matchTrackForDelete(tracks, hub, sourceID, entityKey, itemKey, "")
				if !found && strings.TrimSpace(sourceID) == "" && len(snapshot) == 0 {
					return true, nil
				}
			}
			if !found && len(snapshot) > 0 {
				var snap trackDeleteSnapshot
				if json.Unmarshal(snapshot, &snap) == nil && snap.Track.Name != "" {
					target = snap.Track
					found = true
				}
			}
			if !found && sourceID != "" {
				target = Track{Name: sourceID, Sources: []TrackSource{{Service: hub, ID: sourceID}}}
				found = true
			}
			if !found {
				return true, nil
			}
			res, err := dp.UnlikeTracks(ctx, []Track{target})
			if err != nil {
				return false, err
			}
			if res.Removed == 0 && res.AlreadyGone == 0 && len(res.Skipped) > 0 {
				return false, fmt.Errorf("cannot unlike track on canonical home: %s", res.Skipped[0].Reason)
			}
			return res.AlreadyGone > 0 && res.Removed == 0, nil
		},
		DeleteOnMember: func(ctx context.Context, input DeleteMemberInput) (DeleteMemberResult, error) {
			dp, err := OpFor[LikedTrackDeleteProvider](h, input.Member, "unlike target")
			if err != nil {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "unlike_track",
					SkippedReason: "unlike on replicas is not supported by this member",
				}, nil
			}
			tracks, _, lerr := likedTracksForWithTrunc(ctx, h, input.Member, "unlike member check")
			if lerr != nil {
				return DeleteMemberResult{}, lerr
			}
			target, found := matchTrackForDelete(tracks, input.Member, input.ExternalID, input.EntityKey, input.ItemKey, input.Subject)
			if !found {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberUnsaved,
					Mode:        "unlike_track",
					AlreadyGone: true,
				}, nil
			}
			if input.DryRun {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberUnsaved,
					Mode:        "unlike_track",
					WouldDelete: true,
				}, nil
			}
			res, err := dp.UnlikeTracks(ctx, []Track{target})
			if err != nil {
				return DeleteMemberResult{}, err
			}
			if res.Removed == 0 && res.AlreadyGone == 0 && len(res.Skipped) > 0 {
				reason := res.Skipped[0].Reason
				if reason == "" {
					reason = "track could not be unliked on this member"
				}
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "unlike_track",
					SkippedReason: reason,
				}, nil
			}
			return DeleteMemberResult{
				Status:      shared.TombstoneMemberUnsaved,
				Mode:        "unlike_track",
				AlreadyGone: res.AlreadyGone > 0 && res.Removed == 0,
			}, nil
		},
		RestoreOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, subject, fromService string, snapshot json.RawMessage) ([]ItemStamp, error) {
			dst, err := OpFor[LikedTrackWriteProvider](h, hub, "restore hub")
			if err != nil {
				return nil, err
			}
			var snap trackDeleteSnapshot
			hasSnap := false
			if len(snapshot) > 0 {
				if json.Unmarshal(snapshot, &snap) == nil && snap.Track.Name != "" {
					hasSnap = true
					if subject == "" {
						subject = snap.Track.Name
					}
				}
			}
			// Check if already present on hub first to avoid duplicates (issue #369).
			if fromService == "" {
				if tracks, _, lerr := likedTracksForWithTrunc(ctx, h, hub, "restore check"); lerr == nil {
					if t, ok := matchTrackForDelete(tracks, hub, sourceID, entityKey, itemKey, subject); ok {
						stampName := TrackIdentityKey(t)
						if k, _ := TrackMatchKey(t); k != "" {
							stampName = k
						}
						return []ItemStamp{{
							EntityName: stampName,
							Service:    hub,
							ExternalID: sourceID,
							Name:       t.Name,
						}}, nil
					}
					if hasSnap {
						for _, existing := range tracks {
							if TracksMatch(existing, snap.Track) {
								stampName := TrackIdentityKey(existing)
								if k, _ := TrackMatchKey(existing); k != "" {
									stampName = k
								}
								return []ItemStamp{{
									EntityName: stampName,
									Service:    hub,
									ExternalID: sourceID,
									Name:       existing.Name,
								}}, nil
							}
						}
					}
				}
			}
			var target Track
			found := false
			if fromService != "" {
				tracks, lerr := likedTracksFor(ctx, h, fromService, "restore source")
				if lerr != nil {
					return nil, lerr
				}
				target, found = matchTrackForDelete(tracks, fromService, sourceID, entityKey, itemKey, subject)
				if !found {
					return nil, fmt.Errorf("liked track not found on %s", fromService)
				}
			} else if hasSnap {
				target = snap.Track
				found = true
			}
			if !found {
				return nil, fmt.Errorf("no track snapshot or surviving copy available to restore")
			}
			target.Sources = nil
			res, err := dst.SaveLikedTracks(ctx, []Track{target})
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

func matchTrackForDelete(tracks []Track, service, sourceID, entityKey, itemKey, subject string) (Track, bool) {
	wantKey := itemKey
	if wantKey == "" {
		wantKey = itemKeyFromEntityKey(entityKey, "tracks")
	}
	for _, t := range tracks {
		if sourceID != "" && trackRefID(t, service) == sourceID {
			return t, true
		}
		if entityKey != "" {
			if k, _ := TrackMatchKey(t); k != "" && (ItemEntityKey("tracks", k) == entityKey || "tracks:"+k == entityKey) {
				return t, true
			}
			if TrackEntityID(t) != "" && (ItemEntityKey("tracks", "isrc:"+TrackEntityID(t)) == entityKey ||
				ItemEntityKey("tracks", TrackEntityID(t)) == entityKey) {
				return t, true
			}
			if ItemEntityKey("tracks", t.Name) == entityKey || ItemEntityKey("tracks", TrackIdentityKey(t)) == entityKey {
				return t, true
			}
		}
		if wantKey != "" && (t.Name == wantKey || TrackIdentityKey(t) == wantKey || TrackEntityID(t) == wantKey) {
			return t, true
		}
		if subject != "" && NormalizeIdentityKey(t.Name) == NormalizeIdentityKey(subject) {
			return t, true
		}
	}
	return Track{}, false
}

// trackFilterHeld drops the tracks a member state already holds (the
// identity ladder of issue #366) — shared by the tracks and playlists
// plans. A member state with no matcher holds nothing (first placement).
func trackFilterHeld(state MemberState, items Batch) (Batch, int) {
	m, _ := state.held.(*TrackMatcher)
	if m == nil {
		return items, 0
	}
	return filterHeld(items, m.Has)
}

// likedTracksFor pages one service's full liked/saved list.
func likedTracksFor(ctx context.Context, h Host, service, what string) ([]Track, error) {
	tracks, _, err := likedTracksForWithTrunc(ctx, h, service, what)
	return tracks, err
}

// likedTracksForWithTrunc pages one service's liked/saved list and reports
// whether the page cap was reached with more pages remaining (issue #369).
func likedTracksForWithTrunc(ctx context.Context, h Host, service, what string) ([]Track, bool, error) {
	src, err := OpFor[LikedTrackPageProvider](h, service, what)
	if err != nil {
		return nil, false, err
	}
	var out []Track
	cursor := ""
	truncated := false
	for i := 0; i < shared.LibraryPageCap; i++ {
		page, err := src.ListUserLikedTracksPage(ctx, cursor, 100)
		if err != nil {
			return nil, false, err
		}
		out = append(out, page.Tracks...)
		if page.Next == "" {
			return out, false, nil
		}
		cursor = page.Next
		truncated = true
	}
	return out, truncated, nil
}

// RecentActivity inspects tracks modified or synced inside [since, until].
func (k *tracksKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[Track, LikedTrackProvider](
		ctx, k.h, k.provides,
		func(p LikedTrackProvider) func(context.Context) ([]Track, bool, error) {
			return p.ListUserLikedTracks
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed
	maxSamples := opts.MaxSamples
	for _, b := range batches {
		for _, tr := range b.items {
			ts, rawTS, ok := inActivityWindowAny([]string{trackActivityTime(tr)}, since, until)
			if !ok {
				continue
			}
			_ = ts
			res.Group.ReceivedCount++
			res.Group.TotalCount++
			res.Group.Sources = appendActivitySource(res.Group.Sources, b.serviceName)
			label := tr.Name
			if len(tr.Artists) > 0 && strings.TrimSpace(tr.Artists[0].Name) != "" && strings.TrimSpace(tr.Name) != "" {
				label = tr.Name + " — " + tr.Artists[0].Name
			}
			res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
				Label:  cleanActivityLabel(label, "Track"),
				Source: b.serviceName,
				At:     rawTS,
				Action: shared.ActivityActionUpdated,
			}, maxSamples)
		}
	}
	if res.Group.TotalCount > 0 {
		res.Group.Summary = fmt.Sprintf("%d track%s played or saved", res.Group.TotalCount, pluralS(res.Group.TotalCount))
	}
	return res
}

func trackActivityTime(t Track) string {
	if ts := ExtraString(t.Extra, "played_at"); ts != "" {
		return ts
	}
	for _, s := range t.Sources {
		if s.Copy != nil {
			if s.Copy.AsOf != "" {
				return s.Copy.AsOf
			}
			if s.Copy.CheckedAt != "" {
				return s.Copy.CheckedAt
			}
		}
	}
	return ExtraString(t.Extra, "added_at")
}
