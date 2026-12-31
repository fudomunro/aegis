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

type contactsKind struct {
	providerKind
	h      Host
	e      *Engine
	mark   func([]Contact, string)
	copies func([]Contact)
}

func newContactsKind(h Host, e *Engine, d Deps) Kind {
	k := &contactsKind{h: h, e: e}
	k.mark, k.copies = Stamps(h, "contacts", forEachContactSource)
	def := *BuiltinKindByID("contacts")
	k.providerKind = providerKind{
		def:          def,
		provides:     providerProvides[ContactProvider],
		writeCapable: providerProvides[ContactWriteProvider],
		converge:     contactsConvergePlan(h, def.ID),
		routes: []Route{{
			Pattern:     def.Path,
			AppReadable: def.AppReadable,
			Handler:     k.serve,
		}},
	}
	return k
}

func (k *contactsKind) serve(w http.ResponseWriter, r *http.Request) {
	kind := k.def
	Aggregate(k.h, k.e, w, r, Spec[Contact]{
		Kind: kind,
		Targets: func(r *http.Request) ([]NamedLister[Contact], []string) {
			return Collect[Contact, ContactProvider](k.h, r, kind.PermType,
				func(p ContactProvider) func(context.Context) ([]Contact, bool, error) {
					return p.ListUserContacts
				})
		},
		ServiceOf: contactServiceName,
		SortKey:   PrimaryContactKey,
		Merge:     MergeContacts,
		Encode: func(items []Contact, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			pageItems, pr := SlicePage(items, page)
			return ContactList{Contacts: pageItems, LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc)}
		},
		MarkCanonical: k.mark,
		StampCopies:   k.copies,
	})
}

func contactServiceName(c Contact) string {
	if len(c.Sources) > 0 {
		return c.Sources[0].ServiceName
	}
	return ""
}

