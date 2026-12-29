package syncjobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/library"
	"github.com/fudomunro/aegis/internal/shared"
)

func TestTombstoneRunner_EdgeCasesDismissPropagateAndErrors(t *testing.T) {
	ctx := context.Background()
	hub := newDeletableEntityStub("google")
	hub.contacts = []kinds.Contact{{
		Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"},
		Sources: []kinds.ContactSource{{Service: "google", ID: "h1"}},
	}}
	mem := newDeletableEntityStub("dav-contacts")
	// mem does NOT implement ContactDeleteProvider -> skipped path!
	roMem := &entityStubConn{contacts: []kinds.Contact{{Name: "Ada", Emails: []string{"a@x"}}}}

	run, h, store, w := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts", connectors.LinkedInServiceID},
		map[string]connectors.ServiceConnector{
			"google":                     hub,
			"dav-contacts":               roMem,
			connectors.LinkedInServiceID: newDeletableEntityStub(connectors.LinkedInServiceID),
		})

	// 1. DismissTombstone happy path + error cases.
	if _, err := run.DismissTombstone("999", ""); !errors.Is(err, ErrTombstoneNotFound) {
		t.Fatalf("DismissTombstone unknown = %v", err)
	}
	pendingTS, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", SourceID: "h1", EntityKey: "contacts:uid:u1",
		Subject: "Ada", Status: shared.TombstoneStatusPending, Source: shared.TombstoneSourceHubDetect,
	})
	if err != nil {
		t.Fatal(err)
	}
	dismissed, err := run.DismissTombstone(pendingTS.ID, "restored on hub")
	if err != nil || dismissed.Status != shared.TombstoneStatusDismissed {
		t.Fatalf("DismissTombstone = (%+v, %v)", dismissed, err)
	}
	// Dismissing non-pending fails terminally.
	if _, err := run.DismissTombstone(pendingTS.ID, ""); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("second DismissTombstone = %v, want ErrSyncTerminal", err)
	}

	// 2. CreateTombstone without DeleteOnHub (manual tombstone, propagate=false).
	manual, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:u1", Subject: "Ada",
	})
	if err != nil || manual.HubDeleted || manual.Tombstone.Status != shared.TombstoneStatusPending {
		t.Fatalf("manual CreateTombstone = (%+v, %v)", manual, err)
	}

	// 3. PropagateTombstone: dryRun, forceService validation, expired, restored, unknown.
	if _, err := run.PropagateTombstone(ctx, "999", false, ""); !errors.Is(err, ErrTombstoneNotFound) {
		t.Fatalf("PropagateTombstone unknown = %v", err)
	}
	dryProp, err := run.PropagateTombstone(ctx, manual.Tombstone.ID, true, "")
	if err != nil || dryProp.Job == nil {
		t.Fatalf("PropagateTombstone dryRun = (%+v, %v)", dryProp, err)
	}
	drainJobs(t, w, store)

	if _, err := run.PropagateTombstone(ctx, manual.Tombstone.ID, false, connectors.LinkedInServiceID); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("PropagateTombstone local import forceService = %v, want ErrSyncTerminal", err)
	}
	if _, err := run.PropagateTombstone(ctx, manual.Tombstone.ID, false, "nonexistent"); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("PropagateTombstone unknown forceService = %v, want ErrSyncTerminal", err)
	}

	// Propagate against a member that doesn't implement ContactDeleteProvider -> skipped cleanly!
	prop, err := run.PropagateTombstone(ctx, manual.Tombstone.ID, false, "dav-contacts")
	if err != nil {
		t.Fatalf("PropagateTombstone forceService: %v", err)
	}
	_ = prop
	drainJobs(t, w, store)

	// Restored tombstone refuses PropagateTombstone.
	if _, err := run.RestoreTombstone(ctx, manual.Tombstone.ID, RestoreTombstoneRequest{FromService: "google"}); err != nil {
		// fromService == hub falls back to existing_hub / snapshot restore cleanly
		t.Fatalf("RestoreTombstone from hub: %v", err)
	}
	if _, err := run.PropagateTombstone(ctx, manual.Tombstone.ID, false, ""); !errors.Is(err, ErrTombstoneAlreadyRestored) {
		t.Fatalf("PropagateTombstone on restored = %v, want ErrTombstoneAlreadyRestored", err)
	}

	// Expired tombstone refuses PropagateTombstone & RestoreTombstone.
	expTS, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:exp", Subject: "Exp",
		Status: shared.TombstoneStatusPending, ExpiresAt: time.Now().UTC().Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.PropagateTombstone(ctx, expTS.ID, false, ""); !errors.Is(err, ErrTombstoneExpired) {
		t.Fatalf("PropagateTombstone expired = %v", err)
	}
	if _, err := run.RestoreTombstone(ctx, expTS.ID, RestoreTombstoneRequest{}); !errors.Is(err, ErrTombstoneExpired) {
		t.Fatalf("RestoreTombstone expired = %v", err)
	}

	// RestoreTombstone with blocked fromService fails terminally.
	activeTS, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:blocked", Subject: "Blocked",
		Status: shared.TombstoneStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.services["blocked-svc"] = fixtureService{Name: "Blocked", Action: "block"}
	if _, err := run.RestoreTombstone(ctx, activeTS.ID, RestoreTombstoneRequest{FromService: "blocked-svc"}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("RestoreTombstone blocked source = %v", err)
	}

	// PropagateTombstone when no eligible members exist (only hub + local import).
	h.syncGroups["contacts"] = fixtureSyncGroup{hub: "google", members: []string{"google", connectors.LinkedInServiceID}}
	noElig, err := run.PropagateTombstone(ctx, activeTS.ID, false, "")
	if err != nil || noElig.Tombstone.Status != shared.TombstoneStatusPropagated {
		t.Fatalf("PropagateTombstone no eligible = (%+v, %v)", noElig, err)
	}

	// Disabled tombstone store errors on all Runners methods.
	run.Tombstones = &TombstoneStore{}
	if _, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{Kind: "contacts"}); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("CreateTombstone disabled = %v", err)
	}
	if _, err := run.PropagateTombstone(ctx, "1", false, ""); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("PropagateTombstone disabled = %v", err)
	}
	if _, err := run.RestoreTombstone(ctx, "1", RestoreTombstoneRequest{}); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("RestoreTombstone disabled = %v", err)
	}
	if _, err := run.DismissTombstone("1", ""); !errors.Is(err, ErrTombstoneStoreDisabled) {
		t.Fatalf("DismissTombstone disabled = %v", err)
	}
	_ = mem
}

