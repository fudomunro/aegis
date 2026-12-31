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

// eventsKind owns the calendar-events aggregate and its freebusy view
// (issue #128): two routes over one dataset. Each route is its own grant
// key (issue #348) — the freebusy encode narrows what that route serves.
type eventsKind struct {
	providerKind
	h      Host
	e      *Engine
	mark   func([]CalendarEvent, string)
	copies func([]CalendarEvent)
}

// Grant keys are routes: the library-relative path (issue #348).
const (
	eventsRouteKey   = "events"
	freebusyRouteKey = "freebusy"
)

func newEventsKind(h Host, e *Engine, d Deps) Kind {
	k := &eventsKind{h: h, e: e}
	k.mark, k.copies = Stamps(h, "events", forEachCalendarEventSource)
	def := *BuiltinKindByID("events")
	k.providerKind = providerKind{
		def:          def,
		provides:     providerProvides[CalendarEventProvider],
		writeCapable: providerProvides[CalendarEventWriteProvider],
		converge:     eventsConvergePlan(h, def.ID),
		routes: []Route{
			{Pattern: def.Path, AppReadable: def.AppReadable, Handler: k.serve, GrantKey: eventsRouteKey},
			// Freebusy is the events availability view, not a LibraryKind —
			// declared as an events subroute so its exposure is declaration
			// data (issue #312).
			{Pattern: "/me/freebusy", AppReadable: true, Handler: k.serveFreeBusy, GrantKey: freebusyRouteKey},
		},
	}
	return k
}

// serve returns the user's calendar events from every connected
// calendar-capable service: GET /me/events. The route serves full
// events — availability-only access is the separate freebusy route
// (issue #348).
func (k *eventsKind) serve(w http.ResponseWriter, r *http.Request) {
	kind := k.def
	Aggregate(k.h, k.e, w, r, Spec[CalendarEvent]{
		Kind:     kind,
		GrantKey: eventsRouteKey,
		Targets: func(r *http.Request) ([]NamedLister[CalendarEvent], []string) {
			return eventsProviderTargets(k.h, r, eventsRouteKey)
		},
		ServiceOf: calendarEventServiceName,
		SortKey:   CalendarEventIdentityKey,
		Merge:     MergeCalendarEvents,
		Encode: func(items []CalendarEvent, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			pageItems, pr := SlicePage(items, page)
			return CalendarEventList{Events: pageItems, LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc)}
		},
		MarkCanonical: k.mark,
		StampCopies:   k.copies,
	})
}

// serveFreeBusy returns only busy intervals for scheduling apps:
// GET /me/freebusy (issue #128).
func (k *eventsKind) serveFreeBusy(w http.ResponseWriter, r *http.Request) {
	kind := k.def
	Aggregate(k.h, k.e, w, r, Spec[CalendarEvent]{
		Kind:     kind,
		GrantKey: freebusyRouteKey,
		Targets: func(r *http.Request) ([]NamedLister[CalendarEvent], []string) {
			return eventsProviderTargets(k.h, r, freebusyRouteKey)
		},
		ServiceOf: calendarEventServiceName,
		SortKey:   CalendarEventIdentityKey,
		Merge:     MergeCalendarEvents,
		Encode: func(items []CalendarEvent, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			return freeBusyListFromEvents(items, page, bySvc)
		},
		MarkCanonical: k.mark,
		StampCopies:   k.copies,
		CacheKey:      "library:freebusy",
	})
}

// eventsProviderTargets collects calendar providers for the kind.
func eventsProviderTargets(h Host, r *http.Request, permType string) ([]NamedLister[CalendarEvent], []string) {
	return Collect[CalendarEvent, CalendarEventProvider](h, r, permType,
		func(p CalendarEventProvider) func(context.Context) ([]CalendarEvent, bool, error) {
			return p.ListCalendarEvents
		})
}

