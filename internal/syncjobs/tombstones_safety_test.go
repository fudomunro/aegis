package syncjobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

type truncHubEntityStub struct {
	*deletableEntityStub
	truncated bool
	listErr   error
}

func (c *truncHubEntityStub) ListUserContacts(ctx context.Context) ([]kinds.Contact, bool, error) {
	if c.listErr != nil {
		return nil, false, c.listErr
	}
	list, _, err := c.deletableEntityStub.ListUserContacts(ctx)
	return list, c.truncated, err
}

type failingHubDeleteStub struct {
	*deletableEntityStub
	hubDeleteErr error
}

func (c *failingHubDeleteStub) DeleteContacts(ctx context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	if c.hubDeleteErr != nil {
		return kinds.DeleteEntitiesResult{}, c.hubDeleteErr
	}
	return c.deletableEntityStub.DeleteContacts(ctx, refs)
}

type nilDeleteOnHubPlanStub struct {
	*deletableEntityStub
}

// TestDetectHubDeletions_AbortsOnErrorOrTruncationAndSuppressesRestoredKeys verifies
// the critical PR #448 safety invariant: never infer a hub deletion from a failed or
// truncated hub listing, and never re-open a recently restored entity key.
func TestDetectHubDeletions_AbortsOnErrorOrTruncationAndSuppressesRestoredKeys(t *testing.T) {
	ctx := context.Background()

	t.Run("aborts on truncated listing", func(t *testing.T) {
		hub := &truncHubEntityStub{deletableEntityStub: newDeletableEntityStub("google"), truncated: true}
		mem := newDeletableEntityStub("dav-contacts")
		mem.contacts = []kinds.Contact{{Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"}}}
		run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
			[]string{"google", "dav-contacts"},
			map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

		run.Mirror.RecordMirrorItemCopy("contacts", "uid:u1", "dav-contacts", "id-Ada", "Ada", "e1")
		plan := run.planFor("contacts")
		run.detectHubDeletions(ctx, "contacts", "google", "dav-contacts", plan, false)
		if got := run.Tombstones.List(TombstoneFilter{}); len(got) != 0 {
			t.Fatalf("truncated hub listing must never create tombstones, got %+v", got)
		}
	})

	t.Run("aborts on list error", func(t *testing.T) {
		hub := &truncHubEntityStub{deletableEntityStub: newDeletableEntityStub("google"), listErr: errors.New("503 upstream")}
		mem := newDeletableEntityStub("dav-contacts")
		run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
			[]string{"google", "dav-contacts"},
			map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

		run.Mirror.RecordMirrorItemCopy("contacts", "uid:u1", "dav-contacts", "id-Ada", "Ada", "e1")
		plan := run.planFor("contacts")
		run.detectHubDeletions(ctx, "contacts", "google", "dav-contacts", plan, false)
		if got := run.Tombstones.List(TombstoneFilter{}); len(got) != 0 {
			t.Fatalf("failed hub listing must never create tombstones, got %+v", got)
		}
	})

	t.Run("suppresses recently restored entity key", func(t *testing.T) {
		hub := newDeletableEntityStub("google") // empty hub list -> Ada appears absent
		mem := newDeletableEntityStub("dav-contacts")
		run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
			[]string{"google", "dav-contacts"},
			map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

		// Mirror copy row still exists for uid:u1, but an earlier tombstone for contacts:uid:u1 was restored.
		run.Mirror.RecordMirrorItemCopy("contacts", "uid:u1", "dav-contacts", "id-Ada", "Ada", "e1")
		prev, err := run.Tombstones.Upsert(shared.SyncTombstone{
			Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:u1", Subject: "Ada",
			Status: shared.TombstoneStatusRestored,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = prev
		plan := run.planFor("contacts")
		run.detectHubDeletions(ctx, "contacts", "google", "dav-contacts", plan, false)
		if active := run.Tombstones.List(TombstoneFilter{Status: "active"}); len(active) != 0 {
			t.Fatalf("restored entity key must not be re-detected as hub deletion, got %+v", active)
		}
	})
}

// TestRestoreTombstone_MemberRestoreExistingHubAndConflictCleanup verifies
// explicit member restore, existing_hub fallback, superseded key cleanup, and
// auto-rejecting open delete conflicts on restore.
func TestRestoreTombstone_MemberRestoreExistingHubAndConflictCleanup(t *testing.T) {
	ctx := context.Background()

	// 1. Explicit surviving-member restore (fromService != hub) + auto-reject open delete conflict + superseded key cleanup.
	hubPL := newDeletablePlaylistStub("google", true, true)
	memPL := newDeletablePlaylistStub("spotify", true, true)
	memID := memPL.seedAs("sp-1", "Road Trip", "Song A")

	run, _, _, _ := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hubPL, "spotify": memPL})

	oldKey := libraryMirrorEntityKeyForPlaylist("google", "old-hub-pl")
	run.Mirror.RecordMirrorItemCopy("playlists", oldKey, "spotify", memID, "Road Trip", "")
	ts, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "playlists", SourceService: "google", SourceID: "old-hub-pl", EntityKey: oldKey,
		Subject: "Road Trip", Status: shared.TombstoneStatusPartial,
	})
	if err != nil {
		t.Fatal(err)
	}
	cf, err := run.Conflicts.Upsert(SyncConflict{
		Kind: "playlists", Service: "spotify", EntityKey: oldKey, Subject: "Road Trip",
		Field: ConflictFieldDelete, TombstoneID: ts.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := run.RestoreTombstone(ctx, ts.ID, RestoreTombstoneRequest{FromService: "spotify"})
	if err != nil {
		t.Fatalf("RestoreTombstone from member: %v", err)
	}
	if res.RestoredFrom != "spotify" || !strings.Contains(res.Note, "re-placed") {
		t.Fatalf("RestoreTombstone result = (%+v, %v), want RestoredFrom=spotify", res, err)
	}
	if len(hubPL.ids()) != 1 {
		t.Fatalf("hub playlists = %v, want 1 restored playlist", hubPL.ids())
	}
	// Superseded old entity-key copy rows are marked deleted so converge won't re-detect old-hub-pl.
	for _, row := range run.Copies.GetByEntity("playlists", oldKey) {
		if row.Status != copies.CopyStatusDeleted {
			t.Fatalf("superseded copy row = %+v, want deleted", row)
		}
	}
	// Open delete conflict tied to this tombstone was auto-rejected.
	if updatedCF, ok := run.Conflicts.Get(cf.ID); !ok || updatedCF.Status != ConflictStatusRejected {
		t.Fatalf("delete conflict after restore = (%+v, %v), want rejected", updatedCF, ok)
	}

	// 2. Path 3 ("existing_hub"): already present on hub with no snapshot & no surviving member copy.
	hubPL2 := newDeletablePlaylistStub("google", true, true)
	hubPL2.seedAs("h1", "Already Here", "Track 1")
	memPL2 := newDeletablePlaylistStub("spotify", true, true)
	run2, _, _, _ := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hubPL2, "spotify": memPL2})

	tsExisting, err := run2.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "playlists", SourceService: "google", SourceID: "h1",
		EntityKey: libraryMirrorEntityKeyForPlaylist("google", "h1"), Subject: "Already Here",
		Status: shared.TombstoneStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := run2.RestoreTombstone(ctx, tsExisting.ID, RestoreTombstoneRequest{})
	if err != nil || res2.RestoredFrom != "existing_hub" || !strings.Contains(res2.Note, "already present") {
		t.Fatalf("existing_hub RestoreTombstone = (%+v, %v), want existing_hub", res2, err)
	}
	if res2.Tombstone.Status != shared.TombstoneStatusRestored {
		t.Fatalf("tombstone status = %s, want restored", res2.Tombstone.Status)
	}
}

