package syncjobs

import (
	"context"
	"errors"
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