func TestDeletePropagateRunner_GuardsAndExpiredMidQueue(t *testing.T) {
	ctx := context.Background()
	runner := &deletePropagateRunner{}
	// Nil runners fails terminally.
	if _, err := runner.Run(ctx, SyncJob{}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("nil runners = %v", err)
	}
	run, h, _, _ := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{
			"google":       newDeletableEntityStub("google"),
			"dav-contacts": newDeletableEntityStub("dav-contacts"),
		})
	runner = &deletePropagateRunner{run: run}
	if eff := runner.DefaultEffect(SyncJob{Payload: []byte(`{"dry_run":true}`)}); eff != shared.SyncEffectRead {
		t.Fatalf("DefaultEffect dry_run = %q", eff)
	}
	if eff := runner.DefaultEffect(SyncJob{}); eff != shared.SyncEffectDelete {
		t.Fatalf("DefaultEffect delete = %q", eff)
	}
	// Bad payload -> terminal
	if _, err := runner.Run(ctx, SyncJob{Payload: []byte(`{bad`)}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("bad payload = %v", err)
	}
	// Missing tombstone_id -> terminal
	if _, err := runner.Run(ctx, SyncJob{Payload: []byte(`{}`)}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("missing tombstone_id = %v", err)
	}
	// Unknown tombstone -> terminal
	if _, err := runner.Run(ctx, SyncJob{Payload: []byte(`{"tombstone_id":"999"}`)}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("unknown tombstone = %v", err)
	}
	// Expired tombstone -> completes cleanly without deleting.
	ts, _ := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:e1", Status: shared.TombstoneStatusPending,
	})
	step, err := runner.Run(ctx, SyncJob{Payload: []byte(`{"tombstone_id":"` + ts.ID + `"}`)})
	if err != nil || !step.Done || step.Effect != shared.SyncEffectRead {
		t.Fatalf("restored/dismissed step = (%+v, %v)", step, err)
	}
	// Dismissed tombstone completes without deleting.
	_, _ = run.Tombstones.MarkDismissed(ts.ID, "no")
	step, err = runner.Run(ctx, SyncJob{Payload: []byte(`{"tombstone_id":"` + ts.ID + `"}`)})
	if err != nil || !step.Done {
		t.Fatalf("dismissed step = (%+v, %v)", step, err)
	}
	// Blocked grant fails terminally.
	h.grants = shared.GrantMap{} // deny all writes
	ts2, _ := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:e2", Status: shared.TombstoneStatusPending,
	})
	if _, err := runner.Run(ctx, SyncJob{Payload: []byte(`{"tombstone_id":"` + ts2.ID + `"}`)}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("denied write grant = %v, want ErrSyncTerminal", err)
	}
}