// calendarEventServiceName returns the first source service name for
// stable pre-sort.
func calendarEventServiceName(e CalendarEvent) string {
	if len(e.Sources) > 0 {
		return e.Sources[0].ServiceName
	}
	return ""
}

// calendarEventIsBusy reports whether the event should block time on a
// free/busy share. Cancelled events do not occupy the calendar.
func calendarEventIsBusy(e CalendarEvent) bool {
	return !strings.EqualFold(strings.TrimSpace(e.Status), "cancelled")
}

// freeBusyBlockFromEvent converts a neutral event to an availability block.
func freeBusyBlockFromEvent(e CalendarEvent) FreeBusyBlock {
	return FreeBusyBlock{
		StartAt: e.StartAt,
		EndAt:   e.EndAt,
		AllDay:  e.AllDay,
	}
}

// freeBusyListFromEvents builds the share-friendly busy list (issue #128).
// Cancelled events are omitted; overlapping blocks are left as-is so
// callers can see every busy interval the provider reported.
func freeBusyListFromEvents(events []CalendarEvent, page PageRequest, bySvc map[string]LibraryServiceStatus) FreeBusyList {
	busy := make([]FreeBusyBlock, 0, len(events))
	for _, e := range events {
		if !calendarEventIsBusy(e) {
			continue
		}
		busy = append(busy, freeBusyBlockFromEvent(e))
	}
	// Page the busy blocks (not the source events) so cursors walk the
	// scheduling view (issue #185).
	pageItems, pr := SlicePage(busy, page)
	return FreeBusyList{
		Busy:            pageItems,
		LibraryListMeta: MetaForPage(pr, false, AnyServiceTruncated(bySvc), bySvc),
	}
}

func forEachCalendarEventSource(item *CalendarEvent, f func(SourceMut)) {
	for i := range item.Sources {
		src := &item.Sources[i]
		f(SourceMut{
			Service:       src.Service,
			ID:            src.ID,
			MarkCanonical: func() { src.Canonical = true },
			SetCopy:       func(info *CopyInfo) { src.Copy = info },
		})
	}
}