func libraryMirrorEntityKeyForPlaylist(service, id string) string {
	return kinds.CollectionEntityKey("playlists", service, id)
}

// TestCreateTombstone_ValidationErrorsAndNoEligiblePropagated covers CreateTombstone
// terminal validation failures, hub-delete failure op recording, and propagate with no eligible members.
func TestCreateTombstone_ValidationErrorsAndNoEligiblePropagated(t *testing.T) {
	ctx := context.Background()
	hub := &failingHubDeleteStub{
		deletableEntityStub: newDeletableEntityStub("google"),
		hubDeleteErr:        errors.New("upstream delete 500"),
	}
	mem := newDeletableEntityStub("dav-contacts")
	run, h, _, _ := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

	// Empty kind -> terminal
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("empty kind = %v, want ErrSyncTerminal", err)
	}
	// Sample source -> terminal
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{Kind: "contacts", SourceService: "sample"}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("sample source = %v, want ErrSyncTerminal", err)
	}
	// Wrong origin (not hub) -> terminal
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{Kind: "contacts", SourceService: "dav-contacts", EntityKey: "contacts:uid:1"}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("non-hub origin = %v, want ErrSyncTerminal", err)
	}
	// Blocked hub -> terminal
	h.services["google"] = fixtureService{Name: "Google", Action: "block"}
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:1"}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("blocked hub = %v, want ErrSyncTerminal", err)
	}
	h.services["google"] = fixtureService{Name: "Google", Action: "inject"}
	// Unsupported delete mode -> terminal
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{Kind: "contacts", EntityKey: "contacts:uid:1", DeleteMode: shared.TombstoneDeleteModeUnsave}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("unsupported mode = %v, want ErrSyncTerminal", err)
	}
	// Missing key/id/subject -> terminal
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{Kind: "contacts"}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("missing key = %v, want ErrSyncTerminal", err)
	}
	// DeleteOnHub failure records failed op and returns error
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind: "contacts", SourceID: "h1", DeleteOnHub: true,
	}); err == nil || !strings.Contains(err.Error(), "upstream delete 500") {
		t.Fatalf("DeleteOnHub failure = %v", err)
	}
	// Propagate: true when no eligible members exist immediately transitions to propagated
	h.syncGroups["contacts"] = fixtureSyncGroup{hub: "google", members: []string{"google", connectors.LinkedInServiceID}}
	res, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind: "contacts", EntityKey: "contacts:uid:solo", Subject: "Solo", Propagate: true,
	})
	if err != nil || res.Tombstone.Status != shared.TombstoneStatusPropagated || res.PropagationJob != nil {
		t.Fatalf("CreateTombstone no eligible = (%+v, %v), want propagated and nil job", res, err)
	}
	_ = nilDeleteOnHubPlanStub{}
}