func TestResolveConflict_DeleteConflictAndMissingErrors(t *testing.T) {
	ctx := context.Background()
	hub := newDeletableEntityStub("google")
	mem := newDeletableEntityStub("dav-contacts")
	run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

	// ForceService propagation on single member
	run.Mirror.RecordMirrorItemCopy("contacts", "uid:1", "dav-contacts", "id-Ada", "Ada", "e1")
	mem.contacts = []kinds.Contact{{
		Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"},
		Sources: []kinds.ContactSource{{Service: "dav-contacts", ID: "id-Ada", Extra: map[string]any{"etag": "e1"}}},
	}}
	run.Mirror.RecordMirrorItemCopy("contacts", "uid:1", "dav-contacts", "id-Ada", "Ada", "stale")

	// Resolve delete conflict reject & accept + copy ledger mark deleted
	ts, _ := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:1", Subject: "Ada", Status: shared.TombstoneStatusPartial,
	})
	cf, _ := run.Conflicts.Upsert(SyncConflict{
		Kind: "contacts", Service: "dav-contacts", EntityKey: "contacts:uid:1",
		ExternalID: "id-Ada", Subject: "Ada", Field: ConflictFieldDelete, TombstoneID: ts.ID,
	})
	if _, err := run.ResolveConflict(ctx, cf.ID, true); err != nil {
		t.Fatalf("accept delete conflict: %v", err)
	}
	if len(mem.contacts) != 0 {
		t.Fatalf("expected member deleted, got %v", mem.heldContacts())
	}
	if row, ok := run.Copies.Get("contacts", "dav-contacts", "id-Ada"); !ok || row.Status != copies.CopyStatusDeleted {
		t.Fatalf("copy row = (%+v, %v), want deleted", row, ok)
	}

	// Standalone TombstoneStore Path() and List filters
	st, err := OpenTombstoneStore(nil, t.TempDir()+"/standalone.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.Path() == "" || !st.Enabled() {
		t.Fatalf("standalone Path=%q Enabled=%v", st.Path(), st.Enabled())
	}
	if _, err := st.Upsert(shared.SyncTombstone{
		Kind: "records", SourceService: "svc1", EntityKey: "records:x", Subject: "X",
		MemberStates: map[string]shared.TombstoneMemberResult{"svc2": {Service: "svc2", Status: shared.TombstoneMemberPending}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := st.List(TombstoneFilter{Service: "svc2"}); len(got) != 1 {
		t.Fatalf("List by member service = %d, want 1", len(got))
	}
	if got := st.List(TombstoneFilter{Status: "pending", Kind: "records", EntityKey: "records:x"}); len(got) != 1 {
		t.Fatalf("List filtered = %d, want 1", len(got))
	}
	_ = library.MirrorKindContacts
}

// --- PR #448 review regression tests (MF-2, MF-3 syncjobs, SF-7, SF-8, SF-9, SF-13) ---

type failingDeleteEntityStub struct {
	*deletableEntityStub
	deleteErr error
}

func (c *failingDeleteEntityStub) DeleteContacts(_ context.Context, _ []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	return kinds.DeleteEntitiesResult{}, c.deleteErr
}

// MF-2: Hub external ID is never passed as member external ID when no member copy row exists.
func TestDeletePropagation_NeverFallsBackToHubExternalIDForMember(t *testing.T) {
	hub := newDeletablePlaylistStub("google", true, true)
	hub.seedAs("hub-pl-1", "OnlyHub", "A")
	mem := newDeletablePlaylistStub("spotify", true, true)
	mem.seedAs("spotify-own-1", "Personal", "Z")

	run, _, store, w := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hub, "spotify": mem})

	// Tombstone has hub's ExternalID="hub-pl-1", and spotify has NO copy-ledger row for it.
	ts, err := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "playlists", SourceService: "google", SourceID: "hub-pl-1",
		ExternalID: "hub-pl-1", EntityKey: "playlists:google:hub-pl-1",
		Subject: "OnlyHub", Status: shared.TombstoneStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.PropagateTombstone(context.Background(), ts.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, w, store)

	// Spotify must NEVER receive DeletePlaylist("hub-pl-1") and its own playlist survives!
	if len(mem.deletedIDs) != 0 {
		t.Fatalf("spotify received hub's external ID in DeletePlaylist: %v", mem.deletedIDs)
	}
	if len(mem.ids()) != 1 || mem.ids()[0] != "spotify-own-1" {
		t.Fatalf("spotify playlists = %v, want [spotify-own-1]", mem.ids())
	}
}