// eventsConvergePlan is the events kind's converge plan (issue #382): the
// etag-entity shape, same as contacts — whole-collection placement with
// If-Match refs and record-conflict resolution across hub and member.
func eventsConvergePlan(h Host, kind string) *ConvergePlan {
	// placeOn places events on one target, applying that target's copy
	// projection first (issue #145): a member that declares the freebusy
	// projection receives busy blocks only.
	placeOn := func(ctx context.Context, service, what string, events []CalendarEvent) (PlaceEntitiesResult, error) {
		dst, err := OpFor[CalendarEventWriteProvider](h, service, what)
		if err != nil {
			return PlaceEntitiesResult{}, err
		}
		if v, ok := h.Service(service); ok && v.SyncProjection(kind) == shared.SyncProjectionFreeBusy {
			events = ProjectCalendarEventsFreeBusy(events)
		}
		return dst.PlaceEvents(ctx, events)
	}
	return &ConvergePlan{
		Shape:   ConvergeEntities,
		RowName: kind,
		// The change feed is the incremental read (issue #145): the
		// engine seeds the cursor from the collection row's watermark.
		DeltaSource: true,
		ReadSource: func(ctx context.Context, hub, _, cursor string, _ int) (SourcePage, error) {
			src, err := OpFor[CalendarEventProvider](h, hub, "converge source")
			if err != nil {
				return SourcePage{}, err
			}
			if dp, ok := src.(CalendarEventDeltaProvider); ok {
				events, next, _, err := dp.ListCalendarEventsDelta(ctx, cursor)
				if err != nil {
					return SourcePage{}, err
				}
				// A change feed is a partial view: the extras check stays
				// with the freshness pass, and the unknown full count is
				// recorded as 0 so count comparisons skip it.
				return SourcePage{Items: batchOf(events), SourceMark: next, Truncated: true, Delta: true}, nil
			}
			events, truncated, err := src.ListCalendarEvents(ctx)
			if err != nil {
				return SourcePage{}, err
			}
			return SourcePage{Items: batchOf(events), HubTotal: len(events), Truncated: truncated}, nil
		},
		AttachRefs: func(items Batch, member string, refs map[string]ItemRef) Batch {
			events := batchItems[CalendarEvent](items)
			out := make([]CalendarEvent, len(events))
			copy(out, events)
			for i := range out {
				ref, ok := itemRefFor(refs, kind, EventItemKey(out[i]), out[i].Title)
				if !ok {
					continue
				}
				out[i].Sources = upsertEventRef(out[i].Sources, member, ref.ExternalID, ref.ETag)
			}
			return batchOf(out)
		},
		Place: func(ctx context.Context, service, _, _ string, items Batch) (PlaceResult, error) {
			res, err := placeOn(ctx, service, "converge target", batchItems[CalendarEvent](items))
			if err != nil {
				return PlaceResult{}, err
			}
			return PlaceResult{
				Copied:    res.Copied,
				Placed:    res.Placed,
				Skips:     res.Skips,
				Conflicts: res.Conflicts,
			}, nil
		},
		MemberExtras: func(ctx context.Context, hub, member, _, _ string) (int, func(context.Context) error, error) {
			memberList, err := eventListFor(ctx, h, member, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubList, err := eventListFor(ctx, h, hub, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubKeys := make(map[string]bool, len(hubList))
			for _, e := range hubList {
				hubKeys[CalendarEventIdentityKey(e)] = true
			}
			var extras []CalendarEvent
			for _, e := range memberList {
				if !hubKeys[CalendarEventIdentityKey(e)] {
					extras = append(extras, e)
				}
			}
			adopt := func(ctx context.Context) error {
				_, err := placeOn(ctx, hub, "conflict target", extras)
				return err
			}
			return len(extras), adopt, nil
		},
		RecordResolve: func(ctx context.Context, hub, member, memberID, subject string, accept bool) ([]ItemStamp, bool, error) {
			memberList, err := eventListFor(ctx, h, member, "conflict source")
			if err != nil {
				return nil, false, err
			}
			memberEV, found := findEventByRef(memberList, member, memberID)
			if !found {
				return nil, false, nil
			}
			hubList, err := eventListFor(ctx, h, hub, "conflict source")
			if err != nil {
				return nil, false, err
			}
			hubEV := findEventByKey(hubList, CalendarEventIdentityKey(memberEV))
			if hubEV.Title == "" {
				hubEV = findEventByName(hubList, subject)
			}
			if accept {
				merged := memberEV
				merged.Sources = upsertEventRef(memberEV.Sources, hub,
					eventRefID(hubEV, hub), eventRefETag(hubEV, hub))
				// Identity survives an accept: the member's content on the
				// hub, the hub's durable id (issue #384) — so the watermark
				// rows keep keying the same event through later retitles.
				if uid := EventICalUID(hubEV); uid != "" && EventICalUID(merged) == "" {
					merged.EntityID = uid
				}
				if _, err := placeOn(ctx, hub, "conflict target", []CalendarEvent{merged}); err != nil {
					return nil, true, err
				}
				return []ItemStamp{{
					EntityName: EventItemKey(merged),
					Service:    member,
					ExternalID: memberID,
					Name:       subject,
					ETag:       eventRefETag(memberEV, member),
				}}, true, nil
			}
			merged := hubEV
			merged.Sources = upsertEventRef(hubEV.Sources, member, memberID, eventRefETag(memberEV, member))
			res, err := placeOn(ctx, member, "conflict target", []CalendarEvent{merged})
			if err != nil {
				return nil, true, err
			}
			return itemStampsFrom(res.Placed, member), true, nil
		},
		Classify: func(ctx context.Context, member string, items Batch) (DryRunReport, error) {
			live, err := eventListFor(ctx, h, member, "dry-run source")
			if err != nil {
				return DryRunReport{}, err
			}
			events := batchItems[CalendarEvent](items)
			want := make([][2]string, len(events))
			for i, ev := range events {
				want[i] = [2]string{eventRefID(ev, member), eventRefETag(ev, member)}
			}
			held := make([][2]string, 0, len(live))
			for _, ev := range live {
				if id := eventRefID(ev, member); id != "" {
					held = append(held, [2]string{id, eventRefETag(ev, member)})
				}
			}
			return ClassifyEntityRefs(want, held), nil
		},
		DeleteOps: eventsDeleteOps(h, kind, placeOn),
	}
}

type eventDeleteSnapshot struct {
	Event    CalendarEvent `json:"event"`
	SourceID string        `json:"source_id,omitempty"`
	ETag     string        `json:"etag,omitempty"`
}

func eventsDeleteOps(h Host, kind string, placeOn func(ctx context.Context, service, what string, events []CalendarEvent) (PlaceEntitiesResult, error)) *DeleteOps {
	return &DeleteOps{
		Semantics: DeleteSemantics{
			Supported:       true,
			Mode:            shared.TombstoneDeleteModeEntity,
			SupportedModes:  []string{shared.TombstoneDeleteModeEntity},
			ItemLevelOnly:   false,
			DivergenceGuard: true,
			Note:            "Deletes the member calendar event with If-Match etag protection; a modified event raises a conflict instead of being deleted.",
		},
		ListHubKeys: func(ctx context.Context, hub string) (map[string]bool, bool, error) {
			list, truncated, err := eventListForWithTrunc(ctx, h, hub, "delete detect")
			if err != nil {
				return nil, false, err
			}
			keys := make(map[string]bool, len(list)*3)
			for _, ev := range list {
				keys[ItemEntityKey(kind, EventItemKey(ev))] = true
				keys[ItemEntityKey(kind, CalendarEventIdentityKey(ev))] = true
				if ev.Title != "" {
					keys[ItemEntityKey(kind, ev.Title)] = true
				}
				if id := eventRefID(ev, hub); id != "" {
					keys[ItemEntityKey(kind, id)] = true
				}
			}
			return keys, truncated, nil
		},
		CaptureSnapshot: func(ctx context.Context, service, sourceID, entityKey, _ string) (json.RawMessage, string, error) {
			list, err := eventListFor(ctx, h, service, "delete snapshot")
			if err != nil {
				return nil, "", err
			}
			ev, found := matchEventForDelete(list, service, sourceID, entityKey, "")
			if !found {
				return nil, "", nil
			}
			snap, err := json.Marshal(eventDeleteSnapshot{
				Event:    ev,
				SourceID: eventRefID(ev, service),
				ETag:     eventRefETag(ev, service),
			})
			if err != nil {
				return nil, "", err
			}
			return snap, ev.Title, nil
		},
		FindSurvivingSource: func(ctx context.Context, member, sourceID, entityKey, _, subject string) (bool, error) {
			list, err := eventListFor(ctx, h, member, "restore source")
			if err != nil {
				return false, err
			}
			_, found := matchEventForDelete(list, member, sourceID, entityKey, subject)
			return found, nil
		},
		DeleteOnHub: func(ctx context.Context, hub, sourceID, entityKey, _, etag, _ string, snapshot json.RawMessage) (bool, error) {
			dp, err := OpFor[CalendarEventDeleteProvider](h, hub, "delete hub")
			if err != nil {
				return false, err
			}
			id, liveETag, calID, name := sourceID, etag, "", ""
			if list, lerr := eventListFor(ctx, h, hub, "delete hub read"); lerr == nil {
				ev, found := matchEventForDelete(list, hub, sourceID, entityKey, "")
				if !found && strings.TrimSpace(sourceID) == "" {
					return true, nil
				}
				if found {
					if rid := eventRefID(ev, hub); rid != "" {
						id = rid
					}
					if re := eventRefETag(ev, hub); re != "" {
						liveETag = re
					}
					calID = eventRefCalendarID(ev, hub)
					name = ev.Title
				}
			}
			if id == "" && len(snapshot) > 0 {
				var snap eventDeleteSnapshot
				if json.Unmarshal(snapshot, &snap) == nil {
					id = snap.SourceID
					if liveETag == "" {
						liveETag = snap.ETag
					}
					calID = eventRefCalendarID(snap.Event, hub)
					if name == "" {
						name = snap.Event.Title
					}
				}
			}
			if id == "" {
				return true, nil
			}
			res, err := dp.DeleteEvents(ctx, []DeleteEntityRef{{ID: id, ETag: liveETag, Name: name, EntityName: itemKeyFromEntityKey(entityKey, kind), CalendarID: calID}})
			if err != nil {
				return false, err
			}
			if len(res.Conflicts) > 0 {
				return false, fmt.Errorf("canonical event changed concurrently: %s", res.Conflicts[0].Reason)
			}
			return res.AlreadyGone > 0 && res.Deleted == 0, nil
		},
		DeleteOnMember: func(ctx context.Context, input DeleteMemberInput) (DeleteMemberResult, error) {
			dp, err := OpFor[CalendarEventDeleteProvider](h, input.Member, "delete target")
			if err != nil {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					SkippedReason: "event deletion is not supported on this member",
				}, nil
			}
			memberID := strings.TrimSpace(input.ExternalID)
			if memberID == "" {
				memberID = strings.TrimSpace(input.MemberID)
			}
			etagGuard := strings.TrimSpace(input.ETag)
			// Clear etag guard up front when Force is set so a failed list read
			// or missing event never sends a stale If-Match header (issue #369).
			if input.Force {
				etagGuard = ""
			}
			subject := strings.TrimSpace(input.Subject)
			itemKey := itemKeyFromEntityKey(input.EntityKey, kind)
			calID := ""

			if list, lerr := eventListFor(ctx, h, input.Member, "delete member check"); lerr != nil {
				if !input.Force {
					return DeleteMemberResult{}, lerr
				}
			} else {
				liveEV, found := matchEventForDelete(list, input.Member, memberID, input.EntityKey, subject)
				if !found && memberID == "" {
					return DeleteMemberResult{
						Status:      shared.TombstoneMemberDeleted,
						Mode:        "delete_event",
						AlreadyGone: true,
					}, nil
				}
				if found {
					if rid := eventRefID(liveEV, input.Member); rid != "" {
						memberID = rid
					}
					liveETag := eventRefETag(liveEV, input.Member)
					calID = eventRefCalendarID(liveEV, input.Member)
					if subject == "" {
						subject = liveEV.Title
					}
					if !input.Force && etagGuard != "" && liveETag != "" && liveETag != etagGuard {
						return DeleteMemberResult{
							Status:         shared.TombstoneMemberConflicted,
							Mode:           "delete_event",
							ConflictField:  "delete",
							ConflictReason: "event changed on this copy since last sync (etag mismatch)",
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
					Mode:        "delete_event",
					AlreadyGone: true,
				}, nil
			}
			if input.DryRun {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberDeleted,
					Mode:        "delete_event",
					WouldDelete: true,
				}, nil
			}
			res, err := dp.DeleteEvents(ctx, []DeleteEntityRef{{
				ID:         memberID,
				ETag:       etagGuard,
				Name:       subject,
				EntityName: itemKey,
				CalendarID: calID,
			}})
			if err != nil {
				return DeleteMemberResult{}, err
			}
			if len(res.Conflicts) > 0 {
				return DeleteMemberResult{
					Status:         shared.TombstoneMemberConflicted,
					Mode:           "delete_event",
					ConflictField:  "delete",
					ConflictReason: res.Conflicts[0].Reason,
					MemberValue:    "changed on this copy (If-Match mismatch)",
					LastValue:      "not deleted",
				}, nil
			}
			if res.AlreadyGone > 0 && res.Deleted == 0 {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberDeleted,
					Mode:        "delete_event",
					AlreadyGone: true,
				}, nil
			}
			if res.Deleted > 0 {
				return DeleteMemberResult{
					Status: shared.TombstoneMemberDeleted,
					Mode:   "delete_event",
				}, nil
			}
			if len(res.Skipped) > 0 {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "delete_event",
					SkippedReason: res.Skipped[0].Reason,
				}, nil
			}
			return DeleteMemberResult{Status: shared.TombstoneMemberDeleted, Mode: "delete_event"}, nil
		},
		RestoreOnHub: func(ctx context.Context, hub, sourceID, entityKey, _, subject, fromService string, snapshot json.RawMessage) ([]ItemStamp, error) {
			var snap eventDeleteSnapshot
			hasSnap := false
			if len(snapshot) > 0 {
				if json.Unmarshal(snapshot, &snap) == nil && (snap.Event.Title != "" || snap.Event.StartAt != "") {
					hasSnap = true
					if subject == "" {
						subject = snap.Event.Title
					}
				}
			}
			if fromService == "" {
				if list, lerr := eventListFor(ctx, h, hub, "restore check"); lerr == nil {
					if ev, found := matchEventForDelete(list, hub, sourceID, entityKey, subject); found {
						return []ItemStamp{{
							EntityName: EventItemKey(ev),
							Service:    hub,
							ExternalID: eventRefID(ev, hub),
							Name:       ev.Title,
							ETag:       eventRefETag(ev, hub),
						}}, nil
					}
					if hasSnap {
						if ev := findEventByKey(list, CalendarEventIdentityKey(snap.Event)); ev.Title != "" {
							return []ItemStamp{{
								EntityName: EventItemKey(ev),
								Service:    hub,
								ExternalID: eventRefID(ev, hub),
								Name:       ev.Title,
								ETag:       eventRefETag(ev, hub),
							}}, nil
						}
						sk := EventItemKey(snap.Event)
						if ev, found := matchEventForDelete(list, hub, "", sk, snap.Event.Title); found {
							return []ItemStamp{{
								EntityName: EventItemKey(ev),
								Service:    hub,
								ExternalID: eventRefID(ev, hub),
								Name:       ev.Title,
								ETag:       eventRefETag(ev, hub),
							}}, nil
						}
					}
				}
			}
			if fromService != "" {
				list, err := eventListFor(ctx, h, fromService, "restore source")
				if err != nil {
					return nil, err
				}
				ev, found := matchEventForDelete(list, fromService, sourceID, entityKey, subject)
				if !found {
					return nil, fmt.Errorf("event not found on %s", fromService)
				}
				if hubList, lerr := eventListFor(ctx, h, hub, "restore check"); lerr == nil {
					if existing := findEventByKey(hubList, CalendarEventIdentityKey(ev)); existing.Title != "" {
						return []ItemStamp{{
							EntityName: EventItemKey(existing),
							Service:    hub,
							ExternalID: eventRefID(existing, hub),
							Name:       existing.Title,
							ETag:       eventRefETag(existing, hub),
						}}, nil
					}
				}
				clean := ev
				clean.Sources = nil
				if uid := EventICalUID(ev); uid != "" && clean.EntityID == "" {
					clean.EntityID = uid
				}
				res, err := placeOn(ctx, hub, "restore hub", []CalendarEvent{clean})
				if err != nil {
					return nil, err
				}
				return itemStampsFrom(res.Placed, hub), nil
			}
			if hasSnap {
				clean := snap.Event
				clean.Sources = nil
				res, err := placeOn(ctx, hub, "restore hub", []CalendarEvent{clean})
				if err != nil {
					return nil, err
				}
				return itemStampsFrom(res.Placed, hub), nil
			}
			return nil, fmt.Errorf("no event snapshot or surviving copy available to restore")
		},
	}
}

