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

type artistsKind struct {
	providerKind
	h       Host
	e       *Engine
	resolve func(context.Context, []Artist)
}

func newArtistsKind(h Host, e *Engine, d Deps) Kind {
	k := &artistsKind{h: h, e: e, resolve: d.ResolveArtists}
	def := *BuiltinKindByID("artists")
	k.providerKind = providerKind{
		def:          def,
		provides:     providerProvides[ArtistProvider],
		writeCapable: providerProvides[ArtistWriteProvider],
		converge:     artistsConvergePlan(h),
		routes: []Route{{
			Pattern:     def.Path,
			AppReadable: def.AppReadable,
			Handler:     k.serve,
		}},
	}
	return k
}

func (k *artistsKind) serve(w http.ResponseWriter, r *http.Request) {
	kind := k.def
	Aggregate(k.h, k.e, w, r, Spec[Artist]{
		Kind: kind,
		Targets: func(r *http.Request) ([]NamedLister[Artist], []string) {
			return Collect[Artist, ArtistProvider](k.h, r, kind.PermType,
				func(p ArtistProvider) func(context.Context) ([]Artist, bool, error) {
					return p.ListUserFollowedArtists
				})
		},
		ServiceOf: ArtistServiceName,
		SortKey:   func(a Artist) string { return NormalizeIdentityKey(a.Name) },
		Merge:     MergeArtistLibrary,
		Enrich: func(ctx context.Context, artists []Artist) {
			if k.resolve != nil {
				k.resolve(ctx, artists)
			}
		},
		Encode: func(items []Artist, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			pageItems, pr := SlicePage(items, page)
			return ArtistList{Artists: pageItems, LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc)}
		},
	})
}