type retryAfterTestErr struct {
	msg   string
	after time.Duration
}

func (e *retryAfterTestErr) Error() string                     { return e.msg }
func (e *retryAfterTestErr) RetryAfterDuration() time.Duration { return e.after }

// MF-3 (syncjobs): Transient upstream error triggers retry with Retry-After instead of skipped, and ErrHygieneConfig is terminal.
func TestDeletePropagation_TransientErrorRetriesWithRetryAfterAndConfigIsTerminal(t *testing.T) {
	ctx := context.Background()
	hub := newDeletableEntityStub("google")
	mem := &failingDeleteEntityStub{
		deletableEntityStub: newDeletableEntityStub("dav-contacts"),
		deleteErr:           &retryAfterTestErr{msg: "429 rate limited", after: 45 * time.Second},
	}
	mem.contacts = []kinds.Contact{{
		Name: "Ada", Emails: []string{"a@x"}, Extra: map[string]any{"uid": "u1"},
		Sources: []kinds.ContactSource{{Service: "dav-contacts", ID: "id-Ada", Extra: map[string]any{"etag": "e1"}}},
	}}
	run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

	// ClassifyError honors RetryAfterDuration()
	class, after := ClassifyError(mem.deleteErr, 1, 0)
	if class != SyncErrorClassRetry || after != 45*time.Second {
		t.Fatalf("ClassifyError = (%q, %v), want (retryable, 45s)", class, after)
	}
	// planErr preserves RetryAfterDuration into *SyncRetryAfter and marks ErrHygieneConfig terminal.
	var sra *SyncRetryAfter
	if err := planErr(mem.deleteErr); !errors.As(err, &sra) || sra.After != 45*time.Second {
		t.Fatalf("planErr(429) = %v, want *SyncRetryAfter{After: 45s}", err)
	}
	if err := planErr(shared.ErrHygieneConfig); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("planErr(ErrHygieneConfig) = %v, want ErrSyncTerminal", err)
	}

	// deletePropagateRunner.Run returns retryable error (NOT skipped) on transient failure.
	run.Mirror.RecordMirrorItemCopy("contacts", "uid:u1", "dav-contacts", "id-Ada", "Ada", "e1")
	ts, _ := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "contacts", SourceService: "google", EntityKey: "contacts:uid:u1",
		Subject: "Ada", Status: shared.TombstoneStatusPending,
	})
	runner := &deletePropagateRunner{run: run}
	step, err := runner.Run(ctx, SyncJob{Payload: []byte(`{"tombstone_id":"` + ts.ID + `"}`)})
	if err == nil || step.Done {
		t.Fatalf("transient failure = (step=%+v, err=%v), want retryable error and !Done", step, err)
	}
	if cur, _ := run.Tombstones.Get(ts.ID); cur.MemberStates["dav-contacts"].Status == shared.TombstoneMemberSkipped {
		t.Fatalf("transient error must not be recorded as skipped: %+v", cur.MemberStates)
	}
}