func matchEventForDelete(list []CalendarEvent, service, sourceID, entityKey, subject string) (CalendarEvent, bool) {
	if sourceID != "" {
		if ev, ok := findEventByRef(list, service, sourceID); ok {
			return ev, true
		}
	}
	itemKey := itemKeyFromEntityKey(entityKey, "events")
	for _, ev := range list {
		if entityKey != "" {
			if ItemEntityKey("events", EventItemKey(ev)) == entityKey ||
				ItemEntityKey("events", CalendarEventIdentityKey(ev)) == entityKey ||
				ItemEntityKey("events", ev.Title) == entityKey {
				return ev, true
			}
			if itemKey != "" && (EventItemKey(ev) == itemKey || CalendarEventIdentityKey(ev) == itemKey || ev.Title == itemKey || eventRefID(ev, service) == itemKey) {
				return ev, true
			}
		}
		if subject != "" && ev.Title == subject {
			return ev, true
		}
	}
	return CalendarEvent{}, false
}

func eventRefCalendarID(e CalendarEvent, service string) string {
	for _, src := range e.Sources {
		if src.Service == service {
			return src.CalendarID
		}
	}
	return ""
}

// eventListFor reads one service's full calendar list.
func eventListFor(ctx context.Context, h Host, service, what string) ([]CalendarEvent, error) {
	events, _, err := eventListForWithTrunc(ctx, h, service, what)
	return events, err
}