// TestDeletePropagateRunner_ExpiredMidQueueAndForceServiceDrain covers actual expired
// tombstones inside Run() and ForceService filtering during Run().
func TestDeletePropagateRunner_ExpiredMidQueueAndForceServiceDrain(t *testing.T) {
	ctx := context.Background()
	hub := newDeletableEntityStub("google")
	memA := newDeletableEntityStub("dav-contacts")
	memB := newDeletableEntityStub("microsoft-contacts")
	memB.contacts = []kinds.Contact{{Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"}}}

	run, _, _, w := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts", "microsoft-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": memA, "microsoft-contacts": memB})

	// 1. Truly expired tombstone inside Run() -> marked expired/read without deleting member.
	memA.contacts = []kinds.Contact{{Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"}}}
	expTS, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:exp-real", Subject: "Ada",
		Status: shared.TombstoneStatusPending, ExpiresAt: time.Now().UTC().Add(-2 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := &deletePropagateRunner{run: run}
	step, err := runner.Run(ctx, SyncJob{Payload: []byte(`{"tombstone_id":"` + expTS.ID + `"}`)})
	if err != nil || !step.Done || step.Effect != shared.SyncEffectRead {
		t.Fatalf("expired mid-queue Run = (%+v, %v), want Done+SyncEffectRead", step, err)
	}
	if len(memA.contacts) != 1 {
		t.Fatalf("expired tombstone must not delete member contacts, got %+v", memA.contacts)
	}

	// 2. ForceService propagation drains through SyncWorker and deletes only the targeted member.
	memB.contacts = []kinds.Contact{{
		Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"},
		Sources: []kinds.ContactSource{{Service: "microsoft-contacts", ID: "id-Ada", Extra: map[string]any{"etag": "e1"}}},
	}}
	run.Mirror.RecordMirrorItemCopy("contacts", "uid:u1", "microsoft-contacts", "id-Ada", "Ada", "e1")
	ts, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:u1", Subject: "Ada",
		Status: shared.TombstoneStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.PropagateTombstone(ctx, ts.ID, false, "microsoft-contacts"); err != nil {
		t.Fatalf("PropagateTombstone forceService: %v", err)
	}
	drainJobs(t, w, run.Jobs)
	if len(memB.contacts) != 0 {
		t.Fatalf("ForceService run did not delete target member contact: %+v", memB.contacts)
	}
}

// TestTombstoneStore_ActiveLocusPreservationAndSnapshotCap verifies Upsert keeps
// in-flight active propagation state intact and drops oversized (>64 KiB) snapshots.
func TestTombstoneStore_ActiveLocusPreservationAndSnapshotCap(t *testing.T) {
	st, err := OpenTombstoneStore(nil, t.TempDir()+"/ts.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	origDeleted := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	origExpires := time.Now().UTC().Add(20 * 24 * time.Hour).Truncate(time.Second)
	first, err := st.Upsert(shared.SyncTombstone{
		Kind: "playlists", SourceService: "google", SourceID: "pl-1", EntityKey: "playlists:google:pl-1",
		Subject: "Mix", Status: shared.TombstoneStatusPartial, DeleteMode: shared.TombstoneDeleteModeEntity,
		Snapshot:  []byte(`{"id":"pl-1","name":"Mix"}`),
		DeletedAt: origDeleted,
		ExpiresAt: origExpires,
		MemberStates: map[string]shared.TombstoneMemberResult{
			"spotify": {Service: "spotify", Status: shared.TombstoneMemberDeleted},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Re-upserting with blank optional fields and status=pending preserves active locus fields!
	second, err := st.Upsert(shared.SyncTombstone{
		Kind: "playlists", SourceService: "google", EntityKey: "playlists:google:pl-1",
		Status: shared.TombstoneStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Status != shared.TombstoneStatusPartial ||
		second.Subject != "Mix" || second.SourceID != "pl-1" || len(second.Snapshot) == 0 ||
		second.MemberStates["spotify"].Status != shared.TombstoneMemberDeleted ||
		!second.DeletedAt.Equal(origDeleted) || !second.ExpiresAt.Equal(origExpires) {
		t.Fatalf("active locus not preserved: first=%+v second=%+v", first, second)
	}

	// FindActive with empty sourceService matches across services; with itemKey filters accurately; expired returns false.
	if got, ok := st.FindActive("playlists", "", "playlists:google:pl-1", ""); !ok || got.ID != first.ID {
		t.Fatalf("FindActive empty service = (%+v, %v), want hit", got, ok)
	}
	withItem, err := st.Upsert(shared.SyncTombstone{
		Kind: "tracks", SourceService: "spotify", EntityKey: "tracks:ISRC1", ItemKey: "ISRC1",
		Subject: "Song", Status: shared.TombstoneStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := st.FindActive("tracks", "spotify", "tracks:ISRC1", "ISRC1"); !ok || got.ID != withItem.ID {
		t.Fatalf("FindActive with itemKey = (%+v, %v), want hit", got, ok)
	}
	if _, ok := st.FindActive("tracks", "spotify", "tracks:ISRC1", "OTHER"); ok {
		t.Fatal("FindActive with mismatched itemKey must return false")
	}
	// Expired active row is not returned by FindActive.
	_, err = st.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:expired",
		Status: shared.TombstoneStatusPending, DeletedAt: time.Now().UTC().Add(-48 * time.Hour),
		ExpiresAt: time.Now().UTC().Add(-1 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.FindActive("contacts", "google", "contacts:uid:expired", ""); ok {
		t.Fatal("FindActive on expired active row must return false")
	}

	// Oversized snapshot (>64 KiB) is discarded (nil) rather than stored unboundedly.
	huge := []byte(`"` + strings.Repeat("x", 70*1024) + `"`)
	if got := sanitizeTombstoneSnapshot(huge); got != nil {
		t.Fatalf("sanitizeTombstoneSnapshot >64KiB returned %d bytes, want nil", len(got))
	}
}

// TestFreshnessHubMissingTombstone_SkipsItemLevelAndLocalImports ensures freshness
// checks never create hub_missing tombstones for ItemLevelOnly kinds or local import stores.
func TestFreshnessHubMissingTombstone_SkipsItemLevelAndLocalImports(t *testing.T) {
	hubPL := newDeletablePlaylistStub("google", true, true)
	memPL := newDeletablePlaylistStub("spotify", true, true)
	runPL, hPL, _, _ := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hubPL, "spotify": memPL})
	hPL.syncDeletePolicies["playlists"] = [2]string{shared.SyncDeletePolicyManual, shared.TombstoneDeleteModeEmptyList}

	engPL := &FreshnessEngine{run: runPL}
	engPL.maybeRecordHubMissingTombstone(copies.Record{
		Kind: "playlists", SourceID: "p1", ExternalID: "p1", EntityKey: "playlists:google:p1",
		Version: copies.Version{Name: "Mix"},
	}, "google", []string{"google", "spotify"})
	listPL := runPL.Tombstones.List(TombstoneFilter{Status: "active"})
	if len(listPL) != 1 || listPL[0].DeleteMode != shared.TombstoneDeleteModeEmptyList {
		t.Fatalf("playlists freshness tombstone = %+v, want 1 with empty_list mode", listPL)
	}

	// ItemLevelOnly kind (tracks) must NOT create hub_missing tombstones from freshness.
	hubTrk := newDeletableLikedStub("spotify", true)
	memTrk := newDeletableLikedStub("apple-music", true)
	runTrk, _, _, _ := tombstoneTestRunners(t, "tracks", "spotify",
		[]string{"spotify", "apple-music"},
		map[string]connectors.ServiceConnector{"spotify": hubTrk, "apple-music": memTrk})
	engTrk := &FreshnessEngine{run: runTrk}
	engTrk.maybeRecordHubMissingTombstone(copies.Record{
		Kind: "tracks", SourceID: "t1", ExternalID: "t1", EntityKey: "tracks:t1",
		Version: copies.Version{Name: "Song"},
	}, "spotify", []string{"spotify", "apple-music"})
	if got := runTrk.Tombstones.List(TombstoneFilter{}); len(got) != 0 {
		t.Fatalf("ItemLevelOnly tracks must not emit freshness tombstones, got %+v", got)
	}

	// Local import store hub must be skipped cleanly.
	engPL.maybeRecordHubMissingTombstone(copies.Record{
		Kind: "playlists", SourceID: "p2", EntityKey: "playlists:quicken:p2",
		Version: copies.Version{Name: "Q"},
	}, connectors.QuickenServiceID, []string{connectors.QuickenServiceID, "spotify"})
	if got := runPL.Tombstones.List(TombstoneFilter{}); len(got) != 1 {
		t.Fatalf("local import hub must not emit freshness tombstone, got %+v", got)
	}
}

// TestConvergeRunner_RestoreSkipsHubDetectAndRespectsGrants verifies
// SyncTriggerTombstoneRestore never re-triggers hub deletion detection, and
// denied mirror grants fail terminally.
func TestConvergeRunner_RestoreSkipsHubDetectAndRespectsGrants(t *testing.T) {
	ctx := context.Background()
	hub := newDeletableEntityStub("google") // empty hub so hub_detect WOULD fire if not skipped
	mem := newDeletableEntityStub("dav-contacts")
	run, h, store, w := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

	// Seed a synced contact on member + copy ledger so hub_detect would normally trigger.
	mem.contacts = []kinds.Contact{{
		Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"},
		Sources: []kinds.ContactSource{{Service: "dav-contacts", ID: "id-Ada"}},
	}}
	run.Mirror.RecordMirrorItemCopy("contacts", "uid:u1", "dav-contacts", "id-Ada", "Ada", "e1")

	// Enqueue converge with SyncTriggerTombstoneRestore -> must NOT detect hub deletion!
	enq := NewSyncEnqueue("contacts", SyncJobTypeConverge, "", "restore-skip-detect", nil)
	enq.Trigger = shared.SyncTriggerTombstoneRestore
	if _, err := store.Enqueue(enq); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, w, store)
	if got := run.Tombstones.List(TombstoneFilter{}); len(got) != 0 {
		t.Fatalf("SyncTriggerTombstoneRestore converge must not trigger hub deletion detection, got %+v", got)
	}

	// Denied write grant fails converge terminally.
	h.grants = shared.GrantMap{"contacts": shared.AccessRead}
	runner := &convergeRunner{run: run, kind: "contacts", plan: run.planFor("contacts")}
	payload, _ := json.Marshal(convergeJobPayload{
		Kind: "contacts", SourceService: "google", Targets: []string{"dav-contacts"}, Index: 0,
	})
	if _, err := runner.Run(ctx, SyncJob{Payload: payload}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("denied write grant = %v, want ErrSyncTerminal", err)
	}
}