// artistsConvergePlan is the artists kind's converge plan (issue #382):
// create-only saves of the followed-artist collection. Following never
// unfollows — a member's own follows survive untouched.
func artistsConvergePlan(h Host) *ConvergePlan {
	return &ConvergePlan{
		Shape:   ConvergeSaves,
		RowName: "followed artists",
		TargetReady: func(conn any) bool {
			return providerProvides[ArtistProvider](conn)
		},
		LoadMember: func(ctx context.Context, member, _ string) (MemberState, error) {
			src, err := OpFor[ArtistProvider](h, member, "converge target")
			if err != nil {
				return MemberState{}, err
			}
			artists, _, err := src.ListUserFollowedArtists(ctx)
			if err != nil {
				return MemberState{}, err
			}
			return MemberState{Count: len(artists), held: NewArtistMatcher(artists)}, nil
		},
		ReadSource: func(ctx context.Context, hub, _, _ string, _ int) (SourcePage, error) {
			src, err := OpFor[ArtistProvider](h, hub, "converge source")
			if err != nil {
				return SourcePage{}, err
			}
			artists, truncated, err := src.ListUserFollowedArtists(ctx)
			if err != nil {
				return SourcePage{}, err
			}
			return SourcePage{Items: batchOf(artists), HubTotal: len(artists), Truncated: truncated}, nil
		},
		FilterHeld: func(state MemberState, items Batch) (Batch, int) {
			m, _ := state.held.(*ArtistMatcher)
			if m == nil {
				return items, 0
			}
			return filterHeld(items, m.Has)
		},
		Place: func(ctx context.Context, service, _, _ string, items Batch) (PlaceResult, error) {
			artists := batchItems[Artist](items)
			if len(artists) == 0 {
				return PlaceResult{}, nil
			}
			dst, err := OpFor[ArtistWriteProvider](h, service, "converge target")
			if err != nil {
				return PlaceResult{}, err
			}
			res, err := dst.FollowArtists(ctx, artists)
			return PlaceResult{Copied: res.Copied, Placed: res.Placed, Skips: res.Skips}, err
		},
		MemberExtras: func(ctx context.Context, hub, member, _, _ string) (int, func(context.Context) error, error) {
			memberList, err := followedArtistsFor(ctx, h, member, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubList, err := followedArtistsFor(ctx, h, hub, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			count, adopt := extrasOf(hubList, memberList, NewArtistMatcher(hubList).Has,
				func(ctx context.Context, extras []Artist) error {
					dst, err := OpFor[ArtistWriteProvider](h, hub, "conflict target")
					if err != nil {
						return err
					}
					_, err = dst.FollowArtists(ctx, extras)
					return err
				})
			return count, adopt, nil
		},
		DeleteOps: artistsDeleteOps(h),
	}
}

type artistDeleteSnapshot struct {
	Artist Artist `json:"artist"`
}

func artistsDeleteOps(h Host) *DeleteOps {
	return &DeleteOps{
		Semantics: DeleteSemantics{
			Supported:       true,
			Mode:            shared.TombstoneDeleteModeUnsave,
			SupportedModes:  []string{shared.TombstoneDeleteModeUnsave},
			ItemLevelOnly:   true,
			DivergenceGuard: true,
			Note:            "Unfollows only the previously synced artist on replicas that support unfollow; member-only follows survive untouched.",
		},
		ListHubKeys: func(ctx context.Context, hub string) (map[string]bool, bool, error) {
			artists, truncated, err := followedArtistsForWithTrunc(ctx, h, hub, "delete detect")
			if err != nil {
				return nil, false, err
			}
			keys := make(map[string]bool, len(artists)*3)
			for _, a := range artists {
				if id := ArtistEntityID(a); id != "" {
					keys[ItemEntityKey("artists", id)] = true
				}
				if k := artistNameKey(a); k != "" {
					keys[ItemEntityKey("artists", k)] = true
				}
				if name := strings.TrimSpace(a.Name); name != "" {
					keys[ItemEntityKey("artists", name)] = true
				}
			}
			return keys, truncated, nil
		},
		CaptureSnapshot: func(ctx context.Context, service, sourceID, entityKey, itemKey string) (json.RawMessage, string, error) {
			artists, err := followedArtistsFor(ctx, h, service, "delete snapshot")
			if err != nil {
				return nil, "", err
			}
			a, found := matchArtistForDelete(artists, service, sourceID, entityKey, itemKey, "")
			if !found {
				return nil, "", nil
			}
			snap, err := json.Marshal(artistDeleteSnapshot{Artist: a})
			if err != nil {
				return nil, "", err
			}
			return snap, a.Name, nil
		},
		FindSurvivingSource: func(ctx context.Context, member, sourceID, entityKey, itemKey, subject string) (bool, error) {
			artists, err := followedArtistsFor(ctx, h, member, "restore source")
			if err != nil {
				return false, err
			}
			_, found := matchArtistForDelete(artists, member, sourceID, entityKey, itemKey, subject)
			return found, nil
		},
		DeleteOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, _, _ string, snapshot json.RawMessage) (bool, error) {
			dp, err := OpFor[ArtistDeleteProvider](h, hub, "unfollow hub")
			if err != nil {
				return false, err
			}
			var target Artist
			found := false
			if artists, lerr := followedArtistsFor(ctx, h, hub, "unfollow hub read"); lerr == nil {
				target, found = matchArtistForDelete(artists, hub, sourceID, entityKey, itemKey, "")
				if !found && strings.TrimSpace(sourceID) == "" && len(snapshot) == 0 {
					return true, nil
				}
			}
			if !found && len(snapshot) > 0 {
				var snap artistDeleteSnapshot
				if json.Unmarshal(snapshot, &snap) == nil && snap.Artist.Name != "" {
					target = snap.Artist
					found = true
				}
			}
			if !found && sourceID != "" {
				target = Artist{Name: sourceID, Sources: []ArtistSource{{Service: hub, ID: sourceID}}}
				found = true
			}
			if !found {
				return true, nil
			}
			res, err := dp.UnfollowArtists(ctx, []Artist{target})
			if err != nil {
				return false, err
			}
			if res.Removed == 0 && res.AlreadyGone == 0 && len(res.Skipped) > 0 {
				return false, fmt.Errorf("cannot unfollow artist on canonical home: %s", res.Skipped[0].Reason)
			}
			return res.AlreadyGone > 0 && res.Removed == 0, nil
		},
		DeleteOnMember: func(ctx context.Context, input DeleteMemberInput) (DeleteMemberResult, error) {
			dp, err := OpFor[ArtistDeleteProvider](h, input.Member, "unfollow target")
			if err != nil {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "unfollow_artist",
					SkippedReason: "unfollowing artists on replicas is not supported by this member",
				}, nil
			}
			artists, _, lerr := followedArtistsForWithTrunc(ctx, h, input.Member, "unfollow member check")
			if lerr != nil {
				return DeleteMemberResult{}, lerr
			}
			target, found := matchArtistForDelete(artists, input.Member, input.ExternalID, input.EntityKey, input.ItemKey, input.Subject)
			if !found {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberUnsaved,
					Mode:        "unfollow_artist",
					AlreadyGone: true,
				}, nil
			}
			if input.DryRun {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberUnsaved,
					Mode:        "unfollow_artist",
					WouldDelete: true,
				}, nil
			}
			res, err := dp.UnfollowArtists(ctx, []Artist{target})
			if err != nil {
				return DeleteMemberResult{}, err
			}
			if res.Removed == 0 && res.AlreadyGone == 0 && len(res.Skipped) > 0 {
				reason := res.Skipped[0].Reason
				if reason == "" {
					reason = "artist could not be unfollowed on this member"
				}
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "unfollow_artist",
					SkippedReason: reason,
				}, nil
			}
			return DeleteMemberResult{
				Status:      shared.TombstoneMemberUnsaved,
				Mode:        "unfollow_artist",
				AlreadyGone: res.AlreadyGone > 0 && res.Removed == 0,
			}, nil
		},
		RestoreOnHub: func(ctx context.Context, hub, sourceID, entityKey, itemKey, subject, fromService string, snapshot json.RawMessage) ([]ItemStamp, error) {
			dst, err := OpFor[ArtistWriteProvider](h, hub, "restore hub")
			if err != nil {
				return nil, err
			}
			var snap artistDeleteSnapshot
			hasSnap := false
			if len(snapshot) > 0 {
				if json.Unmarshal(snapshot, &snap) == nil && snap.Artist.Name != "" {
					hasSnap = true
					if subject == "" {
						subject = snap.Artist.Name
					}
				}
			}
			// Check if already present on hub first to avoid duplicates (issue #369).
			if fromService == "" {
				if artists, _, lerr := followedArtistsForWithTrunc(ctx, h, hub, "restore check"); lerr == nil {
					if a, ok := matchArtistForDelete(artists, hub, sourceID, entityKey, itemKey, subject); ok {
						return []ItemStamp{{
							EntityName: artistNameKey(a),
							Service:    hub,
							ExternalID: sourceID,
							Name:       a.Name,
						}}, nil
					}
					if hasSnap {
						for _, existing := range artists {
							if ArtistsMatch(existing, snap.Artist) {
								return []ItemStamp{{
									EntityName: artistNameKey(existing),
									Service:    hub,
									ExternalID: sourceID,
									Name:       existing.Name,
								}}, nil
							}
						}
					}
				}
			}
			var target Artist
			found := false
			if fromService != "" {
				artists, lerr := followedArtistsFor(ctx, h, fromService, "restore source")
				if lerr != nil {
					return nil, lerr
				}
				target, found = matchArtistForDelete(artists, fromService, sourceID, entityKey, itemKey, subject)
				if !found {
					return nil, fmt.Errorf("followed artist not found on %s", fromService)
				}
			} else if hasSnap {
				target = snap.Artist
				found = true
			}
			if !found {
				return nil, fmt.Errorf("no artist snapshot or surviving copy available to restore")
			}
			target.Sources = nil
			res, err := dst.FollowArtists(ctx, []Artist{target})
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

func matchArtistForDelete(artists []Artist, service, sourceID, entityKey, itemKey, subject string) (Artist, bool) {
	wantKey := itemKey
	if wantKey == "" {
		wantKey = itemKeyFromEntityKey(entityKey, "artists")
	}
	for _, a := range artists {
		if sourceID != "" {
			for _, src := range a.Sources {
				if src.Service == service && src.ID == sourceID {
					return a, true
				}
			}
		}
		if entityKey != "" {
			if ArtistEntityID(a) != "" && (ItemEntityKey("artists", ArtistEntityID(a)) == entityKey ||
				ItemEntityKey("artists", artistNameKey(a)) == entityKey) {
				return a, true
			}
			if ItemEntityKey("artists", a.Name) == entityKey {
				return a, true
			}
		}
		if wantKey != "" && (a.Name == wantKey || artistNameKey(a) == wantKey || ArtistEntityID(a) == wantKey) {
			return a, true
		}
		if subject != "" && NormalizeIdentityKey(a.Name) == NormalizeIdentityKey(subject) {
			return a, true
		}
	}
	return Artist{}, false
}

// followedArtistsFor reads one service's full followed-artist list.
func followedArtistsFor(ctx context.Context, h Host, service, what string) ([]Artist, error) {
	artists, _, err := followedArtistsForWithTrunc(ctx, h, service, what)
	return artists, err
}

// followedArtistsForWithTrunc reads one service's followed-artist list and
// preserves the upstream truncated flag (issue #369).
func followedArtistsForWithTrunc(ctx context.Context, h Host, service, what string) ([]Artist, bool, error) {
	src, err := OpFor[ArtistProvider](h, service, what)
	if err != nil {
		return nil, false, err
	}
	return src.ListUserFollowedArtists(ctx)
}

// RecentActivity inspects followed artists modified or synced inside [since, until].
func (k *artistsKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[Artist, ArtistProvider](
		ctx, k.h, k.provides,
		func(p ArtistProvider) func(context.Context) ([]Artist, bool, error) {
			return p.ListUserFollowedArtists
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed
	maxSamples := opts.MaxSamples
	for _, b := range batches {
		for _, ar := range b.items {
			_, rawTS, ok := inActivityWindowAny(artistActivityTimes(ar), since, until)
			if !ok {
				continue
			}
			res.Group.ReceivedCount++
			res.Group.TotalCount++
			res.Group.Sources = appendActivitySource(res.Group.Sources, b.serviceName)
			res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
				Label:  cleanActivityLabel(ar.Name, "Artist"),
				Source: b.serviceName,
				At:     rawTS,
				Action: shared.ActivityActionUpdated,
			}, maxSamples)
		}
	}
	if res.Group.TotalCount > 0 {
		res.Group.Summary = fmt.Sprintf("%d artist%s followed", res.Group.TotalCount, pluralS(res.Group.TotalCount))
	}
	return res
}

func artistActivityTimes(_ Artist) []string {
	// ArtistSource carries no extra timestamp field; artist follows are
	// counted from sync operations when a recent change is recorded.
	return nil
}