// eventListForWithTrunc reads one service's calendar list and preserves the
// upstream truncated flag (issue #369).
func eventListForWithTrunc(ctx context.Context, h Host, service, what string) ([]CalendarEvent, bool, error) {
	src, err := OpFor[CalendarEventProvider](h, service, what)
	if err != nil {
		return nil, false, err
	}
	return src.ListCalendarEvents(ctx)
}

// upsertEventRef patches an event's source for service with id+etag,
// replacing any previous entry for that service.
func upsertEventRef(srcs []CalendarEventSource, service, id, etag string) []CalendarEventSource {
	out := make([]CalendarEventSource, 0, len(srcs)+1)
	replaced := false
	for _, src := range srcs {
		if src.Service == service {
			if !replaced {
				src.ID = id
				src.Extra = withETag(src.Extra, etag)
				out = append(out, src)
				replaced = true
			}
			continue
		}
		out = append(out, src)
	}
	if !replaced {
		out = append(out, CalendarEventSource{Service: service, ID: id, Extra: withETag(nil, etag)})
	}
	return out
}

// findEventByRef finds the event a member copy row points at.
func findEventByRef(list []CalendarEvent, service, externalID string) (CalendarEvent, bool) {
	for _, e := range list {
		for _, src := range e.Sources {
			if src.Service == service && src.ID == externalID {
				return e, true
			}
		}
	}
	return CalendarEvent{}, false
}