func forEachContactSource(item *Contact, f func(SourceMut)) {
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

// contactsConvergePlan is the contacts kind's converge plan (issue #382):
// the etag-entity shape — the whole collection is placed per member, with
// the member's known ref+etag attached so placement takes its If-Match
// update path, and record conflicts resolved across hub and member.
func contactsConvergePlan(h Host, kind string) *ConvergePlan {
	return &ConvergePlan{
		Shape:   ConvergeEntities,
		RowName: kind,
		// The change feed is the incremental read (issue #145): the
		// engine seeds the cursor from the collection row's watermark.
		DeltaSource: true,
		ReadSource: func(ctx context.Context, hub, _, cursor string, _ int) (SourcePage, error) {
			src, err := OpFor[ContactProvider](h, hub, "converge source")
			if err != nil {
				return SourcePage{}, err
			}
			if dp, ok := src.(ContactDeltaProvider); ok {
				contacts, next, _, err := dp.ListUserContactsDelta(ctx, cursor)
				if err != nil {
					return SourcePage{}, err
				}
				// A change feed is a partial view: the extras check stays
				// with the freshness pass, and the unknown full count is
				// recorded as 0 so count comparisons skip it.
				return SourcePage{Items: batchOf(contacts), SourceMark: next, Truncated: true, Delta: true}, nil
			}
			contacts, truncated, err := src.ListUserContacts(ctx)
			if err != nil {
				return SourcePage{}, err
			}
			return SourcePage{Items: batchOf(contacts), HubTotal: len(contacts), Truncated: truncated}, nil
		},
		AttachRefs: func(items Batch, member string, refs map[string]ItemRef) Batch {
			contacts := batchItems[Contact](items)
			out := make([]Contact, len(contacts))
			copy(out, contacts)
			for i := range out {
				ref, ok := itemRefFor(refs, kind, ContactItemKey(out[i]), contactDisplayName(out[i]))
				if !ok {
					continue
				}
				out[i].Sources = upsertContactRef(out[i].Sources, member, ref.ExternalID, ref.ETag)
			}
			return batchOf(out)
		},
		Place: func(ctx context.Context, service, _, _ string, items Batch) (PlaceResult, error) {
			dst, err := OpFor[ContactWriteProvider](h, service, "converge target")
			if err != nil {
				return PlaceResult{}, err
			}
			res, err := dst.PlaceContacts(ctx, batchItems[Contact](items))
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
			memberList, err := contactListFor(ctx, h, member, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			hubList, err := contactListFor(ctx, h, hub, "conflict source")
			if err != nil {
				return 0, nil, err
			}
			held := NewContactMatcher(hubList)
			var extras []Contact
			for _, c := range memberList {
				if !held.Has(c) {
					extras = append(extras, c)
				}
			}
			adopt := func(ctx context.Context) error {
				dst, err := OpFor[ContactWriteProvider](h, hub, "conflict target")
				if err != nil {
					return err
				}
				_, err = dst.PlaceContacts(ctx, extras)
				return err
			}
			return len(extras), adopt, nil
		},
		RecordResolve: func(ctx context.Context, hub, member, memberID, subject string, accept bool) ([]ItemStamp, bool, error) {
			memberList, err := contactListFor(ctx, h, member, "conflict source")
			if err != nil {
				return nil, false, err
			}
			memberCT, found := findContactByRef(memberList, member, memberID)
			if !found {
				return nil, false, nil
			}
			hubList, err := contactListFor(ctx, h, hub, "conflict source")
			if err != nil {
				return nil, false, err
			}
			hubCT := findContactMatch(hubList, memberCT)
			if contactDisplayName(hubCT) == "" {
				// The edit may have changed the identity key itself — the
				// watermark rows key on the identity/display name, so fall
				// back to the subject the conflict was raised under.
				hubCT = findContactByName(hubList, subject)
			}
			if accept {
				dst, err := OpFor[ContactWriteProvider](h, hub, "conflict target")
				if err != nil {
					return nil, true, err
				}
				merged := memberCT
				merged.Sources = upsertContactRef(memberCT.Sources, hub,
					contactRefID(hubCT, hub), contactRefETag(hubCT, hub))
				// Identity survives an accept: the member's content on the
				// hub, the hub's durable id (issue #384) — so the watermark
				// rows keep keying the same card through later renames.
				if uid := ContactUID(hubCT); uid != "" && ContactUID(merged) == "" {
					if merged.Extra == nil {
						merged.Extra = map[string]any{}
					}
					merged.Extra["uid"] = uid
				}
				if _, err := dst.PlaceContacts(ctx, []Contact{merged}); err != nil {
					return nil, true, err
				}
				// The member itself is unchanged: its watermark is refreshed
				// to the live etag so the next converge updates instead of
				// conflicting again.
				return []ItemStamp{{
					EntityName: ContactItemKey(merged),
					Service:    member,
					ExternalID: memberID,
					Name:       subject,
					ETag:       contactRefETag(memberCT, member),
				}}, true, nil
			}
			dst, err := OpFor[ContactWriteProvider](h, member, "conflict target")
			if err != nil {
				return nil, true, err
			}
			merged := hubCT
			merged.Sources = upsertContactRef(hubCT.Sources, member, memberID, contactRefETag(memberCT, member))
			res, err := dst.PlaceContacts(ctx, []Contact{merged})
			if err != nil {
				return nil, true, err
			}
			return itemStampsFrom(res.Placed, member), true, nil
		},
		Classify: func(ctx context.Context, member string, items Batch) (DryRunReport, error) {
			live, err := contactListFor(ctx, h, member, "dry-run source")
			if err != nil {
				return DryRunReport{}, err
			}
			contacts := batchItems[Contact](items)
			want := make([][2]string, len(contacts))
			for i, ct := range contacts {
				want[i] = [2]string{contactRefID(ct, member), contactRefETag(ct, member)}
			}
			held := make([][2]string, 0, len(live))
			for _, ct := range live {
				if id := contactRefID(ct, member); id != "" {
					held = append(held, [2]string{id, contactRefETag(ct, member)})
				}
			}
			return ClassifyEntityRefs(want, held), nil
		},
		DeleteOps: contactsDeleteOps(h, kind),
	}
}

type contactDeleteSnapshot struct {
	Contact  Contact `json:"contact"`
	SourceID string  `json:"source_id,omitempty"`
	ETag     string  `json:"etag,omitempty"`
}

func contactsDeleteOps(h Host, kind string) *DeleteOps {
	return &DeleteOps{
		Semantics: DeleteSemantics{
			Supported:       true,
			Mode:            shared.TombstoneDeleteModeEntity,
			SupportedModes:  []string{shared.TombstoneDeleteModeEntity},
			ItemLevelOnly:   false,
			DivergenceGuard: true,
			Note:            "Deletes the member contact with If-Match etag protection; a modified contact raises a conflict instead of being deleted.",
		},
		ListHubKeys: func(ctx context.Context, hub string) (map[string]bool, bool, error) {
			list, truncated, err := contactListForWithTrunc(ctx, h, hub, "delete detect")
			if err != nil {
				return nil, false, err
			}
			keys := make(map[string]bool, len(list)*3)
			for _, ct := range list {
				keys[ItemEntityKey(kind, ContactItemKey(ct))] = true
				if name := contactDisplayName(ct); name != "" {
					keys[ItemEntityKey(kind, name)] = true
				}
				if uid := ContactUID(ct); uid != "" {
					keys[ItemEntityKey(kind, "uid:"+uid)] = true
				}
				if id := contactRefID(ct, hub); id != "" {
					keys[ItemEntityKey(kind, id)] = true
				}
			}
			return keys, truncated, nil
		},
		CaptureSnapshot: func(ctx context.Context, service, sourceID, entityKey, _ string) (json.RawMessage, string, error) {
			list, err := contactListFor(ctx, h, service, "delete snapshot")
			if err != nil {
				return nil, "", err
			}
			ct, found := matchContactForDelete(list, service, sourceID, entityKey, "")
			if !found {
				return nil, "", nil
			}
			snap, err := json.Marshal(contactDeleteSnapshot{
				Contact:  ct,
				SourceID: contactRefID(ct, service),
				ETag:     contactRefETag(ct, service),
			})
			if err != nil {
				return nil, "", err
			}
			return snap, contactDisplayName(ct), nil
		},
		FindSurvivingSource: func(ctx context.Context, member, sourceID, entityKey, _, subject string) (bool, error) {
			list, err := contactListFor(ctx, h, member, "restore source")
			if err != nil {
				return false, err
			}
			_, found := matchContactForDelete(list, member, sourceID, entityKey, subject)
			return found, nil
		},
		DeleteOnHub: func(ctx context.Context, hub, sourceID, entityKey, _, etag, _ string, snapshot json.RawMessage) (bool, error) {
			dp, err := OpFor[ContactDeleteProvider](h, hub, "delete hub")
			if err != nil {
				return false, err
			}
			id, liveETag, name := sourceID, etag, ""
			if list, lerr := contactListFor(ctx, h, hub, "delete hub read"); lerr == nil {
				ct, found := matchContactForDelete(list, hub, sourceID, entityKey, "")
				if !found && strings.TrimSpace(sourceID) != "" {
					// When caller gave an explicit hub resource ID (e.g. people/c123),
					// still attempt upstream delete (which handles 404 idempotently).
				} else if !found {
					return true, nil
				} else {
					if rid := contactRefID(ct, hub); rid != "" {
						id = rid
					}
					if re := contactRefETag(ct, hub); re != "" {
						liveETag = re
					}
					name = contactDisplayName(ct)
				}
			}
			if id == "" && len(snapshot) > 0 {
				var snap contactDeleteSnapshot
				if json.Unmarshal(snapshot, &snap) == nil {
					id = snap.SourceID
					if liveETag == "" {
						liveETag = snap.ETag
					}
					if name == "" {
						name = contactDisplayName(snap.Contact)
					}
				}
			}
			if id == "" {
				return true, nil
			}
			res, err := dp.DeleteContacts(ctx, []DeleteEntityRef{{ID: id, ETag: liveETag, Name: name, EntityName: itemKeyFromEntityKey(entityKey, kind)}})
			if err != nil {
				return false, err
			}
			if len(res.Conflicts) > 0 {
				return false, fmt.Errorf("canonical contact changed concurrently: %s", res.Conflicts[0].Reason)
			}
			return res.AlreadyGone > 0 && res.Deleted == 0, nil
		},
		DeleteOnMember: func(ctx context.Context, input DeleteMemberInput) (DeleteMemberResult, error) {
			dp, err := OpFor[ContactDeleteProvider](h, input.Member, "delete target")
			if err != nil {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					SkippedReason: "contact deletion is not supported on this member",
				}, nil
			}
			memberID := strings.TrimSpace(input.ExternalID)
			if memberID == "" {
				memberID = strings.TrimSpace(input.MemberID)
			}
			etagGuard := strings.TrimSpace(input.ETag)
			// Clear etag guard up front when Force is set so a failed list read
			// or missing contact never sends a stale If-Match header (issue #369).
			if input.Force {
				etagGuard = ""
			}
			subject := strings.TrimSpace(input.Subject)
			itemKey := itemKeyFromEntityKey(input.EntityKey, kind)

			if list, lerr := contactListFor(ctx, h, input.Member, "delete member check"); lerr != nil {
				if !input.Force {
					return DeleteMemberResult{}, lerr
				}
			} else {
				liveCT, found := matchContactForDelete(list, input.Member, memberID, input.EntityKey, subject)
				if !found && memberID == "" {
					return DeleteMemberResult{
						Status:      shared.TombstoneMemberDeleted,
						Mode:        "delete_contact",
						AlreadyGone: true,
					}, nil
				}
				if found {
					if rid := contactRefID(liveCT, input.Member); rid != "" {
						memberID = rid
					}
					liveETag := contactRefETag(liveCT, input.Member)
					if subject == "" {
						subject = contactDisplayName(liveCT)
					}
					if !input.Force && etagGuard != "" && liveETag != "" && liveETag != etagGuard {
						return DeleteMemberResult{
							Status:         shared.TombstoneMemberConflicted,
							Mode:           "delete_contact",
							ConflictField:  "delete",
							ConflictReason: "contact changed on this copy since last sync (etag mismatch)",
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
					Mode:        "delete_contact",
					AlreadyGone: true,
				}, nil
			}
			if input.DryRun {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberDeleted,
					Mode:        "delete_contact",
					WouldDelete: true,
				}, nil
			}
			res, err := dp.DeleteContacts(ctx, []DeleteEntityRef{{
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
					Mode:           "delete_contact",
					ConflictField:  "delete",
					ConflictReason: res.Conflicts[0].Reason,
					MemberValue:    "changed on this copy (If-Match mismatch)",
					LastValue:      "not deleted",
				}, nil
			}
			if res.AlreadyGone > 0 && res.Deleted == 0 {
				return DeleteMemberResult{
					Status:      shared.TombstoneMemberDeleted,
					Mode:        "delete_contact",
					AlreadyGone: true,
				}, nil
			}
			if res.Deleted > 0 {
				return DeleteMemberResult{
					Status: shared.TombstoneMemberDeleted,
					Mode:   "delete_contact",
				}, nil
			}
			if len(res.Skipped) > 0 {
				return DeleteMemberResult{
					Status:        shared.TombstoneMemberSkipped,
					Mode:          "delete_contact",
					SkippedReason: res.Skipped[0].Reason,
				}, nil
			}
			return DeleteMemberResult{Status: shared.TombstoneMemberDeleted, Mode: "delete_contact"}, nil
		},
		RestoreOnHub: func(ctx context.Context, hub, sourceID, entityKey, _, subject, fromService string, snapshot json.RawMessage) ([]ItemStamp, error) {
			dst, err := OpFor[ContactWriteProvider](h, hub, "restore hub")
			if err != nil {
				return nil, err
			}
			// Parse optional snapshot up front so we can check whether the item is
			// already back on the canonical home before creating a duplicate (issue #369).
			var snap contactDeleteSnapshot
			hasSnap := false
			if len(snapshot) > 0 {
				if json.Unmarshal(snapshot, &snap) == nil && (contactDisplayName(snap.Contact) != "" || len(snap.Contact.Emails) > 0 || len(snap.Contact.Phones) > 0) {
					hasSnap = true
					if subject == "" {
						subject = contactDisplayName(snap.Contact)
					}
				}
			}
			if fromService == "" {
				if list, lerr := contactListFor(ctx, h, hub, "restore check"); lerr == nil {
					if ct, found := matchContactForDelete(list, hub, sourceID, entityKey, subject); found {
						return []ItemStamp{{
							EntityName: ContactItemKey(ct),
							Service:    hub,
							ExternalID: contactRefID(ct, hub),
							Name:       contactDisplayName(ct),
							ETag:       contactRefETag(ct, hub),
						}}, nil
					}
					if hasSnap {
						if ct := findContactMatch(list, snap.Contact); contactDisplayName(ct) != "" || len(ct.Emails) > 0 || len(ct.Phones) > 0 {
							return []ItemStamp{{
								EntityName: ContactItemKey(ct),
								Service:    hub,
								ExternalID: contactRefID(ct, hub),
								Name:       contactDisplayName(ct),
								ETag:       contactRefETag(ct, hub),
							}}, nil
						}
					}
				}
			}
			if fromService != "" {
				list, err := contactListFor(ctx, h, fromService, "restore source")
				if err != nil {
					return nil, err
				}
				ct, found := matchContactForDelete(list, fromService, sourceID, entityKey, subject)
				if !found {
					return nil, fmt.Errorf("contact not found on %s", fromService)
				}
				// Check if already present on hub before placing from surviving member.
				if hubList, lerr := contactListFor(ctx, h, hub, "restore check"); lerr == nil {
					if existing := findContactMatch(hubList, ct); contactDisplayName(existing) != "" || len(existing.Emails) > 0 || len(existing.Phones) > 0 {
						return []ItemStamp{{
							EntityName: ContactItemKey(existing),
							Service:    hub,
							ExternalID: contactRefID(existing, hub),
							Name:       contactDisplayName(existing),
							ETag:       contactRefETag(existing, hub),
						}}, nil
					}
				}
				clean := stripContactServiceRefs(ct)
				if uid := ContactUID(ct); uid != "" {
					if clean.Extra == nil {
						clean.Extra = map[string]any{}
					}
					clean.Extra["uid"] = uid
				}
				res, err := dst.PlaceContacts(ctx, []Contact{clean})
				if err != nil {
					return nil, err
				}
				return itemStampsFrom(res.Placed, hub), nil
			}
			if hasSnap {
				clean := stripContactServiceRefs(snap.Contact)
				res, err := dst.PlaceContacts(ctx, []Contact{clean})
				if err != nil {
					return nil, err
				}
				return itemStampsFrom(res.Placed, hub), nil
			}
			return nil, fmt.Errorf("no contact snapshot or surviving copy available to restore")
		},
	}
}

func matchContactForDelete(list []Contact, service, sourceID, entityKey, subject string) (Contact, bool) {
	if sourceID != "" {
		if ct, ok := findContactByRef(list, service, sourceID); ok {
			return ct, true
		}
	}
	itemKey := itemKeyFromEntityKey(entityKey, "contacts")
	for _, ct := range list {
		if entityKey != "" {
			if ItemEntityKey("contacts", ContactItemKey(ct)) == entityKey ||
				ItemEntityKey("contacts", contactDisplayName(ct)) == entityKey {
				return ct, true
			}
			if itemKey != "" && (ContactItemKey(ct) == itemKey || contactDisplayName(ct) == itemKey || contactRefID(ct, service) == itemKey) {
				return ct, true
			}
		}
		if subject != "" && contactDisplayName(ct) == subject {
			return ct, true
		}
	}
	return Contact{}, false
}

func stripContactServiceRefs(c Contact) Contact {
	c.Sources = nil
	return c
}

func itemKeyFromEntityKey(entityKey, kind string) string {
	prefix := kind + ":"
	s := strings.TrimSpace(entityKey)
	if strings.HasPrefix(s, prefix) {
		return strings.TrimPrefix(s, prefix)
	}
	return s
}

// contactListFor reads one service's full contact list.
func contactListFor(ctx context.Context, h Host, service, what string) ([]Contact, error) {
	contacts, _, err := contactListForWithTrunc(ctx, h, service, what)
	return contacts, err
}

// contactListForWithTrunc reads one service's contact list and preserves the
// upstream truncated flag (required so hub-deletion detection never infers
// deletes from a partial listing; issue #369).
func contactListForWithTrunc(ctx context.Context, h Host, service, what string) ([]Contact, bool, error) {
	src, err := OpFor[ContactProvider](h, service, what)
	if err != nil {
		return nil, false, err
	}
	return src.ListUserContacts(ctx)
}

// contactDisplayName is the placement-side display name convention
// (mirrors the connectors' placeContactDisplay): name, else first email.
func contactDisplayName(c Contact) string {
	if c.Name != "" {
		return c.Name
	}
	if len(c.Emails) > 0 {
		return c.Emails[0]
	}
	return ""
}

// upsertContactRef patches a contact's source for service with id+etag,
// replacing any previous entry for that service.
func upsertContactRef(srcs []ContactSource, service, id, etag string) []ContactSource {
	out := make([]ContactSource, 0, len(srcs)+1)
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
		out = append(out, ContactSource{Service: service, ID: id, Extra: withETag(nil, etag)})
	}
	return out
}

// findContactByRef finds the contact a member copy row points at.
func findContactByRef(list []Contact, service, externalID string) (Contact, bool) {
	for _, c := range list {
		for _, src := range c.Sources {
			if src.Service == service && src.ID == externalID {
				return c, true
			}
		}
	}
	return Contact{}, false
}

// findContactMatch finds the contact in list that is the same person as
// target under the identity ladder (shared vCard UID, email, phone, handle,
// or the weak name fallback).
func findContactMatch(list []Contact, target Contact) Contact {
	for _, c := range list {
		if ContactsMatch(c, target) {
			return c
		}
	}
	return Contact{}
}

// findContactByName finds the contact with the given display name.
func findContactByName(list []Contact, name string) Contact {
	for _, c := range list {
		if contactDisplayName(c) == name {
			return c
		}
	}
	return Contact{}
}

// contactRefID reads a contact's service-local id for one service.
func contactRefID(c Contact, service string) string {
	for _, src := range c.Sources {
		if src.Service == service {
			return src.ID
		}
	}
	return ""
}

// contactRefETag reads a contact's etag watermark for one service.
func contactRefETag(c Contact, service string) string {
	for _, src := range c.Sources {
		if src.Service == service {
			return ExtraString(src.Extra, "etag")
		}
	}
	return ""
}

// RecentActivity inspects contacts added or updated inside [since, until].
func (k *contactsKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[Contact, ContactProvider](
		ctx, k.h, k.provides,
		func(p ContactProvider) func(context.Context) ([]Contact, bool, error) {
			return p.ListUserContacts
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed
	maxSamples := opts.MaxSamples
	for _, b := range batches {
		for _, ct := range b.items {
			_, rawTS, ok := inActivityWindowAny(contactActivityTimes(ct), since, until)
			if !ok {
				continue
			}
			res.Group.AuthoredCount++
			res.Group.TotalCount++
			res.Group.Sources = appendActivitySource(res.Group.Sources, b.serviceName)
			label := contactDisplayName(ct)
			res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
				Label:    cleanActivityLabel(label, "Contact"),
				Source:   b.serviceName,
				At:       rawTS,
				Authored: true,
				Action:   shared.ActivityActionUpdated,
			}, maxSamples)
		}
	}
	if res.Group.TotalCount > 0 {
		res.Group.Summary = fmt.Sprintf("%d contact%s added or updated", res.Group.TotalCount, pluralS(res.Group.TotalCount))
	}
	return res
}

func contactActivityTimes(c Contact) []string {
	var out []string
	for _, key := range []string{"created_at", "created", "updated_at", "updated"} {
		if ts := ExtraString(c.Extra, key); ts != "" {
			out = append(out, ts)
		}
	}
	for _, s := range c.Sources {
		for _, key := range []string{"created_at", "created", "updated_at", "updated"} {
			if ts := ExtraString(s.Extra, key); ts != "" {
				out = append(out, ts)
			}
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