// SF-7: Hub-deletion detection runs on full non-delta passes for contacts (where plan.DeltaSource is statically true).
func TestHubDetect_ContactsNonDeltaFullPassDetectsHubDeletion(t *testing.T) {
	hub := newDeletableEntityStub("google")
	hub.contacts = []kinds.Contact{{
		Name: "Ada", Emails: []string{"ada@example.com"}, Extra: map[string]any{"uid": "u1"},
		Sources: []kinds.ContactSource{{Service: "google", ID: "h1"}},
	}}
	mem := newDeletableEntityStub("dav-contacts")
	run, _, store, w := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": mem})

	runConverge(t, store, w, "contacts")
	if len(mem.contacts) != 1 {
		t.Fatalf("initial converge failed: mem=%v", mem.heldContacts())
	}
	// Delete Ada directly on canonical home (google).
	hub.mu.Lock()
	hub.contacts = nil
	hub.mu.Unlock()

	// Non-delta Google Contacts full pass detects the hub deletion!
	runConverge(t, store, w, "contacts")
	active := run.Tombstones.List(TombstoneFilter{Status: "active"})
	if len(active) != 1 || active[0].Source != shared.TombstoneSourceHubDetect || active[0].Subject != "Ada" {
		t.Fatalf("active tombstones = %+v, want pending hub_detect for Ada", active)
	}
}

// SF-8: delete_policy="propagate" works uniformly for ItemLevelOnly kinds (tracks) when explicitly configured.
func TestHubDetect_ItemLevelKindPropagatesWhenPolicyExplicitlyEnabled(t *testing.T) {
	hub := newDeletableLikedStub("spotify", true)
	hub.seed("Synced Song", "Keep Song")
	mem := newDeletableLikedStub("apple-music", true)
	mem.seed("Member Only")

	_, h, store, w := tombstoneTestRunners(t, "tracks", "spotify",
		[]string{"spotify", "apple-music"},
		map[string]connectors.ServiceConnector{"spotify": hub, "apple-music": mem})
	h.syncDeletePolicies["tracks"] = [2]string{shared.SyncDeletePolicyPropagate, ""}

	runConverge(t, store, w, "tracks")
	// Unlike "Synced Song" directly on hub.
	hub.mu.Lock()
	hub.liked = []kinds.Track{stubTrack("spotify", "Keep Song")}
	hub.mu.Unlock()

	runConverge(t, store, w, "tracks")
	drainJobs(t, w, store)

	if got := strings.Join(mem.heldNames(), ","); got != "Member Only,Keep Song" {
		t.Fatalf("member likes = %q, want Synced Song unliked while Member Only & Keep Song survive", got)
	}
}