// findEventByKey finds the event with the given identity key.
func findEventByKey(list []CalendarEvent, key string) CalendarEvent {
	if key == "" {
		return CalendarEvent{}
	}
	for _, e := range list {
		if CalendarEventIdentityKey(e) == key {
			return e
		}
	}
	return CalendarEvent{}
}

// findEventByName finds the event with the given title.
func findEventByName(list []CalendarEvent, title string) CalendarEvent {
	for _, e := range list {
		if e.Title == title {
			return e
		}
	}
	return CalendarEvent{}
}

// eventRefID reads an event's service-local id for one service.
func eventRefID(e CalendarEvent, service string) string {
	for _, src := range e.Sources {
		if src.Service == service {
			return src.ID
		}
	}
	return ""
}

// eventRefETag reads an event's etag watermark for one service.
func eventRefETag(e CalendarEvent, service string) string {
	for _, src := range e.Sources {
		if src.Service == service {
			return ExtraString(src.Extra, "etag")
		}
	}
	return ""
}

// RecentActivity inspects calendar events created, updated, or occurring inside [since, until].
func (k *eventsKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[CalendarEvent, CalendarEventProvider](
		ctx, k.h, k.provides,
		func(p CalendarEventProvider) func(context.Context) ([]CalendarEvent, bool, error) {
			return p.ListCalendarEvents
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed
	maxSamples := opts.MaxSamples
	var changedCount, scheduledCount int
	for _, b := range batches {
		for _, ev := range b.items {
			if !calendarEventIsBusy(ev) {
				continue
			}
			action := shared.ActivityActionUpdated
			authored := false
			var rawTS string
			if _, ts, ok := inActivityWindowAny(eventCreatedTimes(ev), since, until); ok {
				action = shared.ActivityActionCreated
				authored = true
				rawTS = ts
				changedCount++
			} else if _, ts, ok := inActivityWindowAny(eventUpdatedTimes(ev), since, until); ok {
				action = shared.ActivityActionUpdated
				authored = true
				rawTS = ts
				changedCount++
			} else if t, ok := inActivityWindow(ev.StartAt, since, until); ok {
				action = shared.ActivityActionUpdated
				rawTS = strings.TrimSpace(ev.StartAt)
				_ = t
				scheduledCount++
			} else {
				continue
			}
			res.Group.TotalCount++
			if authored {
				res.Group.AuthoredCount++
			} else {
				res.Group.UpdatedCount++
			}
			res.Group.Sources = appendActivitySource(res.Group.Sources, b.serviceName)
			res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
				Label:    cleanActivityLabel(ev.Title, "Calendar event"),
				Source:   b.serviceName,
				At:       rawTS,
				Authored: authored,
				Action:   action,
			}, maxSamples)
		}
	}
	if res.Group.TotalCount > 0 {
		if changedCount > 0 && scheduledCount > 0 {
			res.Group.Summary = fmt.Sprintf("%d calendar event%s added/updated and scheduled", res.Group.TotalCount, pluralS(res.Group.TotalCount))
		} else if changedCount > 0 {
			res.Group.Summary = fmt.Sprintf("%d calendar event%s added or updated", changedCount, pluralS(changedCount))
		} else {
			res.Group.Summary = fmt.Sprintf("%d calendar event%s today", scheduledCount, pluralS(scheduledCount))
		}
	}
	return res
}

