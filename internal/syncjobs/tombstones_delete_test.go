package syncjobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/library"
	"github.com/fudomunro/aegis/internal/shared"
)

// --- delete-capable test stubs ---

type deletablePlaylistStub struct {
	mu sync.Mutex
	*playlistStubConn
	allowDelete bool
	allowEmpty  bool
	deletedIDs  []string
	emptiedIDs  []string
}

func newDeletablePlaylistStub(svc string, allowDelete, allowEmpty bool) *deletablePlaylistStub {
	return &deletablePlaylistStub{
		playlistStubConn: newPlaylistStubConn(svc),
		allowDelete:      allowDelete,
		allowEmpty:       allowEmpty,
	}
}

func (c *deletablePlaylistStub) DeletePlaylist(_ context.Context, playlistID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.allowDelete {
		return false, errors.New("delete playlist disabled")
	}
	c.deletedIDs = append(c.deletedIDs, playlistID)
	if _, ok := c.byID[playlistID]; !ok {
		return true, nil
	}
	delete(c.byID, playlistID)
	for i, id := range c.order {
		if id == playlistID {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	return false, nil
}

func (c *deletablePlaylistStub) EmptyPlaylist(_ context.Context, playlistID string) (int, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.allowEmpty {
		return 0, false, errors.New("empty playlist disabled")
	}
	pl := c.byID[playlistID]
	if pl == nil {
		return 0, true, nil
	}
	c.emptiedIDs = append(c.emptiedIDs, playlistID)
	n := len(pl.tracks)
	pl.tracks = nil
	return n, false, nil
}

type deletableEntityStub struct {
	mu  sync.Mutex
	svc string
	*entityStubConn
	failDeleteErr error
}

func newDeletableEntityStub(svc string) *deletableEntityStub {
	return &deletableEntityStub{svc: svc, entityStubConn: &entityStubConn{}}
}

func (c *deletableEntityStub) PlaceContacts(ctx context.Context, in []kinds.Contact) (kinds.PlaceEntitiesResult, error) {
	res, err := c.entityStubConn.PlaceContacts(ctx, in)
	if err != nil {
		return res, err
	}
	etagByName := make(map[string]string, len(res.Placed))
	for _, rec := range res.Placed {
		etagByName[rec.Name] = rec.ETag
	}
	for i := range c.contacts {
		etag := etagByName[c.contacts[i].Name]
		if etag == "" {
			etag = "etag-" + c.contacts[i].Name
		}
		c.contacts[i].Sources = []kinds.ContactSource{{
			Service: c.svc,
			ID:      "id-" + c.contacts[i].Name,
			Extra:   map[string]any{"etag": etag},
		}}
	}
	return res, nil
}

func (c *deletableEntityStub) DeleteContacts(_ context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failDeleteErr != nil {
		return kinds.DeleteEntitiesResult{}, c.failDeleteErr
	}
	var res kinds.DeleteEntitiesResult
	for _, ref := range refs {
		removed := false
		for i := range c.contacts {
			id := stubItemRef(c.contacts[i].Sources, c.contacts[i].Name)
			if id == ref.ID || c.contacts[i].Name == ref.Name {
				c.contacts = append(c.contacts[:i], c.contacts[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			res.Deleted++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

func (c *deletableEntityStub) DeleteEvents(_ context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failDeleteErr != nil {
		return kinds.DeleteEntitiesResult{}, c.failDeleteErr
	}
	var res kinds.DeleteEntitiesResult
	for _, ref := range refs {
		removed := false
		for i := range c.events {
			id := stubItemRef(c.events[i].Sources, c.events[i].Title)
			if id == ref.ID || c.events[i].Title == ref.Name {
				c.events = append(c.events[:i], c.events[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			res.Deleted++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

type deletableLikedStub struct {
	mu sync.Mutex
	*likedStubConn
	allowUnlike  bool
	unlikedNames []string
}

func newDeletableLikedStub(svc string, allowUnlike bool) *deletableLikedStub {
	return &deletableLikedStub{likedStubConn: newLikedStubConn(svc), allowUnlike: allowUnlike}
}

func (c *deletableLikedStub) SaveLikedTracks(ctx context.Context, tracks []kinds.Track) (kinds.SaveLikedTracksResult, error) {
	res, err := c.likedStubConn.SaveLikedTracks(ctx, tracks)
	for i := range res.Placed {
		if res.Placed[i].ExternalID == "" {
			res.Placed[i].ExternalID = "t-" + res.Placed[i].Name
		}
	}
	return res, err
}

func (c *deletableLikedStub) UnlikeTracks(_ context.Context, tracks []kinds.Track) (kinds.UnsaveResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var res kinds.UnsaveResult
	for _, t := range tracks {
		if !c.allowUnlike {
			res.Skipped = append(res.Skipped, kinds.PlaceSkip{Name: t.Name, Reason: "unlike not supported"})
			continue
		}
		removed := false
		for i := range c.liked {
			if kinds.TracksMatch(c.liked[i], t) {
				c.liked = append(c.liked[:i], c.liked[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			c.unlikedNames = append(c.unlikedNames, t.Name)
			res.Removed++
		} else {
			res.AlreadyGone++
		}
	}
	return res, nil
}

// emptyOnlyPlaylistStub implements listing, writing, and EmptyPlaylist, NOT DeletePlaylist.
type emptyOnlyPlaylistStub struct {
	mu sync.Mutex
	*playlistStubConn
	emptiedID []string
}

func newEmptyOnlyPlaylistStub(svc string) *emptyOnlyPlaylistStub {
	return &emptyOnlyPlaylistStub{playlistStubConn: newPlaylistStubConn(svc)}
}

func (c *emptyOnlyPlaylistStub) EmptyPlaylist(_ context.Context, playlistID string) (int, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pl := c.byID[playlistID]
	if pl == nil {
		return 0, true, nil
	}
	n := len(pl.tracks)
	pl.tracks = nil
	c.emptiedID = append(c.emptiedID, playlistID)
	return n, false, nil
}

func tombstoneTestRunners(t *testing.T, kind, hub string, members []string, conns map[string]connectors.ServiceConnector) (*Runners, *fixtureHost, *JobStore, *SyncWorker) {
	t.Helper()
	run, h := convergeStubRunners(t, kind, hub, members, conns)
	h.grants = shared.GrantMap{
		"playlists": shared.AccessFull,
		"contacts":  shared.AccessFull,
		"events":    shared.AccessFull,
		"tracks":    shared.AccessFull,
		"albums":    shared.AccessFull,
		"artists":   shared.AccessFull,
	}
	dbPath := t.TempDir() + "/sync.db"
	store, err := OpenJobStore(nil, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	conflicts, err := OpenConflictStore(store.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Re-open copies in same dir so everything is clean.
	ledger, err := copies.Open(t.TempDir() + "/copies.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	tsStore, err := OpenTombstoneStore(store.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h.syncDeletePolicies = map[string][2]string{}
	run.Jobs = store
	run.Conflicts = conflicts
	run.Copies = ledger
	run.Tombstones = tsStore
	run.Mirror = &library.Handlers{Host: h, Connectors: h.connectors, Copies: ledger}
	reg := NewRunnerRegistry()
	registerConvergeRunners(reg, run)
	registerDeleteRunners(reg, run)
	w := NewSyncWorker(store, reg, SyncWorkerOptions{Workers: 1})
	return run, h, store, w
}

func drainJobs(t *testing.T, w *SyncWorker, store *JobStore) {
	t.Helper()
	for i := 0; i < 40; i++ {
		if !w.RunOnce(context.Background(), "test-worker") {
			// Clear any retry backoff if a test armed a transient error, otherwise done.
			jobs := store.List(SyncFilter{State: SyncJobQueued})
			if len(jobs) == 0 {
				return
			}
		}
	}
	t.Fatalf("sync jobs did not drain: %+v", store.List(SyncFilter{}))
}

// --- TombstoneStore unit tests ---

func TestTombstoneStore_LifecycleRetentionAndDisabled(t *testing.T) {
	// Disabled store behaves fail-open on reads and returns ErrTombstoneStoreDisabled on writes.
	disabled, err := OpenTombstoneStore(nil, "")
	if err != nil || disabled.Enabled() {
		t.Fatalf("disabled store = (%v, %v)", disabled, err)
	}
	if _, err := disabled.Upsert(shared.SyncTombstone{Kind: "contacts", SourceService: "hub", EntityKey: "contacts:a"}); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("Upsert on disabled = %v, want ErrTombstoneStoreDisabled", err)
	}
	if _, err := disabled.UpdateStatus("1", "propagated", ""); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("UpdateStatus on disabled = %v", err)
	}
	if _, err := disabled.UpdateMemberState("1", shared.TombstoneMemberResult{Service: "m"}, ""); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("UpdateMemberState on disabled = %v", err)
	}
	if _, err := disabled.MarkRestored("1", "", time.Time{}); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("MarkRestored on disabled = %v", err)
	}
	if _, err := disabled.MarkDismissed("1", ""); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("MarkDismissed on disabled = %v", err)
	}

	// Standalone store with controllable clock.
	store, err := OpenTombstoneStore(nil, t.TempDir()+"/ts.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	// Validation errors.
	if _, err := store.Upsert(shared.SyncTombstone{Kind: "contacts"}); err == nil {
		t.Fatal("expected validation error when source_service/entity_key missing")
	}
	// Oversized/invalid snapshot is safely dropped rather than poisoning the store.
	ts, err := store.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "hub", SourceID: "c1", EntityKey: "contacts:uid:1",
		Subject: "Ada", Status: shared.TombstoneStatusPending, Source: shared.TombstoneSourceAdminDelete,
		Snapshot: json.RawMessage(`not-json`),
	})
	if err != nil || ts.ID == "" || ts.HasSnapshot() {
		t.Fatalf("Upsert invalid snapshot = (%+v, %v), want valid tombstone without corrupt snapshot", ts, err)
	}
	if store.ActiveCount() != 1 {
		t.Fatalf("ActiveCount = %d, want 1", store.ActiveCount())
	}
	// FindActive & FindActiveForEntity
	if found, ok := store.FindActive("contacts", "hub", "contacts:uid:1", ""); !ok || found.ID != ts.ID {
		t.Fatalf("FindActive = (%+v, %v)", found, ok)
	}
	if found, ok := store.FindActiveForEntity("contacts", "contacts:uid:1"); !ok || found.ID != ts.ID {
		t.Fatalf("FindActiveForEntity = (%+v, %v)", found, ok)
	}
	// UpdateMemberState
	ts, err = store.UpdateMemberState(ts.ID, shared.TombstoneMemberResult{
		Service: "member", Status: shared.TombstoneMemberDeleted, Mode: "delete_contact",
	}, shared.TombstoneStatusPartial)
	if err != nil || ts.Status != shared.TombstoneStatusPartial || ts.MemberStates["member"].Status != "deleted" {
		t.Fatalf("UpdateMemberState = (%+v, %v)", ts, err)
	}
	// MarkRestored
	ts, err = store.MarkRestored(ts.ID, "restored from snapshot", now)
	if err != nil || ts.Status != shared.TombstoneStatusRestored || ts.RestoredAt.IsZero() {
		t.Fatalf("MarkRestored = (%+v, %v)", ts, err)
	}
	if _, err := store.MarkRestored(ts.ID, "again", now); !errors.Is(err, ErrTombstoneAlreadyRestored) {
		t.Fatalf("second MarkRestored = %v, want ErrTombstoneAlreadyRestored", err)
	}

	// Reopen after restore creates a fresh active tombstone.
	ts2, err := store.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "hub", SourceID: "c1", EntityKey: "contacts:uid:1",
		Subject: "Ada", Status: shared.TombstoneStatusPending, Source: shared.TombstoneSourceHubDetect,
	})
	if err != nil || ts2.Status != shared.TombstoneStatusPending {
		t.Fatalf("reopen after restore = (%+v, %v)", ts2, err)
	}
	// MarkDismissed only works on pending tombstones.
	ts2, err = store.MarkDismissed(ts2.ID, "false alarm")
	if err != nil || ts2.Status != shared.TombstoneStatusDismissed {
		t.Fatalf("MarkDismissed = (%+v, %v)", ts2, err)
	}
	if _, err := store.MarkDismissed(ts2.ID, "again"); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("second MarkDismissed = %v, want ErrSyncTerminal", err)
	}

	// Expiry & pruning
	store.SetRetention(10 * 24 * time.Hour)
	ts3, err := store.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "hub", EntityKey: "contacts:uid:2", Subject: "Bob",
	})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(11 * 24 * time.Hour)
	nExp, err := store.ExpireDue(now)
	if err != nil || nExp != 1 {
		t.Fatalf("ExpireDue = (%d, %v), want (1, nil)", nExp, err)
	}
	if got, ok := store.Get(ts3.ID); !ok || got.Status != shared.TombstoneStatusExpired {
		t.Fatalf("expired row = %+v", got)
	}
	// SF-10: Expiry excluded by default when !IncludeExpired, included with IncludeExpired or Status=expired.
	for _, r := range store.List(TombstoneFilter{}) {
		if r.ID == ts3.ID || r.Status == shared.TombstoneStatusExpired {
			t.Fatalf("default List must exclude expired tombstones when IncludeExpired=false, got %+v", r)
		}
	}
	if got := store.List(TombstoneFilter{IncludeExpired: true}); len(got) != 2 {
		t.Fatalf("List with IncludeExpired=true = %d, want 2", len(got))
	}
	if got := store.List(TombstoneFilter{Status: "expired"}); len(got) != 1 || got[0].ID != ts3.ID {
		t.Fatalf("List with Status=expired = %+v, want [%s]", got, ts3.ID)
	}
	now = now.Add(35 * 24 * time.Hour)
	nPruned, err := store.Prune(30 * 24 * time.Hour)
	if err != nil || nPruned < 2 {
		t.Fatalf("Prune = (%d, %v), want >=2 pruned", nPruned, err)
	}
	if _, ok := store.Get(ts3.ID); ok {
		t.Fatal("pruned tombstone must be removed")
	}
	// Reopening an expired tombstone without a new snapshot clears stale snapshot from prior lifecycle.
	tsOldSnap, err := store.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "hub", EntityKey: "contacts:uid:snap-reset", Subject: "Old",
		Snapshot: json.RawMessage(`{"contact":{"name":"Old"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkRestored(tsOldSnap.ID, "done", now); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "hub", EntityKey: "contacts:uid:snap-reset", Subject: "New",
	})
	if err != nil || reopened.HasSnapshot() {
		t.Fatalf("reopened tombstone without new snapshot must clear stale snapshot: (%+v, %v)", reopened, err)
	}
	// Exact member-service filtering must not false-match substrings (e.g. "hub" vs "hub-2").
	_, _ = store.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "hub-2", EntityKey: "contacts:uid:sub", Subject: "Sub",
	})
	if got := store.List(TombstoneFilter{Service: "hub"}); len(got) != 1 || got[0].EntityKey != "contacts:uid:snap-reset" {
		t.Fatalf("exact service filter = %+v, must not substring-match hub-2", got)
	}
	if _, ok := store.Get("9999"); ok {
		t.Fatal("unknown id must not be found")
	}
	if _, err := store.UpdateStatus("9999", "propagated", ""); !errors.Is(err, ErrTombstoneNotFound) {
		t.Fatalf("UpdateStatus unknown = %v", err)
	}
	if got := store.List(TombstoneFilter{Status: "restorable"}); len(got) != 2 {
		t.Fatalf("expected only the 2 fresh tombstones to be restorable after expiry, got %+v", got)
	} else {
		for _, r := range got {
			if r.ID == ts3.ID {
				t.Fatalf("expired tombstone %s must not appear in restorable list", ts3.ID)
			}
		}
	}
}

// --- Propagation, conflict, recovery, and freshness E2E tests ---

func TestDeletePropagation_PlaylistsEntityDeleteConflictAndRestore(t *testing.T) {
	hub := newDeletablePlaylistStub("google", true, true)
	hubP1 := hub.seed("Road trip", "A", "B")
	cleanMem := newDeletablePlaylistStub("spotify", true, true)
	divergedMem := newDeletablePlaylistStub("youtube-music", true, true)
	roImport := newPlaylistStubConn(connectors.LinkedInServiceID) // read-only local import store ID!

	run, _, store, w := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify", "youtube-music", connectors.LinkedInServiceID},
		map[string]connectors.ServiceConnector{
			"google":                     hub,
			"spotify":                    cleanMem,
			"youtube-music":              divergedMem,
			connectors.LinkedInServiceID: roImport,
		})

	// Initial converge places "Road trip" on spotify and youtube-music (local import is skipped).
	runConverge(t, store, w, "playlists")
	spID := cleanMem.ids()[0]
	ymID := divergedMem.ids()[0]
	roBefore := roImport.seedAs("ro-pl-1", "Road trip", "A", "B")
	roCountBefore := len(roImport.ids())
	ek := library.MirrorEntityKey("playlists", "google", hubP1)
	run.Mirror.RecordMirrorCopy("playlists", "google", hubP1, connectors.LinkedInServiceID, roBefore, "Road trip", 2, "", "")

	// User adds a member-only track on youtube-music so its copy diverges!
	divergedMem.addTrack(ymID, "MemberOnly")

	// Admin deletes "Road trip" on canonical home (google) and propagates to unmodified copies.
	ctx := context.Background()
	created, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind:          "playlists",
		SourceService: "google",
		SourceID:      hubP1,
		EntityKey:     ek,
		Subject:       "Road trip",
		DeleteOnHub:   true,
		Propagate:     true,
	})
	if err != nil {
		t.Fatalf("CreateTombstone: %v", err)
	}
	if !created.HubDeleted || len(hub.ids()) != 0 {
		t.Fatalf("expected hub playlist deleted, res=%+v", created)
	}
	if !created.Tombstone.HasSnapshot() {
		t.Fatal("expected bounded recovery snapshot captured before hub delete")
	}
	drainJobs(t, w, store)

	// Verify: spotify unmodified copy was deleted; youtube-music diverged copy raised a conflict and survived; local import survived untouched!
	if len(cleanMem.ids()) != 0 {
		t.Fatalf("clean member spotify still has %v, want deleted", cleanMem.ids())
	}
	if got := divergedMem.trackNames(ymID); len(got) != 3 {
		t.Fatalf("diverged member youtube-music tracks = %v, must survive until conflict resolved", got)
	}
	if len(roImport.ids()) != roCountBefore {
		t.Fatalf("read-only local import must never be deleted, got %v (before=%d)", roImport.ids(), roCountBefore)
	}

	// Diverged member must have an open ConflictFieldDelete conflict!
	open := run.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen})
	if len(open) != 1 || open[0].Field != ConflictFieldDelete || open[0].Service != "youtube-music" {
		t.Fatalf("open conflicts = %+v, want one delete conflict on youtube-music", open)
	}

	// Copy ledger rows were marked deleted-on-purpose (never deleted from ledger!).
	spRow, ok := run.Copies.Get("playlists", "spotify", spID)
	if !ok || spRow.Status != copies.CopyStatusDeleted {
		t.Fatalf("spotify copy row = (%+v, %v), want preserved with status=deleted", spRow, ok)
	}

	// Reject the delete conflict -> youtube-music copy kept untouched and tombstone status updates!
	rej, err := run.ResolveConflict(ctx, open[0].ID, false)
	if err != nil || rej.Status != ConflictStatusRejected {
		t.Fatalf("reject delete conflict = (%+v, %v)", rej, err)
	}
	if len(divergedMem.trackNames(ymID)) != 3 {
		t.Fatal("rejected delete conflict must keep member copy untouched")
	}
	// SF-9: Rejecting the last conflicted member transitions tombstone out of partial to propagated!
	tsAfterReject, ok := run.Tombstones.Get(created.Tombstone.ID)
	if !ok || tsAfterReject.Status != shared.TombstoneStatusPropagated {
		t.Fatalf("tombstone after rejecting last conflict = (%+v, %v), want status=propagated", tsAfterReject, ok)
	}
	// SF-9: Freshness must not re-flag a diverged member copy marked kept by operator.
	divergedMem.renameTo(ymID, "Mine edited again")
	engine := NewFreshnessEngine(run, newCheckerRegistry(run))
	if _, err := engine.RunBatch(ctx, "playlists", 0, 50); err != nil {
		t.Fatalf("freshness after kept: %v", err)
	}
	if moreOpen := run.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen, Kind: "playlists"}); len(moreOpen) != 0 {
		t.Fatalf("kept member copy must not raise new conflicts on freshness, got %+v", moreOpen)
	}

	// Recovery story: undo the propagated delete from tombstone snapshot!
	restored, err := run.RestoreTombstone(ctx, created.Tombstone.ID, RestoreTombstoneRequest{})
	if err != nil {
		t.Fatalf("RestoreTombstone: %v", err)
	}
	if restored.RestoredFrom != "snapshot" || len(hub.ids()) != 1 || strings.Join(hub.trackNames(hub.ids()[0]), ",") != "A,B" {
		t.Fatalf("restored = (%+v), hub ids=%v tracks=%v", restored, hub.ids(), hub.trackNames(hub.ids()[0]))
	}
	drainJobs(t, w, store)
	if len(cleanMem.ids()) != 1 || strings.Join(cleanMem.trackNames(cleanMem.ids()[0]), ",") != "A,B" {
		t.Fatalf("after restore converge, spotify = %v", cleanMem.trackNames(cleanMem.ids()[0]))
	}

	// Tombstone is now marked restored and cannot be restored twice.
	res2, err2 := run.RestoreTombstone(ctx, created.Tombstone.ID, RestoreTombstoneRequest{})
	if !errors.Is(err2, ErrTombstoneAlreadyRestored) {
		gotTS, _ := run.Tombstones.Get(created.Tombstone.ID)
		t.Fatalf("second restore = (%+v, %v) id=%q (ts=%+v), want ErrTombstoneAlreadyRestored", res2, err2, created.Tombstone.ID, gotTS)
	}
}

func TestDeletePropagation_PlaylistEmptyModeAndAcceptConflict(t *testing.T) {
	hub := newDeletablePlaylistStub("google", true, true)
	hubP1 := hub.seed("Focus", "T1", "T2")
	emptyMem := newEmptyOnlyPlaylistStub("spotify")

	run, _, store, w := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hub, "spotify": emptyMem})
	runConverge(t, store, w, "playlists")
	spID := emptyMem.ids()[0]

	// Unmodified copy in empty mode empties tracks without deleting playlist container!
	ctx := context.Background()
	res, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind:          "playlists",
		SourceService: "google",
		SourceID:      hubP1,
		Subject:       "Focus",
		DeleteMode:    shared.TombstoneDeleteModeEmptyList,
		DeleteOnHub:   true,
		Propagate:     true,
	})
	if err != nil {
		t.Fatalf("CreateTombstone: %v", err)
	}
	drainJobs(t, w, store)

	if len(emptyMem.ids()) != 1 || len(emptyMem.trackNames(spID)) != 0 {
		t.Fatalf("empty mode member = ids:%v tracks:%v, want playlist container kept and emptied", emptyMem.ids(), emptyMem.trackNames(spID))
	}
	ts, _ := run.Tombstones.Get(res.Tombstone.ID)
	if ts.Status != shared.TombstoneStatusPropagated || ts.MemberStates["spotify"].Status != shared.TombstoneMemberEmptied {
		t.Fatalf("tombstone after empty propagation = %+v", ts)
	}
	// Sync activity operations recorded Effect=delete!
	ops, err := store.ListOperations(SyncOperationFilter{Effect: shared.SyncEffectDelete})
	if err != nil || len(ops.Operations) == 0 {
		t.Fatalf("expected recorded delete sync operations, got %+v (err=%v)", ops, err)
	}
}

func TestDeletePropagation_ContactsEtagAndAcceptMissingConflict(t *testing.T) {
	hub := newDeletableEntityStub("google")
	hub.contacts = []kinds.Contact{{
		Name:    "Ada",
		Emails:  []string{"ada@example.com"},
		Extra:   map[string]any{"uid": "card-1"},
		Sources: []kinds.ContactSource{{Service: "google", ID: "hub-ada", Extra: map[string]any{"etag": "h1"}}},
	}}
	mem1 := newDeletableEntityStub("dav-contacts")
	mem2 := newDeletableEntityStub("microsoft-contacts")

	run, _, store, w := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts", "microsoft-contacts"},
		map[string]connectors.ServiceConnector{
			"google":             hub,
			"dav-contacts":       mem1,
			"microsoft-contacts": mem2,
		})
	runConverge(t, store, w, "contacts")
	if len(mem1.contacts) != 1 || len(mem2.contacts) != 1 {
		t.Fatalf("initial converge failed: mem1=%v mem2=%v", mem1.heldContacts(), mem2.heldContacts())
	}

	// Simulate member1 deleting the contact -> ConflictFieldMissing!
	mem1.mu.Lock()
	mem1.contacts = nil
	mem1.mu.Unlock()
	rec, err := run.Conflicts.Upsert(SyncConflict{
		Kind: "contacts", Service: "dav-contacts", EntityKey: "contacts:uid:card-1",
		ExternalID: "id-Ada", Subject: "Ada", Field: ConflictFieldMissing,
		MemberValue: "missing on this copy", LastValue: "Ada", Source: ConflictSourceFreshness,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Accepting ConflictFieldMissing NOW adopts the deletion onto canonical home via tombstone and propagates to mem2!
	resolved, err := run.ResolveConflict(context.Background(), rec.ID, true)
	if err != nil {
		t.Fatalf("accept ConflictFieldMissing: %v", err)
	}
	if resolved.Status != ConflictStatusAccepted || !strings.Contains(resolved.Note, "tombstone") {
		t.Fatalf("resolved = %+v", resolved)
	}
	if len(hub.contacts) != 0 {
		t.Fatalf("hub still holds %v, want deleted", hub.heldContacts())
	}
	drainJobs(t, w, store)
	if len(mem2.contacts) != 0 {
		tsList := run.Tombstones.List(TombstoneFilter{})
		jobs := store.List(SyncFilter{})
		t.Fatalf("remaining member mem2 still holds %v, want deleted via propagation; ts=%+v jobs=%+v copies=%+v", mem2.heldContacts(), tsList, jobs, run.Copies.List(copies.Filter{}))
	}
	// Vanished member copy row marked deleted-on-purpose (not missing!).
	if row, ok := run.Copies.Get("contacts", "dav-contacts", "id-Ada"); !ok || row.Status != copies.CopyStatusDeleted {
		t.Fatalf("vanished member copy row = (%+v, %v), want status=deleted", row, ok)
	}
	// Restore with explicit from_service? No members hold it now, so restore from saved snapshot works!
	tombstones := run.Tombstones.List(TombstoneFilter{Status: "active"})
	if len(tombstones) != 1 || !tombstones[0].HasSnapshot() {
		t.Fatalf("active tombstones = %+v, want 1 with snapshot", tombstones)
	}
	if _, err := run.RestoreTombstone(context.Background(), tombstones[0].ID, RestoreTombstoneRequest{}); err != nil {
		t.Fatalf("RestoreTombstone from adopted snapshot: %v", err)
	}
	if len(hub.contacts) != 1 {
		t.Fatalf("hub after restore = %v, want Ada back", hub.heldContacts())
	}
}

func TestDeletePropagation_ContactDeleteConflictAcceptForcesDelete(t *testing.T) {
	hub := newDeletableEntityStub("google")
	hub.contacts = []kinds.Contact{{
		Name:    "Ada",
		Emails:  []string{"ada@example.com"},
		Extra:   map[string]any{"uid": "card-1"},
		Sources: []kinds.ContactSource{{Service: "google", ID: "hub-ada", Extra: map[string]any{"etag": "h1"}}},
	}}
	member := newDeletableEntityStub("dav-contacts")
	run, _, store, w := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": member})
	runConverge(t, store, w, "contacts")

	// Member's contact was edited (etag changed in stored watermark vs live).
	run.Mirror.RecordMirrorItemCopy("contacts", "uid:card-1", "dav-contacts", "id-Ada", "Ada", "old-etag")

	created, err := run.CreateTombstone(context.Background(), SyncTombstoneCreateRequest{
		Kind: "contacts", SourceService: "google", SourceID: "hub-ada",
		EntityKey: "contacts:uid:card-1", Subject: "Ada", DeleteOnHub: true, Propagate: true,
	})
	if err != nil {
		t.Fatalf("CreateTombstone: %v", err)
	}
	drainJobs(t, w, store)

	// Diverged etag raises ConflictFieldDelete; member contact is NOT deleted yet.
	open := run.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen})
	if len(open) != 1 || open[0].Field != ConflictFieldDelete || len(member.contacts) != 1 {
		t.Fatalf("open=%+v member=%v, want open delete conflict and contact preserved", open, member.heldContacts())
	}
	// Accepting the delete conflict forces deletion on member!
	if _, err := run.ResolveConflict(context.Background(), open[0].ID, true); err != nil {
		t.Fatalf("accept delete conflict: %v", err)
	}
	if len(member.contacts) != 0 {
		t.Fatalf("member still holds %v after accepting delete conflict", member.heldContacts())
	}
	ts, _ := run.Tombstones.Get(created.Tombstone.ID)
	if ts.Status != shared.TombstoneStatusPropagated {
		t.Fatalf("tombstone status = %q, want propagated", ts.Status)
	}
}

func TestDeletePropagation_LikedTracksUnlikeReplicaAndPreserveMemberLikes(t *testing.T) {
	hub := newDeletableLikedStub("spotify", true)
	hub.seed("Liked A", "Liked B")
	mem := newDeletableLikedStub("apple-music", true)
	mem.seed("Member Only Song")

	run, _, store, w := tombstoneTestRunners(t, "tracks", "spotify",
		[]string{"spotify", "apple-music"},
		map[string]connectors.ServiceConnector{"spotify": hub, "apple-music": mem})

	// First converge copies Liked A & B onto apple-music alongside "Member Only Song".
	runConverge(t, store, w, "tracks")
	if got := strings.Join(mem.heldNames(), ","); got != "Member Only Song,Liked A,Liked B" {
		t.Fatalf("initial member likes = %q", got)
	}

	// Admin unlikes Liked A on hub and propagates unsave to replicas.
	_, err := run.CreateTombstone(context.Background(), SyncTombstoneCreateRequest{
		Kind: "tracks", SourceService: "spotify", EntityKey: "tracks:Liked A", ItemKey: "Liked A",
		Subject: "Liked A", DeleteMode: shared.TombstoneDeleteModeUnsave, DeleteOnHub: true, Propagate: true,
	})
	if err != nil {
		t.Fatalf("CreateTombstone tracks: %v", err)
	}
	drainJobs(t, w, store)

	if got := strings.Join(hub.heldNames(), ","); got != "Liked B" {
		t.Fatalf("hub likes = %q, want Liked B", got)
	}
	if got := strings.Join(mem.heldNames(), ","); got != "Member Only Song,Liked B" {
		t.Fatalf("member likes = %q, want Member Only Song preserved and Liked A unliked", got)
	}
}

func TestRestoreTombstone_ReplacesFromSurvivingMemberWhenNoSnapshot(t *testing.T) {
	hub := newDeletableEntityStub("google") // empty hub (deleted outside Aegis -> no snapshot!)
	survivor := newDeletableEntityStub("dav-contacts")
	survivor.contacts = []kinds.Contact{{
		Name:    "Grace",
		Emails:  []string{"grace@example.com"},
		Extra:   map[string]any{"uid": "card-g"},
		Sources: []kinds.ContactSource{{Service: "dav-contacts", ID: "id-Grace"}},
	}}
	run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": survivor})

	// Record a tombstone without a snapshot (simulating external hub delete).
	ts, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:card-g",
		Subject: "Grace", Status: shared.TombstoneStatusPropagated, Source: shared.TombstoneSourceHubDetect,
	})
	if err != nil || ts.HasSnapshot() {
		t.Fatalf("Upsert no-snapshot = (%+v, %v)", ts, err)
	}

	// Auto-discovers surviving member and re-places onto canonical home!
	res, err := run.RestoreTombstone(context.Background(), ts.ID, RestoreTombstoneRequest{})
	if err != nil {
		t.Fatalf("RestoreTombstone auto-discover: %v", err)
	}
	if res.RestoredFrom != "dav-contacts" || len(hub.contacts) != 1 || hub.contacts[0].Name != "Grace" {
		t.Fatalf("restored = (%+v), hub=%+v", res, hub.contacts)
	}
}

func TestHubDetect_ManualDefaultReappearDismissAndFreshnessDeletedVsMissing(t *testing.T) {
	hub := newDeletablePlaylistStub("google", true, true)
	hubP1 := hub.seed("V1", "A")
	hubP2 := hub.seed("V2", "B")
	mem := newDeletablePlaylistStub("spotify", true, true)

	run, _, store, w := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hub, "spotify": mem})
	runConverge(t, store, w, "playlists")

	// Delete V1 directly on the canonical home (outside Aegis).
	hub.mu.Lock()
	delete(hub.byID, hubP1)
	hub.order = []string{hubP2}
	hub.mu.Unlock()

	// Next converge detects V1 absent from complete non-truncated hub listing and records a PENDING hub_detect tombstone (manual policy = NEVER auto-deletes on spotify!).
	runConverge(t, store, w, "playlists")
	pending := run.Tombstones.List(TombstoneFilter{Status: "active"})
	if len(pending) != 1 || pending[0].Subject != "V1" || pending[0].Status != shared.TombstoneStatusPending {
		t.Fatalf("active tombstones = %+v, want 1 pending hub_detect for V1", pending)
	}
	if len(mem.ids()) != 2 {
		t.Fatalf("manual policy must NOT auto-delete on member, spotify has %v", mem.ids())
	}

	// If V1 reappears on hub before propagation, converge auto-dismisses the pending tombstone!
	hub.seedAs(hubP1, "V1", "A")
	runConverge(t, store, w, "playlists")
	if active := run.Tombstones.List(TombstoneFilter{Status: "active"}); len(active) != 0 {
		t.Fatalf("expected pending hub_detect tombstone dismissed when item returned, got %+v", active)
	}

	// Freshness interaction: deleted-on-purpose vs missing!
	memID1 := mem.ids()[0]
	ek1 := library.MirrorEntityKey("playlists", "google", hubP1)
	_, _ = run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "playlists", SourceService: "google", SourceID: hubP1, EntityKey: ek1,
		Subject: "V1", Status: shared.TombstoneStatusPropagated,
	})
	// Remove V1 from member so it's absent upstream.
	mem.mu.Lock()
	delete(mem.byID, memID1)
	mem.mu.Unlock()

	engine := NewFreshnessEngine(run, newCheckerRegistry(run))
	batch, err := engine.RunBatch(context.Background(), "playlists", 0, 50)
	if err != nil {
		t.Fatalf("RunBatch: %v", err)
	}
	if batch.Missing != 0 {
		t.Fatalf("freshness missing = %d, want 0 (deleted-on-purpose must NOT report as missing)", batch.Missing)
	}
	if row, ok := run.Copies.Get("playlists", "spotify", memID1); !ok || row.Status != copies.CopyStatusDeleted {
		t.Fatalf("copy row status = (%+v, %v), want deleted", row, ok)
	}
	if open := run.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen}); len(open) != 0 {
		t.Fatalf("deleted-on-purpose must NOT raise missing conflicts, got %+v", open)
	}

	// Even after the tombstone expires, CopyStatusDeleted stays deleted (never flips to missing!).
	_, _ = run.Tombstones.UpdateStatus(run.Tombstones.List(TombstoneFilter{})[0].ID, shared.TombstoneStatusExpired, "expired")
	batch2, err := engine.RunBatch(context.Background(), "playlists", 0, 50)
	if err != nil || batch2.Missing != 0 {
		t.Fatalf("post-expiry freshness = (%+v, %v), want 0 missing", batch2, err)
	}
}

func TestDeletePropagation_RestoredTombstoneAbortsQueuedJobAndDryRunNoMutations(t *testing.T) {
	hub := newDeletableEntityStub("google")
	hub.contacts = []kinds.Contact{{
		Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"},
		Sources: []kinds.ContactSource{{Service: "google", ID: "h1"}},
	}}
	mem := newDeletableEntityStub("dav-contacts")
	run, _, store, w := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})
	runConverge(t, store, w, "contacts")

	// Dry-run create does zero upstream deletes and zero copy mutations.
	dryRes, err := run.CreateTombstone(context.Background(), SyncTombstoneCreateRequest{
		Kind: "contacts", SourceService: "google", SourceID: "h1", EntityKey: "contacts:uid:u1",
		Subject: "Ada", DeleteOnHub: true, Propagate: true, DryRun: true,
	})
	if err != nil || dryRes.HubDeleted || len(hub.contacts) != 1 || len(mem.contacts) != 1 {
		t.Fatalf("dry run = (%+v, %v), hub=%d mem=%d", dryRes, err, len(hub.contacts), len(mem.contacts))
	}

	// Enqueue propagation, then restore before worker runs -> queued job aborts safely!
	ts, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", SourceID: "h1", EntityKey: "contacts:uid:u1",
		Subject: "Ada", Status: shared.TombstoneStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.PropagateTombstone(context.Background(), ts.ID, false, ""); err != nil {
		t.Fatalf("PropagateTombstone: %v", err)
	}
	if _, err := run.RestoreTombstone(context.Background(), ts.ID, RestoreTombstoneRequest{}); err != nil {
		t.Fatalf("RestoreTombstone: %v", err)
	}
	drainJobs(t, w, store)
	if len(mem.contacts) != 1 {
		t.Fatalf("queued delete job ran after tombstone was restored! mem=%v", mem.heldContacts())
	}
}

func TestCreateTombstone_RejectsReadOnlyKindAndNonHubSource(t *testing.T) {
	hub := newDeletableEntityStub("google")
	run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": newDeletableEntityStub("dav-contacts")})
	// Read-only kind (messages) rejected terminally.
	if _, err := run.CreateTombstone(context.Background(), SyncTombstoneCreateRequest{
		Kind: "messages", SourceService: "google-gmail", EntityKey: "messages:1",
	}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("messages delete = %v, want ErrSyncTerminal", err)
	}
	// Read-only local import store source rejected terminally.
	if _, err := run.CreateTombstone(context.Background(), SyncTombstoneCreateRequest{
		Kind: "contacts", SourceService: connectors.LinkedInServiceID, EntityKey: "contacts:Ada",
	}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("local import delete = %v, want ErrSyncTerminal", err)
	}
	// Non-hub source rejected terminally.
	if _, err := run.CreateTombstone(context.Background(), SyncTombstoneCreateRequest{
		Kind: "contacts", SourceService: "dav-contacts", EntityKey: "contacts:Ada",
	}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("non-hub source delete = %v, want ErrSyncTerminal", err)
	}
}

func TestFreshness_HubMissingCreatesPendingTombstone(t *testing.T) {
	hub := newDeletablePlaylistStub("google", true, true)
	hubP1 := hub.seed("GoneHub", "A")
	mem := newDeletablePlaylistStub("spotify", true, true)
	mem.seedAs("m1", "GoneHub", "A")

	run, _, _, _ := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hub, "spotify": mem})
	ek := library.MirrorEntityKey("playlists", "google", hubP1)
	run.Mirror.RecordMirrorCopy("playlists", "google", hubP1, "google", hubP1, "GoneHub", 1, "", "")
	run.Mirror.RecordMirrorCopy("playlists", "google", hubP1, "spotify", "m1", "GoneHub", 1, "", "")

	// Hub playlist is now absent.
	hub.mu.Lock()
	delete(hub.byID, hubP1)
	hub.order = nil
	hub.mu.Unlock()

	engine := NewFreshnessEngine(run, newCheckerRegistry(run))
	if _, err := engine.RunBatch(context.Background(), "playlists", 0, 50); err != nil {
		t.Fatalf("RunBatch: %v", err)
	}
	active := run.Tombstones.List(TombstoneFilter{Status: "active"})
	if len(active) != 1 || active[0].Source != shared.TombstoneSourceHubDetect || active[0].EntityKey != ek {
		t.Fatalf("active tombstones = %+v, want pending hub_detect for %s", active, ek)
	}
	_ = http.StatusOK
}