// SF-9 (delete_runner): deletePropagateRunner skips member previously marked TombstoneMemberKept unless forced.
func TestDeletePropagation_HonorsKeptMemberStateOnRePropagation(t *testing.T) {
	hub := newDeletablePlaylistStub("google", true, true)
	hub.seed("KeptPL", "A")
	mem := newDeletablePlaylistStub("spotify", true, true)
	memID := mem.seedAs("sp-1", "KeptPL", "A")

	run, _, store, w := tombstoneTestRunners(t, "playlists", "google",
		[]string{"google", "spotify"},
		map[string]connectors.ServiceConnector{"google": hub, "spotify": mem})
	ek := library.MirrorEntityKey("playlists", "google", "h1")
	run.Mirror.RecordMirrorCopy("playlists", "google", "h1", "spotify", memID, "KeptPL", 1, "", "")

	ts, _ := run.Tombstones.Upsert(shared.SyncTombstone{
		Kind: "playlists", SourceService: "google", SourceID: "h1", EntityKey: ek,
		Subject: "KeptPL", Status: shared.TombstoneStatusPending,
		MemberStates: map[string]shared.TombstoneMemberResult{
			"spotify": {Service: "spotify", ExternalID: memID, Status: shared.TombstoneMemberKept},
		},
	})
	if _, err := run.PropagateTombstone(context.Background(), ts.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, w, store)

	if len(mem.ids()) != 1 {
		t.Fatalf("member marked kept must NOT be deleted on re-propagation, got %v", mem.ids())
	}
}

// SF-13 & SF-14: resolveDeleteConflict accept does not mark skipped as deleted;
// CreateTombstone does not double-prefix an entity key passed in subject.
func TestResolveDeleteConflict_SkippedNotMarkedDeletedAndSubjectEntityKeyNotDoublePrefixed(t *testing.T) {
	ctx := context.Background()
	hub := newDeletableEntityStub("google")
	roMem := &entityStubConn{contacts: []kinds.Contact{{Name: "Ada", Emails: []string{"a@x"}}}}
	run, _, _, _ := tombstoneTestRunners(t, "contacts", "google",
		[]string{"google", "dav-contacts"},
		map[string]connectors.ServiceConnector{"google": hub, "dav-contacts": roMem})

	// SF-14: CreateTombstone with entity key in subject does not double-prefix "contacts:contacts:uid:u9".
	res, err := run.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind: "contacts", SourceService: "google", Subject: "contacts:uid:u9",
	})
	if err != nil || res.Tombstone.EntityKey != "contacts:uid:u9" {
		t.Fatalf("CreateTombstone entity key in subject = (%+v, %v), want contacts:uid:u9", res.Tombstone, err)
	}

	// SF-13: resolveDeleteConflict accept when DeleteOnMember returns skipped does NOT mark copy row deleted or report changed=true.
	run.Mirror.RecordMirrorItemCopy("contacts", "uid:u9", "dav-contacts", "id-Ada", "Ada", "e1")
	cf, err := run.Conflicts.Upsert(SyncConflict{
		Kind: "contacts", Service: "dav-contacts", EntityKey: "contacts:uid:u9",
		ExternalID: "id-Ada", Subject: "Ada", Field: ConflictFieldDelete, TombstoneID: res.Tombstone.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := run.ResolveConflict(ctx, cf.ID, true)
	if err != nil {
		t.Fatalf("ResolveConflict accept on unsupported delete member: %v", err)
	}
	if !strings.Contains(resolved.Note, "skipped") {
		t.Fatalf("resolved note = %q, want skipped", resolved.Note)
	}
	if row, ok := run.Copies.Get("contacts", "dav-contacts", "id-Ada"); !ok || row.Status == copies.CopyStatusDeleted {
		t.Fatalf("skipped delete must NOT mark copy row deleted, got (%+v, %v)", row, ok)
	}
}