func eventCreatedTimes(ev CalendarEvent) []string {
	var out []string
	if ts := ExtraString(ev.Extra, "created"); ts != "" {
		out = append(out, ts)
	}
	if ts := ExtraString(ev.Extra, "created_at"); ts != "" {
		out = append(out, ts)
	}
	for _, s := range ev.Sources {
		if ts := ExtraString(s.Extra, "created"); ts != "" {
			out = append(out, ts)
		}
		if ts := ExtraString(s.Extra, "created_at"); ts != "" {
			out = append(out, ts)
		}
	}
	return out
}

func eventUpdatedTimes(ev CalendarEvent) []string {
	var out []string
	if ts := ExtraString(ev.Extra, "updated"); ts != "" {
		out = append(out, ts)
	}
	if ts := ExtraString(ev.Extra, "updated_at"); ts != "" {
		out = append(out, ts)
	}
	for _, s := range ev.Sources {
		if ts := ExtraString(s.Extra, "updated"); ts != "" {
			out = append(out, ts)
		}
		if ts := ExtraString(s.Extra, "updated_at"); ts != "" {
			out = append(out, ts)
		}
		if s.Copy != nil {
			if s.Copy.AsOf != "" {
				out = append(out, s.Copy.AsOf)
			}
			if s.Copy.CheckedAt != "" {
				out = append(out, s.Copy.CheckedAt)
			}
		}
	}
	return out
}
